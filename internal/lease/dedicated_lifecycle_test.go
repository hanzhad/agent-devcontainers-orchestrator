package lease

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/scheduler"
)

func dedIntPtr(v int) *int       { return &v }
func dedInt64Ptr(v int64) *int64 { return &v }

type dedRecordingScheduler struct {
	*scheduler.Scheduler
	mu                sync.Mutex
	reserveCalls      []string
	releaseCalls      []string
	reconcileSnapshot map[string]int64
}

func newDedRecordingScheduler(poolBytes, dedMaxBytes int64) *dedRecordingScheduler {
	return &dedRecordingScheduler{
		Scheduler: scheduler.New(scheduler.Config{
			PoolLimitBytes:       poolBytes,
			DedicatedMaxRAMBytes: dedMaxBytes,
			PoolCPULimit:         8,
		}),
	}
}

func (s *dedRecordingScheduler) ReserveDedicated(slotID string, peakBytes int64) error {
	s.mu.Lock()
	s.reserveCalls = append(s.reserveCalls, slotID)
	s.mu.Unlock()
	return s.Scheduler.ReserveDedicated(slotID, peakBytes)
}

func (s *dedRecordingScheduler) ReleaseDedicated(slotID string) {
	s.mu.Lock()
	s.releaseCalls = append(s.releaseCalls, slotID)
	s.mu.Unlock()
	s.Scheduler.ReleaseDedicated(slotID)
}

func (s *dedRecordingScheduler) ReconcileDedicated(active map[string]int64) {
	s.mu.Lock()
	s.reconcileSnapshot = make(map[string]int64, len(active))
	for k, v := range active {
		s.reconcileSnapshot[k] = v
	}
	s.mu.Unlock()
	s.Scheduler.ReconcileDedicated(active)
}

type dedFakeDevcontainer struct {
	mu      sync.Mutex
	upErr   error
	upCount int
}

func (d *dedFakeDevcontainer) ReadConfiguration(_ context.Context, _, _ string) (*contracts.DevcontainerConfig, error) {
	return &contracts.DevcontainerConfig{RemoteUser: "vscode"}, nil
}
func (d *dedFakeDevcontainer) Build(_ context.Context, _, _ string, _ bool) error { return nil }
func (d *dedFakeDevcontainer) Up(_ context.Context, slotID, _, _ string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.upCount++
	if d.upErr != nil {
		return "", d.upErr
	}
	return "ctr-" + slotID, nil
}
func (d *dedFakeDevcontainer) Exec(_ context.Context, _, _ string, _ []string, _ map[string]string) (int, string, string, error) {
	return 0, "", "", nil
}
func (d *dedFakeDevcontainer) Down(_ context.Context, _, _ string, _ bool) error { return nil }

type dedFakeGateway struct {
	mu        sync.Mutex
	resumeErr error
}

func (g *dedFakeGateway) StartGateway(_ context.Context, slotID string, _ []string, _ []contracts.PortSpec) (string, string, map[string]string, error) {
	return "gw-" + slotID, "ado-net-" + slotID, nil, nil
}
func (g *dedFakeGateway) UpdateAllowedHosts(_ context.Context, _ string, _ []string) error { return nil }
func (g *dedFakeGateway) StopGateway(_ context.Context, _ string) error                    { return nil }
func (g *dedFakeGateway) InspectPorts(_ context.Context, _ string, _ []contracts.PortSpec) (map[string]string, error) {
	return nil, nil
}
func (g *dedFakeGateway) PauseGateway(_ context.Context, _ string) error { return nil }
func (g *dedFakeGateway) ResumeGateway(_ context.Context, slotID string, _ []string, _ []contracts.PortSpec) (string, string, map[string]string, bool, error) {
	g.mu.Lock()
	err := g.resumeErr
	g.mu.Unlock()
	if err != nil {
		return "", "", nil, false, err
	}
	return "gw-" + slotID, "ado-net-" + slotID, nil, false, nil
}

type dedFakeGitOps struct {
	mu           sync.Mutex
	verifyOK     bool
	verifyRepos  []contracts.RepoStatus
	verifyCalls  int
	inspectRepos []contracts.RepoStatus
}

func (g *dedFakeGitOps) SetupSlotRepos(_ context.Context, _ string, _ string, _ []contracts.AdditionalRepoSpec, _ string) ([]contracts.RepoStatus, error) {
	return []contracts.RepoStatus{{Name: "repo", Path: "/workspaces/repo", Mode: contracts.RepoModeRW, Branch: "main", HasRemote: true}}, nil
}
func (g *dedFakeGitOps) InspectSlotRepos(_ context.Context, _ string, repos []contracts.RepoStatus, _ string) ([]contracts.RepoStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.inspectRepos) > 0 {
		return append([]contracts.RepoStatus(nil), g.inspectRepos...), nil
	}
	return repos, nil
}
func (g *dedFakeGitOps) ResetWarmSlot(_ context.Context, _ string, _ []contracts.RepoStatus) error {
	return nil
}
func (g *dedFakeGitOps) VerifyDelivered(_ context.Context, _ string, repos []contracts.RepoStatus, _ string) (bool, []contracts.RepoStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.verifyCalls++
	if len(g.verifyRepos) > 0 {
		return g.verifyOK, append([]contracts.RepoStatus(nil), g.verifyRepos...), nil
	}
	return g.verifyOK, repos, nil
}

const dedInlineJSON = `{"image":"golang:1.24","hostRequirements":{"memory":"1gb"}}`

