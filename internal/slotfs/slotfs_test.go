package slotfs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/project"
)

func TestRunOpOnRoot_SymlinkEscapeBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlinks tested in Linux container")
	}
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "ok.txt"), []byte("hello\nworld\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Absolute symlink outside root
	if err := os.Symlink(outsideFile, filepath.Join(root, "abs-escape.txt")); err != nil {
		t.Fatal(err)
	}
	// Directory symlink outside root
	if err := os.Symlink(outsideDir, filepath.Join(root, "dir-escape")); err != nil {
		t.Fatal(err)
	}
	// Relative symlink escaping root
	if err := os.Symlink("../../"+filepath.Base(outsideDir)+"/secret.txt", filepath.Join(root, "sub", "rel-escape.txt")); err != nil {
		t.Fatal(err)
	}
	// Dangling symlink pointing outside root
	if err := os.Symlink(filepath.Join(outsideDir, "new-pwn.txt"), filepath.Join(root, "dangling-escape.txt")); err != nil {
		t.Fatal(err)
	}
	// Safe internal symlink inside root
	if err := os.Symlink("../ok.txt", filepath.Join(root, "sub", "internal-link.txt")); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	for _, tc := range []struct {
		name string
		req  contracts.SlotFSRequest
	}{
		{"read abs symlink", contracts.SlotFSRequest{Op: contracts.FSOpRead, SlotID: "slot-1", Path: "abs-escape.txt"}},
		{"read dir symlink", contracts.SlotFSRequest{Op: contracts.FSOpRead, SlotID: "slot-1", Path: "dir-escape/secret.txt"}},
		{"read rel symlink", contracts.SlotFSRequest{Op: contracts.FSOpRead, SlotID: "slot-1", Path: "sub/rel-escape.txt"}},
		{"write dangling symlink", contracts.SlotFSRequest{Op: contracts.FSOpWrite, SlotID: "slot-1", Path: "dangling-escape.txt", Content: "pwn"}},
		{"put through dir symlink", contracts.SlotFSRequest{Op: contracts.FSOpPut, SlotID: "slot-1", Path: "dir-escape/x.bin", DataBase64: base64.StdEncoding.EncodeToString([]byte("x"))}},
		{"grep dir symlink", contracts.SlotFSRequest{Op: contracts.FSOpGrep, SlotID: "slot-1", Subdir: "dir-escape", Pattern: "secret"}},
		{"dotdot path", contracts.SlotFSRequest{Op: contracts.FSOpRead, SlotID: "slot-1", Path: "../secret.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := RunOpOnRoot(ctx, root, tc.req, nil)
			if !contracts.IsCode(err, contracts.ErrPathEscape) {
				t.Fatalf("expected ERR_PATH_ESCAPE, got %v", err)
			}
		})
	}

	// Internal symlink inside workspace is allowed
	resp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:     contracts.FSOpRead,
		SlotID: "slot-1",
		Path:   "sub/internal-link.txt",
	}, nil)
	if err != nil {
		t.Fatalf("internal symlink read failed: %v", err)
	}
	if resp.Content != "hello\nworld\n" {
		t.Fatalf("unexpected content: %q", resp.Content)
	}
}

func TestRunOpOnRoot_EditableDevcontainerAndEnv_GitAndROBlocked(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	if err := os.MkdirAll(filepath.Join(root, ".git", "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "ro-lib", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ro-lib", "lib.go"), []byte("package lib\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "rw-app"), 0o755); err != nil {
		t.Fatal(err)
	}

	repos := []contracts.RepoStatus{
		{Name: "ro-lib", Path: "/workspaces/ro-lib", Mode: contracts.RepoModeRO},
		{Name: "rw-app", Path: "/workspaces/rw-app", Mode: contracts.RepoModeRW},
	}

	// .devcontainer and local .env MUST be editable inside isolated slot volume
	wResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpWrite,
		SlotID:  "slot-1",
		Path:    ".devcontainer/devcontainer.json",
		Content: `{"name":"slot-test"}`,
	}, repos)
	if err != nil {
		t.Fatalf("expected .devcontainer write to succeed, got %v", err)
	}
	if wResp.SHA256 == "" {
		t.Fatal("expected sha256 on write")
	}

	envResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpWrite,
		SlotID:  "slot-1",
		Path:    ".env",
		Content: "PORT=3000\n",
	}, repos)
	if err != nil {
		t.Fatalf("expected .env write to succeed, got %v", err)
	}
	if _, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:             contracts.FSOpEdit,
		SlotID:         "slot-1",
		Path:           ".env",
		ExpectedSHA256: envResp.SHA256,
		EditTarget:     "PORT=3000",
		Replacement:    "PORT=4000",
	}, repos); err != nil {
		t.Fatalf("expected .env edit to succeed, got %v", err)
	}

	// .git/ internals MUST be blocked
	for _, p := range []string{".git/config", ".git", "ro-lib/.git/HEAD", "rw-app/.git/hooks/pre-commit"} {
		_, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
			Op:      contracts.FSOpWrite,
			SlotID:  "slot-1",
			Path:    p,
			Content: "hack",
		}, repos)
		if !contracts.IsCode(err, contracts.ErrReadOnlyRepo) {
			t.Fatalf("expected ERR_READONLY_REPO for %q, got %v", p, err)
		}
	}

	// ro sub-repo MUST be blocked for write, edit, put
	_, err = RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpWrite,
		SlotID:  "slot-1",
		Path:    "ro-lib/lib.go",
		Content: "package hacked\n",
	}, repos)
	if !contracts.IsCode(err, contracts.ErrReadOnlyRepo) {
		t.Fatalf("expected ERR_READONLY_REPO on ro sub-repo write, got %v", err)
	}

	_, err = RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:         contracts.FSOpPut,
		SlotID:     "slot-1",
		Path:       "ro-lib/blob.bin",
		DataBase64: base64.StdEncoding.EncodeToString([]byte("abc")),
	}, repos)
	if !contracts.IsCode(err, contracts.ErrReadOnlyRepo) {
		t.Fatalf("expected ERR_READONLY_REPO on ro sub-repo put, got %v", err)
	}

	// Reading ro sub-repo succeeds
	rResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:     contracts.FSOpRead,
		SlotID: "slot-1",
		Path:   "ro-lib/lib.go",
	}, repos)
	if err != nil || rResp.Content != "package lib\n" {
		t.Fatalf("expected ro sub-repo read to succeed, got resp=%+v err=%v", rResp, err)
	}

	// rw sub-repo write succeeds
	if _, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpWrite,
		SlotID:  "slot-1",
		Path:    "rw-app/main.go",
		Content: "package main\n",
	}, repos); err != nil {
		t.Fatalf("expected rw sub-repo write to succeed, got %v", err)
	}
}

