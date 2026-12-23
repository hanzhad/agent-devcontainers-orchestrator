package lease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/config"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type gcTestDevcontainer struct {
	mu          sync.Mutex
	onDown      func(slotID, cfgPath string, removeVolumes bool) error
	onUp        func(slotID string) (string, error)
	downCalls   []string
	downCfgPath []string
}

func (f *gcTestDevcontainer) ReadConfiguration(_ context.Context, _ string, _ string) (*contracts.DevcontainerConfig, error) {
	return &contracts.DevcontainerConfig{Name: "test"}, nil
}
func (f *gcTestDevcontainer) Build(_ context.Context, _ string, _ string, _ bool) error { return nil }
func (f *gcTestDevcontainer) Up(_ context.Context, slotID string, _ string, _ string) (string, error) {
	f.mu.Lock()
	fn := f.onUp
	f.mu.Unlock()
	if fn != nil {
		return fn(slotID)
	}
	return "ctr-" + slotID, nil
}
func (f *gcTestDevcontainer) Exec(_ context.Context, _ string, _ string, _ []string, _ map[string]string) (int, string, string, error) {
	return 0, "", "", nil
}
func (f *gcTestDevcontainer) Down(_ context.Context, slotID, cfgPath string, removeVolumes bool) error {
	f.mu.Lock()
	f.downCalls = append(f.downCalls, slotID)
	f.downCfgPath = append(f.downCfgPath, cfgPath)
	fn := f.onDown
	f.mu.Unlock()
	if fn != nil {
		return fn(slotID, cfgPath, removeVolumes)
	}
	return nil
}

type gcTestCleanupRunner struct {
	gcTestDevcontainer
	cleanupCalls []cleanupCall
	cleanupErr   error
	onCleanup    func(slotID, configPath, workspaceVolume string, dataVolumes []string, removeVolumes bool) error
}

type cleanupCall struct {
	slotID          string
	configPath      string
	workspaceVolume string
	dataVolumes     []string
	removeVolumes   bool
}

func (f *gcTestCleanupRunner) CleanupSlot(_ context.Context, slotID, configPath, workspaceVolume string, dataVolumes []string, removeVolumes bool) error {
	f.mu.Lock()
	f.cleanupCalls = append(f.cleanupCalls, cleanupCall{
		slotID:          slotID,
		configPath:      configPath,
		workspaceVolume: workspaceVolume,
		dataVolumes:     append([]string(nil), dataVolumes...),
		removeVolumes:   removeVolumes,
	})
	fn := f.onCleanup
	err := f.cleanupErr
	f.mu.Unlock()
	if fn != nil {
		return fn(slotID, configPath, workspaceVolume, dataVolumes, removeVolumes)
	}
	return err
}

type gcTestImageCleanerRunner struct {
	gcTestDevcontainer
	events       *[]string
	removedImgs  []string
	removeImgErr error
}

func (f *gcTestImageCleanerRunner) RemoveSlotImages(_ context.Context, slotID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedImgs = append(f.removedImgs, slotID)
	if f.events != nil {
		*f.events = append(*f.events, "remove-images:"+slotID)
	}
	return f.removeImgErr
}

type gcTestInspector struct {
	mu          sync.Mutex
	exists      map[string]bool
	ctrs        []LabeledContainer
	nets        []string
	vols        []LabeledVolume
	removedCtrs []string
	removedNets []string
	removedVols []string
	events      *[]string
}

func (i *gcTestInspector) ContainerExists(_ context.Context, id string) (bool, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.exists[id], nil
}
func (i *gcTestInspector) ContainerCPUUsagePercent(_ context.Context, _ string) (float64, error) {
	return 0, nil
}
func (i *gcTestInspector) ListLabeledResources(_ context.Context) ([]LabeledContainer, []string, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]LabeledContainer(nil), i.ctrs...), append([]string(nil), i.nets...), nil
}
func (i *gcTestInspector) ListLabeledVolumes(_ context.Context) ([]LabeledVolume, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]LabeledVolume(nil), i.vols...), nil
}
func (i *gcTestInspector) RemoveContainer(_ context.Context, id string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.removedCtrs = append(i.removedCtrs, id)
	if i.events != nil {
		*i.events = append(*i.events, "remove-container:"+id)
	}
	return nil
}
func (i *gcTestInspector) RemoveNetwork(_ context.Context, name string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.removedNets = append(i.removedNets, name)
	if i.events != nil {
		*i.events = append(*i.events, "remove-network:"+name)
	}
	return nil
}
func (i *gcTestInspector) EnsureVolume(_ context.Context, _ string, _ map[string]string) error {
	return nil
}
func (i *gcTestInspector) RemoveVolume(_ context.Context, name string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.removedVols = append(i.removedVols, name)
	if i.events != nil {
		*i.events = append(*i.events, "remove-volume:"+name)
	}
	return nil
}