// AC1: Dedicated slot without project (B5 fix) stays active even at 0% CPU for > 2h.
func TestDedicated_AC1_ZeroCPUOver2HoursStaysActive(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	insp := &safetyFakeInspector{
		exists:   map[string]bool{},
		cpuByCtr: map[string]float64{},
	}
	rsc := &safetyFakeRescue{}
	sched := newDedRecordingScheduler(8<<30, 4<<30)
	mgr := New(Dependencies{
		StateDir:               stateDir,
		IdleLimitSec:           7200,
		EphemeralIdleLimitSec:  900,
		DedicatedMaxActive:     dedIntPtr(2),
		DedicatedMaxTotal:      dedIntPtr(4),
		DedicatedDefaultTTLSec: dedInt64Ptr(86400),
		DedicatedMaxTTLSec:     dedInt64Ptr(259200),
		Scheduler:              sched,
		Gateway:                &dedFakeGateway{},
		Devcontainer:           &dedFakeDevcontainer{},
		DockerInspect:          insp,
		Rescue:                 rsc,
	})
	sched.SetOnCapacityChange(mgr.NotifyWaiters)

	resp, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "sess-ac1",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
	})
	if err != nil {
		t.Fatalf("Acquire dedicated standalone failed: %v", err)
	}
	if resp.Ephemeral {
		t.Fatalf("B5 regression: dedicated slot without project must NOT be ephemeral")
	}
	if resp.SlotClass != contracts.SlotClassDedicated {
		t.Fatalf("expected SlotClass=dedicated, got %q", resp.SlotClass)
	}
	if resp.ExpiresAt == nil {
		t.Fatalf("expected ExpiresAt to be populated for default TTL")
	}
	if got := sched.DedicatedReservedBytes(); got != 1024<<20 {
		t.Fatalf("expected DedicatedReservedBytes=%d, got %d", int64(1024<<20), got)
	}

	// Simulate 3 hours of 0% CPU idle while TTL is still in the future.
	mgr.mu.Lock()
	rec := mgr.slots[resp.SlotID]
	rec.LastActivityAt = time.Now().UTC().Add(-3 * time.Hour)
	insp.cpuByCtr[rec.PrimaryContainerID] = 0.0
	insp.exists[rec.PrimaryContainerID] = true
	mgr.mu.Unlock()

	evicted, err := mgr.RunFastCleanOnce(ctx)
	if err != nil {
		t.Fatalf("RunFastCleanOnce failed: %v", err)
	}
	if evicted != 0 {
		t.Fatalf("expected 0 evicted, got %d", evicted)
	}

	mgr.mu.Lock()
	gotRec := mgr.slots[resp.SlotID]
	mgr.mu.Unlock()
	if gotRec == nil || gotRec.State != contracts.SlotStateActive {
		t.Fatalf("expected dedicated slot to remain active after >2h at 0%% CPU, got %+v", gotRec)
	}
	if len(rsc.archived) != 0 {
		t.Fatalf("dedicated slot must never be archived, got %v", rsc.archived)
	}
	if len(insp.removedVols) != 0 {
		t.Fatalf("dedicated slot volume must never be removed, got %v", insp.removedVols)
	}
}

