package lease_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/auth"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/gateway"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/gitops"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/lease"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/project"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/scheduler"
)

type fakeGateway struct {
	mu           sync.Mutex
	started      []string
	stopped      []string
	updatedHosts map[string][]string
}

func (f *fakeGateway) StartGateway(_ context.Context, slotID string, allowedDomains []string, forwardPorts []contracts.PortSpec) (string, string, map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, slotID)
	if f.updatedHosts == nil {
		f.updatedHosts = map[string][]string{}
	}
	f.updatedHosts[slotID] = append([]string(nil), allowedDomains...)
	m := map[string]string{}
	for _, p := range forwardPorts {
		m["3000"] = "127.0.0.1:42100"
		_ = p
	}
	return "gw-" + slotID, "ado-net-" + slotID, m, nil
}
func (f *fakeGateway) UpdateAllowedHosts(_ context.Context, slotID string, allowedDomains []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.updatedHosts == nil {
		f.updatedHosts = map[string][]string{}
	}
	f.updatedHosts[slotID] = append([]string(nil), allowedDomains...)
	return nil
}
func (f *fakeGateway) StopGateway(_ context.Context, slotID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, slotID)
	return nil
}
func (f *fakeGateway) InspectPorts(_ context.Context, _ string, _ []contracts.PortSpec) (map[string]string, error) {
	return map[string]string{"3000": "127.0.0.1:42101"}, nil
}

type fakeDevcontainer struct {
	mu           sync.Mutex
	upBlockCh    chan struct{}
	upStartedCh  chan struct{}
	lastExecEnv  map[string]string
	lastExecCwd  string
	lastExecCmd  []string
	execDelay    time.Duration
	downCalls    []string
	readConfigWS []string
	buildWS      []string
	upWS         []string
	readConfigFn func() *contracts.DevcontainerConfig
	onUp         func(slotID string)
	execHook     func(ctx context.Context, cwd string, cmd []string) (int, string, string, error)
}

func (f *fakeDevcontainer) ReadConfiguration(_ context.Context, ws string, _ string) (*contracts.DevcontainerConfig, error) {
	f.mu.Lock()
	f.readConfigWS = append(f.readConfigWS, ws)
	fn := f.readConfigFn
	f.mu.Unlock()
	if fn != nil {
		return fn(), nil
	}
	return &contracts.DevcontainerConfig{Name: "test"}, nil
}
func (f *fakeDevcontainer) Build(_ context.Context, ws string, _ string, _ bool) error {
	f.mu.Lock()
	f.buildWS = append(f.buildWS, ws)
	f.mu.Unlock()
	return nil
}
func (f *fakeDevcontainer) Up(ctx context.Context, slotID string, ws string, _ string) (string, error) {
	f.mu.Lock()
	f.upWS = append(f.upWS, ws)
	onUp := f.onUp
	f.mu.Unlock()
	if onUp != nil {
		onUp(slotID)
	}
	if f.upStartedCh != nil {
		select {
		case f.upStartedCh <- struct{}{}:
		default:
		}
	}
	if f.upBlockCh != nil {
		select {
		case <-f.upBlockCh:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return "ctr-" + slotID, nil
}
func (f *fakeDevcontainer) Exec(ctx context.Context, _ string, cwd string, cmd []string, env map[string]string) (int, string, string, error) {
	f.mu.Lock()
	f.lastExecCwd = cwd
	f.lastExecCmd = append([]string(nil), cmd...)
	f.lastExecEnv = map[string]string{}
	for k, v := range env {
		f.lastExecEnv[k] = v
	}
	delay := f.execDelay
	hook := f.execHook
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, cwd, cmd)
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return 1, "", "", ctx.Err()
		}
	}
	return 0, "ok", "", nil
}
func (f *fakeDevcontainer) Down(_ context.Context, slotID string, _ string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.downCalls = append(f.downCalls, slotID)
	return nil
}

type fakeScheduler struct {
	mu           sync.Mutex
	admitCall    int
	poolCPULimit float64
}

func (s *fakeScheduler) EnsurePoolCgroup(context.Context) error { return nil }
func (s *fakeScheduler) ValidateSlotPeak(int64) error           { return nil }
func (s *fakeScheduler) PoolCPULimit() float64                  { return s.poolCPULimit }
func (s *fakeScheduler) ValidateSlotCPU(cpus float64) error {
	if s.poolCPULimit > 0 && cpus > s.poolCPULimit {
		return contracts.NewError(contracts.ErrSlotExceedsPoolCPU, "slot exceeds pool CPU limit")
	}
	return nil
}
func (s *fakeScheduler) AdmitExec(context.Context, string, int64) (func(), error) {
	s.mu.Lock()
	s.admitCall++
	s.mu.Unlock()
	return func() {}, nil
}
func (s *fakeScheduler) Snapshot(context.Context) (contracts.RAMTelemetryV1, int, error) {
	return contracts.RAMTelemetryV1{}, 0, nil
}

type fakeRescue struct {
	mu       sync.Mutex
	archived []string
}

func (r *fakeRescue) ArchiveSlot(_ context.Context, l *contracts.LeaseRecord) (*contracts.RescueMetadata, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.archived = append(r.archived, l.SlotID)
	return &contracts.RescueMetadata{ArchiveID: "arch-" + l.SlotID, SlotID: l.SlotID}, nil
}
func (r *fakeRescue) RestoreArchive(context.Context, string, string, string) (*contracts.RescueMetadata, error) {
	return &contracts.RescueMetadata{}, nil
}
func (r *fakeRescue) List(context.Context, string) ([]contracts.RescueMetadata, error) {
	return nil, nil
}
func (r *fakeRescue) Inspect(context.Context, string) (*contracts.RescueInspectResponse, error) {
	return nil, contracts.NewError(contracts.ErrSlotNotFound, "not found")
}
func (r *fakeRescue) Annotate(context.Context, contracts.RescueAnnotateRequest) (*contracts.RescueMetadata, error) {
	return nil, nil
}
func (r *fakeRescue) Purge(context.Context, contracts.RescuePurgeRequest) error { return nil }
func (r *fakeRescue) RunSlowClean(context.Context) (int, error)                 { return 0, nil }

type ensuredVolumeCall struct {
	name   string
	labels map[string]string
}

type fakeInspector struct {
	mu           sync.Mutex
	existingCtrs map[string]bool
	cpuByCtr     map[string]float64
	labeledCtrs  []lease.LabeledContainer
	labeledNets  []string
	removedCtrs  []string
	removedNets  []string
	removedVols  []string
	ensuredVols  []ensuredVolumeCall
	ensureVolFn  func(volumeName string) error
}

func (i *fakeInspector) ContainerExists(_ context.Context, id string) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.existingCtrs[id], nil
}
func (i *fakeInspector) ContainerCPUUsagePercent(_ context.Context, id string) (float64, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.cpuByCtr[id], nil
}
func (i *fakeInspector) ListLabeledResources(context.Context) ([]lease.LabeledContainer, []string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]lease.LabeledContainer(nil), i.labeledCtrs...), append([]string(nil), i.labeledNets...), nil
}
func (i *fakeInspector) RemoveContainer(_ context.Context, id string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.removedCtrs = append(i.removedCtrs, id)
	return nil
}
func (i *fakeInspector) RemoveNetwork(_ context.Context, net string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.removedNets = append(i.removedNets, net)
	return nil
}
func (i *fakeInspector) EnsureVolume(_ context.Context, volumeName string, labels map[string]string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.ensureVolFn != nil {
		if err := i.ensureVolFn(volumeName); err != nil {
			return err
		}
	}
	cp := make(map[string]string, len(labels))
	for k, v := range labels {
		cp[k] = v
	}
	i.ensuredVols = append(i.ensuredVols, ensuredVolumeCall{name: volumeName, labels: cp})
	return nil
}
func (i *fakeInspector) RemoveVolume(_ context.Context, volumeName string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.removedVols = append(i.removedVols, volumeName)
	return nil
}

func setupTestProject(t *testing.T, projectsRoot, stateDir string) string {
	t.Helper()
	pm := project.NewManager(projectsRoot, stateDir)
	created, err := pm.Create(context.Background(), contracts.ProjectCreateRequest{Name: "demo"})
	if err != nil {
		t.Fatalf("project create: %v", err)
	}
	envPath := filepath.Join(created.RepoRoot, ".devcontainer", "agent-devcontainer", "agent.env")
	if err := os.WriteFile(envPath, []byte("GIT_USER_NAME=Dev\nGIT_USER_EMAIL=dev@example.com\nFORGE_AUTH=token\nFORGE_SECRET_SOURCE=file\nGH_TOKEN=ghp_SecretProjectTok123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(envPath, 0o600)
	return created.RepoRoot
}

func TestLeaseLifecycleExecTokenIsolationAndLeaseCheck(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	gw := &fakeGateway{}
	dc := &fakeDevcontainer{}
	sched := &fakeScheduler{}
	authMgr := auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }})

	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
		Scheduler:    sched,
		Gateway:      gw,
		Devcontainer: dc,
		Auth:         authMgr,
	})

	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project:   projRoot,
		Holder:    "team/chat-1",
		SessionID: "sess-xyz",
		SlotID:    "slot-100",
	})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	if acq.State != contracts.SlotStateActive || acq.LeaseToken != "" {
		t.Fatalf("unexpected acquire response (expected active and omitted lease_token): %+v", acq)
	}

	// Lease file mode 0600 and lease_token_sha256 persisted on disk.
	leaseFile := filepath.Join(stateDir, "leases", "slot-100.json")
	info, err := os.Stat(leaseFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 lease file, err=%v mode=%#o", err, info.Mode().Perm())
	}
	rawBytes, _ := os.ReadFile(leaseFile)
	var persisted contracts.LeaseRecord
	if err := json.Unmarshal(rawBytes, &persisted); err != nil || persisted.LeaseTokenSHA256 == "" {
		t.Fatalf("expected persisted lease_token_sha256, err=%v rec=%+v", err, persisted)
	}

	// LeaseCheck valid.
	chk, err := mgr.LeaseCheck(ctx, contracts.LeaseCheckRequest{
		SlotID:      "slot-100",
		Project:     acq.ProjectKey,
		SessionID:   "sess-xyz",
		TokenSHA256: persisted.LeaseTokenSHA256,
	})
	if err != nil || !chk.Valid {
		t.Fatalf("expected LeaseCheck valid, got (%+v, %v)", chk, err)
	}
	badChk, _ := mgr.LeaseCheck(ctx, contracts.LeaseCheckRequest{SlotID: "slot-100", SessionID: "wrong"})
	if badChk.Valid {
		t.Fatal("expected LeaseCheck invalid for mismatched session_id")
	}

	// Exec rejects foreign session and invalid legacy token.
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:    "slot-100",
		SessionID: "wrong-session",
		Command:   []string{"echo", "hi"},
	}); !contracts.IsCode(err, contracts.ErrForeignSession) {
		t.Fatalf("expected ErrForeignSession, got %v", err)
	}
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:     "slot-100",
		SessionID:  "sess-xyz",
		LeaseToken: "wrong-token",
		Command:    []string{"echo", "hi"},
	}); !contracts.IsCode(err, contracts.ErrLeaseTokenInvalid) {
		t.Fatalf("expected ErrLeaseTokenInvalid, got %v", err)
	}

	// Exec admits via Scheduler with session_id (no lease_token needed) and strips forge tokens.
	res, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:    "slot-100",
		SessionID: "sess-xyz",
		Command:   []string{"echo", "hi"},
		Env:       map[string]string{"FOO": "bar", "GH_TOKEN": "ghp_shouldNotPass"},
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("Exec failed: (%+v, %v)", res, err)
	}
	if dc.lastExecEnv["FOO"] != "bar" || dc.lastExecEnv["GH_TOKEN"] != "" {
		t.Fatalf("unexpected env passed to Devcontainer.Exec: %+v", dc.lastExecEnv)
	}
	if sched.admitCall != 2 {
		t.Fatalf("expected 1 Scheduler.AdmitExec call, got %d", sched.admitCall)
	}

	// Park rejects Exec, then Release removes slot.
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-100", Holder: "team/chat-1", SessionID: "sess-xyz", Reason: "pause"}); err != nil {
		t.Fatalf("Park failed: %v", err)
	}
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:    "slot-100",
		SessionID: "sess-xyz",
		Command:   []string{"echo"},
	}); !contracts.IsCode(err, contracts.ErrInvalidState) {
		t.Fatalf("expected ErrInvalidState on parked slot Exec, got %v", err)
	}

	rel, err := mgr.Release(ctx, contracts.ReleaseRequest{SlotID: "slot-100", Holder: "team/chat-1", SessionID: "sess-xyz", Discard: true})
	if err != nil || !rel.Released || rel.State != contracts.SlotStateRemoved {
		t.Fatalf("Release failed: (%+v, %v)", rel, err)
	}
}

func TestLeasePermissionMatrixAndSeamlessTakeover(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	execStarted := make(chan struct{})
	execRelease := make(chan struct{})
	dc := &fakeDevcontainer{}
	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:      &fakeGateway{},
		Devcontainer: dc,
	})

	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project:       projRoot,
		Holder:        "coord-1/worker-1",
		SessionID:     "worker-1-sess",
		RootSessionID: "coord-1-sess",
		SlotID:        "slot-matrix",
	})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	if acq.LeaseToken != "" {
		t.Fatalf("Acquire must not return lease_token, got %q", acq.LeaseToken)
	}

	rec1, ok := mgr.GetSlot("slot-matrix")
	if !ok {
		t.Fatal("slot-matrix missing")
	}
	if rec1.SessionSHA256 == "" || rec1.RootSessionSHA256 == "" || rec1.LeaseTokenSHA256 == "" {
		t.Fatalf("expected session, root_session, and internal lease_token hashes: %+v", rec1)
	}
	origTokenSHA := rec1.LeaseTokenSHA256
	origWorkspace := rec1.WorkspaceVolume

	// Mutate/Exec: owner allowed; coordinator and foreign worker get ERR_FOREIGN_SESSION; operator allowed.
	if err := mgr.AuthorizeMutation("slot-matrix", "worker-1-sess", false); err != nil {
		t.Fatalf("owner AuthorizeMutation failed: %v", err)
	}
	if err := mgr.AuthorizeMutation("slot-matrix", "coord-1-sess", false); !contracts.IsCode(err, contracts.ErrForeignSession) {
		t.Fatalf("expected ERR_FOREIGN_SESSION for coordinator mutate, got %v", err)
	}
	if err := mgr.AuthorizeMutation("slot-matrix", "foreign-sess", false); !contracts.IsCode(err, contracts.ErrForeignSession) {
		t.Fatalf("expected ERR_FOREIGN_SESSION for foreign mutate, got %v", err)
	}
	if err := mgr.AuthorizeMutation("slot-matrix", "", true); err != nil {
		t.Fatalf("operator AuthorizeMutation failed: %v", err)
	}
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{SlotID: "slot-matrix", SessionID: "coord-1-sess", Command: []string{"true"}}); !contracts.IsCode(err, contracts.ErrForeignSession) {
		t.Fatalf("expected ERR_FOREIGN_SESSION for coordinator exec, got %v", err)
	}
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{SlotID: "slot-matrix", SessionID: "worker-1-sess", Command: []string{"true"}}); err != nil {
		t.Fatalf("owner exec failed: %v", err)
	}

	// Park: foreign worker rejected; coordinator allowed without takeover.
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-matrix", SessionID: "foreign-sess"}); !contracts.IsCode(err, contracts.ErrForeignSession) {
		t.Fatalf("expected ERR_FOREIGN_SESSION for foreign park, got %v", err)
	}
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-matrix", SessionID: "coord-1-sess"}); err != nil {
		t.Fatalf("coordinator park failed: %v", err)
	}

	// Resume: foreign without takeover rejected; coordinator reassigns owner to worker-2.
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{SlotID: "slot-matrix", SessionID: "foreign-sess"}); !contracts.IsCode(err, contracts.ErrForeignSession) {
		t.Fatalf("expected ERR_FOREIGN_SESSION for foreign resume, got %v", err)
	}
	resumed, err := mgr.Resume(ctx, contracts.ResumeRequest{
		SlotID:        "slot-matrix",
		Holder:        "coord-1/worker-2",
		SessionID:     "worker-2-sess",
		RootSessionID: "coord-1-sess",
	})
	if err != nil {
		t.Fatalf("coordinator resume failed: %v", err)
	}
	if resumed.LeaseToken != "" {
		t.Fatalf("Resume must not leak lease_token, got %q", resumed.LeaseToken)
	}
	rec2, _ := mgr.GetSlot("slot-matrix")
	if rec2.LeaseTokenSHA256 == origTokenSHA {
		t.Fatal("expected internal lease_token rotation on resume")
	}
	if err := mgr.AuthorizeMutation("slot-matrix", "worker-1-sess", false); !contracts.IsCode(err, contracts.ErrForeignSession) {
		t.Fatalf("old worker should be rejected after reassignment, got %v", err)
	}
	if err := mgr.AuthorizeMutation("slot-matrix", "worker-2-sess", false); err != nil {
		t.Fatalf("new worker should be authorized after reassignment, got %v", err)
	}

	// Busy takeover blocked with ERR_SLOT_BUSY while exec is running.
	dc.execHook = func(_ context.Context, _ string, _ []string) (int, string, string, error) {
		close(execStarted)
		<-execRelease
		return 0, "ok", "", nil
	}
	execDone := make(chan error, 1)
	go func() {
		_, e := mgr.Exec(ctx, contracts.ExecRequest{SlotID: "slot-matrix", SessionID: "worker-2-sess", Command: []string{"sleep"}})
		execDone <- e
	}()
	<-execStarted
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{
		SlotID:        "slot-matrix",
		Holder:        "coord-2/worker-3",
		SessionID:     "worker-3-sess",
		RootSessionID: "coord-2-sess",
		Takeover:      true,
	}); !contracts.IsCode(err, contracts.ErrSlotBusy) {
		t.Fatalf("expected ERR_SLOT_BUSY on takeover resume during active exec, got %v", err)
	}
	if _, err := mgr.Release(ctx, contracts.ReleaseRequest{
		SlotID:    "slot-matrix",
		SessionID: "coord-2-sess",
		Takeover:  true,
		Discard:   true,
	}); !contracts.IsCode(err, contracts.ErrSlotBusy) {
		t.Fatalf("expected ERR_SLOT_BUSY on takeover release during active exec, got %v", err)
	}
	close(execRelease)
	if err := <-execDone; err != nil {
		t.Fatalf("background exec failed: %v", err)
	}
	dc.execHook = nil

	// Seamless takeover when idle preserves workspace, updates holder/sessions, and rotates token.
	prevTokenSHA := rec2.LeaseTokenSHA256
	taken, err := mgr.Resume(ctx, contracts.ResumeRequest{
		SlotID:        "slot-matrix",
		Holder:        "coord-2/worker-3",
		SessionID:     "worker-3-sess",
		RootSessionID: "coord-2-sess",
		Takeover:      true,
	})
	if err != nil {
		t.Fatalf("takeover resume failed: %v", err)
	}
	if taken.LeaseToken != "" || taken.Holder != "coord-2/worker-3" {
		t.Fatalf("unexpected takeover response: %+v", taken)
	}
	rec3, _ := mgr.GetSlot("slot-matrix")
	if rec3.WorkspaceVolume != origWorkspace {
		t.Fatalf("takeover must preserve workspace volume: got %q want %q", rec3.WorkspaceVolume, origWorkspace)
	}
	if rec3.LeaseTokenSHA256 == prevTokenSHA {
		t.Fatal("takeover must rotate internal lease_token")
	}
	// Old coordinator can no longer park or release.
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-matrix", SessionID: "coord-1-sess"}); !contracts.IsCode(err, contracts.ErrForeignSession) {
		t.Fatalf("old coordinator must be rejected after takeover, got %v", err)
	}
	// New owner can exec; new coordinator can release without takeover.
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{SlotID: "slot-matrix", SessionID: "worker-3-sess", Command: []string{"true"}}); err != nil {
		t.Fatalf("new owner exec after takeover failed: %v", err)
	}
	if _, err := mgr.Release(ctx, contracts.ReleaseRequest{SlotID: "slot-matrix", SessionID: "coord-2-sess", Discard: true}); err != nil {
		t.Fatalf("new coordinator release failed: %v", err)
	}
}

func TestHierarchicalQuotasWaitQueuePausedAndCallerLifeline(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	dc := &fakeDevcontainer{}
	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:      &fakeGateway{},
		Devcontainer: dc,
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
	})

	// Set hierarchical quota: "org" = 2, "org/team" = 1.
	two, one, zero := 2, 1, 0
	if err := mgr.SetQuota(ctx, "org", &two); err != nil {
		t.Fatal(err)
	}
	if err := mgr.SetQuota(ctx, "org/team", &one); err != nil {
		t.Fatal(err)
	}

	acq1, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: projRoot, Holder: "org/team/chat-a"})
	if err != nil {
		t.Fatalf("first acquire failed: %v", err)
	}

	// Second acquire in org/team exceeds "org/team" quota=1.
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: projRoot, Holder: "org/team/chat-b"}); !contracts.IsCode(err, contracts.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded for org/team, got %v", err)
	}

	// Subtree quota=0 pauses org/paused subtree.
	if err := mgr.SetQuota(ctx, "org/paused", &zero); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: projRoot, Holder: "org/paused/chat-1"}); !contracts.IsCode(err, contracts.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded for paused subtree, got %v", err)
	}

	// --wait wakes up immediately via channel when acq1 is released.
	waitResCh := make(chan error, 1)
	go func() {
		_, wErr := mgr.Acquire(ctx, contracts.AcquireRequest{
			Project:    projRoot,
			Holder:     "org/team/chat-b",
			Wait:       true,
			TimeoutSec: 5,
		})
		waitResCh <- wErr
	}()
	time.Sleep(50 * time.Millisecond)
	if _, err := mgr.Release(ctx, contracts.ReleaseRequest{SlotID: acq1.SlotID, Holder: "org/team/chat-a", Discard: true}); err != nil {
		t.Fatalf("release acq1: %v", err)
	}
	if wErr := <-waitResCh; wErr != nil {
		t.Fatalf("expected --wait acquire to wake up and succeed, got %v", wErr)
	}

	// Global Paused rejects new Acquire.
	if err := mgr.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: projRoot, Holder: "other"}); !contracts.IsCode(err, contracts.ErrPaused) {
		t.Fatalf("expected ErrPaused, got %v", err)
	}
	_ = mgr.SetPaused(ctx, false)

	// Caller Lifeline: cancel ctx mid-Up -> cleans up gateway/container and deletes creating reservation.
	dc.upBlockCh = make(chan struct{})
	dc.upStartedCh = make(chan struct{}, 1)
	gw := &fakeGateway{}
	lifeMgr := lease.New(lease.Dependencies{
		StateDir:     t.TempDir(),
		ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:      gw,
		Devcontainer: dc,
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
	})
	callCtx, cancel := context.WithCancel(ctx)
	lifeErrCh := make(chan error, 1)
	go func() {
		_, lErr := lifeMgr.Acquire(callCtx, contracts.AcquireRequest{
			Project: projRoot,
			Holder:  "caller-1",
			SlotID:  "slot-life",
		})
		lifeErrCh <- lErr
	}()
	<-dc.upStartedCh
	cancel()
	lErr := <-lifeErrCh
	if !contracts.IsCode(lErr, contracts.ErrCallerCancelled) {
		t.Fatalf("expected ErrCallerCancelled on Caller Lifeline, got %v", lErr)
	}
	if _, exists := lifeMgr.GetSlot("slot-life"); exists {
		t.Fatal("expected creating reservation to be deleted after Caller Lifeline abort")
	}
	if len(gw.stopped) != 1 || gw.stopped[0] != "slot-life" {
		t.Fatalf("expected gateway cleanup on Caller Lifeline abort, stopped=%v", gw.stopped)
	}
}