func TestRunOpOnRoot_CASAndBinaryAndReadSlice(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	wResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpWrite,
		SlotID:  "slot-1",
		Path:    "code.txt",
		Content: "line1\nline2\nline3\nline4",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Read slice preserves full file sha256
	rSlice, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:        contracts.FSOpRead,
		SlotID:    "slot-1",
		Path:      "code.txt",
		StartLine: 2,
		EndLine:   3,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rSlice.Content != "line2\nline3" {
		t.Fatalf("unexpected slice: %q", rSlice.Content)
	}
	if rSlice.SHA256 != wResp.SHA256 {
		t.Fatalf("slice sha256 %s != full sha256 %s", rSlice.SHA256, wResp.SHA256)
	}

	// CAS mismatch
	_, err = RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:             contracts.FSOpEdit,
		SlotID:         "slot-1",
		Path:           "code.txt",
		ExpectedSHA256: strings.Repeat("0", 64),
		EditTarget:     "line2",
		Replacement:    "LINE2",
	}, nil)
	if !contracts.IsCode(err, contracts.ErrCASMismatch) {
		t.Fatalf("expected ERR_CAS_MISMATCH, got %v", err)
	}

	// CAS success
	eResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:             contracts.FSOpEdit,
		SlotID:         "slot-1",
		Path:           "code.txt",
		ExpectedSHA256: rSlice.SHA256,
		EditTarget:     "line2",
		Replacement:    "LINE2",
	}, nil)
	if err != nil {
		t.Fatalf("expected CAS edit success, got %v", err)
	}
	if eResp.SHA256 == rSlice.SHA256 {
		t.Fatal("expected sha256 to change after edit")
	}

	// Put / Get binary
	rawBin := []byte{0x00, 0x01, 0xfe, 0xff, 'a', 'b'}
	pResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:         contracts.FSOpPut,
		SlotID:     "slot-1",
		Path:       "assets/logo.bin",
		DataBase64: base64.StdEncoding.EncodeToString(rawBin),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	gResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:     contracts.FSOpGet,
		SlotID: "slot-1",
		Path:   "assets/logo.bin",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(gResp.DataBase64)
	if err != nil || !bytes.Equal(decoded, rawBin) || gResp.SHA256 != pResp.SHA256 {
		t.Fatalf("binary roundtrip mismatch: got=%x err=%v", decoded, err)
	}

	// Grep & Glob
	grepResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpGrep,
		SlotID:  "slot-1",
		Pattern: "LINE2",
	}, nil)
	if err != nil || len(grepResp.Matches) != 1 || grepResp.Matches[0] != "code.txt:2:LINE2" {
		t.Fatalf("unexpected grep matches: %+v err=%v", grepResp, err)
	}

	globResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpGlob,
		SlotID:  "slot-1",
		Pattern: "**/*.bin",
	}, nil)
	if err != nil || len(globResp.Matches) != 1 || globResp.Matches[0] != "assets/logo.bin" {
		t.Fatalf("unexpected glob matches: %+v err=%v", globResp, err)
	}
}

func TestRunOpOnRoot_DiffWithSubdir(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	subA := filepath.Join(root, "repo-a")
	subB := filepath.Join(root, "repo-b")
	for _, dir := range []string{subA, subB} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "init", "-b", "main")
		runGit(t, dir, "config", "user.name", "Test")
		runGit(t, dir, "config", "user.email", "test@example.com")
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("base\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, dir, "add", "file.txt")
		runGit(t, dir, "commit", "-m", "init")
	}

	if err := os.WriteFile(filepath.Join(subA, "file.txt"), []byte("changed-a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subB, "file.txt"), []byte("changed-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:     contracts.FSOpDiff,
		SlotID: "slot-1",
		Subdir: "repo-b",
	}, nil)
	if err != nil {
		t.Fatalf("diff subdir failed: %v", err)
	}
	if !strings.Contains(resp.Diff, "changed-b") || strings.Contains(resp.Diff, "changed-a") {
		t.Fatalf("expected only repo-b diff, got:\n%s", resp.Diff)
	}
}

type fakeRunner struct {
	lastName string
	lastArgs []string
	workDir  string
}

func (f *fakeRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) (string, string, error) {
	f.lastName = name
	f.lastArgs = append([]string(nil), args...)

	var in helperInput
	if err := json.Unmarshal(stdin, &in); err != nil {
		return "", "", err
	}
	resp, opErr := RunOpOnRoot(ctx, f.workDir, in.Req, in.Repos)
	out := helperOutput{Resp: resp}
	if opErr != nil {
		if ee, ok := contracts.AsEngineError(opErr); ok {
			out.Error = ee
		} else {
			out.Error = contracts.WrapError(contracts.ErrInternal, opErr.Error(), opErr)
		}
	}
	raw, _ := json.Marshal(out)
	return string(raw), "", nil
}

