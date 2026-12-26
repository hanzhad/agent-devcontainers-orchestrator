package lease

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type slidingActivityGateway struct {
	*dedFakeGateway
	mu         sync.Mutex
	activityAt map[string]time.Time
	hasEntry   map[string]bool
}

func newSlidingActivityGateway() *slidingActivityGateway {
	return &slidingActivityGateway{
		dedFakeGateway: &dedFakeGateway{},
		activityAt:     make(map[string]time.Time),
		hasEntry:       make(map[string]bool),
	}
}

func (g *slidingActivityGateway) setActivity(slotID string, ts time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.activityAt[slotID] = ts
	g.hasEntry[slotID] = true
}

func (g *slidingActivityGateway) LastGatewayActivity(slotID string) (time.Time, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.hasEntry[slotID] {
		return time.Time{}, false
	}
	return g.activityAt[slotID], true
}

type slidingHookDevcontainer struct {
	*dedFakeDevcontainer
	onExec func(slotID string)
}

func (d *slidingHookDevcontainer) Exec(ctx context.Context, slotID, containerID string, cmd []string, env map[string]string) (int, string, string, error) {
	if d.onExec != nil {
		d.onExec(slotID)
	}
	return d.dedFakeDevcontainer.Exec(ctx, slotID, containerID, cmd, env)
}

func readLeaseRecordFromDisk(t *testing.T, stateDir, slotID string) contracts.LeaseRecord {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stateDir, "leases", slotID+".json"))
	if err != nil {
		t.Fatalf("read lease file for %s: %v", slotID, err)
	}
	var rec contracts.LeaseRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("unmarshal lease file for %s: %v", slotID, err)
	}
	return rec
}

func newSlidingTestManager(t *testing.T, defaultTTL, maxTTL int64, gw contracts.GatewayManager, dc contracts.DevcontainerRunner, insp ContainerInspector) (*Manager, string) {
	t.Helper()
	stateDir := t.TempDir()
	if gw == nil {
		gw = newSlidingActivityGateway()
	}
	if dc == nil {
		dc = &dedFakeDevcontainer{}
	}
	if insp == nil {
		insp = &safetyFakeInspector{
			exists:   map[string]bool{},
			cpuByCtr: map[string]float64{},
		}
	}
	sched := newDedRecordingScheduler(16<<30, 8<<30)
	mgr := New(Dependencies{
		StateDir:               stateDir,
		DedicatedMaxActive:     dedIntPtr(4),
		DedicatedMaxTotal:      dedIntPtr(8),
		DedicatedDefaultTTLSec: dedInt64Ptr(defaultTTL),
		DedicatedMaxTTLSec:     dedInt64Ptr(maxTTL),
		Scheduler:              sched,
		Gateway:                gw,
		Devcontainer:           dc,
		DockerInspect:          insp,
	})
	return mgr, stateDir
}