func TestInlineAcquireValidationAndReconcileStartup(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	gw := &fakeGateway{}
	dc := &fakeDevcontainer{}
	insp := &fakeInspector{
		existingCtrs: map[string]bool{"ctr-live": true},
		labeledCtrs: []lease.LabeledContainer{
			{ID: "ctr-live", SlotID: "slot-live"},
			{ID: "ctr-orphan", SlotID: "slot-orphan"},
		},
		labeledNets: []string{"ado-net-slot-live", "ado-net-slot-orphan"},
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:      stateDir,
		Gateway:       gw,
		Devcontainer:  dc,
		DockerInspect: insp,
	})

	// Inline JSON rejects build.* and initializeCommand.
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "inline-agent",
		InlineJSON: `{"image":"ubuntu","build":{"dockerfile":"Dockerfile"}}`,
	}); !contracts.IsCode(err, contracts.ErrConfigValidation) {
		t.Fatalf("expected ErrConfigValidation for inline build.*, got %v", err)
	}

	// Valid inline JSON defaults to Ephemeral=true and starts gateway.
	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "inline-agent",
		SlotID:     "slot-inline",
		InlineJSON: `{"image":"mcr.microsoft.com/devcontainers/base:ubuntu","forwardPorts":[3000]}`,
		AllowHosts: []string{"api.example.com"},
	})
	if err != nil {
		t.Fatalf("inline Acquire failed: %v", err)
	}
	if !acq.Ephemeral || len(gw.started) != 1 {
		t.Fatalf("expected ephemeral=true and gateway started, got %+v", acq)
	}

	// ReconcileStartup: write stale creating, vanished active, and live active leases.
	leasesDir := filepath.Join(stateDir, "leases")
	writeRec := func(rec contracts.LeaseRecord) {
		b, _ := json.Marshal(rec)
		_ = os.WriteFile(filepath.Join(leasesDir, rec.SlotID+".json"), b, 0o600)
	}
	writeRec(contracts.LeaseRecord{SlotID: "slot-stale", State: contracts.SlotStateCreating, NetworkName: "ado-net-slot-stale"})
	writeRec(contracts.LeaseRecord{SlotID: "slot-vanished", State: contracts.SlotStateActive, PrimaryContainerID: "ctr-gone", NetworkName: "ado-net-slot-vanished"})
	writeRec(contracts.LeaseRecord{
		SlotID:             "slot-live",
		State:              contracts.SlotStateActive,
		PrimaryContainerID: "ctr-live",
		NetworkName:        "ado-net-slot-live",
		ForwardPorts:       map[string]string{"3000": "127.0.0.1:11111"},
	})

	recMgr := lease.New(lease.Dependencies{
		StateDir:      stateDir,
		Gateway:       gw,
		Devcontainer:  dc,
		DockerInspect: insp,
	})
	if err := recMgr.ReconcileStartup(ctx); err != nil {
		t.Fatalf("ReconcileStartup failed: %v", err)
	}
	if _, ok := recMgr.GetSlot("slot-stale"); ok {
		t.Fatal("stale creating slot should be deleted")
	}
	if _, ok := recMgr.GetSlot("slot-vanished"); ok {
		t.Fatal("vanished active slot should be removed")
	}
	live, ok := recMgr.GetSlot("slot-live")
	if !ok || live.ForwardPorts["3000"] != "127.0.0.1:42101" {
		t.Fatalf("expected live slot re-attached with refreshed ports, got (%+v, %v)", live, ok)
	}
	foundOrphan := false
	for _, id := range insp.removedCtrs {
		if id == "ctr-orphan" {
			foundOrphan = true
			break
		}
	}
	if !foundOrphan {
		t.Fatalf("expected orphaned container removed, got %v", insp.removedCtrs)
	}
}

func TestFastCleanRaceSafetyAndCPUGuard(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	dc := &fakeDevcontainer{execDelay: 80 * time.Millisecond}
	rescueMgr := &fakeRescue{}
	insp := &fakeInspector{
		existingCtrs: map[string]bool{"ctr-idle": true, "ctr-busy": true, "ctr-cpu": true},
		cpuByCtr:     map[string]float64{"ctr-idle": 1.0, "ctr-busy": 0.5, "ctr-cpu": 25.0},
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:              stateDir,
		IdleLimitSec:          1,
		EphemeralIdleLimitSec: 1,
		ProjectMgr:            project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:               &fakeGateway{},
		Devcontainer:          dc,
		Auth:                  auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
		Rescue:                rescueMgr,
		DockerInspect:         insp,
		FastCleanInterval:     25 * time.Millisecond,
	})

	acqIdle, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: projRoot, Holder: "h1", SlotID: "idle"})
	if err != nil {
		t.Fatal(err)
	}
	acqBusy, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: projRoot, Holder: "h2", SlotID: "busy"})
	if err != nil {
		t.Fatal(err)
	}
	acqCPU, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: projRoot, Holder: "h3", SlotID: "cpu"})
	if err != nil {
		t.Fatal(err)
	}
	_ = acqIdle

	// Wait past IdleLimitSec (1s).
	time.Sleep(1100 * time.Millisecond)

	// Start concurrent foreground Exec on "busy" while running FastCleanOnce.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = mgr.Exec(ctx, contracts.ExecRequest{
			SlotID:     acqBusy.SlotID,
			LeaseToken: acqBusy.LeaseToken,
			Command:    []string{"sleep"},
		})
	}()
	time.Sleep(15 * time.Millisecond)

	evicted, err := mgr.RunFastCleanOnce(ctx)
	if err != nil {
		t.Fatalf("RunFastCleanOnce failed: %v", err)
	}
	wg.Wait()

	// Only "idle" should be evicted; "busy" had active exec, "cpu" had >5% CPU.
	if evicted != 1 {
		t.Fatalf("expected 1 evicted slot, got %d", evicted)
	}
	if _, ok := mgr.GetSlot("idle"); ok {
		t.Fatal("idle slot should have been evicted")
	}
	if _, ok := mgr.GetSlot(acqBusy.SlotID); !ok {
		t.Fatal("busy slot with active exec must not be evicted")
	}
	if _, ok := mgr.GetSlot(acqCPU.SlotID); !ok {
		t.Fatal("high-CPU slot must not be evicted")
	}
	if len(rescueMgr.archived) != 1 || rescueMgr.archived[0] != "idle" {
		t.Fatalf("expected idle non-ephemeral slot archived, got %v", rescueMgr.archived)
	}

	// Start and cleanly stop background cleaners.
	mgr.StartCleaners(ctx)
	time.Sleep(40 * time.Millisecond)
	mgr.StopCleaners()
}

func stringsContain(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

type fakeRescueWithArchive struct {
	fakeRescue
	failRestore bool
}

func (r *fakeRescueWithArchive) Inspect(_ context.Context, id string) (*contracts.RescueInspectResponse, error) {
	if id == "arch-restore-ok" || id == "arch-restore-fail" {
		return &contracts.RescueInspectResponse{
			Metadata: contracts.RescueMetadata{
				ArchiveID: id,
				SlotID:    "old-slot",
			},
		}, nil
	}
	return nil, contracts.NewError(contracts.ErrSlotNotFound, "not found")
}

func (r *fakeRescueWithArchive) RestoreArchive(_ context.Context, id string, _ string, _ string) (*contracts.RescueMetadata, error) {
	if r.failRestore || id == "arch-restore-fail" {
		return nil, contracts.NewError(contracts.ErrArchiveInvalid, "corrupt rescue archive")
	}
	return &contracts.RescueMetadata{ArchiveID: id}, nil
}

func TestResumeAndOperatorTelemetry(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	dc := &fakeDevcontainer{}
	rm := &fakeRescueWithArchive{}
	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:      &fakeGateway{},
		Devcontainer: dc,
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
		Rescue:       rm,
	})

	// 1. Acquire and Park slot, then Resume by slot ID.
	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		SlotID:  "slot-p",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-p", Holder: "h1", Reason: "idle"}); err != nil {
		t.Fatal(err)
	}
	resumed, err := mgr.Resume(ctx, contracts.ResumeRequest{Target: "slot-p", Holder: "h1", SessionID: "s2"})
	if err != nil || resumed.State != contracts.SlotStateActive || resumed.RestoredFrom != "slot:slot-p" {
		t.Fatalf("Resume parked slot failed: (%+v, %v)", resumed, err)
	}

	// TouchActivity updates timestamp.
	before, _ := mgr.GetSlot("slot-p")
	time.Sleep(10 * time.Millisecond)
	mgr.TouchActivity("slot-p")
	after, _ := mgr.GetSlot("slot-p")
	if !after.LastActivityAt.After(before.LastActivityAt) {
		t.Fatal("expected TouchActivity to advance LastActivityAt")
	}

	// Status & ListProjects.
	slots, qDepth, err := mgr.Status(ctx, "")
	if err != nil || len(slots) != 1 || qDepth != 0 {
		t.Fatalf("Status unexpected: len=%d q=%d err=%v", len(slots), qDepth, err)
	}
	projs, err := mgr.ListProjects(ctx)
	if err != nil || len(projs) != 1 || projs[0].ActiveSlots != 1 {
		t.Fatalf("ListProjects unexpected: %+v err=%v", projs, err)
	}

	// 2. Resume from rescue archive succeeds.
	resArch, err := mgr.Resume(ctx, contracts.ResumeRequest{
		Target:  "arch-restore-ok",
		Project: projRoot,
		Holder:  "h2",
	})
	if err != nil || resArch.RestoredFrom != "archive:arch-restore-ok" {
		t.Fatalf("Resume archive failed: (%+v, %v)", resArch, err)
	}

	// 3. Resume from failing rescue archive cleans up the newly acquired slot!
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{
		Target:  "arch-restore-fail",
		Project: projRoot,
		Holder:  "h3",
	}); !contracts.IsCode(err, contracts.ErrArchiveInvalid) {
		t.Fatalf("expected ErrArchiveInvalid on failed archive restore, got %v", err)
	}
	slotsAfter, _, _ := mgr.Status(ctx, "")
	if len(slotsAfter) != 2 {
		t.Fatalf("expected failed archive restore to clean up temporary slot (want 2 slots, got %d)", len(slotsAfter))
	}
	_ = acq
}

func TestWorkspaceFolderPassedToDevcontainerCLI(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	dc := &fakeDevcontainer{}
	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:      &fakeGateway{},
		Devcontainer: dc,
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
	})

	// 1. Project Acquire with Refresh=true -> ReadConfiguration, Build, Up receive plan.SlotDir.
	_, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "wf-test",
		SlotID:  "slot-wf1",
		Refresh: true,
	})
	if err != nil {
		t.Fatalf("Acquire project failed: %v", err)
	}
	wantSlotDir := filepath.Join(stateDir, "generated", "slot-wf1")
	if len(dc.readConfigWS) != 1 || dc.readConfigWS[0] != wantSlotDir {
		t.Fatalf("ReadConfiguration ws = %v, want [%s]", dc.readConfigWS, wantSlotDir)
	}
	if len(dc.buildWS) != 1 || dc.buildWS[0] != wantSlotDir {
		t.Fatalf("Build ws = %v, want [%s]", dc.buildWS, wantSlotDir)
	}
	if len(dc.upWS) != 1 || dc.upWS[0] != wantSlotDir {
		t.Fatalf("Up ws = %v, want [%s]", dc.upWS, wantSlotDir)
	}
	// Generated devcontainer.json must still keep container workspaceFolder=/workspaces/demo.
	genRaw, err := os.ReadFile(filepath.Join(wantSlotDir, "devcontainer.json"))
	if err != nil {
		t.Fatalf("read generated devcontainer.json: %v", err)
	}
	var genMap map[string]any
	if err := json.Unmarshal(genRaw, &genMap); err != nil {
		t.Fatalf("parse generated devcontainer.json: %v", err)
	}
	if genMap["workspaceFolder"] != "/workspaces/demo" {
		t.Fatalf("generated devcontainer.json workspaceFolder = %v, want /workspaces/demo", genMap["workspaceFolder"])
	}

	// 2. Inline JSON Acquire -> ReadConfiguration and Up receive plan.SlotDir (never /workspaces/...).
	_, err = mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "wf-inline",
		SlotID:     "slot-wf2",
		InlineJSON: `{"image":"mcr.microsoft.com/devcontainers/base:ubuntu"}`,
	})
	if err != nil {
		t.Fatalf("Acquire inline failed: %v", err)
	}
	wantInlineDir := filepath.Join(stateDir, "generated", "slot-wf2")
	if dc.readConfigWS[1] != wantInlineDir || dc.upWS[1] != wantInlineDir {
		t.Fatalf("inline Acquire ws mismatch: readConfig=%v up=%v, want %s", dc.readConfigWS[1], dc.upWS[1], wantInlineDir)
	}

	// 3. Fallback when plan == nil (StateDir == "") -> uses repoRoot, never /workspaces/...
	dcNoState := &fakeDevcontainer{}
	mgrNoState := lease.New(lease.Dependencies{
		Gateway:      &fakeGateway{},
		Devcontainer: dcNoState,
	})
	_, err = mgrNoState.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "wf-nostate",
		SlotID:  "slot-wf3",
	})
	if err != nil {
		t.Fatalf("Acquire without StateDir failed: %v", err)
	}
	canonRoot, _ := filepath.EvalSymlinks(projRoot)
	if len(dcNoState.upWS) != 1 || dcNoState.upWS[0] != canonRoot {
		t.Fatalf("expected fallback to repoRoot %q, got %v", canonRoot, dcNoState.upWS)
	}

	// 4. Resume branch checkout -> Exec receives empty cwd (never /workspaces/...) and uses git -C.
	_, err = mgr.Resume(ctx, contracts.ResumeRequest{
		Target:  "feat/branch-1",
		Project: projRoot,
		Holder:  "wf-branch",
	})
	if err != nil {
		t.Fatalf("Resume branch failed: %v", err)
	}
	if dc.lastExecCwd != "" {
		t.Fatalf("Resume branch Exec cwd must be empty (not /workspaces/...), got %q", dc.lastExecCwd)
	}
	if len(dc.lastExecCmd) < 4 || dc.lastExecCmd[0] != "git" || dc.lastExecCmd[1] != "-C" {
		t.Fatalf("expected git -C <repoPath> checkout ..., got %v", dc.lastExecCmd)
	}
}

type fakeGitOpsLocalBranch struct{}

func (f *fakeGitOpsLocalBranch) SetupSlotRepos(context.Context, string, string, []contracts.AdditionalRepoSpec, string) ([]contracts.RepoStatus, error) {
	return []contracts.RepoStatus{{
		Name:      "demo",
		Path:      "/workspaces/demo",
		Mode:      contracts.RepoModeRW,
		Branch:    "feat/local-only",
		HasRemote: false,
		Delivered: false,
	}}, nil
}
func (f *fakeGitOpsLocalBranch) InspectSlotRepos(_ context.Context, _ string, repos []contracts.RepoStatus, _ string) ([]contracts.RepoStatus, error) {
	return repos, nil
}
func (f *fakeGitOpsLocalBranch) ResetWarmSlot(context.Context, string, []contracts.RepoStatus) error {
	return nil
}
func (f *fakeGitOpsLocalBranch) VerifyDelivered(context.Context, string, []contracts.RepoStatus, string) (bool, []contracts.RepoStatus, error) {
	return false, nil, nil
}

func TestGate2LeaseFixes_CgroupSchedulerLeaseCheckAndPureLocalArchive(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()
	projRoot := setupTestProject(t, projectsRoot, stateDir)

	sched := &fakeScheduler{}
	rescueMgr := &fakeRescue{}
	pm := project.NewManager(projectsRoot, stateDir)

	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		IdleLimitSec: 1,
		CgroupParent: "/agent-devcontainer",
		ProjectMgr:   pm,
		Scheduler:    sched,
		Gateway:      &fakeGateway{},
		Devcontainer: &fakeDevcontainer{},
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
		GitOps:       &fakeGitOpsLocalBranch{},
		Rescue:       rescueMgr,
	})

	_, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project:   projRoot,
		Holder:    "g2-holder",
		SessionID: "sess-g2",
		SlotID:    "slot-g2",
	})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	// Scheduler.AdmitExec was called once during Acquire (Up).
	if sched.admitCall != 1 {
		t.Fatalf("expected Scheduler.AdmitExec called during Acquire, got %d", sched.admitCall)
	}

	// Generated devcontainer.json includes --cgroup-parent=/agent-devcontainer from Dependencies.CgroupParent.
	genBytes, err := os.ReadFile(filepath.Join(stateDir, "generated", "slot-g2", "devcontainer.json"))
	if err != nil {
		t.Fatalf("read generated devcontainer.json: %v", err)
	}
	if !stringsContain(string(genBytes), "--cgroup-parent=/agent-devcontainer") {
		t.Fatalf("expected --cgroup-parent=/agent-devcontainer in generated devcontainer.json: %s", string(genBytes))
	}

	// LeaseCheck resolves project label ("demo") via ProjectMgr.LookupByKeyOrLabel.
	chk, err := mgr.LeaseCheck(ctx, contracts.LeaseCheckRequest{
		SlotID:    "slot-g2",
		Project:   "demo",
		SessionID: "sess-g2",
	})
	if err != nil || !chk.Valid {
		t.Fatalf("expected LeaseCheck with project label 'demo' to succeed, got (%+v, %v)", chk, err)
	}

	// FastClean archives pure-local repo on non-main branch even when Ahead==0 and Dirty==false.
	time.Sleep(1100 * time.Millisecond)
	evicted, err := mgr.RunFastCleanOnce(ctx)
	if err != nil || evicted != 1 {
		t.Fatalf("expected 1 evicted slot, got evicted=%d err=%v", evicted, err)
	}
	if len(rescueMgr.archived) != 1 || rescueMgr.archived[0] != "slot-g2" {
		t.Fatalf("expected pure-local branch slot archived on FastClean, got %v", rescueMgr.archived)
	}
}

func TestPostReadAllowsEngineNetworkAndRejectsForeignNetwork(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()
	projRoot := setupTestProject(t, projectsRoot, stateDir)
	pm := project.NewManager(projectsRoot, stateDir)

	dcOK := &fakeDevcontainer{
		readConfigFn: func() *contracts.DevcontainerConfig {
			return &contracts.DevcontainerConfig{
				Name:    "test",
				RunArgs: []string{"--network=ado-net-slot-ok", "--network-alias=slot-slot-ok"},
			}
		},
	}
	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   pm,
		Gateway:      &fakeGateway{},
		Devcontainer: dcOK,
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
	})
	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "postread-ok",
		SlotID:  "slot-ok",
	})
	if err != nil || acq.State != contracts.SlotStateActive {
		t.Fatalf("expected Acquire with engine-injected network to succeed, got (%+v, %v)", acq, err)
	}

	for _, badFlag := range []string{"--network=bridge", "--network=host"} {
		dcBad := &fakeDevcontainer{
			readConfigFn: func() *contracts.DevcontainerConfig {
				return &contracts.DevcontainerConfig{
					Name:    "test",
					RunArgs: []string{"--network=ado-net-slot-bad", badFlag},
				}
			},
		}
		badMgr := lease.New(lease.Dependencies{
			StateDir:     stateDir,
			ProjectMgr:   pm,
			Gateway:      &fakeGateway{},
			Devcontainer: dcBad,
			Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
		})
		if _, err := badMgr.Acquire(ctx, contracts.AcquireRequest{
			Project: projRoot,
			Holder:  "postread-bad",
			SlotID:  "slot-bad",
		}); !contracts.IsCode(err, contracts.ErrConfigValidation) {
			t.Fatalf("expected ERR_CONFIG_VALIDATION for %s, got %v", badFlag, err)
		}
	}
}

func TestAcquireEnforcesSlotCPULimitAndPropagatesCPUs(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	gw := &fakeGateway{}
	dc := &fakeDevcontainer{}
	sched := scheduler.New(scheduler.Config{
		PoolLimitBytes: 8 << 30,
		PoolCPULimit:   4.0,
		CgroupRoot:     t.TempDir(),
	})

	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		Scheduler:    sched,
		Gateway:      gw,
		Devcontainer: dc,
	})

	// Exceeding POOL_CPU_LIMIT must fail upfront before starting gateway or creating a slot.
	_, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "cpu-test",
		SlotID:     "slot-cpu-too-big",
		InlineJSON: `{"image":"alpine:3.20","hostRequirements":{"cpus":6}}`,
	})
	if !contracts.IsCode(err, contracts.ErrSlotExceedsPoolCPU) {
		t.Fatalf("expected %s, got %v", contracts.ErrSlotExceedsPoolCPU, err)
	}
	if len(gw.started) != 0 {
		t.Fatalf("expected gateway not to be started when CPU check fails upfront, got %v", gw.started)
	}
	if _, exists := mgr.GetSlot("slot-cpu-too-big"); exists {
		t.Fatal("expected no slot reservation when upfront CPU check fails")
	}

	// Within POOL_CPU_LIMIT must succeed and propagate --cpus=2.5 to generated devcontainer.json.
	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "cpu-test",
		SlotID:     "slot-cpu-ok",
		InlineJSON: `{"image":"alpine:3.20","hostRequirements":{"cpus":2.5}}`,
	})
	if err != nil || acq.State != contracts.SlotStateActive {
		t.Fatalf("expected Acquire within CPU limit to succeed, got (%+v, %v)", acq, err)
	}
	genRaw, err := os.ReadFile(filepath.Join(stateDir, "generated", "slot-cpu-ok", "devcontainer.json"))
	if err != nil {
		t.Fatalf("read generated devcontainer.json: %v", err)
	}
	if !stringsContain(string(genRaw), "--cpus=2.5") {
		t.Fatalf("expected --cpus=2.5 in generated devcontainer.json: %s", string(genRaw))
	}
}