// AC2: Dedicated TTL expiry auto-parks (zero data loss, never archived/deleted), skips busy/no-TTL slots,
// and Resume reactivates with refreshed ExpiresAt.
func TestDedicated_AC2_TTLExpiresAutoParksZeroDataLoss(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	insp := &safetyFakeInspector{
		exists:   map[string]bool{},
		cpuByCtr: map[string]float64{},
	}
	rsc := &safetyFakeRescue{}
	sched := newDedRecordingScheduler(16<<30, 8<<30)
	mgr := New(Dependencies{
		StateDir:               stateDir,
		DedicatedMaxActive:     dedIntPtr(3),
		DedicatedMaxTotal:      dedIntPtr(4),
		DedicatedDefaultTTLSec: dedInt64Ptr(3600),
		DedicatedMaxTTLSec:     dedInt64Ptr(0), // allow ttl_sec=0 for no-TTL slot
		Scheduler:              sched,
		Gateway:                &dedFakeGateway{},
		Devcontainer:           &dedFakeDevcontainer{},
		DockerInspect:          insp,
		Rescue:                 rsc,
	})

	// 1. Slot with expiring TTL and activeExecs == 0 -> should auto-park.
	rExp, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-exp",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(60),
	})
	if err != nil {
		t.Fatalf("acquire expiring dedicated slot: %v", err)
	}
	// 2. Slot with expiring TTL but activeExecs == 1 -> must NOT auto-park.
	rBusy, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-busy",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(60),
	})
	if err != nil {
		t.Fatalf("acquire busy dedicated slot: %v", err)
	}
	// 3. Slot with ttl_sec=0 (ExpiresAt == nil) -> must NOT auto-park.
	rNoTTL, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-nottl",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(0),
	})
	if err != nil {
		t.Fatalf("acquire no-TTL dedicated slot: %v", err)
	}
	if rNoTTL.ExpiresAt != nil {
		t.Fatalf("expected ExpiresAt=nil when ttl_sec=0, got %v", rNoTTL.ExpiresAt)
	}

	past := time.Now().UTC().Add(-5 * time.Minute)
	mgr.mu.Lock()
	mgr.slots[rExp.SlotID].ExpiresAt = &past
	mgr.slots[rBusy.SlotID].ExpiresAt = &past
	mgr.activeExecs[rBusy.SlotID] = 1
	mgr.mu.Unlock()

	evicted, err := mgr.RunFastCleanOnce(ctx)
	if err != nil {
		t.Fatalf("RunFastCleanOnce: %v", err)
	}
	if evicted != 0 {
		t.Fatalf("expected 0 evicted, got %d", evicted)
	}

	mgr.mu.Lock()
	expRec := *mgr.slots[rExp.SlotID]
	busyRec := *mgr.slots[rBusy.SlotID]
	noTTLRec := *mgr.slots[rNoTTL.SlotID]
	delete(mgr.activeExecs, rBusy.SlotID)
	mgr.mu.Unlock()

	if expRec.State != contracts.SlotStateParked || expRec.Reason != "ttl_expired" || expRec.ParkedAt == nil {
		t.Fatalf("expected expired dedicated slot parked with reason=ttl_expired & ParkedAt!=nil, got state=%s reason=%q parkedAt=%v", expRec.State, expRec.Reason, expRec.ParkedAt)
	}
	if busyRec.State != contracts.SlotStateActive {
		t.Fatalf("expected busy dedicated slot to remain active, got %s", busyRec.State)
	}
	if noTTLRec.State != contracts.SlotStateActive {
		t.Fatalf("expected no-TTL dedicated slot to remain active, got %s", noTTLRec.State)
	}
	if len(rsc.archived) != 0 || len(insp.removedVols) != 0 {
		t.Fatalf("dedicated TTL auto-park must never archive or remove volumes: archived=%v removedVols=%v", rsc.archived, insp.removedVols)
	}
	// Lease JSON must still exist on disk with state=parked.
	if _, err := os.Stat(filepath.Join(stateDir, "leases", rExp.SlotID+".json")); err != nil {
		t.Fatalf("expected lease JSON preserved on disk: %v", err)
	}
	// Reserved RAM should reflect only the 2 remaining active slots (2 * 1024 MiB).
	if got := sched.DedicatedReservedBytes(); got != 2*(1024<<20) {
		t.Fatalf("expected DedicatedReservedBytes=%d after auto-park, got %d", int64(2*(1024<<20)), got)
	}

	// Resume the auto-parked slot without TTLSec -> refreshes expired ExpiresAt & clears ParkedAt.
	resumed, err := mgr.Resume(ctx, contracts.ResumeRequest{
		SlotID:    rExp.SlotID,
		Holder:    "owner",
		SessionID: "s-exp",
	})
	if err != nil {
		t.Fatalf("Resume parked dedicated slot failed: %v", err)
	}
	if resumed.State != contracts.SlotStateActive || resumed.SlotClass != contracts.SlotClassDedicated {
		t.Fatalf("expected active dedicated resume response, got %+v", resumed)
	}
	if resumed.ExpiresAt == nil || !resumed.ExpiresAt.After(time.Now().UTC()) {
		t.Fatalf("expected expired ExpiresAt to be refreshed on Resume, got %v", resumed.ExpiresAt)
	}
	if got := sched.DedicatedReservedBytes(); got != 3*(1024<<20) {
		t.Fatalf("expected DedicatedReservedBytes=%d after resume, got %d", int64(3*(1024<<20)), got)
	}

	// Resume with explicit TTLSec updates ExpiresAt.
	resumed2, err := mgr.Resume(ctx, contracts.ResumeRequest{
		SlotID:    rExp.SlotID,
		Holder:    "owner",
		SessionID: "s-exp",
		TTLSec:    dedInt64Ptr(1200),
	})
	if err != nil {
		t.Fatalf("Resume with explicit TTLSec failed: %v", err)
	}
	if resumed2.ExpiresAt == nil || time.Until(*resumed2.ExpiresAt) < 1100*time.Second || time.Until(*resumed2.ExpiresAt) > 1300*time.Second {
		t.Fatalf("expected ExpiresAt ~1200s from now, got %v", resumed2.ExpiresAt)
	}
}

