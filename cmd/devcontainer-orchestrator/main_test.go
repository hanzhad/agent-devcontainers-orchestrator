package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/agentapi"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/auth"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/config"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/project"
)

type fakeLeaseMgr struct {
	blockAcquire   chan struct{}
	acquireCtxCh   chan context.Context
	lastAcquire    contracts.AcquireRequest
	lastRelease    contracts.ReleaseRequest
	lastExec       contracts.ExecRequest
	lastRenew      contracts.RenewRequest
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

func (f *fakeLeaseMgr) Renew(_ context.Context, req contracts.RenewRequest) (*contracts.RenewResponse, error) {
	f.lastRenew = req
	return &contracts.RenewResponse{SlotID: req.SlotID, State: contracts.SlotStateActive, SlotClass: contracts.SlotClassDedicated}, nil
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
	return &contracts.SlotFSResponse{Target: req.SlotID, Path: req.Path, Content: "main-content"}, nil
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

func (f *fakeAuth) UnlockRAM(_ context.Context, kind contracts.SecretKind, key string, tok string) error {
	f.unlockedKind = kind
	f.unlockedKey = key
	f.unlockedToken = tok
	return nil
}
func (f *fakeAuth) LockRAM(context.Context, string) error { return nil }
func (f *fakeAuth) IsRAMUnlocked(kind contracts.SecretKind, key string) bool {
	return f.unlockedToken != "" && f.unlockedKind == kind && (key == "" || f.unlockedKey == key)
}
func (f *fakeAuth) ValidateProfile(p *contracts.ProjectProfile) error {
	return contracts.ValidateProjectProfile(p)
}
func (f *fakeAuth) VerifyProfile(_ context.Context, p *contracts.ProjectProfile, _ *contracts.EphemeralCredentials, _ []string, _ bool) (*contracts.VerifiedIdentity, error) {
	return &contracts.VerifiedIdentity{Login: "bot", DatabaseID: 1, GitName: p.GitUserName, GitEmail: p.GitUserEmail}, nil
}
func (f *fakeAuth) InitProfile(context.Context, contracts.ProfileInitRequest) (*contracts.ProfileInitResponse, error) {
	return &contracts.ProfileInitResponse{}, nil
}
func (f *fakeAuth) BindSlotCredentials(context.Context, string, string, *contracts.ProjectProfile, *contracts.EphemeralCredentials) error {
	return nil
}
func (f *fakeAuth) ClearSlotCredentials(string) {}
func (f *fakeAuth) ClearAllSlotCredentials()    {}
func (f *fakeAuth) MintSlotGitToken(context.Context, string, string, *contracts.ProjectProfile) (string, time.Time, error) {
	return "tok", time.Now().Add(time.Hour), nil
}
func (f *fakeAuth) MintTokenForProfile(context.Context, *contracts.ProjectProfile, *contracts.EphemeralCredentials, string) (string, time.Time, error) {
	return "tok", time.Now().Add(time.Hour), nil
}
func (f *fakeAuth) ProvisionSlotSigningKey(context.Context, string, string, string) (string, error) {
	return "ssh-ed25519 AAAA", nil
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
func (fakeRescue) RunSlowClean(context.Context) (int, error)                 { return 0, nil }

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
	t.Setenv("DEVCONTAINER_ORCHESTRATOR_SOCKET", sockPath)

	// acquire with flags (no --socket on agent commands; never emits lease_token)
	var out, errOut bytes.Buffer
	code, err := runCLIWithClient(ctx, []string{
		"acquire", "--project", "demo", "--holder", "alice/chat-1", "--session", "sess-1", "--root-session", "coord-1",
		"--ephemeral", "--wait", "--timeout", "30s", "--allow-host", "api.example.com", "--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("acquire failed: code=%d err=%v", code, err)
	}
	if leaseMock.lastAcquire.Holder != "alice/chat-1" || !leaseMock.lastAcquire.Ephemeral || leaseMock.lastAcquire.TimeoutSec != 30 || leaseMock.lastAcquire.SessionID != "sess-1" || leaseMock.lastAcquire.RootSessionID != "coord-1" {
		t.Fatalf("unexpected acquire request: %+v", leaseMock.lastAcquire)
	}
	if strings.Contains(out.String(), "lease_token") || strings.Contains(out.String(), "tok-123") {
		t.Fatalf("acquire leaked lease_token in stdout: %s", out.String())
	}

	// release with explicit --slot
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"release", "--slot", "slot-1", "--holder", "alice/chat-1", "--session", "sess-1", "--discard", "--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("release failed: code=%d err=%v", code, err)
	}
	if leaseMock.lastRelease.SlotID != "slot-1" || !leaseMock.lastRelease.Discard {
		t.Fatalf("unexpected release request: %+v", leaseMock.lastRelease)
	}

	// exec propagates exit code, stdout, stderr, and preserves flags after -- (no --lease-token)
	out.Reset()
	errOut.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"exec", "--slot", "slot-1", "--session", "sess-1", "--cwd", "sub", "--", "go", "test", "-race", "./...",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 7 {
		t.Fatalf("expected exit code 7, got code=%d err=%v", code, err)
	}
	if out.String() != "out\n" || errOut.String() != "err\n" {
		t.Fatalf("unexpected exec output: out=%q err=%q", out.String(), errOut.String())
	}
	if strings.Join(leaseMock.lastExec.Command, " ") != "go test -race ./..." || leaseMock.lastExec.SessionID != "sess-1" || leaseMock.lastExec.LeaseToken != "" {
		t.Fatalf("unexpected exec request: %+v", leaseMock.lastExec)
	}

	// read --slot @main --stdin-json
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"read", "--slot", "@main", "--project", "demo", "--stdin-json",
	}, nil, strings.NewReader(`{"path":"README.md","start_line":1}`), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("read failed: code=%d err=%v", code, err)
	}
	if fsMock.lastReq.Op != contracts.FSOpRead || fsMock.lastReq.SlotID != "@main" || fsMock.lastReq.Path != "README.md" {
		t.Fatalf("unexpected fs request: %+v", fsMock.lastReq)
	}

	// Enable simulated owner TTY for operator & auth-unlock commands
	origTTY := hasOwnerTTY
	hasOwnerTTY = func() bool { return true }
	defer func() { hasOwnerTTY = origTTY }()

	// auth-unlock reads token from stdin for --project via local profile.json
	projDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projDir, ".devcontainer", "agent-devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".devcontainer", "agent-devcontainer", "profile.json"), []byte(`{"version":1,"auth":"app","app_id":"123","git_user_name":"b[bot]","git_user_email":"1+b[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"demo-forge"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"auth-unlock", "--socket", sockPath, "--project", projDir,
	}, nil, strings.NewReader("ghp_secret123456\n"), &out, &errOut)
	if err != nil || code != 0 || authMock.unlockedToken != "ghp_secret123456" || authMock.unlockedKind != contracts.SecretKindForge || authMock.unlockedKey != "demo-forge" {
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

	origTTY := hasOwnerTTY
	hasOwnerTTY = func() bool { return true }
	defer func() { hasOwnerTTY = origTTY }()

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
		"operator", "exec", "slot-1", "--socket", sockPath, "--json", "--", "echo", "hi",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 7 {
		t.Fatalf("operator exec failed: code=%d err=%v", code, err)
	}
	if !leaseMock.lastExec.Operator {
		t.Fatalf("expected operator exec to set Operator=true")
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
	calls      []string
	lastMethod string
	lastReq    any
	respByMeth map[string]any
}

func (c *noopEngineClient) Call(_ context.Context, method string, req any, resp any) error {
	c.calls = append(c.calls, method)
	c.lastMethod = method
	c.lastReq = req
	if c.respByMeth != nil {
		if v, ok := c.respByMeth[method]; ok && resp != nil {
			b, err := json.Marshal(v)
			if err != nil {
				return err
			}
			return json.Unmarshal(b, resp)
		}
	}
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
		{"profile", "--help"},
		{"profile", "init", "--help"},
		{"auth-unlock", "--help"},
		{"lease-check", "--help"},
		{"ipc", "--help"},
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
	for _, spec := range agentapi.Actions() {
		cases = append(cases, []string{spec.Name, "--help"})
	}

	origTTY := hasOwnerTTY
	hasOwnerTTY = func() bool { return true }
	defer func() { hasOwnerTTY = origTTY }()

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

	// 1. read --stdin-json strips leading UTF-8 BOM
	var out, errOut bytes.Buffer
	bomFS := "\xef\xbb\xbf" + `{"path":"README.md","start_line":1}`
	code, err := runCLIWithClient(ctx, []string{
		"read", "--slot", "@main", "--project", "demo", "--stdin-json",
	}, client, strings.NewReader(bomFS), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("read with UTF-8 BOM failed: code=%d err=%v", code, err)
	}
	fsReq, ok := client.lastReq.(contracts.SlotFSRequest)
	if !ok || fsReq.SlotID != "@main" || fsReq.Path != "README.md" || fsReq.StartLine != 1 {
		t.Fatalf("unexpected SlotFSRequest: %#v", client.lastReq)
	}

	// 2. project_sync --stdin-json strips leading UTF-8 BOM
	out.Reset()
	bomSync := "\xef\xbb\xbf" + `{"name":"demo","remote_url":"https://example.com/demo.git"}`
	code, err = runCLIWithClient(ctx, []string{
		"project_sync", "--stdin-json",
	}, client, strings.NewReader(bomSync), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("project_sync with UTF-8 BOM failed: code=%d err=%v", code, err)
	}
	syncReq, ok := client.lastReq.(contracts.ProjectSyncRequest)
	if !ok || syncReq.Name != "demo" {
		t.Fatalf("unexpected ProjectSyncRequest: %#v", client.lastReq)
	}

	// 3. Invalid JSON includes underlying decode error in returned message
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"read", "--slot", "@main", "--project", "demo", "--stdin-json",
	}, client, strings.NewReader(`{not-valid-json`), &out, &errOut)
	if code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for invalid read JSON, got code=%d err=%v", code, err)
	}
	if !strings.Contains(err.Error(), "invalid character") {
		t.Fatalf("expected underlying JSON decode error in message, got %q", err.Error())
	}

	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"project_sync", "--stdin-json",
	}, client, strings.NewReader(`{not-valid-json`), &out, &errOut)
	if code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for invalid project_sync JSON, got code=%d err=%v", code, err)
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