func TestManagerExecute_MainAndLeaseStates(t *testing.T) {
	ctx := context.Background()
	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	projDir := filepath.Join(projectsRoot, "demo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "README.md"), []byte("# Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pm := project.NewManager(projectsRoot, stateDir)
	runner := &fakeRunner{workDir: projDir}
	touched := 0

	leases := map[string]*contracts.LeaseRecord{
		"slot-active": {
			SlotID:          "slot-active",
			State:           contracts.SlotStateActive,
			WorkspaceVolume: "vol-slot-active",
		},
		"slot-parked": {
			SlotID:          "slot-parked",
			State:           contracts.SlotStateParked,
			WorkspaceVolume: "vol-slot-parked",
		},
	}

	mgr := New(Config{
		EngineImage:     "devcontainer-orchestrator:test",
		DockerBin:       "docker",
		ProjectsRoot:    projectsRoot,
		ProjectResolver: pm,
		Runner:          runner,
		LeaseLookup: func(slotID string) (*contracts.LeaseRecord, bool) {
			l, ok := leases[slotID]
			return l, ok
		},
		TouchActivity: func(slotID string) {
			touched++
		},
	})

	// @main mutating ops blocked immediately
	for _, op := range []contracts.FSOperation{contracts.FSOpWrite, contracts.FSOpEdit, contracts.FSOpPut} {
		_, err := mgr.Execute(ctx, contracts.SlotFSRequest{
			Op:      op,
			SlotID:  "@main",
			Project: projDir,
			Path:    "README.md",
		})
		if !contracts.IsCode(err, contracts.ErrReadOnlyRepo) {
			t.Fatalf("expected ERR_READONLY_REPO for @main %s, got %v", op, err)
		}
	}

	// @main read invokes helper with --network none and :ro mount
	resp, err := mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: projDir,
		Path:    "README.md",
	})
	if err != nil {
		t.Fatalf("@main read failed: %v", err)
	}
	if resp.Content != "# Demo\n" {
		t.Fatalf("unexpected @main content: %q", resp.Content)
	}
	joinedArgs := strings.Join(runner.lastArgs, " ")
	if !strings.Contains(joinedArgs, "--network none") || !strings.Contains(joinedArgs, ":/workspaces:ro") {
		t.Fatalf("expected --network none and :ro mount in args, got: %s", joinedArgs)
	}

	// Parked slot rejected
	_, err = mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:     contracts.FSOpRead,
		SlotID: "slot-parked",
		Path:   "README.md",
	})
	if !contracts.IsCode(err, contracts.ErrInvalidState) {
		t.Fatalf("expected ERR_INVALID_STATE for parked slot, got %v", err)
	}

	// Active slot write uses :rw and touches activity
	_, err = mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpWrite,
		SlotID:  "slot-active",
		Path:    "note.txt",
		Content: "ok",
	})
	if err != nil {
		t.Fatalf("active slot write failed: %v", err)
	}
	if touched != 1 {
		t.Fatalf("expected TouchActivity to be called once, got %d", touched)
	}
	joinedArgs = strings.Join(runner.lastArgs, " ")
	if !strings.Contains(joinedArgs, "vol-slot-active:/workspaces:rw") {
		t.Fatalf("expected :rw mount for write, got: %s", joinedArgs)
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}
func TestRunHelper_StdinStdout(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("from helper\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	inBytes, err := json.Marshal(helperInput{
		Root: root,
		Req: contracts.SlotFSRequest{
			Op:     contracts.FSOpRead,
			SlotID: "slot-1",
			Path:   "hello.txt",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	origIn := os.Stdin
	origOut := os.Stdout
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = inR
	os.Stdout = outW
	defer func() {
		os.Stdin = origIn
		os.Stdout = origOut
	}()

	_, _ = inW.Write(inBytes)
	_ = inW.Close()

	runErr := RunHelper(context.Background(), []string{"--root", root})
	_ = outW.Close()
	if runErr != nil {
		t.Fatalf("RunHelper failed: %v", runErr)
	}

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(outR)
	var out helperOutput
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("decode helper output: %v (%s)", err, buf.String())
	}
	if out.Error != nil || out.Resp == nil || out.Resp.Content != "from helper\n" {
		t.Fatalf("unexpected RunHelper output: %+v", out)
	}
}

type stubProjectResolver struct {
	id  *contracts.ProjectIdentity
	err error
}

func (s *stubProjectResolver) ResolveIdentity(context.Context, string) (*contracts.ProjectIdentity, error) {
	return s.id, s.err
}
func (s *stubProjectResolver) Init(context.Context, contracts.InitRequest) (*contracts.InitResponse, error) {
	return nil, nil
}
func (s *stubProjectResolver) Create(context.Context, contracts.ProjectCreateRequest) (*contracts.ProjectCreateResponse, error) {
	return nil, nil
}
func (s *stubProjectResolver) Sync(context.Context, contracts.ProjectSyncRequest) (*contracts.ProjectSyncResponse, error) {
	return nil, nil
}
func (s *stubProjectResolver) SetRemote(context.Context, contracts.SetRemoteRequest) (*contracts.SetRemoteResponse, error) {
	return nil, nil
}

type inspectAwareRunner struct {
	inspectCalls int
	inspectOut   string
	inspectErr   error
	runArgs      [][]string
	lastInput    helperInput
	workDir      string
}

func (r *inspectAwareRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) (string, string, error) {
	if len(args) > 0 && args[0] == "inspect" {
		r.inspectCalls++
		if r.inspectErr != nil {
			return "", "inspect failed", r.inspectErr
		}
		return r.inspectOut, "", nil
	}
	r.runArgs = append(r.runArgs, append([]string(nil), args...))
	var in helperInput
	if err := json.Unmarshal(stdin, &in); err != nil {
		return "", "", err
	}
	r.lastInput = in
	resp, opErr := RunOpOnRoot(ctx, r.workDir, in.Req, in.Repos)
	out := helperOutput{Resp: resp}
	if opErr != nil {
		if ee, ok := contracts.AsEngineError(opErr); ok {
			out.Error = ee
		} else {
			out.Error = contracts.WrapError(contracts.ErrInternal, opErr.Error(), opErr)
		}
	}
	raw, _ := json.Marshal(out)
	return string(raw), "", nil
}

func hasMountAndRoot(args []string, wantMount, wantRoot string) bool {
	var gotMount, gotRoot string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "-v" {
			gotMount = args[i+1]
		}
		if args[i] == "--root" {
			gotRoot = args[i+1]
		}
	}
	return gotMount == wantMount && gotRoot == wantRoot
}