// AC3: Server limits (DEDICATED_MAX_ACTIVE, DEDICATED_MAX_TOTAL, RAM cap/contention + --wait wakeup,
// abortCreating & Resume rollback, validation errors).
func TestDedicated_AC3_ServerLimitsAndRAMReservation(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	insp := &safetyFakeInspector{exists: map[string]bool{}}
	gw := &dedFakeGateway{}
	dc := &dedFakeDevcontainer{}
	sched := newDedRecordingScheduler(4<<30, 2<<30) // pool 4GiB, dedicated cap 2GiB
	mgr := New(Dependencies{
		StateDir:               stateDir,
		DedicatedMaxActive:     dedIntPtr(1),
		DedicatedMaxTotal:      dedIntPtr(2),
		DedicatedDefaultTTLSec: dedInt64Ptr(3600),
		DedicatedMaxTTLSec:     dedInt64Ptr(7200),
		Scheduler:              sched,
		Gateway:                gw,
		Devcontainer:           dc,
		DockerInspect:          insp,
	})
	sched.SetOnCapacityChange(mgr.NotifyWaiters)

	// Validation: dedicated + ephemeral=true -> ErrInvalidArgument.
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SlotClass:  contracts.SlotClassDedicated,
		Ephemeral:  true,
		InlineJSON: dedInlineJSON,
	}); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for dedicated+ephemeral, got %v", err)
	}

	// Validation: ttl_sec on non-dedicated -> ErrInvalidArgument.
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SlotClass:  contracts.SlotClassEphemeral,
		TTLSec:     dedInt64Ptr(600),
		InlineJSON: dedInlineJSON,
	}); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for ttl_sec on ephemeral, got %v", err)
	}

	// Validation: ttl_sec=0 when DEDICATED_MAX_TTL_SEC > 0 -> ErrInvalidArgument.
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SlotClass:  contracts.SlotClassDedicated,
		TTLSec:     dedInt64Ptr(0),
		InlineJSON: dedInlineJSON,
	}); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for ttl_sec=0 when max>0, got %v", err)
	}

	// Validation: single slot exceeding DedicatedMaxRAMBytes (3072 MiB > 2048 MiB) -> ErrSlotExceedsPoolRAM (non-retryable, must not wait).
	bigInline := `{"image":"golang:1.24","hostRequirements":{"memory":"3gb"}}`
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: bigInline,
		Wait:       true,
		TimeoutSec: 5,
	}); !contracts.IsCode(err, contracts.ErrSlotExceedsPoolRAM) {
		t.Fatalf("expected ErrSlotExceedsPoolRAM for >DedicatedMaxRAMBytes, got %v", err)
	}

	// abortCreating rollback: Up failure releases dedicated RAM reservation.
	dc.upErr = errors.New("boom up")
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
	}); err == nil {
		t.Fatalf("expected Acquire to fail when Up fails")
	}
	if got := sched.DedicatedReservedBytes(); got != 0 {
		t.Fatalf("expected DedicatedReservedBytes=0 after abortCreating, got %d", got)
	}
	dc.upErr = nil

	// Acquire #1 -> succeeds (active=1, total=1).
	s1, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s1",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
	})
	if err != nil {
		t.Fatalf("Acquire #1: %v", err)
	}

	// Acquire #2 without wait -> hits DEDICATED_MAX_ACTIVE=1 -> ErrQuotaExceeded.
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s2",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
	}); !contracts.IsCode(err, contracts.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded on DEDICATED_MAX_ACTIVE, got %v", err)
	}

	// Park #1 -> releases RAM and active count (active=0, total=1).
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: s1.SlotID, Holder: "owner", SessionID: "s1"}); err != nil {
		t.Fatalf("Park #1: %v", err)
	}
	if got := sched.DedicatedReservedBytes(); got != 0 {
		t.Fatalf("expected DedicatedReservedBytes=0 after Park, got %d", got)
	}

	// Resume rollback: when ensureSlotRunning fails, ReleaseDedicated is called and slot stays parked.
	gw.mu.Lock()
	gw.resumeErr = errors.New("gateway boom")
	gw.mu.Unlock()
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{SlotID: s1.SlotID, Holder: "owner", SessionID: "s1"}); err == nil {
		t.Fatalf("expected Resume failure when gateway fails")
	}
	if got := sched.DedicatedReservedBytes(); got != 0 {
		t.Fatalf("expected DedicatedReservedBytes=0 after failed Resume, got %d", got)
	}
	gw.mu.Lock()
	gw.resumeErr = nil
	gw.mu.Unlock()

	// Acquire #2 -> succeeds (active=1, total=2).
	s2, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s2",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
	})
	if err != nil {
		t.Fatalf("Acquire #2: %v", err)
	}

	// Resume #1 while #2 is active -> hits DEDICATED_MAX_ACTIVE=1 -> ErrQuotaExceeded.
	if _, err := mgr.Resume(ctx, contracts.ResumeRequest{SlotID: s1.SlotID, Holder: "owner", SessionID: "s1"}); !contracts.IsCode(err, contracts.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded resuming #1 while #2 active, got %v", err)
	}

	// Park #2 -> active=0, total=2. Acquire #3 -> hits DEDICATED_MAX_TOTAL=2 -> ErrQuotaExceeded.
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: s2.SlotID, Holder: "owner", SessionID: "s2"}); err != nil {
		t.Fatalf("Park #2: %v", err)
	}
	if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s3",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
	}); !contracts.IsCode(err, contracts.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded on DEDICATED_MAX_TOTAL, got %v", err)
	}

	// --wait wakeup: start Acquire #3 with wait=true, then Release #2 -> #3 succeeds.
	waitDone := make(chan error, 1)
	go func() {
		_, aErr := mgr.Acquire(ctx, contracts.AcquireRequest{
			Holder:     "owner",
			SessionID:  "s3",
			SlotClass:  contracts.SlotClassDedicated,
			InlineJSON: dedInlineJSON,
			Wait:       true,
			TimeoutSec: 5,
		})
		waitDone <- aErr
	}()
	time.Sleep(50 * time.Millisecond)
	if _, err := mgr.Release(ctx, contracts.ReleaseRequest{SlotID: s2.SlotID, Holder: "owner", SessionID: "s2", Discard: true}); err != nil {
		t.Fatalf("Release #2: %v", err)
	}
	if err := <-waitDone; err != nil {
		t.Fatalf("expected waiting dedicated Acquire to succeed after Release, got %v", err)
	}
}