type gcTestGateway struct{}

func (gcTestGateway) StartGateway(_ context.Context, slotID string, _ []string, _ []contracts.PortSpec) (string, string, map[string]string, error) {
	return "gw-" + slotID, "ado-net-" + slotID, nil, nil
}
func (gcTestGateway) UpdateAllowedHosts(_ context.Context, _ string, _ []string) error { return nil }
func (gcTestGateway) StopGateway(_ context.Context, _ string) error                    { return nil }
func (gcTestGateway) InspectPorts(_ context.Context, _ string, _ []contracts.PortSpec) (map[string]string, error) {
	return nil, nil
}

type gcTestConfigLoader struct {
	mu       sync.Mutex
	lastOpts contracts.ComposeGenOptions
	called   bool
}

func (l *gcTestConfigLoader) Discover(_ context.Context, projectRoot string, inlineJSON string) (*contracts.DiscoveredConfig, error) {
	return &contracts.DiscoveredConfig{
		ProjectRoot: projectRoot,
		InlineJSON:  inlineJSON,
		Merged:      &contracts.DevcontainerConfig{Name: "test"},
	}, nil
}
func (l *gcTestConfigLoader) GenerateSlotConfig(_ context.Context, _ *contracts.DiscoveredConfig, opts contracts.ComposeGenOptions) (*contracts.SanitizedComposePlan, error) {
	l.mu.Lock()
	l.lastOpts = opts
	l.called = true
	l.mu.Unlock()
	slotDir := filepath.Join(opts.StateDir, "generated", opts.SlotID)
	return &contracts.SanitizedComposePlan{
		SlotDir:              slotDir,
		DevcontainerJSONPath: filepath.Join(slotDir, "devcontainer.json"),
		MergedConfig:         &contracts.DevcontainerConfig{Name: "test"},
	}, nil
}

type gcTestProjectMgr struct {
	wsDir string
}

func (p *gcTestProjectMgr) ResolveIdentity(_ context.Context, _ string) (*contracts.ProjectIdentity, error) {
	return &contracts.ProjectIdentity{
		ProjectKey:    "proj-k1",
		ProjectLabel:  "demo",
		CanonicalRoot: p.wsDir,
		BaseName:      "demo",
	}, nil
}
func (p *gcTestProjectMgr) Init(_ context.Context, _ contracts.InitRequest) (*contracts.InitResponse, error) {
	return &contracts.InitResponse{}, nil
}
func (p *gcTestProjectMgr) Create(_ context.Context, _ contracts.ProjectCreateRequest) (*contracts.ProjectCreateResponse, error) {
	return &contracts.ProjectCreateResponse{}, nil
}
func (p *gcTestProjectMgr) Sync(_ context.Context, _ contracts.ProjectSyncRequest) (*contracts.ProjectSyncResponse, error) {
	return &contracts.ProjectSyncResponse{}, nil
}
func (p *gcTestProjectMgr) SetRemote(_ context.Context, _ contracts.SetRemoteRequest) (*contracts.SetRemoteResponse, error) {
	return &contracts.SetRemoteResponse{}, nil
}

type gcTestValidator struct{}

func (gcTestValidator) ValidateStatic(_ context.Context, _ *contracts.DiscoveredConfig) (*contracts.ValidationReport, error) {
	return &contracts.ValidationReport{Valid: true}, nil
}
func (gcTestValidator) ValidatePostRead(_ context.Context, _ *contracts.DevcontainerConfig, _ string) (*contracts.ValidationReport, error) {
	return &contracts.ValidationReport{Valid: true}, nil
}