func TestAcquireEnsuresWorkspaceAndDataVolumesBeforeUp(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()
	projRoot := setupTestProject(t, projectsRoot, stateDir)

	// Add compose file and dataVolumes to project config.
	agentDir := filepath.Join(projRoot, ".devcontainer", "agent-devcontainer")
	if err := os.WriteFile(filepath.Join(agentDir, "docker-compose.yml"), []byte("services:\n  app:\n    image: alpine:3.20\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "devcontainer.json"), []byte(`{
  "dockerComposeFile": ["docker-compose.yml"],
  "service": "app",
  "customizations": {
    "agentDevcontainer": {
      "dataVolumes": ["pg-data", "redis-data"]
    }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	var events []string
	var evMu sync.Mutex
	insp := &fakeInspector{
		ensureVolFn: func(volumeName string) error {
			evMu.Lock()
			events = append(events, "ensure:"+volumeName)
			evMu.Unlock()
			return nil
		},
	}
	dc := &fakeDevcontainer{}
	dc.upStartedCh = make(chan struct{}, 1)

	mgr := lease.New(lease.Dependencies{
		StateDir:      stateDir,
		ProjectMgr:    project.NewManager(projectsRoot, stateDir),
		Gateway:       &fakeGateway{},
		Devcontainer:  dc,
		Auth:          auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
		DockerInspect: insp,
	})

	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "vol-holder",
		SlotID:  "slot-vol1",
	})
	if err != nil || acq.State != contracts.SlotStateActive {
		t.Fatalf("Acquire failed: (%+v, %v)", acq, err)
	}

	insp.mu.Lock()
	ensured := append([]ensuredVolumeCall(nil), insp.ensuredVols...)
	insp.mu.Unlock()
	if len(ensured) != 3 {
		t.Fatalf("expected 3 EnsureVolume calls (workspace + 2 dataVolumes), got %+v", ensured)
	}
	if ensured[0].name != "ado-ws-slot-vol1" || ensured[0].labels["agent-devcontainer.slot"] != "slot-vol1" || ensured[0].labels["agent-devcontainer.role"] != "workspace" {
		t.Fatalf("unexpected workspace EnsureVolume call: %+v", ensured[0])
	}
	if ensured[1].name != "ado-data-slot-vol1-pg-data" || ensured[1].labels["agent-devcontainer.slot"] != "slot-vol1" || ensured[1].labels["agent-devcontainer.role"] != "data" {
		t.Fatalf("unexpected first dataVolume EnsureVolume call: %+v", ensured[1])
	}
	if ensured[2].name != "ado-data-slot-vol1-redis-data" || ensured[2].labels["agent-devcontainer.slot"] != "slot-vol1" || ensured[2].labels["agent-devcontainer.role"] != "data" {
		t.Fatalf("unexpected second dataVolume EnsureVolume call: %+v", ensured[2])
	}
	if len(dc.upWS) != 1 || len(events) != 3 {
		t.Fatalf("expected EnsureVolume calls before Up, events=%v upWS=%v", events, dc.upWS)
	}

	// Parallel slot with --fresh-db removes and creates its own slot-scoped data volumes without touching slot-vol1.
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "vol-holder-2",
		SlotID:  "slot-vol2",
		FreshDB: true,
	}); err != nil {
		t.Fatalf("Acquire slot-vol2 with FreshDB failed: %v", err)
	}
	insp.mu.Lock()
	removedVols := append([]string(nil), insp.removedVols...)
	ensured2 := append([]ensuredVolumeCall(nil), insp.ensuredVols...)
	insp.mu.Unlock()
	if len(removedVols) != 2 || removedVols[0] != "ado-data-slot-vol2-pg-data" || removedVols[1] != "ado-data-slot-vol2-redis-data" {
		t.Fatalf("expected --fresh-db to remove slot-vol2 scoped data volumes, got %v", removedVols)
	}
	if len(ensured2) != 6 || ensured2[4].name != "ado-data-slot-vol2-pg-data" || ensured2[5].name != "ado-data-slot-vol2-redis-data" {
		t.Fatalf("expected slot-vol2 scoped EnsureVolume calls, got %+v", ensured2)
	}

	// EnsureVolume failure aborts Acquire cleanly without calling Up.
	dcFail := &fakeDevcontainer{}
	inspFail := &fakeInspector{
		ensureVolFn: func(volumeName string) error {
			return contracts.NewError(contracts.ErrInternal, "disk full creating "+volumeName)
		},
	}
	mgrFail := lease.New(lease.Dependencies{
		StateDir:      stateDir,
		ProjectMgr:    project.NewManager(projectsRoot, stateDir),
		Gateway:       &fakeGateway{},
		Devcontainer:  dcFail,
		Auth:          auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
		DockerInspect: inspFail,
	})
	if _, err := mgrFail.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "vol-holder",
		SlotID:  "slot-vol-fail",
	}); !contracts.IsCode(err, contracts.ErrInternal) {
		t.Fatalf("expected ErrInternal on EnsureVolume failure, got %v", err)
	}
	if len(dcFail.upWS) != 0 {
		t.Fatalf("expected Devcontainer.Up not called after EnsureVolume failure, got %v", dcFail.upWS)
	}
}

func TestExecCwdResolutionDefaultWrappingAndEscapeRejection(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()
	projRoot := setupTestProject(t, projectsRoot, stateDir)

	dc := &fakeDevcontainer{}
	sched := &fakeScheduler{}
	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(projectsRoot, stateDir),
		Scheduler:    sched,
		Gateway:      &fakeGateway{},
		Devcontainer: dc,
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
	})

	// Single-repo slot (project "demo").
	acqProj, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "cwd-holder",
		SlotID:  "slot-cwd-proj",
	})
	if err != nil {
		t.Fatalf("Acquire project failed: %v", err)
	}

	// Inline slot.
	acqInline, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "cwd-holder",
		SlotID:     "slot-cwd-inline",
		InlineJSON: `{"image":"node:24.11-alpine3.22"}`,
	})
	if err != nil {
		t.Fatalf("Acquire inline failed: %v", err)
	}

	// 1. Relative cwd resolves against /workspaces.
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:     acqProj.SlotID,
		LeaseToken: acqProj.LeaseToken,
		Cwd:        "demo-app",
		Command:    []string{"pwd"},
	}); err != nil {
		t.Fatalf("relative cwd Exec failed: %v", err)
	}
	if dc.lastExecCwd != "/workspaces/demo-app" {
		t.Fatalf("expected cwd /workspaces/demo-app, got %q", dc.lastExecCwd)
	}
	if len(dc.lastExecCmd) != 1 || dc.lastExecCmd[0] != "pwd" {
		t.Fatalf("expected unwrapped command [pwd] for explicit cwd, got %v", dc.lastExecCmd)
	}

	// 2. "." resolves to /workspaces, and "/workspaces/sub" passes through cleaned.
	for _, tc := range []struct {
		in   string
		want string
	}{
		{".", "/workspaces"},
		{"/workspaces/sub/", "/workspaces/sub"},
		{"/workspaces", "/workspaces"},
	} {
		if _, err := mgr.Exec(ctx, contracts.ExecRequest{
			SlotID:     acqProj.SlotID,
			LeaseToken: acqProj.LeaseToken,
			Cwd:        tc.in,
			Command:    []string{"pwd"},
		}); err != nil {
			t.Fatalf("cwd %q Exec failed: %v", tc.in, err)
		}
		if dc.lastExecCwd != tc.want {
			t.Fatalf("cwd %q -> got %q, want %q", tc.in, dc.lastExecCwd, tc.want)
		}
	}

	// 3. Invalid cwd rejects with ERR_PATH_ESCAPE BEFORE entering Scheduler.AdmitExec.
	admitBefore := sched.admitCall
	for _, badCwd := range []string{
		"../etc",
		"sub/../../etc",
		"sub/../ok",
		"/etc",
		"/workspaces/../etc",
		"/workspaces-evil",
		`C:\temp`,
		"C:/workspaces",
		"bad\x00cwd",
	} {
		_, err := mgr.Exec(ctx, contracts.ExecRequest{
			SlotID:     acqProj.SlotID,
			LeaseToken: acqProj.LeaseToken,
			Cwd:        badCwd,
			Command:    []string{"pwd"},
		})
		if !contracts.IsCode(err, contracts.ErrPathEscape) {
			t.Fatalf("cwd %q: expected ERR_PATH_ESCAPE, got %v", badCwd, err)
		}
	}
	if sched.admitCall != admitBefore {
		t.Fatalf("invalid cwd must fail before Scheduler.AdmitExec (admit calls %d -> %d)", admitBefore, sched.admitCall)
	}

	// 4. Omitted and whitespace-only cwd on single-repo slot wraps command preferring /workspaces/demo then /workspaces.
	for _, blank := range []string{"", "   \t "} {
		if _, err := mgr.Exec(ctx, contracts.ExecRequest{
			SlotID:     acqProj.SlotID,
			LeaseToken: acqProj.LeaseToken,
			Cwd:        blank,
			Command:    []string{"echo", "hello"},
		}); err != nil {
			t.Fatalf("blank cwd %q Exec failed: %v", blank, err)
		}
		if dc.lastExecCwd != "" {
			t.Fatalf("expected empty cwd passed to Devcontainer.Exec for wrapped default, got %q", dc.lastExecCwd)
		}
		if len(dc.lastExecCmd) != 6 || dc.lastExecCmd[0] != "sh" || dc.lastExecCmd[1] != "-c" || dc.lastExecCmd[3] != "_" || dc.lastExecCmd[4] != "echo" || dc.lastExecCmd[5] != "hello" {
			t.Fatalf("unexpected wrapped command: %v", dc.lastExecCmd)
		}
		script := dc.lastExecCmd[2]
		if !stringsContain(script, "'/workspaces/demo'") || !stringsContain(script, "cd /workspaces") {
			t.Fatalf("expected /workspaces/demo and /workspaces fallback in wrapper script, got: %s", script)
		}
	}

	// 5. Omitted cwd on inline slot wraps command using /workspaces only (never /workspaces/workspace).
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:     acqInline.SlotID,
		LeaseToken: acqInline.LeaseToken,
		Command:    []string{"pwd"},
	}); err != nil {
		t.Fatalf("inline default cwd Exec failed: %v", err)
	}
	if dc.lastExecCwd != "" {
		t.Fatalf("expected empty cwd passed to Devcontainer.Exec for inline slot, got %q", dc.lastExecCwd)
	}
	if len(dc.lastExecCmd) != 5 || dc.lastExecCmd[0] != "sh" || dc.lastExecCmd[1] != "-c" || dc.lastExecCmd[4] != "pwd" {
		t.Fatalf("unexpected inline wrapped command: %v", dc.lastExecCmd)
	}
	inlineScript := dc.lastExecCmd[2]
	if stringsContain(inlineScript, "/workspaces/workspace") || !stringsContain(inlineScript, "cd /workspaces") {
		t.Fatalf("expected inline wrapper script to use /workspaces only, got: %s", inlineScript)
	}
}

type orderedLifecycleRecorder struct {
	mu     sync.Mutex
	events []string
}

func (o *orderedLifecycleRecorder) record(ev string) {
	o.mu.Lock()
	o.events = append(o.events, ev)
	o.mu.Unlock()
}

type lifecycleGateway struct {
	fakeGateway
	rec            *orderedLifecycleRecorder
	paused         []string
	resumed        []string
	resumeRecreate bool
}

func (g *lifecycleGateway) PauseGateway(_ context.Context, slotID string) error {
	g.mu.Lock()
	g.paused = append(g.paused, slotID)
	g.mu.Unlock()
	if g.rec != nil {
		g.rec.record("gateway.pause:" + slotID)
	}
	return nil
}

func (g *lifecycleGateway) ResumeGateway(_ context.Context, slotID string, allowedDomains []string, _ []contracts.PortSpec) (string, string, map[string]string, bool, error) {
	g.mu.Lock()
	g.resumed = append(g.resumed, slotID)
	recreate := g.resumeRecreate
	g.mu.Unlock()
	if g.rec != nil {
		g.rec.record("gateway.resume:" + slotID)
	}
	return "gw-" + slotID, "ado-net-" + slotID, map[string]string{"3000": "127.0.0.1:42999"}, recreate, nil
}

type lifecycleInspector struct {
	fakeInspector
	rec            *orderedLifecycleRecorder
	stoppedCtrs    []string
	stoppedSlots   []string
	startedSlots   []string
	startedCtrs    []string
	removedSlots   []string
	startErrByCtr  map[string]error
	sidecarRunning map[string]bool
}

func (i *lifecycleInspector) StopContainer(_ context.Context, id string) error {
	i.mu.Lock()
	i.stoppedCtrs = append(i.stoppedCtrs, id)
	if i.existingCtrs != nil {
		i.existingCtrs[id] = false
	}
	i.mu.Unlock()
	if i.rec != nil {
		i.rec.record("ctr.stop:" + id)
	}
	return nil
}

func (i *lifecycleInspector) StartContainer(_ context.Context, id string) error {
	i.mu.Lock()
	i.startedCtrs = append(i.startedCtrs, id)
	err := i.startErrByCtr[id]
	if err == nil && i.existingCtrs != nil {
		i.existingCtrs[id] = true
	}
	i.mu.Unlock()
	if i.rec != nil {
		i.rec.record("ctr.start:" + id)
	}
	return err
}

func (i *lifecycleInspector) StopSlotContainers(_ context.Context, slotID string) error {
	i.mu.Lock()
	i.stoppedSlots = append(i.stoppedSlots, slotID)
	for k := range i.sidecarRunning {
		i.sidecarRunning[k] = false
	}
	i.mu.Unlock()
	if i.rec != nil {
		i.rec.record("slot.stop:" + slotID)
	}
	return nil
}

func (i *lifecycleInspector) StartSlotContainers(_ context.Context, slotID string) error {
	i.mu.Lock()
	i.startedSlots = append(i.startedSlots, slotID)
	for k := range i.sidecarRunning {
		i.sidecarRunning[k] = true
	}
	i.mu.Unlock()
	if i.rec != nil {
		i.rec.record("slot.start:" + slotID)
	}
	return nil
}

func (i *lifecycleInspector) RemoveSlotContainers(_ context.Context, slotID string) error {
	i.mu.Lock()
	i.removedSlots = append(i.removedSlots, slotID)
	for k := range i.existingCtrs {
		i.existingCtrs[k] = false
	}
	for k := range i.sidecarRunning {
		i.sidecarRunning[k] = false
	}
	i.mu.Unlock()
	if i.rec != nil {
		i.rec.record("slot.remove:" + slotID)
	}
	return nil
}

func TestParkStopsDevcontainerAndGatewayAndResumeStartsGatewayFirst(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	rec := &orderedLifecycleRecorder{}
	gw := &lifecycleGateway{rec: rec}
	dc := &fakeDevcontainer{}
	insp := &lifecycleInspector{
		fakeInspector: fakeInspector{existingCtrs: map[string]bool{"ctr-slot-pk": true}},
		rec:           rec,
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:      stateDir,
		ProjectMgr:    project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:       gw,
		Devcontainer:  dc,
		Auth:          auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
		DockerInspect: insp,
	})

	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		SlotID:  "slot-pk",
	}); err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}

	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-pk", Holder: "h1", Reason: "pause"}); err != nil {
		t.Fatalf("Park failed: %v", err)
	}
	if len(gw.paused) != 1 || gw.paused[0] != "slot-pk" {
		t.Fatalf("expected gateway paused on Park, got %v", gw.paused)
	}
	if len(insp.stoppedCtrs) != 1 || insp.stoppedCtrs[0] != "ctr-slot-pk" {
		t.Fatalf("expected devcontainer stopped on Park, got %v", insp.stoppedCtrs)
	}

	// Resume must start gateway BEFORE starting the devcontainer.
	rec.mu.Lock()
	rec.events = nil
	rec.mu.Unlock()

	resumed, err := mgr.Resume(ctx, contracts.ResumeRequest{Target: "slot-pk", Holder: "h1"})
	if err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if !resumed.Reused || resumed.State != contracts.SlotStateActive {
		t.Fatalf("expected reused active slot on restart, got %+v", resumed)
	}

	rec.mu.Lock()
	events := append([]string(nil), rec.events...)
	rec.mu.Unlock()
	if len(events) < 3 || events[0] != "gateway.resume:slot-pk" || events[1] != "slot.start:slot-pk" || events[2] != "ctr.start:ctr-slot-pk" {
		t.Fatalf("expected gateway.resume -> slot.start -> ctr.start, got %v", events)
	}
}

func TestComposeSidecarsStopOnParkAndRestartOnResume(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	rec := &orderedLifecycleRecorder{}
	gw := &lifecycleGateway{rec: rec}
	dc := &fakeDevcontainer{}
	insp := &lifecycleInspector{
		fakeInspector:  fakeInspector{existingCtrs: map[string]bool{"ctr-slot-comp": true}},
		rec:            rec,
		sidecarRunning: map[string]bool{"slot-comp-db-1": true},
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:      stateDir,
		ProjectMgr:    project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:       gw,
		Devcontainer:  dc,
		Auth:          auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
		DockerInspect: insp,
	})

	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		SlotID:  "slot-comp",
	}); err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}

	// Park must stop primary, sidecars (db), and gateway.
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-comp", Holder: "h1", Reason: "pause-compose"}); err != nil {
		t.Fatalf("Park failed: %v", err)
	}
	if insp.sidecarRunning["slot-comp-db-1"] {
		t.Fatal("expected Compose sidecar slot-comp-db-1 to be stopped on Park")
	}
	if insp.existingCtrs["ctr-slot-comp"] {
		t.Fatal("expected primary container ctr-slot-comp to be stopped on Park")
	}
	if len(gw.paused) != 1 || gw.paused[0] != "slot-comp" {
		t.Fatalf("expected gateway paused on Park, got %v", gw.paused)
	}

	// Resume must start gateway, restart sidecars (db), and restart primary container.
	rec.mu.Lock()
	rec.events = nil
	rec.mu.Unlock()

	resumed, err := mgr.Resume(ctx, contracts.ResumeRequest{Target: "slot-comp", Holder: "h1"})
	if err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	if !resumed.Reused || resumed.State != contracts.SlotStateActive {
		t.Fatalf("expected reused active slot after Compose resume, got %+v", resumed)
	}
	if !insp.sidecarRunning["slot-comp-db-1"] {
		t.Fatal("expected Compose sidecar slot-comp-db-1 to be running after Resume")
	}
	if !insp.existingCtrs["ctr-slot-comp"] {
		t.Fatal("expected primary container ctr-slot-comp to be running after Resume")
	}
	rec.mu.Lock()
	events := append([]string(nil), rec.events...)
	rec.mu.Unlock()
	if len(events) < 3 || events[0] != "gateway.resume:slot-comp" || events[1] != "slot.start:slot-comp" || events[2] != "ctr.start:ctr-slot-comp" {
		t.Fatalf("expected gateway.resume -> slot.start -> ctr.start, got %v", events)
	}
}

func TestResumeRecreatesVanishedContainer(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	gw := &lifecycleGateway{}
	dc := &fakeDevcontainer{}
	insp := &lifecycleInspector{
		fakeInspector: fakeInspector{existingCtrs: map[string]bool{"ctr-slot-van": false}},
		startErrByCtr: map[string]error{"ctr-slot-van": contracts.NewError(contracts.ErrInternal, "No such container")},
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:      stateDir,
		ProjectMgr:    project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:       gw,
		Devcontainer:  dc,
		Auth:          auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
		DockerInspect: insp,
	})

	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		SlotID:  "slot-van",
	}); err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}

	upBefore := len(dc.upWS)
	resumed, err := mgr.Resume(ctx, contracts.ResumeRequest{Target: "slot-van", Holder: "h1"})
	if err != nil {
		t.Fatalf("Resume on vanished container failed: %v", err)
	}
	if len(dc.upWS) != upBefore+1 {
		t.Fatalf("expected Devcontainer.Up to recreate vanished container (up calls %d -> %d)", upBefore, len(dc.upWS))
	}
	if resumed.Reused {
		t.Fatalf("expected Reused=false when vanished container had to be recreated, got %+v", resumed)
	}
}

type ghInstallingGitOps struct {
	dynamicGitOps
	mu          sync.Mutex
	installedGH []string
	rec         *orderedLifecycleRecorder
}

func (g *ghInstallingGitOps) InstallSlotGH(_ context.Context, slotID string) error {
	g.mu.Lock()
	g.installedGH = append(g.installedGH, slotID)
	g.mu.Unlock()
	if g.rec != nil {
		g.rec.record("gh.install:" + slotID)
	}
	return nil
}

