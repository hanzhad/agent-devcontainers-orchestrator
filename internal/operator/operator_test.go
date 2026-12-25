package operator

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/auth"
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

func (mockRAM) EnsurePoolCgroup(context.Context) error                   { return nil }
func (mockRAM) ValidateSlotPeak(int64) error                             { return nil }
func (mockRAM) ValidateSlotCPU(float64) error                            { return nil }
func (mockRAM) PoolCPULimit() float64                                    { return 10 }
func (mockRAM) AdmitExec(context.Context, string, int64) (func(), error) { return func() {}, nil }
func (mockRAM) ReserveDedicated(string, int64) error { return nil }
func (mockRAM) ReleaseDedicated(string)              {}
func (mockRAM) ReconcileDedicated(map[string]int64)  {}
func (mockRAM) DedicatedReservedBytes() int64        { return 0 }
func (mockRAM) DedicatedMaxRAMBytes() int64          { return 0 }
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

	now := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
	slotProfile := &contracts.ProjectProfile{
		Version:       1,
		Auth:          contracts.AuthModeToken,
		GitUserName:   "Demo Agent",
		GitUserEmail:  "1+demo@users.noreply.github.com",
		SecretSource:  contracts.SecretSourceRAM,
		SecretKey:     "demo-forge-key",
		SigningSource: contracts.SigningSourceRAM,
		SigningKey:    "demo-sign-key",
	}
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
				Profile:            slotProfile,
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
	authMgr := auth.New(auth.Config{StateDir: stateDir})
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "demo-forge-key", "ghp_demoSecretToken1234"); err != nil {
		t.Fatal(err)
	}

	svc := New(Dependencies{
		StateDir:     stateDir,
		Lease:        leaseStore,
		RAM:          mockRAM{},
		Cache:        cacheMock,
		Auth:         authMgr,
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
	if len(status.Projects) != 1 {
		t.Fatalf("expected 1 project, got %+v", status.Projects)
	}
	p0 := status.Projects[0]
	if p0.AuthMode != contracts.AuthModeToken || p0.SecretSource != contracts.SecretSourceRAM || p0.SecretKey != "demo-forge-key" || !p0.RAMUnlocked ||
		p0.SigningSource != contracts.SigningSourceRAM || p0.SigningKey != "demo-sign-key" || p0.SigningUnlocked || p0.ActiveSlots != 1 {
		t.Fatalf("unexpected project telemetry (forge unlocked, signing locked): %+v", p0)
	}

	// Unlock signing key -> SigningUnlocked becomes true.
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindSigning, "demo-sign-key", "ssh-private-key-material"); err != nil {
		t.Fatal(err)
	}
	status2, err := svc.PoolStatus(ctx, "abcd1234")
	if err != nil || len(status2.Projects) != 1 || !status2.Projects[0].SigningUnlocked {
		t.Fatalf("expected SigningUnlocked=true after unlock, got %+v err=%v", status2, err)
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

func TestOperatorService_PoolStatusProfileAuthAndNewLeaseFields(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRoot := t.TempDir()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	differs := true

	leaseStore := &mockLeaseStore{
		leases: []contracts.LeaseRecord{
			{
				SlotID:             "slot-app-ram",
				ProjectKey:         "1111aaaa",
				ProjectLabel:       "app-ram-repo",
				RepoRoot:           projRoot,
				MainRepoName:       "app-ram-repo",
				State:              contracts.SlotStateParked,
				Holder:             "agent-1",
				CreatedAt:          now.Add(-30 * time.Second),
				LastActivityAt:     now,
				DevcontainerSource: "local",
				DevcontainerSHA256: "sha256-local",
				DiffersFromRemote:  &differs,
				Profile: &contracts.ProjectProfile{
					Version:      1,
					Auth:         contracts.AuthModeApp,
					AppID:        "123456",
					GitUserName:  "demo-bot[bot]",
					GitUserEmail: "42+demo-bot[bot]@users.noreply.github.com",
					SecretSource: contracts.SecretSourceRAM,
					SecretKey:    "app-ram-key",
				},
				Repos: []contracts.RepoStatus{
					{Name: "app-ram-repo", Path: "/workspaces/app-ram-repo", Mode: contracts.RepoModeRW, Branch: "main", RemoteURL: "https://github.com/acme/app-ram-repo.git"},
				},
			},
			{
				SlotID:             "slot-inline",
				ProjectKey:         "2222bbbb",
				ProjectLabel:       "inline-2222bbbb",
				RepoRoot:           "",
				MainRepoName:       "workspace",
				State:              contracts.SlotStateParked,
				Holder:             "agent-2",
				Ephemeral:          true,
				InlineConfig:       true,
				DevcontainerSource: "inline",
				DevcontainerSHA256: "sha256-inline",
				CreatedAt:          now.Add(-15 * time.Second),
				LastActivityAt:     now,
			},
			{
				SlotID:         "slot-app-file",
				ProjectKey:     "3333cccc",
				ProjectLabel:   "file-mode-repo",
				RepoRoot:       "",
				MainRepoName:   "file-mode-repo",
				State:          contracts.SlotStateActive,
				Holder:         "agent-3",
				CreatedAt:      now.Add(-10 * time.Second),
				LastActivityAt: now,
				Profile: &contracts.ProjectProfile{
					Version:      1,
					Auth:         contracts.AuthModeApp,
					AppID:        "654321",
					GitUserName:  "file-bot[bot]",
					GitUserEmail: "88+file-bot[bot]@users.noreply.github.com",
					SecretSource: contracts.SecretSourceFile,
					SecretFile:   "secrets/app.pem",
				},
				Repos: []contracts.RepoStatus{
					{Name: "file-mode-repo", Path: "/workspaces/file-mode-repo", Mode: contracts.RepoModeRW, Branch: "main", RemoteURL: "https://github.com/acme/file-mode-repo.git"},
				},
			},
		},
	}

	authMgr := auth.New(auth.Config{StateDir: stateDir})
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "app-ram-key", "rsa-pem"); err != nil {
		t.Fatal(err)
	}
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "3333cccc", "unrelated-key"); err != nil {
		t.Fatal(err)
	}

	svc := New(Dependencies{
		StateDir: stateDir,
		Lease:    leaseStore,
		Auth:     authMgr,
		Now:      func() time.Time { return now },
	})

	status, err := svc.PoolStatus(ctx, " ")
	if err != nil {
		t.Fatalf("PoolStatus failed: %v", err)
	}
	if len(status.Slots) != 3 || len(status.Projects) != 3 {
		t.Fatalf("expected 3 slots and 3 projects, got %d / %d", len(status.Slots), len(status.Projects))
	}

	rawOut, _ := json.Marshal(status)
	if strings.Contains(string(rawOut), "secrets/app.pem") {
		t.Fatalf("PoolStatus leaked SecretFile path in JSON: %s", string(rawOut))
	}

	byKey := make(map[string]contracts.ProjectTelemetryV1, len(status.Projects))
	for _, p := range status.Projects {
		byKey[p.ProjectKey] = p
	}
	appRAM := byKey["1111aaaa"]
	if appRAM.AuthMode != contracts.AuthModeApp || appRAM.SecretSource != contracts.SecretSourceRAM || appRAM.SecretKey != "app-ram-key" || !appRAM.RAMUnlocked || appRAM.SigningSource != "" || appRAM.SigningKey != "" || appRAM.SigningUnlocked {
		t.Fatalf("unexpected app RAM telemetry: %+v", appRAM)
	}
	appFile := byKey["3333cccc"]
	if appFile.AuthMode != contracts.AuthModeApp || appFile.SecretSource != contracts.SecretSourceFile || appFile.SecretKey != "" || appFile.RAMUnlocked || appFile.SigningUnlocked {
		t.Fatalf("unexpected app file telemetry: %+v", appFile)
	}
	inl := byKey["2222bbbb"]
	if inl.ParkedSlots != 1 || inl.AuthMode != "" || inl.RAMUnlocked {
		t.Fatalf("unexpected inline project telemetry: %+v", inl)
	}

	// Explicit StatusRequest.Profile via WithProfileAuth overrides stale parked lease profile for matching projectFilter.
	overrideProf := &contracts.ProjectProfile{
		Version:       1,
		Auth:          contracts.AuthModeToken,
		GitUserName:   "Switched User",
		GitUserEmail:  "9+switched@users.noreply.github.com",
		SecretSource:  contracts.SecretSourceRAM,
		SecretKey:     "new-pat-key",
		SigningSource: contracts.SigningSourceFile,
		SigningFile:   "secrets/id_ed25519",
	}
	filtered, err := svc.PoolStatus(contracts.WithProfileAuth(ctx, overrideProf, nil), "1111aaaa")
	if err != nil || len(filtered.Projects) != 1 {
		t.Fatalf("filtered PoolStatus with profile override failed: %+v err=%v", filtered, err)
	}
	fp := filtered.Projects[0]
	if fp.AuthMode != contracts.AuthModeToken || fp.SecretKey != "new-pat-key" || fp.RAMUnlocked || fp.SigningSource != contracts.SigningSourceFile || fp.SigningKey != "" || fp.SigningUnlocked {
		t.Fatalf("expected WithProfileAuth override on filtered project, got %+v", fp)
	}
}

