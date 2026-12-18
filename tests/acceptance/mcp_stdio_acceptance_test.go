package acceptance

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/agentapi"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type mcpClientProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	reader *bufio.Reader
}

func startAgentMCPProc(t *testing.T, agentMCPBin string, sockPath string, args ...string) *mcpClientProc {
	t.Helper()
	fullArgs := append([]string{"--socket", sockPath}, args...)
	cmd := exec.Command(agentMCPBin, fullArgs...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start agent-devcontainers-orchestrator-mcp: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	return &mcpClientProc{
		cmd:    cmd,
		stdin:  stdin,
		reader: bufio.NewReader(stdout),
	}
}

func (p *mcpClientProc) rpc(t *testing.T, id int, method string, params any) map[string]any {
	t.Helper()
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.stdin.Write(append(b, '\n')); err != nil {
		t.Fatalf("write jsonrpc: %v", err)
	}
	type readRes struct {
		line string
		err  error
	}
	ch := make(chan readRes, 1)
	go func() {
		l, e := p.reader.ReadString('\n')
		ch <- readRes{line: l, err: e}
	}()
	var line string
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("read jsonrpc response: %v", r.err)
		}
		line = r.line
	case <-time.After(60 * time.Second):
		t.Fatalf("timed out waiting 60s for jsonrpc response to %s", method)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		t.Fatalf("unmarshal jsonrpc response %q: %v", line, err)
	}
	return resp
}

func (p *mcpClientProc) callTool(t *testing.T, id int, name string, args map[string]any) (text string, isError bool) {
	t.Helper()
	resp := p.rpc(t, id, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if errObj, hasErr := resp["error"]; hasErr && errObj != nil {
		t.Fatalf("unexpected JSON-RPC protocol error for tool %s: %v", name, errObj)
	}
	resMap, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing result map for %s: %+v", name, resp)
	}
	isErr, _ := resMap["isError"].(bool)
	content, _ := resMap["content"].([]any)
	if len(content) > 0 {
		if item, ok := content[0].(map[string]any); ok {
			text, _ = item["text"].(string)
		}
	}
	return text, isErr
}

func setupShims(t *testing.T, orchestratorBin, volsDir string) string {
	t.Helper()
	shimDir := t.TempDir()

	// Fake docker shim: executes real devcontainer-orchestrator slotfs-helper for slotfs operations and
	// stubs network/gateway/ps calls so real daemon + agent-devcontainers-orchestrator-mcp run cleanly without docker.sock.
	dockerShim := fmt.Sprintf(`#!/usr/bin/env python3
import json, os, subprocess, sys

args = sys.argv[1:]
vols_dir = %q
orchestrator = %q

if not args:
    sys.exit(0)

cmd = args[0]
if cmd == "network":
    sys.exit(0)
if cmd == "port":
    print("3000/tcp -> 127.0.0.1:42001")
    sys.exit(0)
if cmd == "ps":
    sys.exit(0)
if cmd == "kill" or cmd == "rm":
    sys.exit(0)
if cmd == "run":
    if "-d" in args:
        print("gw-shim-container")
        sys.exit(0)
    mount_spec = ""
    for i, a in enumerate(args):
        if a == "-v" and i + 1 < len(args):
            mount_spec = args[i + 1]
    if "slotfs-helper" in args:
        src = mount_spec.split(":", 1)[0]
        mapped = src if os.path.isabs(src) else os.path.join(vols_dir, src)
        os.makedirs(mapped, exist_ok=True)
        raw = sys.stdin.read()
        data = json.loads(raw)
        data["root"] = mapped
        p = subprocess.run([orchestrator, "slotfs-helper", "--root", mapped],
                           input=json.dumps(data), text=True, capture_output=True)
        sys.stdout.write(p.stdout)
        sys.stderr.write(p.stderr)
        sys.exit(p.returncode)
    sys.exit(0)
sys.exit(0)
`, volsDir, orchestratorBin)

	devcontainerShim := `#!/usr/bin/env python3
import json, sys

args = sys.argv[1:]
if not args:
    sys.exit(0)
sub = args[0]
if sub == "read-configuration":
    print(json.dumps({"configuration": {"image": "node:24.11-alpine3.22"}}))
    sys.exit(0)
if sub == "up":
    print(json.dumps({"outcome": "success", "containerId": "ctr-shim-1"}))
    sys.exit(0)
if sub == "exec":
    if "--" in args:
        idx = args.index("--")
        cmd = args[idx + 1:]
        print("exec:" + " ".join(cmd))
    sys.exit(0)
sys.exit(0)
`

	dockerPath := filepath.Join(shimDir, "docker")
	dcPath := filepath.Join(shimDir, "devcontainer")
	if err := os.WriteFile(dockerPath, []byte(dockerShim), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dcPath, []byte(devcontainerShim), 0o755); err != nil {
		t.Fatal(err)
	}
	return shimDir
}