func TestResumeAndAcquireRecreateRemovesStaleSlotContainersBeforeUp(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	rec := &orderedLifecycleRecorder{}
	gw := &lifecycleGateway{rec: rec}
	dc := &fakeDevcontainer{
		onUp: func(slotID string) {
			rec.record("dc.up:" + slotID)
		},
	}
	insp := &lifecycleInspector{
		fakeInspector:  fakeInspector{existingCtrs: map[string]bool{"ctr-slot-rec": true}},
		rec:            rec,
		sidecarRunning: map[string]bool{"slot-rec-db-1": true},
	}
	gitSpy := &ghInstallingGitOps{
		dynamicGitOps: dynamicGitOps{
			initial: []contracts.RepoStatus{{Name: "sample-app", Path: "/workspaces/sample-app", Mode: contracts.RepoModeRW, Branch: "main"}},
			current: []contracts.RepoStatus{{Name: "sample-app", Path: "/workspaces/sample-app", Mode: contracts.RepoModeRW, Branch: "main"}},
		},
		rec: rec,
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:      stateDir,
		ProjectMgr:    project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:       gw,
		Devcontainer:  dc,
		Auth:          auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
		GitOps:        gitSpy,
		DockerInspect: insp,
	})

	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		SlotID:  "slot-rec",
	}); err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}

	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-rec", Holder: "h1", Reason: "pause"}); err != nil {
		t.Fatalf("Park failed: %v", err)
	}

	// Simulate gateway + network recreation on Resume: stale non-gateway containers
	// must be removed BEFORE Devcontainer.Up so @devcontainers/cli does not run
	// `docker start` on an old container referencing a deleted network ID.
	gw.resumeRecreate = true
	rec.mu.Lock()
	rec.events = nil
	rec.mu.Unlock()

	resumed, err := mgr.Resume(ctx, contracts.ResumeRequest{Target: "slot-rec", Holder: "h1"})
	if err != nil {
		t.Fatalf("Resume after gateway recreate failed: %v", err)
	}
	if resumed.Reused || resumed.State != contracts.SlotStateActive {
		t.Fatalf("expected active recreated slot on Resume, got %+v", resumed)
	}

	rec.mu.Lock()
	events := append([]string(nil), rec.events...)
	rec.mu.Unlock()
	if len(events) < 4 || events[0] != "gateway.resume:slot-rec" || events[1] != "slot.remove:slot-rec" || events[2] != "dc.up:slot-rec" || events[3] != "gh.install:slot-rec" {
		t.Fatalf("expected gateway.resume -> slot.remove -> dc.up -> gh.install on Resume recreate, got %v", events)
	}

	// Park again and verify warm-slot Acquire also removes stale containers before Up and installs ado-gh.
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-rec", Holder: "h1", Reason: "pause-2"}); err != nil {
		t.Fatalf("second Park failed: %v", err)
	}
	rec.mu.Lock()
	rec.events = nil
	rec.mu.Unlock()

	reacquired, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		SlotID:  "slot-rec",
	})
	if err != nil {
		t.Fatalf("warm Acquire after gateway recreate failed: %v", err)
	}
	if reacquired.SlotID != "slot-rec" || reacquired.State != contracts.SlotStateActive {
		t.Fatalf("unexpected warm Acquire response: %+v", reacquired)
	}

	rec.mu.Lock()
	acqEvents := append([]string(nil), rec.events...)
	rec.mu.Unlock()
	if len(acqEvents) < 4 || acqEvents[0] != "gateway.resume:slot-rec" || acqEvents[1] != "slot.remove:slot-rec" || acqEvents[2] != "dc.up:slot-rec" || acqEvents[3] != "gh.install:slot-rec" {
		t.Fatalf("expected gateway.resume -> slot.remove -> dc.up -> gh.install on warm Acquire recreate, got %v", acqEvents)
	}
}

type dynamicGitOps struct {
	mu      sync.Mutex
	initial []contracts.RepoStatus
	current []contracts.RepoStatus
}

func (g *dynamicGitOps) SetupSlotRepos(context.Context, string, string, []contracts.AdditionalRepoSpec, string) ([]contracts.RepoStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]contracts.RepoStatus(nil), g.initial...), nil
}

func (g *dynamicGitOps) InspectSlotRepos(context.Context, string, []contracts.RepoStatus, string) ([]contracts.RepoStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]contracts.RepoStatus(nil), g.current...), nil
}

func (g *dynamicGitOps) ResetWarmSlot(context.Context, string, []contracts.RepoStatus) error {
	return nil
}

func (g *dynamicGitOps) VerifyDelivered(context.Context, string, []contracts.RepoStatus, string) (bool, []contracts.RepoStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return true, append([]contracts.RepoStatus(nil), g.current...), nil
}

func TestStatusRefreshesLiveRepoState(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	gops := &dynamicGitOps{
		initial: []contracts.RepoStatus{{
			Name:    "demo",
			Path:    "/workspaces/demo",
			Mode:    contracts.RepoModeRW,
			Branch:  "main",
			HeadSHA: "aaa111",
			Dirty:   false,
		}},
		current: []contracts.RepoStatus{{
			Name:      "demo",
			Path:      "/workspaces/demo",
			Mode:      contracts.RepoModeRW,
			Branch:    "feat-live",
			HeadSHA:   "bbb222",
			Dirty:     true,
			Untracked: 2,
			Ahead:     1,
			Behind:    0,
		}},
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:      &fakeGateway{},
		Devcontainer: &fakeDevcontainer{},
		GitOps:       gops,
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
	})

	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		SlotID:  "slot-st",
	}); err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}

	slots, _, err := mgr.Status(ctx, "")
	if err != nil || len(slots) != 1 {
		t.Fatalf("Status failed: len=%d err=%v", len(slots), err)
	}
	if len(slots[0].Repos) != 1 {
		t.Fatalf("expected 1 repo in status, got %+v", slots[0].Repos)
	}
	r := slots[0].Repos[0]
	if r.HeadSHA != "bbb222" || !r.Dirty || r.Untracked != 2 || r.Ahead != 1 || r.Branch != "feat-live" {
		t.Fatalf("expected refreshed live git state in Status, got %+v", r)
	}

	// GetSlot must also reflect the refreshed state (used by operator ListLeases).
	rec, ok := mgr.GetSlot("slot-st")
	if !ok || len(rec.Repos) != 1 || rec.Repos[0].HeadSHA != "bbb222" || !rec.Repos[0].Dirty {
		t.Fatalf("expected GetSlot to reflect refreshed git state, got %+v", rec)
	}
}

func TestReconcileStartupIsolatesInstances(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	insp := &fakeInspector{
		existingCtrs: map[string]bool{},
		labeledCtrs: []lease.LabeledContainer{
			{ID: "ctr-orphan-mine", SlotID: "slot-orphan-mine", InstanceID: "inst-test"},
			{ID: "ctr-live-other", SlotID: "slot-live-other", InstanceID: "inst-prod"},
		},
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:      stateDir,
		InstanceID:    "inst-test",
		Gateway:       &fakeGateway{},
		Devcontainer:  &fakeDevcontainer{},
		DockerInspect: insp,
	})

	if err := mgr.ReconcileStartup(ctx); err != nil {
		t.Fatalf("ReconcileStartup failed: %v", err)
	}

	var removedMine, removedOther bool
	for _, id := range insp.removedCtrs {
		if id == "ctr-orphan-mine" {
			removedMine = true
		}
		if id == "ctr-live-other" {
			removedOther = true
		}
	}
	if !removedMine || removedOther {
		t.Fatalf("expected only own instance orphan removed (mine=%v other=%v removed=%v)", removedMine, removedOther, insp.removedCtrs)
	}

	// EnsureVolume must attach ado.instance label for this instance.
	projRoot := setupTestProject(t, t.TempDir(), stateDir)
	mgr2 := lease.New(lease.Dependencies{
		StateDir:      stateDir,
		InstanceID:    "inst-test",
		ProjectMgr:    project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:       &fakeGateway{},
		Devcontainer:  &fakeDevcontainer{},
		Auth:          auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
		DockerInspect: insp,
	})
	if _, err := mgr2.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		SlotID:  "slot-vol-iso",
	}); err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	foundVolLabel := false
	for _, v := range insp.ensuredVols {
		if v.name == "ado-ws-slot-vol-iso" && v.labels[contracts.InstanceLabelKey] == "inst-test" {
			foundVolLabel = true
		}
	}
	if !foundVolLabel {
		t.Fatalf("expected workspace volume to carry %s=inst-test, got %+v", contracts.InstanceLabelKey, insp.ensuredVols)
	}
}

type spyGitOps struct {
	mu                sync.Mutex
	setupRemoteUser   string
	setupToken        string
	inspectRemoteUser string
	repos             []contracts.RepoStatus
}

func (s *spyGitOps) SetupSlotRepos(ctx context.Context, _ string, _ string, _ []contracts.AdditionalRepoSpec, token string) ([]contracts.RepoStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setupRemoteUser = contracts.RemoteUserFromContext(ctx)
	s.setupToken = token
	return append([]contracts.RepoStatus(nil), s.repos...), nil
}

func (s *spyGitOps) InspectSlotRepos(ctx context.Context, _ string, repos []contracts.RepoStatus, _ string) ([]contracts.RepoStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inspectRemoteUser = contracts.RemoteUserFromContext(ctx)
	return repos, nil
}

func (s *spyGitOps) ResetWarmSlot(context.Context, string, []contracts.RepoStatus) error { return nil }
func (s *spyGitOps) VerifyDelivered(_ context.Context, _ string, repos []contracts.RepoStatus, _ string) (bool, []contracts.RepoStatus, error) {
	return true, repos, nil
}

type spyAuth struct {
	mu               sync.Mutex
	mintCalls        int
	mintToken        string
	provisionedUsers []string
}

func (a *spyAuth) ValidateIdentity(context.Context, string) (string, string, contracts.AuthMode, error) {
	return "Agent", "agent@example.com", contracts.AuthModeToken, nil
}
func (a *spyAuth) ResolveAuthConfig(context.Context, string, string) (*contracts.ProjectAuthConfig, error) {
	return &contracts.ProjectAuthConfig{GitUserName: "Agent", GitUserEmail: "agent@example.com", AuthMode: contracts.AuthModeToken}, nil
}
func (a *spyAuth) UnlockRAM(context.Context, contracts.SecretKind, string, string) error { return nil }
func (a *spyAuth) IsRAMUnlocked(contracts.SecretKind, string) bool                       { return true }
func (a *spyAuth) MintGitToken(context.Context, string, string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mintCalls++
	return a.mintToken, nil
}
func (a *spyAuth) ProvisionSigningKey(_ context.Context, _, _, _ string, remoteUser string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.provisionedUsers = append(a.provisionedUsers, remoteUser)
	return "ssh-ed25519 AAAA", nil
}
func (a *spyAuth) DoctorLive(context.Context, string, string) (*contracts.DoctorCheck, error) {
	return &contracts.DoctorCheck{Status: "ok"}, nil
}

type remoteUserDevcontainer struct {
	fakeDevcontainer
	detectedUser string
}

func (r *remoteUserDevcontainer) Exec(ctx context.Context, slotID string, cwd string, cmd []string, env map[string]string) (int, string, string, error) {
	if len(cmd) == 2 && cmd[0] == "id" && cmd[1] == "-un" {
		return 0, r.detectedUser + "\n", "", nil
	}
	return r.fakeDevcontainer.Exec(ctx, slotID, cwd, cmd, env)
}

type spyGatewayGitController struct {
	fakeGateway
	provider     gateway.GitTokenProvider
	brokerSlots  map[string]bool
	updatedRules map[string][]gateway.GitRepoRule
}

func (g *spyGatewayGitController) SetGitTokenProvider(fn gateway.GitTokenProvider) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.provider = fn
}
func (g *spyGatewayGitController) EnsureTokenBroker(slotID string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.brokerSlots == nil {
		g.brokerSlots = map[string]bool{}
	}
	g.brokerSlots[slotID] = true
	return "/tmp/" + slotID + ".sock", nil
}
func (g *spyGatewayGitController) StopTokenBroker(slotID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.brokerSlots, slotID)
}
func (g *spyGatewayGitController) UpdateGitRepos(_ context.Context, slotID string, repos []gateway.GitRepoRule) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.updatedRules == nil {
		g.updatedRules = map[string][]gateway.GitRepoRule{}
	}
	g.updatedRules[slotID] = append([]gateway.GitRepoRule(nil), repos...)
	return nil
}

func TestAcquireRemoteUserFallbackTokenMintAndGatewayGitPolicy(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := setupTestProject(t, t.TempDir(), stateDir)

	gw := &spyGatewayGitController{}
	dc := &remoteUserDevcontainer{detectedUser: "devuser"}
	au := &spyAuth{mintToken: "ghp_freshMintToken12345"}
	goSpy := &spyGitOps{
		repos: []contracts.RepoStatus{
			{
				Name:      filepath.Base(projRoot),
				Path:      "/workspaces/" + filepath.Base(projRoot),
				Mode:      contracts.RepoModeRW,
				Branch:    "main",
				HasRemote: true,
				RemoteURL: "https://github.com/acme/sample-app.git",
			},
			{
				Name:      "shared-lib",
				Path:      "/workspaces/shared-lib",
				Mode:      contracts.RepoModeRO,
				Branch:    "main",
				HasRemote: true,
				RemoteURL: "https://github.com/acme/shared-lib.git",
			},
		},
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
		Gateway:      gw,
		Devcontainer: dc,
		Auth:         au,
		GitOps:       goSpy,
	})

	resp, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "agent-a",
		SlotID:  "slot-ru-1",
	})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}

	// 1. Effective remoteUser detected via `id -un` propagated to SetupSlotRepos, ProvisionSigningKey, and LeaseRecord.
	goSpy.mu.Lock()
	if goSpy.setupRemoteUser != "devuser" {
		t.Fatalf("SetupSlotRepos remoteUser = %q, want devuser", goSpy.setupRemoteUser)
	}
	if goSpy.setupToken != "ghp_freshMintToken12345" {
		t.Fatalf("SetupSlotRepos token = %q, want ghp_freshMintToken12345", goSpy.setupToken)
	}
	goSpy.mu.Unlock()

	au.mu.Lock()
	if len(au.provisionedUsers) != 1 || au.provisionedUsers[0] != "devuser" {
		t.Fatalf("ProvisionSigningKey remoteUsers = %v, want [devuser]", au.provisionedUsers)
	}
	au.mu.Unlock()

	rec, ok := mgr.GetSlot(resp.SlotID)
	if !ok || rec.RemoteUser != "devuser" {
		t.Fatalf("LeaseRecord.RemoteUser = %q, want devuser", rec.RemoteUser)
	}

	// 2. Status -> InspectSlotRepos propagates persisted RemoteUser via context.
	if _, _, err := mgr.Status(ctx, ""); err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	goSpy.mu.Lock()
	if goSpy.inspectRemoteUser != "devuser" {
		t.Fatalf("InspectSlotRepos remoteUser = %q, want devuser", goSpy.inspectRemoteUser)
	}
	goSpy.mu.Unlock()

	// 3. Gateway git policy synced with rw/ro rules and GitTokenProvider wired to mint fresh slot tokens.
	gw.mu.Lock()
	rules := gw.updatedRules[resp.SlotID]
	provider := gw.provider
	gw.mu.Unlock()
	if len(rules) != 2 || rules[0].Owner != "acme" || rules[0].Repo != "sample-app" || rules[0].Mode != contracts.RepoModeRW || rules[1].Repo != "shared-lib" || rules[1].Mode != contracts.RepoModeRO {
		t.Fatalf("unexpected gateway git rules: %+v", rules)
	}
	if provider == nil {
		t.Fatal("expected GitTokenProvider to be wired on gateway")
	}
	tok, err := provider(ctx, resp.SlotID)
	if err != nil || tok != "ghp_freshMintToken12345" {
		t.Fatalf("provider(%s) = (%q, %v), want ghp_freshMintToken12345", resp.SlotID, tok, err)
	}
}

func runLeaseGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	fullArgs := args
	for i := 0; i < len(args); i++ {
		if (args[i] == "-c" || args[i] == "-C") && i+1 < len(args) {
			i++
		} else if args[i] == "commit" {
			fullArgs = append([]string{"-c", "commit.gpgsign=false"}, args...)
			break
		} else if !strings.HasPrefix(args[i], "-") {
			break
		}
	}
	cmd := exec.Command("git", fullArgs...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestM3AConflictConfigSourceMissingAndSecurityPreflight(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	gw := &fakeGateway{}
	dc := &fakeDevcontainer{}
	sched := scheduler.New(scheduler.Config{
		PoolLimitBytes: 8 << 30,
		PoolCPULimit:   2.0,
		CgroupRoot:     t.TempDir(),
	})

	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		Scheduler:    sched,
		Gateway:      gw,
		Devcontainer: dc,
	})

	// 1. Simultaneous inline_json and devcontainer_files rejected with ErrInvalidArgument.
	_, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:            "h1",
		InlineJSON:        `{"image":"alpine:3.20"}`,
		DevcontainerFiles: map[string]string{"devcontainer.json": `{"image":"alpine:3.20"}`},
	})
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT for simultaneous inline_json and devcontainer_files, got %v", err)
	}

	// 2. Invalid config_source rejected with ErrInvalidArgument.
	_, err = mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:       "h1",
		InlineJSON:   `{"image":"alpine:3.20"}`,
		ConfigSource: contracts.ConfigSourceMode("bogus"),
	})
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT for invalid config_source, got %v", err)
	}

	// 3. Forbidden secrets, path traversal, and plaintext token in Dockerfile rejected BEFORE gateway/container.
	badCases := []struct {
		name  string
		files map[string]string
		code  contracts.ErrorCode
	}{
		{"agent.env", map[string]string{"devcontainer.json": `{"image":"alpine:3.20"}`, "agent-devcontainer/agent.env": "GH_TOKEN=x"}, contracts.ErrConfigValidation},
		{"dot.env", map[string]string{"devcontainer.json": `{"image":"alpine:3.20"}`, ".env": "A=1"}, contracts.ErrConfigValidation},
		{"foo.env", map[string]string{"devcontainer.json": `{"image":"alpine:3.20"}`, "foo.env": "A=1"}, contracts.ErrConfigValidation},
		{"pem", map[string]string{"devcontainer.json": `{"image":"alpine:3.20"}`, "cert.pem": "x"}, contracts.ErrConfigValidation},
		{"key", map[string]string{"devcontainer.json": `{"image":"alpine:3.20"}`, "priv.key": "x"}, contracts.ErrConfigValidation},
		{"traversal", map[string]string{"../escape": "x", "devcontainer.json": `{"image":"alpine:3.20"}`}, contracts.ErrPathEscape},
		{"absolute", map[string]string{"/abs/file": "x", "devcontainer.json": `{"image":"alpine:3.20"}`}, contracts.ErrPathEscape},
		{"dockerfile_token", map[string]string{"devcontainer.json": `{"image":"alpine:3.20"}`, "Dockerfile": "ENV TOKEN=ghp_SecretToken1234567890\n"}, contracts.ErrConfigValidation},
		{"standalone_context_escape", map[string]string{"devcontainer.json": `{"build":{"context":"..","dockerfile":"Dockerfile"}}`, "Dockerfile": "FROM alpine:3.20\n"}, contracts.ErrPathEscape},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, bErr := mgr.Acquire(ctx, contracts.AcquireRequest{
				Holder:            "h1",
				DevcontainerFiles: tc.files,
			})
			if !contracts.IsCode(bErr, tc.code) {
				t.Fatalf("%s: expected %s, got %v", tc.name, tc.code, bErr)
			}
		})
	}

	// 4. Missing .devcontainer/ (both local and remote) fails immediately with ERR_DEVCONTAINER_MISSING (no fallback image).
	emptyProj := t.TempDir()
	_, err = mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: emptyProj,
		Holder:  "h1",
	})
	if !contracts.IsCode(err, contracts.ErrDevcontainerMissing) {
		t.Fatalf("expected ERR_DEVCONTAINER_MISSING for empty repo, got %v", err)
	}
	ee, _ := contracts.AsEngineError(err)
	if ee.Hint == "" {
		t.Fatal("expected actionable hint on ERR_DEVCONTAINER_MISSING")
	}

	// config_source=local without local devcontainer_files fails with ERR_DEVCONTAINER_MISSING.
	projWithRemote := setupTestProject(t, t.TempDir(), stateDir)
	_, err = mgr.Acquire(ctx, contracts.AcquireRequest{
		Project:      projWithRemote,
		Holder:       "h1",
		ConfigSource: contracts.ConfigSourceLocal,
	})
	if !contracts.IsCode(err, contracts.ErrDevcontainerMissing) {
		t.Fatalf("expected ERR_DEVCONTAINER_MISSING for config_source=local without devcontainer_files, got %v", err)
	}

	// 5. Scheduler preflight on local devcontainer_files rejects exceeding CPU BEFORE gateway/Up.
	_, err = mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder: "h1",
		DevcontainerFiles: map[string]string{
			"devcontainer.json": `{"image":"alpine:3.20","hostRequirements":{"cpus":4}}`,
		},
	})
	if !contracts.IsCode(err, contracts.ErrSlotExceedsPoolCPU) {
		t.Fatalf("expected ERR_SLOT_EXCEEDS_POOL_CPU, got %v", err)
	}
	if len(gw.started) != 0 || len(dc.upWS) != 0 {
		t.Fatalf("expected zero gateway/container starts on preflight failures, gw=%v up=%v", gw.started, dc.upWS)
	}

	// 6. Valid standalone devcontainer_files (no project) forces ephemeral=true and local-<sha> label.
	acqLocal, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder: "h1",
		SlotID: "slot-standalone-local",
		DevcontainerFiles: map[string]string{
			"devcontainer.json": `{"build":{"context":".","dockerfile":"Dockerfile"}}`,
			"Dockerfile":        "FROM alpine:3.20\n",
		},
	})
	if err != nil {
		t.Fatalf("standalone devcontainer_files Acquire failed: %v", err)
	}
	if !acqLocal.Ephemeral || !strings.HasPrefix(acqLocal.ProjectLabel, "local-") || acqLocal.DevcontainerSource != "local" || acqLocal.DevcontainerSHA256 == "" || acqLocal.DiffersFromRemote != nil {
		t.Fatalf("unexpected standalone local AcquireResponse: %+v", acqLocal)
	}
}

