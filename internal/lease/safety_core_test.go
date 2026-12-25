package lease

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type safetyFakeInspector struct {
	mu           sync.Mutex
	exists       map[string]bool
	cpuByCtr     map[string]float64
	ctrs         []LabeledContainer
	nets         []string
	vols         []LabeledVolume
	stoppedSlots []string
	stoppedCtrs  []string
	removedCtrs  []string
	removedNets  []string
	removedVols  []string
	stopErr      error
	stopDeadline time.Duration
}

func (f *safetyFakeInspector) ContainerExists(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exists[id], nil
}
func (f *safetyFakeInspector) ContainerCPUUsagePercent(_ context.Context, id string) (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cpuByCtr[id], nil
}
func (f *safetyFakeInspector) ListLabeledResources(_ context.Context) ([]LabeledContainer, []string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]LabeledContainer(nil), f.ctrs...), append([]string(nil), f.nets...), nil
}
func (f *safetyFakeInspector) ListLabeledVolumes(_ context.Context) ([]LabeledVolume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]LabeledVolume(nil), f.vols...), nil
}
func (f *safetyFakeInspector) RemoveContainer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedCtrs = append(f.removedCtrs, id)
	return nil
}
func (f *safetyFakeInspector) RemoveNetwork(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedNets = append(f.removedNets, name)
	return nil
}
func (f *safetyFakeInspector) EnsureVolume(_ context.Context, _ string, _ map[string]string) error {
	return nil
}
func (f *safetyFakeInspector) RemoveVolume(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedVols = append(f.removedVols, name)
	return nil
}
func (f *safetyFakeInspector) StopContainer(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		f.stopDeadline = time.Until(dl)
	}
	f.stoppedCtrs = append(f.stoppedCtrs, id)
	return f.stopErr
}
func (f *safetyFakeInspector) StartContainer(_ context.Context, _ string) error { return nil }
func (f *safetyFakeInspector) StopSlotContainers(ctx context.Context, slotID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		f.stopDeadline = time.Until(dl)
	}
	f.stoppedSlots = append(f.stoppedSlots, slotID)
	return f.stopErr
}
func (f *safetyFakeInspector) StartSlotContainers(_ context.Context, _ string) error  { return nil }
func (f *safetyFakeInspector) RemoveSlotContainers(_ context.Context, _ string) error { return nil }

type safetyFakeRescue struct {
	mu       sync.Mutex
	archived []string
	errByID  map[string]error
	errAll   error
}

func (r *safetyFakeRescue) ArchiveSlot(_ context.Context, lease *contracts.LeaseRecord) (*contracts.RescueMetadata, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.archived = append(r.archived, lease.SlotID)
	if r.errByID != nil {
		if err := r.errByID[lease.SlotID]; err != nil {
			return nil, err
		}
	}
	if r.errAll != nil {
		return nil, r.errAll
	}
	return &contracts.RescueMetadata{ArchiveID: "arc-" + lease.SlotID, SlotID: lease.SlotID}, nil
}
func (r *safetyFakeRescue) List(context.Context, string) ([]contracts.RescueMetadata, error) {
	return nil, nil
}
func (r *safetyFakeRescue) Inspect(context.Context, string) (*contracts.RescueInspectResponse, error) {
	return nil, nil
}
func (r *safetyFakeRescue) Annotate(context.Context, contracts.RescueAnnotateRequest) (*contracts.RescueMetadata, error) {
	return nil, nil
}
func (r *safetyFakeRescue) RestoreArchive(context.Context, string, string, string) (*contracts.RescueMetadata, error) {
	return nil, nil
}
func (r *safetyFakeRescue) Purge(context.Context, contracts.RescuePurgeRequest) error { return nil }
func (r *safetyFakeRescue) RunSlowClean(context.Context) (int, error)     { return 0, nil }

type safetyFakeGitOps struct {
	mu      sync.Mutex
	bySlot  map[string][]contracts.RepoStatus
	errSlot map[string]error
}