type fakeClonerProj struct {
	fakeProj
	lastClone contracts.ProjectCloneRequest
}

func (f *fakeClonerProj) Clone(_ context.Context, req contracts.ProjectCloneRequest) (*contracts.ProjectCloneResponse, error) {
	f.lastClone = req
	return &contracts.ProjectCloneResponse{
		ProjectKey:   "deadbeef",
		ProjectLabel: "demo",
		RepoRoot:     "/projects/acme/demo",
		RemoteURL:    "https://github.com/acme/demo.git",
		Branch:       "main",
		Cloned:       true,
	}, nil
}

func (f *fakeClonerProj) EnsureRepo(ctx context.Context, projectRef string, _ string) (*contracts.ProjectIdentity, error) {
	return f.ResolveIdentity(ctx, projectRef)
}

type testDaemonGitHubFake struct {
	mu            sync.Mutex
	hits          atomic.Int32
	appID         int64
	appSlug       string
	botUserID     int64
	installRepos  map[string]int64
	mintedToken   string
	validPAT      string
	userLogin     string
	userID        int64
	userName      string
	signingPubKey string
	rejectAll     bool
}

func newTestDaemonGitHubServer(t *testing.T, fk *testDaemonGitHubFake) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fk.hits.Add(1)
		authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
		// §6.1 conformance: reject App JWT on /users/* with 401 just like real api.github.com.
		if strings.HasPrefix(r.URL.Path, "/users/") && strings.HasPrefix(authHdr, "Bearer eyJ") {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
			return
		}

		fk.mu.Lock()
		defer fk.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fk.rejectAll {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Revoked credentials"}`))
			return
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			if !strings.HasPrefix(authHdr, "Bearer eyJ") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":%d,"slug":%q}`, fk.appID, fk.appSlug)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/") && strings.HasSuffix(r.URL.Path, "/installation"):
			if !strings.HasPrefix(authHdr, "Bearer eyJ") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			slug := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/repos/"), "/installation"))
			instID, ok := fk.installRepos[slug]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"Not Found"}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":%d}`, instID)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/app/installations/") && strings.HasSuffix(r.URL.Path, "/access_tokens"):
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"token":%q,"expires_at":"2099-01-01T00:00:00Z"}`, fk.mintedToken)
		case r.Method == http.MethodGet && r.URL.Path == "/users/"+fk.appSlug+"[bot]":
			_, _ = fmt.Fprintf(w, `{"id":%d,"login":%q}`, fk.botUserID, fk.appSlug+"[bot]")
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			if fk.validPAT == "" || authHdr != "Bearer "+fk.validPAT {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":%d,"login":%q,"name":%q}`, fk.userID, fk.userLogin, fk.userName)
		case r.Method == http.MethodGet && r.URL.Path == "/users/"+fk.userLogin+"/ssh_signing_keys":
			if fk.signingPubKey == "" {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_, _ = fmt.Fprintf(w, `[{"id":1,"key":%q}]`, fk.signingPubKey)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

type testDaemonKeyBundle struct{ rsaPEM, edPEM, edPub string }

var testDaemonKeysOnce = sync.OnceValue(func() testDaemonKeyBundle {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	rsaPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	}))

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		panic(err)
	}
	edPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: pkcs8,
	}))
	var blob bytes.Buffer
	writePart := func(b []byte) {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(b)))
		blob.Write(l[:])
		blob.Write(b)
	}
	writePart([]byte("ssh-ed25519"))
	writePart(pub)
	edPubLine := "ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob.Bytes())
	return testDaemonKeyBundle{rsaPEM: rsaPEM, edPEM: edPEM, edPub: edPubLine}
})

func TestWiring_ProjectTokenResolver(t *testing.T) {
	ctx := context.Background()
	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	kb := testDaemonKeysOnce()
	rsaPEM := kb.rsaPEM

	fk := &testDaemonGitHubFake{
		appID:        123456,
		appSlug:      "acme-agent",
		botUserID:    4242,
		installRepos: map[string]int64{"acme/private-app": 701},
		mintedToken:  "ghs_wiredAppCloneTok777",
	}
	ghSrv := newTestDaemonGitHubServer(t, fk)
	t.Setenv("ADO_GITHUB_API_BASE", ghSrv.URL)

	cfg, err := loadDaemonRuntimeConfig()
	if err != nil {
		t.Fatalf("loadDaemonRuntimeConfig failed: %v", err)
	}
	cfg.ProjectsRoot = projectsRoot
	cfg.StateDir = stateDir

	handlers, err := buildDaemonHandlers(*cfg)
	if err != nil {
		t.Fatalf("buildDaemonHandlers failed: %v", err)
	}
	cloner, ok := handlers.Project.(contracts.ProjectCloner)
	if !ok {
		t.Fatalf("expected handlers.Project to implement contracts.ProjectCloner")
	}

	// 1. Nil Profile on MethodProjectClone fails fast with ERR_IDENTITY_MISSING before cloning.
	rawNoProf, _ := json.Marshal(contracts.ProjectCloneRequest{Repo: "acme/private-app"})
	_, ipcErr := dispatchIPC(ctx, ctx, handlers, contracts.IPCRequest{
		Method:  contracts.MethodProjectClone,
		Payload: rawNoProf,
	})
	if !contracts.IsCode(ipcErr, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ERR_IDENTITY_MISSING on MethodProjectClone without Profile, got %v", ipcErr)
	}

	// 2. App RAM profile fails fast with ERR_RAM_LOCKED when key is locked.
	appProf := &contracts.ProjectProfile{
		Version:      1,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		GitUserName:  "acme-agent[bot]",
		GitUserEmail: "4242+acme-agent[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceRAM,
		SecretKey:    "acme-ram-key",
	}
	_, cloneErr := cloner.Clone(ctx, contracts.ProjectCloneRequest{
		Repo:    "acme/private-app",
		Profile: appProf,
	})
	if !contracts.IsCode(cloneErr, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED from wired profile token resolver, got %v", cloneErr)
	}
	if ee, ok := contracts.AsEngineError(cloneErr); !ok || ee.Key != "acme-ram-key" {
		t.Fatalf("expected Key=acme-ram-key on ERR_RAM_LOCKED, got %+v", ee)
	}

	// 3. MethodAuthUnlock accepts Key + optional Project together and unlocks RAM secret.
	localProj := filepath.Join(projectsRoot, "acme", "status-demo")
	if err := os.MkdirAll(localProj, 0o755); err != nil {
		t.Fatal(err)
	}
	idLocal, err := handlers.Project.ResolveIdentity(ctx, localProj)
	if err != nil {
		t.Fatal(err)
	}
	missingKeyPayload, _ := json.Marshal(contracts.AuthUnlockRequest{Project: localProj, Kind: contracts.SecretKindForge, Token: rsaPEM})
	if _, mErr := dispatchIPC(ctx, ctx, handlers, contracts.IPCRequest{Method: contracts.MethodAuthUnlock, Payload: missingKeyPayload}); !contracts.IsCode(mErr, contracts.ErrIdentityMissing) || handlers.Auth.IsRAMUnlocked(contracts.SecretKindForge, idLocal.ProjectKey) {
		t.Fatalf("expected MethodAuthUnlock without Key to fail with ERR_IDENTITY_MISSING without unlocking ProjectKey, got %v", mErr)
	}
	unlockPayload, _ := json.Marshal(contracts.AuthUnlockRequest{
		Key:     "acme-ram-key",
		Project: localProj,
		Kind:    contracts.SecretKindForge,
		Token:   rsaPEM,
	})
	uAny, uErr := dispatchIPC(ctx, ctx, handlers, contracts.IPCRequest{
		Method:  contracts.MethodAuthUnlock,
		Payload: unlockPayload,
	})
	if uErr != nil {
		t.Fatalf("MethodAuthUnlock with Key+Project failed: %v", uErr)
	}
	uResp, ok := uAny.(*contracts.AuthUnlockResponse)
	if !ok || uResp.Key != "acme-ram-key" || uResp.ProjectKey == "" {
		t.Fatalf("unexpected AuthUnlockResponse: %#v", uAny)
	}

	// 4. Unlocked App RAM profile mints installation token via ADO_GITHUB_API_BASE and clones local git HTTP remote.
	if gitBackend, bErr := exec.LookPath("git"); bErr == nil && gitBackend != "" {
		remoteRoot := t.TempDir()
		bareDir := filepath.Join(remoteRoot, "acme", "private-app.git")
		if err := os.MkdirAll(bareDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, gErr := exec.Command("git", "-C", bareDir, "init", "--bare", "-b", "main").CombinedOutput(); gErr != nil {
			t.Fatalf("git init bare: %v (%s)", gErr, string(out))
		}
		cgiPathOut, cErr := exec.Command("git", "--exec-path").Output()
		if cErr == nil {
			backendBin := filepath.Join(strings.TrimSpace(string(cgiPathOut)), "git-http-backend")
			if _, stErr := os.Stat(backendBin); stErr == nil {
				wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+fk.mintedToken))
				gitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Authorization") != wantAuth {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					(&cgi.Handler{
						Path: backendBin,
						Env:  []string{"GIT_PROJECT_ROOT=" + remoteRoot, "GIT_HTTP_EXPORT_ALL=1"},
					}).ServeHTTP(w, r)
				}))
				t.Cleanup(gitSrv.Close)

				clonePayload, _ := json.Marshal(contracts.ProjectCloneRequest{
					Repo:    gitSrv.URL + "/acme/private-app.git",
					Profile: appProf,
				})
				cAny, cErr := dispatchIPC(ctx, ctx, handlers, contracts.IPCRequest{
					Method:  contracts.MethodProjectClone,
					Payload: clonePayload,
				})
				if cErr != nil {
					t.Fatalf("MethodProjectClone via wired ADO_GITHUB_API_BASE failed: %v", cErr)
				}
				cResp, ok := cAny.(*contracts.ProjectCloneResponse)
				if !ok || !cResp.Cloned {
					t.Fatalf("expected Cloned=true, got %#v", cAny)
				}
			}
		}
	}

	// 5. MethodStatus forwards StatusRequest.Profile via WithProfileAuth to Operator.PoolStatus.
	stPayload, _ := json.Marshal(contracts.StatusRequest{
		Project: localProj,
		Profile: appProf,
	})
	stAny, stErr := dispatchIPC(ctx, ctx, handlers, contracts.IPCRequest{
		Method:  contracts.MethodStatus,
		Payload: stPayload,
	})
	if stErr != nil {
		t.Fatalf("MethodStatus with Profile failed: %v", stErr)
	}
	poolSt, ok := stAny.(*contracts.PoolStatusV1)
	if !ok || len(poolSt.Projects) != 1 || poolSt.Projects[0].AuthMode != contracts.AuthModeApp || poolSt.Projects[0].SecretKey != "acme-ram-key" || !poolSt.Projects[0].RAMUnlocked {
		t.Fatalf("unexpected MethodStatus v3 project telemetry: %#v", stAny)
	}
}

