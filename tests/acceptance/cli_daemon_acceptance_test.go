package acceptance

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func buildBinaries(t *testing.T, root string) (orchestratorBin, agentMCPBin string) {
	t.Helper()
	binDir := t.TempDir()
	orchestratorBin = filepath.Join(binDir, "devcontainer-orchestrator")
	agentMCPBin = filepath.Join(binDir, "agent-devcontainers-orchestrator-mcp")
	if runtime.GOOS == "windows" {
		orchestratorBin += ".exe"
		agentMCPBin += ".exe"
	}

	buildOne := func(pkg, out string) {
		cmd := exec.Command("go", "build", "-buildvcs=false", "-o", out, pkg)
		cmd.Dir = root
		if res, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s failed: %v\n%s", pkg, err, string(res))
		}
	}
	buildOne("./cmd/devcontainer-orchestrator", orchestratorBin)
	buildOne("./cmd/agent-devcontainers-orchestrator-mcp", agentMCPBin)
	return orchestratorBin, agentMCPBin
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func startDaemonProcess(t *testing.T, orchestratorBin, projectsRoot, stateDir, sockPath string, extraEnv []string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, orchestratorBin, "daemon",
		"--socket", sockPath,
		"--projects-root", projectsRoot,
		"--state-dir", stateDir,
	)
	env := append(os.Environ(), extraEnv...)
	env = append(env,
		"PROJECTS_ROOT="+projectsRoot,
		"STATE_DIR="+stateDir,
		"DEVCONTAINER_ORCHESTRATOR_SOCKET="+sockPath,
	)
	cmd.Env = env
	var stderr syncBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start devcontainer-orchestrator daemon: %v", err)
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	deadline := time.Now().Add(20 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sockPath); err == nil {
			conn, dErr := net.DialTimeout("unix", sockPath, 200*time.Millisecond)
			if dErr == nil {
				_ = conn.Close()
				ready = true
				break
			}
		}
		select {
		case wErr := <-waitDone:
			cancel()
			t.Fatalf("devcontainer-orchestrator daemon exited prematurely: %v\nstderr: %s", wErr, stderr.String())
		default:
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		cancel()
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
			<-waitDone
		}
		t.Fatalf("timed out waiting for daemon socket %s\nstderr: %s", sockPath, stderr.String())
	}

	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		cancel()
		select {
		case <-waitDone:
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-waitDone
		}
	})
}

func runCLI(t *testing.T, orchestratorBin string, stdinData string, args ...string) (string, string, int) {
	t.Helper()
	return runCLIWithEnv(t, orchestratorBin, nil, stdinData, args...)
}

