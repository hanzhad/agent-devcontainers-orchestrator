package operator

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type mockLeaseStore struct {
	leases  []contracts.LeaseRecord
	paused  bool
	quotas  map[string]int
	cleaner contracts.CleanersTelemetryV1
}

func (m *mockLeaseStore) ListLeases(_ context.Context) ([]contracts.LeaseRecord, error) {
	return append([]contracts.LeaseRecord(nil), m.leases...), nil
}

func (m *mockLeaseStore) GetLease(_ context.Context, slotID string) (*contracts.LeaseRecord, error) {
	for i := range m.leases {
		if m.leases[i].SlotID == slotID {
			cp := m.leases[i]
			return &cp, nil
		}
	}
	return nil, contracts.NewError(contracts.ErrSlotNotFound, "slot not found")
}

func (m *mockLeaseStore) IsPaused() bool {
	return m.paused
}

func (m *mockLeaseStore) SetPaused(paused bool) error {
	m.paused = paused
	return nil
}

func (m *mockLeaseStore) GetQuotas() map[string]int {
	out := make(map[string]int, len(m.quotas))
	for k, v := range m.quotas {
		out[k] = v
	}
	return out
}

func (m *mockLeaseStore) SetQuota(holderPrefix string, maxSlots *int) (map[string]int, error) {
	if m.quotas == nil {
		m.quotas = map[string]int{}
	}
	if maxSlots == nil {
		delete(m.quotas, holderPrefix)
	} else {
		m.quotas[holderPrefix] = *maxSlots
	}
	return m.GetQuotas(), nil
}

func (m *mockLeaseStore) CleanersStatus() contracts.CleanersTelemetryV1 {
	return m.cleaner
}

type mockRAM struct{}

func (mockRAM) EnsurePoolCgroup(context.Context) error                       { return nil }
func (mockRAM) ValidateSlotPeak(int64) error                                 { return nil }
func (mockRAM) ValidateSlotCPU(float64) error                              { return nil }
func (mockRAM) PoolCPULimit() float64                                        { return 10 }
func (mockRAM) AdmitExec(context.Context, string, int64) (func(), error)     { return func() {}, nil }
func (mockRAM) Snapshot(context.Context) (contracts.RAMTelemetryV1, int, error) {
	return contracts.RAMTelemetryV1{
		PoolLimitBytes:    16 << 30,
		PoolUsedBytes:     4 << 30,
		MemoryHighBytes:   13 << 30,
		AdmittedPeakBytes: 2 << 30,
	}, 3, nil
}

type mockCache struct {
	asyncTriggered bool
	prunedNow      bool
}

func (m *mockCache) DiscoverCacheVolumes(context.Context, []*contracts.DevcontainerConfig) ([]string, error) {
	return nil, nil
}
func (m *mockCache) TriggerAsync(context.Context) { m.asyncTriggered = true }
func (m *mockCache) PruneNow(context.Context) (contracts.CachePruneResponseV1, error) {
	m.prunedNow = true
	return contracts.CachePruneResponseV1{
		Version:        contracts.OperatorAPIVersion,
		Triggered:      true,
		Completed:      true,
		ReclaimedBytes: 123456,
	}, nil
}
func (m *mockCache) Telemetry(context.Context) (contracts.CacheTelemetryV1, error) {
	return contracts.CacheTelemetryV1{
		VolumesBytes:       2 << 30,
		VolumesLimitBytes:  10 << 30,
		BuildKitBytes:      1 << 30,
		BuildKitLimitBytes: 20 << 30,
	}, nil
}

type mockAuth struct {
	unlocked        map[string]bool
	signingUnlocked map[string]bool
	cfg             *contracts.ProjectAuthConfig
}

func (m mockAuth) ResolveAuthConfig(_ context.Context, _ string, projectKey string) (*contracts.ProjectAuthConfig, error) {
	if m.cfg != nil {
		return m.cfg, nil
	}
	return &contracts.ProjectAuthConfig{
		GitUserName:   "Demo",
		GitUserEmail:  "demo@example.com",
		AuthMode:      contracts.AuthModeToken,
		SecretSource:  contracts.SecretSourceRAM,
		SecretKey:     projectKey,
		SigningSource: contracts.SigningSourceAuto,
	}, nil
}

func (m mockAuth) IsRAMUnlocked(kind contracts.SecretKind, key string) bool {
	if kind == contracts.SecretKindSigning {
		return m.signingUnlocked[key]
	}
	return m.unlocked[key]
}

type mockLogs struct{}

func (mockLogs) ContainerLogs(_ context.Context, containerID string, _ string, tail int) (string, error) {
	return "logs for " + containerID, nil
}

type mockContainerRAM struct{}

func (mockContainerRAM) ReadContainerMemoryBytes(_ context.Context, _ string, _ string) int64 {
	return 512 << 20
}