func TestIPCSubcommand_ForwardingAndSocketFlag(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain sockets tested in Linux container")
	}

	opMock := &fakeOpSvc{quotas: map[string]int{"alice": 2}}
	handlers := &DaemonHandlers{
		Operator: opMock,
		Project:  fakeProj{},
	}
	sockPath := startTestIPCServer(t, handlers)

	pr, pw := io.Pipe()
	type result struct {
		code int
		err  error
	}
	resCh := make(chan result, 1)
	var out, errOut bytes.Buffer
	go func() {
		code, err := runCLIWithClient(context.Background(), []string{
			"ipc", "--socket", sockPath,
		}, nil, pr, &out, &errOut)
		resCh <- result{code: code, err: err}
	}()

	if _, err := io.WriteString(pw, `{"method":"status","request_id":"req-42","payload":{"project":"acme/demo"}}`+"\n"); err != nil {
		t.Fatal(err)
	}

	var res result
	select {
	case res = <-resCh:
	case <-time.After(2 * time.Second):
		_ = pw.Close()
		t.Fatal("timed out waiting for ipc subcommand response")
	}
	_ = pw.Close()

	if res.err != nil || res.code != 0 {
		t.Fatalf("ipc forwarding failed: code=%d err=%v stderr=%q stdout=%q", res.code, res.err, errOut.String(), out.String())
	}
	if opMock.lastFilter != "deadbeef" {
		t.Fatalf("expected resolved project filter deadbeef, got %q", opMock.lastFilter)
	}
	var ipcResp contracts.IPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &ipcResp); err != nil {
		t.Fatalf("unmarshal IPCResponse failed: %v (raw=%q)", err, out.String())
	}
	if !ipcResp.OK || ipcResp.RequestID != "req-42" {
		t.Fatalf("unexpected IPCResponse: %+v", ipcResp)
	}
	var pool contracts.PoolStatusV1
	if err := json.Unmarshal(ipcResp.Payload, &pool); err != nil {
		t.Fatalf("unmarshal PoolStatusV1 payload failed: %v", err)
	}
	if pool.HolderQuotas["alice"] != 2 {
		t.Fatalf("unexpected pool payload: %+v", pool)
	}
}

func TestIPCSubcommand_StructuredErrors(t *testing.T) {
	missingSock := filepath.Join(t.TempDir(), "does-not-exist.sock")

	// 1. Missing socket -> structured JSON IPCResponse with OK: false
	var out, errOut bytes.Buffer
	code, err := runCLIWithClient(context.Background(), []string{
		"ipc", "--socket", missingSock,
	}, nil, strings.NewReader(`{"method":"status","request_id":"req-missing"}`+"\n"), &out, &errOut)
	if err != nil || code != 1 {
		t.Fatalf("expected code=1 err=nil on missing socket, got code=%d err=%v", code, err)
	}
	var resp contracts.IPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("expected structured JSON IPCResponse on stdout, got %q (err=%v)", out.String(), err)
	}
	if resp.OK || resp.RequestID != "req-missing" || resp.Error == nil || resp.Error.Code != contracts.ErrInternal {
		t.Fatalf("unexpected missing socket IPCResponse: %+v", resp)
	}

	// 2. Invalid JSON on stdin -> structured JSON IPCResponse with ErrInvalidArgument
	out.Reset()
	code, err = runCLIWithClient(context.Background(), []string{
		"ipc", "--socket", missingSock,
	}, nil, strings.NewReader("{not-json\n"), &out, &errOut)
	if err != nil || code != 1 {
		t.Fatalf("expected code=1 err=nil on decode error, got code=%d err=%v", code, err)
	}
	resp = contracts.IPCResponse{}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("expected structured JSON IPCResponse on decode error, got %q (err=%v)", out.String(), err)
	}
	if resp.OK || resp.Error == nil || resp.Error.Code != contracts.ErrInvalidArgument {
		t.Fatalf("unexpected decode error IPCResponse: %+v", resp)
	}

	// 3. Empty stdin -> structured JSON IPCResponse with ErrInvalidArgument
	out.Reset()
	code, err = runCLIWithClient(context.Background(), []string{
		"ipc", "--socket", missingSock,
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 1 {
		t.Fatalf("expected code=1 err=nil on empty stdin, got code=%d err=%v", code, err)
	}
	resp = contracts.IPCResponse{}
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("expected structured JSON IPCResponse on empty stdin, got %q (err=%v)", out.String(), err)
	}
	if resp.OK || resp.Error == nil || resp.Error.Code != contracts.ErrInvalidArgument {
		t.Fatalf("unexpected empty stdin IPCResponse: %+v", resp)
	}
}

func TestIPCSubcommand_CallerLifelineStdinEOF(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain sockets tested in Linux container")
	}

	leaseMock := &fakeLeaseMgr{
		blockAcquire: make(chan struct{}),
		acquireCtxCh: make(chan context.Context, 1),
	}
	sockPath := startTestIPCServer(t, &DaemonHandlers{Lease: leaseMock})

	pr, pw := io.Pipe()
	type result struct {
		code int
		err  error
	}
	resCh := make(chan result, 1)
	var out, errOut bytes.Buffer
	go func() {
		code, err := runCLIWithClient(context.Background(), []string{
			"ipc", "--socket", sockPath,
		}, nil, pr, &out, &errOut)
		resCh <- result{code: code, err: err}
	}()

	if _, err := io.WriteString(pw, `{"method":"acquire","request_id":"req-life","payload":{"holder":"h1","wait":true}}`+"\n"); err != nil {
		t.Fatal(err)
	}

	var serverReqCtx context.Context
	select {
	case serverReqCtx = <-leaseMock.acquireCtxCh:
	case <-time.After(2 * time.Second):
		_ = pw.Close()
		t.Fatal("timed out waiting for daemon acquire handler")
	}

	// Closing stdin must immediately close the Unix socket and cancel the daemon request context.
	_ = pw.Close()

	select {
	case <-serverReqCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected daemon request context to cancel immediately on ipc stdin EOF")
	}

	var res result
	select {
	case res = <-resCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected ipc subcommand to return after stdin EOF")
	}
	if res.err != nil || res.code != 1 {
		t.Fatalf("expected code=1 err=nil on Caller Lifeline EOF, got code=%d err=%v", res.code, res.err)
	}
	var resp contracts.IPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("expected structured JSON IPCResponse on EOF cancel, got %q (err=%v)", out.String(), err)
	}
	if resp.OK || resp.RequestID != "req-life" || resp.Error == nil || resp.Error.Code != contracts.ErrCallerCancelled {
		t.Fatalf("unexpected Caller Lifeline IPCResponse: %+v", resp)
	}
}