func TestAgentMCP_StdioPipes_RO_RW_HolderPrefix_Main_CAS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stdio Unix socket acceptance test runs inside Linux container")
	}

	root := repoRootDir(t)
	orchestratorBin, agentMCPBin := buildBinaries(t, root)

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

	// Create a project in PROJECTS_ROOT for @main read-only inspection
	projDir := filepath.Join(projectsRoot, "demo-proj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, cmdArgs := range [][]string{
		{"git", "-C", projDir, "init", "-b", "main"},
		{"git", "-C", projDir, "config", "user.name", "Tester"},
		{"git", "-C", projDir, "config", "user.email", "tester@example.com"},
		{"git", "-C", projDir, "remote", "add", "origin", "https://github.com/acme-org/demo-proj.git"},
	} {
		if out, err := exec.Command(cmdArgs[0], cmdArgs[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v failed: %v\n%s", cmdArgs, err, string(out))
		}
	}
	if err := os.WriteFile(filepath.Join(projDir, "hello.txt"), []byte("line1\nneedle_here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", projDir, "add", "-A").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("git", "-C", projDir, "commit", "-m", "init").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, string(out))
	}

	// 1. --ro agent-devcontainers-orchestrator-mcp over real stdio pipes
	roProc := startAgentMCPProc(t, agentMCPBin, sockPath, "--ro")
	initResp := roProc.rpc(t, 1, "initialize", map[string]any{})
	if initResp["error"] != nil {
		t.Fatalf("initialize failed: %v", initResp["error"])
	}
	if initRes, ok := initResp["result"].(map[string]any); ok {
		instr, _ := initRes["instructions"].(string)
		if strings.TrimSpace(instr) == "" {
			t.Fatalf("expected non-empty initialize instructions")
		}
		if lines := strings.Split(strings.TrimSpace(instr), "\n"); len(lines) > 15 {
			t.Fatalf("expected initialize instructions <= 15 lines, got %d", len(lines))
		}
	}
	listResp := roProc.rpc(t, 2, "tools/list", map[string]any{})
	resMap := listResp["result"].(map[string]any)
	tools := resMap["tools"].([]any)
	wantROCount := len(agentapi.ActionsForMode(true))
	if len(tools) != wantROCount {
		t.Fatalf("expected %d tools in --ro mode, got %d", wantROCount, len(tools))
	}
	// Mutating tool rejected in --ro
	txt, isErr := roProc.callTool(t, 3, "write", map[string]any{"slot_id": "@main", "path": "hello.txt", "content": "x"})
	if !isErr || !strings.Contains(txt, string(contracts.ErrHolderForbidden)) {
		t.Fatalf("expected --ro error for write, got isErr=%v text=%q", isErr, txt)
	}
	// @main read/grep/glob/diff without lease (via label, owner/repo, and client path)
	for idx, projRef := range []string{"demo-proj", "acme-org/demo-proj", `C:\Users\dev\IdeaProjects\demo-proj`} {
		txt, isErr = roProc.callTool(t, 40+idx, "read", map[string]any{"slot_id": "@main", "project": projRef, "path": "hello.txt"})
		if isErr {
			t.Fatalf("@main read (%q) failed: %s", projRef, txt)
		}
		var readResp contracts.SlotFSResponse
		if err := json.Unmarshal([]byte(txt), &readResp); err != nil || !strings.Contains(readResp.Content, "needle_here") {
			t.Fatalf("unexpected @main read (%q) response: %s (err=%v)", projRef, txt, err)
		}
	}
	txt, isErr = roProc.callTool(t, 5, "grep", map[string]any{"slot_id": "@main", "project": "demo-proj", "pattern": "needle_here"})
	if isErr || !strings.Contains(txt, "hello.txt:2:needle_here") {
		t.Fatalf("@main grep failed: isErr=%v txt=%s", isErr, txt)
	}
	txt, isErr = roProc.callTool(t, 6, "glob", map[string]any{"slot_id": "@main", "project": "demo-proj", "pattern": "*.txt"})
	if isErr || !strings.Contains(txt, "hello.txt") {
		t.Fatalf("@main glob failed: isErr=%v txt=%s", isErr, txt)
	}
	txt, isErr = roProc.callTool(t, 7, "diff", map[string]any{"slot_id": "@main", "project": "demo-proj"})
	if isErr {
		t.Fatalf("@main diff failed: %s", txt)
	}

	// 2. --rw agent-devcontainers-orchestrator-mcp with --holder-prefix alice
	aliceProc := startAgentMCPProc(t, agentMCPBin, sockPath, "--rw", "--holder-prefix", "alice")
	_ = aliceProc.rpc(t, 1, "initialize", map[string]any{})
	rwList := aliceProc.rpc(t, 2, "tools/list", map[string]any{})
	rwTools := rwList["result"].(map[string]any)["tools"].([]any)
	wantRWCount := len(agentapi.Actions())
	if len(rwTools) != wantRWCount {
		t.Fatalf("expected %d --rw tools, got %d tools", wantRWCount, len(rwTools))
	}

	// Verify exec InputSchema omits lease_token, project_clone exists, and acquire documents config_source
	foundProjectClone := false
	for _, rawTool := range rwTools {
		tm := rawTool.(map[string]any)
		switch tm["name"] {
		case "project_clone":
			foundProjectClone = true
		case "acquire":
			schema := tm["inputSchema"].(map[string]any)
			props := schema["properties"].(map[string]any)
			if _, ok := props["config_source"]; !ok {
				t.Fatalf("acquire InputSchema missing config_source: %+v", props)
			}
			if _, ok := props["devcontainer_files"]; !ok {
				t.Fatalf("acquire InputSchema missing devcontainer_files: %+v", props)
			}
		case "exec":
			schema := tm["inputSchema"].(map[string]any)
			props := schema["properties"].(map[string]any)
			if _, hasTok := props["lease_token"]; hasTok {
				t.Fatalf("exec InputSchema must omit lease_token, got properties=%+v", props)
			}
			if reqList, ok := schema["required"].([]any); ok {
				for _, r := range reqList {
					if r == "lease_token" {
						t.Fatalf("exec required fields must omit lease_token: %+v", reqList)
					}
				}
			}
		}
	}
	if !foundProjectClone {
		t.Fatalf("expected project_clone in --rw tools/list")
	}

	// Acquire an inline slot -> holder becomes "alice/chat-1"; lease_token MUST be stripped from MCP response
	txt, isErr = aliceProc.callTool(t, 3, "acquire", map[string]any{
		"holder":      "chat-1",
		"session_id":  "alice-sess-1",
		"inline_json": `{"image":"node:24.11-alpine3.22"}`,
	})
	if isErr {
		t.Fatalf("alice acquire failed: %s", txt)
	}
	if strings.Contains(txt, "lease_token") {
		t.Fatalf("acquire MCP response must strip lease_token, got: %s", txt)
	}
	var acq contracts.AcquireResponse
	if err := json.Unmarshal([]byte(txt), &acq); err != nil {
		t.Fatalf("decode acquire response: %v\n%s", err, txt)
	}
	if acq.Holder != "alice/chat-1" || acq.SlotID == "" || acq.LeaseToken != "" {
		t.Fatalf("unexpected acquire response (expected non-empty SlotID and empty LeaseToken): %+v", acq)
	}

	// exec without lease_token succeeds using session_id
	txt, isErr = aliceProc.callTool(t, 31, "exec", map[string]any{
		"slot_id":    acq.SlotID,
		"session_id": "alice-sess-1",
		"command":    []string{"echo", "session-token-ok"},
	})
	if isErr || !strings.Contains(txt, "session-token-ok") {
		t.Fatalf("alice exec without lease_token failed: isErr=%v txt=%s", isErr, txt)
	}

	// Separate stdio session with same session_id works statelessly; foreign session_id fails with ERR_FOREIGN_SESSION
	aliceOtherProc := startAgentMCPProc(t, agentMCPBin, sockPath, "--rw", "--holder-prefix", "alice")
	_ = aliceOtherProc.rpc(t, 1, "initialize", map[string]any{})
	txt, isErr = aliceOtherProc.callTool(t, 2, "exec", map[string]any{
		"slot_id":    acq.SlotID,
		"session_id": "alice-sess-1",
		"command":    []string{"echo", "stateless-ok"},
	})
	if isErr || !strings.Contains(txt, "stateless-ok") {
		t.Fatalf("expected stateless exec with same session_id to succeed, got isErr=%v txt=%s", isErr, txt)
	}
	txt, isErr = aliceOtherProc.callTool(t, 3, "exec", map[string]any{
		"slot_id":    acq.SlotID,
		"session_id": "foreign-sess-9",
		"command":    []string{"echo", "should-fail"},
	})
	if !isErr || !strings.Contains(txt, string(contracts.ErrForeignSession)) {
		t.Fatalf("expected ERR_FOREIGN_SESSION for foreign session_id, got isErr=%v txt=%s", isErr, txt)
	}

	// write + read + edit CAS round-trip
	txt, isErr = aliceProc.callTool(t, 4, "write", map[string]any{
		"slot_id":    acq.SlotID,
		"session_id": "alice-sess-1",
		"path":       "app/config.json",
		"content":    "{\"mode\":\"dev\"}\n",
	})
	if isErr {
		t.Fatalf("write failed: %s", txt)
	}
	txt, isErr = aliceProc.callTool(t, 5, "read", map[string]any{
		"slot_id": acq.SlotID,
		"path":    "app/config.json",
	})
	if isErr {
		t.Fatalf("read failed: %s", txt)
	}
	var slotRead contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(txt), &slotRead)
	if slotRead.SHA256 == "" {
		t.Fatalf("expected non-empty sha256 from read")
	}

	// CAS edit with stale sha256 fails with ERR_CAS_MISMATCH
	txt, isErr = aliceProc.callTool(t, 6, "edit", map[string]any{
		"slot_id":         acq.SlotID,
		"session_id":      "alice-sess-1",
		"path":            "app/config.json",
		"expected_sha256": strings.Repeat("0", 64),
		"target":          `"dev"`,
		"replacement":     `"prod"`,
	})
	if !isErr || !strings.Contains(txt, string(contracts.ErrCASMismatch)) {
		t.Fatalf("expected ERR_CAS_MISMATCH on stale hash, got isErr=%v txt=%s", isErr, txt)
	}

	// CAS edit with current sha256 succeeds
	txt, isErr = aliceProc.callTool(t, 7, "edit", map[string]any{
		"slot_id":         acq.SlotID,
		"session_id":      "alice-sess-1",
		"path":            "app/config.json",
		"expected_sha256": slotRead.SHA256,
		"target":          `"dev"`,
		"replacement":     `"prod"`,
	})
	if isErr {
		t.Fatalf("CAS edit failed: %s", txt)
	}

	// 3. Second --rw agent-devcontainers-orchestrator-mcp with --holder-prefix bob cannot exec/park/release/resume alice's slot
	bobProc := startAgentMCPProc(t, agentMCPBin, sockPath, "--rw", "--holder-prefix", "bob")
	_ = bobProc.rpc(t, 1, "initialize", map[string]any{})

	for idx, call := range []struct {
		tool string
		args map[string]any
	}{
		{"exec", map[string]any{"slot_id": acq.SlotID, "session_id": "bob-sess", "command": []string{"echo", "hi"}}},
		{"park", map[string]any{"slot_id": acq.SlotID, "holder": "chat-1", "session_id": "bob-sess"}},
		{"release", map[string]any{"slot_id": acq.SlotID, "holder": "chat-1", "session_id": "bob-sess", "discard": true}},
		{"resume", map[string]any{"slot_id": acq.SlotID, "holder": "chat-1", "session_id": "bob-sess"}},
	} {
		errTxt, denied := bobProc.callTool(t, idx+10, call.tool, call.args)
		if !denied || !strings.Contains(errTxt, string(contracts.ErrHolderForbidden)) {
			t.Fatalf("bob %s on alice slot should fail with ERR_HOLDER_FORBIDDEN, got denied=%v txt=%s", call.tool, denied, errTxt)
		}
	}

	// Alice parks and resumes -> resume also strips lease_token
	txt, isErr = aliceProc.callTool(t, 80, "park", map[string]any{"slot_id": acq.SlotID, "holder": "chat-1", "session_id": "alice-sess-1"})
	if isErr {
		t.Fatalf("alice park failed: %s", txt)
	}
	txt, isErr = aliceProc.callTool(t, 81, "resume", map[string]any{"slot_id": acq.SlotID, "holder": "chat-1", "session_id": "alice-sess-1"})
	if isErr {
		t.Fatalf("alice resume failed: %s", txt)
	}
	if strings.Contains(txt, "lease_token") {
		t.Fatalf("resume MCP response must strip lease_token, got: %s", txt)
	}
	txt, isErr = aliceProc.callTool(t, 82, "exec", map[string]any{"slot_id": acq.SlotID, "session_id": "alice-sess-1", "command": []string{"echo", "after-resume"}})
	if isErr || !strings.Contains(txt, "after-resume") {
		t.Fatalf("exec after resume failed: isErr=%v txt=%s", isErr, txt)
	}

	// Alice releases her own slot cleanly
	txt, isErr = aliceProc.callTool(t, 8, "release", map[string]any{
		"slot_id":    acq.SlotID,
		"holder":     "chat-1",
		"session_id": "alice-sess-1",
		"discard":    true,
	})
	if isErr {
		t.Fatalf("alice release failed: %s", txt)
	}
	txt, isErr = aliceProc.callTool(t, 83, "exec", map[string]any{"slot_id": acq.SlotID, "session_id": "alice-sess-1", "command": []string{"echo", "after-release"}})
	if !isErr || (!strings.Contains(txt, string(contracts.ErrLeaseTokenInvalid)) && !strings.Contains(txt, string(contracts.ErrSlotNotFound))) {
		t.Fatalf("expected ERR_LEASE_TOKEN_INVALID or ERR_SLOT_NOT_FOUND after release, got isErr=%v txt=%s", isErr, txt)
	}
}