func TestStdioProxyClient_ValidationAndCommandConstruction(t *testing.T) {
	validContainers := []string{"ado-daemon", "a", "ctr_1.test", "Container01"}
	for _, name := range validContainers {
		if err := ValidateContainerName(name); err != nil {
			t.Fatalf("expected container %q to be valid, got %v", name, err)
		}
	}
	invalidContainers := []string{"", "-bad", ".hidden", "a b", "a;rm -rf /", "a$(id)", "a/b", "ctr\n", "ctr\x00"}
	for _, name := range invalidContainers {
		if err := ValidateContainerName(name); err == nil || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for invalid container %q, got %v", name, err)
		}
	}

	// TransportDocker without socket
	cDocker, err := NewStdioProxyClient(StdioProxyConfig{
		Transport: TransportDocker,
		Container: "ado-daemon",
	})
	if err != nil {
		t.Fatalf("NewStdioProxyClient docker failed: %v", err)
	}
	bin, args, err := cDocker.BuildArgs()
	if err != nil {
		t.Fatalf("BuildArgs docker failed: %v", err)
	}
	wantDocker := []string{"exec", "-i", "ado-daemon", "devcontainer-orchestrator", "ipc"}
	if bin != "docker" || !reflect.DeepEqual(args, wantDocker) {
		t.Fatalf("docker cmd mismatch: got (%q, %v), want (%q, %v)", bin, args, "docker", wantDocker)
	}

	// TransportDocker with socket
	cDockerSock, err := NewStdioProxyClient(StdioProxyConfig{
		Transport:  TransportDocker,
		Container:  "ado-daemon",
		SocketPath: "/tmp/custom.sock",
	})
	if err != nil {
		t.Fatalf("NewStdioProxyClient docker+sock failed: %v", err)
	}
	bin, args, err = cDockerSock.BuildArgs()
	if err != nil {
		t.Fatalf("BuildArgs docker+sock failed: %v", err)
	}
	wantDockerSock := []string{"exec", "-i", "ado-daemon", "devcontainer-orchestrator", "ipc", "--socket", "/tmp/custom.sock"}
	if bin != "docker" || !reflect.DeepEqual(args, wantDockerSock) {
		t.Fatalf("docker+sock cmd mismatch: got (%q, %v), want (%q, %v)", bin, args, "docker", wantDockerSock)
	}

	// TransportWSL
	cWSL, err := NewStdioProxyClient(StdioProxyConfig{
		Transport:  TransportWSL,
		Container:  "ado-daemon",
		SocketPath: "/run/ado/orch.sock",
	})
	if err != nil {
		t.Fatalf("NewStdioProxyClient wsl failed: %v", err)
	}
	bin, args, err = cWSL.BuildArgs()
	if err != nil {
		t.Fatalf("BuildArgs wsl failed: %v", err)
	}
	wantWSL := []string{"-e", "docker", "exec", "-i", "ado-daemon", "devcontainer-orchestrator", "ipc", "--socket", "/run/ado/orch.sock"}
	if bin != "wsl.exe" || !reflect.DeepEqual(args, wantWSL) {
		t.Fatalf("wsl cmd mismatch: got (%q, %v), want (%q, %v)", bin, args, "wsl.exe", wantWSL)
	}

	// TransportSSH with options and special-character socket path
	cSSH, err := NewStdioProxyClient(StdioProxyConfig{
		Transport:  TransportSSH,
		Container:  "ado-daemon",
		SSHTarget:  "alice@devbox.internal",
		SSHOpts:    []string{"-p", "2222", "-i", "/home/alice/.ssh/id_ed25519"},
		SocketPath: "/tmp/my sock/a'b;id.sock",
	})
	if err != nil {
		t.Fatalf("NewStdioProxyClient ssh failed: %v", err)
	}
	bin, args, err = cSSH.BuildArgs()
	if err != nil {
		t.Fatalf("BuildArgs ssh failed: %v", err)
	}
	wantRemoteCmd := `docker exec -i ado-daemon devcontainer-orchestrator ipc --socket '/tmp/my sock/a'\''b;id.sock'`
	wantSSH := []string{"-T", "-p", "2222", "-i", "/home/alice/.ssh/id_ed25519", "alice@devbox.internal", wantRemoteCmd}
	if bin != "ssh" || !reflect.DeepEqual(args, wantSSH) {
		t.Fatalf("ssh cmd mismatch:\n got: (%q, %#v)\nwant: (%q, %#v)", bin, args, "ssh", wantSSH)
	}

	// Invalid SSH targets / options / transport / socket
	invalidConfigs := []StdioProxyConfig{
		{Transport: TransportSSH, Container: "ado-daemon", SSHTarget: ""},
		{Transport: TransportSSH, Container: "ado-daemon", SSHTarget: "-oProxyCommand=evil"},
		{Transport: TransportSSH, Container: "ado-daemon", SSHTarget: "user@host extra"},
		{Transport: TransportSSH, Container: "ado-daemon", SSHTarget: "host\nid"},
		{Transport: TransportSSH, Container: "ado-daemon", SSHTarget: "host", SSHOpts: []string{"-o\nFoo=bar"}},
		{Transport: TransportDocker, Container: "ado-daemon", SocketPath: "/tmp/a\nb.sock"},
		{Transport: TransportMode("grpc"), Container: "ado-daemon"},
	}
	for i, cfg := range invalidConfigs {
		if _, err := NewStdioProxyClient(cfg); err == nil || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("case %d (%+v): expected ErrInvalidArgument, got %v", i, cfg, err)
		}
	}
}

