package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/config"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
)

type fakeLeaseMgr struct {
	blockAcquire chan struct{}
	acquireCtxCh chan context.Context
	lastAcquire    contracts.AcquireRequest
	lastRelease    contracts.ReleaseRequest
	lastExec       contracts.ExecRequest
	lastLeaseCheck contracts.LeaseCheckRequest
}

func (f *fakeLeaseMgr) ReconcileStartup(context.Context) error { return nil }

func (f *fakeLeaseMgr) Acquire(ctx context.Context, req contracts.AcquireRequest) (*contracts.AcquireResponse, error) {
	f.lastAcquire = req
	if f.acquireCtxCh != nil {
		f.acquireCtxCh <- ctx
	}
	if f.blockAcquire != nil {
		select {
		case <-f.blockAcquire:
		case <-ctx.Done():
			return nil, contracts.WrapError(contracts.ErrCallerCancelled, "caller disconnected", ctx.Err())
		}
	}
	return &contracts.AcquireResponse{
		SlotID:     "slot-1",
		LeaseToken: "tok-123",
		Holder:     req.Holder,
		State:      contracts.SlotStateActive,
		Ephemeral:  req.Ephemeral,
	}, nil
}

func (f *fakeLeaseMgr) Release(_ context.Context, req contracts.ReleaseRequest) (*contracts.ReleaseResponse, error) {
	f.lastRelease = req
	return &contracts.ReleaseResponse{SlotID: req.SlotID, State: contracts.SlotStateRemoved, Released: true}, nil
}

func (f *fakeLeaseMgr) Park(_ context.Context, req contracts.ParkRequest) (*contracts.ParkResponse, error) {
	return &contracts.ParkResponse{SlotID: req.SlotID, State: contracts.SlotStateParked}, nil
}

func (f *fakeLeaseMgr) Resume(_ context.Context, req contracts.ResumeRequest) (*contracts.ResumeResponse, error) {
	return &contracts.ResumeResponse{
		AcquireResponse: contracts.AcquireResponse{SlotID: req.Target, Holder: req.Holder, State: contracts.SlotStateActive},
	}, nil
}

func (f *fakeLeaseMgr) Exec(_ context.Context, req contracts.ExecRequest) (*contracts.ExecResponse, error) {
	f.lastExec = req
	return &contracts.ExecResponse{SlotID: req.SlotID, ExitCode: 7, Stdout: "out\n", Stderr: "err\n"}, nil
}

func (f *fakeLeaseMgr) LeaseCheck(_ context.Context, req contracts.LeaseCheckRequest) (*contracts.LeaseCheckResponse, error) {
	f.lastLeaseCheck = req
	return &contracts.LeaseCheckResponse{Valid: true, SlotID: req.SlotID, State: contracts.SlotStateActive}, nil
}

type fakeOpSvc struct {
	paused     bool
	quotas     map[string]int
	lastFilter string
}

func (f *fakeOpSvc) PoolStatus(_ context.Context, filter string) (*contracts.PoolStatusV1, error) {
	f.lastFilter = filter
	return &contracts.PoolStatusV1{
		Version:      contracts.OperatorAPIVersion,
		Paused:       f.paused,
		HolderQuotas: f.quotas,
		Slots:        []contracts.SlotTelemetryV1{},
		Projects:     []contracts.ProjectTelemetryV1{},
	}, nil
}
func (f *fakeOpSvc) Logs(context.Context, contracts.OperatorLogsRequest) (*contracts.LogsResponseV1, error) {
	return &contracts.LogsResponseV1{Version: contracts.OperatorAPIVersion, SlotID: "slot-1", Logs: "ok"}, nil
}
func (f *fakeOpSvc) SetPaused(_ context.Context, p bool) (*contracts.PoolStatusV1, error) {
	f.paused = p
	return f.PoolStatus(context.Background(), "")
}
func (f *fakeOpSvc) GetQuotas(context.Context) (*contracts.QuotaResponseV1, error) {
	return &contracts.QuotaResponseV1{Version: contracts.OperatorAPIVersion, HolderQuotas: f.quotas}, nil
}
func (f *fakeOpSvc) SetQuota(_ context.Context, prefix string, max *int) (*contracts.QuotaResponseV1, error) {
	if f.quotas == nil {
		f.quotas = map[string]int{}
	}
	if max != nil {
		f.quotas[prefix] = *max
	}
	return f.GetQuotas(context.Background())
}
func (f *fakeOpSvc) PruneCaches(context.Context, bool) (*contracts.CachePruneResponseV1, error) {
	return &contracts.CachePruneResponseV1{Version: contracts.OperatorAPIVersion, Triggered: true, Completed: true}, nil
}