func TestProjectClone_DaemonAndCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix domain sockets tested in Linux container")
	}

	projMock := &fakeClonerProj{}
	sockPath := startTestIPCServer(t, &DaemonHandlers{
		Project: projMock,
	})
	t.Setenv("DEVCONTAINER_ORCHESTRATOR_SOCKET", sockPath)

	var missOut, missErr bytes.Buffer
	if missCode, mErr := runCLIWithClient(context.Background(), []string{
		"project_clone", "--repo", "acme/demo", "--json",
	}, nil, strings.NewReader(""), &missOut, &missErr); missCode == 0 || !contracts.IsCode(mErr, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ERR_IDENTITY_MISSING without profile, got code=%d err=%v", missCode, mErr)
	}

	var out, errOut bytes.Buffer
	code, err := runCLIWithClient(context.Background(), []string{
		"project_clone", "--repo", "acme/demo",
		"--auth", "app", "--app-id", "123456",
		"--git-user-name", "demo[bot]",
		"--git-user-email", "1+demo[bot]@users.noreply.github.com",
		"--secret-source", "ram", "--secret-key", "demo-key",
		"--json",
	}, nil, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("project clone failed: code=%d err=%v", code, err)
	}
	if projMock.lastClone.Repo != "acme/demo" {
		t.Fatalf("unexpected ProjectCloneRequest: %+v", projMock.lastClone)
	}
	var resp contracts.ProjectCloneResponse
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal ProjectCloneResponse failed: %v (raw=%q)", err, out.String())
	}
	if !resp.Cloned || resp.RepoRoot != "/projects/acme/demo" || resp.Branch != "main" {
		t.Fatalf("unexpected ProjectCloneResponse: %+v", resp)
	}
}

func TestAcquireCLI_ConfigSourceAndRemoteHint(t *testing.T) {
	client := &noopEngineClient{}
	ctx := context.Background()

	for _, mode := range []contracts.ConfigSourceMode{
		contracts.ConfigSourceAuto,
		contracts.ConfigSourceLocal,
		contracts.ConfigSourceRemote,
	} {
		var out, errOut bytes.Buffer
		code, err := runCLIWithClient(ctx, []string{
			"acquire", "--holder", "alice/chat-1", "--project", "acme/demo",
			"--config-source", strings.ToUpper(string(mode)),
			"--remote-hint", "https://github.com/acme/demo.git",
		}, client, strings.NewReader(""), &out, &errOut)
		if err != nil || code != 0 {
			t.Fatalf("acquire --config-source=%s failed: code=%d err=%v", mode, code, err)
		}
		if client.lastMethod != contracts.MethodAcquire {
			t.Fatalf("expected MethodAcquire, got %q", client.lastMethod)
		}
		req, ok := client.lastReq.(contracts.AcquireRequest)
		if !ok {
			t.Fatalf("expected AcquireRequest, got %T", client.lastReq)
		}
		if req.ConfigSource != mode || req.ProjectRemoteHint != "https://github.com/acme/demo.git" {
			t.Fatalf("unexpected AcquireRequest for mode=%s: %+v", mode, req)
		}
	}

	var out, errOut bytes.Buffer
	code, err := runCLIWithClient(ctx, []string{
		"acquire", "--holder", "alice/chat-1", "--config-source", "invalid-mode",
	}, client, strings.NewReader(""), &out, &errOut)
	if code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for invalid --config-source, got code=%d err=%v", code, err)
	}
}