// AC3 Renew: dedicated-only, active-only (parked -> ErrInvalidState with resume hint),
// authorizeLifecycleLocked (Takeover), ValidateDedicatedTTL, and persistLease rollback.
func TestDedicated_AC3_RenewActiveOnlyAndRollback(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	insp := &safetyFakeInspector{exists: map[string]bool{}}
	sched := newDedRecordingScheduler(8<<30, 4<<30)
	mgr := New(Dependencies{
		StateDir:               stateDir,
		DedicatedMaxActive:     dedIntPtr(2),
		DedicatedMaxTotal:      dedIntPtr(4),
		DedicatedDefaultTTLSec: dedInt64Ptr(3600),
		DedicatedMaxTTLSec:     dedInt64Ptr(7200),
		Scheduler:              sched,
		Gateway:                &dedFakeGateway{},
		Devcontainer:           &dedFakeDevcontainer{},
		DockerInspect:          insp,
	})

	// Standard/ephemeral slot cannot be renewed -> ErrInvalidArgument.
	eph, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-eph",
		InlineJSON: dedInlineJSON,
	})
	if err != nil {
		t.Fatalf("acquire ephemeral: %v", err)
	}
	if _, err := mgr.Renew(ctx, contracts.RenewRequest{SlotID: eph.SlotID, Holder: "owner", SessionID: "s-eph"}); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument renewing non-dedicated slot, got %v", err)
	}

	// Dedicated active slot: Renew succeeds and extends ExpiresAt.
	ded, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-ded",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(600),
	})
	if err != nil {
		t.Fatalf("acquire dedicated: %v", err)
	}
	renewed, err := mgr.Renew(ctx, contracts.RenewRequest{
		SlotID:    ded.SlotID,
		Holder:    "owner",
		SessionID: "s-ded",
		TTLSec:    dedInt64Ptr(5000),
	})
	if err != nil {
		t.Fatalf("Renew active dedicated failed: %v", err)
	}
	if renewed.State != contracts.SlotStateActive || renewed.SlotClass != contracts.SlotClassDedicated || renewed.ExpiresAt == nil {
		t.Fatalf("unexpected RenewResponse: %+v", renewed)
	}
	if !renewed.ExpiresAt.After(*ded.ExpiresAt) {
		t.Fatalf("expected renewed ExpiresAt (%v) > initial (%v)", renewed.ExpiresAt, ded.ExpiresAt)
	}

	// Wrong session without Takeover -> rejected; with Takeover=true -> allowed.
	if _, err := mgr.Renew(ctx, contracts.RenewRequest{
		SlotID:    ded.SlotID,
		Holder:    "owner",
		SessionID: "other-session",
	}); err == nil {
		t.Fatalf("expected unauthorized Renew from wrong session without takeover to fail")
	}
	if _, err := mgr.Renew(ctx, contracts.RenewRequest{
		SlotID:    ded.SlotID,
		Holder:    "owner",
		SessionID: "other-session",
		Takeover:  true,
		TTLSec:    dedInt64Ptr(4000),
	}); err != nil {
		t.Fatalf("expected Renew with Takeover=true to succeed, got %v", err)
	}

	// Invalid TTL (> max) -> ErrInvalidArgument.
	if _, err := mgr.Renew(ctx, contracts.RenewRequest{
		SlotID:    ded.SlotID,
		Holder:    "owner",
		SessionID: "s-ded",
		TTLSec:    dedInt64Ptr(99999),
	}); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for TTL > max, got %v", err)
	}

	// Disk persist failure rollback: replace lease file with a directory so atomic rename fails.
	mgr.mu.Lock()
	prevExp := *mgr.slots[ded.SlotID].ExpiresAt
	prevAct := mgr.slots[ded.SlotID].LastActivityAt
	mgr.mu.Unlock()

	leaseFile := filepath.Join(stateDir, "leases", ded.SlotID+".json")
	if err := os.Remove(leaseFile); err != nil {
		t.Fatalf("remove lease file: %v", err)
	}
	if err := os.Mkdir(leaseFile, 0o700); err != nil {
		t.Fatalf("mkdir blocking lease file: %v", err)
	}
	if _, err := mgr.Renew(ctx, contracts.RenewRequest{
		SlotID:    ded.SlotID,
		Holder:    "owner",
		SessionID: "s-ded",
		TTLSec:    dedInt64Ptr(7000),
	}); err == nil {
		t.Fatalf("expected Renew to fail when persistLease fails")
	}
	mgr.mu.Lock()
	afterExp := *mgr.slots[ded.SlotID].ExpiresAt
	afterAct := mgr.slots[ded.SlotID].LastActivityAt
	mgr.mu.Unlock()
	if !afterExp.Equal(prevExp) || !afterAct.Equal(prevAct) {
		t.Fatalf("expected in-memory ExpiresAt & LastActivityAt rolled back on persist failure: got exp=%v (want %v), act=%v (want %v)", afterExp, prevExp, afterAct, prevAct)
	}
	_ = os.Remove(leaseFile)

	// Park the dedicated slot -> Renew must fail with ErrInvalidState and hint mentioning resume.
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: ded.SlotID, Holder: "owner", SessionID: "s-ded"}); err != nil {
		t.Fatalf("Park dedicated: %v", err)
	}
	_, err = mgr.Renew(ctx, contracts.RenewRequest{SlotID: ded.SlotID, Holder: "owner", SessionID: "s-ded"})
	if !contracts.IsCode(err, contracts.ErrInvalidState) {
		t.Fatalf("expected ErrInvalidState renewing parked dedicated slot, got %v", err)
	}
	if ee, ok := contracts.AsEngineError(err); !ok || ee.Hint == "" {
		t.Fatalf("expected EngineError with resume hint for parked Renew, got %v", err)
	}
}

