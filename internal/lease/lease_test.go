package lease_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/auth"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/gateway"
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
	mu             sync.Mutex
	upBlockCh      chan struct{}
	upStartedCh    chan struct{}
	lastExecEnv    map[string]string
	lastExecCwd    string
	lastExecCmd    []string
	execDelay      time.Duration
	downCalls      []string
	readConfigWS   []string
	buildWS        []string
	upWS           []string
	readConfigFn   func() *contracts.DevcontainerConfig
	onUp           func(slotID string)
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
	f.mu.Unlock()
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
	if acq.State != contracts.SlotStateActive || acq.LeaseToken == "" {
		t.Fatalf("unexpected acquire response: %+v", acq)
	}

	// Lease file mode 0600 and raw token not stored on disk.
	leaseFile := filepath.Join(stateDir, "leases", "slot-100.json")
	info, err := os.Stat(leaseFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 lease file, err=%v mode=%#o", err, info.Mode().Perm())
	}
	rawBytes, _ := os.ReadFile(leaseFile)
	if stringsContain(string(rawBytes), acq.LeaseToken) {
		t.Fatal("raw lease_token must not be persisted on disk")
	}

	// LeaseCheck valid.
	sum := sha256.Sum256([]byte(acq.LeaseToken))
	tokSHA := hex.EncodeToString(sum[:])
	chk, err := mgr.LeaseCheck(ctx, contracts.LeaseCheckRequest{
		SlotID:      "slot-100",
		Project:     acq.ProjectKey,
		SessionID:   "sess-xyz",
		TokenSHA256: tokSHA,
	})
	if err != nil || !chk.Valid {
		t.Fatalf("expected LeaseCheck valid, got (%+v, %v)", chk, err)
	}
	badChk, _ := mgr.LeaseCheck(ctx, contracts.LeaseCheckRequest{SlotID: "slot-100", SessionID: "wrong"})
	if badChk.Valid {
		t.Fatal("expected LeaseCheck invalid for mismatched session_id")
	}

	// Exec rejects invalid token.
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:     "slot-100",
		LeaseToken: "wrong-token",
		Command:    []string{"echo", "hi"},
	}); !contracts.IsCode(err, contracts.ErrLeaseTokenInvalid) {
		t.Fatalf("expected ErrLeaseTokenInvalid, got %v", err)
	}

	// Exec admits via Scheduler and strips forge tokens.
	res, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:     "slot-100",
		LeaseToken: acq.LeaseToken,
		Command:    []string{"echo", "hi"},
		Env:        map[string]string{"FOO": "bar", "GH_TOKEN": "ghp_shouldNotPass"},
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
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: "slot-100", Holder: "team/chat-1", Reason: "pause"}); err != nil {
		t.Fatalf("Park failed: %v", err)
	}
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:     "slot-100",
		LeaseToken: acq.LeaseToken,
		Command:    []string{"echo"},
	}); !contracts.IsCode(err, contracts.ErrInvalidState) {
		t.Fatalf("expected ErrInvalidState on parked slot Exec, got %v", err)
	}

	rel, err := mgr.Release(ctx, contracts.ReleaseRequest{SlotID: "slot-100", Holder: "team/chat-1", Discard: true})
	if err != nil || !rel.Released || rel.State != contracts.SlotStateRemoved {
		t.Fatalf("Release failed: (%+v, %v)", rel, err)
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
		Cwd:        "pin-vault",
		Command:    []string{"pwd"},
	}); err != nil {
		t.Fatalf("relative cwd Exec failed: %v", err)
	}
	if dc.lastExecCwd != "/workspaces/pin-vault" {
		t.Fatalf("expected cwd /workspaces/pin-vault, got %q", dc.lastExecCwd)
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
	rec               *orderedLifecycleRecorder
	stoppedCtrs       []string
	stoppedSlots      []string
	startedSlots      []string
	startedCtrs       []string
	removedSlots      []string
	startErrByCtr     map[string]error
	sidecarRunning    map[string]bool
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

func (g *dynamicGitOps) ResetWarmSlot(context.Context, string, []contracts.RepoStatus) error { return nil }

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
