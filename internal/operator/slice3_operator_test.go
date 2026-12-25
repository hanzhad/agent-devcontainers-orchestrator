package operator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type slice3MockRAM struct{}

func (slice3MockRAM) EnsurePoolCgroup(context.Context) error                   { return nil }
func (slice3MockRAM) ValidateSlotPeak(int64) error                             { return nil }
func (slice3MockRAM) ValidateSlotCPU(float64) error                            { return nil }
func (slice3MockRAM) PoolCPULimit() float64                                    { return 8 }
func (slice3MockRAM) AdmitExec(context.Context, string, int64) (func(), error) { return func() {}, nil }
func (slice3MockRAM) ReserveDedicated(string, int64) error                     { return nil }
func (slice3MockRAM) ReleaseDedicated(string)                                  {}
func (slice3MockRAM) ReconcileDedicated(map[string]int64)                      {}
func (slice3MockRAM) DedicatedReservedBytes() int64                            { return 3 << 30 }
func (slice3MockRAM) DedicatedMaxRAMBytes() int64                              { return 8 << 30 }
func (slice3MockRAM) Snapshot(context.Context) (contracts.RAMTelemetryV1, int, error) {
	return contracts.RAMTelemetryV1{
		PoolLimitBytes:         16 << 30,
		PoolUsedBytes:          5 << 30,
		MemoryHighBytes:        13 << 30,
		AdmittedPeakBytes:      4 << 30,
		DedicatedReservedBytes: 3 << 30,
		DedicatedMaxRAMBytes:   8 << 30,
	}, 1, nil
}

func TestPoolStatus_Slice3DedicatedAndParkedTelemetry(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	parkedAt := now.Add(-10 * time.Minute)
	expiresAt := now.Add(24 * time.Hour)

	leases := []contracts.LeaseRecord{
		{
			SlotID:    "ded-active",
			State:     contracts.SlotStateActive,
			SlotClass: contracts.SlotClassDedicated,
			CreatedAt: now.Add(-time.Hour),
			ExpiresAt: &expiresAt,
		},
		{
			SlotID:    "ded-releasing",
			State:     contracts.SlotStateReleasing,
			SlotClass: contracts.SlotClassDedicated,
			CreatedAt: now.Add(-time.Hour),
		},
		{
			SlotID:    "ded-parked",
			State:     contracts.SlotStateParked,
			SlotClass: contracts.SlotClassDedicated,
			CreatedAt: now.Add(-2 * time.Hour),
			ParkedAt:  &parkedAt,
		},
		{
			SlotID:    "std-parked",
			State:     contracts.SlotStateParked,
			SlotClass: contracts.SlotClassStandard,
			CreatedAt: now.Add(-3 * time.Hour),
			ParkedAt:  &parkedAt,
		},
	}

	svc := New(Dependencies{
		Lease:                   &mockLeaseStore{leases: leases},
		RAM:                     slice3MockRAM{},
		StandardParkedMaxAgeSec: 259200,
		MaxParkedSlots:          16,
		DedicatedMaxActive:      2,
		DedicatedMaxTotal:       4,
		DedicatedDefaultTTLSec:  86400,
		DedicatedMaxTTLSec:      259200,
		Now:                     func() time.Time { return now },
	})

	status, err := svc.PoolStatus(context.Background(), "")
	if err != nil {
		t.Fatalf("PoolStatus: %v", err)
	}
	if status.StandardParkedMaxAgeSec != 259200 || status.MaxParkedSlots != 16 {
		t.Fatalf("parked limits mismatch: age=%d max=%d", status.StandardParkedMaxAgeSec, status.MaxParkedSlots)
	}
	if status.RAM.DedicatedReservedBytes != 3<<30 || status.RAM.DedicatedMaxRAMBytes != 8<<30 {
		t.Fatalf("RAM dedicated fields mismatch: %+v", status.RAM)
	}
	if status.Dedicated == nil {
		t.Fatal("expected Dedicated telemetry to be populated")
	}
	if status.Dedicated.ActiveCount != 2 || status.Dedicated.TotalCount != 3 {
		t.Fatalf("Dedicated counts = (active=%d, total=%d), want (2, 3) (releasing counts as active+total)",
			status.Dedicated.ActiveCount, status.Dedicated.TotalCount)
	}
	if status.Dedicated.MaxActive != 2 || status.Dedicated.MaxTotal != 4 ||
		status.Dedicated.ReservedRAMBytes != 3<<30 || status.Dedicated.MaxRAMBytes != 8<<30 ||
		status.Dedicated.DefaultTTLSec != 86400 || status.Dedicated.MaxTTLSec != 259200 {
		t.Fatalf("Dedicated telemetry mismatch: %+v", status.Dedicated)
	}

	byID := make(map[string]contracts.SlotTelemetryV1)
	for _, s := range status.Slots {
		byID[s.SlotID] = s
	}
	if byID["ded-active"].SlotClass != contracts.SlotClassDedicated || byID["ded-active"].ExpiresAt == nil || !byID["ded-active"].ExpiresAt.Equal(expiresAt) {
		t.Fatalf("ded-active slot telemetry mismatch: %+v", byID["ded-active"])
	}
	if byID["ded-parked"].ParkedAt == nil || !byID["ded-parked"].ParkedAt.Equal(parkedAt) {
		t.Fatalf("ded-parked ParkedAt mismatch: %+v", byID["ded-parked"])
	}
	if byID["std-parked"].SlotClass != contracts.SlotClassStandard {
		t.Fatalf("std-parked SlotClass = %q, want standard", byID["std-parked"].SlotClass)
	}
}