func runCLIWithEnv(t *testing.T, orchestratorBin string, extraEnv []string, stdinData string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(orchestratorBin, args...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	if stdinData != "" {
		cmd.Stdin = strings.NewReader(stdinData)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	return outBuf.String(), errBuf.String(), code
}

// runOperatorCLIWithPTY runs an operator command with a real PTY attached to stderr
// while keeping stdin and stdout as clean pipes (so auth-unlock stdin piping and --json
// stdout parsing work identically to an interactive owner terminal).
func runOperatorCLIWithPTY(t *testing.T, orchestratorBin string, extraEnv []string, stdinData string, args ...string) (string, string, int) {
	t.Helper()
	pyScript := `
import json, os, pty, select, subprocess, sys, threading

bin_path = sys.argv[1]
cmd_args = sys.argv[2:]
stdin_data = os.environ.pop("_ADO_TEST_STDIN", "")

master_fd, slave_fd = pty.openpty()
proc = subprocess.Popen(
    [bin_path] + cmd_args,
    stdin=subprocess.PIPE,
    stdout=subprocess.PIPE,
    stderr=slave_fd,
)
os.close(slave_fd)

err_chunks = []
def drain_pty():
    while True:
        try:
            r, _, _ = select.select([master_fd], [], [], 0.2)
            if master_fd in r:
                data = os.read(master_fd, 4096)
                if not data:
                    break
                err_chunks.append(data)
        except OSError:
            break

t = threading.Thread(target=drain_pty, daemon=True)
t.start()

out_bytes, _ = proc.communicate(stdin_data.encode("utf-8"))
rc = proc.returncode
os.close(master_fd)
t.join(timeout=2)

err_text = b"".join(err_chunks).decode("utf-8", errors="replace")
print(json.dumps({
    "code": rc,
    "stdout": out_bytes.decode("utf-8", errors="replace"),
    "stderr": err_text,
}))
`
	pyArgs := append([]string{"-c", pyScript, orchestratorBin}, args...)
	cmd := exec.Command("python3", pyArgs...)
	env := append(os.Environ(), extraEnv...)
	env = append(env, "_ADO_TEST_STDIN="+stdinData)
	cmd.Env = env
	rawOut, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("runOperatorCLIWithPTY python wrapper failed: %v\n%s", err, string(rawOut))
	}
	var res struct {
		Code   int    `json:"code"`
		Stdout string `json:"stdout"`
		Stderr string `json:"stderr"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(rawOut), &res); err != nil {
		t.Fatalf("decode PTY wrapper output: %v\nraw=%s", err, string(rawOut))
	}
	return res.Stdout, res.Stderr, res.Code
}

func makeTarGzBase64(t *testing.T, files map[string]string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestCLI_InitProjectCreateSyncSetRemoteAndOperatorV1(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket daemon tests run inside Linux container")
	}

	root := repoRootDir(t)
	orchestratorBin, _ := buildBinaries(t, root)

	base := t.TempDir()
	projectsRoot := filepath.Join(base, "projects")
	stateDir := filepath.Join(base, "state")
	sockPath := filepath.Join(base, "run", "orchestrator.sock")
	if err := os.MkdirAll(projectsRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	startDaemonProcess(t, orchestratorBin, projectsRoot, stateDir, sockPath, nil)

	// Verify socket permissions 0600
	sockInfo, err := os.Stat(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if sockInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected daemon socket mode 0600, got %o", sockInfo.Mode().Perm())
	}

	// 1. init on a temp git repo (preserving existing base devcontainer.json)
	repoDir := filepath.Join(base, "existing-repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	baseDC := `{"name":"team-base","image":"node:24.11-alpine3.22"}`
	if err := os.WriteFile(filepath.Join(repoDir, ".devcontainer", "devcontainer.json"), []byte(baseDC), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repoDir, "init", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, string(out))
	}

	sockEnv := []string{"DEVCONTAINER_ORCHESTRATOR_SOCKET=" + sockPath}

	stdout, stderr, code := runCLIWithEnv(t, orchestratorBin, sockEnv, "", "init", "--project", repoDir, "--json")
	if code != 0 {
		t.Fatalf("init failed (code=%d): stderr=%s stdout=%s", code, stderr, stdout)
	}
	var initResp contracts.InitResponse
	if err := json.Unmarshal([]byte(stdout), &initResp); err != nil {
		t.Fatalf("decode init JSON: %v\n%s", err, stdout)
	}
	if len(initResp.ProjectKey) != 8 || initResp.ProjectLabel == "" {
		t.Fatalf("unexpected init identity: %+v", initResp)
	}
	for _, fn := range []string{".gitignore", "devcontainer.json", "README.md", "AGENTS.md"} {
		p := filepath.Join(repoDir, ".devcontainer", "agent-devcontainer", fn)
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected generated template %s: %v", p, err)
		}
	}
	gotBase, _ := os.ReadFile(filepath.Join(repoDir, ".devcontainer", "devcontainer.json"))
	if string(gotBase) != baseDC {
		t.Fatalf("init mutated existing team devcontainer.json: %s", string(gotBase))
	}

	// 2. project_create
	stdout, stderr, code = runCLIWithEnv(t, orchestratorBin, sockEnv, "", "project_create", "--name", "alpha-app", "--json")
	if code != 0 {
		t.Fatalf("project_create failed (code=%d): stderr=%s stdout=%s", code, stderr, stdout)
	}
	var createResp contracts.ProjectCreateResponse
	if err := json.Unmarshal([]byte(stdout), &createResp); err != nil {
		t.Fatalf("decode project_create JSON: %v\n%s", err, stdout)
	}
	if createResp.Branch != "main" || createResp.ProjectLabel != "alpha-app" {
		t.Fatalf("unexpected project_create response: %+v", createResp)
	}
	if out, err := exec.Command("git", "-C", createResp.RepoRoot, "rev-parse", "--verify", "HEAD").CombinedOutput(); err != nil {
		t.Fatalf("expected initial commit in project_create repo: %v (%s)", err, string(out))
	}

	// 3. project_sync (files map + archive_base64) stripping .env, *.env, *.pem, *.key, .git/
	syncReq := contracts.ProjectSyncRequest{
		Name: "synced-app",
		Files: map[string]string{
			"README.md":         "# Synced\n",
			"src/main.go":       "package main\n",
			".env":              "SECRET=drop\n",
			"config/prod.env":   "SECRET=drop2\n",
			"certs/tls.pem":     "PEM_DROP\n",
			"certs/private.key": "KEY_DROP\n",
			".git/config":       "GIT_DROP\n",
			"sub/.git/HEAD":     "GIT_DROP2\n",
		},
	}
	syncReqBytes, _ := json.Marshal(syncReq)
	stdout, stderr, code = runCLIWithEnv(t, orchestratorBin, sockEnv, string(syncReqBytes), "project_sync", "--stdin-json", "--json")
	if code != 0 {
		t.Fatalf("project_sync failed (code=%d): stderr=%s stdout=%s", code, stderr, stdout)
	}
	var syncResp contracts.ProjectSyncResponse
	if err := json.Unmarshal([]byte(stdout), &syncResp); err != nil {
		t.Fatalf("decode project_sync JSON: %v\n%s", err, stdout)
	}
	if !syncResp.InitialCommit || len(syncResp.StrippedFiles) != 6 {
		t.Fatalf("unexpected project_sync response: %+v", syncResp)
	}
	for _, secretRel := range []string{".env", "config/prod.env", "certs/tls.pem", "certs/private.key", ".git/config", "sub/.git/HEAD"} {
		target := filepath.Join(syncResp.RepoRoot, filepath.FromSlash(secretRel))
		if secretRel == ".git/config" {
			rawCfg, _ := os.ReadFile(target)
			if strings.Contains(string(rawCfg), "GIT_DROP") {
				t.Fatalf("synced .git/config overwrote repo git config")
			}
			continue
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("stripped secret path %s must not exist on disk", target)
		}
	}
	if _, err := os.Stat(filepath.Join(syncResp.RepoRoot, "src", "main.go")); err != nil {
		t.Fatalf("expected synced file src/main.go: %v", err)
	}

	// Also verify archive_base64 stripping
	archB64 := makeTarGzBase64(t, map[string]string{
		"app.txt":      "ok\n",
		".env":         "DROP_ARCHIVE_ENV\n",
		"key.pem":      "DROP_ARCHIVE_PEM\n",
		".git/objects": "DROP_ARCHIVE_GIT\n",
	})
	archReqBytes, _ := json.Marshal(contracts.ProjectSyncRequest{
		Name:          "synced-archive",
		ArchiveBase64: archB64,
	})
	stdout, stderr, code = runCLIWithEnv(t, orchestratorBin, sockEnv, string(archReqBytes), "project_sync", "--stdin-json", "--json")
	if code != 0 {
		t.Fatalf("project_sync archive failed (code=%d): stderr=%s", code, stderr)
	}
	var archResp contracts.ProjectSyncResponse
	_ = json.Unmarshal([]byte(stdout), &archResp)
	if len(archResp.StrippedFiles) != 3 {
		t.Fatalf("expected 3 stripped files from archive, got %+v", archResp.StrippedFiles)
	}
	if _, err := os.Stat(filepath.Join(archResp.RepoRoot, ".env")); !os.IsNotExist(err) {
		t.Fatalf("archive .env should have been stripped")
	}

	// 4. set_remote
	wantRemote := "https://github.com/example-org/synced-app.git"
	stdout, stderr, code = runCLIWithEnv(t, orchestratorBin, sockEnv, "", "set_remote", "--project", "synced-app", "--remote", wantRemote, "--json")
	if code != 0 {
		t.Fatalf("set_remote failed (code=%d): stderr=%s stdout=%s", code, stderr, stdout)
	}
	var remResp contracts.SetRemoteResponse
	_ = json.Unmarshal([]byte(stdout), &remResp)
	if remResp.RemoteURL != wantRemote {
		t.Fatalf("unexpected set_remote response: %+v", remResp)
	}
	gotRemote, err := exec.Command("git", "-C", syncResp.RepoRoot, "remote", "get-url", "origin").Output()
	if err != nil || strings.TrimSpace(string(gotRemote)) != wantRemote {
		t.Fatalf("expected git remote %q, got %q (err=%v)", wantRemote, string(gotRemote), err)
	}

	// 5. operator pool --json v1 schema + pause/quota round-trips (requires owner TTY)
	stdout, stderr, code = runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "pool", "--socket", sockPath, "--json")
	if code != 0 {
		t.Fatalf("operator pool failed (code=%d): stderr=%s", code, stderr)
	}
	var rawPool map[string]any
	if err := json.Unmarshal([]byte(stdout), &rawPool); err != nil {
		t.Fatalf("decode operator pool JSON: %v\n%s", err, stdout)
	}
	for _, key := range []string{
		"version", "paused", "idle_limit_sec", "ephemeral_idle_limit_sec",
		"ram", "exec_queue_depth", "caches", "cleaners", "holder_quotas", "slots", "projects",
	} {
		if _, ok := rawPool[key]; !ok {
			t.Fatalf("operator pool v1 JSON missing required field %q; got %s", key, stdout)
		}
	}
	if rawPool["version"] != "v1" {
		t.Fatalf("expected version=v1, got %v", rawPool["version"])
	}

	// Pause on -> verify acquire rejected with ERR_PAUSED -> pause off
	stdout, stderr, code = runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "pause", "--socket", sockPath, "--on", "--json")
	if code != 0 {
		t.Fatalf("operator pause --on failed: %s", stderr)
	}
	var pausedPool contracts.PoolStatusV1
	_ = json.Unmarshal([]byte(stdout), &pausedPool)
	if !pausedPool.Paused {
		t.Fatalf("expected paused=true")
	}
	acqOut, acqErr, acqCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "", "acquire", "--project", "alpha-app", "--holder", "alice/chat-1", "--json")
	if acqCode == 0 || (!strings.Contains(acqOut, string(contracts.ErrPaused)) && !strings.Contains(acqErr, string(contracts.ErrPaused))) {
		t.Fatalf("expected ERR_PAUSED while paused, got code=%d stdout=%s stderr=%s", acqCode, acqOut, acqErr)
	}

	stdout, stderr, code = runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "pause", "--socket", sockPath, "--off", "--json")
	if code != 0 {
		t.Fatalf("operator pause --off failed: %s", stderr)
	}
	_ = json.Unmarshal([]byte(stdout), &pausedPool)
	if pausedPool.Paused {
		t.Fatalf("expected paused=false after --off")
	}

	// Quota set/get round-trip
	stdout, stderr, code = runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "quota", "set", "--socket", sockPath, "--holder", "alice/laptop", "--max", "2", "--json")
	if code != 0 {
		t.Fatalf("operator quota set failed: %s", stderr)
	}
	var quotaResp contracts.QuotaResponseV1
	_ = json.Unmarshal([]byte(stdout), &quotaResp)
	if quotaResp.Version != "v1" || quotaResp.HolderQuotas["alice/laptop"] != 2 {
		t.Fatalf("unexpected quota set response: %+v", quotaResp)
	}
	stdout, stderr, code = runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "quota", "get", "--socket", sockPath, "--json")
	if code != 0 {
		t.Fatalf("operator quota get failed: %s", stderr)
	}
	quotaResp = contracts.QuotaResponseV1{}
	_ = json.Unmarshal([]byte(stdout), &quotaResp)
	if quotaResp.HolderQuotas["alice/laptop"] != 2 {
		t.Fatalf("quota get did not persist alice/laptop=2: %+v", quotaResp)
	}

	// Sanity check pool projects reflects created/synced projects
	stdout, _, code = runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "pool", "--socket", sockPath, "--json")
	if code != 0 {
		t.Fatalf("operator pool second read failed")
	}
	var finalPool contracts.PoolStatusV1
	_ = json.Unmarshal([]byte(stdout), &finalPool)
	if len(finalPool.Projects) < 2 {
		t.Fatalf("expected >= 2 registered projects in pool telemetry, got %d", len(finalPool.Projects))
	}

	// 6. Verify owner/repo slug and Windows client path resolution mapped to PROJECTS_ROOT
	for _, projIdent := range []string{
		"example-org/synced-app",
		`C:\Users\dev\IdeaProjects\synced-app`,
	} {
		stOut, stErr, stCode := runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "status", "--socket", sockPath, "--project", projIdent, "--json")
		if stCode != 0 {
			t.Fatalf("operator status --project %q failed (code=%d): %s", projIdent, stCode, stErr)
		}
		var stPool contracts.PoolStatusV1
		if err := json.Unmarshal([]byte(stOut), &stPool); err != nil || stPool.Version != "v1" {
			t.Fatalf("invalid operator status JSON for %q: %v (%s)", projIdent, err, stOut)
		}
	}
}

func TestCLI_OperatorFullLifecycleSurfaceAndPathMapping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket daemon tests run inside Linux container")
	}

	root := repoRootDir(t)
	orchestratorBin, _ := buildBinaries(t, root)

	base := t.TempDir()
	projectsRoot := filepath.Join(base, "projects")
	stateDir := filepath.Join(base, "state")
	volsDir := filepath.Join(base, "vols")
	sockPath := filepath.Join(base, "run", "orchestrator.sock")
	for _, d := range []string{projectsRoot, stateDir, volsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	shimDir := setupShims(t, orchestratorBin, volsDir)
	extraEnv := []string{
		"PATH=" + shimDir + ":" + os.Getenv("PATH"),
		"DOCKER_BIN=" + filepath.Join(shimDir, "docker"),
	}
	startDaemonProcess(t, orchestratorBin, projectsRoot, stateDir, sockPath, extraEnv)

	sockEnv := []string{"DEVCONTAINER_ORCHESTRATOR_SOCKET=" + sockPath}

	// Sync a project with remote URL so owner/repo and client path resolve to it
	syncReqBytes, _ := json.Marshal(contracts.ProjectSyncRequest{
		Name:      "op-app",
		RemoteURL: "https://github.com/acme-corp/op-app.git",
		Files:     map[string]string{"hello.txt": "operator-main-content\n"},
	})
	_, stderr, code := runCLIWithEnv(t, orchestratorBin, sockEnv, string(syncReqBytes), "project_sync", "--stdin-json", "--json")
	if code != 0 {
		t.Fatalf("project_sync failed: %s", stderr)
	}

	// operator fs read @main via owner/repo and via Windows client path
	for _, projIdent := range []string{
		"acme-corp/op-app",
		`C:\Users\alice\IdeaProjects\op-app`,
	} {
		fsOut, fsErr, fsCode := runOperatorCLIWithPTY(t, orchestratorBin, nil, `{"path":"hello.txt"}`, "operator", "fs", "read", "@main", "--socket", sockPath, "--project", projIdent, "--stdin-json")
		if fsCode != 0 {
			t.Fatalf("operator fs read @main (%q) failed: %s", projIdent, fsErr)
		}
		var fsResp contracts.SlotFSResponse
		if err := json.Unmarshal([]byte(fsOut), &fsResp); err != nil || !strings.Contains(fsResp.Content, "operator-main-content") {
			t.Fatalf("unexpected operator fs read output for %q: %s (err=%v)", projIdent, fsOut, err)
		}
	}

	// operator acquire -> lease-check -> exec -> park -> resume -> release
	acqOut, acqErr, acqCode := runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "acquire", "--socket", sockPath, "--holder", "op-holder", "--session", "sess-1", "--inline-json", `{"image":"node:24.11-alpine3.22"}`, "--json")
	if acqCode != 0 {
		t.Fatalf("operator acquire failed (code=%d): %s", acqCode, acqErr)
	}
	var acq contracts.AcquireResponse
	if err := json.Unmarshal([]byte(acqOut), &acq); err != nil || acq.SlotID == "" || acq.LeaseToken != "" {
		t.Fatalf("unexpected operator acquire response (want SlotID and empty LeaseToken): %s (err=%v)", acqOut, err)
	}

	lcOut, lcErr, lcCode := runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "lease-check", acq.SlotID, "--socket", sockPath, "--session", "sess-1", "--json")
	if lcCode != 0 {
		t.Fatalf("operator lease-check failed (code=%d): %s", lcCode, lcErr)
	}
	var lc contracts.LeaseCheckResponse
	if err := json.Unmarshal([]byte(lcOut), &lc); err != nil || !lc.Valid {
		t.Fatalf("expected valid lease-check, got %s (err=%v)", lcOut, err)
	}

	exOut, exErr, exCode := runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "exec", acq.SlotID, "--socket", sockPath, "--json", "--", "echo", "op-ok")
	if exCode != 0 {
		t.Fatalf("operator exec failed (code=%d): %s", exCode, exErr)
	}
	var ex contracts.ExecResponse
	if err := json.Unmarshal([]byte(exOut), &ex); err != nil || !strings.Contains(ex.Stdout, "op-ok") {
		t.Fatalf("unexpected operator exec output: %s (err=%v)", exOut, err)
	}

	pkOut, pkErr, pkCode := runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "park", acq.SlotID, "--socket", sockPath, "--holder", "op-holder", "--reason", "idle", "--json")
	if pkCode != 0 {
		t.Fatalf("operator park failed: %s", pkErr)
	}
	var pk contracts.ParkResponse
	if err := json.Unmarshal([]byte(pkOut), &pk); err != nil || pk.State != contracts.SlotStateParked {
		t.Fatalf("expected parked state, got %s (err=%v)", pkOut, err)
	}

	rsOut, rsErr, rsCode := runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "resume", acq.SlotID, "--socket", sockPath, "--holder", "op-holder", "--json")
	if rsCode != 0 {
		t.Fatalf("operator resume failed: %s", rsErr)
	}
	var rs contracts.ResumeResponse
	if err := json.Unmarshal([]byte(rsOut), &rs); err != nil || rs.State != contracts.SlotStateActive {
		t.Fatalf("expected active state after resume, got %s (err=%v)", rsOut, err)
	}

	rlOut, rlErr, rlCode := runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "release", acq.SlotID, "--socket", sockPath, "--holder", "op-holder", "--discard", "--json")
	if rlCode != 0 {
		t.Fatalf("operator release failed: %s", rlErr)
	}
	var rl contracts.ReleaseResponse
	if err := json.Unmarshal([]byte(rlOut), &rl); err != nil || !rl.Released {
		t.Fatalf("expected released=true, got %s (err=%v)", rlOut, err)
	}
	_ = fmt.Sprintf("verified operator lifecycle for %s", acq.SlotID)
}

func TestCLI_PoolCPULimitStartupTelemetryAndAcquireEnforcement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket daemon tests run inside Linux container")
	}

	root := repoRootDir(t)
	orchestratorBin, _ := buildBinaries(t, root)

	t.Run("rejects_invalid_pool_cpu_limit_on_startup", func(t *testing.T) {
		for _, rawLimit := range []string{"0", "-1", "abc", "0.001", "NaN"} {
			t.Run(rawLimit, func(t *testing.T) {
				base := t.TempDir()
				projectsRoot := filepath.Join(base, "projects")
				stateDir := filepath.Join(base, "state")
				sockPath := filepath.Join(base, "run", "orchestrator.sock")
				_ = os.MkdirAll(projectsRoot, 0o755)
				_ = os.MkdirAll(stateDir, 0o755)

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, orchestratorBin, "daemon",
					"--socket", sockPath,
					"--projects-root", projectsRoot,
					"--state-dir", stateDir,
				)
				cmd.Env = append(os.Environ(),
					"PROJECTS_ROOT="+projectsRoot,
					"STATE_DIR="+stateDir,
					"DEVCONTAINER_ORCHESTRATOR_SOCKET="+sockPath,
					"POOL_CPU_LIMIT="+rawLimit,
				)
				out, err := cmd.CombinedOutput()
				if err == nil {
					t.Fatalf("expected daemon startup failure for POOL_CPU_LIMIT=%q, but exited 0 (out=%s)", rawLimit, string(out))
				}
				if !strings.Contains(string(out), "POOL_CPU_LIMIT") {
					t.Fatalf("expected POOL_CPU_LIMIT error detail for %q, got: %s", rawLimit, string(out))
				}
			})
		}
	})

	t.Run("reports_pool_cpu_limit_and_enforces_acquire", func(t *testing.T) {
		base := t.TempDir()
		projectsRoot := filepath.Join(base, "projects")
		stateDir := filepath.Join(base, "state")
		volsDir := filepath.Join(base, "vols")
		sockPath := filepath.Join(base, "run", "orchestrator.sock")
		for _, d := range []string{projectsRoot, stateDir, volsDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		ghSrv, edPriv := startAcceptanceFakeGitHub(t)
		shimDir := setupShims(t, orchestratorBin, volsDir)
		startDaemonProcess(t, orchestratorBin, projectsRoot, stateDir, sockPath, []string{
			"PATH=" + shimDir + ":" + os.Getenv("PATH"),
			"DOCKER_BIN=" + filepath.Join(shimDir, "docker"),
			"POOL_CPU_LIMIT=4.5",
			"ADO_GITHUB_API_BASE=" + ghSrv.URL,
		})

		sockEnv := []string{"DEVCONTAINER_ORCHESTRATOR_SOCKET=" + sockPath}
		stdout, stderr, code := runOperatorCLIWithPTY(t, orchestratorBin, nil, "", "operator", "pool", "--socket", sockPath, "--json")
		if code != 0 {
			t.Fatalf("operator pool failed (code=%d): %s", code, stderr)
		}
		var rawPool map[string]any
		if err := json.Unmarshal([]byte(stdout), &rawPool); err != nil {
			t.Fatalf("decode raw pool JSON: %v\n%s", err, stdout)
		}
		if rawVal, ok := rawPool["pool_cpu_limit"].(float64); !ok || rawVal != 4.5 {
			t.Fatalf("expected pool_cpu_limit=4.5 in operator pool JSON, got %v (%s)", rawPool["pool_cpu_limit"], stdout)
		}
		var pool contracts.PoolStatusV1
		if err := json.Unmarshal([]byte(stdout), &pool); err != nil {
			t.Fatalf("decode PoolStatusV1: %v", err)
		}
		if pool.PoolCPULimit != 4.5 {
			t.Fatalf("expected PoolStatusV1.PoolCPULimit=4.5, got %v", pool.PoolCPULimit)
		}

		// Project devcontainer.json requesting 6 CPUs must fail with ERR_SLOT_EXCEEDS_POOL_CPU
		repoDir := filepath.Join(base, "cpu-heavy-repo")
		agentDir := filepath.Join(repoDir, ".devcontainer", "agent-devcontainer")
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "-C", repoDir, "init", "-b", "main").CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, string(out))
		}
		if err := os.WriteFile(filepath.Join(agentDir, "devcontainer.json"), []byte(`{"image":"node:24.11-alpine3.22","hostRequirements":{"cpus":6}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cpuProf := `{"version":1,"auth":"token","git_user_name":"Hanzhad Agent","git_user_email":"agent@hanzhad.example","secret_source":"ram","secret_key":"cpu-pat","signing_source":"ram","signing_key":"cpu-sign"}`
		if err := os.WriteFile(filepath.Join(agentDir, "profile.json"), []byte(cpuProf), 0o644); err != nil {
			t.Fatal(err)
		}
		_, _, _ = runOperatorCLIWithPTY(t, orchestratorBin, nil, "tok_cpu_test\n", "auth-unlock", "--socket", sockPath, "--key", "cpu-pat", "--json")
		_, _, _ = runOperatorCLIWithPTY(t, orchestratorBin, nil, edPriv+"\n", "auth-unlock", "--socket", sockPath, "--key", "cpu-sign", "--kind", "signing", "--json")

		acqOut, acqErr, acqCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "", "acquire", "--project", repoDir, "--holder", "cpu-test", "--json")
		if acqCode == 0 || (!strings.Contains(acqOut, string(contracts.ErrSlotExceedsPoolCPU)) && !strings.Contains(acqErr, string(contracts.ErrSlotExceedsPoolCPU))) {
			t.Fatalf("expected %s for project cpus=6 > 4.5, got code=%d stdout=%s stderr=%s", contracts.ErrSlotExceedsPoolCPU, acqCode, acqOut, acqErr)
		}

		// Inline devcontainer.json requesting 4.6 CPUs must also fail with ERR_SLOT_EXCEEDS_POOL_CPU
		inlineOut, inlineErr, inlineCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "", "acquire", "--holder", "cpu-test", "--inline-json", `{"image":"node:24.11-alpine3.22","hostRequirements":{"cpus":4.6}}`, "--json")
		if inlineCode == 0 || (!strings.Contains(inlineOut, string(contracts.ErrSlotExceedsPoolCPU)) && !strings.Contains(inlineErr, string(contracts.ErrSlotExceedsPoolCPU))) {
			t.Fatalf("expected %s for inline cpus=4.6 > 4.5, got code=%d stdout=%s stderr=%s", contracts.ErrSlotExceedsPoolCPU, inlineCode, inlineOut, inlineErr)
		}

		// Boundary: cpus == 4.5 succeeds
		okOut, okErr, okCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "", "acquire", "--holder", "cpu-test", "--inline-json", `{"image":"node:24.11-alpine3.22","hostRequirements":{"cpus":4.5}}`, "--json")
		if okCode != 0 {
			t.Fatalf("expected acquire with cpus=4.5 <= 4.5 to succeed, got code=%d stderr=%s stdout=%s", okCode, okErr, okOut)
		}
		var acq contracts.AcquireResponse
		if err := json.Unmarshal([]byte(okOut), &acq); err != nil || acq.SlotID == "" {
			t.Fatalf("decode acquire response: %v (%s)", err, okOut)
		}
		_, relErr, relCode := runCLIWithEnv(t, orchestratorBin, sockEnv, "", "release", "--slot", acq.SlotID, "--holder", "cpu-test", "--discard", "--json")
		if relCode != 0 {
			t.Fatalf("release failed: %s", relErr)
		}
	})
}