func TestManagerExecute_MainMountTranslationBindVolumeRetryAndOwnerRepo(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("# Demo App\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Bind mount translation with longest prefix match + failed inspect retry without cache poisoning.
	runner := &inspectAwareRunner{
		workDir:    workDir,
		inspectErr: errors.New("temporary docker inspect failure"),
	}
	mgr := New(Config{
		EngineImage: "devcontainer-orchestrator:test",
		DockerBin:   "docker",
		Runner:      runner,
		ProjectResolver: &stubProjectResolver{
			id: &contracts.ProjectIdentity{
				ProjectKey:    "abcd1234",
				ProjectLabel:  "demo-app",
				CanonicalRoot: "/projects/demo-app",
			},
		},
	})

	// First call: inspect fails -> falls back to id.CanonicalRoot, does NOT poison cache.
	resp, err := mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: "acme/demo-app",
		Path:    "README.md",
	})
	if err != nil || resp.Content != "# Demo App\n" {
		t.Fatalf("fallback @main read failed: resp=%+v err=%v", resp, err)
	}
	if !hasMountAndRoot(runner.runArgs[0], "/projects/demo-app:/workspaces:ro", "/workspaces") {
		t.Fatalf("expected fallback mount and root, got args: %v", runner.runArgs[0])
	}
	if runner.inspectCalls == 0 {
		t.Fatal("expected docker inspect to be attempted on first @main read")
	}

	// Second call: inspect succeeds -> translates bind mount using longest Destination prefix and caches it.
	runner.inspectErr = nil
	runner.inspectOut = `[{"Type":"bind","Source":"/host/Other","Destination":"/"},{"Type":"bind","Source":"/host/Projects","Destination":"/projects"}]`
	prevInspects := runner.inspectCalls
	resp, err = mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: "acme/demo-app",
		Path:    "README.md",
	})
	if err != nil || resp.Content != "# Demo App\n" {
		t.Fatalf("bind-translated @main read failed: resp=%+v err=%v", resp, err)
	}
	if runner.inspectCalls <= prevInspects {
		t.Fatal("expected failed inspect NOT to be cached; second call should retry inspect")
	}
	if !hasMountAndRoot(runner.runArgs[1], "/host/Projects/demo-app:/workspaces:ro", "/workspaces") {
		t.Fatalf("expected bind-translated mount /host/Projects/demo-app:/workspaces:ro, got args: %v", runner.runArgs[1])
	}
	if runner.lastInput.Root != "/workspaces" {
		t.Fatalf("expected helperInput.Root=/workspaces, got %q", runner.lastInput.Root)
	}

	// Third call: cached mounts reused without extra docker inspect.
	inspBeforeCached := runner.inspectCalls
	_, err = mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: "acme/demo-app",
		Path:    "README.md",
	})
	if err != nil {
		t.Fatalf("cached @main read failed: %v", err)
	}
	if runner.inspectCalls != inspBeforeCached {
		t.Fatalf("expected cached mounts without additional inspect calls (%d -> %d)", inspBeforeCached, runner.inspectCalls)
	}

	// 2. Volume mount translation sets mountSrc=Name and helperRoot=/workspaces/<rel>.
	volRunner := &inspectAwareRunner{
		workDir:    workDir,
		inspectOut: `[{"Type":"volume","Name":"ado-projects","Destination":"/projects"}]`,
	}
	volMgr := New(Config{
		EngineImage: "devcontainer-orchestrator:test",
		DockerBin:   "docker",
		Runner:      volRunner,
		ProjectResolver: &stubProjectResolver{
			id: &contracts.ProjectIdentity{
				ProjectKey:    "abcd1234",
				ProjectLabel:  "demo-app",
				CanonicalRoot: "/projects/demo-app",
			},
		},
	})
	_, err = volMgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: "acme/demo-app",
		Path:    "README.md",
	})
	if err != nil {
		t.Fatalf("volume @main read failed: %v", err)
	}
	if !hasMountAndRoot(volRunner.runArgs[0], "ado-projects:/workspaces:ro", "/workspaces/demo-app") {
		t.Fatalf("expected volume mount and /workspaces/demo-app --root, got args: %v", volRunner.runArgs[0])
	}
	if volRunner.lastInput.Root != "/workspaces/demo-app" {
		t.Fatalf("expected helperInput.Root=/workspaces/demo-app, got %q", volRunner.lastInput.Root)
	}

	// 3. Real project.Manager owner/repo slug resolution + bind mount translation.
	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	repoDir := filepath.Join(projectsRoot, "demo-app")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "remote", "add", "origin", "https://github.com/acme/demo-app.git")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Slug Demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	canonRoot, err := filepath.EvalSymlinks(projectsRoot)
	if err != nil {
		canonRoot = projectsRoot
	}
	mountsPayload, _ := json.Marshal([]dockerMount{{
		Type:        "bind",
		Source:      "/host/Projects",
		Destination: canonRoot,
	}})
	slugRunner := &inspectAwareRunner{
		workDir:    repoDir,
		inspectOut: string(mountsPayload),
	}
	slugMgr := New(Config{
		EngineImage:     "devcontainer-orchestrator:test",
		DockerBin:       "docker",
		ProjectsRoot:    projectsRoot,
		ProjectResolver: project.NewManager(projectsRoot, stateDir),
		Runner:          slugRunner,
	})
	slugResp, err := slugMgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: "acme/demo-app",
		Path:    "README.md",
	})
	if err != nil || slugResp.Content != "# Slug Demo\n" {
		t.Fatalf("owner/repo @main read failed: resp=%+v err=%v", slugResp, err)
	}
	if !hasMountAndRoot(slugRunner.runArgs[0], "/host/Projects/demo-app:/workspaces:ro", "/workspaces") {
		t.Fatalf("expected /host/Projects/demo-app:/workspaces:ro for owner/repo, got args: %v", slugRunner.runArgs[0])
	}
}