func TestDedicatedSlidingTTL_AcquireAndRenewPersistTTLSecAndRollback(t *testing.T) {
	ctx := context.Background()
	mgr, stateDir := newSlidingTestManager(t, 3600, 0, nil, nil, nil)

	// 1. Acquire with explicit TTLSec persists ttl_sec in memory and on disk.
	expSlot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-explicit",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(600),
	})
	if err != nil {
		t.Fatalf("Acquire explicit TTL: %v", err)
	}
	diskExp := readLeaseRecordFromDisk(t, stateDir, expSlot.SlotID)
	if diskExp.TTLSec != 600 {
		t.Fatalf("expected persisted TTLSec=600, got %d", diskExp.TTLSec)
	}

	// 2. Acquire without TTLSec persists default TTLSec.
	defSlot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-default",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
	})
	if err != nil {
		t.Fatalf("Acquire default TTL: %v", err)
	}
	diskDef := readLeaseRecordFromDisk(t, stateDir, defSlot.SlotID)
	if diskDef.TTLSec != 3600 {
		t.Fatalf("expected persisted default TTLSec=3600, got %d", diskDef.TTLSec)
	}

	// 3. Acquire with TTLSec=0 persists TTLSec=0 and ExpiresAt=nil.
	noTTLSlot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-nottl",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(0),
	})
	if err != nil {
		t.Fatalf("Acquire no-TTL: %v", err)
	}
	diskNoTTL := readLeaseRecordFromDisk(t, stateDir, noTTLSlot.SlotID)
	if diskNoTTL.TTLSec != 0 || diskNoTTL.ExpiresAt != nil {
		t.Fatalf("expected TTLSec=0 and ExpiresAt=nil, got ttl=%d exp=%v", diskNoTTL.TTLSec, diskNoTTL.ExpiresAt)
	}

	// 4. Renew updates TTLSec on disk and in memory.
	if _, err := mgr.Renew(ctx, contracts.RenewRequest{
		SlotID:    expSlot.SlotID,
		Holder:    "owner",
		SessionID: "s-explicit",
		TTLSec:    dedInt64Ptr(5000),
	}); err != nil {
		t.Fatalf("Renew explicit TTL: %v", err)
	}
	diskRenewed := readLeaseRecordFromDisk(t, stateDir, expSlot.SlotID)
	if diskRenewed.TTLSec != 5000 {
		t.Fatalf("expected renewed TTLSec=5000, got %d", diskRenewed.TTLSec)
	}

	// 5. Renew persist failure rolls back TTLSec, ExpiresAt, and LastActivityAt.
	mgr.mu.Lock()
	prevTTL := mgr.slots[expSlot.SlotID].TTLSec
	prevExp := *mgr.slots[expSlot.SlotID].ExpiresAt
	prevAct := mgr.slots[expSlot.SlotID].LastActivityAt
	mgr.mu.Unlock()

	leaseFile := filepath.Join(stateDir, "leases", expSlot.SlotID+".json")
	if err := os.Remove(leaseFile); err != nil {
		t.Fatalf("remove lease file: %v", err)
	}
	if err := os.Mkdir(leaseFile, 0o700); err != nil {
		t.Fatalf("mkdir blocking lease file: %v", err)
	}
	if _, err := mgr.Renew(ctx, contracts.RenewRequest{
		SlotID:    expSlot.SlotID,
		Holder:    "owner",
		SessionID: "s-explicit",
		TTLSec:    dedInt64Ptr(7200),
	}); err == nil {
		t.Fatalf("expected Renew to fail when persistLease fails")
	}
	mgr.mu.Lock()
	afterRec := *mgr.slots[expSlot.SlotID]
	mgr.mu.Unlock()
	if afterRec.TTLSec != prevTTL {
		t.Fatalf("expected TTLSec rolled back to %d on persist failure, got %d", prevTTL, afterRec.TTLSec)
	}
	if afterRec.ExpiresAt == nil || !afterRec.ExpiresAt.Equal(prevExp) {
		t.Fatalf("expected ExpiresAt rolled back to %v, got %v", prevExp, afterRec.ExpiresAt)
	}
	if !afterRec.LastActivityAt.Equal(prevAct) {
		t.Fatalf("expected LastActivityAt rolled back to %v, got %v", prevAct, afterRec.LastActivityAt)
	}
	_ = os.Remove(leaseFile)

	// 6. Renew with TTLSec=0 disables auto-park and persists TTLSec=0.
	if _, err := mgr.Renew(ctx, contracts.RenewRequest{
		SlotID:    defSlot.SlotID,
		Holder:    "owner",
		SessionID: "s-default",
		TTLSec:    dedInt64Ptr(0),
	}); err != nil {
		t.Fatalf("Renew TTLSec=0: %v", err)
	}
	diskDisabled := readLeaseRecordFromDisk(t, stateDir, defSlot.SlotID)
	if diskDisabled.TTLSec != 0 || diskDisabled.ExpiresAt != nil {
		t.Fatalf("expected Renew TTLSec=0 to disable auto-park, got ttl=%d exp=%v", diskDisabled.TTLSec, diskDisabled.ExpiresAt)
	}
}