func TestShellQuote(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "''"},
		{"docker", "docker"},
		{"/run/devcontainer-orchestrator/orchestrator.sock", "/run/devcontainer-orchestrator/orchestrator.sock"},
		{"/tmp/my dir/sock", "'/tmp/my dir/sock'"},
		{"a'b;rm -rf /", `'a'\''b;rm -rf /'`},
		{"$(whoami)", `'$(whoami)'`},
	}
	for _, tc := range cases {
		if got := ShellQuote(tc.in); got != tc.want {
			t.Fatalf("ShellQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	if _, err := exec.LookPath("sh"); err == nil {
		orig := []string{"echo-arg", "", "/tmp/my dir/a'b;id", "$(uname)", "`id`"}
		quoted := make([]string, len(orig))
		for i, s := range orig {
			quoted[i] = ShellQuote(s)
		}
		cmd := exec.Command("sh", "-c", "printf '%s\\0' "+strings.Join(quoted, " "))
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("sh execution failed: %v", err)
		}
		parts := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
		if !reflect.DeepEqual(parts, orig) {
			t.Fatalf("sh roundtrip mismatch: got %#v, want %#v", parts, orig)
		}
	}
}

func TestStdioProxyClient_UnixTransportDelegation(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "test.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadBytes('\n')
				if err != nil {
					return
				}
				var req contracts.IPCRequest
				_ = json.Unmarshal(line, &req)
				var resp contracts.IPCResponse
				if req.Method == contracts.MethodExec {
					p, _ := json.Marshal(contracts.ExecResponse{
						SlotID:   "slot-1",
						ExitCode: 0,
						Stdout:   "unix-out\n",
						Stderr:   "unix-err\n",
					})
					resp = contracts.IPCResponse{OK: true, RequestID: req.RequestID, Payload: p}
				} else {
					p, _ := json.Marshal(contracts.DoctorResponse{OK: true})
					resp = contracts.IPCResponse{OK: true, RequestID: req.RequestID, Payload: p}
				}
				b, _ := json.Marshal(resp)
				_, _ = c.Write(append(b, '\n'))
			}(conn)
		}
	}()

	client, err := NewStdioProxyClient(StdioProxyConfig{
		Transport:  TransportUnix,
		SocketPath: sockPath,
	})
	if err != nil {
		t.Fatalf("NewStdioProxyClient unix failed: %v", err)
	}

	var docResp contracts.DoctorResponse
	if err := client.Call(context.Background(), contracts.MethodDoctor, contracts.DoctorRequest{}, &docResp); err != nil {
		t.Fatalf("unix Call failed: %v", err)
	}
	if !docResp.OK {
		t.Fatalf("expected OK=true, got %+v", docResp)
	}

	var outBuf, errBuf bytes.Buffer
	if err := client.CallStream(context.Background(), contracts.MethodExec, contracts.ExecRequest{SlotID: "slot-1"}, &outBuf, &errBuf); err != nil {
		t.Fatalf("unix CallStream failed: %v", err)
	}
	if outBuf.String() != "unix-out\n" || errBuf.String() != "unix-err\n" {
		t.Fatalf("unexpected CallStream outputs: stdout=%q stderr=%q", outBuf.String(), errBuf.String())
	}
}