func TestDaemon_MethodProfileInit_AppAndToken(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	kb := testDaemonKeysOnce()
	rsaPEM, edPEM, edPub := kb.rsaPEM, kb.edPEM, kb.edPub

	fk := &testDaemonGitHubFake{
		appID:         123456,
		appSlug:       "demo-app",
		botUserID:     4242,
		installRepos:  map[string]int64{"acme/demo-app": 991},
		mintedToken:   "ghs_profileInitTok111",
		validPAT:      "ghp_validPatForInit999",
		userLogin:     "alice-agent",
		userID:        777,
		userName:      "Alice Agent",
		signingPubKey: edPub,
	}
	ghSrv := newTestDaemonGitHubServer(t, fk)
	authMgr := auth.New(auth.Config{
		StateDir:         stateDir,
		GitHubAPIBaseURL: ghSrv.URL,
	})
	projRoot := t.TempDir()
	projMgr := project.NewManager(projRoot, stateDir)
	cfgStub := &stubProfileInitConfigLoader{}
	h := &DaemonHandlers{
		ProjectsRoot: projRoot,
		StateDir:     stateDir,
		Project:      projMgr,
		Auth:         authMgr,
		ConfigLoader: cfgStub,
	}

	// 1. MethodProfileInit in app+file mode resolves uncloned Project slug/URL when TargetRepos is empty.
	uninstBytes, _ := json.Marshal(contracts.ProfileInitRequest{
		Project:      "acme/uninstalled-app",
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		SecretSource: contracts.SecretSourceFile,
		SecretFile:   "secrets/app.pem",
		Credentials:  &contracts.EphemeralCredentials{ForgeSecret: rsaPEM},
	})
	if _, uErr := dispatchIPC(ctx, ctx, h, contracts.IPCRequest{
		Method:  contracts.MethodProfileInit,
		Payload: uninstBytes,
	}); uErr == nil {
		t.Fatalf("expected uncloned uninstalled Project slug to fail MethodProfileInit installation check")
	}

	appReqBytes, _ := json.Marshal(contracts.ProfileInitRequest{
		Project:      "acme/demo-app",
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		SecretSource: contracts.SecretSourceFile,
		SecretFile:   "secrets/app.pem",
		Credentials:  &contracts.EphemeralCredentials{ForgeSecret: rsaPEM},
	})
	appOut, err := dispatchIPC(ctx, ctx, h, contracts.IPCRequest{
		Method:  contracts.MethodProfileInit,
		Payload: appReqBytes,
	})
	if err != nil {
		t.Fatalf("MethodProfileInit(app uncloned slug) failed: %v", err)
	}
	appResp, ok := appOut.(*contracts.ProfileInitResponse)
	if !ok || appResp.Profile.GitUserName != "demo-app[bot]" || appResp.Profile.GitUserEmail != "4242+demo-app[bot]@users.noreply.github.com" || appResp.VerifiedDatabaseID != 4242 {
		t.Fatalf("unexpected app ProfileInitResponse: %#v", appOut)
	}

	// 1b. Cloned Project with ConfigLoader AdditionalRepos verifies secondary repo installation too.
	clonedDir := filepath.Join(projRoot, "cloned-demo")
	if err := os.MkdirAll(filepath.Join(clonedDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clonedDir, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/acme/demo-app.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := projMgr.ResolveIdentity(ctx, clonedDir); err != nil {
		t.Fatal(err)
	}
	cfgStub.extra = []contracts.AdditionalRepoSpec{{RepoSlug: "acme/extra-repo"}}
	clonedBytes, _ := json.Marshal(contracts.ProfileInitRequest{
		Project:      clonedDir,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		SecretSource: contracts.SecretSourceFile,
		SecretFile:   "secrets/app.pem",
		Credentials:  &contracts.EphemeralCredentials{ForgeSecret: rsaPEM},
	})
	if _, cErr := dispatchIPC(ctx, ctx, h, contracts.IPCRequest{
		Method:  contracts.MethodProfileInit,
		Payload: clonedBytes,
	}); cErr == nil {
		t.Fatalf("expected missing AdditionalRepos installation to fail MethodProfileInit")
	}
	fk.mu.Lock()
	fk.installRepos["acme/extra-repo"] = 992
	fk.mu.Unlock()
	if _, cErr := dispatchIPC(ctx, ctx, h, contracts.IPCRequest{
		Method:  contracts.MethodProfileInit,
		Payload: clonedBytes,
	}); cErr != nil {
		t.Fatalf("expected installed AdditionalRepos to pass MethodProfileInit, got %v", cErr)
	}

	// 2. MethodProfileInit in token+file mode auto-discovers name/noreply email and verifies SSH signing key.
	tokReqBytes, _ := json.Marshal(contracts.ProfileInitRequest{
		Auth:          contracts.AuthModeToken,
		SecretSource:  contracts.SecretSourceFile,
		SecretFile:    "secrets/pat.token",
		SigningSource: contracts.SigningSourceFile,
		SigningFile:   "secrets/id_ed25519",
		Credentials: &contracts.EphemeralCredentials{
			ForgeSecret:       "ghp_validPatForInit999",
			SigningPrivateKey: edPEM,
		},
	})
	tokOut, err := dispatchIPC(ctx, ctx, h, contracts.IPCRequest{
		Method:  contracts.MethodProfileInit,
		Payload: tokReqBytes,
	})
	if err != nil {
		t.Fatalf("MethodProfileInit(token) failed: %v", err)
	}
	tokResp, ok := tokOut.(*contracts.ProfileInitResponse)
	if !ok || tokResp.Profile.GitUserName != "Alice Agent" || tokResp.Profile.GitUserEmail != "777+alice-agent@users.noreply.github.com" || tokResp.VerifiedLogin != "alice-agent" {
		t.Fatalf("unexpected token ProfileInitResponse: %#v", tokOut)
	}

	// 3. Unregistered SSH signing key fails MethodProfileInit with ERR_IDENTITY_MISMATCH.
	fk.mu.Lock()
	fk.signingPubKey = ""
	fk.mu.Unlock()
	_, err = dispatchIPC(ctx, ctx, h, contracts.IPCRequest{
		Method:  contracts.MethodProfileInit,
		Payload: tokReqBytes,
	})
	if !contracts.IsCode(err, contracts.ErrIdentityMismatch) {
		t.Fatalf("expected ERR_IDENTITY_MISMATCH when SSH signing key absent on GitHub, got %v", err)
	}
}

func TestDoctorChecks_ProfileBackedRepo(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	projDir := t.TempDir()
	kb := testDaemonKeysOnce()
	rsaPEM := kb.rsaPEM

	if err := os.MkdirAll(filepath.Join(projDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	gitCfg := "[remote \"origin\"]\n\turl = https://github.com/acme/demo.git\n"
	if err := os.WriteFile(filepath.Join(projDir, ".git", "config"), []byte(gitCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	var curMu sync.Mutex
	curTime := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		curMu.Lock()
		defer curMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		curMu.Lock()
		curTime = curTime.Add(d)
		curMu.Unlock()
	}

	fk := &testDaemonGitHubFake{
		appID:        123456,
		appSlug:      "acme-bot",
		botUserID:    555,
		installRepos: map[string]int64{"acme/demo": 801},
		mintedToken:  "ghs_doctorInstallTok555",
	}
	ghSrv := newTestDaemonGitHubServer(t, fk)
	authMgr := auth.New(auth.Config{
		StateDir:         stateDir,
		GitHubAPIBaseURL: ghSrv.URL,
		Now:              nowFn,
	})
	h := &DaemonHandlers{
		StateDir: stateDir,
		Project:  fakeProj{},
		Auth:     authMgr,
	}

	findCheck := func(resp *contracts.DoctorResponse, name string) (contracts.DoctorCheck, bool) {
		for _, c := range resp.Checks {
			if c.Name == name {
				return c, true
			}
		}
		return contracts.DoctorCheck{}, false
	}

	// 1. ProfileLoadError surfaces auth_profile fail with exact DoctorCheck.Code and Hint.
	resp := runDoctorChecks(ctx, h, contracts.DoctorRequest{
		Project: projDir,
		ProfileLoadError: contracts.NewError(contracts.ErrInvalidArgument, "profile.json has unknown field").
			WithHint("Fix profile.json schema."),
	})
	chk, ok := findCheck(resp, "auth_profile")
	if resp.OK || !ok || chk.Status != "fail" || chk.Code != contracts.ErrInvalidArgument || !strings.Contains(chk.Hint, "Fix profile.json") {
		t.Fatalf("expected auth_profile fail with ERR_INVALID_ARGUMENT, got resp.OK=%v ok=%v chk=%+v", resp.OK, ok, chk)
	}

	// 2. Missing profile (Profile == nil, ProfileLoadError == nil) fails auth_profile with Code=ERR_IDENTITY_MISSING.
	resp = runDoctorChecks(ctx, h, contracts.DoctorRequest{Project: projDir})
	chk, ok = findCheck(resp, "auth_profile")
	if resp.OK || !ok || chk.Status != "fail" || chk.Code != contracts.ErrIdentityMissing {
		t.Fatalf("expected auth_profile fail with ERR_IDENTITY_MISSING, got resp.OK=%v ok=%v chk=%+v", resp.OK, ok, chk)
	}

	// 3. Locked RAM key fails auth_profile with Code=ERR_RAM_LOCKED and auth-unlock hint.
	appProf := &contracts.ProjectProfile{
		Version:      1,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		GitUserName:  "acme-bot[bot]",
		GitUserEmail: "555+acme-bot[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceRAM,
		SecretKey:    "acme-key",
	}
	resp = runDoctorChecks(ctx, h, contracts.DoctorRequest{Project: projDir, Profile: appProf})
	chk, ok = findCheck(resp, "auth_profile")
	if resp.OK || !ok || chk.Status != "fail" || chk.Code != contracts.ErrRAMLocked || !strings.Contains(chk.Hint, "auth-unlock --key acme-key") {
		t.Fatalf("expected auth_profile fail with ERR_RAM_LOCKED, got resp.OK=%v ok=%v chk=%+v", resp.OK, ok, chk)
	}

	// 4. Unlock RAM key -> doctor verifies against GitHub API and caches for 15m.
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "acme-key", rsaPEM); err != nil {
		t.Fatal(err)
	}
	fk.hits.Store(0)
	resp = runDoctorChecks(ctx, h, contracts.DoctorRequest{Project: projDir, Profile: appProf})
	chk, ok = findCheck(resp, "auth_profile")
	if !ok || chk.Status != "ok" || fk.hits.Load() == 0 {
		t.Fatalf("expected auth_profile ok after live verification, got ok=%v chk=%+v hits=%d", ok, chk, fk.hits.Load())
	}

	// 5. Revoke GitHub credentials: cached doctor at +14m59s hits cache ("ok"), while doctor --live bypasses cache and returns Code=ERR_IDENTITY_MISMATCH.
	fk.mu.Lock()
	fk.rejectAll = true
	fk.mu.Unlock()
	advance(14*time.Minute + 59*time.Second)
	hitsBeforeCached := fk.hits.Load()

	respCached := runDoctorChecks(ctx, h, contracts.DoctorRequest{Project: projDir, Profile: appProf, Live: false})
	chkCached, ok := findCheck(respCached, "auth_profile")
	if !ok || chkCached.Status != "ok" || fk.hits.Load() != hitsBeforeCached {
		t.Fatalf("expected 14m59s cached doctor hit without HTTP call, got ok=%v chk=%+v hits=%d->%d", ok, chkCached, hitsBeforeCached, fk.hits.Load())
	}

	respLive := runDoctorChecks(ctx, h, contracts.DoctorRequest{Project: projDir, Profile: appProf, Live: true})
	chkLive, ok := findCheck(respLive, "auth_profile")
	if respLive.OK || !ok || chkLive.Status != "fail" || chkLive.Code != contracts.ErrIdentityMismatch {
		t.Fatalf("expected doctor --live to bypass cache and return ERR_IDENTITY_MISMATCH, got resp.OK=%v ok=%v chk=%+v", respLive.OK, ok, chkLive)
	}

	// 6. Advance past 15m TTL (+2s -> 15m01s total): cached doctor now misses cache and reports Code=ERR_IDENTITY_MISMATCH.
	advance(2 * time.Second)
	respExpired := runDoctorChecks(ctx, h, contracts.DoctorRequest{Project: projDir, Profile: appProf, Live: false})
	chkExpired, ok := findCheck(respExpired, "auth_profile")
	if respExpired.OK || !ok || chkExpired.Status != "fail" || chkExpired.Code != contracts.ErrIdentityMismatch {
		t.Fatalf("expected 15m01s expired cache doctor to return ERR_IDENTITY_MISMATCH, got resp.OK=%v ok=%v chk=%+v", respExpired.OK, ok, chkExpired)
	}
}

func TestContractParity_ActionSpecAndCLIFlags(t *testing.T) {
	actions := agentapi.Actions()
	if len(actions) != 23 {
		t.Fatalf("expected 23 agent actions, got %d", len(actions))
	}
	if ro := agentapi.ActionsForMode(true); len(ro) != 8 {
		t.Fatalf("expected 8 read-only agent actions, got %d", len(ro))
	}

	forbiddenFlags := []string{"socket", "lease-token", "old-text", "new-text", "operator"}

	for _, spec := range actions {
		fsFlags, _, flagToParam, _, _ := buildAgentFlagSet(spec)

		// Every ParamSpec must be bound to its primary CLI flag and all aliases.
		for _, p := range spec.Params {
			primary := p.PrimaryCLIFlag()
			if fsFlags.Lookup(primary) == nil {
				t.Fatalf("action %q missing primary CLI flag --%s for param %q", spec.Name, primary, p.Name)
			}
			if flagToParam[primary] != p.Name {
				t.Fatalf("action %q flag --%s mapped to %q, want %q", spec.Name, primary, flagToParam[primary], p.Name)
			}
			for _, alias := range p.CLIAliases {
				if fsFlags.Lookup(alias) == nil {
					t.Fatalf("action %q missing alias CLI flag --%s for param %q", spec.Name, alias, p.Name)
				}
			}
		}

		// Every agent action must support --json and reject forbidden flags.
		if fsFlags.Lookup("json") == nil {
			t.Fatalf("action %q missing --json flag", spec.Name)
		}
		for _, bad := range forbiddenFlags {
			if fsFlags.Lookup(bad) != nil {
				t.Fatalf("action %q must NOT expose forbidden CLI flag --%s", spec.Name, bad)
			}
		}

		// InputSchema properties must match ActionSpec.Params 1:1.
		schema := spec.InputSchema()
		props, _ := schema["properties"].(map[string]any)
		if len(props) != len(spec.Params) {
			t.Fatalf("action %q schema properties=%d != params=%d", spec.Name, len(props), len(spec.Params))
		}
	}

	// Verify stable error codes contract.
	codeSet := map[contracts.ErrorCode]bool{}
	for _, c := range agentapi.StableErrorCodes() {
		codeSet[c] = true
	}
	for _, req := range []contracts.ErrorCode{
		contracts.ErrDevcontainerMissing,
		contracts.ErrRAMLocked,
		contracts.ErrIdentityMissing,
		contracts.ErrIdentityMismatch,
		contracts.ErrIdentityDrift,
		contracts.ErrForeignSession,
		contracts.ErrSlotBusy,
		contracts.ErrCASMismatch,
		contracts.ErrHolderForbidden,
		contracts.ErrInvalidArgument,
	} {
		if !codeSet[req] {
			t.Fatalf("missing stable error code %q", req)
		}
	}
}

func TestAgentCLI_ForbiddenFlagsAndExplicitSlot(t *testing.T) {
	client := &noopEngineClient{}
	ctx := context.Background()

	// --socket and --lease-token rejected on agent commands
	for _, args := range [][]string{
		{"status", "--socket", "/tmp/evil.sock"},
		{"acquire", "--holder", "alice", "--socket", "/tmp/evil.sock"},
		{"exec", "--slot", "s1", "--lease-token", "tok", "--", "ls"},
		{"write", "--slot", "s1", "--socket", "/tmp/evil.sock", "--path", "a.txt", "--content", "x"},
	} {
		var out, errOut bytes.Buffer
		code, err := runCLIWithClient(ctx, args, client, strings.NewReader(""), &out, &errOut)
		if code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("args=%v expected ErrInvalidArgument, got code=%d err=%v", args, code, err)
		}
	}

	// Explicit --slot required on read/glob/grep/diff/get/write/edit/put/exec/park/release
	slotRequiredCases := [][]string{
		{"read", "--path", "README.md"},
		{"glob", "--pattern", "*.go"},
		{"grep", "--pattern", "func"},
		{"diff"},
		{"get", "--path", "bin.dat"},
		{"write", "--path", "a.txt", "--content", "hi"},
		{"edit", "--path", "a.txt", "--expected-sha256", "abc", "--target", "x", "--replacement", "y"},
		{"put", "--path", "a.bin", "--data-b64", "YWJj"},
		{"exec", "--", "ls"},
		{"park", "--holder", "alice"},
		{"release", "--holder", "alice"},
	}
	for _, args := range slotRequiredCases {
		var out, errOut bytes.Buffer
		code, err := runCLIWithClient(ctx, args, client, strings.NewReader(""), &out, &errOut)
		if code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("args=%v expected ErrInvalidArgument without --slot, got code=%d err=%v", args, code, err)
		}
	}
}

func TestAgentCLI_SafeContentTransfer(t *testing.T) {
	client := &noopEngineClient{}
	ctx := context.Background()

	special := "line1 \"quotes\" 'single' $VAR > /dev/null\nline2\tback\\slash\n"

	// 1. write --content-b64
	var out, errOut bytes.Buffer
	b64 := base64.StdEncoding.EncodeToString([]byte(special))
	code, err := runCLIWithClient(ctx, []string{
		"write", "--slot", "s1", "--session", "sess-1", "--path", "script.sh", "--content-b64", b64, "--json",
	}, client, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("write --content-b64 failed: code=%d err=%v", code, err)
	}
	req := client.lastReq.(contracts.SlotFSRequest)
	if req.Op != contracts.FSOpWrite || req.SlotID != "s1" || req.SessionID != "sess-1" || req.Content != special {
		t.Fatalf("unexpected write --content-b64 req: %+v", req)
	}

	// 2. write --stdin
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"write", "--slot", "s1", "--session", "sess-1", "--path", "script.sh", "--stdin",
	}, client, strings.NewReader(special), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("write --stdin failed: code=%d err=%v", code, err)
	}
	req = client.lastReq.(contracts.SlotFSRequest)
	if req.Content != special {
		t.Fatalf("unexpected write --stdin content: %q", req.Content)
	}

	// 3. edit --patch-b64 (single target/replacement)
	out.Reset()
	singlePatch, _ := json.Marshal(map[string]any{"target": "old $X > a", "replacement": special})
	code, err = runCLIWithClient(ctx, []string{
		"edit", "--slot", "s1", "--session", "sess-1", "--path", "f.go", "--expected-sha256", "deadbeef",
		"--patch-b64", base64.StdEncoding.EncodeToString(singlePatch),
	}, client, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("edit --patch-b64 single failed: code=%d err=%v", code, err)
	}
	req = client.lastReq.(contracts.SlotFSRequest)
	if req.Op != contracts.FSOpEdit || req.EditTarget != "old $X > a" || req.Replacement != special || req.ExpectedSHA256 != "deadbeef" {
		t.Fatalf("unexpected edit single req: %+v", req)
	}

	// 4. edit --patch-b64 (batch edits)
	out.Reset()
	batchPatch, _ := json.Marshal(map[string]any{
		"edits": []map[string]string{
			{"target": "a", "replacement": "b"},
			{"target": "c", "replacement": special},
		},
	})
	code, err = runCLIWithClient(ctx, []string{
		"edit", "--slot", "s1", "--session", "sess-1", "--path", "f.go", "--expected-sha256", "deadbeef",
		"--patch-b64", base64.StdEncoding.EncodeToString(batchPatch),
	}, client, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("edit --patch-b64 batch failed: code=%d err=%v", code, err)
	}
	req = client.lastReq.(contracts.SlotFSRequest)
	if len(req.Edits) != 2 || req.Edits[1].Replacement != special {
		t.Fatalf("unexpected edit batch req: %+v", req.Edits)
	}

	// 5. edit --patch-b64 rejects legacy old_text/new_text
	legacyPatch, _ := json.Marshal(map[string]any{"old_text": "a", "new_text": "b"})
	code, err = runCLIWithClient(ctx, []string{
		"edit", "--slot", "s1", "--path", "f.go", "--expected-sha256", "deadbeef",
		"--patch-b64", base64.StdEncoding.EncodeToString(legacyPatch),
	}, client, strings.NewReader(""), &out, &errOut)
	if code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for legacy old_text/new_text in --patch-b64, got code=%d err=%v", code, err)
	}

	// 6. edit --stdin-json
	out.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"edit", "--slot", "s1", "--session", "sess-1", "--path", "f.go", "--expected-sha256", "deadbeef", "--stdin-json",
	}, client, strings.NewReader(`{"edits":[{"target":"foo","replacement":"bar"}]}`), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("edit --stdin-json failed: code=%d err=%v", code, err)
	}
	req = client.lastReq.(contracts.SlotFSRequest)
	if len(req.Edits) != 1 || req.Edits[0].Target != "foo" || req.Edits[0].Replacement != "bar" {
		t.Fatalf("unexpected edit --stdin-json req: %+v", req.Edits)
	}

	// 7. put --stdin encodes raw bytes to data_base64
	out.Reset()
	rawBin := []byte{0x00, 0x01, 0xfe, 0xff}
	code, err = runCLIWithClient(ctx, []string{
		"put", "--slot", "s1", "--session", "sess-1", "--path", "blob.bin", "--stdin",
	}, client, bytes.NewReader(rawBin), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("put --stdin failed: code=%d err=%v", code, err)
	}
	req = client.lastReq.(contracts.SlotFSRequest)
	if req.Op != contracts.FSOpPut || req.DataBase64 != base64.StdEncoding.EncodeToString(rawBin) {
		t.Fatalf("unexpected put --stdin req: %+v", req)
	}
}