func TestDedicatedSlidingTTL_TouchActivitySlidesNeverBackwardAndLegacyFallback(t *testing.T) {
	ctx := context.Background()
	mgr, stateDir := newSlidingTestManager(t, 1800, 0, nil, nil, nil)

	// 1. Active dedicated slot with TTLSec=600 and near-expiry ExpiresAt slides to ~now+600s.
	slot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-touch",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(600),
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	soon := time.Now().UTC().Add(10 * time.Second)
	mgr.mu.Lock()
	mgr.slots[slot.SlotID].ExpiresAt = &soon
	mgr.mu.Unlock()

	beforeTouch := time.Now().UTC()
	mgr.TouchActivity(slot.SlotID)
	disk := readLeaseRecordFromDisk(t, stateDir, slot.SlotID)
	minWant := beforeTouch.Add(590 * time.Second)
	maxWant := beforeTouch.Add(610 * time.Second)
	if disk.ExpiresAt == nil || disk.ExpiresAt.Before(minWant) || disk.ExpiresAt.After(maxWant) {
		t.Fatalf("TouchActivity expected ExpiresAt in [%v, %v], got %v", minWant, maxWant, disk.ExpiresAt)
	}

	// 2. TouchActivity never moves ExpiresAt backward.
	farFuture := time.Now().UTC().Add(3600 * time.Second)
	mgr.mu.Lock()
	mgr.slots[slot.SlotID].ExpiresAt = &farFuture
	mgr.mu.Unlock()
	mgr.TouchActivity(slot.SlotID)
	mgr.mu.Lock()
	gotFar := mgr.slots[slot.SlotID].ExpiresAt
	mgr.mu.Unlock()
	if gotFar == nil || !gotFar.Equal(farFuture) {
		t.Fatalf("TouchActivity must not move ExpiresAt backward: got %v want %v", gotFar, farFuture)
	}

	// 3. Legacy record with TTLSec==0 and non-nil ExpiresAt falls back to DedicatedDefaultTTLSec (1800s).
	legacy, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-legacy",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(600),
	})
	if err != nil {
		t.Fatalf("Acquire legacy: %v", err)
	}
	mgr.mu.Lock()
	mgr.slots[legacy.SlotID].TTLSec = 0
	mgr.slots[legacy.SlotID].ExpiresAt = &soon
	mgr.mu.Unlock()

	beforeLegacy := time.Now().UTC()
	mgr.TouchActivity(legacy.SlotID)
	diskLegacy := readLeaseRecordFromDisk(t, stateDir, legacy.SlotID)
	if diskLegacy.ExpiresAt == nil || diskLegacy.ExpiresAt.Before(beforeLegacy.Add(1790*time.Second)) {
		t.Fatalf("TouchActivity legacy fallback expected ~now+1800s, got %v", diskLegacy.ExpiresAt)
	}

	// 4. ExpiresAt==nil remains nil after TouchActivity.
	noTTL, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-nottl-touch",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(0),
	})
	if err != nil {
		t.Fatalf("Acquire noTTL: %v", err)
	}
	mgr.TouchActivity(noTTL.SlotID)
	mgr.mu.Lock()
	gotNoTTL := mgr.slots[noTTL.SlotID].ExpiresAt
	mgr.mu.Unlock()
	if gotNoTTL != nil {
		t.Fatalf("TouchActivity must preserve ExpiresAt=nil, got %v", gotNoTTL)
	}
}