func TestOperatorService_PoolStatusAndControls(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := t.TempDir()

	// Seed a registered project label and agent.env
	labelsDir := filepath.Join(stateDir, "labels")
	if err := os.MkdirAll(labelsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claimBytes, _ := json.Marshal(labelClaimFile{
		ProjectKey:    "abcd1234",
		ProjectLabel:  "demo",
		CanonicalRoot: projRoot,
	})
	if err := os.WriteFile(filepath.Join(labelsDir, "demo.json"), claimBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	agentDir := filepath.Join(projRoot, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "agent.env"), []byte("GIT_USER_NAME=Demo\nGIT_USER_EMAIL=demo@example.com\nFORGE_AUTH=token\nFORGE_SECRET_SOURCE=ram\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
	leaseStore := &mockLeaseStore{
		quotas: map[string]int{"alice": 2},
		leases: []contracts.LeaseRecord{
			{
				SlotID:             "slot-1",
				ProjectKey:         "abcd1234",
				ProjectLabel:       "demo",
				RepoRoot:           projRoot,
				MainRepoName:       "demo",
				State:              contracts.SlotStateActive,
				Holder:             "alice/chat-1",
				SessionSHA256:      "deadbeef",
				CreatedAt:          now.Add(-120 * time.Second),
				LastActivityAt:     now.Add(-10 * time.Second),
				PrimaryContainerID: "ctr-1",
				GatewayContainerID: "gw-1",
				RAMPeakBytes:       2 << 30,
				RAMLimitBytes:      2 << 30,
				ForwardPorts:       map[string]string{"3000": "127.0.0.1:42103"},
				AllowedHosts:       []string{"api.example.com"},
				Repos: []contracts.RepoStatus{
					{Name: "demo", Path: "/workspaces/demo", Mode: contracts.RepoModeRW, Branch: "feat/x", Dirty: true},
				},
			},
			{
				SlotID:       "slot-removed",
				ProjectKey:   "abcd1234",
				ProjectLabel: "demo",
				State:        contracts.SlotStateRemoved,
			},
		},
	}
	cacheMock := &mockCache{}

	svc := New(Dependencies{
		StateDir:     stateDir,
		Lease:        leaseStore,
		RAM:          mockRAM{},
		Cache:        cacheMock,
		Auth:         mockAuth{unlocked: map[string]bool{"abcd1234": true}},
		Logs:         mockLogs{},
		ContainerRAM: mockContainerRAM{},
		Now:          func() time.Time { return now },
	})

	status, err := svc.PoolStatus(ctx, "")
	if err != nil {
		t.Fatalf("PoolStatus failed: %v", err)
	}
	if status.Version != contracts.OperatorAPIVersion {
		t.Fatalf("expected version v1, got %q", status.Version)
	}
	if status.IdleLimitSec != 7200 || status.EphemeralIdleLimitSec != 900 {
		t.Fatalf("unexpected idle limits: %d / %d", status.IdleLimitSec, status.EphemeralIdleLimitSec)
	}
	if status.PoolCPULimit != 10 {
		t.Fatalf("expected PoolCPULimit=10, got %v", status.PoolCPULimit)
	}
	if rawJSON, err := json.Marshal(status); err != nil || !json.Valid(rawJSON) {
		t.Fatalf("marshal status failed: %v", err)
	} else {
		var m map[string]any
		if err := json.Unmarshal(rawJSON, &m); err != nil || m["pool_cpu_limit"] != float64(10) {
			t.Fatalf("expected pool_cpu_limit=10 in JSON, got %v (err=%v)", m["pool_cpu_limit"], err)
		}
	}
	if status.ExecQueueDepth != 3 || status.RAM.PoolLimitBytes != 16<<30 {
		t.Fatalf("unexpected RAM telemetry: %+v depth=%d", status.RAM, status.ExecQueueDepth)
	}
	if len(status.Slots) != 1 || status.Slots[0].SlotID != "slot-1" {
		t.Fatalf("expected 1 non-removed slot, got %+v", status.Slots)
	}
	s0 := status.Slots[0]
	if s0.LeaseAgeSec != 120 || s0.Branch != "feat/x" || s0.RAMCurrentBytes != 512<<20 || s0.ForwardPorts["3000"] != "127.0.0.1:42103" {
		t.Fatalf("unexpected slot telemetry: %+v", s0)
	}
	if len(status.Projects) != 1 || !status.Projects[0].RAMUnlocked || status.Projects[0].AuthMode != contracts.AuthModeToken || status.Projects[0].SecretSource != contracts.SecretSourceRAM || status.Projects[0].SecretKey != "abcd1234" || status.Projects[0].SigningSource != contracts.SigningSourceAuto || status.Projects[0].ActiveSlots != 1 {
		t.Fatalf("unexpected project telemetry: %+v", status.Projects)
	}

	// Pause & Quota controls
	pausedStatus, err := svc.SetPaused(ctx, true)
	if err != nil || !pausedStatus.Paused {
		t.Fatalf("expected paused=true, got %+v err=%v", pausedStatus, err)
	}

	limit := 0
	qResp, err := svc.SetQuota(ctx, "alice/sub", &limit)
	if err != nil || qResp.HolderQuotas["alice/sub"] != 0 {
		t.Fatalf("unexpected quota set response: %+v err=%v", qResp, err)
	}
	qResp, err = svc.SetQuota(ctx, "alice/sub", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := qResp.HolderQuotas["alice/sub"]; exists {
		t.Fatal("expected quota deletion when maxSlots is nil")
	}

	// Logs
	logsResp, err := svc.Logs(ctx, contracts.OperatorLogsRequest{SlotID: "slot-1", Service: "gateway", Tail: 50})
	if err != nil || logsResp.Logs != "logs for gw-1" || logsResp.Version != "v1" {
		t.Fatalf("unexpected logs response: %+v err=%v", logsResp, err)
	}

	// Cache prune async and sync
	pAsync, err := svc.PruneCaches(ctx, false)
	if err != nil || !pAsync.Triggered || pAsync.Completed || !cacheMock.asyncTriggered {
		t.Fatalf("unexpected async prune response: %+v err=%v", pAsync, err)
	}
	pSync, err := svc.PruneCaches(ctx, true)
	if err != nil || !pSync.Completed || pSync.ReclaimedBytes != 123456 || !cacheMock.prunedNow {
		t.Fatalf("unexpected sync prune response: %+v err=%v", pSync, err)
	}
}