func TestTwoAxisAuthUnlockStatusAndDoctor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("acceptance test requires Unix domain sockets and POSIX shims")
	}

	root := repoRootDir(t)
	orchestratorBin, _ := buildBinaries(t, root)
	base := t.TempDir()
	projectsRoot := filepath.Join(base, "projects")
	stateDir := filepath.Join(base, "state")
	volsDir := filepath.Join(base, "vols")
	sockPath := filepath.Join(base, "run", "orchestrator.sock")
	for _, d := range []string{projectsRoot, stateDir, volsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	ghSrv, edPriv := startAcceptanceFakeGitHub(t)
	shimDir := setupShims(t, orchestratorBin, volsDir)
	startDaemonProcess(t, orchestratorBin, projectsRoot, stateDir, sockPath, []string{
		"PATH=" + shimDir + ":" + os.Getenv("PATH"),
		"DOCKER_BIN=" + filepath.Join(shimDir, "docker"),
		"ADO_GITHUB_API_BASE=" + ghSrv.URL,
	})

	sockEnv := []string{"DEVCONTAINER_ORCHESTRATOR_SOCKET=" + sockPath}

	// Create a project via CLI so it is registered in STATE_DIR/labels.
	out, stderr, code := runCLIWithEnv(t, orchestratorBin, sockEnv, "", "project_create", "--name", "twoaxis", "--json")
	if code != 0 {
		t.Fatalf("project_create failed (code=%d): %s", code, stderr)
	}
	var created contracts.ProjectCreateResponse
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatalf("decode project_create: %v (%s)", err, out)
	}

	profPath := filepath.Join(created.RepoRoot, ".devcontainer", "agent-devcontainer", "profile.json")

	// 1. Invalid profile.json auth mode fails doctor with ERR_INVALID_ARGUMENT.
	if err := os.WriteFile(profPath, []byte(`{"version":1,"auth":"ram","git_user_name":"Dev","git_user_email":"dev@example.com","secret_source":"ram","secret_key":"k"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	docOut, _, _ := runCLIWithEnv(t, orchestratorBin, sockEnv, "", "doctor", "--project", created.RepoRoot, "--json")
	if !strings.Contains(docOut, string(contracts.ErrInvalidArgument)) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT in doctor output, got: %s", docOut)
	}

	// 2. Named RAM forge key + named RAM signing key in profile.json.
	validProf := `{"version":1,"auth":"token","git_user_name":"Hanzhad Agent","git_user_email":"agent@hanzhad.example","secret_source":"ram","secret_key":"shared-pat","signing_source":"ram","signing_key":"shared-sign"}`
	if err := os.WriteFile(profPath, []byte(validProf), 0o644); err != nil {
		t.Fatal(err)
	}

	// Status before unlock reports locked RAM forge and signing keys.
	statusOut, stderr, code := runCLIWithEnv(t, orchestratorBin, sockEnv, "", "status", "--project", created.RepoRoot, "--json")
	if code != 0 {
		t.Fatalf("status failed (code=%d): %s", code, stderr)
	}
	var status contracts.PoolStatusV1
	if err := json.Unmarshal([]byte(statusOut), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if len(status.Projects) != 1 {
		t.Fatalf("expected 1 project, got %+v", status.Projects)
	}
	p := status.Projects[0]
	if p.AuthMode != contracts.AuthModeToken || p.SecretSource != contracts.SecretSourceRAM || p.SecretKey != "shared-pat" || p.RAMUnlocked ||
		p.SigningSource != contracts.SigningSourceRAM || p.SigningKey != "shared-sign" || p.SigningUnlocked {
		t.Fatalf("unexpected locked project telemetry: %+v", p)
	}

	// Unlock forge secret via --project (resolving secret_key=shared-pat from profile.json) using owner TTY + stdin pipe.
	unlockOut, stderr, code := runOperatorCLIWithPTY(t, orchestratorBin, nil, "ghp_SharedPatToken12345\n", "auth-unlock", "--socket", sockPath, "--project", created.RepoRoot, "--json")
	if code != 0 {
		t.Fatalf("auth-unlock --project failed (code=%d): %s", code, stderr)
	}
	var unlockResp contracts.AuthUnlockResponse
	if err := json.Unmarshal([]byte(unlockOut), &unlockResp); err != nil {
		t.Fatalf("decode auth-unlock response: %v", err)
	}
	if unlockResp.Key != "shared-pat" || unlockResp.Kind != contracts.SecretKindForge {
		t.Fatalf("expected resolved key shared-pat / forge, got %+v", unlockResp)
	}

	// Unlock signing secret via --key --kind signing.
	signUnlockOut, stderr, code := runOperatorCLIWithPTY(t, orchestratorBin, nil, edPriv+"\n", "auth-unlock", "--socket", sockPath, "--key", "shared-sign", "--kind", "signing", "--json")
	if code != 0 {
		t.Fatalf("auth-unlock --key --kind signing failed (code=%d): %s", code, stderr)
	}
	var signResp contracts.AuthUnlockResponse
	if err := json.Unmarshal([]byte(signUnlockOut), &signResp); err != nil {
		t.Fatalf("decode signing auth-unlock response: %v", err)
	}
	if signResp.Key != "shared-sign" || signResp.Kind != contracts.SecretKindSigning {
		t.Fatalf("expected shared-sign / signing, got %+v", signResp)
	}

	// Status after unlock reports both unlocked.
	statusOut, stderr, code = runCLIWithEnv(t, orchestratorBin, sockEnv, "", "status", "--project", created.RepoRoot, "--json")
	if code != 0 {
		t.Fatalf("status after unlock failed (code=%d): %s", code, stderr)
	}
	if err := json.Unmarshal([]byte(statusOut), &status); err != nil {
		t.Fatalf("decode status after unlock: %v", err)
	}
	p = status.Projects[0]
	if !p.RAMUnlocked || !p.SigningUnlocked {
		t.Fatalf("expected ram_unlocked=true and signing_unlocked=true, got %+v", p)
	}

	// Doctor reports all 2-axis Auth v3 fields cleanly.
	docOut, _, _ = runCLIWithEnv(t, orchestratorBin, sockEnv, "", "doctor", "--project", created.RepoRoot, "--json")
	for _, want := range []string{"secret_source=ram", "secret_key=shared-pat", "ram_unlocked=true", "signing_source=ram", "signing_key=shared-sign", "signing_unlocked=true"} {
		if !strings.Contains(docOut, want) {
			t.Fatalf("expected %q in doctor output, got: %s", want, docOut)
		}
	}
}

var (
	accKeyOnce   sync.Once
	accEdPrivPEM string
	accEdPubLine string
)

func startAcceptanceFakeGitHub(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	accKeyOnce.Do(func() {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			panic(err)
		}
		wU32 := func(b *bytes.Buffer, v uint32) { var r [4]byte; binary.BigEndian.PutUint32(r[:], v); b.Write(r[:]) }
		wStr := func(b *bytes.Buffer, d []byte) { wU32(b, uint32(len(d))); b.Write(d) }
		var pubBuf, privSec, full bytes.Buffer
		wStr(&pubBuf, []byte("ssh-ed25519"))
		wStr(&pubBuf, pub)
		pubBlob := pubBuf.Bytes()
		wU32(&privSec, 0x2468ace0)
		wU32(&privSec, 0x2468ace0)
		wStr(&privSec, []byte("ssh-ed25519"))
		wStr(&privSec, pub)
		wStr(&privSec, priv)
		wStr(&privSec, []byte("acc-test"))
		for i, pad := 1, (8-(privSec.Len()%8))%8; i <= pad; i++ {
			privSec.WriteByte(byte(i))
		}
		full.WriteString("openssh-key-v1\x00")
		wStr(&full, []byte("none"))
		wStr(&full, []byte("none"))
		wStr(&full, nil)
		wU32(&full, 1)
		wStr(&full, pubBlob)
		wStr(&full, privSec.Bytes())
		accEdPrivPEM = string(pem.EncodeToMemory(&pem.Block{Type: "OPENSSH PRIVATE KEY", Bytes: full.Bytes()}))
		accEdPubLine = "ssh-ed25519 " + base64.StdEncoding.EncodeToString(pubBlob) + " acc-test"
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			if !strings.HasPrefix(authHdr, "Bearer ") || strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer ")) == "" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":7001,"login":"hanzhad-agent","name":"Hanzhad Agent","email":"agent@hanzhad.example"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/users/hanzhad-agent/ssh_signing_keys":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "key": accEdPubLine}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, accEdPrivPEM
}