func TestAgentCLI_JSONErrorOutput(t *testing.T) {
	client := &noopEngineClient{}
	var out, errOut bytes.Buffer
	code, err := runCLIWithClient(context.Background(), []string{
		"read", "--path", "README.md", "--json",
	}, client, strings.NewReader(""), &out, &errOut)
	if code == 0 || err == nil {
		t.Fatalf("expected non-zero exit and error, got code=%d err=%v", code, err)
	}
	var parsed map[string]any
	if uErr := json.Unmarshal(bytes.TrimSpace(errOut.Bytes()), &parsed); uErr != nil {
		t.Fatalf("expected structured JSON error on stderr, got %q (err=%v)", errOut.String(), uErr)
	}
	for _, field := range []string{"code", "message", "hint", "retryable"} {
		if _, ok := parsed[field]; !ok {
			t.Fatalf("JSON error missing field %q: %s", field, errOut.String())
		}
	}
	if parsed["code"] != string(contracts.ErrInvalidArgument) {
		t.Fatalf("expected code=%s, got %v", contracts.ErrInvalidArgument, parsed["code"])
	}
}

func TestOwnerTTYGuard(t *testing.T) {
	client := &noopEngineClient{}
	ctx := context.Background()

	origTTY := hasOwnerTTY
	defer func() { hasOwnerTTY = origTTY }()

	// Without owner TTY: operator, operator-*, operator_*, rescue purge, rescue_purge must fail with ERR_HOLDER_FORBIDDEN.
	hasOwnerTTY = func() bool { return false }
	blockedCases := [][]string{
		{"operator", "pause", "--on", "--json"},
		{"operator-pause", "--on", "--json"},
		{"operator_pause", "--on", "--json"},
		{"rescue", "purge", "arc-1", "--json"},
		{"rescue_purge", "--archive-id", "arc-1", "--json"},
	}
	for _, args := range blockedCases {
		var out, errOut bytes.Buffer
		code, err := runCLIWithClient(ctx, args, client, strings.NewReader("secret\n"), &out, &errOut)
		if code == 0 || !contracts.IsCode(err, contracts.ErrHolderForbidden) {
			t.Fatalf("args=%v without TTY: expected ErrHolderForbidden, got code=%d err=%v", args, code, err)
		}
		var errObj map[string]any
		if uErr := json.Unmarshal(bytes.TrimSpace(errOut.Bytes()), &errObj); uErr != nil || errObj["code"] != string(contracts.ErrHolderForbidden) {
			t.Fatalf("args=%v expected JSON ERR_HOLDER_FORBIDDEN on stderr, got %q (err=%v)", args, errOut.String(), uErr)
		}
	}

	// Without owner TTY: auth-unlock with non-empty piped stdin succeeds (for example via docker exec -i).
	var out, errOut bytes.Buffer
	code, err := runCLIWithClient(ctx, []string{
		"auth-unlock", "--key", "k1", "--json",
	}, client, strings.NewReader("piped-secret-token\n"), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("auth-unlock without TTY and piped stdin failed: code=%d err=%v", code, err)
	}
	req, ok := client.lastReq.(contracts.AuthUnlockRequest)
	if !ok || req.Key != "k1" || req.Token != "piped-secret-token" {
		t.Fatalf("unexpected AuthUnlockRequest without TTY: %#v", client.lastReq)
	}

	// Without owner TTY: auth-unlock with empty stdin still fails with ErrInvalidArgument.
	out.Reset()
	errOut.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"auth-unlock", "--key", "k1", "--json",
	}, client, strings.NewReader(""), &out, &errOut)
	if code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("auth-unlock without TTY and empty stdin: expected ErrInvalidArgument, got code=%d err=%v", code, err)
	}

	// With owner TTY: auth-unlock with piped stdin secret also succeeds.
	hasOwnerTTY = func() bool { return true }
	out.Reset()
	errOut.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"auth-unlock", "--key", "k1", "--json",
	}, client, strings.NewReader("piped-secret-token\n"), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("auth-unlock with TTY and piped stdin failed: code=%d err=%v", code, err)
	}
}

