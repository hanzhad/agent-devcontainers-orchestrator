package scheduler

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func TestDedicatedMaxRAMBytes_DefaultAndExplicit(t *testing.T) {
	sDefault := New(Config{
		PoolLimitBytes: 1000,
		MemReader:      &mutableMemReader{},
	})
	if got := sDefault.DedicatedMaxRAMBytes(); got != 500 {
		t.Fatalf("default DedicatedMaxRAMBytes() = %d, want 500 (50%% of pool)", got)
	}

	sExplicit := New(Config{
		PoolLimitBytes:       1000,
		DedicatedMaxRAMBytes: 700,
		MemReader:            &mutableMemReader{},
	})
	if got := sExplicit.DedicatedMaxRAMBytes(); got != 700 {
		t.Fatalf("explicit DedicatedMaxRAMBytes() = %d, want 700", got)
	}
}

func TestReserveDedicated_ErrorCodes(t *testing.T) {
	s := New(Config{
		PoolLimitBytes:       1000,
		DedicatedMaxRAMBytes: 600,
		MemReader:            &mutableMemReader{},
	})

	// Negative peak -> ErrInvalidArgument
	if err := s.ReserveDedicated("ded-neg", -1); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT, got %v", err)
	}
	// Empty slotID -> ErrInvalidArgument
	if err := s.ReserveDedicated("", 100); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT for empty slotID, got %v", err)
	}

	// Single slot > PoolLimitBytes -> ERR_SLOT_EXCEEDS_POOL_RAM (non-retryable)
	err := s.ReserveDedicated("ded-huge", 1200)
	if !contracts.IsCode(err, contracts.ErrSlotExceedsPoolRAM) {
		t.Fatalf("expected ERR_SLOT_EXCEEDS_POOL_RAM, got %v", err)
	}
	if ee, ok := contracts.AsEngineError(err); !ok || ee.Retryable {
		t.Fatalf("expected non-retryable ERR_SLOT_EXCEEDS_POOL_RAM, got %+v", ee)
	}

	// Single slot > DedicatedMaxRAMBytes -> ERR_SLOT_EXCEEDS_POOL_RAM (non-retryable)
	err = s.ReserveDedicated("ded-over-cap", 700)
	if !contracts.IsCode(err, contracts.ErrSlotExceedsPoolRAM) {
		t.Fatalf("expected ERR_SLOT_EXCEEDS_POOL_RAM for > DedicatedMaxRAMBytes, got %v", err)
	}
	if ee, ok := contracts.AsEngineError(err); !ok || ee.Retryable {
		t.Fatalf("expected non-retryable ERR_SLOT_EXCEEDS_POOL_RAM, got %+v", ee)
	}

	// Reserve 400 ok
	if err := s.ReserveDedicated("ded-1", 400); err != nil {
		t.Fatalf("ReserveDedicated(ded-1, 400): %v", err)
	}
	if got := s.DedicatedReservedBytes(); got != 400 {
		t.Fatalf("DedicatedReservedBytes() = %d, want 400", got)
	}

	// Second dedicated slot 300 -> 400+300=700 > 600 cap -> ERR_QUOTA_EXCEEDED (retryable)
	err = s.ReserveDedicated("ded-2", 300)
	if !contracts.IsCode(err, contracts.ErrQuotaExceeded) {
		t.Fatalf("expected ERR_QUOTA_EXCEEDED for budget contention, got %v", err)
	}
	if ee, ok := contracts.AsEngineError(err); !ok || !ee.Retryable {
		t.Fatalf("expected retryable ERR_QUOTA_EXCEEDED, got %+v", ee)
	}

	// Updating existing slot ded-1 from 400 to 500 should NOT double-count
	if err := s.ReserveDedicated("ded-1", 500); err != nil {
		t.Fatalf("ReserveDedicated update ded-1->500: %v", err)
	}
	if got := s.DedicatedReservedBytes(); got != 500 {
		t.Fatalf("DedicatedReservedBytes() after update = %d, want 500", got)
	}

	// Contention against admittedStandard + dedicatedReserved > PoolLimitBytes
	relStd, err := s.AdmitExec(context.Background(), "std-1", 400)
	if err != nil {
		t.Fatalf("AdmitExec std-1: %v", err)
	}
	defer relStd()

	err = s.ReserveDedicated("ded-3", 100)
	if err != nil {
		t.Fatalf("ReserveDedicated ded-3 100 should fit (500+100+400=1000): %v", err)
	}
	// Replace ded-3 with 150 -> 500+150+400=1050 > 1000 -> ERR_QUOTA_EXCEEDED retryable
	err = s.ReserveDedicated("ded-3", 150)
	if !contracts.IsCode(err, contracts.ErrQuotaExceeded) {
		t.Fatalf("expected ERR_QUOTA_EXCEEDED for pool contention, got %v", err)
	}
	if ee, ok := contracts.AsEngineError(err); !ok || !ee.Retryable {
		t.Fatalf("expected retryable ERR_QUOTA_EXCEEDED, got %+v", ee)
	}
}