func TestRunOpOnRoot_GlobAndGrepHideAdoRepos(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	if err := os.MkdirAll(filepath.Join(root, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".ado-repos", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app", "main.go"), []byte("package main\n// NEEDLE_TOKEN\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ado-repos", "meta.json"), []byte(`{"token":"NEEDLE_TOKEN"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ado-repos", "nested", "secret.go"), []byte("package secret\n// NEEDLE_TOKEN\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	globResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpGlob,
		SlotID:  "slot-1",
		Pattern: "**/*",
	}, nil)
	if err != nil {
		t.Fatalf("glob failed: %v", err)
	}
	if len(globResp.Matches) != 1 || globResp.Matches[0] != "app/main.go" {
		t.Fatalf("expected only [app/main.go] from glob, got %v", globResp.Matches)
	}

	globSubResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpGlob,
		SlotID:  "slot-1",
		Subdir:  ".ado-repos/nested",
		Pattern: "**/*",
	}, nil)
	if err != nil {
		t.Fatalf("glob in .ado-repos subdir failed: %v", err)
	}
	if len(globSubResp.Matches) != 0 {
		t.Fatalf("expected 0 matches inside .ado-repos subdir, got %v", globSubResp.Matches)
	}

	grepResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpGrep,
		SlotID:  "slot-1",
		Pattern: "NEEDLE_TOKEN",
	}, nil)
	if err != nil {
		t.Fatalf("grep failed: %v", err)
	}
	if len(grepResp.Matches) != 1 || !strings.HasPrefix(grepResp.Matches[0], "app/main.go:") {
		t.Fatalf("expected only app/main.go match from grep, got %v", grepResp.Matches)
	}

	grepSubResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpGrep,
		SlotID:  "slot-1",
		Subdir:  ".ado-repos",
		Pattern: "NEEDLE_TOKEN",
	}, nil)
	if err != nil {
		t.Fatalf("grep in .ado-repos subdir failed: %v", err)
	}
	if len(grepSubResp.Matches) != 0 {
		t.Fatalf("expected 0 grep matches inside .ado-repos, got %v", grepSubResp.Matches)
	}
}

type stubProjectCloner struct {
	stubProjectResolver
	ensureCalls []struct {
		ref  string
		hint string
	}
	ensureID  *contracts.ProjectIdentity
	ensureErr error
}

func (s *stubProjectCloner) Clone(context.Context, contracts.ProjectCloneRequest) (*contracts.ProjectCloneResponse, error) {
	return nil, nil
}

func (s *stubProjectCloner) EnsureRepo(_ context.Context, projectRef string, remoteHint string) (*contracts.ProjectIdentity, error) {
	s.ensureCalls = append(s.ensureCalls, struct {
		ref  string
		hint string
	}{ref: projectRef, hint: remoteHint})
	if s.ensureErr != nil {
		return nil, s.ensureErr
	}
	if s.ensureID != nil {
		return s.ensureID, nil
	}
	return s.id, s.err
}

func TestManagerExecute_MainUsesEnsureRepoAndMapsRAMLocked(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "HELLO.md"), []byte("auto-cloned\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cloner := &stubProjectCloner{
		stubProjectResolver: stubProjectResolver{
			err: errors.New("ResolveIdentity should not be called when ProjectCloner is implemented"),
		},
		ensureID: &contracts.ProjectIdentity{
			ProjectKey:    "11223344",
			ProjectLabel:  "app",
			CanonicalRoot: workDir,
			BaseName:      "app",
		},
	}
	runner := &fakeRunner{workDir: workDir}
	mgr := New(Config{
		EngineImage:     "devcontainer-orchestrator:test",
		DockerBin:       "docker",
		ProjectResolver: cloner,
		Runner:          runner,
	})

	mainProf := &contracts.ProjectProfile{
		Version:      contracts.ProfileJSONVersion,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		GitUserName:  "demo[bot]",
		GitUserEmail: "1+demo[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceRAM,
		SecretKey:    "acme-key",
	}
	resp, err := mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: "acme/app",
		Path:    "HELLO.md",
		Profile: mainProf,
	})
	if err != nil {
		t.Fatalf("@main read with ProjectCloner failed: %v", err)
	}
	if resp.Content != "auto-cloned\n" {
		t.Fatalf("unexpected content: %q", resp.Content)
	}
	if len(cloner.ensureCalls) != 1 || cloner.ensureCalls[0].ref != "acme/app" || cloner.ensureCalls[0].hint != "" {
		t.Fatalf("expected 1 EnsureRepo call with acme/app, got %+v", cloner.ensureCalls)
	}

	// ErrAuthLocked from EnsureRepo must be mapped to ERR_RAM_LOCKED with Key and auth-unlock hint.
	cloner.ensureErr = contracts.NewError(contracts.ErrAuthLocked, `RAM forge secret "acme-key" is locked`).
		WithLocation("", 0, "acme-key")
	_, err = mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: "acme/app",
		Path:    "HELLO.md",
		Profile: mainProf,
	})
	if !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED, got %v", err)
	}
	ee, _ := contracts.AsEngineError(err)
	if ee.Key != "acme-key" || !strings.Contains(ee.Hint, "auth-unlock --key acme-key") {
		t.Fatalf("unexpected ERR_RAM_LOCKED metadata: %+v", ee)
	}
}