func TestStdioProxyClient_CallAndCallStreamViaHelperShim(t *testing.T) {
	helperCmd := func(mode string, marker string) func(context.Context, StdioProxyConfig) (*exec.Cmd, error) {
		return func(ctx context.Context, cfg StdioProxyConfig) (*exec.Cmd, error) {
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestBridgeHelperProcess", "--", mode, string(cfg.Transport), cfg.Container, cfg.SocketPath, marker)
			cmd.Env = append(os.Environ(), "GO_WANT_BRIDGE_HELPER=1")
			return cmd, nil
		}
	}

	// 1. Successful Call across docker, wsl, ssh
	for _, tr := range []TransportMode{TransportDocker, TransportWSL, TransportSSH} {
		cfg := StdioProxyConfig{
			Transport:      tr,
			Container:      "ado-daemon",
			SSHTarget:      "dev@remote",
			SocketPath:     "/run/ado/test.sock",
			CommandBuilder: helperCmd("ok", ""),
		}
		client, err := NewStdioProxyClient(cfg)
		if err != nil {
			t.Fatalf("%s NewStdioProxyClient failed: %v", tr, err)
		}
		var out contracts.DoctorResponse
		if err := client.Call(context.Background(), contracts.MethodDoctor, contracts.DoctorRequest{Project: "demo"}, &out); err != nil {
			t.Fatalf("%s Call failed: %v", tr, err)
		}
		if !out.OK || len(out.Checks) != 1 || out.Checks[0].Name != string(tr) {
			t.Fatalf("%s unexpected DoctorResponse: %+v", tr, out)
		}
	}

	// 2. Structured EngineError preservation
	errClient, err := NewStdioProxyClient(StdioProxyConfig{
		Transport:      TransportDocker,
		Container:      "ado-daemon",
		CommandBuilder: helperCmd("ram_locked", ""),
	})
	if err != nil {
		t.Fatal(err)
	}
	err = errClient.Call(context.Background(), contracts.MethodAcquire, contracts.AcquireRequest{Holder: "h"}, nil)
	if !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ErrRAMLocked, got %v", err)
	}
	if ee, ok := contracts.AsEngineError(err); !ok || ee.Key != "hanzhad-agent" || ee.Hint == "" {
		t.Fatalf("expected key and hint on ErrRAMLocked, got %+v", ee)
	}

	// 3. Large payload (> 64KB)
	largeClient, err := NewStdioProxyClient(StdioProxyConfig{
		Transport:      TransportSSH,
		Container:      "ado-daemon",
		SSHTarget:      "dev@remote",
		CommandBuilder: helperCmd("large", ""),
	})
	if err != nil {
		t.Fatal(err)
	}
	var fsResp contracts.SlotFSResponse
	if err := largeClient.Call(context.Background(), contracts.MethodFS, contracts.SlotFSRequest{Op: contracts.FSOpRead, SlotID: "s1", Path: "big.txt"}, &fsResp); err != nil {
		t.Fatalf("large Call failed: %v", err)
	}
	if len(fsResp.Content) != 256*1024 {
		t.Fatalf("expected 256KB payload, got %d bytes", len(fsResp.Content))
	}

	// 4. CallStream over proxy transport
	streamClient, err := NewStdioProxyClient(StdioProxyConfig{
		Transport:      TransportWSL,
		Container:      "ado-daemon",
		CommandBuilder: helperCmd("exec", ""),
	})
	if err != nil {
		t.Fatal(err)
	}
	var outBuf, errBuf bytes.Buffer
	if err := streamClient.CallStream(context.Background(), contracts.MethodExec, contracts.ExecRequest{SlotID: "slot-9"}, &outBuf, &errBuf); err != nil {
		t.Fatalf("CallStream failed: %v", err)
	}
	if outBuf.String() != "proxy-stdout\n" || errBuf.String() != "proxy-stderr\n" {
		t.Fatalf("unexpected CallStream output: out=%q err=%q", outBuf.String(), errBuf.String())
	}
}