func TestProtectedSlotIDs_AllNonRemovedAndCopied(t *testing.T) {
	m := New(Dependencies{
		StateDir:      t.TempDir(),
		DockerInspect: &gcTestInspector{},
	})

	states := map[string]contracts.SlotState{
		"slot-creating":  contracts.SlotStateCreating,
		"slot-active":    contracts.SlotStateActive,
		"slot-parked":    contracts.SlotStateParked,
		"slot-releasing": contracts.SlotStateReleasing,
		"slot-evicting":  contracts.SlotStateEvicting,
		"slot-failed":    contracts.SlotStateFailed,
		"slot-removed":   contracts.SlotStateRemoved,
	}
	m.mu.Lock()
	for id, st := range states {
		m.slots[id] = &contracts.LeaseRecord{SlotID: id, State: st}
	}
	m.mu.Unlock()

	got := m.ProtectedSlotIDs()
	want := map[string]struct{}{
		"slot-creating":  {},
		"slot-active":    {},
		"slot-parked":    {},
		"slot-releasing": {},
		"slot-evicting":  {},
		"slot-failed":    {},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ProtectedSlotIDs() = %v, want %v", got, want)
	}

	// Mutating returned map must not affect internal state.
	delete(got, "slot-active")
	got["slot-mutated"] = struct{}{}

	gotAgain := m.ProtectedSlotIDs()
	if !reflect.DeepEqual(gotAgain, want) {
		t.Fatalf("ProtectedSlotIDs() after caller mutation = %v, want %v", gotAgain, want)
	}
}

func TestReserveSlotWithQuotaWait_RejectsDuplicateAnyState(t *testing.T) {
	allStates := []contracts.SlotState{
		contracts.SlotStateCreating,
		contracts.SlotStateActive,
		contracts.SlotStateParked,
		contracts.SlotStateReleasing,
		contracts.SlotStateEvicting,
		contracts.SlotStateFailed,
		contracts.SlotStateRemoved,
	}
	for _, st := range allStates {
		t.Run(string(st), func(t *testing.T) {
			m := New(Dependencies{
				StateDir:      t.TempDir(),
				DockerInspect: &gcTestInspector{},
			})
			m.mu.Lock()
			m.slots["slot-dup"] = &contracts.LeaseRecord{SlotID: "slot-dup", State: st}
			m.mu.Unlock()

			_, _, err := m.reserveSlotWithQuotaWait(
				context.Background(),
				"holder-a",
				contracts.AcquireRequest{SlotID: "slot-dup", TimeoutSec: 1},
				"proj-k1", "demo", "/repo", "demo",
				false, 600, 1024,
				true, "inline", "sha", nil,
				nil, nil,
			)
			if err == nil {
				t.Fatalf("expected ErrSlotBusy when m.slots[slot-dup] exists in state %s, got nil", st)
			}
			if !contracts.IsCode(err, contracts.ErrSlotBusy) {
				t.Fatalf("expected ErrSlotBusy for state %s, got %v", st, err)
			}
		})
	}
}