func TestManagerExecute_MainAutoFetchLocalOrigin(t *testing.T) {
	ctx := context.Background()
	bareDir := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, filepath.Dir(bareDir), "init", "--bare", "-b", "main", bareDir)

	seedDir := t.TempDir()
	runGit(t, seedDir, "init", "-b", "main")
	runGit(t, seedDir, "config", "user.name", "Seed")
	runGit(t, seedDir, "config", "user.email", "seed@example.com")
	if err := os.WriteFile(filepath.Join(seedDir, "VER.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, seedDir, "add", "VER.txt")
	runGit(t, seedDir, "commit", "-m", "v1")
	runGit(t, seedDir, "remote", "add", "origin", bareDir)
	runGit(t, seedDir, "push", "-u", "origin", "main")

	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	mirrorDir := filepath.Join(projectsRoot, "acme", "demo")
	if err := os.MkdirAll(filepath.Dir(mirrorDir), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, filepath.Dir(mirrorDir), "clone", bareDir, mirrorDir)
	if err := os.WriteFile(filepath.Join(mirrorDir, ".git", "ado-mirror"), []byte("true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Push v2 to bare origin after initial clone.
	if err := os.WriteFile(filepath.Join(seedDir, "VER.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, seedDir, "add", "VER.txt")
	runGit(t, seedDir, "commit", "-m", "v2")
	runGit(t, seedDir, "push", "origin", "main")

	runner := &fakeRunner{workDir: mirrorDir}
	mgr := New(Config{
		EngineImage:     "devcontainer-orchestrator:test",
		DockerBin:       "docker",
		ProjectsRoot:    projectsRoot,
		ProjectResolver: project.NewManager(projectsRoot, stateDir),
		Runner:          runner,
	})

	resp, err := mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: "acme/demo",
		Path:    "VER.txt",
	})
	if err != nil {
		t.Fatalf("@main read after remote update failed: %v", err)
	}
	if resp.Content != "v2\n" {
		t.Fatalf("expected @main EnsureRepo fetch to pull v2, got %q", resp.Content)
	}
}

func TestRunOpOnRoot_AtomicBatchEditAndRollback(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	initial := "alpha = \"1\"\nbeta = '2'\ngamma = $3 > out\n"
	wResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpWrite,
		SlotID:  "slot-1",
		Path:    "config.txt",
		Content: initial,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Mutually exclusive target/replacement and edits rejected.
	_, err = RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:             contracts.FSOpEdit,
		SlotID:         "slot-1",
		Path:           "config.txt",
		ExpectedSHA256: wResp.SHA256,
		EditTarget:     "alpha",
		Replacement:    "ALPHA",
		Edits:          []contracts.SlotFSEdit{{Target: "beta", Replacement: "BETA"}},
	}, nil)
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT when both target and edits are set, got %v", err)
	}

	// Atomic rollback: second edit fails -> file on disk must remain unchanged.
	_, err = RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:             contracts.FSOpEdit,
		SlotID:         "slot-1",
		Path:           "config.txt",
		ExpectedSHA256: wResp.SHA256,
		Edits: []contracts.SlotFSEdit{
			{Target: "alpha = \"1\"", Replacement: "alpha = \"ONE\""},
			{Target: "nonexistent", Replacement: "boom"},
		},
	}, nil)
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT for failing batch edit, got %v", err)
	}
	checkRead, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:     contracts.FSOpRead,
		SlotID: "slot-1",
		Path:   "config.txt",
	}, nil)
	if err != nil || checkRead.Content != initial || checkRead.SHA256 != wResp.SHA256 {
		t.Fatalf("file was modified despite failed batch edit: resp=%+v err=%v", checkRead, err)
	}

	// Batch edit success with special characters and CAS.
	eResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:             contracts.FSOpEdit,
		SlotID:         "slot-1",
		Path:           "config.txt",
		ExpectedSHA256: wResp.SHA256,
		Edits: []contracts.SlotFSEdit{
			{Target: "alpha = \"1\"", Replacement: "alpha = \"ONE\""},
			{Target: "gamma = $3 > out", Replacement: "gamma = '$3' >> out2"},
		},
	}, nil)
	if err != nil {
		t.Fatalf("batch edit failed: %v", err)
	}
	afterRead, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:     contracts.FSOpRead,
		SlotID: "slot-1",
		Path:   "config.txt",
	}, nil)
	want := "alpha = \"ONE\"\nbeta = '2'\ngamma = '$3' >> out2\n"
	if err != nil || afterRead.Content != want || afterRead.SHA256 != eResp.SHA256 {
		t.Fatalf("unexpected content after batch edit: got=%q want=%q err=%v", afterRead.Content, want, err)
	}
}