func TestM3AConfigSourceSelectionDiffersFromRemoteAndWarmSlotReuse(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()
	projRoot := setupTestProject(t, projectsRoot, stateDir)

	// Normalize remote .devcontainer/ so we know exact files (including legacy agent.env which must be ignored in remoteSHA).
	dcDir := filepath.Join(projRoot, ".devcontainer")
	_ = os.RemoveAll(dcDir)
	if err := os.MkdirAll(filepath.Join(dcDir, "agent-devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	remoteDCJSON := `{"build":{"context":".","dockerfile":"Dockerfile"}}`
	remoteDockerfile := "FROM alpine:3.20\nRUN echo remote-v1\n"
	if err := os.WriteFile(filepath.Join(dcDir, "devcontainer.json"), []byte(remoteDCJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dcDir, "Dockerfile"), []byte(remoteDockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dcDir, "agent-devcontainer", "agent.env"), []byte("GIT_USER_NAME=Dev\nGIT_USER_EMAIL=dev@example.com\nFORGE_AUTH=token\nFORGE_SECRET_SOURCE=file\nGH_TOKEN=ghp_SecretProjectTok123\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dc := &fakeDevcontainer{}
	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(projectsRoot, stateDir),
		Gateway:      &fakeGateway{},
		Devcontainer: dc,
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
	})

	// 1. Auto with identical local files -> differs_from_remote == false (legacy agent.env ignored).
	acqSame, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		SlotID:  "slot-same",
		DevcontainerFiles: map[string]string{
			"devcontainer.json": remoteDCJSON,
			"Dockerfile":        remoteDockerfile,
		},
	})
	if err != nil {
		t.Fatalf("Acquire identical local failed: %v", err)
	}
	if acqSame.DevcontainerSource != "local" || acqSame.DiffersFromRemote == nil || *acqSame.DiffersFromRemote {
		t.Fatalf("expected local with differs_from_remote=false, got %+v", acqSame)
	}

	// 2. Park slot-same, then acquire with edited Dockerfile -> must NOT reuse stale parked slot!
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-same", Holder: "h1"}); err != nil {
		t.Fatal(err)
	}
	acqDiff, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		DevcontainerFiles: map[string]string{
			"devcontainer.json": remoteDCJSON,
			"Dockerfile":        "FROM alpine:3.20\nRUN echo local-v2\n",
		},
	})
	if err != nil {
		t.Fatalf("Acquire modified local failed: %v", err)
	}
	if acqDiff.Reused || acqDiff.SlotID == "slot-same" {
		t.Fatalf("expected stale parked slot NOT to be reused on Dockerfile change, got %+v", acqDiff)
	}
	if acqDiff.DevcontainerSource != "local" || acqDiff.DiffersFromRemote == nil || !*acqDiff.DiffersFromRemote {
		t.Fatalf("expected local with differs_from_remote=true, got %+v", acqDiff)
	}
	if acqDiff.DevcontainerSHA256 == acqSame.DevcontainerSHA256 {
		t.Fatal("expected updated devcontainer_sha256 after Dockerfile edit")
	}

	// 3. Park acqDiff, update remote Dockerfile to match local-v2, and re-acquire with same local-v2 -> reuses warm slot and updates DiffersFromRemote to false!
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: acqDiff.SlotID, Holder: "h1"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dcDir, "Dockerfile"), []byte("FROM alpine:3.20\nRUN echo local-v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	acqReused, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		SlotID:  acqDiff.SlotID,
		DevcontainerFiles: map[string]string{
			"devcontainer.json": remoteDCJSON,
			"Dockerfile":        "FROM alpine:3.20\nRUN echo local-v2\n",
		},
	})
	if err != nil {
		t.Fatalf("warm reuse Acquire failed: %v", err)
	}
	if !acqReused.Reused || acqReused.SlotID != acqDiff.SlotID {
		t.Fatalf("expected warm slot %s reused, got %+v", acqDiff.SlotID, acqReused)
	}
	if acqReused.DiffersFromRemote == nil || *acqReused.DiffersFromRemote {
		t.Fatalf("expected DiffersFromRemote updated to false on reuse, got %+v", acqReused.DiffersFromRemote)
	}

	// 4. config_source=remote ignores differing local devcontainer_files and omits DiffersFromRemote.
	acqRemote, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project:      projRoot,
		Holder:       "h2",
		SlotID:       "slot-remote-only",
		ConfigSource: contracts.ConfigSourceRemote,
		DevcontainerFiles: map[string]string{
			"devcontainer.json": remoteDCJSON,
			"Dockerfile":        "FROM alpine:3.20\nRUN echo ignored-local\n",
		},
	})
	if err != nil {
		t.Fatalf("config_source=remote Acquire failed: %v", err)
	}
	if acqRemote.DevcontainerSource != "remote" || acqRemote.DiffersFromRemote != nil {
		t.Fatalf("expected remote source with nil DiffersFromRemote, got %+v", acqRemote)
	}
}

func TestM3ASnapshotBuildSymlinkStripCleanupAndUnbornHEAD(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()
	projRoot := setupTestProject(t, projectsRoot, stateDir)

	// Commit app.txt and (on POSIX) a symlink escaping to /etc/passwd into HEAD.
	if err := os.WriteFile(filepath.Join(projRoot, "app.txt"), []byte("from-head\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runLeaseGit(t, projRoot, "add", "app.txt")
	if runtime.GOOS != "windows" {
		if err := os.Symlink("/etc/passwd", filepath.Join(projRoot, "escape-link")); err != nil {
			t.Fatal(err)
		}
		runLeaseGit(t, projRoot, "add", "escape-link")
	}
	runLeaseGit(t, projRoot, "-c", "user.name=Dev", "-c", "user.email=dev@example.com", "commit", "-m", "add app and symlink")

	snapshotDir := filepath.Join(stateDir, "generated", "slot-snap-ok", "snapshot")
	sawSnapshotDuringUp := false
	sawAppTxt := false
	sawNewDockerfile := false
	sawSymlink := false

	dc := &fakeDevcontainer{
		onUp: func(slotID string) {
			if slotID != "slot-snap-ok" {
				return
			}
			if _, err := os.Stat(snapshotDir); err == nil {
				sawSnapshotDuringUp = true
			}
			if raw, err := os.ReadFile(filepath.Join(snapshotDir, "app.txt")); err == nil && string(raw) == "from-head\n" {
				sawAppTxt = true
			}
			if raw, err := os.ReadFile(filepath.Join(snapshotDir, ".devcontainer", "Dockerfile")); err == nil && strings.Contains(string(raw), "local-context-build") {
				sawNewDockerfile = true
			}
			if _, err := os.Lstat(filepath.Join(snapshotDir, "escape-link")); err == nil {
				sawSymlink = true
			}
		},
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(projectsRoot, stateDir),
		Gateway:      &fakeGateway{},
		Devcontainer: dc,
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
	})

	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "snap-holder",
		SlotID:  "slot-snap-ok",
		DevcontainerFiles: map[string]string{
			"devcontainer.json": `{"build":{"context":"..","dockerfile":"Dockerfile"}}`,
			"Dockerfile":        "FROM alpine:3.20\n# local-context-build\n",
		},
	})
	if err != nil {
		t.Fatalf("snapshot Acquire failed: %v", err)
	}
	if acq.DevcontainerSource != "local" {
		t.Fatalf("expected devcontainer_source=local, got %q", acq.DevcontainerSource)
	}
	if !sawSnapshotDuringUp || !sawAppTxt || !sawNewDockerfile {
		t.Fatalf("snapshot missing expected contents during Up (exists=%v app=%v df=%v)", sawSnapshotDuringUp, sawAppTxt, sawNewDockerfile)
	}
	if sawSymlink {
		t.Fatal("symlink from HEAD must be skipped and never planted in snapshot/")
	}
	if _, err := os.Stat(snapshotDir); !os.IsNotExist(err) {
		t.Fatalf("snapshot directory must be deleted after Acquire completes, stat err=%v", err)
	}

	// Verify snapshot/ is also cleaned up when Devcontainer.Up fails.
	upFailDC := &fakeDevcontainer{upBlockCh: make(chan struct{})}
	failMgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(projectsRoot, stateDir),
		Gateway:      &fakeGateway{},
		Devcontainer: upFailDC,
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
	})
	cctx, cancel := context.WithCancel(ctx)
	upFailDC.upStartedCh = make(chan struct{}, 1)
	errCh := make(chan error, 1)
	go func() {
		_, aErr := failMgr.Acquire(cctx, contracts.AcquireRequest{
			Project: projRoot,
			Holder:  "snap-fail",
			SlotID:  "slot-snap-fail",
			DevcontainerFiles: map[string]string{
				"devcontainer.json": `{"build":{"context":"..","dockerfile":"Dockerfile"}}`,
				"Dockerfile":        "FROM alpine:3.20\n",
			},
		})
		errCh <- aErr
	}()
	<-upFailDC.upStartedCh
	cancel()
	<-errCh
	if _, err := os.Stat(filepath.Join(stateDir, "generated", "slot-snap-fail", "snapshot")); !os.IsNotExist(err) {
		t.Fatalf("snapshot directory must be deleted on aborted Up, stat err=%v", err)
	}

	// Verify unborn HEAD (empty git repo with 0 commits) with devcontainer_files succeeds cleanly.
	unbornDir := filepath.Join(projectsRoot, "unborn-repo")
	if err := os.MkdirAll(filepath.Join(unbornDir, ".devcontainer", "agent-devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	runLeaseGit(t, unbornDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(unbornDir, ".devcontainer", "agent-devcontainer", "agent.env"), []byte("GIT_USER_NAME=Dev\nGIT_USER_EMAIL=dev@example.com\nFORGE_AUTH=token\nFORGE_SECRET_SOURCE=file\nGH_TOKEN=ghp_SecretProjectTok123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unbornAcq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: unbornDir,
		Holder:  "unborn-holder",
		SlotID:  "slot-unborn",
		DevcontainerFiles: map[string]string{
			"devcontainer.json": `{"build":{"context":"..","dockerfile":"Dockerfile"}}`,
			"Dockerfile":        "FROM alpine:3.20\n",
		},
	})
	if err != nil {
		t.Fatalf("unborn HEAD Acquire with devcontainer_files failed: %v", err)
	}
	if unbornAcq.DevcontainerSource != "local" {
		t.Fatalf("expected devcontainer_source=local for unborn HEAD, got %+v", unbornAcq)
	}
}

type clonerStub struct {
	id          *contracts.ProjectIdentity
	ensureErr   error
	gotRef      string
	gotHint     string
	resolveFail error
}

func (c *clonerStub) ResolveIdentity(context.Context, string) (*contracts.ProjectIdentity, error) {
	if c.resolveFail != nil {
		return nil, c.resolveFail
	}
	return c.id, nil
}
func (c *clonerStub) Init(context.Context, contracts.InitRequest) (*contracts.InitResponse, error) {
	return nil, nil
}
func (c *clonerStub) Create(context.Context, contracts.ProjectCreateRequest) (*contracts.ProjectCreateResponse, error) {
	return nil, nil
}
func (c *clonerStub) Sync(context.Context, contracts.ProjectSyncRequest) (*contracts.ProjectSyncResponse, error) {
	return nil, nil
}
func (c *clonerStub) SetRemote(context.Context, contracts.SetRemoteRequest) (*contracts.SetRemoteResponse, error) {
	return nil, nil
}
func (c *clonerStub) Clone(context.Context, contracts.ProjectCloneRequest) (*contracts.ProjectCloneResponse, error) {
	return nil, nil
}
func (c *clonerStub) EnsureRepo(_ context.Context, projectRef string, remoteHint string) (*contracts.ProjectIdentity, error) {
	c.gotRef = projectRef
	c.gotHint = remoteHint
	if c.ensureErr != nil {
		return nil, c.ensureErr
	}
	return c.id, nil
}

type gitIdentityCapturingGitOps struct {
	spyGitOps
	setupGitName  string
	setupGitEmail string
}

func (g *gitIdentityCapturingGitOps) SetupSlotRepos(ctx context.Context, slotID string, repoRoot string, additional []contracts.AdditionalRepoSpec, token string) ([]contracts.RepoStatus, error) {
	g.mu.Lock()
	g.setupGitName, g.setupGitEmail = contracts.GitIdentityFromContext(ctx)
	g.mu.Unlock()
	return g.spyGitOps.SetupSlotRepos(ctx, slotID, repoRoot, additional, token)
}

func TestM3AEnsureRepoRAMPreflightGitIdentityAndAuthLockedMapping(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := filepath.Join(t.TempDir(), "profile-app")
	if err := os.MkdirAll(filepath.Join(projRoot, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projRoot, ".devcontainer", "devcontainer.json"), []byte(`{"image":"alpine:3.20"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	runLeaseGit(t, projRoot, "init", "-b", "main")
	runLeaseGit(t, projRoot, "remote", "add", "origin", "https://github.com/acme/profile-app.git")

	// Profile-only identity (no agent.env) with RAM forge + RAM signing keys.
	profilesJSON := `{
  "version": 1,
  "profiles": [
    {
      "pattern": "github.com/acme/*",
      "git_user_name": "Profile Agent",
      "git_user_email": "profile@example.com",
      "forge_auth": "token",
      "forge_secret_source": "ram",
      "forge_secret_key": "acme-forge",
      "git_signing_source": "ram",
      "git_signing_key": "acme-sign"
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(stateDir, "profiles.json"), []byte(profilesJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	authMgr := auth.New(auth.Config{
		StateDir:   stateDir,
		DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil },
	})
	cloner := &clonerStub{
		id: &contracts.ProjectIdentity{
			ProjectKey:    "abcd1234",
			ProjectLabel:  "profile-app",
			CanonicalRoot: projRoot,
			BaseName:      "profile-app",
		},
		resolveFail: errors.New("ResolveIdentity must not be called when ProjectCloner is implemented"),
	}
	gw := &spyGatewayGitController{}
	dc := &fakeDevcontainer{}
	gops := &gitIdentityCapturingGitOps{
		spyGitOps: spyGitOps{
			repos: []contracts.RepoStatus{{
				Name:      "profile-app",
				Path:      "/workspaces/profile-app",
				Mode:      contracts.RepoModeRW,
				Branch:    "main",
				HasRemote: true,
				RemoteURL: "https://github.com/acme/profile-app.git",
			}},
		},
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   cloner,
		Gateway:      gw,
		Devcontainer: dc,
		Auth:         authMgr,
		GitOps:       gops,
	})

	// 1. EnsureRepo ErrAuthLocked mapped to ERR_RAM_LOCKED.
	cloner.ensureErr = contracts.NewError(contracts.ErrAuthLocked, `RAM forge secret "acme-forge" is locked`).WithLocation("", 0, "acme-forge")
	_, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project:           "acme/profile-app",
		ProjectRemoteHint: "https://github.com/acme/profile-app.git",
		Holder:            "h1",
	})
	if !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED from EnsureRepo, got %v", err)
	}
	if cloner.gotRef != "acme/profile-app" || cloner.gotHint != "https://github.com/acme/profile-app.git" {
		t.Fatalf("EnsureRepo got (%q, %q)", cloner.gotRef, cloner.gotHint)
	}
	cloner.ensureErr = nil

	// 2. Forge RAM key locked -> preflight fails BEFORE gateway/Up.
	_, err = mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/profile-app", Holder: "h1"})
	if !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED when forge RAM key locked, got %v", err)
	}
	ee, _ := contracts.AsEngineError(err)
	if ee.Key != "acme-forge" || !strings.Contains(ee.Hint, "auth-unlock --key acme-forge") {
		t.Fatalf("unexpected forge ERR_RAM_LOCKED metadata: %+v", ee)
	}
	if len(gw.started) != 0 || len(dc.upWS) != 0 {
		t.Fatalf("expected zero gateway/Up calls on locked forge preflight")
	}

	// 3. Unlock forge, keep signing locked -> preflight fails with signing ERR_RAM_LOCKED BEFORE gateway/Up.
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "acme-forge", "ghp_UnlockedToken123456"); err != nil {
		t.Fatal(err)
	}
	_, err = mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/profile-app", Holder: "h1"})
	if !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED when signing RAM key locked, got %v", err)
	}
	ee, _ = contracts.AsEngineError(err)
	if ee.Key != "acme-sign" || !strings.Contains(ee.Hint, "auth-unlock --key acme-sign --kind signing") {
		t.Fatalf("unexpected signing ERR_RAM_LOCKED metadata: %+v", ee)
	}
	if len(gw.started) != 0 || len(dc.upWS) != 0 {
		t.Fatalf("expected zero gateway/Up calls on locked signing preflight")
	}

	// 4. Unlock signing key -> Acquire succeeds, propagates GitIdentity to SetupSlotRepos, and mintSlotGitToken works.
	edPriv := generateTestEd25519PEM(t)
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindSigning, "acme-sign", edPriv); err != nil {
		t.Fatal(err)
	}
	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: "acme/profile-app",
		Holder:  "h1",
		SlotID:  "slot-profile-ok",
	})
	if err != nil {
		t.Fatalf("profile Acquire failed: %v", err)
	}
	gops.mu.Lock()
	gotName, gotEmail := gops.setupGitName, gops.setupGitEmail
	gops.mu.Unlock()
	if gotName != "Profile Agent" || gotEmail != "profile@example.com" {
		t.Fatalf("expected GitIdentityFromContext=(Profile Agent, profile@example.com), got (%q, %q)", gotName, gotEmail)
	}

	gw.mu.Lock()
	tokProvider := gw.provider
	gw.mu.Unlock()
	if tokProvider == nil {
		t.Fatal("expected GitTokenProvider wired on gateway")
	}
	tok, err := tokProvider(ctx, acq.SlotID)
	if err != nil || tok != "ghp_UnlockedToken123456" {
		t.Fatalf("mintSlotGitToken returned (%q, %v)", tok, err)
	}

	// 5. Verify Release, recreateSlotDevcontainer, and mintSlotGitToken map ErrAuthLocked -> ERR_RAM_LOCKED.
	lockedAuth := &lockInjectingAuth{}
	lockMgr := lease.New(lease.Dependencies{
		StateDir:      t.TempDir(),
		ProjectMgr:    cloner,
		Gateway:       gw,
		Devcontainer:  dc,
		Auth:          lockedAuth,
		GitOps:        gops,
		DockerInspect: &lifecycleInspector{fakeInspector: fakeInspector{existingCtrs: map[string]bool{}}, startErrByCtr: map[string]error{"ctr-slot-lock": errors.New("gone")}},
	})
	slotAcq, err := lockMgr.Acquire(ctx, contracts.AcquireRequest{
		Project: "acme/profile-app",
		Holder:  "h1",
		SlotID:  "slot-lock",
	})
	if err != nil {
		t.Fatalf("lockMgr Acquire failed: %v", err)
	}

	lockedAuth.mintErr = contracts.NewError(contracts.ErrAuthLocked, `RAM forge secret "k-forge" is locked`).WithLocation("", 0, "k-forge")
	gw.mu.Lock()
	lockProvider := gw.provider
	gw.mu.Unlock()
	if _, err := lockProvider(ctx, slotAcq.SlotID); !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED from mintSlotGitToken, got %v", err)
	}
	if _, err := lockMgr.Release(ctx, contracts.ReleaseRequest{SlotID: slotAcq.SlotID, Holder: "h1"}); !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED from Release, got %v", err)
	}
	lockedAuth.mintErr = nil
	lockedAuth.signErr = contracts.NewError(contracts.ErrAuthLocked, `RAM signing key "k-sign" is locked`).WithLocation("", 0, "k-sign")
	if _, err := lockMgr.Resume(ctx, contracts.ResumeRequest{Target: slotAcq.SlotID, Holder: "h1"}); !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED from recreateSlotDevcontainer via Resume, got %v", err)
	}
}

type lockInjectingAuth struct {
	spyAuth
	mintErr error
	signErr error
}

func (l *lockInjectingAuth) MintGitToken(ctx context.Context, root string, key string) (string, error) {
	if l.mintErr != nil {
		return "", l.mintErr
	}
	return l.spyAuth.MintGitToken(ctx, root, key)
}

func (l *lockInjectingAuth) ProvisionSigningKey(ctx context.Context, root, key, cid, user string) (string, error) {
	if l.signErr != nil {
		return "", l.signErr
	}
	return l.spyAuth.ProvisionSigningKey(ctx, root, key, cid, user)
}

func generateTestEd25519PEM(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")
	cmd := exec.Command("ssh-keygen", "-t", "ed25519", "-N", "", "-f", keyPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen failed: %v\n%s", err, string(out))
	}
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestM3AInlineJSONWithProjectGates(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()
	projRoot := setupTestProject(t, projectsRoot, stateDir)

	dc := &fakeDevcontainer{}
	au := &spyAuth{mintToken: "ghp_inlineToken12345"}
	gops := &spyGitOps{
		repos: []contracts.RepoStatus{{
			Name:      "demo",
			Path:      "/workspaces/demo",
			Mode:      contracts.RepoModeRW,
			Branch:    "main",
			HasRemote: true,
			RemoteURL: "https://github.com/acme/demo.git",
		}},
	}
	insp := &lifecycleInspector{
		fakeInspector: fakeInspector{existingCtrs: map[string]bool{"ctr-slot-inl-proj": false}},
		startErrByCtr: map[string]error{"ctr-slot-inl-proj": errors.New("gone")},
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:      stateDir,
		ProjectMgr:    project.NewManager(projectsRoot, stateDir),
		Gateway:       &fakeGateway{},
		Devcontainer:  dc,
		Auth:          au,
		GitOps:        gops,
		DockerInspect: insp,
	})

	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project:    projRoot,
		Holder:     "h1",
		SlotID:     "slot-inl-proj",
		InlineJSON: `{"image":"alpine:3.20"}`,
		Ephemeral:  false,
	})
	if err != nil {
		t.Fatalf("Acquire inline+project failed: %v", err)
	}
	if acq.Ephemeral {
		t.Fatal("expected inline+project to respect Ephemeral=false")
	}
	if acq.DevcontainerSource != "inline" || acq.DevcontainerSHA256 == "" || acq.DiffersFromRemote != nil {
		t.Fatalf("unexpected inline+project AcquireResponse: %+v", acq)
	}
	if len(acq.Repos) != 1 || acq.Repos[0].Path != "/workspaces/demo" {
		t.Fatalf("expected SetupSlotRepos to run for inline+project, got %+v", acq.Repos)
	}
	au.mu.Lock()
	provCount := len(au.provisionedUsers)
	au.mu.Unlock()
	if provCount != 1 {
		t.Fatalf("expected ProvisionSigningKey called once on Acquire, got %d", provCount)
	}

	// Default Exec cwd wraps with /workspaces/demo because RepoRoot != "".
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:     acq.SlotID,
		LeaseToken: acq.LeaseToken,
		Command:    []string{"pwd"},
	}); err != nil {
		t.Fatalf("Exec failed: %v", err)
	}
	if len(dc.lastExecCmd) < 3 || !strings.Contains(dc.lastExecCmd[2], "/workspaces/demo") {
		t.Fatalf("expected default Exec cwd to target /workspaces/demo, got %v", dc.lastExecCmd)
	}

	// recreateSlotDevcontainer (via Resume on vanished container) also provisions signing key.
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{Target: acq.SlotID, Holder: "h1"}); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}
	au.mu.Lock()
	provAfter := len(au.provisionedUsers)
	au.mu.Unlock()
	if provAfter != 2 {
		t.Fatalf("expected ProvisionSigningKey called again in recreateSlotDevcontainer, got %d", provAfter)
	}
}

