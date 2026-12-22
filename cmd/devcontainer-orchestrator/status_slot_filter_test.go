package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
)

type statusSlotTestLeaseStore struct {
	leases []contracts.LeaseRecord
}

func (s *statusSlotTestLeaseStore) ListLeases(_ context.Context) ([]contracts.LeaseRecord, error) {
	return append([]contracts.LeaseRecord(nil), s.leases...), nil
}

func (s *statusSlotTestLeaseStore) GetLease(_ context.Context, slotID string) (*contracts.LeaseRecord, error) {
	for i := range s.leases {
		if s.leases[i].SlotID == slotID {
			cp := s.leases[i]
			return &cp, nil
		}
	}
	return nil, contracts.NewError(contracts.ErrSlotNotFound, "slot not found")
}

func (s *statusSlotTestLeaseStore) IsPaused() bool            { return false }
func (s *statusSlotTestLeaseStore) SetPaused(bool) error      { return nil }
func (s *statusSlotTestLeaseStore) GetQuotas() map[string]int { return map[string]int{} }
func (s *statusSlotTestLeaseStore) SetQuota(string, *int) (map[string]int, error) {
	return map[string]int{}, nil
}
func (s *statusSlotTestLeaseStore) CleanersStatus() contracts.CleanersTelemetryV1 {
	return contracts.CleanersTelemetryV1{}
}

func TestMethodStatus_SlotIDFilter(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRootA := t.TempDir()
	projRootB := t.TempDir()

	labelsDir := filepath.Join(stateDir, "labels")
	if err := os.MkdirAll(labelsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, claim := range []map[string]string{
		{"project_key": "aaaa1111", "project_label": "alpha", "canonical_root": projRootA},
		{"project_key": "bbbb2222", "project_label": "beta", "canonical_root": projRootB},
	} {
		raw, err := json.Marshal(claim)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(labelsDir, claim["project_label"]+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	opSvc := operator.New(operator.Dependencies{
		StateDir: stateDir,
		Lease: &statusSlotTestLeaseStore{
			leases: []contracts.LeaseRecord{
				{
					SlotID:         "slot-target",
					ProjectKey:     "aaaa1111",
					ProjectLabel:   "alpha",
					RepoRoot:       projRootA,
					MainRepoName:   "alpha",
					State:          contracts.SlotStateActive,
					Holder:         "agent-a",
					CreatedAt:      now.Add(-60 * time.Second),
					LastActivityAt: now,
				},
				{
					SlotID:         "slot-sibling",
					ProjectKey:     "aaaa1111",
					ProjectLabel:   "alpha",
					RepoRoot:       projRootA,
					MainRepoName:   "alpha",
					State:          contracts.SlotStateParked,
					Holder:         "agent-b",
					CreatedAt:      now.Add(-45 * time.Second),
					LastActivityAt: now,
				},
				{
					SlotID:         "slot-other",
					ProjectKey:     "bbbb2222",
					ProjectLabel:   "beta",
					RepoRoot:       projRootB,
					MainRepoName:   "beta",
					State:          contracts.SlotStateActive,
					Holder:         "agent-c",
					CreatedAt:      now.Add(-30 * time.Second),
					LastActivityAt: now,
				},
			},
		},
		Now: func() time.Time { return now },
	})

	handlers := &DaemonHandlers{Operator: opSvc}

	callStatus := func(req contracts.StatusRequest) *contracts.PoolStatusV1 {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal StatusRequest: %v", err)
		}
		res, err := dispatchIPC(ctx, ctx, handlers, contracts.IPCRequest{
			Method:  contracts.MethodStatus,
			Payload: raw,
		})
		if err != nil {
			t.Fatalf("dispatchIPC(status, %+v) failed: %v", req, err)
		}
		pool, ok := res.(*contracts.PoolStatusV1)
		if !ok {
			t.Fatalf("expected *contracts.PoolStatusV1, got %T", res)
		}
		return pool
	}

	t.Run("matching slot_id returns only target slot and excludes unrelated projects", func(t *testing.T) {
		pool := callStatus(contracts.StatusRequest{SlotID: "slot-target"})
		if len(pool.Slots) != 1 || pool.Slots[0].SlotID != "slot-target" {
			t.Fatalf("expected only slot-target, got %+v", pool.Slots)
		}
		for _, p := range pool.Projects {
			if p.ProjectKey != "aaaa1111" {
				t.Fatalf("unexpected unrelated project %q in slot-filtered status: %+v", p.ProjectKey, pool.Projects)
			}
		}
	})

	t.Run("unknown slot_id returns empty slots slice", func(t *testing.T) {
		pool := callStatus(contracts.StatusRequest{SlotID: "slot-unknown"})
		if len(pool.Slots) != 0 {
			t.Fatalf("expected empty slots slice for unknown slot_id, got %+v", pool.Slots)
		}
		if len(pool.Projects) != 0 {
			t.Fatalf("expected no projects for unknown slot_id, got %+v", pool.Projects)
		}
	})

	t.Run("unscoped status request returns all slots and projects", func(t *testing.T) {
		pool := callStatus(contracts.StatusRequest{})
		if len(pool.Slots) != 3 || len(pool.Projects) != 2 {
			t.Fatalf("expected 3 slots and 2 projects, got %d slots / %d projects", len(pool.Slots), len(pool.Projects))
		}
	})

	t.Run("project-filtered status request returns matching project slots only", func(t *testing.T) {
		pool := callStatus(contracts.StatusRequest{Project: "bbbb2222"})
		if len(pool.Slots) != 1 || pool.Slots[0].SlotID != "slot-other" {
			t.Fatalf("expected only slot-other, got %+v", pool.Slots)
		}
		if len(pool.Projects) != 1 || pool.Projects[0].ProjectKey != "bbbb2222" {
			t.Fatalf("expected only project bbbb2222, got %+v", pool.Projects)
		}
	})
}