func TestDedicatedSlidingTTL_ExecStartAndCompletionSlideExpiresAt(t *testing.T) {
	ctx := context.Background()
	var mgr *Manager
	var expAtExecStart *time.Time
	dc := &slidingHookDevcontainer{
		dedFakeDevcontainer: &dedFakeDevcontainer{},
		onExec: func(slotID string) {
			mgr.mu.Lock()
			if rec, ok := mgr.slots[slotID]; ok {
				expAtExecStart = copyTimePtr(rec.ExpiresAt)
			}
			mgr.mu.Unlock()
		},
	}
	mgr, _ = newSlidingTestManager(t, 1800, 0, nil, dc, nil)

	// 1. Exec slides ExpiresAt at start and completion.
	slot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-exec",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(600),
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	soon := time.Now().UTC().Add(15 * time.Second)
	mgr.mu.Lock()
	mgr.slots[slot.SlotID].ExpiresAt = &soon
	mgr.mu.Unlock()

	beforeExec := time.Now().UTC()
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:    slot.SlotID,
		Holder:    "owner",
		SessionID: "s-exec",
		Command:   []string{"echo", "ok"},
	}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if expAtExecStart == nil || expAtExecStart.Before(beforeExec.Add(590*time.Second)) {
		t.Fatalf("expected Exec start to slide ExpiresAt to ~now+600s, got %v", expAtExecStart)
	}
	mgr.mu.Lock()
	afterExec := copyTimePtr(mgr.slots[slot.SlotID].ExpiresAt)
	mgr.mu.Unlock()
	if afterExec == nil || afterExec.Before(*expAtExecStart) {
		t.Fatalf("expected Exec completion ExpiresAt >= start ExpiresAt (%v), got %v", expAtExecStart, afterExec)
	}

	// 2. Exec never moves ExpiresAt backward.
	farFuture := time.Now().UTC().Add(3600 * time.Second)
	mgr.mu.Lock()
	mgr.slots[slot.SlotID].ExpiresAt = &farFuture
	mgr.mu.Unlock()
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:    slot.SlotID,
		Holder:    "owner",
		SessionID: "s-exec",
		Command:   []string{"echo", "ok"},
	}); err != nil {
		t.Fatalf("Exec far future: %v", err)
	}
	mgr.mu.Lock()
	afterFar := mgr.slots[slot.SlotID].ExpiresAt
	mgr.mu.Unlock()
	if afterFar == nil || !afterFar.Equal(farFuture) {
		t.Fatalf("Exec must not move ExpiresAt backward: got %v want %v", afterFar, farFuture)
	}

	// 3. Exec on legacy record (TTLSec==0, non-nil ExpiresAt) falls back to DedicatedDefaultTTLSec (1800s).
	mgr.mu.Lock()
	mgr.slots[slot.SlotID].TTLSec = 0
	mgr.slots[slot.SlotID].ExpiresAt = &soon
	mgr.mu.Unlock()
	beforeLegacy := time.Now().UTC()
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:    slot.SlotID,
		Holder:    "owner",
		SessionID: "s-exec",
		Command:   []string{"echo", "legacy"},
	}); err != nil {
		t.Fatalf("Exec legacy: %v", err)
	}
	mgr.mu.Lock()
	afterLegacy := mgr.slots[slot.SlotID].ExpiresAt
	mgr.mu.Unlock()
	if afterLegacy == nil || afterLegacy.Before(beforeLegacy.Add(1790*time.Second)) {
		t.Fatalf("Exec legacy fallback expected ~now+1800s, got %v", afterLegacy)
	}

	// 4. Exec on ExpiresAt==nil preserves nil.
	noTTL, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-nottl-exec",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(0),
	})
	if err != nil {
		t.Fatalf("Acquire noTTL: %v", err)
	}
	if _, err := mgr.Exec(ctx, contracts.ExecRequest{
		SlotID:    noTTL.SlotID,
		Holder:    "owner",
		SessionID: "s-nottl-exec",
		Command:   []string{"echo", "nottl"},
	}); err != nil {
		t.Fatalf("Exec noTTL: %v", err)
	}
	mgr.mu.Lock()
	gotNoTTL := mgr.slots[noTTL.SlotID].ExpiresAt
	mgr.mu.Unlock()
	if gotNoTTL != nil {
		t.Fatalf("Exec must preserve ExpiresAt=nil, got %v", gotNoTTL)
	}
}