type fakeFS struct {
	lastReq contracts.SlotFSRequest
}

func (f *fakeFS) Execute(_ context.Context, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	f.lastReq = req
	return &contracts.SlotFSResponse{Target: req.Target, Path: req.Path, Content: "main-content"}, nil
}

type fakeProj struct{}

func (fakeProj) ResolveIdentity(_ context.Context, p string) (*contracts.ProjectIdentity, error) {
	if p == "acme/demo" || p == "/client/work/demo" {
		return &contracts.ProjectIdentity{ProjectKey: "deadbeef", ProjectLabel: "demo", CanonicalRoot: "/projects/demo"}, nil
	}
	return &contracts.ProjectIdentity{ProjectKey: "12345678", ProjectLabel: "demo", CanonicalRoot: p}, nil
}
func (fakeProj) Init(context.Context, contracts.InitRequest) (*contracts.InitResponse, error) {
	return &contracts.InitResponse{ProjectKey: "12345678", ProjectLabel: "demo"}, nil
}
func (fakeProj) Create(context.Context, contracts.ProjectCreateRequest) (*contracts.ProjectCreateResponse, error) {
	return &contracts.ProjectCreateResponse{ProjectKey: "12345678", ProjectLabel: "demo", Branch: "main"}, nil
}
func (fakeProj) Sync(context.Context, contracts.ProjectSyncRequest) (*contracts.ProjectSyncResponse, error) {
	return &contracts.ProjectSyncResponse{ProjectKey: "12345678", ProjectLabel: "demo"}, nil
}
func (fakeProj) SetRemote(context.Context, contracts.SetRemoteRequest) (*contracts.SetRemoteResponse, error) {
	return &contracts.SetRemoteResponse{ProjectKey: "12345678"}, nil
}

type fakeAuth struct {
	unlockedKind  contracts.SecretKind
	unlockedKey   string
	unlockedToken string
}

func (f *fakeAuth) ValidateIdentity(context.Context, string) (string, string, contracts.AuthMode, error) {
	return "Bot", "bot@example.com", contracts.AuthModeToken, nil
}
func (f *fakeAuth) ResolveAuthConfig(_ context.Context, _ string, projectKey string) (*contracts.ProjectAuthConfig, error) {
	return &contracts.ProjectAuthConfig{
		GitUserName:   "Bot",
		GitUserEmail:  "bot@example.com",
		AuthMode:      contracts.AuthModeToken,
		SecretSource:  contracts.SecretSourceRAM,
		SecretKey:     projectKey,
		SigningSource: contracts.SigningSourceAuto,
	}, nil
}
func (f *fakeAuth) UnlockRAM(_ context.Context, kind contracts.SecretKind, key string, tok string) error {
	f.unlockedKind = kind
	f.unlockedKey = key
	f.unlockedToken = tok
	return nil
}
func (f *fakeAuth) IsRAMUnlocked(kind contracts.SecretKind, key string) bool {
	return f.unlockedToken != "" && f.unlockedKind == kind && (key == "" || f.unlockedKey == key)
}
func (f *fakeAuth) MintGitToken(context.Context, string, string) (string, error) {
	return "tok", nil
}
func (f *fakeAuth) ProvisionSigningKey(context.Context, string, string, string, string) (string, error) {
	return "ssh-ed25519 AAAA", nil
}
func (f *fakeAuth) DoctorLive(context.Context, string, string) (*contracts.DoctorCheck, error) {
	return &contracts.DoctorCheck{Name: "forge_live", Status: "ok", Message: "ok"}, nil
}