func TestCLI_ProfileInitColdCloneAuthUnlockAndOperatorProfile(t *testing.T) {
	ctx := context.Background()
	wsDir := t.TempDir()

	client := &noopEngineClient{
		respByMeth: map[string]any{
			contracts.MethodProfileInit: contracts.ProfileInitResponse{
				Profile: contracts.ProjectProfile{
					Version:      1,
					Auth:         contracts.AuthModeApp,
					AppID:        "123456",
					GitUserName:  "demo-app[bot]",
					GitUserEmail: "42+demo-app[bot]@users.noreply.github.com",
					SecretSource: contracts.SecretSourceRAM,
					SecretKey:    "demo-app-key",
				},
				VerifiedLogin:      "demo-app[bot]",
				VerifiedDatabaseID: 42,
			},
		},
	}

	// 1. Both 'profile init' and 'profile_init' route to MethodProfileInit with --auth (and reject --mode).
	for _, prefix := range [][]string{{"profile", "init"}, {"profile_init"}} {
		var out, errOut bytes.Buffer
		args := append(append([]string(nil), prefix...),
			"--project", wsDir,
			"--auth", "app",
			"--app-id", "123456",
			"--secret-source", "ram",
			"--secret-key", "demo-app-key",
			"--json",
		)
		code, err := runCLIWithClient(ctx, args, client, strings.NewReader(""), &out, &errOut)
		if err != nil || code != 0 {
			t.Fatalf("%v failed: code=%d err=%v stderr=%s", prefix, code, err, errOut.String())
		}
		piReq, ok := client.lastReq.(contracts.ProfileInitRequest)
		if !ok || piReq.Auth != contracts.AuthModeApp || piReq.AppID != "123456" || piReq.SecretKey != "demo-app-key" {
			t.Fatalf("%v unexpected ProfileInitRequest: %#v", prefix, client.lastReq)
		}
	}

	var badOut, badErr bytes.Buffer
	if code, err := runCLIWithClient(ctx, []string{"profile", "init", "--mode", "app", "--secret-source", "ram", "--secret-key", "k"}, client, strings.NewReader(""), &badOut, &badErr); code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected --mode to fail with ErrInvalidArgument, got code=%d err=%v", code, err)
	}

	// 2. Cold project_clone CLI flags populate ProjectCloneRequest.Profile.
	var cloneOut, cloneErr bytes.Buffer
	code, err := runCLIWithClient(ctx, []string{
		"project_clone",
		"--repo", "acme/demo-app",
		"--auth", "app",
		"--app-id", "789",
		"--git-user-name", "cold[bot]",
		"--git-user-email", "7+cold[bot]@users.noreply.github.com",
		"--secret-source", "ram",
		"--secret-key", "cold-ram-key",
		"--json",
	}, client, strings.NewReader(""), &cloneOut, &cloneErr)
	if err != nil || code != 0 {
		t.Fatalf("cold project_clone CLI failed: code=%d err=%v", code, err)
	}
	cloneReq, ok := client.lastReq.(contracts.ProjectCloneRequest)
	if !ok || cloneReq.Profile == nil || cloneReq.Profile.AppID != "789" || cloneReq.Profile.SecretKey != "cold-ram-key" {
		t.Fatalf("unexpected ProjectCloneRequest: %#v", client.lastReq)
	}

	// 3. auth-unlock --project <dir> reads local profile.json keys for forge and signing, rejects file mode, and keeps fallback when absent.
	tokRepo := t.TempDir()
	tokAgentDir := filepath.Join(tokRepo, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(tokAgentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tokProf := `{"version":1,"auth":"token","git_user_name":"Bot","git_user_email":"1+bot@users.noreply.github.com","secret_source":"ram","secret_key":"forge-ram-k","signing_source":"ram","signing_key":"sign-ram-k"}`
	if err := os.WriteFile(filepath.Join(tokAgentDir, "profile.json"), []byte(tokProf), 0o644); err != nil {
		t.Fatal(err)
	}

	var uOut, uErr bytes.Buffer
	code, err = runCLIWithClient(ctx, []string{"auth-unlock", "--project", tokRepo, "--json"}, client, strings.NewReader("forge-secret\n"), &uOut, &uErr)
	if err != nil || code != 0 {
		t.Fatalf("auth-unlock --project forge failed: code=%d err=%v", code, err)
	}
	if uReq := client.lastReq.(contracts.AuthUnlockRequest); uReq.Key != "forge-ram-k" || uReq.Kind != contracts.SecretKindForge || uReq.Project != tokRepo {
		t.Fatalf("unexpected forge AuthUnlockRequest: %+v", uReq)
	}

	uOut.Reset()
	code, err = runCLIWithClient(ctx, []string{"auth-unlock", "--project", tokRepo, "--kind", "signing", "--json"}, client, strings.NewReader("sign-secret\n"), &uOut, &uErr)
	if err != nil || code != 0 {
		t.Fatalf("auth-unlock --project signing failed: code=%d err=%v", code, err)
	}
	if uReq := client.lastReq.(contracts.AuthUnlockRequest); uReq.Key != "sign-ram-k" || uReq.Kind != contracts.SecretKindSigning || uReq.Project != tokRepo {
		t.Fatalf("unexpected signing AuthUnlockRequest: %+v", uReq)
	}

	// File-mode profile.json rejects auth-unlock --project on client without calling daemon.
	fileRepo := t.TempDir()
	fileAgentDir := filepath.Join(fileRepo, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(fileAgentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fileAgentDir, "profile.json"), []byte(`{"version":1,"auth":"app","app_id":"123","git_user_name":"b[bot]","git_user_email":"1+b[bot]@users.noreply.github.com","secret_source":"file","secret_file":"secrets/app.pem"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	prevCalls := len(client.calls)
	if code, err = runCLIWithClient(ctx, []string{"auth-unlock", "--project", fileRepo, "--json"}, client, strings.NewReader("secret\n"), &uOut, &uErr); code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) || len(client.calls) != prevCalls {
		t.Fatalf("expected file-mode auth-unlock to fail fast with ErrInvalidArgument, got code=%d err=%v calls=%d/%d", code, err, len(client.calls), prevCalls)
	}

	// App-mode profile.json rejects auth-unlock --kind signing on client.
	if code, err = runCLIWithClient(ctx, []string{"auth-unlock", "--project", wsDir, "--kind", "signing", "--json"}, client, strings.NewReader("secret\n"), &uOut, &uErr); code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) || len(client.calls) != prevCalls {
		t.Fatalf("expected app-mode signing auth-unlock to fail fast with ErrInvalidArgument, got code=%d err=%v", code, err)
	}

	// Missing local profile.json rejects auth-unlock --project with ErrIdentityMissing without calling daemon.
	emptyRepo := t.TempDir()
	if code, err = runCLIWithClient(ctx, []string{"auth-unlock", "--project", emptyRepo, "--json"}, client, strings.NewReader("fallback-secret\n"), &uOut, &uErr); code == 0 || !contracts.IsCode(err, contracts.ErrIdentityMissing) || len(client.calls) != prevCalls {
		t.Fatalf("expected missing profile.json auth-unlock to fail with ErrIdentityMissing, got code=%d err=%v calls=%d/%d", code, err, len(client.calls), prevCalls)
	}

	// 4. Operator CLI (operator acquire, operator resume, operator status) loads local profile.json.
	origTTY := hasOwnerTTY
	hasOwnerTTY = func() bool { return true }
	defer func() { hasOwnerTTY = origTTY }()

	if code, err = runCLIWithClient(ctx, []string{"operator", "acquire", "--project", wsDir, "--holder", "op", "--json"}, client, strings.NewReader(""), &uOut, &uErr); err != nil || code != 0 {
		t.Fatalf("operator acquire failed: code=%d err=%v", code, err)
	}
	if acqReq := client.lastReq.(contracts.AcquireRequest); acqReq.Profile == nil || acqReq.Profile.AppID != "123456" {
		t.Fatalf("operator acquire missing Profile: %+v", acqReq)
	}

	if code, err = runCLIWithClient(ctx, []string{"operator", "resume", "slot-1", "--project", wsDir, "--holder", "op", "--json"}, client, strings.NewReader(""), &uOut, &uErr); err != nil || code != 0 {
		t.Fatalf("operator resume failed: code=%d err=%v", code, err)
	}
	if resReq := client.lastReq.(contracts.ResumeRequest); resReq.Profile == nil || resReq.Profile.AppID != "123456" {
		t.Fatalf("operator resume missing Profile: %+v", resReq)
	}

	if code, err = runCLIWithClient(ctx, []string{"operator", "status", "--project", wsDir, "--json"}, client, strings.NewReader(""), &uOut, &uErr); err != nil || code != 0 {
		t.Fatalf("operator status failed: code=%d err=%v", code, err)
	}
	if stReq := client.lastReq.(contracts.StatusRequest); stReq.Profile == nil || stReq.Profile.AppID != "123456" {
		t.Fatalf("operator status missing Profile: %+v", stReq)
	}
}

type stubProfileInitConfigLoader struct {
	extra []contracts.AdditionalRepoSpec
}

func (s *stubProfileInitConfigLoader) Discover(_ context.Context, _ string, _ string) (*contracts.DiscoveredConfig, error) {
	return &contracts.DiscoveredConfig{AdditionalRepos: s.extra}, nil
}

func (s *stubProfileInitConfigLoader) GenerateSlotConfig(_ context.Context, _ *contracts.DiscoveredConfig, _ contracts.ComposeGenOptions) (*contracts.SanitizedComposePlan, error) {
	return &contracts.SanitizedComposePlan{}, nil
}

type shutdownLeaseStub struct {
	*fakeLeaseMgr
	startCalls    atomic.Int32
	shutdownCalls atomic.Int32
	acqCreds      *contracts.EphemeralCredentials
	resCreds      *contracts.EphemeralCredentials
}

func (s *shutdownLeaseStub) StartCleaners(context.Context) { s.startCalls.Add(1) }
func (s *shutdownLeaseStub) Shutdown()                     { s.shutdownCalls.Add(1) }
func (s *shutdownLeaseStub) Acquire(ctx context.Context, req contracts.AcquireRequest) (*contracts.AcquireResponse, error) {
	s.acqCreds = req.Credentials
	return s.fakeLeaseMgr.Acquire(ctx, req)
}
func (s *shutdownLeaseStub) Resume(ctx context.Context, req contracts.ResumeRequest) (*contracts.ResumeResponse, error) {
	s.resCreds = req.Credentials
	return s.fakeLeaseMgr.Resume(ctx, req)
}

type cleanerOnlyLeaseStub struct {
	*fakeLeaseMgr
	startCalls atomic.Int32
	stopCalls  atomic.Int32
}

func (s *cleanerOnlyLeaseStub) StartCleaners(context.Context) { s.startCalls.Add(1) }
func (s *cleanerOnlyLeaseStub) StopCleaners()                 { s.stopCalls.Add(1) }

func TestRunDaemon_GracefulExitShutsDownLeaseAndClearsSlotCredentials(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	kb := testDaemonKeysOnce()

	fk := &testDaemonGitHubFake{
		appID:        123456,
		appSlug:      "demo-app",
		botUserID:    4242,
		installRepos: map[string]int64{"acme/demo-app": 991},
		mintedToken:  "ghs_daemonShutdownTok777",
	}
	ghSrv := newTestDaemonGitHubServer(t, fk)
	authMgr := auth.New(auth.Config{
		StateDir:         stateDir,
		GitHubAPIBaseURL: ghSrv.URL,
	})
	fileProf := &contracts.ProjectProfile{
		Version:      contracts.ProfileJSONVersion,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		GitUserName:  "demo-app[bot]",
		GitUserEmail: "4242+demo-app[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceFile,
		SecretFile:   "secrets/app.pem",
	}
	if err := authMgr.BindSlotCredentials(ctx, "slot-1", "acme/demo-app", fileProf, &contracts.EphemeralCredentials{ForgeSecret: kb.rsaPEM}); err != nil {
		t.Fatalf("BindSlotCredentials failed: %v", err)
	}
	if tok, _, err := authMgr.MintSlotGitToken(ctx, "slot-1", "acme/demo-app", fileProf); err != nil || tok != "ghs_daemonShutdownTok777" {
		t.Fatalf("expected pre-shutdown MintSlotGitToken to succeed, got tok=%q err=%v", tok, err)
	}

	sockDir, err := os.MkdirTemp("", "ado-sd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	leaseStub := &shutdownLeaseStub{fakeLeaseMgr: &fakeLeaseMgr{}}
	readyCh := make(chan struct{})
	sockPath := filepath.Join(sockDir, "s1.sock")
	handlers := &DaemonHandlers{
		Lease:    leaseStub,
		Auth:     authMgr,
		StateDir: stateDir,
		onListen: func() { close(readyCh) },
	}

	daemonCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- runDaemonWithHandlers(daemonCtx, sockPath, handlers)
	}()

	select {
	case <-readyCh:
	case e := <-doneCh:
		t.Fatalf("runDaemonWithHandlers exited before ready: %v", e)
	}

	// Exercise IPC boundary credential clearing on MethodAcquire and MethodResume before cancelling daemonCtx.
	ipcClient := operator.NewIPCClient(sockPath)
	var acqResp contracts.AcquireResponse
	if err := ipcClient.Call(ctx, contracts.MethodAcquire, contracts.AcquireRequest{
		Holder:      "h1",
		Project:     "acme/demo-app",
		Profile:     fileProf,
		Credentials: &contracts.EphemeralCredentials{ForgeSecret: "ephemeral-acq-secret"},
	}, &acqResp); err != nil {
		t.Fatalf("IPC Acquire failed: %v", err)
	}
	if leaseStub.acqCreds == nil || leaseStub.acqCreds.ForgeSecret != "" {
		t.Fatalf("expected MethodAcquire to wipe EphemeralCredentials on return, got %+v", leaseStub.acqCreds)
	}
	var resResp contracts.ResumeResponse
	if err := ipcClient.Call(ctx, contracts.MethodResume, contracts.ResumeRequest{
		SlotID:      "slot-1",
		Holder:      "h1",
		Profile:     fileProf,
		Credentials: &contracts.EphemeralCredentials{ForgeSecret: "ephemeral-res-secret"},
	}, &resResp); err != nil {
		t.Fatalf("IPC Resume failed: %v", err)
	}
	if leaseStub.resCreds == nil || leaseStub.resCreds.ForgeSecret != "" {
		t.Fatalf("expected MethodResume to wipe EphemeralCredentials on return, got %+v", leaseStub.resCreds)
	}

	cancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("runDaemonWithHandlers returned error on graceful shutdown: %v", err)
	}
	if leaseStub.startCalls.Load() != 1 || leaseStub.shutdownCalls.Load() != 1 {
		t.Fatalf("expected StartCleaners=1 and Shutdown=1, got start=%d shutdown=%d", leaseStub.startCalls.Load(), leaseStub.shutdownCalls.Load())
	}
	if _, _, err := authMgr.MintSlotGitToken(ctx, "slot-1", "acme/demo-app", fileProf); err == nil {
		t.Fatalf("expected bound slot credentials to be wiped after runDaemon exit")
	}

	// Fallback path: Lease without Shutdown() calls StopCleaners() and still wipes Auth slot credentials.
	if err := authMgr.BindSlotCredentials(ctx, "slot-2", "acme/demo-app", fileProf, &contracts.EphemeralCredentials{ForgeSecret: kb.rsaPEM}); err != nil {
		t.Fatalf("BindSlotCredentials(slot-2) failed: %v", err)
	}
	cleanerStub := &cleanerOnlyLeaseStub{fakeLeaseMgr: &fakeLeaseMgr{}}
	readyCh2 := make(chan struct{})
	sockPath2 := filepath.Join(sockDir, "s2.sock")
	daemonCtx2, cancel2 := context.WithCancel(ctx)
	doneCh2 := make(chan error, 1)
	go func() {
		doneCh2 <- runDaemonWithHandlers(daemonCtx2, sockPath2, &DaemonHandlers{
			Lease:    cleanerStub,
			Auth:     authMgr,
			StateDir: stateDir,
			onListen: func() { close(readyCh2) },
		})
	}()
	select {
	case <-readyCh2:
	case e := <-doneCh2:
		t.Fatalf("runDaemonWithHandlers fallback exited before ready: %v", e)
	}
	cancel2()
	if err := <-doneCh2; err != nil {
		t.Fatalf("runDaemonWithHandlers fallback returned error: %v", err)
	}
	if cleanerStub.stopCalls.Load() != 1 {
		t.Fatalf("expected StopCleaners=1 on fallback lease, got %d", cleanerStub.stopCalls.Load())
	}
	if _, _, err := authMgr.MintSlotGitToken(ctx, "slot-2", "acme/demo-app", fileProf); err == nil {
		t.Fatalf("expected slot-2 credentials to be wiped on fallback shutdown")
	}

	// Also verify top-level runDaemon CLI entrypoint with pre-cancelled context.
	t.Setenv("DOCKER_BIN", filepath.Join(sockDir, "noop-docker"))
	cancelledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	if err := runDaemon(cancelledCtx, []string{
		"--socket", filepath.Join(sockDir, "s3.sock"),
		"--projects-root", t.TempDir(),
		"--state-dir", t.TempDir(),
	}); err != nil {
		t.Fatalf("runDaemon entrypoint failed on cancelled context: %v", err)
	}
}