func TestDedicatedSlidingTTL_ResumeSlidesBeforeExpiryAndUpdatesTTLSec(t *testing.T) {
	ctx := context.Background()
	mgr, stateDir := newSlidingTestManager(t, 1800, 0, nil, nil, nil)

	// 1. Resume without ttl_sec BEFORE expiry slides ExpiresAt to ~now+TTLSec (600s).
	slot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-res",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(600),
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	notExpired := time.Now().UTC().Add(30 * time.Second)
	mgr.mu.Lock()
	mgr.slots[slot.SlotID].ExpiresAt = &notExpired
	mgr.mu.Unlock()

	beforeResume := time.Now().UTC()
	res1, err := mgr.Resume(ctx, contracts.ResumeRequest{
		SlotID:    slot.SlotID,
		Holder:    "owner",
		SessionID: "s-res",
	})
	if err != nil {
		t.Fatalf("Resume before expiry without ttl_sec: %v", err)
	}
	if res1.ExpiresAt == nil || res1.ExpiresAt.Before(beforeResume.Add(590*time.Second)) {
		t.Fatalf("expected Resume without ttl_sec to slide unexpired ExpiresAt to ~now+600s, got %v", res1.ExpiresAt)
	}

	// 2. Resume with explicit ttl_sec updates both TTLSec and ExpiresAt.
	beforeResume2 := time.Now().UTC()
	res2, err := mgr.Resume(ctx, contracts.ResumeRequest{
		SlotID:    slot.SlotID,
		Holder:    "owner",
		SessionID: "s-res",
		TTLSec:    dedInt64Ptr(1200),
	})
	if err != nil {
		t.Fatalf("Resume with explicit ttl_sec: %v", err)
	}
	if res2.ExpiresAt == nil || res2.ExpiresAt.Before(beforeResume2.Add(1190*time.Second)) {
		t.Fatalf("expected Resume ttl_sec=1200 ExpiresAt ~now+1200s, got %v", res2.ExpiresAt)
	}
	disk2 := readLeaseRecordFromDisk(t, stateDir, slot.SlotID)
	if disk2.TTLSec != 1200 {
		t.Fatalf("expected Resume with ttl_sec=1200 to persist TTLSec=1200, got %d", disk2.TTLSec)
	}

	// 3. Resume without ttl_sec when ExpiresAt==nil preserves nil and TTLSec=0.
	noTTL, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Holder:     "owner",
		SessionID:  "s-nottl-res",
		SlotClass:  contracts.SlotClassDedicated,
		InlineJSON: dedInlineJSON,
		TTLSec:     dedInt64Ptr(0),
	})
	if err != nil {
		t.Fatalf("Acquire noTTL: %v", err)
	}
	resNoTTL, err := mgr.Resume(ctx, contracts.ResumeRequest{
		SlotID:    noTTL.SlotID,
		Holder:    "owner",
		SessionID: "s-nottl-res",
	})
	if err != nil {
		t.Fatalf("Resume noTTL: %v", err)
	}
	if resNoTTL.ExpiresAt != nil {
		t.Fatalf("expected Resume without ttl_sec on no-TTL slot to preserve ExpiresAt=nil, got %v", resNoTTL.ExpiresAt)
	}
	diskNoTTL := readLeaseRecordFromDisk(t, stateDir, noTTL.SlotID)
	if diskNoTTL.TTLSec != 0 || diskNoTTL.ExpiresAt != nil {
		t.Fatalf("expected persisted TTLSec=0 ExpiresAt=nil, got ttl=%d exp=%v", diskNoTTL.TTLSec, diskNoTTL.ExpiresAt)
	}

	// 4. Legacy record (TTLSec==0, non-nil ExpiresAt) without ttl_sec slides using DedicatedDefaultTTLSec (1800s).
	mgr.mu.Lock()
	mgr.slots[slot.SlotID].TTLSec = 0
	mgr.slots[slot.SlotID].ExpiresAt = &notExpired
	mgr.mu.Unlock()
	beforeLegacy := time.Now().UTC()
	resLegacy, err := mgr.Resume(ctx, contracts.ResumeRequest{
		SlotID:    slot.SlotID,
		Holder:    "owner",
		SessionID: "s-res",
	})
	if err != nil {
		t.Fatalf("Resume legacy: %v", err)
	}
	if resLegacy.ExpiresAt == nil || resLegacy.ExpiresAt.Before(beforeLegacy.Add(1790*time.Second)) {
		t.Fatalf("expected Resume legacy fallback to slide ExpiresAt to ~now+1800s, got %v", resLegacy.ExpiresAt)
	}
}