func TestAdmitExec_DualCheckAndNoDoubleCountForDedicated(t *testing.T) {
	mr := &mutableMemReader{}
	mr.used.Store(0)

	s := New(Config{
		PoolLimitBytes:       1000,
		DedicatedMaxRAMBytes: 600,
		PollInterval:         20 * time.Millisecond,
		MemReader:            mr,
	})

	if err := s.ReserveDedicated("ded-1", 500); err != nil {
		t.Fatalf("ReserveDedicated: %v", err)
	}

	// Dedicated slot exec with peak <= reserved is covered (no double-counting)
	relDed, err := s.AdmitExec(context.Background(), "ded-1", 500)
	if err != nil {
		t.Fatalf("AdmitExec ded-1: %v", err)
	}
	defer relDed()

	snap, _, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.DedicatedReservedBytes != 500 || snap.DedicatedMaxRAMBytes != 600 {
		t.Fatalf("unexpected dedicated telemetry: %+v", snap)
	}
	if snap.AdmittedPeakBytes != 500 {
		t.Fatalf("AdmittedPeakBytes = %d, want 500 (no double-count)", snap.AdmittedPeakBytes)
	}

	// Standard slot of 500 fits (500 + 500 == 1000)
	relStd, err := s.AdmitExec(context.Background(), "std-1", 500)
	if err != nil {
		t.Fatalf("AdmitExec std-1: %v", err)
	}
	relStd()

	// Standard slot of 600 cannot fit because dedicated reserves 500
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := s.AdmitExec(ctx, "std-big", 600); !contracts.IsCode(err, contracts.ErrTimeout) {
		t.Fatalf("expected ERR_TIMEOUT when dedicatedReserved + std > pool, got %v", err)
	}

	// Live used check: even with admittedStandard=0, if liveUsed=700, std-400 must wait
	mr.used.Store(700)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel2()
	if _, err := s.AdmitExec(ctx2, "std-live", 400); !contracts.IsCode(err, contracts.ErrTimeout) {
		t.Fatalf("expected ERR_TIMEOUT when liveUsed + std > pool, got %v", err)
	}
}

func TestAdmitExec_DedicatedPositiveDeltaChecked(t *testing.T) {
	s := New(Config{
		PoolLimitBytes:       1000,
		DedicatedMaxRAMBytes: 600,
		PollInterval:         20 * time.Millisecond,
		MemReader:            &mutableMemReader{},
	})
	if err := s.ReserveDedicated("ded-1", 400); err != nil {
		t.Fatalf("ReserveDedicated: %v", err)
	}
	relStd, err := s.AdmitExec(context.Background(), "std-1", 500)
	if err != nil {
		t.Fatalf("AdmitExec std-1: %v", err)
	}
	defer relStd()

	// Total reserved = 400 + 500 = 900. Dedicated exec requesting 600 has delta = +200 -> 900+200=1100 > 1000 -> waits/times out.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := s.AdmitExec(ctx, "ded-1", 600); !contracts.IsCode(err, contracts.ErrTimeout) {
		t.Fatalf("expected ERR_TIMEOUT for dedicated positive delta exceeding pool, got %v", err)
	}
}