func TestPoolStatusFiltered_DedicatedCountsArePoolWide(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	leases := []contracts.LeaseRecord{
		{SlotID: "ded-1", State: contracts.SlotStateActive, SlotClass: contracts.SlotClassDedicated, CreatedAt: now},
		{SlotID: "ded-2", State: contracts.SlotStateActive, SlotClass: contracts.SlotClassDedicated, CreatedAt: now},
		{SlotID: "std-1", State: contracts.SlotStateActive, SlotClass: contracts.SlotClassStandard, CreatedAt: now},
	}
	svc := New(Dependencies{
		Lease:              &mockLeaseStore{leases: leases},
		RAM:                slice3MockRAM{},
		DedicatedMaxActive: 2,
		DedicatedMaxTotal:  4,
		Now:                func() time.Time { return now },
	})
	status, err := svc.PoolStatusFiltered(context.Background(), contracts.StatusRequest{SlotID: "std-1"})
	if err != nil {
		t.Fatalf("PoolStatusFiltered(std-1): %v", err)
	}
	if len(status.Slots) != 1 || status.Slots[0].SlotID != "std-1" {
		t.Fatalf("expected only std-1 in filtered Slots, got %+v", status.Slots)
	}
	if status.Dedicated == nil {
		t.Fatal("expected Dedicated telemetry")
	}
	if status.Dedicated.ActiveCount != 2 || status.Dedicated.TotalCount != 2 {
		t.Fatalf("Dedicated counts = (active=%d, total=%d), want pool-wide (2, 2)",
			status.Dedicated.ActiveCount, status.Dedicated.TotalCount)
	}
}

type failingListLeaseStore struct {
	*mockLeaseStore
	listErr error
}

func (f *failingListLeaseStore) ListLeases(context.Context) ([]contracts.LeaseRecord, error) {
	return nil, f.listErr
}

func TestPoolStatusFiltered_PropagatesListLeasesError(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	wantErr := errors.New("list leases failed")
	store := &failingListLeaseStore{
		mockLeaseStore: &mockLeaseStore{
			leases: []contracts.LeaseRecord{
				{SlotID: "std-1", State: contracts.SlotStateActive, SlotClass: contracts.SlotClassStandard, CreatedAt: now},
			},
		},
		listErr: wantErr,
	}
	svc := New(Dependencies{
		Lease: store,
		RAM:   slice3MockRAM{},
		Now:   func() time.Time { return now },
	})
	_, err := svc.PoolStatusFiltered(context.Background(), contracts.StatusRequest{SlotID: "std-1"})
	if !errors.Is(err, wantErr) {
		t.Fatalf("expected error %v, got %v", wantErr, err)
	}
}