func TestAbortCreating_CleanupBeforeDeleteAndNotify(t *testing.T) {
	stateDir := t.TempDir()
	wsDir := t.TempDir()
	const slotID = "slot-abort-order"

	var m *Manager
	var protectedDuringCleanup bool
	var presentInSlotsDuringCleanup bool
	var waiterCh chan struct{}
	var waiterSignaledDuringCleanup bool

	dc := &gcTestDevcontainer{
		onUp: func(_ string) (string, error) {
			return "", errors.New("boom during up")
		},
		onDown: func(gotSlot, _ string, _ bool) error {
			if gotSlot != slotID {
				return nil
			}
			if _, ok := m.ProtectedSlotIDs()[slotID]; ok {
				protectedDuringCleanup = true
			}
			m.mu.Lock()
			_, presentInSlotsDuringCleanup = m.slots[slotID]
			m.mu.Unlock()
			select {
			case <-waiterCh:
				waiterSignaledDuringCleanup = true
			default:
			}
			return nil
		},
	}

	m = New(Dependencies{
		StateDir:      stateDir,
		InstanceID:    "inst-abort",
		ConfigLoader:  &gcTestConfigLoader{},
		Validator:     gcTestValidator{},
		ProjectMgr:    &gcTestProjectMgr{wsDir: wsDir},
		Gateway:       gcTestGateway{},
		Devcontainer:  dc,
		DockerInspect: &gcTestInspector{},
	})

	// Register a waiter channel to assert notifyWaiters() fires AFTER cleanup finishes.
	m.mu.Lock()
	waiterCh = make(chan struct{}, 1)
	m.waiters[999] = waiterCh
	m.mu.Unlock()

	_, err := m.Acquire(context.Background(), contracts.AcquireRequest{
		Holder:     "holder-a",
		Project:    "owner/repo",
		SlotID:     slotID,
		InlineJSON: `{"image":"golang:1.24"}`,
	})
	if err == nil {
		t.Fatal("expected Acquire to fail when Up returns an error")
	}

	if !protectedDuringCleanup {
		t.Fatal("expected slotID to remain in ProtectedSlotIDs() during abortCreating cleanup")
	}
	if !presentInSlotsDuringCleanup {
		t.Fatal("expected m.slots[slotID] to remain present during abortCreating cleanup")
	}
	if waiterSignaledDuringCleanup {
		t.Fatal("expected notifyWaiters() NOT to fire until after cleanupSlotResources finishes")
	}

	select {
	case <-waiterCh:
	default:
		t.Fatal("expected notifyWaiters() to fire after abortCreating completes")
	}

	m.mu.Lock()
	_, stillPresent := m.slots[slotID]
	m.mu.Unlock()
	if stillPresent {
		t.Fatal("expected m.slots[slotID] to be deleted after abortCreating completes")
	}
}