func TestManager_SessionOwnershipMatrix(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "hello.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ownerHash := hashSessionID("owner-sess")
	coordHash := hashSessionID("coord-sess")
	leases := map[string]*contracts.LeaseRecord{
		"slot-owned": {
			SlotID:            "slot-owned",
			State:             contracts.SlotStateActive,
			SessionSHA256:     ownerHash,
			RootSessionSHA256: coordHash,
			WorkspaceVolume:   "vol-slot-owned",
		},
	}

	runner := &fakeRunner{workDir: workDir}
	mgr := New(Config{
		EngineImage: "devcontainer-orchestrator:test",
		DockerBin:   "docker",
		LeaseLookup: func(id string) (*contracts.LeaseRecord, bool) {
			rec, ok := leases[id]
			return rec, ok
		},
		Runner: runner,
	})

	// Read is open to foreign session and coordinator.
	for _, sess := range []string{"", "foreign-sess", "coord-sess", "owner-sess"} {
		resp, err := mgr.Execute(ctx, contracts.SlotFSRequest{
			Op:        contracts.FSOpRead,
			SlotID:    "slot-owned",
			SessionID: sess,
			Path:      "hello.txt",
		})
		if err != nil || resp.Content != "hello\n" {
			t.Fatalf("read with session %q failed: resp=%+v err=%v", sess, resp, err)
		}
	}

	// Mutating ops (write/edit/put) rejected for foreign, coordinator, and missing session.
	for _, sess := range []string{"", "foreign-sess", "coord-sess"} {
		_, err := mgr.Execute(ctx, contracts.SlotFSRequest{
			Op:        contracts.FSOpWrite,
			SlotID:    "slot-owned",
			SessionID: sess,
			Path:      "hello.txt",
			Content:   "blocked\n",
		})
		if !contracts.IsCode(err, contracts.ErrForeignSession) {
			t.Fatalf("expected ERR_FOREIGN_SESSION for write with session %q, got %v", sess, err)
		}
		_, err = mgr.Execute(ctx, contracts.SlotFSRequest{
			Op:         contracts.FSOpPut,
			SlotID:     "slot-owned",
			SessionID:  sess,
			Path:       "bin.dat",
			DataBase64: base64.StdEncoding.EncodeToString([]byte("x")),
		})
		if !contracts.IsCode(err, contracts.ErrForeignSession) {
			t.Fatalf("expected ERR_FOREIGN_SESSION for put with session %q, got %v", sess, err)
		}
	}

	// Owner write succeeds.
	if _, err := mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:        contracts.FSOpWrite,
		SlotID:    "slot-owned",
		SessionID: "owner-sess",
		Path:      "hello.txt",
		Content:   "updated\n",
	}); err != nil {
		t.Fatalf("owner write failed: %v", err)
	}

	// Operator write succeeds without session.
	if _, err := mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:       contracts.FSOpWrite,
		SlotID:   "slot-owned",
		Operator: true,
		Path:     "hello.txt",
		Content:  "operator\n",
	}); err != nil {
		t.Fatalf("operator write failed: %v", err)
	}
}

func TestRunOpOnRoot_GrepSingleFile(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	outsideDir := t.TempDir()

	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "target.go"), []byte("package main\n// NEEDLE one\nfunc main() {}\n// NEEDLE two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "other.go"), []byte("// NEEDLE in sibling file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "binary.bin"), []byte("NEEDLE\x00binary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte("NEEDLE in git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("NEEDLE outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(root, "escape.txt")); err != nil {
		t.Fatal(err)
	}

	wantMatches := []string{
		"sub/target.go:2:// NEEDLE one",
		"sub/target.go:4:// NEEDLE two",
	}

	t.Run("via path field", func(t *testing.T) {
		resp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
			Op:      contracts.FSOpGrep,
			SlotID:  "slot-1",
			Path:    "sub/target.go",
			Pattern: "NEEDLE",
		}, nil)
		if err != nil {
			t.Fatalf("grep on single file via path failed: %v", err)
		}
		if len(resp.Matches) != len(wantMatches) || resp.Matches[0] != wantMatches[0] || resp.Matches[1] != wantMatches[1] {
			t.Fatalf("unexpected matches: got=%v want=%v", resp.Matches, wantMatches)
		}
	})

	t.Run("via subdir field", func(t *testing.T) {
		resp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
			Op:      contracts.FSOpGrep,
			SlotID:  "slot-1",
			Subdir:  "sub/target.go",
			Pattern: "NEEDLE",
		}, nil)
		if err != nil {
			t.Fatalf("grep on single file via subdir failed: %v", err)
		}
		if len(resp.Matches) != len(wantMatches) || resp.Matches[0] != wantMatches[0] || resp.Matches[1] != wantMatches[1] {
			t.Fatalf("unexpected matches: got=%v want=%v", resp.Matches, wantMatches)
		}
	})

	t.Run("no match in single file", func(t *testing.T) {
		resp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
			Op:      contracts.FSOpGrep,
			SlotID:  "slot-1",
			Path:    "sub/target.go",
			Pattern: "NO_SUCH_TOKEN",
		}, nil)
		if err != nil {
			t.Fatalf("grep on single file with no match failed: %v", err)
		}
		if len(resp.Matches) != 0 {
			t.Fatalf("expected 0 matches, got %v", resp.Matches)
		}
	})

	t.Run("binary single file skipped", func(t *testing.T) {
		resp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
			Op:      contracts.FSOpGrep,
			SlotID:  "slot-1",
			Path:    "sub/binary.bin",
			Pattern: "NEEDLE",
		}, nil)
		if err != nil {
			t.Fatalf("grep on binary single file failed: %v", err)
		}
		if len(resp.Matches) != 0 {
			t.Fatalf("expected 0 matches for binary file, got %v", resp.Matches)
		}
	})

	t.Run("hidden metadata file returns empty", func(t *testing.T) {
		resp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
			Op:      contracts.FSOpGrep,
			SlotID:  "slot-1",
			Path:    ".git/config",
			Pattern: "NEEDLE",
		}, nil)
		if err != nil {
			t.Fatalf("grep on hidden metadata file failed: %v", err)
		}
		if len(resp.Matches) != 0 {
			t.Fatalf("expected 0 matches for hidden metadata file, got %v", resp.Matches)
		}
	})

	t.Run("symlink escape rejected", func(t *testing.T) {
		_, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
			Op:      contracts.FSOpGrep,
			SlotID:  "slot-1",
			Path:    "escape.txt",
			Pattern: "NEEDLE",
		}, nil)
		if !contracts.IsCode(err, contracts.ErrPathEscape) {
			t.Fatalf("expected ERR_PATH_ESCAPE for symlink escape, got %v", err)
		}
	})

	t.Run("missing file returns invalid argument", func(t *testing.T) {
		_, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
			Op:      contracts.FSOpGrep,
			SlotID:  "slot-1",
			Path:    "sub/missing.go",
			Pattern: "NEEDLE",
		}, nil)
		if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("expected ERR_INVALID_ARGUMENT for missing file, got %v", err)
		}
	})
}