type fakeRescue struct{}

func (fakeRescue) ArchiveSlot(context.Context, *contracts.LeaseRecord) (*contracts.RescueMetadata, error) {
	return nil, nil
}
func (fakeRescue) RestoreArchive(context.Context, string, string, string) (*contracts.RescueMetadata, error) {
	return nil, nil
}
func (fakeRescue) List(context.Context, string) ([]contracts.RescueMetadata, error) {
	return []contracts.RescueMetadata{{ArchiveID: "arc-1"}}, nil
}
func (fakeRescue) Inspect(context.Context, string) (*contracts.RescueInspectResponse, error) {
	return &contracts.RescueInspectResponse{Metadata: contracts.RescueMetadata{ArchiveID: "arc-1"}}, nil
}
func (fakeRescue) Annotate(_ context.Context, req contracts.RescueAnnotateRequest) (*contracts.RescueMetadata, error) {
	return &contracts.RescueMetadata{
		ArchiveID:   req.ArchiveID,
		Annotations: []contracts.RescueAnnotation{{Author: req.Author, Note: req.Note}},
	}, nil
}
func (fakeRescue) Purge(context.Context, contracts.RescuePurgeRequest) error { return nil }
func (fakeRescue) RunSlowClean(context.Context) (int, error)               { return 0, nil }

func startTestIPCServer(t *testing.T, handlers *DaemonHandlers) string {
	t.Helper()
	sockPath := filepath.Join(t.TempDir(), "orchestrator.sock")
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- serveIPC(ctx, sockPath, handlers)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() {
		cancel()
		<-errCh
	})
	return sockPath
}