func TestAdmitExec_DedicatedPositiveDeltaCountedAgainstPool(t *testing.T) {
	s := New(Config{
		PoolLimitBytes:       1000,
		DedicatedMaxRAMBytes: 1000,
		PollInterval:         20 * time.Millisecond,
		MemReader:            &mutableMemReader{},
	})
	if err := s.ReserveDedicated("ded-1", 400); err != nil {
		t.Fatalf("ReserveDedicated(ded-1, 400): %v", err)
	}

	relDed, err := s.AdmitExec(context.Background(), "ded-1", 600)
	if err != nil {
		t.Fatalf("AdmitExec(ded-1, 600): %v", err)
	}

	snap, _, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.AdmittedPeakBytes != 600 {
		t.Fatalf("Snapshot.AdmittedPeakBytes = %d, want 600 (400 dedicated + 200 positive delta)", snap.AdmittedPeakBytes)
	}

	// Standard exec of 500 must fail (600 + 500 = 1100 > 1000).
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := s.AdmitExec(ctx, "std-1", 500); !contracts.IsCode(err, contracts.ErrTimeout) {
		t.Fatalf("expected ERR_TIMEOUT for std-1(500) while ded-1 positive delta active, got %v", err)
	}

	// Reserving ded-2 for 500 must fail with ERR_QUOTA_EXCEEDED (400 + 500 + 200 = 1100 > 1000).
	if err := s.ReserveDedicated("ded-2", 500); !contracts.IsCode(err, contracts.ErrQuotaExceeded) {
		t.Fatalf("expected ERR_QUOTA_EXCEEDED for ded-2(500) while ded-1 positive delta active, got %v", err)
	}

	// Releasing ded-1 exec restores available capacity to 600.
	relDed()

	snap2, _, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot after release: %v", err)
	}
	if snap2.AdmittedPeakBytes != 400 {
		t.Fatalf("Snapshot.AdmittedPeakBytes after release = %d, want 400", snap2.AdmittedPeakBytes)
	}
	if err := s.ReserveDedicated("ded-2", 500); err != nil {
		t.Fatalf("ReserveDedicated(ded-2, 500) after ded-1 release: %v", err)
	}
}

func TestReserveDedicated_UpgradeReservationWithActivePositiveDeltaExec(t *testing.T) {
	s := New(Config{
		PoolLimitBytes:       1000,
		DedicatedMaxRAMBytes: 1000,
		PollInterval:         20 * time.Millisecond,
		MemReader:            &mutableMemReader{},
	})
	if err := s.ReserveDedicated("ded-1", 400); err != nil {
		t.Fatalf("ReserveDedicated(ded-1, 400): %v", err)
	}
	rel, err := s.AdmitExec(context.Background(), "ded-1", 600)
	if err != nil {
		t.Fatalf("AdmitExec(ded-1, 600): %v", err)
	}
	defer rel()

	// Upgrading ded-1 reservation from 400 -> 900 must evaluate active exec (600) against the NEW reservation (900),
	// so delta is 0 and total is 900 <= 1000 (not 900 + 200 = 1100).
	if err := s.ReserveDedicated("ded-1", 900); err != nil {
		t.Fatalf("ReserveDedicated(ded-1, 900) failed: %v", err)
	}
	snap, _, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.AdmittedPeakBytes != 900 {
		t.Fatalf("Snapshot.AdmittedPeakBytes = %d, want 900", snap.AdmittedPeakBytes)
	}
}

func TestReleaseAndReconcileDedicated_CallbacksAndWaiters(t *testing.T) {
	var callbacks atomic.Int32
	s := New(Config{
		PoolLimitBytes:       1000,
		DedicatedMaxRAMBytes: 800,
		PollInterval:         500 * time.Millisecond,
		MemReader:            &mutableMemReader{},
		OnCapacityChange: func() {
			callbacks.Add(1)
		},
	})
	if err := s.ReserveDedicated("ded-1", 600); err != nil {
		t.Fatalf("ReserveDedicated: %v", err)
	}

	admitted := make(chan struct{})
	go func() {
		rel, err := s.AdmitExec(context.Background(), "std-wait", 500)
		if err == nil {
			close(admitted)
			rel()
		}
	}()
	time.Sleep(30 * time.Millisecond)

	s.ReleaseDedicated("ded-1")
	select {
	case <-admitted:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("timed out waiting for AdmitExec after ReleaseDedicated")
	}
	if callbacks.Load() < 1 {
		t.Fatalf("expected OnCapacityChange callback >= 1, got %d", callbacks.Load())
	}

	// ReconcileDedicated replaces map and ignores non-positive entries
	s.ReconcileDedicated(map[string]int64{
		"ded-a": 300,
		"ded-b": 0,
		"ded-c": -50,
		"":      100,
	})
	if got := s.DedicatedReservedBytes(); got != 300 {
		t.Fatalf("DedicatedReservedBytes() after ReconcileDedicated = %d, want 300", got)
	}
}

type mutableMemReader struct {
	used atomic.Int64
}

func (m *mutableMemReader) ReadPoolUsedBytes(context.Context) (int64, error) {
	return m.used.Load(), nil
}