type spyProjectCloner struct {
	resolveID    *contracts.ProjectIdentity
	resolveErr   error
	ensureID     *contracts.ProjectIdentity
	ensureErr    error
	resolveCalls int
	ensureCalls  int
	lastProfile  *contracts.ProjectProfile
	lastCreds    string
}

func (s *spyProjectCloner) ResolveIdentity(_ context.Context, _ string) (*contracts.ProjectIdentity, error) {
	s.resolveCalls++
	if s.resolveErr != nil {
		return nil, s.resolveErr
	}
	return s.resolveID, nil
}

func (s *spyProjectCloner) Init(context.Context, contracts.InitRequest) (*contracts.InitResponse, error) {
	return nil, nil
}
func (s *spyProjectCloner) Create(context.Context, contracts.ProjectCreateRequest) (*contracts.ProjectCreateResponse, error) {
	return nil, nil
}
func (s *spyProjectCloner) Sync(context.Context, contracts.ProjectSyncRequest) (*contracts.ProjectSyncResponse, error) {
	return nil, nil
}
func (s *spyProjectCloner) SetRemote(context.Context, contracts.SetRemoteRequest) (*contracts.SetRemoteResponse, error) {
	return nil, nil
}
func (s *spyProjectCloner) Clone(context.Context, contracts.ProjectCloneRequest) (*contracts.ProjectCloneResponse, error) {
	return nil, nil
}
func (s *spyProjectCloner) EnsureRepo(ctx context.Context, _ string, _ string) (*contracts.ProjectIdentity, error) {
	s.ensureCalls++
	prof, creds := contracts.ProfileAuthFromContext(ctx)
	s.lastProfile = prof
	if creds != nil {
		s.lastCreds = creds.ForgeSecret
	}
	if s.ensureErr != nil {
		return nil, s.ensureErr
	}
	return s.ensureID, nil
}

func TestSlotFS_MainRequiresProfileOnUnclonedAndStripsCredentialsFromHelper(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("# Main Auth v3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	spy := &spyProjectCloner{
		resolveErr: contracts.NewError(contracts.ErrProjectNotFound, "not cloned yet"),
		ensureID: &contracts.ProjectIdentity{
			ProjectKey:    "1234abcd",
			ProjectLabel:  "demo-app",
			CanonicalRoot: workDir,
		},
	}
	runner := &inspectAwareRunner{
		workDir:    workDir,
		inspectOut: `[]`,
	}
	mgr := New(Config{
		EngineImage:     "devcontainer-orchestrator:test",
		DockerBin:       "docker",
		ProjectResolver: spy,
		Runner:          runner,
	})

	// 1. Uncloned @main without Profile fails fast with ERR_IDENTITY_MISSING before calling EnsureRepo.
	_, err := mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: "acme/demo-app",
		Path:    "README.md",
	})
	if !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ERR_IDENTITY_MISSING for uncloned @main without profile, got %v", err)
	}
	if spy.ensureCalls != 0 {
		t.Fatalf("expected EnsureRepo NOT to be called when Profile is nil on uncloned @main, got %d calls", spy.ensureCalls)
	}

	// 2. Invalid Profile on @main fails fast with ERR_INVALID_ARGUMENT before EnsureRepo.
	_, err = mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: "acme/demo-app",
		Path:    "README.md",
		Profile: &contracts.ProjectProfile{Version: 99, Auth: contracts.AuthModeApp},
	})
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT for malformed @main profile, got %v", err)
	}
	if spy.ensureCalls != 0 {
		t.Fatalf("expected EnsureRepo NOT called on invalid profile, got %d calls", spy.ensureCalls)
	}

	// 3. Valid Profile + EphemeralCredentials forwards WithProfileAuth to EnsureRepo and strips Credentials from helper stdin.
	validProf := &contracts.ProjectProfile{
		Version:      1,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		GitUserName:  "demo-bot[bot]",
		GitUserEmail: "99+demo-bot[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceFile,
		SecretFile:   "secrets/app.pem",
	}
	creds := &contracts.EphemeralCredentials{ForgeSecret: "ephemeral-pem-material"}
	resp, err := mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:          contracts.FSOpRead,
		SlotID:      "@main",
		Project:     "acme/demo-app",
		Path:        "README.md",
		Profile:     validProf,
		Credentials: creds,
	})
	if err != nil || resp.Content != "# Main Auth v3\n" {
		t.Fatalf("expected @main read with profile to succeed, got resp=%+v err=%v", resp, err)
	}
	if spy.ensureCalls != 1 || spy.lastProfile == nil || spy.lastProfile.AppID != "123456" || spy.lastCreds != "ephemeral-pem-material" {
		t.Fatalf("expected WithProfileAuth forwarded to EnsureRepo, got calls=%d prof=%+v creds=%q", spy.ensureCalls, spy.lastProfile, spy.lastCreds)
	}
	if runner.lastInput.Req.Credentials != nil {
		t.Fatalf("expected helperInput.Req.Credentials stripped before slotfs-helper stdin, got %+v", runner.lastInput.Req.Credentials)
	}
	if creds.ForgeSecret != "" {
		t.Fatalf("expected caller Credentials zero-cleared after Execute, got %q", creds.ForgeSecret)
	}
}