func (g *safetyFakeGitOps) SetupSlotRepos(context.Context, string, string, []contracts.AdditionalRepoSpec, string) ([]contracts.RepoStatus, error) {
	return nil, nil
}
func (g *safetyFakeGitOps) InspectSlotRepos(_ context.Context, slotID string, repos []contracts.RepoStatus, _ string) ([]contracts.RepoStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.errSlot != nil && g.errSlot[slotID] != nil {
		return nil, g.errSlot[slotID]
	}
	if g.bySlot != nil {
		if r, ok := g.bySlot[slotID]; ok {
			return append([]contracts.RepoStatus(nil), r...), nil
		}
	}
	return append([]contracts.RepoStatus(nil), repos...), nil
}
func (g *safetyFakeGitOps) ResetWarmSlot(context.Context, string, []contracts.RepoStatus) error {
	return nil
}
func (g *safetyFakeGitOps) VerifyDelivered(context.Context, string, []contracts.RepoStatus, string) (bool, []contracts.RepoStatus, error) {
	return true, nil, nil
}

func dirtyRepo(name string) contracts.RepoStatus {
	return contracts.RepoStatus{
		Name:      name,
		Path:      "/workspaces/" + name,
		Mode:      contracts.RepoModeRW,
		Branch:    "feat/work",
		Dirty:     true,
		HasRemote: true,
	}
}

func cleanRepo(name string) contracts.RepoStatus {
	return contracts.RepoStatus{
		Name:      name,
		Path:      "/workspaces/" + name,
		Mode:      contracts.RepoModeRW,
		Branch:    "main",
		Dirty:     false,
		HasRemote: true,
		Delivered: true,
	}
}