func TestUnixSocketIPC_PermissionsAndCLIRoundTrip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain socket permissions tested in Linux container")
	}

	leaseMock := &fakeLeaseMgr{}
	fsMock := &fakeFS{}
	authMock := &fakeAuth{}
	handlers := &DaemonHandlers{
		Lease:    leaseMock,
		Operator: &fakeOpSvc{quotas: map[string]int{}},
		SlotFS:   fsMock,
		Project:  fakeProj{},
		Auth:     authMock,
		Rescue:   fakeRescue{},
	}
	sockPath := startTestIPCServer(t, handlers)

	info, err := os.Stat(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected socket mode 0600, got %o", info.Mode().Perm())
	}

	ctx := context.Background()

	// acquire with flags
	var out, errOut bytes.Buffer
	code, err := runCLIWithClient(ctx, []string{
		"acquire", "--socket", sockPath, "--project", "demo", "--holder", "alice/chat-1",
		"--ephemeral", "--wait", "--timeout", "30s", "--allow-host", "api.example.com", "--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("acquire failed: code=%d err=%v", code, err)
	}
	if leaseMock.lastAcquire.Holder != "alice/chat-1" || !leaseMock.lastAcquire.Ephemeral || leaseMock.lastAcquire.TimeoutSec != 30 {
		t.Fatalf("unexpected acquire request: %+v", leaseMock.lastAcquire)
	}

	// release with positional slot_id BEFORE flags
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"release", "slot-1", "--socket", sockPath, "--holder", "alice/chat-1", "--discard", "--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("release failed: code=%d err=%v", code, err)
	}
	if leaseMock.lastRelease.SlotID != "slot-1" || !leaseMock.lastRelease.Discard {
		t.Fatalf("unexpected release request: %+v", leaseMock.lastRelease)
	}

	// exec propagates exit code, stdout, stderr, and preserves flags after --
	out.Reset()
	errOut.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"exec", "slot-1", "--socket", sockPath, "--lease-token", "tok-123", "--cwd", "sub", "--", "go", "test", "-race", "./...",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 7 {
		t.Fatalf("expected exit code 7, got code=%d err=%v", code, err)
	}
	if out.String() != "out\n" || errOut.String() != "err\n" {
		t.Fatalf("unexpected exec output: out=%q err=%q", out.String(), errOut.String())
	}
	if strings.Join(leaseMock.lastExec.Command, " ") != "go test -race ./..." {
		t.Fatalf("unexpected exec command: %v", leaseMock.lastExec.Command)
	}

	// fs read @main --stdin-json
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"fs", "read", "@main", "--socket", sockPath, "--project", "demo", "--stdin-json",
	}, nil, strings.NewReader(`{"path":"README.md","start_line":1}`), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("fs read failed: code=%d err=%v", code, err)
	}
	if fsMock.lastReq.Op != contracts.FSOpRead || fsMock.lastReq.Target != "@main" || fsMock.lastReq.Path != "README.md" {
		t.Fatalf("unexpected fs request: %+v", fsMock.lastReq)
	}

	// auth-unlock reads token from stdin for --project
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"auth-unlock", "--socket", sockPath, "--project", "demo",
	}, nil, strings.NewReader("ghp_secret123456\n"), &out, &errOut)
	if err != nil || code != 0 || authMock.unlockedToken != "ghp_secret123456" || authMock.unlockedKind != contracts.SecretKindForge || authMock.unlockedKey != "12345678" {
		t.Fatalf("auth-unlock --project failed: code=%d err=%v kind=%q key=%q tok=%q", code, err, authMock.unlockedKind, authMock.unlockedKey, authMock.unlockedToken)
	}

	// auth-unlock reads signing secret from stdin for --key --kind signing
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"auth-unlock", "--socket", sockPath, "--key", "shared-sign", "--kind", "signing",
	}, nil, strings.NewReader("SIGNING_KEY_MATERIAL\n"), &out, &errOut)
	if err != nil || code != 0 || authMock.unlockedToken != "SIGNING_KEY_MATERIAL" || authMock.unlockedKind != contracts.SecretKindSigning || authMock.unlockedKey != "shared-sign" {
		t.Fatalf("auth-unlock --key --kind signing failed: code=%d err=%v kind=%q key=%q tok=%q", code, err, authMock.unlockedKind, authMock.unlockedKey, authMock.unlockedToken)
	}

	// operator pause & quota set
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"operator", "pause", "--socket", sockPath, "--on", "--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("operator pause failed: %v", err)
	}
	var pool contracts.PoolStatusV1
	if err := json.Unmarshal(out.Bytes(), &pool); err != nil || !pool.Paused || pool.Version != "v1" {
		t.Fatalf("unexpected operator pause output: %s err=%v", out.String(), err)
	}
}

func TestUnixSocketIPC_CallerLifelineCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain sockets tested in Linux container")
	}

	leaseMock := &fakeLeaseMgr{
		blockAcquire: make(chan struct{}),
		acquireCtxCh: make(chan context.Context, 1),
	}
	handlers := &DaemonHandlers{Lease: leaseMock}
	sockPath := startTestIPCServer(t, handlers)

	client := operator.NewIPCClient(sockPath)
	reqCtx, cancel := context.WithCancel(context.Background())

	callErrCh := make(chan error, 1)
	go func() {
		var resp contracts.AcquireResponse
		callErrCh <- client.Call(reqCtx, contracts.MethodAcquire, contracts.AcquireRequest{Holder: "h1", Wait: true}, &resp)
	}()

	var serverReqCtx context.Context
	select {
	case serverReqCtx = <-leaseMock.acquireCtxCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server to receive acquire")
	}

	// Cancel client context -> closes Unix socket -> daemon cancels serverReqCtx immediately
	cancel()

	select {
	case <-serverReqCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected daemon request context to cancel immediately on client disconnect")
	}

	select {
	case err := <-callErrCh:
		if err == nil {
			t.Fatal("expected client Call error on cancellation")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected client Call to return after cancellation")
	}
}