func TestAcquireRejectsDockerComposeFileEscapeWithAndWithoutRepoRoot(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()
	projRoot := setupTestProject(t, projectsRoot, stateDir)

	// Commit a valid root docker-compose.yml in HEAD so ../docker-compose.yml resolves via snapshot.
	composeYAML := "services:\n  app:\n    image: alpine:3.20\n"
	if err := os.WriteFile(filepath.Join(projRoot, "docker-compose.yml"), []byte(composeYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	runLeaseGit(t, projRoot, "add", "docker-compose.yml", ".devcontainer")
	runLeaseGit(t, projRoot, "-c", "user.name=Dev", "-c", "user.email=dev@example.com", "commit", "-m", "add compose")

	gw := &fakeGateway{}
	dc := &fakeDevcontainer{}
	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(projectsRoot, stateDir),
		Gateway:      gw,
		Devcontainer: dc,
		Auth:         auth.New(auth.Config{StateDir: stateDir, DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil }}),
	})

	escapeCases := []struct {
		name        string
		project     string
		composeJSON string
	}{
		{
			name:        "standalone_abs_etc_passwd",
			project:     "",
			composeJSON: `{"dockerComposeFile":["/etc/passwd"],"service":"app","workspaceFolder":"/workspace"}`,
		},
		{
			name:        "standalone_parent_outside_yml",
			project:     "",
			composeJSON: `{"dockerComposeFile":["../../outside.yml"],"service":"app","workspaceFolder":"/workspace"}`,
		},
		{
			name:        "repo_abs_etc_passwd",
			project:     projRoot,
			composeJSON: `{"dockerComposeFile":["/etc/passwd"],"service":"app","workspaceFolder":"/workspace"}`,
		},
		{
			name:        "repo_parent_outside_yml",
			project:     projRoot,
			composeJSON: `{"dockerComposeFile":["../../outside.yml"],"service":"app","workspaceFolder":"/workspace"}`,
		},
	}

	for _, tc := range escapeCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := mgr.Acquire(ctx, contracts.AcquireRequest{
				Project: tc.project,
				Holder:  "escape-tester",
				DevcontainerFiles: map[string]string{
					"devcontainer.json": tc.composeJSON,
				},
			})
			if !contracts.IsCode(err, contracts.ErrPathEscape) {
				t.Fatalf("%s: expected ERR_PATH_ESCAPE, got %v", tc.name, err)
			}
			if len(gw.started) != 0 || len(dc.upWS) != 0 {
				t.Fatalf("%s: expected zero gateway/container starts before Discover, gw=%v up=%v", tc.name, gw.started, dc.upWS)
			}
		})
	}

	// HEAD-backed ../docker-compose.yml must still succeed when repoRoot != "".
	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "compose-ok",
		SlotID:  "slot-head-compose",
		DevcontainerFiles: map[string]string{
			"devcontainer.json": `{"dockerComposeFile":["../docker-compose.yml"],"service":"app","workspaceFolder":"/workspace"}`,
		},
	})
	if err != nil {
		t.Fatalf("HEAD-backed ../docker-compose.yml Acquire failed: %v", err)
	}
	if acq.DevcontainerSource != "local" {
		t.Fatalf("expected devcontainer_source=local, got %+v", acq)
	}
}

func TestAcquireAgentEnvOverridesLockedProfileForgeSecretKey(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()

	// Create a local bare repo with one commit so git fetch origin --prune succeeds offline via insteadOf.
	bareDir := filepath.Join(t.TempDir(), "remote.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runLeaseGit(t, bareDir, "init", "--bare", "-b", "main")

	seedDir := filepath.Join(t.TempDir(), "seed")
	if err := os.MkdirAll(seedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runLeaseGit(t, seedDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runLeaseGit(t, seedDir, "add", "README.md")
	runLeaseGit(t, seedDir, "-c", "user.name=Dev", "-c", "user.email=dev@example.com", "commit", "-m", "init")
	runLeaseGit(t, seedDir, "remote", "add", "origin", bareDir)
	runLeaseGit(t, seedDir, "push", "-u", "origin", "main")

	initExistingRepo := func(name string, remoteURL string) string {
		repoDir := filepath.Join(projectsRoot, name)
		if err := os.MkdirAll(filepath.Join(repoDir, ".devcontainer", "agent-devcontainer"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, ".devcontainer", "devcontainer.json"), []byte(`{"image":"alpine:3.20"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		runLeaseGit(t, repoDir, "init", "-b", "main")
		if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("local\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runLeaseGit(t, repoDir, "add", "README.md", ".devcontainer/devcontainer.json")
		runLeaseGit(t, repoDir, "-c", "user.name=Dev", "-c", "user.email=dev@example.com", "commit", "-m", "local init")
		runLeaseGit(t, repoDir, "remote", "add", "origin", remoteURL)
		runLeaseGit(t, repoDir, "config", "url."+bareDir+".insteadOf", remoteURL)
		return repoDir
	}

	overrideRoot := initExistingRepo("override-app", "https://github.com/acme/override-app.git")
	lockedRoot := initExistingRepo("locked-app", "https://github.com/acme/locked-app.git")

	// profiles.json specifies a locked forge_secret_key for github.com/acme/*.
	profilesJSON := `{
  "version": 1,
  "profiles": [
    {
      "pattern": "github.com/acme/*",
      "git_user_name": "Org Agent",
      "git_user_email": "org-agent@example.com",
      "forge_auth": "token",
      "forge_secret_source": "ram",
      "forge_secret_key": "locked-org-key",
      "git_signing_source": "auto"
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(stateDir, "profiles.json"), []byte(profilesJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// override-app overrides FORGE_SECRET_KEY in agent.env with an unlocked RAM key.
	agentEnvPath := filepath.Join(overrideRoot, ".devcontainer", "agent-devcontainer", "agent.env")
	if err := os.WriteFile(agentEnvPath, []byte("FORGE_SECRET_KEY=unlocked-repo-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(agentEnvPath, 0o600)

	authMgr := auth.New(auth.Config{
		StateDir:   stateDir,
		DockerExec: func(context.Context, []byte, string, ...string) (string, string, error) { return "", "", nil },
	})
	const unlockedToken = "ghp_RepoOverrideUnlocked12345"
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "unlocked-repo-key", unlockedToken); err != nil {
		t.Fatal(err)
	}

	projMgr := project.NewManager(projectsRoot, stateDir)
	projMgr.SetTokenResolver(authMgr.ResolveForgeTokenForRemote)
	projMgr.SetRepoTokenResolver(authMgr.ResolveForgeTokenForRepo)

	gw := &spyGatewayGitController{}
	dc := &fakeDevcontainer{}
	gops := &gitIdentityCapturingGitOps{
		spyGitOps: spyGitOps{
			repos: []contracts.RepoStatus{{
				Name:      "override-app",
				Path:      "/workspaces/override-app",
				Mode:      contracts.RepoModeRW,
				Branch:    "main",
				HasRemote: true,
				RemoteURL: "https://github.com/acme/override-app.git",
			}},
		},
	}

	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   projMgr,
		Gateway:      gw,
		Devcontainer: dc,
		Auth:         authMgr,
		GitOps:       gops,
	})

	// 1. Acquire on override-app succeeds using the unlocked per-repo FORGE_SECRET_KEY.
	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: overrideRoot,
		Holder:  "override-holder",
		SlotID:  "slot-override-ok",
	})
	if err != nil {
		t.Fatalf("Acquire with agent.env FORGE_SECRET_KEY override failed: %v", err)
	}

	gw.mu.Lock()
	tokProvider := gw.provider
	gw.mu.Unlock()
	if tokProvider == nil {
		t.Fatal("expected GitTokenProvider wired on gateway")
	}
	gotTok, err := tokProvider(ctx, acq.SlotID)
	if err != nil || gotTok != unlockedToken {
		t.Fatalf("mintSlotGitToken returned (%q, %v), want %q", gotTok, err, unlockedToken)
	}

	// 2. Acquire on locked-app (no agent.env override) still fails fast with ERR_RAM_LOCKED on locked-org-key.
	_, err = mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: lockedRoot,
		Holder:  "locked-holder",
		SlotID:  "slot-locked-fail",
	})
	if !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED for locked-app without override, got %v", err)
	}
	ee, _ := contracts.AsEngineError(err)
	if ee.Key != "locked-org-key" {
		t.Fatalf("expected locked key locked-org-key, got %+v", ee)
	}
	if len(gw.started) != 1 || len(dc.upWS) != 1 {
		t.Fatalf("expected locked-app Acquire to fail before gateway/container start, gw=%v up=%v", gw.started, dc.upWS)
	}
}

type oomSimDevcontainer struct {
	fakeDevcontainer
	cgroupDir  string
	triggerOOM bool
	peakBytes  int64
	oomCount   int64
}

func (d *oomSimDevcontainer) Exec(_ context.Context, _ string, _ string, _ []string, _ map[string]string) (int, string, string, error) {
	if d.triggerOOM {
		d.oomCount++
		_ = os.WriteFile(filepath.Join(d.cgroupDir, "memory.events"), []byte(fmt.Sprintf("oom %d\noom_kill %d\n", d.oomCount, d.oomCount)), 0o644)
		_ = os.WriteFile(filepath.Join(d.cgroupDir, "memory.peak"), []byte(fmt.Sprintf("%d\n", d.peakBytes)), 0o644)
		return 137, "", "Killed\n", nil
	}
	return 0, "ok\n", "", nil
}

func TestExecDetectsOOMAndOmitsRAMFieldsOnNormalRun(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()
	projRoot := setupTestProject(t, projectsRoot, stateDir)
	cgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cgDir, "memory.events"), []byte("oom 0\noom_kill 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgDir, "memory.peak"), []byte("134217728\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dc := &oomSimDevcontainer{
		cgroupDir: cgDir,
		peakBytes: 2 << 30,
	}
	mgr := lease.New(lease.Dependencies{
		StateDir:     stateDir,
		ProjectMgr:   project.NewManager(projectsRoot, stateDir),
		Gateway:      &fakeGateway{},
		Devcontainer: dc,
		GitOps:       &spyGitOps{},
		Scheduler:    scheduler.New(scheduler.Config{PoolLimitBytes: 8 << 30}),
	})

	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projRoot,
		Holder:  "h1",
		SlotID:  "slot-oom-test",
	})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	// Inject cgroup path directly via persisted lease reload so Exec reads our temp cgroup dir.
	leasePath := filepath.Join(stateDir, "leases", acq.SlotID+".json")
	raw, err := os.ReadFile(leasePath)
	if err != nil {
		t.Fatal(err)
	}
	var rec contracts.LeaseRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	rec.CgroupPath = cgDir
	updated, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leasePath, updated, 0o644); err != nil {
		t.Fatal(err)
	}
	mgr = lease.New(lease.Dependencies{
		StateDir:      stateDir,
		ProjectMgr:    project.NewManager(projectsRoot, stateDir),
		Gateway:       &fakeGateway{},
		Devcontainer:  dc,
		GitOps:        &spyGitOps{},
		DockerInspect: &fakeInspector{existingCtrs: map[string]bool{rec.PrimaryContainerID: true}},
		Scheduler:     scheduler.New(scheduler.Config{PoolLimitBytes: 8 << 30}),
	})
	if err := mgr.ReconcileStartup(ctx); err != nil {
		t.Fatalf("ReconcileStartup failed: %v", err)
	}

	// 1. Normal exec omits all RAM/OOM fields.
	normalResp, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:     acq.SlotID,
		LeaseToken: acq.LeaseToken,
		Command:    []string{"echo", "ok"},
	})
	if err != nil {
		t.Fatalf("normal Exec failed: %v", err)
	}
	normalJSON, _ := json.Marshal(normalResp)
	for _, field := range []string{"oom_killed", "ram_observed_peak_bytes", "ram_limit_bytes", "ram_hint"} {
		if strings.Contains(string(normalJSON), field) {
			t.Fatalf("normal Exec should omit %s, got %s", field, string(normalJSON))
		}
	}

	// 2. OOM exec populates OOMKilled, RAMObservedPeakBytes, RAMLimitBytes, and RAMHint.
	dc.triggerOOM = true
	oomResp, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:     acq.SlotID,
		LeaseToken: acq.LeaseToken,
		Command:    []string{"heavy-test"},
	})
	if err != nil {
		t.Fatalf("OOM Exec returned unexpected error: %v", err)
	}
	if !oomResp.OOMKilled || oomResp.RAMObservedPeakBytes != 2<<30 || oomResp.RAMLimitBytes <= 0 || !strings.Contains(oomResp.RAMHint, "hostRequirements.memory") {
		t.Fatalf("unexpected OOM ExecResponse: %+v", oomResp)
	}
}

var (
	v3KeyOnce                              sync.Once
	v3RSAPrivPEM, v3EdPrivPEM, v3EdPubLine string
	v3RSAPub                               *rsa.PublicKey
)

func ensureV3TestKeys(t *testing.T) {
	t.Helper()
	v3KeyOnce.Do(func() {
		rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		v3RSAPub = &rsaKey.PublicKey
		v3RSAPrivPEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}))
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			panic(err)
		}
		wU32 := func(b *bytes.Buffer, v uint32) { var r [4]byte; binary.BigEndian.PutUint32(r[:], v); b.Write(r[:]) }
		wStr := func(b *bytes.Buffer, d []byte) { wU32(b, uint32(len(d))); b.Write(d) }
		var pubBuf, privSec, full bytes.Buffer
		wStr(&pubBuf, []byte("ssh-ed25519"))
		wStr(&pubBuf, pub)
		pubBlob := pubBuf.Bytes()
		wU32(&privSec, 0x12345678)
		wU32(&privSec, 0x12345678)
		wStr(&privSec, []byte("ssh-ed25519"))
		wStr(&privSec, pub)
		wStr(&privSec, priv)
		wStr(&privSec, []byte("v3-test"))
		for i, pad := 1, (8-(privSec.Len()%8))%8; i <= pad; i++ {
			privSec.WriteByte(byte(i))
		}
		full.WriteString("openssh-key-v1\x00")
		wStr(&full, []byte("none"))
		wStr(&full, []byte("none"))
		wStr(&full, nil)
		wU32(&full, 1)
		wStr(&full, pubBlob)
		wStr(&full, privSec.Bytes())
		v3EdPrivPEM = string(pem.EncodeToMemory(&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: full.Bytes()}))
		v3EdPubLine = "ssh-ed25519 " + base64.StdEncoding.EncodeToString(pubBlob) + " v3-test"
	})
}

type v3FakeGitHub struct {
	mu                                               sync.Mutex
	appID, botID, userID                             int64
	appSlug, pat, userLogin, userName, signingPubKey string
	appPub                                           *rsa.PublicKey
	installRepos                                     map[string]int64
	mintSeq                                          atomic.Int64
}

func newV3FakeGitHub(t *testing.T) *v3FakeGitHub {
	t.Helper()
	ensureV3TestKeys(t)
	return &v3FakeGitHub{
		appID: 321654, appSlug: "demo-bot", botID: 9001, appPub: v3RSAPub,
		installRepos: map[string]int64{"acme/demo-app": 71, "acme/shared-lib": 72},
		pat:          "gh" + "p_" + strings.Repeat("v", 38), userID: 8002, userLogin: "alice-dev", userName: "Alice Dev", signingPubKey: v3EdPubLine,
	}
}

func (f *v3FakeGitHub) Client() *http.Client { return &http.Client{Transport: f} }
func (f *v3FakeGitHub) verifyAppJWT(authHdr string) bool {
	parts := strings.Split(strings.TrimPrefix(authHdr, "Bearer "), ".")
	if !strings.HasPrefix(authHdr, "Bearer ") || len(parts) != 3 {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	return err == nil && rsa.VerifyPKCS1v15(f.appPub, crypto.SHA256, sum[:], sig) == nil
}

func (f *v3FakeGitHub) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	f.mu.Lock()
	defer f.mu.Unlock()
	authHdr, p := req.Header.Get("Authorization"), req.URL.Path
	writeJSON := func(code int, v any) {
		rec.Header().Set("Content-Type", "application/json")
		rec.WriteHeader(code)
		_ = json.NewEncoder(rec).Encode(v)
	}
	if strings.HasPrefix(p, "/users/") && strings.HasPrefix(authHdr, "Bearer eyJ") {
		writeJSON(http.StatusUnauthorized, map[string]any{"message": "Bad credentials"})
		return rec.Result(), nil
	}
	switch {
	case req.Method == http.MethodGet && p == "/app":
		if !f.verifyAppJWT(authHdr) {
			writeJSON(http.StatusUnauthorized, map[string]any{"message": "invalid jwt"})
		} else {
			writeJSON(http.StatusOK, map[string]any{"id": f.appID, "slug": f.appSlug})
		}
	case req.Method == http.MethodGet && strings.HasPrefix(p, "/repos/") && strings.HasSuffix(p, "/installation"):
		trimmed := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(p, "/repos/"), "/installation"))
		if !f.verifyAppJWT(authHdr) {
			writeJSON(http.StatusUnauthorized, map[string]any{"message": "invalid jwt"})
		} else if instID, ok := f.installRepos[trimmed]; !ok {
			writeJSON(http.StatusNotFound, map[string]any{"message": "not installed"})
		} else {
			writeJSON(http.StatusOK, map[string]any{"id": instID})
		}
	case req.Method == http.MethodPost && strings.HasPrefix(p, "/app/installations/") && strings.HasSuffix(p, "/access_tokens"):
		if !f.verifyAppJWT(authHdr) {
			writeJSON(http.StatusUnauthorized, map[string]any{"message": "invalid jwt"})
			break
		}
		instStr := strings.TrimSuffix(strings.TrimPrefix(p, "/app/installations/"), "/access_tokens")
		bodyBytes, _ := io.ReadAll(req.Body)
		var body struct {
			Repositories []string `json:"repositories"`
		}
		_ = json.Unmarshal(bodyBytes, &body)
		repoTag := "all"
		if len(body.Repositories) > 0 {
			repoTag = body.Repositories[0]
		}
		writeJSON(http.StatusCreated, map[string]any{
			"token":      fmt.Sprintf("gh"+"s_inst%s_%s_%d", instStr, repoTag, f.mintSeq.Add(1)),
			"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
	case req.Method == http.MethodGet && p == "/users/"+f.appSlug+"[bot]":
		writeJSON(http.StatusOK, map[string]any{"id": f.botID, "login": f.appSlug + "[bot]"})
	case req.Method == http.MethodGet && p == "/user":
		if authHdr != "Bearer "+f.pat {
			writeJSON(http.StatusUnauthorized, map[string]any{"message": "bad pat"})
		} else {
			writeJSON(http.StatusOK, map[string]any{"id": f.userID, "login": f.userLogin, "name": f.userName})
		}
	case req.Method == http.MethodGet && p == "/users/"+f.userLogin+"/ssh_signing_keys":
		writeJSON(http.StatusOK, []map[string]any{{"id": 1, "key": f.signingPubKey}})
	default:
		writeJSON(http.StatusNotFound, map[string]any{"message": "not found: " + p})
	}
	return rec.Result(), nil
}

type v3SlotContainerSim struct {
	mu                 sync.Mutex
	wsBySlot, fsBySlot map[string]string
	onResetFetch       func(slotID string) error
	onInstallGH        func(slotID string) error
	t                  *testing.T
}

func newV3SlotContainerSim(t *testing.T) *v3SlotContainerSim {
	return &v3SlotContainerSim{wsBySlot: make(map[string]string), fsBySlot: make(map[string]string), t: t}
}

func (s *v3SlotContainerSim) dirsFor(slotOrCtr string) (wsDir, fsDir, rootHome string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	slotID := strings.TrimPrefix(slotOrCtr, "ctr-")
	wsDir, ok := s.wsBySlot[slotID]
	if !ok {
		base := s.t.TempDir()
		wsDir, fsDir = filepath.Join(base, "workspaces"), filepath.Join(base, "fs")
		_ = os.MkdirAll(wsDir, 0o755)
		_ = os.MkdirAll(filepath.Join(fsDir, "root"), 0o755)
		s.wsBySlot[slotID], s.fsBySlot[slotID] = wsDir, fsDir
	} else {
		fsDir = s.fsBySlot[slotID]
	}
	return wsDir, fsDir, filepath.Join(fsDir, "root")
}

func (s *v3SlotContainerSim) rewriteScript(slotOrCtr, script string) (string, string) {
	wsDir, fsDir, rootHome := s.dirsFor(slotOrCtr)
	lines := strings.Split(script, "\n")
	for i, line := range lines {
		l := strings.ReplaceAll(strings.ReplaceAll(line, "/workspaces", wsDir), "/tmp/.ado_main.bundle", filepath.Join(rootHome, ".ado_main.bundle"))
		l = strings.ReplaceAll(l, "fetch origin --prune", "rev-parse --verify HEAD")
		l = strings.ReplaceAll(l, "chown -R", "true")
		if tr := strings.TrimSpace(l); !strings.HasPrefix(tr, "git -C ") && !strings.HasPrefix(tr, "git -c ") {
			l = strings.ReplaceAll(l, "/usr/local/bin", filepath.Join(fsDir, "usr", "local", "bin"))
			l = strings.ReplaceAll(l, "/root/.ssh", filepath.Join(fsDir, "root", ".ssh"))
			l = strings.ReplaceAll(l, "/home/", filepath.Join(fsDir, "home")+"/")
			l = strings.ReplaceAll(l, "git config --system", "git config --file "+filepath.Join(fsDir, "etc-gitconfig"))
		}
		lines[i] = l
	}
	return strings.Join(lines, "\n"), rootHome
}