func TestDedicatedSlidingTTL_RunFastCleanPass1(t *testing.T) {
	ctx := context.Background()

	t.Run("cpu_above_5_percent_advances_and_skips_park", func(t *testing.T) {
		insp := &safetyFakeInspector{exists: map[string]bool{}, cpuByCtr: map[string]float64{}}
		gw := newSlidingActivityGateway()
		mgr, _ := newSlidingTestManager(t, 3600, 0, gw, nil, insp)

		slot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Holder:     "owner",
			SessionID:  "s-cpu",
			SlotClass:  contracts.SlotClassDedicated,
			InlineJSON: dedInlineJSON,
			TTLSec:     dedInt64Ptr(600),
		})
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		pastExp := time.Now().UTC().Add(-1 * time.Minute)
		oldAct := time.Now().UTC().Add(-15 * time.Minute)
		mgr.mu.Lock()
		rec := mgr.slots[slot.SlotID]
		rec.ExpiresAt = &pastExp
		rec.LastActivityAt = oldAct
		insp.exists[rec.PrimaryContainerID] = true
		insp.cpuByCtr[rec.PrimaryContainerID] = 12.5
		mgr.mu.Unlock()

		beforeClean := time.Now().UTC()
		if _, err := mgr.RunFastCleanOnce(ctx); err != nil {
			t.Fatalf("RunFastCleanOnce: %v", err)
		}

		mgr.mu.Lock()
		got := *mgr.slots[slot.SlotID]
		mgr.mu.Unlock()
		if got.State != contracts.SlotStateActive {
			t.Fatalf("expected active slot when CPU > 5%%, got %s (reason=%q)", got.State, got.Reason)
		}
		if got.LastActivityAt.Before(beforeClean) {
			t.Fatalf("expected LastActivityAt >= %v, got %v", beforeClean, got.LastActivityAt)
		}
		if got.ExpiresAt == nil || got.ExpiresAt.Before(beforeClean.Add(590*time.Second)) {
			t.Fatalf("expected ExpiresAt slid to ~now+600s, got %v", got.ExpiresAt)
		}
	})

	t.Run("gateway_activity_slides_and_prevents_park", func(t *testing.T) {
		insp := &safetyFakeInspector{exists: map[string]bool{}, cpuByCtr: map[string]float64{}}
		gw := newSlidingActivityGateway()
		mgr, _ := newSlidingTestManager(t, 3600, 0, gw, nil, insp)

		slot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Holder:     "owner",
			SessionID:  "s-gw",
			SlotClass:  contracts.SlotClassDedicated,
			InlineJSON: dedInlineJSON,
			TTLSec:     dedInt64Ptr(600),
		})
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		pastExp := time.Now().UTC().Add(-1 * time.Minute)
		oldAct := time.Now().UTC().Add(-15 * time.Minute)
		gwAt := time.Now().UTC().Add(-30 * time.Second).Truncate(time.Nanosecond)
		mgr.mu.Lock()
		rec := mgr.slots[slot.SlotID]
		rec.ExpiresAt = &pastExp
		rec.LastActivityAt = oldAct
		insp.exists[rec.PrimaryContainerID] = true
		insp.cpuByCtr[rec.PrimaryContainerID] = 0.0
		mgr.mu.Unlock()
		gw.setActivity(slot.SlotID, gwAt)

		if _, err := mgr.RunFastCleanOnce(ctx); err != nil {
			t.Fatalf("RunFastCleanOnce: %v", err)
		}

		mgr.mu.Lock()
		got := *mgr.slots[slot.SlotID]
		mgr.mu.Unlock()
		if got.State != contracts.SlotStateActive {
			t.Fatalf("expected active slot when recent gateway activity exists, got %s (reason=%q)", got.State, got.Reason)
		}
		if !got.LastActivityAt.Equal(gwAt) {
			t.Fatalf("expected LastActivityAt=%v (gwAt), got %v", gwAt, got.LastActivityAt)
		}
		wantExp := gwAt.Add(600 * time.Second)
		if got.ExpiresAt == nil || !got.ExpiresAt.Equal(wantExp) {
			t.Fatalf("expected ExpiresAt=%v (gwAt+600s), got %v", wantExp, got.ExpiresAt)
		}
	})

	t.Run("gateway_activity_clamped_to_now", func(t *testing.T) {
		insp := &safetyFakeInspector{exists: map[string]bool{}, cpuByCtr: map[string]float64{}}
		gw := newSlidingActivityGateway()
		mgr, _ := newSlidingTestManager(t, 3600, 0, gw, nil, insp)

		slot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Holder:     "owner",
			SessionID:  "s-gw-clamp",
			SlotClass:  contracts.SlotClassDedicated,
			InlineJSON: dedInlineJSON,
			TTLSec:     dedInt64Ptr(600),
		})
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		pastExp := time.Now().UTC().Add(-1 * time.Minute)
		oldAct := time.Now().UTC().Add(-15 * time.Minute)
		futureGW := time.Now().UTC().Add(2 * time.Hour)
		mgr.mu.Lock()
		rec := mgr.slots[slot.SlotID]
		rec.ExpiresAt = &pastExp
		rec.LastActivityAt = oldAct
		insp.exists[rec.PrimaryContainerID] = true
		insp.cpuByCtr[rec.PrimaryContainerID] = 0.0
		mgr.mu.Unlock()
		gw.setActivity(slot.SlotID, futureGW)

		if _, err := mgr.RunFastCleanOnce(ctx); err != nil {
			t.Fatalf("RunFastCleanOnce: %v", err)
		}
		afterClean := time.Now().UTC()

		mgr.mu.Lock()
		got := *mgr.slots[slot.SlotID]
		mgr.mu.Unlock()
		if got.State != contracts.SlotStateActive {
			t.Fatalf("expected active slot with clamped gateway activity, got %s", got.State)
		}
		if got.LastActivityAt.After(afterClean) {
			t.Fatalf("expected clamped LastActivityAt <= %v, got %v", afterClean, got.LastActivityAt)
		}
		if got.ExpiresAt == nil || got.ExpiresAt.After(afterClean.Add(600*time.Second)) {
			t.Fatalf("expected clamped ExpiresAt <= %v, got %v", afterClean.Add(600*time.Second), got.ExpiresAt)
		}
	})

	t.Run("older_gateway_activity_does_not_prevent_park", func(t *testing.T) {
		insp := &safetyFakeInspector{exists: map[string]bool{}, cpuByCtr: map[string]float64{}}
		gw := newSlidingActivityGateway()
		mgr, _ := newSlidingTestManager(t, 3600, 0, gw, nil, insp)

		slot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Holder:     "owner",
			SessionID:  "s-gw-old",
			SlotClass:  contracts.SlotClassDedicated,
			InlineJSON: dedInlineJSON,
			TTLSec:     dedInt64Ptr(600),
		})
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		pastExp := time.Now().UTC().Add(-1 * time.Minute)
		oldAct := time.Now().UTC().Add(-11 * time.Minute)
		staleGW := time.Now().UTC().Add(-20 * time.Minute)
		mgr.mu.Lock()
		rec := mgr.slots[slot.SlotID]
		rec.ExpiresAt = &pastExp
		rec.LastActivityAt = oldAct
		insp.exists[rec.PrimaryContainerID] = true
		insp.cpuByCtr[rec.PrimaryContainerID] = 0.0
		mgr.mu.Unlock()
		gw.setActivity(slot.SlotID, staleGW)

		if _, err := mgr.RunFastCleanOnce(ctx); err != nil {
			t.Fatalf("RunFastCleanOnce: %v", err)
		}

		mgr.mu.Lock()
		got := *mgr.slots[slot.SlotID]
		mgr.mu.Unlock()
		if got.State != contracts.SlotStateParked || got.Reason != "ttl_expired" {
			t.Fatalf("expected parked/ttl_expired when gateway activity is older than LastActivityAt, got %s/%q", got.State, got.Reason)
		}
	})

	t.Run("idle_cpu_le_5_percent_auto_parks_ttl_expired", func(t *testing.T) {
		insp := &safetyFakeInspector{exists: map[string]bool{}, cpuByCtr: map[string]float64{}}
		gw := newSlidingActivityGateway()
		mgr, _ := newSlidingTestManager(t, 3600, 0, gw, nil, insp)

		slot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Holder:     "owner",
			SessionID:  "s-idle",
			SlotClass:  contracts.SlotClassDedicated,
			InlineJSON: dedInlineJSON,
			TTLSec:     dedInt64Ptr(600),
		})
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		pastExp := time.Now().UTC().Add(-1 * time.Minute)
		mgr.mu.Lock()
		rec := mgr.slots[slot.SlotID]
		rec.ExpiresAt = &pastExp
		insp.exists[rec.PrimaryContainerID] = true
		insp.cpuByCtr[rec.PrimaryContainerID] = 5.0 // boundary: <= 5% is idle
		mgr.mu.Unlock()

		if _, err := mgr.RunFastCleanOnce(ctx); err != nil {
			t.Fatalf("RunFastCleanOnce: %v", err)
		}

		mgr.mu.Lock()
		got := *mgr.slots[slot.SlotID]
		mgr.mu.Unlock()
		if got.State != contracts.SlotStateParked || got.Reason != "ttl_expired" || got.ParkedAt == nil {
			t.Fatalf("expected parked/ttl_expired with ParkedAt!=nil at CPU=5.0%%, got state=%s reason=%q parkedAt=%v", got.State, got.Reason, got.ParkedAt)
		}
	})

	t.Run("nil_expires_at_never_parks", func(t *testing.T) {
		insp := &safetyFakeInspector{exists: map[string]bool{}, cpuByCtr: map[string]float64{}}
		gw := newSlidingActivityGateway()
		mgr, _ := newSlidingTestManager(t, 3600, 0, gw, nil, insp)

		slot, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Holder:     "owner",
			SessionID:  "s-nottl-clean",
			SlotClass:  contracts.SlotClassDedicated,
			InlineJSON: dedInlineJSON,
			TTLSec:     dedInt64Ptr(0),
		})
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		mgr.mu.Lock()
		rec := mgr.slots[slot.SlotID]
		insp.exists[rec.PrimaryContainerID] = true
		insp.cpuByCtr[rec.PrimaryContainerID] = 0.0
		mgr.mu.Unlock()

		if _, err := mgr.RunFastCleanOnce(ctx); err != nil {
			t.Fatalf("RunFastCleanOnce: %v", err)
		}

		mgr.mu.Lock()
		got := *mgr.slots[slot.SlotID]
		mgr.mu.Unlock()
		if got.State != contracts.SlotStateActive || got.ExpiresAt != nil {
			t.Fatalf("expected no-TTL dedicated slot to stay active with ExpiresAt=nil, got state=%s exp=%v", got.State, got.ExpiresAt)
		}
	})
}