func TestOperatorSubcommandsAndOwnerRepoFilter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain sockets tested in Linux container")
	}

	leaseMock := &fakeLeaseMgr{}
	opMock := &fakeOpSvc{quotas: map[string]int{}}
	fsMock := &fakeFS{}
	handlers := &DaemonHandlers{
		Lease:    leaseMock,
		Operator: opMock,
		SlotFS:   fsMock,
		Project:  fakeProj{},
		Auth:     &fakeAuth{},
		Rescue:   fakeRescue{},
	}
	sockPath := startTestIPCServer(t, handlers)
	ctx := context.Background()

	var out, errOut bytes.Buffer

	// operator status resolves owner/repo and client path to ProjectKey
	for _, projArg := range []string{"acme/demo", "/client/work/demo"} {
		out.Reset()
		code, err := runCLIWithClient(ctx, []string{
			"operator", "status", "--socket", sockPath, "--project", projArg, "--json",
		}, nil, strings.NewReader(""), &out, &errOut)
		if err != nil || code != 0 {
			t.Fatalf("operator status (%s) failed: code=%d err=%v", projArg, code, err)
		}
		if opMock.lastFilter != "deadbeef" {
			t.Fatalf("expected resolved project_key deadbeef for %q, got %q", projArg, opMock.lastFilter)
		}
	}

	// operator acquire / park / resume / release / lease-check / fs / exec
	out.Reset()
	code, err := runCLIWithClient(ctx, []string{
		"operator", "acquire", "--socket", sockPath, "--project", "acme/demo", "--holder", "alice", "--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 || leaseMock.lastAcquire.Project != "acme/demo" {
		t.Fatalf("operator acquire failed: code=%d err=%v req=%+v", code, err, leaseMock.lastAcquire)
	}

	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"operator", "fs", "read", "@main", "--socket", sockPath, "--project", "acme/demo", "--stdin-json",
	}, nil, strings.NewReader(`{"path":"go.mod"}`), &out, &errOut)
	if err != nil || code != 0 || fsMock.lastReq.Path != "go.mod" {
		t.Fatalf("operator fs read failed: code=%d err=%v req=%+v", code, err, fsMock.lastReq)
	}

	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"operator", "park", "slot-1", "--socket", sockPath, "--holder", "alice", "--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("operator park failed: code=%d err=%v", code, err)
	}

	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"operator", "resume", "slot-1", "--socket", sockPath, "--holder", "alice", "--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("operator resume failed: code=%d err=%v", code, err)
	}

	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"operator", "lease-check", "slot-1", "--socket", sockPath, "--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("operator lease-check failed: code=%d err=%v", code, err)
	}

	out.Reset()
	errOut.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"operator", "exec", "slot-1", "--socket", sockPath, "--lease-token", "tok-123", "--json", "--", "echo", "hi",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 7 {
		t.Fatalf("operator exec failed: code=%d err=%v", code, err)
	}
	var execResp contracts.ExecResponse
	if err := json.Unmarshal(out.Bytes(), &execResp); err != nil || execResp.ExitCode != 7 {
		t.Fatalf("unexpected operator exec json: %s err=%v", out.String(), err)
	}

	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"operator", "release", "slot-1", "--socket", sockPath, "--holder", "alice", "--discard", "--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("operator release failed: code=%d err=%v", code, err)
	}
}