func (s *v3SlotContainerSim) gitopsDockerExec(ctx context.Context, _ string, env []string, stdin []byte, _ string, args ...string) (string, string, error) {
	if len(args) >= 2 && args[0] == "ps" {
		for _, a := range args {
			if strings.HasPrefix(a, "label=agent-devcontainer.slot=") {
				return "ctr-" + strings.TrimPrefix(a, "label=agent-devcontainer.slot=") + "\t\n", "", nil
			}
		}
		return "", "", nil
	}
	var execEnv []string
	var script, ctrID string
	for i := 1; i < len(args); i++ {
		if (args[i] == "-e" || args[i] == "-w" || args[i] == "-u" || args[i] == "-v" || args[i] == "--network" || args[i] == "--entrypoint") && i+1 < len(args) {
			if args[i] == "-e" {
				execEnv = append(execEnv, args[i+1])
			} else if args[i] == "-v" {
				ctrID = strings.TrimPrefix(strings.SplitN(args[i+1], ":", 2)[0], "ado-ws-")
			}
			i++
		} else if args[i] == "-c" && i+1 < len(args) {
			script = args[i+1]
			break
		} else if args[i] != "-i" && args[i] != "--rm" && ctrID == "" && args[i] != "exec" && args[i] != "run" && args[i] != "sh" {
			ctrID = args[i]
		}
	}
	if s.onResetFetch != nil && strings.Contains(script, "clean -fd") && strings.Contains(script, "fetch origin --prune") {
		if err := s.onResetFetch(strings.TrimPrefix(ctrID, "ctr-")); err != nil {
			return "", err.Error(), err
		}
	}
	if s.onInstallGH != nil && strings.Contains(script, "git-remote-ado") {
		if err := s.onInstallGH(strings.TrimPrefix(ctrID, "ctr-")); err != nil {
			return "", err.Error(), err
		}
	}
	rewritten, homeDir := s.rewriteScript(ctrID, script)
	cmd := exec.CommandContext(ctx, "sh", "-c", rewritten)
	cmd.Env = append(append(append(os.Environ(), "HOME="+homeDir), env...), execEnv...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func (s *v3SlotContainerSim) authDockerExec(ctx context.Context, stdin []byte, name string, args ...string) (string, string, error) {
	return s.gitopsDockerExec(ctx, "", nil, stdin, name, args...)
}

type noopGatewayCommandRunner struct{}

func (noopGatewayCommandRunner) Run(_ context.Context, _ string, args ...string) (string, string, error) {
	if len(args) > 0 && args[0] == "run" {
		return "gw-ctr-1\n", "", nil
	}
	return "", "", nil
}

func querySlotTokenBrokerSocket(t *testing.T, sockPath, repoQuery string) (int, string, string) {
	t.Helper()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	resp, err := client.Get("http://unix/token?repo=" + url.QueryEscape(repoQuery))
	if err != nil {
		t.Fatalf("GET /token on %s failed: %v", sockPath, err)
	}
	defer resp.Body.Close()
	var payload struct {
		Token string `json:"token"`
		Error string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	return resp.StatusCode, payload.Token, payload.Error
}

func createV3HostGitRepo(t *testing.T, dir, remoteURL string) string {
	t.Helper()
	bareDir := filepath.Join(t.TempDir(), "bare.git")
	_ = os.MkdirAll(bareDir, 0o755)
	runLeaseGit(t, bareDir, "init", "--bare", "-b", "main")
	_ = os.MkdirAll(filepath.Join(dir, ".devcontainer"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".devcontainer", "devcontainer.json"), []byte(`{"image":"alpine:3.20","remoteUser":"devuser"}`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "README.md"), []byte("v3\n"), 0o644)
	runLeaseGit(t, dir, "init", "-b", "main")
	runLeaseGit(t, dir, "add", ".")
	runLeaseGit(t, dir, "-c", "user.name=Seed", "-c", "user.email=seed@example.com", "commit", "-m", "seed")
	runLeaseGit(t, dir, "remote", "add", "origin", bareDir)
	runLeaseGit(t, dir, "push", "-u", "origin", "main")
	if remoteURL != "" {
		runLeaseGit(t, dir, "remote", "set-url", "origin", remoteURL)
	}
	return bareDir
}

func v3DemoProfiles() (*contracts.ProjectProfile, *contracts.ProjectProfile) {
	app := &contracts.ProjectProfile{
		Version: contracts.ProfileJSONVersion, Auth: contracts.AuthModeApp, AppID: "321654",
		GitUserName: "demo-bot[bot]", GitUserEmail: "9001+demo-bot[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceFile, SecretFile: "secrets/app.pem",
	}
	tok := &contracts.ProjectProfile{
		Version: contracts.ProfileJSONVersion, Auth: contracts.AuthModeToken,
		GitUserName: "Alice Dev", GitUserEmail: "8002+alice-dev@users.noreply.github.com",
		SecretSource: contracts.SecretSourceFile, SecretFile: "secrets/pat.token",
		SigningSource: contracts.SigningSourceFile, SigningFile: "secrets/id_ed25519",
	}
	return app, tok
}

func TestAuthV3_FailFastPrecedenceBeforeEnsureRepo(t *testing.T) {
	ctx := context.Background()
	fakeGH := newV3FakeGitHub(t)
	stateDir := t.TempDir()
	authMgr := auth.New(auth.Config{
		StateDir: stateDir, RuntimeDir: filepath.Join(stateDir, "rt"),
		HTTPClient: fakeGH.Client(), GitHubAPIBaseURL: "https://api.github.test",
	})
	repoDir := filepath.Join(t.TempDir(), "demo-app")
	_ = createV3HostGitRepo(t, repoDir, "https://github.com/acme/demo-app.git")
	cloner := &clonerStub{id: &contracts.ProjectIdentity{ProjectKey: "a1b2c3d4", ProjectLabel: "demo-app", CanonicalRoot: repoDir, BaseName: "demo-app"}}
	mgr := lease.New(lease.Dependencies{StateDir: stateDir, ProjectMgr: cloner, Gateway: &fakeGateway{}, Devcontainer: &fakeDevcontainer{}, Auth: authMgr})

	fileApp, _ := v3DemoProfiles()
	ramApp := *fileApp
	ramApp.SecretSource, ramApp.SecretFile, ramApp.SecretKey = contracts.SecretSourceRAM, "", "locked-app-key"

	_ = mgr.SetPaused(ctx, true)
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "h1", Profile: &ramApp}); !contracts.IsCode(err, contracts.ErrPaused) || cloner.gotRef != "" {
		t.Fatalf("expected ERR_PAUSED before EnsureRepo, got err=%v ref=%q", err, cloner.gotRef)
	}
	_ = mgr.SetPaused(ctx, false)

	badProf := ramApp
	badProf.Version = 99
	badCreds := &contracts.EphemeralCredentials{ForgeSecret: "sensitive-secret"}
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "h1", Profile: &badProf, Credentials: badCreds}); !contracts.IsCode(err, contracts.ErrInvalidArgument) || cloner.gotRef != "" {
		t.Fatalf("expected ERR_INVALID_ARGUMENT before EnsureRepo, got err=%v ref=%q", err, cloner.gotRef)
	}
	if badCreds.ForgeSecret != "" {
		t.Fatal("expected req.Credentials wiped even when Acquire fails fast")
	}
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "h1", Profile: &ramApp}); !contracts.IsCode(err, contracts.ErrRAMLocked) || cloner.gotRef != "" {
		t.Fatalf("expected ERR_RAM_LOCKED before EnsureRepo, got err=%v ref=%q", err, cloner.gotRef)
	}
	wrongEmail := *fileApp
	wrongEmail.GitUserEmail = "wrong@users.noreply.github.com"
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "h1", Profile: &wrongEmail, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}}); !contracts.IsCode(err, contracts.ErrIdentityMismatch) || cloner.gotRef != "" {
		t.Fatalf("expected ERR_IDENTITY_MISMATCH before EnsureRepo, got err=%v ref=%q", err, cloner.gotRef)
	}

	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "h1", SessionID: "s-owner", SlotID: "slot-ff", Profile: fileApp, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}})
	if err != nil {
		t.Fatalf("valid v3 Acquire failed: %v", err)
	}
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: acq.SlotID, Holder: "h1", SessionID: "s-owner"}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{SlotID: acq.SlotID, Holder: "h1", SessionID: "s-intruder"}); !contracts.IsCode(err, contracts.ErrForeignSession) {
		t.Fatalf("expected ErrForeignSession before profile check on Resume, got %v", err)
	}
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{SlotID: acq.SlotID, Holder: "h1", SessionID: "s-owner"}); !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ERR_IDENTITY_MISSING when resuming v3 repo-backed slot with nil Profile, got %v", err)
	}

	acqInline, err := mgr.Acquire(ctx, contracts.AcquireRequest{Holder: "h1", SessionID: "s-owner", SlotID: "slot-inline-v3", InlineJSON: `{"image":"alpine:3.20"}`})
	if err != nil {
		t.Fatalf("inline Acquire failed: %v", err)
	}
	_, _ = mgr.Park(ctx, contracts.ParkRequest{SlotID: acqInline.SlotID, Holder: "h1", SessionID: "s-owner"})
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{SlotID: acqInline.SlotID, Holder: "h1", SessionID: "s-owner"}); err != nil {
		t.Fatalf("inline Resume without profile failed: %v", err)
	}
}

func TestAuthV3_AppTokenModeTransitionsGitConfigKeyCleanupAndTokenBroker(t *testing.T) {
	ctx := context.Background()
	fakeGH := newV3FakeGitHub(t)
	stateDir := filepath.Join(os.TempDir(), fmt.Sprintf("ado-l3b-%d", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	sim := newV3SlotContainerSim(t)
	fakeGHBin := filepath.Join(t.TempDir(), "ado-gh")
	_ = os.WriteFile(fakeGHBin, []byte("#!/bin/sh\n"), 0o755)

	projDir := filepath.Join(t.TempDir(), "demo-app")
	_ = createV3HostGitRepo(t, projDir, "https://github.com/acme/demo-app.git")
	cloner := &clonerStub{id: &contracts.ProjectIdentity{ProjectKey: "a1b2c3d4", ProjectLabel: "demo-app", CanonicalRoot: projDir, BaseName: "demo-app"}}
	authMgr := auth.New(auth.Config{StateDir: stateDir, RuntimeDir: filepath.Join(stateDir, "rt"), HTTPClient: fakeGH.Client(), GitHubAPIBaseURL: "https://api.github.test", DockerExec: sim.authDockerExec})
	gitMgr := gitops.New(gitops.Config{DockerExec: sim.gitopsDockerExec, SlotGHSourcePath: fakeGHBin})
	gwMgr := gateway.New(gateway.Config{StateDir: stateDir, Runner: noopGatewayCommandRunner{}})
	insp := &lifecycleInspector{fakeInspector: fakeInspector{existingCtrs: map[string]bool{"ctr-slot-mode": true}}}
	mgr := lease.New(lease.Dependencies{StateDir: stateDir, ProjectMgr: cloner, Gateway: gwMgr, Devcontainer: &fakeDevcontainer{}, Auth: authMgr, GitOps: gitMgr, DockerInspect: insp})

	appProfile, tokProfile := v3DemoProfiles()
	appCreds := &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}
	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "h-mode", SessionID: "s-mode", SlotID: "slot-mode", Profile: appProfile, Credentials: appCreds})
	if err != nil || acq.SlotID != "slot-mode" {
		t.Fatalf("Acquire(app) failed: resp=%+v err=%v", acq, err)
	}
	if appCreds.ForgeSecret != "" {
		t.Fatal("expected req.Credentials zeroed after Acquire")
	}
	leaseBytes, _ := os.ReadFile(filepath.Join(stateDir, "leases", "slot-mode.json"))
	if strings.Contains(string(leaseBytes), "BEGIN RSA") || strings.Contains(string(leaseBytes), "forge_secret") || !strings.Contains(string(leaseBytes), `"auth": "app"`) {
		t.Fatalf("unexpected persisted LeaseRecord: %s", string(leaseBytes))
	}
	policyPath := filepath.Join(stateDir, "gateway", "slot-mode", "git_policy.json")
	if raw, err := os.ReadFile(policyPath); err != nil || !strings.Contains(string(raw), `"auth_mode": "app"`) {
		t.Fatalf("expected git_policy.json auth_mode=app, err=%v raw=%s", err, string(raw))
	}
	sockPath := filepath.Join(stateDir, "gateway", "slot-mode", "auth", "token.sock")
	st1, tokMain, _ := querySlotTokenBrokerSocket(t, sockPath, "acme/demo-app")
	st2, tokSecondary, _ := querySlotTokenBrokerSocket(t, sockPath, "acme/shared-lib")
	st3, tokEmptyRepo, _ := querySlotTokenBrokerSocket(t, sockPath, "")
	if st1 != 200 || st2 != 200 || st3 != 200 || !strings.Contains(tokMain, "inst71_demo-app") || !strings.Contains(tokSecondary, "inst72_shared-lib") || tokEmptyRepo != tokMain {
		t.Fatalf("unexpected /token?repo= results: (%d:%s, %d:%s, %d:%s)", st1, tokMain, st2, tokSecondary, st3, tokEmptyRepo)
	}

	wsDir, fsDir, _ := sim.dirsFor("slot-mode")
	slotRepo := filepath.Join(wsDir, "demo-app")
	if _, err := os.Lstat(filepath.Join(fsDir, "usr", "local", "bin", "git-remote-ado")); err != nil {
		t.Fatalf("expected /usr/local/bin/git-remote-ado symlink installed: %v", err)
	}
	if runLeaseGit(t, slotRepo, "config", "commit.gpgsign") != "false" || runLeaseGit(t, slotRepo, "config", "http.http://gateway-slot-mode:3129.proxy") != "" {
		t.Fatal("app mode git config mismatch")
	}
	if len(strings.Split(strings.TrimSpace(runLeaseGit(t, slotRepo, "config", "--local", "--get-all", "url.ado::http://gateway-slot-mode:3129/github/.insteadOf")), "\n")) != 3 {
		t.Fatal("expected 3 ado:: insteadOf values")
	}

	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-mode", Holder: "h-mode", SessionID: "s-mode"}); err != nil {
		t.Fatal(err)
	}
	if _, _, mErr := authMgr.MintSlotGitToken(ctx, "slot-mode", "acme/demo-app", nil); !contracts.IsCode(mErr, contracts.ErrIdentityMissing) {
		t.Fatalf("expected RAM credentials wiped on Park, got %v", mErr)
	}

	tokCreds := &contracts.EphemeralCredentials{ForgeSecret: fakeGH.pat, SigningPrivateKey: v3EdPrivPEM}
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{SlotID: "slot-mode", Holder: "h-mode", SessionID: "s-mode", Profile: tokProfile, Credentials: tokCreds}); err != nil {
		t.Fatalf("Resume(token) failed: %v", err)
	}
	if tokCreds.ForgeSecret != "" || tokCreds.SigningPrivateKey != "" {
		t.Fatal("expected req.Credentials zeroed after Resume")
	}
	wantDevPrivKey := "/home/devuser/.s" + "sh/container_signing"
	if got := runLeaseGit(t, slotRepo, "config", "user.signingkey"); got != wantDevPrivKey || strings.HasSuffix(got, ".pub") {
		t.Fatalf("token user.signingkey = %q, want private key %q", got, wantDevPrivKey)
	}
	if runLeaseGit(t, slotRepo, "config", "commit.gpgsign") != "true" || runLeaseGit(t, slotRepo, "config", "gpg.format") != "ssh" || runLeaseGit(t, slotRepo, "config", "http.http://gateway-slot-mode:3129.proxy") != "" {
		t.Fatal("token mode git config mismatch")
	}
	if len(strings.Split(strings.TrimSpace(runLeaseGit(t, slotRepo, "config", "--local", "--get-all", "url.http://gateway-slot-mode:3129/github/.insteadOf")), "\n")) != 3 {
		t.Fatal("expected 3 http insteadOf values in token mode")
	}
	if out, cErr := exec.Command("git", "-C", slotRepo, "config", "--local", "--get-all", "url.ado::http://gateway-slot-mode:3129/github/.insteadOf").CombinedOutput(); cErr == nil {
		t.Fatalf("expected ado:: insteadOf cleared in token mode, got %q", string(out))
	}
	devSSHDir, rootSSHDir := filepath.Join(fsDir, "home", "devuser", ".ssh"), filepath.Join(fsDir, "root", ".ssh")
	for _, name := range []string{"container_signing", "container_signing.pub", "allowed_signers"} {
		if _, err := os.Stat(filepath.Join(devSSHDir, name)); err != nil {
			t.Fatalf("expected %s provisioned in %s: %v", name, devSSHDir, err)
		}
	}
	if raw, _ := os.ReadFile(policyPath); !strings.Contains(string(raw), `"auth_mode": "token"`) {
		t.Fatalf("expected git_policy.json auth_mode=token, got %s", string(raw))
	}

	_ = os.MkdirAll(rootSSHDir, 0o700)
	for _, name := range []string{"container_signing", "container_signing.pub", "allowed_signers"} {
		_ = os.WriteFile(filepath.Join(rootSSHDir, name), []byte("root-key"), 0o600)
	}
	_, _ = mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-mode", Holder: "h-mode", SessionID: "s-mode"})
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{SlotID: "slot-mode", Holder: "h-mode", SessionID: "s-mode", Profile: appProfile, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}}); err != nil {
		t.Fatalf("Resume(app) failed: %v", err)
	}
	for _, dir := range []string{rootSSHDir, devSSHDir} {
		for _, name := range []string{"container_signing", "container_signing.pub", "allowed_signers"} {
			if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				t.Fatalf("expected %s/%s deleted on Resume(app), err=%v", dir, name, err)
			}
		}
	}
	if runLeaseGit(t, slotRepo, "config", "commit.gpgsign") != "false" {
		t.Fatal("expected commit.gpgsign=false after Resume(app)")
	}
	if out, cErr := exec.Command("git", "-C", slotRepo, "config", "--local", "--get", "user.signingkey").CombinedOutput(); cErr == nil {
		t.Fatalf("expected user.signingkey unset in app mode, got %q", string(out))
	}
	if raw, _ := os.ReadFile(policyPath); !strings.Contains(string(raw), `"auth_mode": "app"`) {
		t.Fatalf("expected git_policy.json restored to auth_mode=app, got %s", string(raw))
	}
}

type v3FakeRescue struct {
	mu        sync.Mutex
	archives  map[string]*contracts.RescueMetadata
	onRestore func(archiveID, slotID string) error
}

func (r *v3FakeRescue) ArchiveSlot(_ context.Context, rec *contracts.LeaseRecord) (*contracts.RescueMetadata, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.archives == nil {
		r.archives = make(map[string]*contracts.RescueMetadata)
	}
	var profCopy *contracts.ProjectProfile
	if rec.Profile != nil {
		cp := *rec.Profile
		profCopy = &cp
	}
	m := &contracts.RescueMetadata{
		ArchiveID: "arch-" + rec.SlotID, SlotID: rec.SlotID, ProjectKey: rec.ProjectKey, ProjectLabel: rec.ProjectLabel,
		RepoRoot: rec.RepoRoot, MainRepoName: rec.MainRepoName, Holder: rec.Holder,
		Repos: append([]contracts.RepoStatus(nil), rec.Repos...), Profile: profCopy,
	}
	r.archives[m.ArchiveID] = m
	return m, nil
}
func (r *v3FakeRescue) RestoreArchive(_ context.Context, archiveID, slotID, _ string) (*contracts.RescueMetadata, error) {
	r.mu.Lock()
	m, ok := r.archives[archiveID]
	fn := r.onRestore
	r.mu.Unlock()
	if !ok {
		return nil, contracts.NewError(contracts.ErrSlotNotFound, "archive not found")
	}
	if fn != nil {
		if err := fn(archiveID, slotID); err != nil {
			return nil, err
		}
	}
	return m, nil
}
func (r *v3FakeRescue) List(context.Context, string) ([]contracts.RescueMetadata, error) {
	return nil, nil
}
func (r *v3FakeRescue) Inspect(_ context.Context, archiveID string) (*contracts.RescueInspectResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.archives[archiveID]
	if !ok {
		return nil, contracts.NewError(contracts.ErrSlotNotFound, "archive not found")
	}
	return &contracts.RescueInspectResponse{Metadata: *m}, nil
}
func (r *v3FakeRescue) Annotate(context.Context, contracts.RescueAnnotateRequest) (*contracts.RescueMetadata, error) {
	return nil, nil
}
func (r *v3FakeRescue) Purge(context.Context, contracts.RescuePurgeRequest) error { return nil }
func (r *v3FakeRescue) RunSlowClean(context.Context) (int, error)                 { return 0, nil }