// AC4: Dedicated immunity across Pass 2/3, archiveAndTeardown, popEvictableSlotLocked,
// tryReuseWarmSlotOnce, ReconcileStartup (+ ReconcileDedicated), and Release VerifyDelivered.
func TestDedicated_AC4_ImmunityAcrossReaperEvictionReuseStartup(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	insp := &safetyFakeInspector{
		exists: map[string]bool{
			"ctr-ded-active-ok": true,
			"ctr-ded-vanished":  false,
			"ctr-ded-parked":    false,
		},
		vols: []LabeledVolume{
			{Name: "ado-ws-ded-active-ok", SlotID: "ded-active-ok"},
			{Name: "ado-ws-ded-vanished", SlotID: "ded-vanished"},
			{Name: "ado-ws-ded-parked", SlotID: "ded-parked"},
			{Name: "ado-ws-ded-evicting", SlotID: "ded-evicting"},
		},
	}
	rsc := &safetyFakeRescue{}
	git := &dedFakeGitOps{
		verifyOK: false,
		verifyRepos: []contracts.RepoStatus{{
			Name: "repo", Path: "/workspaces/repo", Mode: contracts.RepoModeRW, Dirty: true,
		}},
	}
	sched := newDedRecordingScheduler(16<<30, 8<<30)

	// Write lease records to disk for ReconcileStartup testing.
	leasesDir := filepath.Join(stateDir, "leases")
	if err := os.MkdirAll(leasesDir, 0o700); err != nil {
		t.Fatalf("mkdir leases: %v", err)
	}
	oldTime := time.Now().UTC().Add(-100 * time.Hour)
	future := time.Now().UTC().Add(24 * time.Hour)
	writeRec := func(r contracts.LeaseRecord) {
		raw, err := json.MarshalIndent(r, "", "  ")
		if err != nil {
			t.Fatalf("marshal %s: %v", r.SlotID, err)
		}
		if err := os.WriteFile(filepath.Join(leasesDir, r.SlotID+".json"), raw, 0o600); err != nil {
			t.Fatalf("write %s: %v", r.SlotID, err)
		}
	}
	writeRec(contracts.LeaseRecord{
		SlotID:             "ded-active-ok",
		SlotClass:          contracts.SlotClassDedicated,
		State:              contracts.SlotStateActive,
		Holder:             "owner",
		PrimaryContainerID: "ctr-ded-active-ok",
		WorkspaceVolume:    "ado-ws-ded-active-ok",
		RAMPeakBytes:       2 << 30,
		CreatedAt:          oldTime,
		LastActivityAt:     oldTime,
		ExpiresAt:          &future,
		Repos:              []contracts.RepoStatus{{Name: "repo", Path: "/workspaces/repo", Mode: contracts.RepoModeRW, HasRemote: true}},
	})
	writeRec(contracts.LeaseRecord{
		SlotID:             "ded-vanished",
		SlotClass:          contracts.SlotClassDedicated,
		State:              contracts.SlotStateActive,
		Holder:             "owner",
		PrimaryContainerID: "ctr-ded-vanished",
		WorkspaceVolume:    "ado-ws-ded-vanished",
		RAMPeakBytes:       1 << 30,
		CreatedAt:          oldTime,
		LastActivityAt:     oldTime,
	})
	writeRec(contracts.LeaseRecord{
		SlotID:             "ded-parked",
		SlotClass:          contracts.SlotClassDedicated,
		State:              contracts.SlotStateParked,
		Holder:             "", // unclaimed!
		ProjectKey:         "proj1234",
		DevcontainerSource: "remote",
		DevcontainerSHA256: "sha-match",
		PrimaryContainerID: "ctr-ded-parked",
		WorkspaceVolume:    "ado-ws-ded-parked",
		RAMPeakBytes:       1 << 30,
		IdleLimitSec:       60,
		CreatedAt:          oldTime,
		LastActivityAt:     oldTime,
		ParkedAt:           &oldTime,
	})
	writeRec(contracts.LeaseRecord{
		SlotID:          "ded-evicting",
		SlotClass:       contracts.SlotClassDedicated,
		State:           contracts.SlotStateEvicting,
		Holder:          "owner",
		WorkspaceVolume: "ado-ws-ded-evicting",
		RAMPeakBytes:    1 << 30,
		CreatedAt:       oldTime,
		LastActivityAt:  oldTime,
	})

	mgr := New(Dependencies{
		StateDir:                stateDir,
		IdleLimitSec:            60,
		StandardParkedMaxAgeSec: dedInt64Ptr(60),
		MaxParkedSlots:          dedIntPtr(1),
		Scheduler:               sched,
		Gateway:                 &dedFakeGateway{},
		Devcontainer:            &dedFakeDevcontainer{},
		DockerInspect:           insp,
		GitOps:                  git,
		Rescue:                  rsc,
	})

	// 1. ReconcileStartup: preserves all 4 dedicated volumes, parks vanished/evicting, calls ReconcileDedicated.
	if err := mgr.ReconcileStartup(ctx); err != nil {
		t.Fatalf("ReconcileStartup: %v", err)
	}
	if len(insp.removedVols) != 0 {
		t.Fatalf("ReconcileStartup must NEVER remove dedicated volumes, removed: %v", insp.removedVols)
	}
	mgr.mu.Lock()
	if mgr.slots["ded-active-ok"].State != contracts.SlotStateActive {
		t.Fatalf("ded-active-ok should stay active, got %s", mgr.slots["ded-active-ok"].State)
	}
	if mgr.slots["ded-vanished"].State != contracts.SlotStateParked || mgr.slots["ded-vanished"].Reason != "container_vanished" {
		t.Fatalf("ded-vanished should be parked/container_vanished, got %s/%s", mgr.slots["ded-vanished"].State, mgr.slots["ded-vanished"].Reason)
	}
	if mgr.slots["ded-parked"].State != contracts.SlotStateParked || mgr.slots["ded-parked"].Reason != "container_vanished" {
		t.Fatalf("ded-parked should stay parked/container_vanished, got %s/%s", mgr.slots["ded-parked"].State, mgr.slots["ded-parked"].Reason)
	}
	if mgr.slots["ded-evicting"].State != contracts.SlotStateParked || mgr.slots["ded-evicting"].Reason != "evict_interrupted" {
		t.Fatalf("ded-evicting should recover to parked/evict_interrupted, got %s/%s", mgr.slots["ded-evicting"].State, mgr.slots["ded-evicting"].Reason)
	}
	mgr.mu.Unlock()
	if len(sched.reconcileSnapshot) != 1 || sched.reconcileSnapshot["ded-active-ok"] != 2<<30 {
		t.Fatalf("expected ReconcileDedicated with only active ded-active-ok (2GiB), got %v", sched.reconcileSnapshot)
	}

	// 2. RunFastCleanOnce Pass 2/3: all 3 old parked dedicated slots exceed StandardParkedMaxAgeSec=60 & MaxParkedSlots=1,
	// yet NONE are evicted or archived.
	evicted, err := mgr.RunFastCleanOnce(ctx)
	if err != nil {
		t.Fatalf("RunFastCleanOnce: %v", err)
	}
	if evicted != 0 || len(rsc.archived) != 0 || len(insp.removedVols) != 0 {
		t.Fatalf("dedicated slots must be immune to Pass 2/3: evicted=%d archived=%v removedVols=%v", evicted, rsc.archived, insp.removedVols)
	}

	// 3. popEvictableSlotLocked: must return nil even though ded-parked has Holder="" and expired IdleLimitSec.
	mgr.mu.Lock()
	evictCand := mgr.popEvictableSlotLocked()
	mgr.mu.Unlock()
	if evictCand != nil {
		t.Fatalf("popEvictableSlotLocked must skip dedicated slots, got %+v", evictCand)
	}

	// 4. tryReuseWarmSlotOnce: must NOT reuse ded-parked even when ProjectKey/DevcontainerSHA256 match.
	reusedResp, ok, _, err := mgr.tryReuseWarmSlotOnce(ctx, "proj1234", "other", contracts.AcquireRequest{Holder: "other"}, nil, "remote", "sha-match", nil, map[string]bool{})
	if err != nil || ok || reusedResp != nil {
		t.Fatalf("tryReuseWarmSlotOnce must skip dedicated slots, got ok=%v resp=%+v err=%v", ok, reusedResp, err)
	}

	// 5. archiveAndTeardown: rejects dedicated snapshot without archiving or deleting volume.
	mgr.mu.Lock()
	snap := *mgr.slots["ded-active-ok"]
	mgr.mu.Unlock()
	if err := mgr.archiveAndTeardown(ctx, &snap); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected archiveAndTeardown to reject dedicated slot with ErrInvalidArgument, got %v", err)
	}
	if len(rsc.archived) != 0 || len(insp.removedVols) != 0 {
		t.Fatalf("archiveAndTeardown on dedicated must have zero side effects")
	}

	// 6. Release enforces VerifyDelivered unless discard=true.
	if _, err := mgr.Release(ctx, contracts.ReleaseRequest{SlotID: "ded-active-ok", Holder: "owner", Operator: true}); !contracts.IsCode(err, contracts.ErrDirtyWorkspace) {
		t.Fatalf("expected Release(discard=false) on dirty dedicated slot to return ErrDirtyWorkspace, got %v", err)
	}
	if _, err := mgr.Release(ctx, contracts.ReleaseRequest{SlotID: "ded-active-ok", Holder: "owner", Operator: true, Discard: true}); err != nil {
		t.Fatalf("expected Release(discard=true) on dedicated slot to succeed, got %v", err)
	}
	if got := sched.DedicatedReservedBytes(); got != 0 {
		t.Fatalf("expected DedicatedReservedBytes=0 after releasing ded-active-ok, got %d", got)
	}
}