func TestStdioProxyClient_ExecutableShimScripts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell shim script test runs on Unix/Linux")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}

	tmpDir := t.TempDir()
	argsFile := filepath.Join(tmpDir, "captured.args")
	shimPath := filepath.Join(tmpDir, "shim.sh")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %s
read -r _line
printf '{"ok":true,"request_id":"req-1","payload":{"ok":true,"checks":[{"name":"shim","status":"ok","message":"ok"}]}}\n'
`, ShellQuote(argsFile))
	if err := os.WriteFile(shimPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		cfg      StdioProxyConfig
		wantArgs []string
	}{
		{
			name: "docker",
			cfg: StdioProxyConfig{
				Transport:  TransportDocker,
				Container:  "ado-ctr",
				SocketPath: "/run/ado.sock",
				DockerBin:  shimPath,
			},
			wantArgs: []string{"exec", "-i", "ado-ctr", "devcontainer-orchestrator", "ipc", "--socket", "/run/ado.sock"},
		},
		{
			name: "wsl",
			cfg: StdioProxyConfig{
				Transport: TransportWSL,
				Container: "ado-ctr",
				WSLBin:    shimPath,
			},
			wantArgs: []string{"-e", "docker", "exec", "-i", "ado-ctr", "devcontainer-orchestrator", "ipc"},
		},
		{
			name: "ssh",
			cfg: StdioProxyConfig{
				Transport:  TransportSSH,
				Container:  "ado-ctr",
				SSHTarget:  "alice@host",
				SSHOpts:    []string{"-p", "2222"},
				SocketPath: "/tmp/my sock/ado.sock",
				SSHBin:     shimPath,
			},
			wantArgs: []string{"-T", "-p", "2222", "alice@host", "docker exec -i ado-ctr devcontainer-orchestrator ipc --socket '/tmp/my sock/ado.sock'"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(argsFile)
			client, err := NewStdioProxyClient(tc.cfg)
			if err != nil {
				t.Fatalf("NewStdioProxyClient failed: %v", err)
			}
			var resp contracts.DoctorResponse
			if err := client.Call(context.Background(), contracts.MethodDoctor, contracts.DoctorRequest{}, &resp); err != nil {
				t.Fatalf("Call via %s shim failed: %v", tc.name, err)
			}
			if !resp.OK || len(resp.Checks) != 1 || resp.Checks[0].Name != "shim" {
				t.Fatalf("unexpected shim response: %+v", resp)
			}
			rawArgs, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read captured args: %v", err)
			}
			gotArgs := strings.Split(strings.TrimSuffix(string(rawArgs), "\n"), "\n")
			if !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Fatalf("%s captured args mismatch:\n got: %#v\nwant: %#v", tc.name, gotArgs, tc.wantArgs)
			}
		})
	}
}

func TestStdioProxyClient_CallerLifelineStdinCloseAndWaitDelay(t *testing.T) {
	// Case A: Child waits for stdin EOF before writing marker file and exiting.
	// Using exec.Command without CommandContext verifies StdioProxyClient explicitly closes child stdin on ctx.Done().
	markerPath := filepath.Join(t.TempDir(), "stdin-eof.marker")
	eofClient, err := NewStdioProxyClient(StdioProxyConfig{
		Transport: TransportDocker,
		Container: "ado-daemon",
		WaitDelay: 500 * time.Millisecond,
		CommandBuilder: func(_ context.Context, _ StdioProxyConfig) (*exec.Cmd, error) {
			cmd := exec.Command(os.Args[0], "-test.run=TestBridgeHelperProcess", "--", "wait_eof", "docker", "ado-daemon", "", markerPath)
			cmd.Env = append(os.Environ(), "GO_WANT_BRIDGE_HELPER=1")
			return cmd, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	go func() {
		time.Sleep(60 * time.Millisecond)
		cancelA()
	}()
	startA := time.Now()
	err = eofClient.Call(ctxA, contracts.MethodAcquire, contracts.AcquireRequest{Holder: "h"}, nil)
	elapsedA := time.Since(startA)
	if !contracts.IsCode(err, contracts.ErrCallerCancelled) {
		t.Fatalf("expected ErrCallerCancelled, got %v", err)
	}
	if elapsedA > 2*time.Second {
		t.Fatalf("Call took too long after cancel: %v", elapsedA)
	}
	data, readErr := os.ReadFile(markerPath)
	if readErr != nil || string(data) != "eof" {
		t.Fatalf("expected child to observe stdin EOF and write marker, got data=%q err=%v", string(data), readErr)
	}

	// Case B: Child spawns a grandchild holding stdout open; cmd.WaitDelay must bound Wait().
	if runtime.GOOS != "windows" {
		if _, shErr := exec.LookPath("sh"); shErr == nil {
			delayClient, err := NewStdioProxyClient(StdioProxyConfig{
				Transport: TransportDocker,
				Container: "ado-daemon",
				WaitDelay: 150 * time.Millisecond,
				CommandBuilder: func(ctx context.Context, _ StdioProxyConfig) (*exec.Cmd, error) {
					return exec.CommandContext(ctx, "sh", "-c", "read -r _line; sleep 5 & wait"), nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			ctxB, cancelB := context.WithTimeout(context.Background(), 60*time.Millisecond)
			defer cancelB()
			startB := time.Now()
			err = delayClient.Call(ctxB, contracts.MethodAcquire, contracts.AcquireRequest{Holder: "h"}, nil)
			elapsedB := time.Since(startB)
			if !contracts.IsCode(err, contracts.ErrCallerCancelled) {
				t.Fatalf("expected ErrCallerCancelled on WaitDelay test, got %v", err)
			}
			if elapsedB > 1500*time.Millisecond {
				t.Fatalf("WaitDelay did not bound pipe close: elapsed=%v", elapsedB)
			}
		}
	}
}

func TestBridgeHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_BRIDGE_HELPER") != "1" {
		return
	}
	sep := -1
	for i, a := range os.Args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || len(os.Args) < sep+6 {
		os.Exit(2)
	}
	mode := os.Args[sep+1]
	transport := os.Args[sep+2]
	marker := os.Args[sep+5]

	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		os.Exit(3)
	}
	var req contracts.IPCRequest
	if err := json.Unmarshal(line, &req); err != nil {
		os.Exit(4)
	}

	switch mode {
	case "ok":
		payload, _ := json.Marshal(contracts.DoctorResponse{
			OK:     true,
			Checks: []contracts.DoctorCheck{{Name: transport, Status: "ok", Message: "ok"}},
		})
		resp, _ := json.Marshal(contracts.IPCResponse{OK: true, RequestID: req.RequestID, Payload: payload})
		_, _ = os.Stdout.Write(append(resp, '\n'))
		_, _ = io.ReadAll(reader)
		os.Exit(0)
	case "ram_locked":
		resp, _ := json.Marshal(contracts.IPCResponse{
			OK:        false,
			RequestID: req.RequestID,
			Error:     contracts.NewRAMLockedError("hanzhad-agent", contracts.SecretKindForge, "locked"),
		})
		_, _ = os.Stdout.Write(append(resp, '\n'))
		_, _ = io.ReadAll(reader)
		os.Exit(1)
	case "large":
		payload, _ := json.Marshal(contracts.SlotFSResponse{
			Target:  "s1",
			Content: strings.Repeat("x", 256*1024),
		})
		resp, _ := json.Marshal(contracts.IPCResponse{OK: true, RequestID: req.RequestID, Payload: payload})
		_, _ = os.Stdout.Write(append(resp, '\n'))
		_, _ = io.ReadAll(reader)
		os.Exit(0)
	case "exec":
		payload, _ := json.Marshal(contracts.ExecResponse{
			SlotID:   "slot-9",
			ExitCode: 0,
			Stdout:   "proxy-stdout\n",
			Stderr:   "proxy-stderr\n",
		})
		resp, _ := json.Marshal(contracts.IPCResponse{OK: true, RequestID: req.RequestID, Payload: payload})
		_, _ = os.Stdout.Write(append(resp, '\n'))
		_, _ = io.ReadAll(reader)
		os.Exit(0)
	case "wait_eof":
		_, _ = io.ReadAll(reader)
		if marker != "" {
			_ = os.WriteFile(marker, []byte("eof"), 0o600)
		}
		os.Exit(0)
	default:
		os.Exit(5)
	}
}

func TestOperatorService_PoolStatusSlotIDFilter(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projRootA := t.TempDir()
	projRootB := t.TempDir()

	labelsDir := filepath.Join(stateDir, "labels")
	if err := os.MkdirAll(labelsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, claim := range []labelClaimFile{
		{ProjectKey: "aaaa1111", ProjectLabel: "alpha", CanonicalRoot: projRootA},
		{ProjectKey: "bbbb2222", ProjectLabel: "beta", CanonicalRoot: projRootB},
	} {
		raw, err := json.Marshal(claim)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(labelsDir, claim.ProjectLabel+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 12, 22, 15, 0, 0, 0, time.UTC)
	leaseStore := &mockLeaseStore{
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
	}

	svc := New(Dependencies{
		StateDir: stateDir,
		Lease:    leaseStore,
		Now:      func() time.Time { return now },
	})

	t.Run("matching slot_id returns only target slot and excludes unrelated projects", func(t *testing.T) {
		st, err := svc.PoolStatusFiltered(ctx, contracts.StatusRequest{SlotID: "slot-target"})
		if err != nil {
			t.Fatalf("PoolStatusFiltered(slot-target) failed: %v", err)
		}
		if len(st.Slots) != 1 || st.Slots[0].SlotID != "slot-target" {
			t.Fatalf("expected only slot-target, got %+v", st.Slots)
		}
		for _, p := range st.Projects {
			if p.ProjectKey != "aaaa1111" {
				t.Fatalf("unexpected unrelated project %q in slot-filtered status: %+v", p.ProjectKey, st.Projects)
			}
		}
	})

	t.Run("unknown slot_id returns empty slots slice", func(t *testing.T) {
		st, err := svc.PoolStatusFiltered(ctx, contracts.StatusRequest{SlotID: "slot-missing"})
		if err != nil {
			t.Fatalf("PoolStatusFiltered(slot-missing) failed: %v", err)
		}
		if len(st.Slots) != 0 {
			t.Fatalf("expected empty slots slice for unknown slot_id, got %+v", st.Slots)
		}
		if len(st.Projects) != 0 {
			t.Fatalf("expected no projects for unknown slot_id, got %+v", st.Projects)
		}
	})

	t.Run("unscoped and project-filtered queries remain intact", func(t *testing.T) {
		all, err := svc.PoolStatus(ctx, "")
		if err != nil {
			t.Fatalf("PoolStatus(\"\") failed: %v", err)
		}
		if len(all.Slots) != 3 || len(all.Projects) != 2 {
			t.Fatalf("expected 3 slots and 2 projects, got %d slots / %d projects", len(all.Slots), len(all.Projects))
		}

		beta, err := svc.PoolStatus(ctx, "bbbb2222")
		if err != nil {
			t.Fatalf("PoolStatus(\"bbbb2222\") failed: %v", err)
		}
		if len(beta.Slots) != 1 || beta.Slots[0].SlotID != "slot-other" {
			t.Fatalf("expected only slot-other for project bbbb2222, got %+v", beta.Slots)
		}
		if len(beta.Projects) != 1 || beta.Projects[0].ProjectKey != "bbbb2222" {
			t.Fatalf("expected only project bbbb2222, got %+v", beta.Projects)
		}
	})
}