func TestLeaseCheckResolvesOwnerRepoAndCacheDiscovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain sockets tested in Linux container")
	}
	leaseMock := &fakeLeaseMgr{}
	stateDir := t.TempDir()
	projDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stateDir, "labels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "labels", "demo.json"), []byte(`{"canonical_root":"`+filepath.ToSlash(projDir)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, ".devcontainer", "agent-devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".devcontainer", "agent-devcontainer", "devcontainer.json"),
		[]byte(`{"image":"alpine:3.20","mounts":["source=shared-go-cache,target=/go/pkg/mod,type=volume"]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	handlers := &DaemonHandlers{
		Lease:    leaseMock,
		Operator: &fakeOpSvc{quotas: map[string]int{}},
		Project:  fakeProj{},
		StateDir: stateDir,
	}
	sockPath := startTestIPCServer(t, handlers)
	var out, errOut bytes.Buffer
	code, err := runCLIWithClient(context.Background(), []string{
		"lease-check", "slot-1", "--socket", sockPath, "--project", "acme/demo", "--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("lease-check failed: code=%d err=%v", code, err)
	}
	if leaseMock.lastLeaseCheck.Project != "deadbeef" {
		t.Fatalf("expected resolved project_key deadbeef in LeaseCheck, got %q", leaseMock.lastLeaseCheck.Project)
	}
}


type fakeCachePruner struct {
	discovered []*contracts.DevcontainerConfig
}

func (f *fakeCachePruner) DiscoverCacheVolumes(_ context.Context, configs []*contracts.DevcontainerConfig) ([]string, error) {
	f.discovered = append([]*contracts.DevcontainerConfig(nil), configs...)
	return []string{"shared-go-cache"}, nil
}
func (f *fakeCachePruner) TriggerAsync(context.Context) {}
func (f *fakeCachePruner) PruneNow(context.Context) (contracts.CachePruneResponseV1, error) {
	return contracts.CachePruneResponseV1{Version: contracts.OperatorAPIVersion, Triggered: true, Completed: true}, nil
}
func (f *fakeCachePruner) Telemetry(context.Context) (contracts.CacheTelemetryV1, error) {
	return contracts.CacheTelemetryV1{}, nil
}

func TestDiscoverProjectCacheVolumes(t *testing.T) {
	stateDir := t.TempDir()
	projDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stateDir, "labels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "labels", "demo.json"),
		[]byte(`{"canonical_root":"`+filepath.ToSlash(projDir)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, ".devcontainer", "agent-devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".devcontainer", "agent-devcontainer", "devcontainer.json"),
		[]byte(`{"image":"alpine:3.20","mounts":["source=shared-go-cache,target=/go/pkg/mod,type=volume"]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cacheMock := &fakeCachePruner{}
	handlers := &DaemonHandlers{
		StateDir:     stateDir,
		Cache:        cacheMock,
		ConfigLoader: config.NewLoader(),
	}
	discoverProjectCacheVolumes(context.Background(), handlers)
	if len(cacheMock.discovered) != 1 || len(cacheMock.discovered[0].Mounts) != 1 {
		t.Fatalf("expected 1 discovered config with 1 mount, got %+v", cacheMock.discovered)
	}
}

func TestLoadDaemonRuntimeConfig_PoolCPULimitAndDefaults(t *testing.T) {
	t.Setenv("DEVCONTAINER_ORCHESTRATOR_SOCKET", "")
	t.Setenv("DEVCONTAINER_ORCHESTRATOR_IMAGE", "")
	t.Setenv("POOL_CPU_LIMIT", "")
	cfg, err := loadDaemonRuntimeConfig()
	if err != nil {
		t.Fatalf("unexpected error for empty POOL_CPU_LIMIT: %v", err)
	}
	if cfg.PoolCPULimit != 0 {
		t.Fatalf("expected PoolCPULimit=0, got %v", cfg.PoolCPULimit)
	}
	if cfg.SocketPath != operator.DefaultSocketPath || cfg.EngineImage != "devcontainer-orchestrator:local" {
		t.Fatalf("unexpected defaults: socket=%q image=%q", cfg.SocketPath, cfg.EngineImage)
	}

	t.Setenv("DEVCONTAINER_ORCHESTRATOR_SOCKET", "/tmp/custom.sock")
	t.Setenv("DEVCONTAINER_ORCHESTRATOR_IMAGE", "devcontainer-orchestrator:custom")
	t.Setenv("POOL_CPU_LIMIT", "10.5")
	cfg, err = loadDaemonRuntimeConfig()
	if err != nil {
		t.Fatalf("unexpected error for valid POOL_CPU_LIMIT: %v", err)
	}
	if cfg.PoolCPULimit != 10.5 || cfg.SocketPath != "/tmp/custom.sock" || cfg.EngineImage != "devcontainer-orchestrator:custom" {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}

	for _, bad := range []string{"abc", "0", "-2", "0.001", "NaN", "Inf"} {
		t.Setenv("POOL_CPU_LIMIT", bad)
		if _, err := loadDaemonRuntimeConfig(); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for POOL_CPU_LIMIT=%q, got %v", bad, err)
		}
	}
}

type noopEngineClient struct {
	lastMethod string
	lastReq    any
}

func (c *noopEngineClient) Call(_ context.Context, method string, req any, _ any) error {
	c.lastMethod = method
	c.lastReq = req
	return nil
}

func (c *noopEngineClient) CallStream(_ context.Context, method string, req any, _, _ io.Writer) error {
	c.lastMethod = method
	c.lastReq = req
	return nil
}

func TestCLISubcommandHelp(t *testing.T) {
	cases := [][]string{
		{"--help"},
		{"-h"},
		{"acquire", "--help"},
		{"acquire", "-h"},
		{"exec", "--help"},
		{"exec", "-h"},
		{"park", "--help"},
		{"resume", "--help"},
		{"release", "--help"},
		{"fs", "--help"},
		{"fs", "-h"},
		{"fs", "read", "--help"},
		{"fs", "read", "@main", "--help"},
		{"init", "--help"},
		{"doctor", "--help"},
		{"status", "--help"},
		{"auth-unlock", "--help"},
		{"set-remote", "--help"},
		{"lease-check", "--help"},
		{"project", "--help"},
		{"project", "create", "--help"},
		{"project", "sync", "--help"},
		{"operator", "--help"},
		{"operator", "pool", "--help"},
		{"operator", "logs", "--help"},
		{"operator", "pause", "--help"},
		{"operator", "quota", "--help"},
		{"operator", "quota", "get", "--help"},
		{"operator", "cache", "--help"},
		{"operator", "cache", "prune", "--help"},
		{"rescue", "--help"},
		{"rescue", "list", "--help"},
		{"rescue", "inspect", "--help"},
		{"rescue", "annotate", "--help"},
		{"rescue", "purge", "--help"},
	}

	client := &noopEngineClient{}
	for _, args := range cases {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			var out, errOut bytes.Buffer
			code, err := runCLIWithClient(context.Background(), args, client, strings.NewReader(""), &out, &errOut)
			if err != nil || code != 0 {
				t.Fatalf("args=%v expected exit 0 and nil err, got code=%d err=%v", args, code, err)
			}
			if !strings.Contains(out.String(), "Usage:") {
				t.Fatalf("args=%v expected Usage output on stdout, got %q", args, out.String())
			}
		})
	}
}

func TestCLIStdinJSON_BOMAndDecodeError(t *testing.T) {
	client := &noopEngineClient{}
	ctx := context.Background()

	// 1. fs --stdin-json strips leading UTF-8 BOM
	var out, errOut bytes.Buffer
	bomFS := "\xef\xbb\xbf" + `{"path":"README.md","start_line":1}`
	code, err := runCLIWithClient(ctx, []string{
		"fs", "read", "@main", "--project", "demo", "--stdin-json",
	}, client, strings.NewReader(bomFS), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("fs with UTF-8 BOM failed: code=%d err=%v", code, err)
	}
	fsReq, ok := client.lastReq.(contracts.SlotFSRequest)
	if !ok || fsReq.Path != "README.md" || fsReq.StartLine != 1 {
		t.Fatalf("unexpected SlotFSRequest: %#v", client.lastReq)
	}

	// 2. project sync --stdin-json strips leading UTF-8 BOM
	out.Reset()
	bomSync := "\xef\xbb\xbf" + `{"name":"demo","remote_url":"https://example.com/demo.git"}`
	code, err = runCLIWithClient(ctx, []string{
		"project", "sync", "--stdin-json",
	}, client, strings.NewReader(bomSync), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("project sync with UTF-8 BOM failed: code=%d err=%v", code, err)
	}
	syncReq, ok := client.lastReq.(contracts.ProjectSyncRequest)
	if !ok || syncReq.Name != "demo" {
		t.Fatalf("unexpected ProjectSyncRequest: %#v", client.lastReq)
	}

	// 3. Invalid JSON includes underlying decode error in returned message
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"fs", "read", "@main", "--project", "demo", "--stdin-json",
	}, client, strings.NewReader(`{not-valid-json`), &out, &errOut)
	if code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for invalid fs JSON, got code=%d err=%v", code, err)
	}
	if !strings.Contains(err.Error(), "invalid character") {
		t.Fatalf("expected underlying JSON decode error in message, got %q", err.Error())
	}

	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"project", "sync", "--stdin-json",
	}, client, strings.NewReader(`{not-valid-json`), &out, &errOut)
	if code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for invalid project sync JSON, got code=%d err=%v", code, err)
	}
	if !strings.Contains(err.Error(), "invalid character") {
		t.Fatalf("expected underlying JSON decode error in message, got %q", err.Error())
	}
}

func TestDoctorChecks_CgroupV2(t *testing.T) {
	cgBase := t.TempDir()
	if err := os.WriteFile(filepath.Join(cgBase, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	poolDir := filepath.Join(cgBase, "agent-devcontainer")

	findCgroupCheck := func(resp *contracts.DoctorResponse) contracts.DoctorCheck {
		for _, c := range resp.Checks {
			if c.Name == "cgroups_v2" {
				return c
			}
		}
		t.Fatal("cgroups_v2 check not found in doctor response")
		return contracts.DoctorCheck{}
	}

	// Pool cgroup missing -> warn (must NOT report false ok)
	h := &DaemonHandlers{
		CgroupBase: cgBase,
		CgroupRoot: poolDir,
	}
	chk := findCgroupCheck(runDoctorChecks(context.Background(), h, contracts.DoctorRequest{}))
	if chk.Status != "warn" || chk.Hint == "" {
		t.Fatalf("expected warn with hint when pool cgroup missing, got %+v", chk)
	}

	// Pool cgroup and memory.high exist and writable -> ok
	if err := os.MkdirAll(poolDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(poolDir, "memory.high"), []byte("1024\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	chk = findCgroupCheck(runDoctorChecks(context.Background(), h, contracts.DoctorRequest{}))
	if chk.Status != "ok" {
		t.Fatalf("expected ok when pool cgroup memory.high writable, got %+v", chk)
	}
}

func TestResolvePoolCgroupConfig_SystemdVsCgroupfs(t *testing.T) {
	// systemd driver -> .slice without leading slash
	root, parent := resolvePoolCgroupConfig("", "systemd")
	if root != "/sys/fs/cgroup/agent-devcontainer.slice" || parent != "agent-devcontainer.slice" {
		t.Fatalf("systemd: got root=%q parent=%q", root, parent)
	}

	// cgroupfs driver -> /agent-devcontainer
	root, parent = resolvePoolCgroupConfig("", "cgroupfs")
	if root != "/sys/fs/cgroup/agent-devcontainer" || parent != "/agent-devcontainer" {
		t.Fatalf("cgroupfs: got root=%q parent=%q", root, parent)
	}

	// empty / fallback driver -> /agent-devcontainer
	root, parent = resolvePoolCgroupConfig("", "")
	if root != "/sys/fs/cgroup/agent-devcontainer" || parent != "/agent-devcontainer" {
		t.Fatalf("empty driver: got root=%q parent=%q", root, parent)
	}

	// explicit POOL_CGROUP_PARENT overrides driver detection
	root, parent = resolvePoolCgroupConfig("custom.slice", "cgroupfs")
	if filepath.ToSlash(root) != "/sys/fs/cgroup/custom.slice" || parent != "custom.slice" {
		t.Fatalf("explicit slice: got root=%q parent=%q", root, parent)
	}
}