type dedBlockingStopInspector struct {
	*safetyFakeInspector
	stopEntered chan struct{}
	stopRelease chan struct{}
	once        sync.Once
}

func (b *dedBlockingStopInspector) StopSlotContainers(ctx context.Context, slotID string) error {
	b.once.Do(func() {
		close(b.stopEntered)
	})
	<-b.stopRelease
	return b.safetyFakeInspector.StopSlotContainers(ctx, slotID)
}

func TestDedicated_RenewRejectedWhilePass1OrParkStopping(t *testing.T) {
	ctx := context.Background()

	// 1. Race between RunFastCleanOnce Pass 1 and Renew: Renew must be rejected while stopSlotContainers is in flight.
	t.Run("pass1_blocks_renew", func(t *testing.T) {
		stateDir := t.TempDir()
		insp := &dedBlockingStopInspector{
			safetyFakeInspector: &safetyFakeInspector{exists: map[string]bool{}},
			stopEntered:         make(chan struct{}),
			stopRelease:         make(chan struct{}),
		}
		sched := newDedRecordingScheduler(8<<30, 4<<30)
		mgr := New(Dependencies{
			StateDir:               stateDir,
			DedicatedMaxActive:     dedIntPtr(2),
			DedicatedMaxTotal:      dedIntPtr(4),
			DedicatedDefaultTTLSec: dedInt64Ptr(3600),
			DedicatedMaxTTLSec:     dedInt64Ptr(7200),
			Scheduler:              sched,
			Gateway:                &dedFakeGateway{},
			Devcontainer:           &dedFakeDevcontainer{},
			DockerInspect:          insp,
		})

		acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Holder:     "owner",
			SessionID:  "s-race1",
			SlotClass:  contracts.SlotClassDedicated,
			InlineJSON: dedInlineJSON,
			TTLSec:     dedInt64Ptr(60),
		})
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		past := time.Now().UTC().Add(-5 * time.Minute)
		mgr.mu.Lock()
		mgr.slots[acq.SlotID].ExpiresAt = &past
		mgr.mu.Unlock()

		cleanDone := make(chan error, 1)
		go func() {
			_, cErr := mgr.RunFastCleanOnce(ctx)
			cleanDone <- cErr
		}()

		<-insp.stopEntered
		renewResp, renewErr := mgr.Renew(ctx, contracts.RenewRequest{
			SlotID:    acq.SlotID,
			Holder:    "owner",
			SessionID: "s-race1",
			TTLSec:    dedInt64Ptr(3600),
		})
		close(insp.stopRelease)
		if err := <-cleanDone; err != nil {
			t.Fatalf("RunFastCleanOnce: %v", err)
		}
		if renewErr == nil || renewResp != nil {
			t.Fatalf("expected Renew to fail while Pass 1 is stopping containers, got resp=%+v err=%v", renewResp, renewErr)
		}
		if !contracts.IsCode(renewErr, contracts.ErrSlotBusy) {
			t.Fatalf("expected ErrSlotBusy, got %v", renewErr)
		}
		mgr.mu.Lock()
		rec := mgr.slots[acq.SlotID]
		mgr.mu.Unlock()
		if rec.State != contracts.SlotStateParked || rec.Reason != "ttl_expired" {
			t.Fatalf("expected slot parked/ttl_expired after Pass 1, got %s/%s", rec.State, rec.Reason)
		}
	})

	// 2. Race between Park and Renew: Renew must be rejected while Park's stopSlotContainers is in flight.
	t.Run("park_blocks_renew", func(t *testing.T) {
		stateDir := t.TempDir()
		insp := &dedBlockingStopInspector{
			safetyFakeInspector: &safetyFakeInspector{exists: map[string]bool{}},
			stopEntered:         make(chan struct{}),
			stopRelease:         make(chan struct{}),
		}
		sched := newDedRecordingScheduler(8<<30, 4<<30)
		mgr := New(Dependencies{
			StateDir:               stateDir,
			DedicatedMaxActive:     dedIntPtr(2),
			DedicatedMaxTotal:      dedIntPtr(4),
			DedicatedDefaultTTLSec: dedInt64Ptr(3600),
			DedicatedMaxTTLSec:     dedInt64Ptr(7200),
			Scheduler:              sched,
			Gateway:                &dedFakeGateway{},
			Devcontainer:           &dedFakeDevcontainer{},
			DockerInspect:          insp,
		})

		acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Holder:     "owner",
			SessionID:  "s-race2",
			SlotClass:  contracts.SlotClassDedicated,
			InlineJSON: dedInlineJSON,
			TTLSec:     dedInt64Ptr(600),
		})
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}

		parkDone := make(chan error, 1)
		go func() {
			_, pErr := mgr.Park(ctx, contracts.ParkRequest{
				SlotID:    acq.SlotID,
				Holder:    "owner",
				SessionID: "s-race2",
			})
			parkDone <- pErr
		}()

		<-insp.stopEntered
		renewResp, renewErr := mgr.Renew(ctx, contracts.RenewRequest{
			SlotID:    acq.SlotID,
			Holder:    "owner",
			SessionID: "s-race2",
			TTLSec:    dedInt64Ptr(3600),
		})
		close(insp.stopRelease)
		if err := <-parkDone; err != nil {
			t.Fatalf("Park: %v", err)
		}
		if renewErr == nil || renewResp != nil {
			t.Fatalf("expected Renew to fail while Park is stopping containers, got resp=%+v err=%v", renewResp, renewErr)
		}
		if !contracts.IsCode(renewErr, contracts.ErrSlotBusy) {
			t.Fatalf("expected ErrSlotBusy, got %v", renewErr)
		}
	})

	// 3. Normal foreground exec (activeExecs > 0, parkingSlots == false) STILL allows Renew.
	t.Run("active_exec_allows_renew", func(t *testing.T) {
		stateDir := t.TempDir()
		sched := newDedRecordingScheduler(8<<30, 4<<30)
		mgr := New(Dependencies{
			StateDir:               stateDir,
			DedicatedMaxActive:     dedIntPtr(2),
			DedicatedMaxTotal:      dedIntPtr(4),
			DedicatedDefaultTTLSec: dedInt64Ptr(3600),
			DedicatedMaxTTLSec:     dedInt64Ptr(7200),
			Scheduler:              sched,
			Gateway:                &dedFakeGateway{},
			Devcontainer:           &dedFakeDevcontainer{},
			DockerInspect:          &safetyFakeInspector{exists: map[string]bool{}},
		})

		acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Holder:     "owner",
			SessionID:  "s-exec",
			SlotClass:  contracts.SlotClassDedicated,
			InlineJSON: dedInlineJSON,
			TTLSec:     dedInt64Ptr(600),
		})
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		mgr.mu.Lock()
		mgr.activeExecs[acq.SlotID] = 1
		mgr.mu.Unlock()
		defer func() {
			mgr.mu.Lock()
			delete(mgr.activeExecs, acq.SlotID)
			mgr.mu.Unlock()
		}()

		renewResp, err := mgr.Renew(ctx, contracts.RenewRequest{
			SlotID:    acq.SlotID,
			Holder:    "owner",
			SessionID: "s-exec",
			TTLSec:    dedInt64Ptr(3600),
		})
		if err != nil {
			t.Fatalf("expected Renew to succeed during normal foreground exec, got %v", err)
		}
		if renewResp.State != contracts.SlotStateActive || renewResp.ExpiresAt == nil || !renewResp.ExpiresAt.After(*acq.ExpiresAt) {
			t.Fatalf("unexpected RenewResponse during foreground exec: %+v", renewResp)
		}
	})
}