func TestAuthV3_ResumeAndWarmReuseIdentityDriftAndRescueBranchForwarding(t *testing.T) {
	ctx := context.Background()
	fakeGH := newV3FakeGitHub(t)
	stateDir := t.TempDir()
	sim := newV3SlotContainerSim(t)
	projDir := filepath.Join(t.TempDir(), "demo-app")
	_ = createV3HostGitRepo(t, projDir, "")

	authMgr := auth.New(auth.Config{StateDir: stateDir, RuntimeDir: filepath.Join(stateDir, "rt"), HTTPClient: fakeGH.Client(), GitHubAPIBaseURL: "https://api.github.test", DockerExec: sim.authDockerExec})
	gitMgr := gitops.New(gitops.Config{DockerExec: sim.gitopsDockerExec})
	rescueSpy := &v3FakeRescue{}
	insp := &lifecycleInspector{fakeInspector: fakeInspector{existingCtrs: map[string]bool{"ctr-slot-d1": true, "ctr-slot-d2": true}}}
	var checkedOutBranch string
	dc := &fakeDevcontainer{
		execHook: func(_ context.Context, _ string, cmd []string) (int, string, string, error) {
			if len(cmd) >= 2 && cmd[0] == "id" {
				return 0, "root\n", "", nil
			}
			if len(cmd) >= 4 && cmd[0] == "git" && cmd[3] == "checkout" {
				checkedOutBranch = cmd[len(cmd)-1]
				return 0, "", "", nil
			}
			return 0, "ok", "", nil
		},
	}
	mgr := lease.New(lease.Dependencies{
		StateDir: stateDir, ProjectMgr: project.NewManager(filepath.Dir(projDir), stateDir),
		Gateway: &lifecycleGateway{}, Devcontainer: dc, Auth: authMgr, GitOps: gitMgr, Rescue: rescueSpy, DockerInspect: insp,
	})
	appProf, tokProf := v3DemoProfiles()
	for _, sID := range []string{"slot-d1", "slot-d2"} {
		if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: projDir, Holder: "h1", SessionID: "s1", SlotID: sID, Profile: appProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}}); err != nil {
			t.Fatalf("Acquire %s: %v", sID, err)
		}
	}
	wsD1, _, _ := sim.dirsFor("slot-d1")
	repoD1 := filepath.Join(wsD1, "demo-app")
	runLeaseGit(t, repoD1, "checkout", "-b", "feat/untracked-side")
	_ = os.WriteFile(filepath.Join(repoD1, "drift.txt"), []byte("drift\n"), 0o644)
	runLeaseGit(t, repoD1, "add", "drift.txt")
	runLeaseGit(t, repoD1, "-c", "user.name="+appProf.GitUserName, "-c", "user.email="+appProf.GitUserEmail, "commit", "-m", "bot commit")
	runLeaseGit(t, repoD1, "checkout", "main")
	_, _ = mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-d1", Holder: "h1", SessionID: "s1"})
	_, _ = mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-d2", Holder: "h1", SessionID: "s1"})

	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{SlotID: "slot-d1", Holder: "h1", SessionID: "s1", Profile: tokProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: fakeGH.pat, SigningPrivateKey: v3EdPrivPEM}}); !contracts.IsCode(err, contracts.ErrIdentityDrift) {
		t.Fatalf("expected ERR_IDENTITY_DRIFT on parked Resume, got %v", err)
	}
	if st, ok := mgr.GetSlot("slot-d1"); !ok || st.State != contracts.SlotStateParked {
		t.Fatalf("expected drifted slot-d1 reverted to parked, got %+v", st)
	}
	if _, _, mErr := authMgr.MintSlotGitToken(ctx, "slot-d1", "acme/demo-app", nil); !contracts.IsCode(mErr, contracts.ErrIdentityMissing) {
		t.Fatalf("expected slot-d1 RAM cleared after drift, got %v", mErr)
	}

	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: projDir, Holder: "h1", SessionID: "s1", SlotID: "slot-d1", Profile: tokProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: fakeGH.pat, SigningPrivateKey: v3EdPrivPEM}}); !contracts.IsCode(err, contracts.ErrIdentityDrift) {
		t.Fatalf("expected ERR_IDENTITY_DRIFT on explicit SlotID warm reuse, got %v", err)
	}
	reusedClean, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: projDir, Holder: "h1", SessionID: "s1", Profile: tokProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: fakeGH.pat, SigningPrivateKey: v3EdPrivPEM}})
	if err != nil || !reusedClean.Reused || reusedClean.SlotID != "slot-d2" {
		t.Fatalf("expected warm reuse to skip slot-d1 and reuse slot-d2, got resp=%+v err=%v", reusedClean, err)
	}

	d1Rec, _ := mgr.GetSlot("slot-d1")
	archMeta, _ := rescueSpy.ArchiveSlot(ctx, d1Rec)
	rescueSpy.onRestore = func(_, targetSlotID string) error {
		wsTarget, _, _ := sim.dirsFor(targetSlotID)
		repoTarget := filepath.Join(wsTarget, "demo-app")
		_ = os.WriteFile(filepath.Join(repoTarget, "rescued.txt"), []byte("rescued\n"), 0o644)
		runLeaseGit(t, repoTarget, "add", "rescued.txt")
		runLeaseGit(t, repoTarget, "-c", "commit.gpgsign=false", "-c", "user.name="+appProf.GitUserName, "-c", "user.email="+appProf.GitUserEmail, "commit", "-m", "rescued bot commit")
		return nil
	}
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{Target: archMeta.ArchiveID, Holder: "h2"}); !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ERR_IDENTITY_MISSING on rescue Resume without Profile, got %v", err)
	}
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{Target: archMeta.ArchiveID, Holder: "h2", SessionID: "s2", Profile: tokProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: fakeGH.pat, SigningPrivateKey: v3EdPrivPEM}}); !contracts.IsCode(err, contracts.ErrIdentityDrift) {
		t.Fatalf("expected ERR_IDENTITY_DRIFT on drifted rescue archive Resume, got %v", err)
	}
	if _, err := rescueSpy.Inspect(ctx, archMeta.ArchiveID); err != nil {
		t.Fatalf("expected rescue archive preserved after drift teardown: %v", err)
	}
	slotsSnap, _, _ := mgr.Status(ctx, "")
	for _, sl := range slotsSnap {
		if sl.Holder == "h2" {
			t.Fatalf("expected temporary restored slot for h2 torn down on drift: %+v", sl)
		}
	}
	resumedArch, err := mgr.Resume(ctx, contracts.ResumeRequest{Target: archMeta.ArchiveID, Holder: "h2", SessionID: "s2", Profile: appProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}})
	if err != nil || resumedArch.RestoredFrom != "archive:"+archMeta.ArchiveID {
		t.Fatalf("expected matching-author rescue archive Resume to succeed, got resp=%+v err=%v", resumedArch, err)
	}

	branchCreds := &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}
	resumedBranch, err := mgr.Resume(ctx, contracts.ResumeRequest{Target: "feat/new-branch", Project: projDir, Holder: "h3", SessionID: "s3", Profile: appProf, Credentials: branchCreds})
	if err != nil || resumedBranch.RestoredFrom != "branch:feat/new-branch" || checkedOutBranch != "feat/new-branch" {
		t.Fatalf("expected branch Resume with forwarded Profile to succeed, got resp=%+v branch=%q err=%v", resumedBranch, checkedOutBranch, err)
	}
	if branchCreds.ForgeSecret != "" {
		t.Fatal("expected branch Resume to zero req.Credentials on return")
	}
}

func TestAuthV3_AllTenRAMWipePathsAndPostRestartTokenMint(t *testing.T) {
	ctx := context.Background()
	fakeGH := newV3FakeGitHub(t)
	stateDir := filepath.Join(os.TempDir(), fmt.Sprintf("ado-wipe-%d", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	sim := newV3SlotContainerSim(t)
	projDir := filepath.Join(t.TempDir(), "demo-app")
	_ = createV3HostGitRepo(t, projDir, "https://github.com/acme/demo-app.git")
	cloner := &clonerStub{id: &contracts.ProjectIdentity{ProjectKey: "a1b2c3d4", ProjectLabel: "demo-app", CanonicalRoot: projDir, BaseName: "demo-app"}}
	authMgr := auth.New(auth.Config{StateDir: stateDir, RuntimeDir: filepath.Join(stateDir, "rt"), HTTPClient: fakeGH.Client(), GitHubAPIBaseURL: "https://api.github.test", DockerExec: sim.authDockerExec})
	gitMgr := gitops.New(gitops.Config{DockerExec: sim.gitopsDockerExec})
	gwMgr := gateway.New(gateway.Config{StateDir: stateDir, Runner: noopGatewayCommandRunner{}})
	var failUp atomic.Bool
	insp := &lifecycleInspector{fakeInspector: fakeInspector{existingCtrs: map[string]bool{}}}
	mgr := lease.New(lease.Dependencies{
		StateDir: stateDir, IdleLimitSec: 1, ProjectMgr: cloner, Gateway: gwMgr,
		Devcontainer: &upFailableDevcontainer{fakeDevcontainer: &fakeDevcontainer{}, failUp: &failUp},
		Auth:         authMgr, GitOps: gitMgr, DockerInspect: insp,
	})
	fileAppProf, _ := v3DemoProfiles()
	assertCleared := func(slotID, label string) {
		t.Helper()
		if _, _, err := authMgr.MintSlotGitToken(ctx, slotID, "acme/demo-app", nil); !contracts.IsCode(err, contracts.ErrIdentityMissing) {
			t.Fatalf("%s: expected RAM credentials cleared for %s, got %v", label, slotID, err)
		}
	}

	failUp.Store(true)
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "team/a", SlotID: "slot-abort", Profile: fileAppProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}}); err == nil {
		t.Fatal("expected Acquire failure when Up fails")
	}
	failUp.Store(false)
	assertCleared("slot-abort", "abortCreating")

	insp.existingCtrs["ctr-slot-park-rel"] = true
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "team/a", SlotID: "slot-park-rel", Profile: fileAppProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}}); err != nil {
		t.Fatal(err)
	}
	_, _ = mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-park-rel", Holder: "team/a"})
	assertCleared("slot-park-rel", "Park+stopSlotContainers")
	if _, err := mgr.Release(ctx, contracts.ReleaseRequest{SlotID: "slot-park-rel", Holder: "team/a", Discard: true}); err != nil {
		t.Fatal(err)
	}
	assertCleared("slot-park-rel", "Release(parked)")

	insp.existingCtrs["ctr-slot-act-rel"] = true
	_, _ = mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "team/a", SlotID: "slot-act-rel", Profile: fileAppProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}})
	_, _ = mgr.Release(ctx, contracts.ReleaseRequest{SlotID: "slot-act-rel", Holder: "team/a", Discard: true})
	assertCleared("slot-act-rel", "Release(active)+cleanupSlotResources")

	maxOne := 1
	_ = mgr.SetQuota(ctx, "quota-grp", &maxOne)
	insp.existingCtrs["ctr-slot-q1"] = true
	_, _ = mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "quota-grp/w1", SlotID: "slot-q1", Profile: fileAppProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}})
	backdateSlotActivity := func(sID string) {
		lp := filepath.Join(stateDir, "leases", sID+".json")
		raw, _ := os.ReadFile(lp)
		var rec contracts.LeaseRecord
		_ = json.Unmarshal(raw, &rec)
		rec.LastActivityAt = time.Now().UTC().Add(-1 * time.Hour)
		b, _ := json.Marshal(rec)
		_ = os.WriteFile(lp, b, 0o600)
	}
	backdateSlotActivity("slot-q1")
	_ = mgr.ReconcileStartup(ctx)
	_ = authMgr.BindSlotCredentials(ctx, "slot-q1", "acme/demo-app", fileAppProf, &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM})
	insp.existingCtrs["ctr-slot-q2"] = true
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "quota-grp/w2", SlotID: "slot-q2", Profile: fileAppProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}}); err != nil {
		t.Fatalf("quota eviction Acquire failed: %v", err)
	}
	assertCleared("slot-q1", "evictClaimedSlot")

	backdateSlotActivity("slot-q2")
	_ = mgr.ReconcileStartup(ctx)
	_ = authMgr.BindSlotCredentials(ctx, "slot-q2", "acme/demo-app", fileAppProf, &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM})
	if evicted, err := mgr.RunFastCleanOnce(ctx); err != nil || evicted != 1 {
		t.Fatalf("RunFastCleanOnce expected 1 evicted, got (%d, %v)", evicted, err)
	}
	assertCleared("slot-q2", "FastClean")

	insp.existingCtrs["ctr-slot-rev"] = true
	_, _ = mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "team/r", SessionID: "s-rev", SlotID: "slot-rev", Profile: fileAppProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}})
	wsRev, _, _ := sim.dirsFor("slot-rev")
	repoRev := filepath.Join(wsRev, "demo-app")
	runLeaseGit(t, repoRev, "checkout", "-b", "feat/rev-drift")
	_ = os.WriteFile(filepath.Join(repoRev, "rev.txt"), []byte("r\n"), 0o644)
	runLeaseGit(t, repoRev, "add", "rev.txt")
	runLeaseGit(t, repoRev, "-c", "user.name=Old", "-c", "user.email=old-rev@example.com", "commit", "-m", "rev")
	_, _ = mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-rev", Holder: "team/r", SessionID: "s-rev"})
	_ = authMgr.BindSlotCredentials(ctx, "slot-rev", "acme/demo-app", fileAppProf, &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM})
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "team/r", SessionID: "s-rev", SlotID: "slot-rev", Profile: fileAppProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}}); !contracts.IsCode(err, contracts.ErrIdentityDrift) {
		t.Fatalf("expected ERR_IDENTITY_DRIFT triggering revertParked, got %v", err)
	}
	assertCleared("slot-rev", "revertParked")

	ramAppProf := *fileAppProf
	ramAppProf.SecretSource, ramAppProf.SecretFile, ramAppProf.SecretKey = contracts.SecretSourceRAM, "", "survive-ram-app"
	_ = authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "survive-ram-app", v3RSAPrivPEM)
	insp.existingCtrs["ctr-slot-survive"] = true
	_, _ = mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "team/s", SlotID: "slot-survive", Profile: &ramAppProf})
	insp.existingCtrs["ctr-slot-vanished"] = true
	_, _ = mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "team/v", SlotID: "slot-vanished", Profile: fileAppProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}})
	insp.existingCtrs["ctr-slot-vanished"] = false
	authMgr.ClearSlotCredentials("slot-survive")
	if err := mgr.ReconcileStartup(ctx); err != nil {
		t.Fatal(err)
	}
	assertCleared("slot-vanished", "ReconcileStartup(vanished)")
	stSurv, tokSurv, errSurv := querySlotTokenBrokerSocket(t, filepath.Join(stateDir, "gateway", "slot-survive", "auth", "token.sock"), "")
	if stSurv != 200 || !strings.Contains(tokSurv, "inst71_demo-app") {
		t.Fatalf("post-restart empty-repo /token?repo= failed: status=%d tok=%q err=%q", stSurv, tokSurv, errSurv)
	}
	if raw, _ := os.ReadFile(filepath.Join(stateDir, "gateway", "slot-survive", "git_policy.json")); !strings.Contains(string(raw), `"auth_mode": "app"`) {
		t.Fatalf("expected ReconcileStartup to preserve auth_mode=app, got %s", string(raw))
	}

	sd, hasShutdown := any(mgr).(interface{ Shutdown() })
	if !hasShutdown {
		t.Fatal("expected *lease.Manager to implement Shutdown()")
	}
	_ = authMgr.BindSlotCredentials(ctx, "slot-extra-shutdown", "acme/demo-app", fileAppProf, &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM})
	sd.Shutdown()
	assertCleared("slot-extra-shutdown", "Shutdown")
}

func TestAuthV3_WarmReuseResetTokenMintAndActiveResumeDriftPreservesBinding(t *testing.T) {
	ctx := context.Background()
	fakeGH := newV3FakeGitHub(t)
	stateDir := filepath.Join(os.TempDir(), fmt.Sprintf("ado-waking-%d", time.Now().UnixNano()))
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	sim := newV3SlotContainerSim(t)
	projDir := filepath.Join(t.TempDir(), "demo-app")
	_ = createV3HostGitRepo(t, projDir, "https://github.com/acme/demo-app.git")
	cloner := &clonerStub{id: &contracts.ProjectIdentity{ProjectKey: "w1a2b3c4", ProjectLabel: "demo-app", CanonicalRoot: projDir, BaseName: "demo-app"}}
	authMgr := auth.New(auth.Config{StateDir: stateDir, RuntimeDir: filepath.Join(stateDir, "rt"), HTTPClient: fakeGH.Client(), GitHubAPIBaseURL: "https://api.github.test", DockerExec: sim.authDockerExec})
	ghSrc := filepath.Join(t.TempDir(), "ado-gh")
	_ = os.WriteFile(ghSrc, []byte("#!/bin/sh\n"), 0o755)
	gitMgr := gitops.New(gitops.Config{DockerExec: sim.gitopsDockerExec, SlotGHSourcePath: ghSrc})
	gwMgr := gateway.New(gateway.Config{StateDir: stateDir, Runner: noopGatewayCommandRunner{}})
	insp := &lifecycleInspector{fakeInspector: fakeInspector{existingCtrs: map[string]bool{"ctr-slot-w1": true, "ctr-slot-act": true}}}
	mgr := lease.New(lease.Dependencies{
		StateDir: stateDir, ProjectMgr: cloner, Gateway: gwMgr, Devcontainer: &fakeDevcontainer{},
		Auth: authMgr, GitOps: gitMgr, DockerInspect: insp,
	})
	appProf, tokProf := v3DemoProfiles()

	// 1. Park a slot (clearing persisted Profile to nil), then warm-reuse it with tokProf and query token.sock inside ResetWarmSlot.
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{Project: "acme/demo-app", Holder: "h1", SessionID: "s1", SlotID: "slot-w1", Profile: appProf, Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM}}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-w1", Holder: "h1", SessionID: "s1"}); err != nil {
		t.Fatal(err)
	}
	lp := filepath.Join(stateDir, "leases", "slot-w1.json")
	rawLease, _ := os.ReadFile(lp)
	var parkedRec contracts.LeaseRecord
	_ = json.Unmarshal(rawLease, &parkedRec)
	parkedRec.Profile = nil
	rawNilProf, _ := json.Marshal(parkedRec)
	_ = os.WriteFile(lp, rawNilProf, 0o600)
	_ = mgr.ReconcileStartup(ctx)
	sockW1 := filepath.Join(stateDir, "gateway", "slot-w1", "auth", "token.sock")
	var resetHookCalls int
	sim.onResetFetch = func(slotID string) error {
		resetHookCalls++
		st, tok, errMsg := querySlotTokenBrokerSocket(t, sockW1, "acme/demo-app")
		if st != 200 || tok != fakeGH.pat {
			return fmt.Errorf("token.sock during ResetWarmSlot on %s returned status=%d tok=%q err=%q", slotID, st, tok, errMsg)
		}
		return nil
	}
	reused, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: "acme/demo-app", Holder: "h1", SessionID: "s1", Profile: tokProf,
		Credentials: &contracts.EphemeralCredentials{ForgeSecret: fakeGH.pat, SigningPrivateKey: v3EdPrivPEM},
	})
	if err != nil || !reused.Reused || resetHookCalls != 1 {
		t.Fatalf("expected warm reuse with in-flight ResetWarmSlot token.sock mint to succeed (calls=%d), got resp=%+v err=%v", resetHookCalls, reused, err)
	}

	// Verify failed ResetWarmSlot during warm reuse rolls back waking state and wipes newly bound RAM credentials.
	_, _ = mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-w1", Holder: "h1", SessionID: "s1"})
	sim.onResetFetch = func(string) error { return fmt.Errorf("simulated fetch failure") }
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: "acme/demo-app", Holder: "h1", SessionID: "s1", SlotID: "slot-w1", Profile: appProf,
		Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM},
	}); err == nil {
		t.Fatal("expected warm reuse to fail when ResetWarmSlot fails")
	}
	sim.onResetFetch = nil
	if _, err := os.Stat(sockW1); !os.IsNotExist(err) {
		t.Fatalf("expected PauseGateway on failed warm-reuse rollback to close token.sock, err=%v", err)
	}
	_, _ = gwMgr.EnsureTokenBroker("slot-w1")
	if st, _, _ := querySlotTokenBrokerSocket(t, sockW1, "acme/demo-app"); st == 200 {
		t.Fatal("expected token.sock to reject parked slot after failed warm-reuse rollback")
	}
	if _, _, err := authMgr.MintSlotGitToken(ctx, "slot-w1", "acme/demo-app", nil); !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected failed warm-reuse rollback to clear bound RAM credentials, got %v", err)
	}
	var resumeInstallCalls int
	sim.onInstallGH = func(slotID string) error {
		resumeInstallCalls++
		if st, tok, errMsg := querySlotTokenBrokerSocket(t, sockW1, "acme/demo-app"); st != 200 || tok != fakeGH.pat {
			return fmt.Errorf("token.sock during parked Resume on %s returned status=%d tok=%q err=%q", slotID, st, tok, errMsg)
		}
		return nil
	}
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{
		SlotID: "slot-w1", Holder: "h1", SessionID: "s1", Profile: tokProf,
		Credentials: &contracts.EphemeralCredentials{ForgeSecret: fakeGH.pat, SigningPrivateKey: v3EdPrivPEM},
	}); err != nil || resumeInstallCalls != 1 {
		t.Fatalf("expected parked Resume in-flight token.sock mint to succeed (calls=%d): %v", resumeInstallCalls, err)
	}
	sim.onInstallGH = nil

	// 2. Active SecretSourceFile slot with unpushed commits preserves RAM binding when Resume rejects on ERR_IDENTITY_DRIFT.
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: "acme/demo-app", Holder: "h1", SessionID: "s1", SlotID: "slot-act", Profile: tokProf,
		Credentials: &contracts.EphemeralCredentials{ForgeSecret: fakeGH.pat, SigningPrivateKey: v3EdPrivPEM},
	}); err != nil {
		t.Fatal(err)
	}
	wsAct, _, _ := sim.dirsFor("slot-act")
	repoAct := filepath.Join(wsAct, "demo-app")
	runLeaseGit(t, repoAct, "checkout", "-b", "feat/active-work")
	_ = os.WriteFile(filepath.Join(repoAct, "active.txt"), []byte("work\n"), 0o644)
	runLeaseGit(t, repoAct, "add", "active.txt")
	runLeaseGit(t, repoAct, "-c", "commit.gpgsign=false", "-c", "user.name="+tokProf.GitUserName, "-c", "user.email="+tokProf.GitUserEmail, "commit", "-m", "active commit")

	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{
		SlotID: "slot-act", Holder: "h2", SessionID: "s2", Takeover: true, Profile: appProf,
		Credentials: &contracts.EphemeralCredentials{ForgeSecret: v3RSAPrivPEM},
	}); !contracts.IsCode(err, contracts.ErrIdentityDrift) {
		t.Fatalf("expected ERR_IDENTITY_DRIFT on active-slot Resume with mismatched profile, got %v", err)
	}
	sockAct := filepath.Join(stateDir, "gateway", "slot-act", "auth", "token.sock")
	if st, tok, errMsg := querySlotTokenBrokerSocket(t, sockAct, "acme/demo-app"); st != 200 || tok != fakeGH.pat {
		t.Fatalf("expected active SecretSourceFile slot /token minting intact after rejected Resume, got status=%d tok=%q err=%q", st, tok, errMsg)
	}
}

type upFailableDevcontainer struct {
	*fakeDevcontainer
	failUp *atomic.Bool
}

func (u *upFailableDevcontainer) Up(ctx context.Context, slotID, ws, cfg string) (string, error) {
	if u.failUp != nil && u.failUp.Load() {
		return "", contracts.NewError(contracts.ErrInternal, "simulated Up failure")
	}
	return u.fakeDevcontainer.Up(ctx, slotID, ws, cfg)
}