func writeLeaseFileForTest(t *testing.T, stateDir string, rec contracts.LeaseRecord) string {
	t.Helper()
	leasesDir := filepath.Join(stateDir, "leases")
	if err := os.MkdirAll(leasesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(leasesDir, rec.SlotID+".json")
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestArchiveAndTeardown_B1_ArchiveErrorPreservesVolumeAndRollsBackToParked(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	insp := &safetyFakeInspector{}
	rescueMgr := &safetyFakeRescue{errAll: errors.New("tar failed")}
	dc := &gcTestCleanupRunner{}

	mgr := New(Dependencies{
		StateDir:      stateDir,
		DockerInspect: insp,
		Rescue:        rescueMgr,
		Devcontainer:  dc,
	})

	rec := &contracts.LeaseRecord{
		SlotID:             "slot-b1",
		State:              contracts.SlotStateEvicting,
		Holder:             "agent-1",
		Ephemeral:          false,
		PrimaryContainerID: "ctr-b1",
		WorkspaceVolume:    "ado-ws-slot-b1",
		LastActivityAt:     time.Now().UTC().Add(-3 * time.Hour),
		Repos:              []contracts.RepoStatus{dirtyRepo("repo")},
	}
	leasePath := writeLeaseFileForTest(t, stateDir, *rec)
	mgr.mu.Lock()
	mgr.slots[rec.SlotID] = rec
	mgr.mu.Unlock()

	err := mgr.evictClaimedSlot(ctx, rec)
	if err == nil {
		t.Fatal("expected evictClaimedSlot to return ArchiveSlot error")
	}

	// Volume and lease file MUST NOT be deleted.
	if len(insp.removedVols) != 0 {
		t.Fatalf("expected zero removed volumes on archive failure, got %v", insp.removedVols)
	}
	if len(dc.cleanupCalls) != 0 {
		t.Fatalf("expected CleanupSlot not called on archive failure, got %+v", dc.cleanupCalls)
	}
	if _, statErr := os.Stat(leasePath); statErr != nil {
		t.Fatalf("expected lease file preserved on archive failure, stat err: %v", statErr)
	}

	// Containers must be stopped with a <= 15s timeout.
	if !slices.Contains(insp.stoppedSlots, "slot-b1") || !slices.Contains(insp.stoppedCtrs, "ctr-b1") {
		t.Fatalf("expected slot containers stopped, got slots=%v ctrs=%v", insp.stoppedSlots, insp.stoppedCtrs)
	}
	if insp.stopDeadline <= 0 || insp.stopDeadline > 15*time.Second+time.Second {
		t.Fatalf("expected stop timeout <= 15s, got %v", insp.stopDeadline)
	}

	// Slot must roll back evicting -> parked with Reason="archive_failed" and ParkedAt != nil.
	got, ok := mgr.GetSlot("slot-b1")
	if !ok {
		t.Fatal("expected slot-b1 to remain tracked after archive failure")
	}
	if got.State != contracts.SlotStateParked {
		t.Fatalf("state = %q, want %q", got.State, contracts.SlotStateParked)
	}
	if got.Reason != "archive_failed" {
		t.Fatalf("reason = %q, want %q", got.Reason, "archive_failed")
	}
	if got.ParkedAt == nil {
		t.Fatal("expected ParkedAt != nil after archive_failed rollback")
	}

	// Persisted JSON on disk must match rolled-back parked state.
	raw, err := os.ReadFile(leasePath)
	if err != nil {
		t.Fatalf("read persisted lease: %v", err)
	}
	var disk contracts.LeaseRecord
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatalf("unmarshal persisted lease: %v", err)
	}
	if disk.State != contracts.SlotStateParked || disk.Reason != "archive_failed" || disk.ParkedAt == nil {
		t.Fatalf("persisted lease mismatch: %+v", disk)
	}
}

func TestArchiveAndTeardown_NeverArchivesWhenReposEmpty(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	insp := &safetyFakeInspector{}
	rescueMgr := &safetyFakeRescue{errAll: errors.New("must not be called")}
	dc := &gcTestCleanupRunner{}

	mgr := New(Dependencies{
		StateDir:      stateDir,
		DockerInspect: insp,
		Rescue:        rescueMgr,
		Devcontainer:  dc,
	})

	rec := &contracts.LeaseRecord{
		SlotID:          "slot-norepos",
		State:           contracts.SlotStateEvicting,
		Holder:          "agent-1",
		Ephemeral:       false,
		WorkspaceVolume: "ado-ws-slot-norepos",
		Repos:           nil,
	}
	writeLeaseFileForTest(t, stateDir, *rec)
	mgr.mu.Lock()
	mgr.slots[rec.SlotID] = rec
	mgr.mu.Unlock()

	if err := mgr.evictClaimedSlot(ctx, rec); err != nil {
		t.Fatalf("expected nil error when len(Repos)==0, got %v", err)
	}
	if len(rescueMgr.archived) != 0 {
		t.Fatalf("ArchiveSlot must not be called when len(Repos)==0, got %v", rescueMgr.archived)
	}
	if _, ok := mgr.GetSlot("slot-norepos"); ok {
		t.Fatal("expected slot-norepos removed after clean teardown")
	}
}

func TestPopEvictableSlotLocked_B3_ProtectsDirtyNonEphemeralParkedSlots(t *testing.T) {
	stateDir := t.TempDir()
	mgr := New(Dependencies{
		StateDir:     stateDir,
		IdleLimitSec: 60,
	})

	oldTime := time.Now().UTC().Add(-2 * time.Hour)
	mgr.mu.Lock()
	mgr.slots["parked-dirty-unclaimed"] = &contracts.LeaseRecord{
		SlotID:         "parked-dirty-unclaimed",
		State:          contracts.SlotStateParked,
		Holder:         "",
		Ephemeral:      false,
		LastActivityAt: oldTime,
		Repos:          []contracts.RepoStatus{dirtyRepo("r1")},
	}
	mgr.slots["parked-archive-failed"] = &contracts.LeaseRecord{
		SlotID:         "parked-archive-failed",
		State:          contracts.SlotStateParked,
		Holder:         "",
		Ephemeral:      false,
		Reason:         "archive_failed",
		LastActivityAt: oldTime,
		Repos:          []contracts.RepoStatus{cleanRepo("r2")},
	}
	got := mgr.popEvictableSlotLocked()
	mgr.mu.Unlock()

	if got != nil {
		t.Fatalf("expected dirty/archive_failed non-ephemeral parked slots to be protected, popped %q", got.SlotID)
	}

	// Clean parked slot IS evictable.
	mgr.mu.Lock()
	mgr.slots["parked-clean"] = &contracts.LeaseRecord{
		SlotID:         "parked-clean",
		State:          contracts.SlotStateParked,
		Holder:         "h1",
		Ephemeral:      false,
		LastActivityAt: oldTime,
		Repos:          []contracts.RepoStatus{cleanRepo("r3")},
	}
	got2 := mgr.popEvictableSlotLocked()
	mgr.mu.Unlock()

	if got2 == nil || got2.SlotID != "parked-clean" {
		t.Fatalf("expected parked-clean to be popped, got %+v", got2)
	}
}

func TestReconcileStartup_ProtectsActiveAndParkedVanishedDirtyAndCrashedEvicting(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	instID := contracts.ResolveInstanceID("", stateDir)

	insp := &safetyFakeInspector{
		exists: map[string]bool{
			"ctr-active-dirty":  false,
			"ctr-parked-dirty":  false,
			"ctr-parked-clean":  false,
			"ctr-active-ephem":  false,
		},
		vols: []LabeledVolume{
			{Name: "ado-ws-active-dirty", SlotID: "active-dirty", InstanceID: instID},
			{Name: "ado-ws-parked-dirty", SlotID: "parked-dirty", InstanceID: instID},
			{Name: "ado-ws-parked-clean", SlotID: "parked-clean", InstanceID: instID},
			{Name: "ado-ws-evict-std", SlotID: "evict-std", InstanceID: instID},
			{Name: "ado-ws-evict-eph", SlotID: "evict-eph", InstanceID: instID},
		},
	}

	writeLeaseFileForTest(t, stateDir, contracts.LeaseRecord{
		SlotID:             "active-dirty",
		State:              contracts.SlotStateActive,
		Ephemeral:          false,
		PrimaryContainerID: "ctr-active-dirty",
		WorkspaceVolume:    "ado-ws-active-dirty",
		Repos:              []contracts.RepoStatus{dirtyRepo("r1")},
	})
	writeLeaseFileForTest(t, stateDir, contracts.LeaseRecord{
		SlotID:             "parked-dirty",
		State:              contracts.SlotStateParked,
		Ephemeral:          false,
		PrimaryContainerID: "ctr-parked-dirty",
		WorkspaceVolume:    "ado-ws-parked-dirty",
		Repos:              []contracts.RepoStatus{dirtyRepo("r2")},
	})
	writeLeaseFileForTest(t, stateDir, contracts.LeaseRecord{
		SlotID:             "parked-clean",
		State:              contracts.SlotStateParked,
		Ephemeral:          false,
		PrimaryContainerID: "ctr-parked-clean",
		WorkspaceVolume:    "ado-ws-parked-clean",
		Repos:              []contracts.RepoStatus{cleanRepo("r3")},
	})
	writeLeaseFileForTest(t, stateDir, contracts.LeaseRecord{
		SlotID:             "evict-std",
		State:              contracts.SlotStateEvicting,
		Ephemeral:          false,
		PrimaryContainerID: "ctr-evict-std",
		WorkspaceVolume:    "ado-ws-evict-std",
		Repos:              []contracts.RepoStatus{dirtyRepo("r4")},
	})
	writeLeaseFileForTest(t, stateDir, contracts.LeaseRecord{
		SlotID:             "evict-eph",
		State:              contracts.SlotStateEvicting,
		Ephemeral:          true,
		PrimaryContainerID: "ctr-evict-eph",
		WorkspaceVolume:    "ado-ws-evict-eph",
	})

	mgr := New(Dependencies{
		StateDir:      stateDir,
		InstanceID:    instID,
		DockerInspect: insp,
	})
	if err := mgr.ReconcileStartup(ctx); err != nil {
		t.Fatalf("ReconcileStartup failed: %v", err)
	}

	// 1. active-dirty -> parked, Reason="container_vanished", volume NOT deleted.
	ad, ok := mgr.GetSlot("active-dirty")
	if !ok || ad.State != contracts.SlotStateParked || ad.Reason != "container_vanished" || ad.ParkedAt == nil {
		t.Fatalf("active-dirty want parked/container_vanished/ParkedAt!=nil, got ok=%v rec=%+v", ok, ad)
	}
	if slices.Contains(insp.removedVols, "ado-ws-active-dirty") {
		t.Fatal("ado-ws-active-dirty must NOT be removed")
	}

	// 2. parked-dirty -> parked, Reason="container_vanished", volume NOT deleted.
	pd, ok := mgr.GetSlot("parked-dirty")
	if !ok || pd.State != contracts.SlotStateParked || pd.Reason != "container_vanished" || pd.ParkedAt == nil {
		t.Fatalf("parked-dirty want parked/container_vanished/ParkedAt!=nil, got ok=%v rec=%+v", ok, pd)
	}
	if slices.Contains(insp.removedVols, "ado-ws-parked-dirty") {
		t.Fatal("ado-ws-parked-dirty must NOT be removed")
	}

	// 3. parked-clean -> vanished clean slot IS removed.
	if _, ok := mgr.GetSlot("parked-clean"); ok {
		t.Fatal("parked-clean with vanished container should be removed")
	}
	if !slices.Contains(insp.removedVols, "ado-ws-parked-clean") {
		t.Fatalf("expected ado-ws-parked-clean removed, got %v", insp.removedVols)
	}

	// 4. evict-std -> recovered to parked, Reason="evict_interrupted", volume NOT deleted.
	es, ok := mgr.GetSlot("evict-std")
	if !ok || es.State != contracts.SlotStateParked || es.Reason != "evict_interrupted" || es.ParkedAt == nil {
		t.Fatalf("evict-std want parked/evict_interrupted/ParkedAt!=nil, got ok=%v rec=%+v", ok, es)
	}
	if slices.Contains(insp.removedVols, "ado-ws-evict-std") {
		t.Fatal("ado-ws-evict-std must NOT be removed")
	}

	// 5. evict-eph -> ephemeral crashed evicting IS cleaned up.
	if _, ok := mgr.GetSlot("evict-eph"); ok {
		t.Fatal("evict-eph should be removed")
	}
	if !slices.Contains(insp.removedVols, "ado-ws-evict-eph") {
		t.Fatalf("expected ado-ws-evict-eph removed, got %v", insp.removedVols)
	}
}

func TestRunFastCleanOnce_Pass2_EvictsCleanAndEphemeral_ParksDirtyAndDecrementsActiveExecsOnStopErr(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	insp := &safetyFakeInspector{}
	rescueMgr := &safetyFakeRescue{}
	gitOps := &safetyFakeGitOps{
		bySlot: map[string][]contracts.RepoStatus{
			"clean-std": {cleanRepo("r1")},
			"dirty-std": {dirtyRepo("r2")},
		},
	}

	zeroAge := int64(0)
	zeroMax := 0
	mgr := New(Dependencies{
		StateDir:                stateDir,
		IdleLimitSec:            60,
		StandardParkedMaxAgeSec: &zeroAge,
		MaxParkedSlots:          &zeroMax,
		DockerInspect:           insp,
		Rescue:                  rescueMgr,
		GitOps:                  gitOps,
	})

	old := time.Now().UTC().Add(-2 * time.Hour)
	mgr.mu.Lock()
	mgr.slots["clean-std"] = &contracts.LeaseRecord{
		SlotID: "clean-std", State: contracts.SlotStateActive, Ephemeral: false,
		LastActivityAt: old, IdleLimitSec: 60, Repos: []contracts.RepoStatus{cleanRepo("r1")},
	}
	mgr.slots["eph-slot"] = &contracts.LeaseRecord{
		SlotID: "eph-slot", State: contracts.SlotStateActive, Ephemeral: true,
		LastActivityAt: old, IdleLimitSec: 60, Repos: []contracts.RepoStatus{dirtyRepo("r-eph")},
	}
	mgr.slots["dirty-std"] = &contracts.LeaseRecord{
		SlotID: "dirty-std", State: contracts.SlotStateActive, Ephemeral: false,
		PrimaryContainerID: "ctr-dirty-std",
		LastActivityAt:     old, IdleLimitSec: 60, Repos: []contracts.RepoStatus{dirtyRepo("r2")},
	}
	mgr.mu.Unlock()

	evicted, err := mgr.RunFastCleanOnce(ctx)
	if err != nil {
		t.Fatalf("RunFastCleanOnce failed: %v", err)
	}
	if evicted != 2 {
		t.Fatalf("evicted = %d, want 2 (clean-std + eph-slot)", evicted)
	}
	if _, ok := mgr.GetSlot("clean-std"); ok {
		t.Fatal("clean-std should be evicted")
	}
	if _, ok := mgr.GetSlot("eph-slot"); ok {
		t.Fatal("eph-slot should be evicted")
	}
	ds, ok := mgr.GetSlot("dirty-std")
	if !ok || ds.State != contracts.SlotStateParked || ds.ParkedAt == nil {
		t.Fatalf("dirty-std should be parked with ParkedAt, got ok=%v rec=%+v", ok, ds)
	}

	// Verify activeExecs is decremented if stopSlotContainers fails.
	inspFail := &safetyFakeInspector{stopErr: errors.New("docker stop failed")}
	mgr2 := New(Dependencies{
		StateDir:                t.TempDir(),
		IdleLimitSec:            60,
		StandardParkedMaxAgeSec: &zeroAge,
		MaxParkedSlots:          &zeroMax,
		DockerInspect:           inspFail,
		GitOps: &safetyFakeGitOps{
			bySlot: map[string][]contracts.RepoStatus{"dirty-fail": {dirtyRepo("r3")}},
		},
	})
	mgr2.mu.Lock()
	mgr2.slots["dirty-fail"] = &contracts.LeaseRecord{
		SlotID: "dirty-fail", State: contracts.SlotStateActive, Ephemeral: false,
		PrimaryContainerID: "ctr-dirty-fail",
		LastActivityAt:     old, IdleLimitSec: 60, Repos: []contracts.RepoStatus{dirtyRepo("r3")},
	}
	mgr2.mu.Unlock()

	if _, err := mgr2.RunFastCleanOnce(ctx); err != nil {
		t.Fatalf("RunFastCleanOnce failed: %v", err)
	}
	mgr2.mu.Lock()
	execCount := mgr2.activeExecs["dirty-fail"]
	stateAfter := mgr2.slots["dirty-fail"].State
	mgr2.mu.Unlock()
	if execCount != 0 {
		t.Fatalf("expected activeExecs[dirty-fail] == 0 after stopSlotContainers failure, got %d", execCount)
	}
	if stateAfter != contracts.SlotStateActive {
		t.Fatalf("expected dirty-fail to remain active on stop failure, got %q", stateAfter)
	}
}

func TestRunFastCleanOnce_Pass3_MaxAgeAndMaxParkedSlotsPrioritizesCleanBeforeDirty(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	insp := &safetyFakeInspector{}
	rescueMgr := &safetyFakeRescue{}
	gitOps := &safetyFakeGitOps{}

	maxAge := int64(3600) // 1h
	maxParked := 2
	mgr := New(Dependencies{
		StateDir:                stateDir,
		StandardParkedMaxAgeSec: &maxAge,
		MaxParkedSlots:          &maxParked,
		DockerInspect:           insp,
		Rescue:                  rescueMgr,
		GitOps:                  gitOps,
	})

	now := time.Now().UTC()
	ageExpired := now.Add(-2 * time.Hour)
	recentOld := now.Add(-30 * time.Minute)
	recentMid := now.Add(-20 * time.Minute)
	recentNew := now.Add(-10 * time.Minute)

	mgr.mu.Lock()
	// 1. Age-expired dirty slot -> evicted & archived.
	mgr.slots["p-expired"] = &contracts.LeaseRecord{
		SlotID: "p-expired", State: contracts.SlotStateParked, Ephemeral: false,
		ParkedAt: &ageExpired, LastActivityAt: ageExpired, Repos: []contracts.RepoStatus{dirtyRepo("r1")},
	}
	// 2. Recent clean slot -> evicted first under MaxParkedSlots=2 (prioritize clean before dirty!).
	mgr.slots["p-clean-new"] = &contracts.LeaseRecord{
		SlotID: "p-clean-new", State: contracts.SlotStateParked, Ephemeral: false,
		ParkedAt: &recentNew, LastActivityAt: recentNew, Repos: []contracts.RepoStatus{cleanRepo("r2")},
	}
	// 3. Recent dirty slot (older than p-clean-new) -> MUST survive because clean is evicted first!
	mgr.slots["p-dirty-old"] = &contracts.LeaseRecord{
		SlotID: "p-dirty-old", State: contracts.SlotStateParked, Ephemeral: false,
		ParkedAt: &recentOld, LastActivityAt: recentOld, Repos: []contracts.RepoStatus{dirtyRepo("r3")},
	}
	// 4. Recent dirty slot (busy activeExecs=1) -> MUST survive!
	mgr.slots["p-dirty-busy"] = &contracts.LeaseRecord{
		SlotID: "p-dirty-busy", State: contracts.SlotStateParked, Ephemeral: false,
		ParkedAt: &recentMid, LastActivityAt: recentMid, Repos: []contracts.RepoStatus{dirtyRepo("r4")},
	}
	mgr.activeExecs["p-dirty-busy"] = 1
	mgr.mu.Unlock()

	evicted, err := mgr.RunFastCleanOnce(ctx)
	if err != nil {
		t.Fatalf("RunFastCleanOnce failed: %v", err)
	}
	// Total parked = 4. p-expired is age-expired (remaining=3 > maxParked=2 -> excess=1 -> p-clean-new evicted).
	if evicted != 2 {
		t.Fatalf("evicted = %d, want 2 (p-expired + p-clean-new)", evicted)
	}
	if _, ok := mgr.GetSlot("p-expired"); ok {
		t.Fatal("p-expired should be evicted by max age")
	}
	if !slices.Contains(rescueMgr.archived, "p-expired") {
		t.Fatalf("p-expired dirty slot should be archived before eviction, archived=%v", rescueMgr.archived)
	}
	if _, ok := mgr.GetSlot("p-clean-new"); ok {
		t.Fatal("p-clean-new should be evicted before dirty slots under MaxParkedSlots")
	}
	if _, ok := mgr.GetSlot("p-dirty-old"); !ok {
		t.Fatal("p-dirty-old must survive when clean slot satisfies MaxParkedSlots")
	}
	if _, ok := mgr.GetSlot("p-dirty-busy"); !ok {
		t.Fatal("p-dirty-busy with activeExecs > 0 must not be evicted")
	}
}

func TestProtectedFailureReasons_SurviveMultipleReconcilePopAndPass3Ordering(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	instID := contracts.ResolveInstanceID("", stateDir)

	oldTime := time.Now().UTC().Add(-2 * time.Hour)
	writeLeaseFileForTest(t, stateDir, contracts.LeaseRecord{
		SlotID:             "p-archfail",
		State:              contracts.SlotStateParked,
		Holder:             "",
		Ephemeral:          false,
		Reason:             "archive_failed",
		PrimaryContainerID: "ctr-archfail",
		WorkspaceVolume:    "ado-ws-p-archfail",
		ParkedAt:           &oldTime,
		LastActivityAt:     oldTime,
		IdleLimitSec:       60,
		Repos:              []contracts.RepoStatus{cleanRepo("r1")},
	})
	writeLeaseFileForTest(t, stateDir, contracts.LeaseRecord{
		SlotID:             "p-evictint",
		State:              contracts.SlotStateEvicting,
		Holder:             "",
		Ephemeral:          false,
		PrimaryContainerID: "ctr-evictint",
		WorkspaceVolume:    "ado-ws-p-evictint",
		LastActivityAt:     oldTime,
		IdleLimitSec:       60,
		Repos:              []contracts.RepoStatus{cleanRepo("r2")},
	})

	newInspector := func() *safetyFakeInspector {
		return &safetyFakeInspector{
			exists: map[string]bool{
				"ctr-archfail": false,
				"ctr-evictint": false,
			},
			vols: []LabeledVolume{
				{Name: "ado-ws-p-archfail", SlotID: "p-archfail", InstanceID: instID},
				{Name: "ado-ws-p-evictint", SlotID: "p-evictint", InstanceID: instID},
			},
		}
	}

	// First ReconcileStartup.
	insp1 := newInspector()
	mgr1 := New(Dependencies{
		StateDir:      stateDir,
		InstanceID:    instID,
		IdleLimitSec:  60,
		DockerInspect: insp1,
	})
	if err := mgr1.ReconcileStartup(ctx); err != nil {
		t.Fatalf("first ReconcileStartup failed: %v", err)
	}

	af1, ok := mgr1.GetSlot("p-archfail")
	if !ok || af1.State != contracts.SlotStateParked || af1.Reason != "archive_failed" {
		t.Fatalf("p-archfail after ReconcileStartup #1 = (ok=%v, rec=%+v), want parked/archive_failed", ok, af1)
	}
	ei1, ok := mgr1.GetSlot("p-evictint")
	if !ok || ei1.State != contracts.SlotStateParked || ei1.Reason != "evict_interrupted" {
		t.Fatalf("p-evictint after ReconcileStartup #1 = (ok=%v, rec=%+v), want parked/evict_interrupted", ok, ei1)
	}
	if len(insp1.removedVols) != 0 {
		t.Fatalf("expected zero removed volumes on ReconcileStartup #1, got %v", insp1.removedVols)
	}

	// popEvictableSlotLocked must return nil for both protected slots even when unclaimed & expired.
	mgr1.mu.Lock()
	popped := mgr1.popEvictableSlotLocked()
	mgr1.mu.Unlock()
	if popped != nil {
		t.Fatalf("expected popEvictableSlotLocked() == nil, got %q", popped.SlotID)
	}

	// Second ReconcileStartup (fresh Manager on same stateDir) must keep both slots and their volumes intact.
	insp2 := newInspector()
	zeroAge := int64(0)
	maxParked := 2
	mgr2 := New(Dependencies{
		StateDir:                stateDir,
		InstanceID:              instID,
		IdleLimitSec:            60,
		StandardParkedMaxAgeSec: &zeroAge,
		MaxParkedSlots:          &maxParked,
		DockerInspect:           insp2,
		Rescue:                  &safetyFakeRescue{},
		GitOps:                  &safetyFakeGitOps{},
	})
	if err := mgr2.ReconcileStartup(ctx); err != nil {
		t.Fatalf("second ReconcileStartup failed: %v", err)
	}
	af2, ok := mgr2.GetSlot("p-archfail")
	if !ok || af2.State != contracts.SlotStateParked || af2.Reason != "archive_failed" {
		t.Fatalf("p-archfail after ReconcileStartup #2 = (ok=%v, rec=%+v), want parked/archive_failed", ok, af2)
	}
	ei2, ok := mgr2.GetSlot("p-evictint")
	if !ok || ei2.State != contracts.SlotStateParked || ei2.Reason != "container_vanished" {
		t.Fatalf("p-evictint after ReconcileStartup #2 = (ok=%v, rec=%+v), want parked/container_vanished", ok, ei2)
	}
	if len(insp2.removedVols) != 0 {
		t.Fatalf("expected zero removed volumes on ReconcileStartup #2, got %v", insp2.removedVols)
	}

	// Pass 3 under MaxParkedSlots=2 must evict a newer clean parked slot BEFORE both protected slots.
	newer := time.Now().UTC().Add(-5 * time.Minute)
	mgr2.mu.Lock()
	mgr2.slots["p-clean-newer"] = &contracts.LeaseRecord{
		SlotID:         "p-clean-newer",
		State:          contracts.SlotStateParked,
		Ephemeral:      false,
		ParkedAt:       &newer,
		LastActivityAt: newer,
		Repos:          []contracts.RepoStatus{cleanRepo("r3")},
	}
	mgr2.mu.Unlock()

	evicted, err := mgr2.RunFastCleanOnce(ctx)
	if err != nil {
		t.Fatalf("RunFastCleanOnce failed: %v", err)
	}
	if evicted != 1 {
		t.Fatalf("evicted = %d, want 1 (p-clean-newer)", evicted)
	}
	if _, ok := mgr2.GetSlot("p-clean-newer"); ok {
		t.Fatal("p-clean-newer should be evicted before protected failure/recovery slots")
	}
	if _, ok := mgr2.GetSlot("p-archfail"); !ok {
		t.Fatal("p-archfail must survive Pass 3 when clean slot satisfies MaxParkedSlots")
	}
	if _, ok := mgr2.GetSlot("p-evictint"); !ok {
		t.Fatal("p-evictint must survive Pass 3 when clean slot satisfies MaxParkedSlots")
	}
}