func TestCleanupSlotResources_DelegatesToSlotCleanupRunnerWithFallback(t *testing.T) {
	t.Run("delegates to CleanupSlot with config on disk and skips DockerInspect fallback on nil", func(t *testing.T) {
		stateDir := t.TempDir()
		const slotID = "slot-clean-1"
		genDir := filepath.Join(stateDir, "generated", slotID)
		if err := os.MkdirAll(genDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(genDir, "devcontainer.json")
		if err := os.WriteFile(cfgPath, []byte(`{"image":"golang:1.24"}`), 0o600); err != nil {
			t.Fatal(err)
		}

		var cfgExistsDuringCleanup bool
		dc := &gcTestCleanupRunner{
			onCleanup: func(_, gotCfg, _ string, _ []string, _ bool) error {
				_, statErr := os.Stat(gotCfg)
				cfgExistsDuringCleanup = (statErr == nil)
				return nil
			},
		}
		insp := &gcTestInspector{}
		m := New(Dependencies{
			StateDir:      stateDir,
			Devcontainer:  dc,
			DockerInspect: insp,
		})

		rec := &contracts.LeaseRecord{
			SlotID:             slotID,
			PrimaryContainerID: "ctr-primary",
			GatewayContainerID: "ctr-gw",
			NetworkName:        "ado-net-" + slotID,
			WorkspaceVolume:    "ado-ws-" + slotID,
			DataVolumes:        []string{"pgdata", "cache"},
		}
		m.cleanupSlotResources(context.Background(), rec, true)

		if len(dc.cleanupCalls) != 1 {
			t.Fatalf("expected 1 CleanupSlot call, got %d", len(dc.cleanupCalls))
		}
		call := dc.cleanupCalls[0]
		if call.slotID != slotID || call.configPath != cfgPath || call.workspaceVolume != rec.WorkspaceVolume || !call.removeVolumes {
			t.Fatalf("unexpected CleanupSlot args: %+v", call)
		}
		wantDataVols := []string{
			config.SlotDataVolumeName(slotID, "pgdata"),
			config.SlotDataVolumeName(slotID, "cache"),
		}
		if !reflect.DeepEqual(call.dataVolumes, wantDataVols) {
			t.Fatalf("CleanupSlot dataVolumes = %v, want %v", call.dataVolumes, wantDataVols)
		}
		if !cfgExistsDuringCleanup {
			t.Fatal("expected configPath to exist on disk during CleanupSlot before generated dir deletion")
		}
		if len(dc.downCalls) != 0 {
			t.Fatalf("expected Down NOT to be called when CleanupSlot is implemented, got %v", dc.downCalls)
		}
		if len(insp.removedCtrs) != 0 || len(insp.removedNets) != 0 || len(insp.removedVols) != 0 {
			t.Fatalf("expected DockerInspect fallback NOT to be called when CleanupSlot succeeds; got ctrs=%v nets=%v vols=%v",
				insp.removedCtrs, insp.removedNets, insp.removedVols)
		}
		if _, err := os.Stat(genDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected generated dir %s to be deleted after cleanup, stat err=%v", genDir, err)
		}
	})

	t.Run("calls DockerInspect fallback when CleanupSlot returns error", func(t *testing.T) {
		const slotID = "slot-clean-err"
		dc := &gcTestCleanupRunner{cleanupErr: errors.New("cleanup failed")}
		insp := &gcTestInspector{}
		m := New(Dependencies{
			StateDir:      t.TempDir(),
			Devcontainer:  dc,
			DockerInspect: insp,
		})
		rec := &contracts.LeaseRecord{
			SlotID:             slotID,
			PrimaryContainerID: "ctr-primary",
			GatewayContainerID: "ctr-gw",
			NetworkName:        "ado-net-" + slotID,
			WorkspaceVolume:    "ado-ws-" + slotID,
			DataVolumes:        []string{"pgdata"},
		}
		m.cleanupSlotResources(context.Background(), rec, true)

		if len(dc.cleanupCalls) != 1 {
			t.Fatalf("expected 1 CleanupSlot call, got %d", len(dc.cleanupCalls))
		}
		if len(insp.removedCtrs) != 2 || len(insp.removedNets) != 1 || len(insp.removedVols) != 2 {
			t.Fatalf("expected DockerInspect fallback on CleanupSlot error; got ctrs=%v nets=%v vols=%v",
				insp.removedCtrs, insp.removedNets, insp.removedVols)
		}
	})

	t.Run("falls back to Down and DockerInspect when CleanupSlot not implemented", func(t *testing.T) {
		stateDir := t.TempDir()
		const slotID = "slot-clean-down"
		genDir := filepath.Join(stateDir, "generated", slotID)
		if err := os.MkdirAll(genDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(genDir, "devcontainer.json")
		if err := os.WriteFile(cfgPath, []byte(`{"image":"golang:1.24"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		dc := &gcTestDevcontainer{}
		insp := &gcTestInspector{}
		m := New(Dependencies{
			StateDir:      stateDir,
			Devcontainer:  dc,
			DockerInspect: insp,
		})
		rec := &contracts.LeaseRecord{
			SlotID:             slotID,
			PrimaryContainerID: "ctr-primary",
			NetworkName:        "ado-net-" + slotID,
			WorkspaceVolume:    "ado-ws-" + slotID,
		}
		m.cleanupSlotResources(context.Background(), rec, true)

		if !reflect.DeepEqual(dc.downCalls, []string{slotID}) {
			t.Fatalf("expected Down fallback call for %s, got %v", slotID, dc.downCalls)
		}
		if !reflect.DeepEqual(dc.downCfgPath, []string{cfgPath}) {
			t.Fatalf("expected Down cfgPath %s, got %v", cfgPath, dc.downCfgPath)
		}
		if len(insp.removedCtrs) != 1 || len(insp.removedNets) != 1 || len(insp.removedVols) != 1 {
			t.Fatalf("expected DockerInspect fallback for legacy Down mock; got ctrs=%v nets=%v vols=%v",
				insp.removedCtrs, insp.removedNets, insp.removedVols)
		}
	})

	t.Run("calls DockerInspect fallback when Devcontainer is nil", func(t *testing.T) {
		const slotID = "slot-clean-nil"
		insp := &gcTestInspector{}
		m := New(Dependencies{
			StateDir:      t.TempDir(),
			DockerInspect: insp,
		})
		rec := &contracts.LeaseRecord{
			SlotID:             slotID,
			PrimaryContainerID: "ctr-primary",
			NetworkName:        "ado-net-" + slotID,
			WorkspaceVolume:    "ado-ws-" + slotID,
		}
		m.cleanupSlotResources(context.Background(), rec, true)

		if len(insp.removedCtrs) != 1 || len(insp.removedNets) != 1 || len(insp.removedVols) != 1 {
			t.Fatalf("expected DockerInspect fallback when Devcontainer is nil; got ctrs=%v nets=%v vols=%v",
				insp.removedCtrs, insp.removedNets, insp.removedVols)
		}
	})
}

func TestDockerBinPropagatesAndIsDockerNotFoundOutput(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "docker.log")
	fakeDocker := filepath.Join(dir, "fake-docker.sh")
	script := fmt.Sprintf("#!/bin/sh\necho \"$@\" >> %q\nif [ \"$1\" = \"inspect\" ]; then echo true; fi\n", logFile)
	if err := os.WriteFile(fakeDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	m := New(Dependencies{
		StateDir:  t.TempDir(),
		DockerBin: fakeDocker,
	})
	cli, ok := m.deps.DockerInspect.(*dockerCLIInspector)
	if !ok {
		t.Fatalf("expected *dockerCLIInspector, got %T", m.deps.DockerInspect)
	}
	exists, err := cli.ContainerExists(context.Background(), "ctr-123")
	if err != nil {
		t.Fatalf("ContainerExists with custom DockerBin failed: %v", err)
	}
	if !exists {
		t.Fatal("expected ContainerExists to return true from fake DockerBin")
	}
	logged, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("expected custom DockerBin to be invoked and write log: %v", err)
	}
	if !strings.Contains(string(logged), "inspect -f {{.State.Running}} ctr-123") {
		t.Fatalf("unexpected fake DockerBin args: %q", string(logged))
	}

	shouldMatch := []string{
		"Error response from daemon: no such volume: ado-ws-slot-1",
		"Error response from daemon: no such network: ado-net-slot-1",
		"Error response from daemon: no such image: vsc-slot-1:latest",
		"No such container: abc",
		"container is not running",
		"object not found",
	}
	for _, msg := range shouldMatch {
		if !isDockerNotFoundOutput(msg) {
			t.Fatalf("isDockerNotFoundOutput(%q) = false, want true", msg)
		}
	}
	shouldNotMatch := []string{
		"Error response from daemon: volume is in use",
		"permission denied",
	}
	for _, msg := range shouldNotMatch {
		if isDockerNotFoundOutput(msg) {
			t.Fatalf("isDockerNotFoundOutput(%q) = true, want false", msg)
		}
	}
}

func TestReconcileStartup_OrderVolumesFailClosedAndDedupRemoveSlotImages(t *testing.T) {
	t.Run("orders containers then networks then volumes then deduped images and skips foreign instance", func(t *testing.T) {
		stateDir := t.TempDir()
		leasesDir := filepath.Join(stateDir, "leases")
		if err := os.MkdirAll(leasesDir, 0o700); err != nil {
			t.Fatal(err)
		}
		liveRec := contracts.LeaseRecord{
			SlotID:             "slot-live",
			State:              contracts.SlotStateActive,
			PrimaryContainerID: "ctr-live",
			NetworkName:        "ado-net-slot-live",
			WorkspaceVolume:    "ado-ws-slot-live",
		}
		raw, err := json.Marshal(liveRec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(leasesDir, "slot-live.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}

		var events []string
		insp := &gcTestInspector{
			exists: map[string]bool{"ctr-live": true},
			ctrs: []LabeledContainer{
				{ID: "ctr-live", SlotID: "slot-live", InstanceID: "inst-a"},
				{ID: "ctr-orphan-1", SlotID: "slot-ctr-orphan", InstanceID: "inst-a"},
				{ID: "ctr-foreign", SlotID: "slot-foreign", InstanceID: "inst-other"},
			},
			nets: []string{"ado-net-slot-live", "ado-net-slot-ctr-orphan"},
			vols: []LabeledVolume{
				{Name: "ado-ws-slot-live", SlotID: "slot-live", InstanceID: "inst-a"},
				{Name: "ado-ws-slot-ctr-orphan", SlotID: "slot-ctr-orphan", InstanceID: "inst-a"},
				{Name: "ado-ws-slot-vol-only", SlotID: "slot-vol-only", InstanceID: "inst-a"},
				{Name: "ado-ws-slot-vol-empty", SlotID: "slot-vol-empty", InstanceID: ""},
				{Name: "ado-ws-slot-vol-foreign", SlotID: "slot-vol-foreign", InstanceID: "inst-other"},
			},
			events: &events,
		}
		dc := &gcTestImageCleanerRunner{events: &events}

		m := New(Dependencies{
			StateDir:      stateDir,
			InstanceID:    "inst-a",
			DockerInspect: insp,
			Devcontainer:  dc,
		})
		if err := m.ReconcileStartup(context.Background()); err != nil {
			t.Fatalf("ReconcileStartup failed: %v", err)
		}

		if !reflect.DeepEqual(insp.removedCtrs, []string{"ctr-orphan-1"}) {
			t.Fatalf("removedCtrs = %v, want [ctr-orphan-1]", insp.removedCtrs)
		}
		if !reflect.DeepEqual(insp.removedNets, []string{"ado-net-slot-ctr-orphan"}) {
			t.Fatalf("removedNets = %v, want [ado-net-slot-ctr-orphan]", insp.removedNets)
		}
		wantVols := []string{"ado-ws-slot-ctr-orphan", "ado-ws-slot-vol-only", "ado-ws-slot-vol-empty"}
		if !reflect.DeepEqual(insp.removedVols, wantVols) {
			t.Fatalf("removedVols = %v, want %v", insp.removedVols, wantVols)
		}

		gotImgs := append([]string(nil), dc.removedImgs...)
		slices.Sort(gotImgs)
		wantImgs := []string{"slot-ctr-orphan", "slot-vol-empty", "slot-vol-only"}
		if !reflect.DeepEqual(gotImgs, wantImgs) {
			t.Fatalf("removedImgs (deduped) = %v, want %v", dc.removedImgs, wantImgs)
		}

		phaseOf := func(ev string) int {
			switch {
			case strings.HasPrefix(ev, "remove-container:"):
				return 1
			case strings.HasPrefix(ev, "remove-network:"):
				return 2
			case strings.HasPrefix(ev, "remove-volume:"):
				return 3
			case strings.HasPrefix(ev, "remove-images:"):
				return 4
			default:
				return 0
			}
		}
		lastPhase := 0
		for _, ev := range events {
			p := phaseOf(ev)
			if p < lastPhase {
				t.Fatalf("ReconcileStartup violated cleanup phase order in events: %v", events)
			}
			lastPhase = p
		}
	})

	t.Run("fail-closed skips foreign labeled resources even when manager instanceID is empty", func(t *testing.T) {
		var events []string
		insp := &gcTestInspector{
			ctrs: []LabeledContainer{
				{ID: "ctr-foreign", SlotID: "slot-foreign", InstanceID: "inst-other"},
			},
			vols: []LabeledVolume{
				{Name: "ado-ws-slot-vol-foreign", SlotID: "slot-vol-foreign", InstanceID: "inst-other"},
			},
			events: &events,
		}
		dc := &gcTestImageCleanerRunner{events: &events}

		m := New(Dependencies{
			StateDir:      t.TempDir(),
			InstanceID:    "",
			DockerInspect: insp,
			Devcontainer:  dc,
		})
		if err := m.ReconcileStartup(context.Background()); err != nil {
			t.Fatalf("ReconcileStartup failed: %v", err)
		}
		if len(events) != 0 {
			t.Fatalf("expected fail-closed skip for foreign InstanceID when m.instanceID is empty, got events=%v", events)
		}
	})
}

func TestAcquire_PassesInstanceIDInComposeGenOptions(t *testing.T) {
	loader := &gcTestConfigLoader{}
	m := New(Dependencies{
		StateDir:      t.TempDir(),
		InstanceID:    "inst-compose-42",
		ConfigLoader:  loader,
		Validator:     gcTestValidator{},
		ProjectMgr:    &gcTestProjectMgr{wsDir: t.TempDir()},
		Gateway:       gcTestGateway{},
		Devcontainer:  &gcTestDevcontainer{},
		DockerInspect: &gcTestInspector{},
	})

	_, err := m.Acquire(context.Background(), contracts.AcquireRequest{
		Holder:     "holder-a",
		Project:    "owner/repo",
		SlotID:     "slot-compose-inst",
		InlineJSON: `{"image":"golang:1.24"}`,
	})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	if !loader.called {
		t.Fatal("expected GenerateSlotConfig to be called")
	}
	if loader.lastOpts.InstanceID != "inst-compose-42" {
		t.Fatalf("ComposeGenOptions.InstanceID = %q, want %q", loader.lastOpts.InstanceID, "inst-compose-42")
	}
}
