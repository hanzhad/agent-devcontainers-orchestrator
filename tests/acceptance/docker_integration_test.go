//go:build integration

package acceptance

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func runCmd(t *testing.T, name string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(name, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func startDockerExecMCP(t *testing.T, engContainer string, mcpArgs ...string) *mcpClientProc {
	t.Helper()
	args := append([]string{"exec", "-i", engContainer, "agent-devcontainers-orchestrator-mcp"}, mcpArgs...)
	cmd := exec.Command("docker", args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start docker exec agent-devcontainers-orchestrator-mcp: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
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

func TestDockerIntegration_FullLifecycleGatewayMCPAndCleanup(t *testing.T) {
	if out, errOut, err := runCmd(t, "docker", "info", "--format", "{{.ServerVersion}}"); err != nil {
		t.Fatalf("Docker daemon unavailable: %v (%s / %s)", err, out, errOut)
	}
	if _, errOut, err := runCmd(t, "docker", "image", "inspect", "devcontainer-orchestrator:local"); err != nil {
		t.Fatalf("devcontainer-orchestrator:local image missing: %v (%s)", err, errOut)
	}
	if _, errOut, err := runCmd(t, "docker", "image", "inspect", "node:24.11-alpine3.22"); err != nil {
		t.Fatalf("node:24.11-alpine3.22 cached image missing: %v (%s)", err, errOut)
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1000000)
	baseDir, err := os.MkdirTemp("", "ado-it-"+suffix+"-")
	if err != nil {
		t.Fatal(err)
	}
	projectsRoot := filepath.Join(baseDir, "projects")
	stateDir := filepath.Join(baseDir, "state")
	if err := os.MkdirAll(projectsRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	engName := "ado-it-engine-" + suffix
	cacheVol := "ado-it-cache-" + suffix
	var createdSlotID string

	if _, errOut, err := runCmd(t, "docker", "volume", "create", cacheVol); err != nil {
		t.Fatalf("create shared cache volume: %v (%s)", err, errOut)
	}

	t.Cleanup(func() {
		if createdSlotID != "" {
			if ids, _, err := runCmd(t, "docker", "ps", "-aq", "--filter", "label=agent-devcontainer.slot="+createdSlotID); err == nil {
				for _, id := range strings.Fields(ids) {
					_, _, _ = runCmd(t, "docker", "rm", "-f", id)
				}
			}
			if nets, _, err := runCmd(t, "docker", "network", "ls", "-q", "--filter", "label=agent-devcontainer.slot="+createdSlotID); err == nil {
				for _, nid := range strings.Fields(nets) {
					_, _, _ = runCmd(t, "docker", "network", "rm", nid)
				}
			}
			if vols, _, err := runCmd(t, "docker", "volume", "ls", "-q", "--filter", "label=agent-devcontainer.slot="+createdSlotID); err == nil {
				for _, v := range strings.Fields(vols) {
					_, _, _ = runCmd(t, "docker", "volume", "rm", "-f", v)
				}
			}
			_, _, _ = runCmd(t, "docker", "volume", "rm", "-f", "ado-ws-"+createdSlotID)
		}
		_, _, _ = runCmd(t, "docker", "rm", "-f", engName)
		_, _, _ = runCmd(t, "docker", "volume", "rm", "-f", cacheVol)
		_ = os.RemoveAll(baseDir)
	})

	// Start live devcontainer-orchestrator:local daemon container with matching host/container paths for DooD mounts.
	if _, errOut, err := runCmd(t, "docker", "run", "-d",
		"--name", engName,
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-v", baseDir+":"+baseDir,
		"-e", "PROJECTS_ROOT="+projectsRoot,
		"-e", "STATE_DIR="+stateDir,
		"-e", "DEVCONTAINER_ORCHESTRATOR_IMAGE=devcontainer-orchestrator:local",
		"-e", "DEVCONTAINER_ORCHESTRATOR_SOCKET=/run/devcontainer-orchestrator/orchestrator.sock",
		"devcontainer-orchestrator:local", "daemon",
	); err != nil {
		t.Fatalf("start devcontainer-orchestrator container: %v (%s)", err, errOut)
	}

	// Wait for daemon Unix socket to become ready inside container.
	ready := false
	for i := 0; i < 40; i++ {
		if _, _, err := runCmd(t, "docker", "exec", engName, "devcontainer-orchestrator", "status", "--json"); err == nil {
			ready = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !ready {
		logs, _, _ := runCmd(t, "docker", "logs", engName)
		t.Fatalf("devcontainer-orchestrator daemon did not become ready; logs:\n%s", logs)
	}

	// 1. init on a temp git repo
	sampleRepo := filepath.Join(projectsRoot, "sample-repo")
	if err := os.MkdirAll(sampleRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, gitArgs := range [][]string{
		{"-C", sampleRepo, "init", "-b", "main"},
		{"-C", sampleRepo, "config", "user.name", "Tester"},
		{"-C", sampleRepo, "config", "user.email", "tester@example.com"},
	} {
		if _, errOut, err := runCmd(t, "git", gitArgs...); err != nil {
			t.Fatalf("git %v: %v (%s)", gitArgs, err, errOut)
		}
	}
	if err := os.WriteFile(filepath.Join(sampleRepo, "README.md"), []byte("# Sample\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, _ = runCmd(t, "git", "-C", sampleRepo, "add", "-A")
	_, _, _ = runCmd(t, "git", "-C", sampleRepo, "commit", "-m", "init")

	out, errOut, err := runCmd(t, "docker", "exec", engName, "devcontainer-orchestrator", "init", "--project", sampleRepo, "--json")
	if err != nil {
		t.Fatalf("live init failed: %v (%s)", err, errOut)
	}
	var initResp contracts.InitResponse
	if err := json.Unmarshal([]byte(out), &initResp); err != nil || len(initResp.CreatedFiles) != 4 {
		t.Fatalf("unexpected init output: %s (err=%v)", out, err)
	}

	// 2. project_create + set_remote
	out, errOut, err = runCmd(t, "docker", "exec", engName, "devcontainer-orchestrator", "project", "create", "live-proj", "--json")
	if err != nil {
		t.Fatalf("live project create failed: %v (%s)", err, errOut)
	}
	var createResp contracts.ProjectCreateResponse
	if err := json.Unmarshal([]byte(out), &createResp); err != nil || createResp.Branch != "main" {
		t.Fatalf("unexpected project create output: %s (err=%v)", out, err)
	}
	out, errOut, err = runCmd(t, "docker", "exec", engName, "devcontainer-orchestrator", "set-remote", "--project", "live-proj", "--remote", "https://github.com/example-org/live-proj.git", "--json")
	if err != nil {
		t.Fatalf("live set-remote failed: %v (%s)", err, errOut)
	}

	// 3. project_sync via agent-devcontainers-orchestrator-mcp --rw over stdio
	rwMCP := startDockerExecMCP(t, engName, "--rw")
	_ = rwMCP.rpc(t, 1, "initialize", map[string]any{})

	txt, isErr := rwMCP.callTool(t, 2, "project_sync", map[string]any{
		"name": "synced-proj",
		"files": map[string]any{
			"app.js":  "console.log('hello-main');\n",
			".env":    "SECRET_SHOULD_STRIP=1\n",
			"key.pem": "PRIVATE_KEY_STRIP\n",
		},
	})
	if isErr {
		t.Fatalf("live project_sync failed: %s", txt)
	}
	var syncResp contracts.ProjectSyncResponse
	if err := json.Unmarshal([]byte(txt), &syncResp); err != nil {
		t.Fatalf("decode project_sync: %v\n%s", err, txt)
	}
	if len(syncResp.StrippedFiles) != 2 {
		t.Fatalf("expected 2 stripped files (.env, key.pem), got %+v", syncResp.StrippedFiles)
	}
	if _, err := os.Stat(filepath.Join(syncResp.RepoRoot, ".env")); !os.IsNotExist(err) {
		t.Fatalf("synced .env should not exist on disk")
	}

	// 4. Inline JSON acquire using node:24.11-alpine3.22 with forwardPorts + shared cache volume + allow_hosts
	inlineCfg := fmt.Sprintf(`{"name":"live-inline","image":"node:24.11-alpine3.22","forwardPorts":[3000],"mounts":["source=%s,target=/cache,type=volume"],"remoteUser":"root"}`, cacheVol)
	txt, isErr = rwMCP.callTool(t, 3, "acquire", map[string]any{
		"holder":      "it-holder",
		"inline_json": inlineCfg,
		"allow_hosts": []string{"example.com"},
	})
	if isErr {
		t.Fatalf("live inline acquire failed: %s", txt)
	}
	if strings.Contains(txt, "lease_token") {
		t.Fatalf("MCP acquire response must strip lease_token, got: %s", txt)
	}
	var acq contracts.AcquireResponse
	if err := json.Unmarshal([]byte(txt), &acq); err != nil {
		t.Fatalf("decode acquire response: %v\n%s", err, txt)
	}
	createdSlotID = acq.SlotID
	if createdSlotID == "" || acq.LeaseToken != "" {
		t.Fatalf("expected non-empty slot_id and empty lease_token in MCP response, got: %+v", acq)
	}

	// 5. Inspect slot container network isolation (ONLY internal: true network) & proxy env vars
	slotCtrOut, errOut, err := runCmd(t, "docker", "ps",
		"--filter", "label=agent-devcontainer.slot="+createdSlotID,
		"--format", `{{.ID}} {{.Label "agent-devcontainer.role"}}`,
	)
	if err != nil {
		t.Fatalf("could not list slot containers for %s: %v (%s)", createdSlotID, err, errOut)
	}
	var slotCtrID string
	for _, line := range strings.Split(strings.TrimSpace(slotCtrOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		role := ""
		if len(fields) > 1 {
			role = fields[1]
		}
		if role != "gateway" {
			slotCtrID = fields[0]
			break
		}
	}
	if slotCtrID == "" {
		psAll, _, _ := runCmd(t, "docker", "ps", "-a", "--format", "{{.ID}} {{.Status}} {{.Names}} {{.Labels}}")
		poolOut, _, _ := runCmd(t, "docker", "exec", engName, "devcontainer-orchestrator", "operator", "pool", "--json")
		genCfg, _ := os.ReadFile(filepath.Join(stateDir, "generated", createdSlotID, "devcontainer.json"))
		t.Fatalf("could not find primary slot container for %s (ps=%q)\nps -a:\n%s\npool:\n%s\ngenCfg:\n%s", createdSlotID, slotCtrOut, psAll, poolOut, string(genCfg))
	}

	netsJSON, errOut, err := runCmd(t, "docker", "inspect", "--format", "{{json .NetworkSettings.Networks}}", slotCtrID)
	if err != nil {
		t.Fatalf("inspect slot container networks: %v (%s)", err, errOut)
	}
	var ctrNets map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(netsJSON)), &ctrNets); err != nil {
		t.Fatalf("decode slot networks: %v (%s)", err, netsJSON)
	}
	expectedNet := "agent-slot-" + createdSlotID
	if len(ctrNets) != 1 {
		t.Fatalf("slot container must attach ONLY to internal network %s, got %+v", expectedNet, ctrNets)
	}
	if _, ok := ctrNets[expectedNet]; !ok {
		t.Fatalf("expected slot attached to %s, got %+v", expectedNet, ctrNets)
	}
	netInternal, errOut, err := runCmd(t, "docker", "network", "inspect", "--format", "{{.Internal}}", expectedNet)
	if err != nil || strings.TrimSpace(netInternal) != "true" {
		t.Fatalf("expected network %s Internal=true, got %q (err=%v %s)", expectedNet, strings.TrimSpace(netInternal), err, errOut)
	}

	envOut, errOut, err := runCmd(t, "docker", "inspect", "--format", "{{json .Config.Env}}", slotCtrID)
	if err != nil {
		t.Fatalf("inspect slot env: %v (%s)", err, errOut)
	}
	wantProxy := fmt.Sprintf("HTTP_PROXY=http://gateway-%s:3128", createdSlotID)
	if !strings.Contains(envOut, wantProxy) {
		t.Fatalf("expected %s in slot container env, got %s", wantProxy, envOut)
	}

	// Start HTTP server on port 3000 inside the slot and test proxy allowlist/SSRF + zero leaked forge tokens via exec
	startSrvScript := `node -e "const cp=require('child_process'); cp.spawn('node',['-e',\"require('http').createServer((q,s)=>s.end('slot-http-ok')).listen(3000,'0.0.0.0')\"],{detached:true,stdio:'ignore'}).unref(); console.log(JSON.stringify({hasGH:!!process.env.GH_TOKEN,hasGitHub:!!process.env.GITHUB_TOKEN,hasAppKey:!!process.env.GITHUB_PRIVATE_KEY,httpProxy:process.env.HTTP_PROXY||''}))"`
	txt, isErr = rwMCP.callTool(t, 4, "exec", map[string]any{
		"slot_id": createdSlotID,
		"command": []string{"sh", "-c", startSrvScript},
	})
	if isErr {
		t.Fatalf("exec start server failed: %s", txt)
	}
	var execRes contracts.ExecResponse
	_ = json.Unmarshal([]byte(txt), &execRes)
	if execRes.ExitCode != 0 || !strings.Contains(execRes.Stdout, `"hasGH":false`) || !strings.Contains(execRes.Stdout, `"hasGitHub":false`) || !strings.Contains(execRes.Stdout, `"hasAppKey":false`) {
		t.Fatalf("unexpected slot_exec env check output: %+v", execRes)
	}

	// Verify egress proxy inside slot blocks unallowed domains & SSRF IPs while allowing allowlisted domains
	proxyTestScript := `node -e "
const http = require('http');
const proxy = new URL(process.env.HTTP_PROXY);
function check(targetUrl) {
  return new Promise((resolve) => {
    const req = http.request({host: proxy.hostname, port: proxy.port, method: 'GET', path: targetUrl, headers: {Host: new URL(targetUrl).host}}, (res) => {
      res.resume();
      res.on('end', () => resolve({url: targetUrl, status: res.statusCode}));
    });
    req.setTimeout(5000, () => { req.destroy(); resolve({url: targetUrl, status: 504}); });
    req.on('error', (e) => resolve({url: targetUrl, error: e.message}));
    req.end();
  });
}
Promise.all([
  check('http://169.254.169.254/latest/meta-data/'),
  check('http://127.0.0.1:80/'),
  check('http://blocked-domain.invalid/'),
  check('http://example.com/')
]).then(r => console.log(JSON.stringify(r)));
"`
	txt, isErr = rwMCP.callTool(t, 5, "exec", map[string]any{
		"slot_id": createdSlotID,
		"command": []string{"sh", "-c", proxyTestScript},
	})
	if isErr {
		t.Fatalf("exec proxy check failed: %s", txt)
	}
	_ = json.Unmarshal([]byte(txt), &execRes)
	var proxyResults []struct {
		URL    string `json:"url"`
		Status int    `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(execRes.Stdout)), &proxyResults); err != nil {
		t.Fatalf("parse proxy test output %q: %v", execRes.Stdout, err)
	}
	if len(proxyResults) != 4 {
		t.Fatalf("expected 4 proxy probe results, got %+v", proxyResults)
	}
	for i := 0; i < 3; i++ {
		if proxyResults[i].Status != http.StatusForbidden {
			t.Errorf("expected 403 Forbidden for %s, got %+v", proxyResults[i].URL, proxyResults[i])
		}
	}
	if proxyResults[3].Status == http.StatusForbidden {
		t.Errorf("allowlisted domain %s must not be 403 Forbidden: %+v", proxyResults[3].URL, proxyResults[3])
	}

	// Verify forwardPorts maps 3000 -> 127.0.0.1:<ephemeral_port> and proxies traffic into the slot!
	mappedAddr := acq.ForwardPorts["3000"]
	if !strings.HasPrefix(mappedAddr, "127.0.0.1:") {
		t.Fatalf("expected forwardPorts[3000] mapped to 127.0.0.1:<port>, got %+v", acq.ForwardPorts)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+mappedAddr+"/", nil)
	httpClient := &http.Client{Timeout: 3 * time.Second}
	fwdResp, fwdErr := httpClient.Do(req)
	if fwdErr != nil {
		t.Errorf("forwardPorts GET http://%s/ failed: %v", mappedAddr, fwdErr)
	} else {
		body, _ := io.ReadAll(fwdResp.Body)
		fwdResp.Body.Close()
		if string(body) != "slot-http-ok" {
			t.Errorf("expected forwardPorts response 'slot-http-ok', got %q", string(body))
		}
	}

	// 6. Verify agent-devcontainers-orchestrator-mcp --ro reads @main & rejects writes; --rw writes .devcontainer & .env, edits CAS, blocks O_NOFOLLOW symlink escape
	roMCP := startDockerExecMCP(t, engName, "--ro")
	_ = roMCP.rpc(t, 1, "initialize", map[string]any{})
	for idx, projRef := range []string{"synced-proj", `C:\Users\tester\IdeaProjects\synced-proj`} {
		txt, isErr = roMCP.callTool(t, 20+idx, "read", map[string]any{
			"slot_id": "@main",
			"project": projRef,
			"path":    "app.js",
		})
		if isErr || !strings.Contains(txt, "hello-main") {
			t.Fatalf("live --ro @main read (%q) failed: isErr=%v txt=%s", projRef, isErr, txt)
		}
	}
	txt, isErr = roMCP.callTool(t, 3, "write", map[string]any{
		"slot_id": createdSlotID,
		"path":    "denied.txt",
		"content": "no",
	})
	if !isErr || !strings.Contains(txt, string(contracts.ErrHolderForbidden)) {
		t.Fatalf("expected --ro write rejection, got isErr=%v txt=%s", isErr, txt)
	}

	// --rw writes .devcontainer/local.json and .env inside slot volume
	txt, isErr = rwMCP.callTool(t, 6, "write", map[string]any{
		"slot_id": createdSlotID,
		"path":    ".devcontainer/local.json",
		"content": `{"ok":true}`,
	})
	if isErr {
		t.Fatalf("write .devcontainer/local.json failed: %s", txt)
	}
	txt, isErr = rwMCP.callTool(t, 7, "write", map[string]any{
		"slot_id": createdSlotID,
		"path":    ".env",
		"content": "PORT=3000\n",
	})
	if isErr {
		t.Fatalf("write .env failed: %s", txt)
	}
	txt, isErr = rwMCP.callTool(t, 8, "read", map[string]any{
		"slot_id": createdSlotID,
		"path":    ".env",
	})
	if isErr {
		t.Fatalf("read .env failed: %s", txt)
	}
	var envRead contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(txt), &envRead)
	txt, isErr = rwMCP.callTool(t, 9, "edit", map[string]any{
		"slot_id":         createdSlotID,
		"path":            ".env",
		"expected_sha256": envRead.SHA256,
		"target":          "3000",
		"replacement":     "3001",
	})
	if isErr {
		t.Fatalf("edit .env CAS failed: %s", txt)
	}

	// Verify exec default cwd (/workspaces on inline slot), relative cwd, and traversal rejection
	txt, isErr = rwMCP.callTool(t, 100, "exec", map[string]any{
		"slot_id": createdSlotID,
		"command": []string{"pwd"},
	})
	if isErr {
		t.Fatalf("exec default cwd failed: %s", txt)
	}
	_ = json.Unmarshal([]byte(txt), &execRes)
	if strings.TrimSpace(execRes.Stdout) != "/workspaces" {
		t.Fatalf("expected inline exec default cwd /workspaces, got %q", execRes.Stdout)
	}

	txt, isErr = rwMCP.callTool(t, 101, "write", map[string]any{
		"slot_id": createdSlotID,
		"path":    "sub/hello.txt",
		"content": "hi\n",
	})
	if isErr {
		t.Fatalf("write sub/hello.txt failed: %s", txt)
	}
	txt, isErr = rwMCP.callTool(t, 102, "exec", map[string]any{
		"slot_id": createdSlotID,
		"cwd":     "sub",
		"command": []string{"pwd"},
	})
	if isErr {
		t.Fatalf("exec relative cwd failed: %s", txt)
	}
	_ = json.Unmarshal([]byte(txt), &execRes)
	if strings.TrimSpace(execRes.Stdout) != "/workspaces/sub" {
		t.Fatalf("expected relative cwd 'sub' -> /workspaces/sub, got %q", execRes.Stdout)
	}

	txt, isErr = rwMCP.callTool(t, 103, "exec", map[string]any{
		"slot_id": createdSlotID,
		"cwd":     "../etc",
		"command": []string{"pwd"},
	})
	if !isErr || !strings.Contains(txt, string(contracts.ErrPathEscape)) {
		t.Fatalf("expected ERR_PATH_ESCAPE for ../etc cwd, got isErr=%v txt=%s", isErr, txt)
	}

	// Block symlink escape via O_NOFOLLOW
	_, isErr = rwMCP.callTool(t, 10, "exec", map[string]any{
		"slot_id": createdSlotID,
		"command": []string{"ln", "-s", "/etc/passwd", "/workspaces/escape-link"},
	})
	if isErr {
		t.Fatalf("create symlink in slot failed")
	}
	txt, isErr = rwMCP.callTool(t, 11, "read", map[string]any{
		"slot_id": createdSlotID,
		"path":    "escape-link",
	})
	if !isErr || !strings.Contains(txt, string(contracts.ErrPathEscape)) {
		t.Fatalf("expected ERR_PATH_ESCAPE on symlink escape, got isErr=%v txt=%s", isErr, txt)
	}

	// 7. release --discard tears down slot containers/gateway/network cleanly while preserving shared cache volume
	txt, isErr = rwMCP.callTool(t, 12, "release", map[string]any{
		"slot_id": createdSlotID,
		"holder":  "it-holder",
		"discard": true,
	})
	if isErr {
		t.Fatalf("release --discard failed: %s", txt)
	}

	remCtrs, _, _ := runCmd(t, "docker", "ps", "-aq", "--filter", "label=agent-devcontainer.slot="+createdSlotID)
	if strings.TrimSpace(remCtrs) != "" {
		t.Errorf("expected all slot containers removed after release, found: %s", remCtrs)
	}
	remNets, _, _ := runCmd(t, "docker", "network", "ls", "-q", "--filter", "label=agent-devcontainer.slot="+createdSlotID)
	if strings.TrimSpace(remNets) != "" {
		t.Errorf("expected slot network removed after release, found: %s", remNets)
	}
	if _, errOut, err := runCmd(t, "docker", "volume", "inspect", cacheVol); err != nil {
		t.Errorf("shared cache volume %s should be preserved after release: %v (%s)", cacheVol, err, errOut)
	}
}

func TestDockerIntegration_MainMountMismatchAndSingleRepoExecCwd(t *testing.T) {
	if out, errOut, err := runCmd(t, "docker", "info", "--format", "{{.ServerVersion}}"); err != nil {
		t.Fatalf("Docker daemon unavailable: %v (%s / %s)", err, out, errOut)
	}
	if _, errOut, err := runCmd(t, "docker", "image", "inspect", "devcontainer-orchestrator:local"); err != nil {
		t.Fatalf("devcontainer-orchestrator:local image missing: %v (%s)", err, errOut)
	}
	if _, errOut, err := runCmd(t, "docker", "image", "inspect", "node:24.11-alpine3.22"); err != nil {
		t.Fatalf("node:24.11-alpine3.22 cached image missing: %v (%s)", err, errOut)
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1000000)
	baseDir, err := os.MkdirTemp("", "ado-it-mm-"+suffix+"-")
	if err != nil {
		t.Fatal(err)
	}
	projectsRoot := filepath.Join(baseDir, "host-projects")
	stateDir := filepath.Join(baseDir, "host-state")
	repoDir := filepath.Join(projectsRoot, "demo-vault")
	devcDir := filepath.Join(repoDir, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(devcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, gitArgs := range [][]string{
		{"-C", repoDir, "init", "-b", "main"},
		{"-C", repoDir, "config", "user.name", "Tester"},
		{"-C", repoDir, "config", "user.email", "tester@example.com"},
		{"-C", repoDir, "remote", "add", "origin", "https://github.com/hanzhad/demo-vault.git"},
	} {
		if _, errOut, err := runCmd(t, "git", gitArgs...); err != nil {
			t.Fatalf("git %v: %v (%s)", gitArgs, err, errOut)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# Demo Vault\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(devcDir, "devcontainer.json"), []byte(`{"name":"demo-vault","image":"devcontainer-orchestrator:local","remoteUser":"root"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	profJSON := `{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-bot[bot]","git_user_email":"42+demo-bot[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"it-app-key"}`
	if err := os.WriteFile(filepath.Join(devcDir, "profile.json"), []byte(profJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, _ = runCmd(t, "git", "-C", repoDir, "add", "README.md", ".devcontainer/agent-devcontainer/devcontainer.json")
	_, _, _ = runCmd(t, "git", "-C", repoDir, "commit", "-m", "init")

	engName := "ado-it-mm-engine-" + suffix
	var createdSlotID string
	t.Cleanup(func() {
		if createdSlotID != "" {
			if ids, _, err := runCmd(t, "docker", "ps", "-aq", "--filter", "label=agent-devcontainer.slot="+createdSlotID); err == nil {
				for _, id := range strings.Fields(ids) {
					_, _, _ = runCmd(t, "docker", "rm", "-f", id)
				}
			}
			if nets, _, err := runCmd(t, "docker", "network", "ls", "-q", "--filter", "label=agent-devcontainer.slot="+createdSlotID); err == nil {
				for _, nid := range strings.Fields(nets) {
					_, _, _ = runCmd(t, "docker", "network", "rm", nid)
				}
			}
			_, _, _ = runCmd(t, "docker", "volume", "rm", "-f", "ado-ws-"+createdSlotID)
		}
		_, _, _ = runCmd(t, "docker", "rm", "-f", engName)
		_ = os.RemoveAll(baseDir)
	})

	// Intentionally mismatch host paths (projectsRoot/stateDir) vs container paths (/projects and /state).
	if _, errOut, err := runCmd(t, "docker", "run", "-d",
		"--name", engName,
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-v", projectsRoot+":/projects",
		"-v", stateDir+":/state",
		"-e", "PROJECTS_ROOT=/projects",
		"-e", "STATE_DIR=/state",
		"-e", "DEVCONTAINER_ORCHESTRATOR_IMAGE=devcontainer-orchestrator:local",
		"-e", "DEVCONTAINER_ORCHESTRATOR_SOCKET=/run/devcontainer-orchestrator/orchestrator.sock",
		"-e", "ADO_GITHUB_API_BASE=http://127.0.0.1:18080",
		"devcontainer-orchestrator:local", "daemon",
	); err != nil {
		t.Fatalf("start devcontainer-orchestrator container: %v (%s)", err, errOut)
	}

	ready := false
	for i := 0; i < 40; i++ {
		if _, _, err := runCmd(t, "docker", "exec", engName, "devcontainer-orchestrator", "status", "--json"); err == nil {
			ready = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !ready {
		logs, _, _ := runCmd(t, "docker", "logs", engName)
		t.Fatalf("daemon did not become ready; logs:\n%s", logs)
	}

	fakeGHNode := `require('http').createServer((req,res)=>{res.setHeader('Content-Type','application/json');if(req.url==='/app')res.end('{"id":123456,"slug":"demo-bot"}');else if(req.url.endsWith('/installation'))res.end('{"id":7}');else if(req.url.endsWith('/access_tokens')){res.statusCode=201;res.end('{"token":"ghs_liveit","expires_at":"2099-01-01T00:00:00Z"}');}else if(req.url.startsWith('/users/'))res.end('{"id":42,"login":"demo-bot[bot]"}');else{res.statusCode=404;res.end('{}');}}).listen(18080,'127.0.0.1')`
	_, _, _ = runCmd(t, "docker", "exec", "-d", engName, "node", "-e", fakeGHNode)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)})
	unlockCmd := exec.Command("docker", "exec", "-i", engName, "devcontainer-orchestrator", "auth-unlock", "--key", "it-app-key", "--json")
	unlockCmd.Stdin = bytes.NewReader(rsaPEM)
	if uOut, uErr := unlockCmd.CombinedOutput(); uErr != nil {
		t.Fatalf("auth-unlock it-app-key failed: %v (%s)", uErr, string(uOut))
	}

	rwMCP := startDockerExecMCP(t, engName, "--rw", "--workspace-root", "/projects")
	_ = rwMCP.rpc(t, 1, "initialize", map[string]any{})

	// 1. @main read with owner/repo slug across mismatched host/container bind mount.
	txt, isErr := rwMCP.callTool(t, 2, "read", map[string]any{
		"slot_id": "@main",
		"project": "hanzhad/demo-vault",
		"path":    "README.md",
	})
	if isErr {
		t.Fatalf("@main read with mismatched bind mount failed: %s", txt)
	}
	var mainRead contracts.SlotFSResponse
	if err := json.Unmarshal([]byte(txt), &mainRead); err != nil || mainRead.Content != "# Demo Vault\n" {
		t.Fatalf("unexpected @main read response: %s (err=%v)", txt, err)
	}

	// 2. Acquire single-repo slot and verify default exec cwd (/workspaces/demo-vault) and relative cwd.
	txt, isErr = rwMCP.callTool(t, 3, "acquire", map[string]any{
		"project": "hanzhad/demo-vault",
		"holder":  "it-mm",
	})
	if isErr {
		t.Fatalf("acquire single-repo slot failed: %s", txt)
	}
	var acq contracts.AcquireResponse
	if err := json.Unmarshal([]byte(txt), &acq); err != nil {
		t.Fatalf("decode acquire response: %v\n%s", err, txt)
	}
	createdSlotID = acq.SlotID

	txt, isErr = rwMCP.callTool(t, 4, "exec", map[string]any{
		"slot_id": createdSlotID,
		"command": []string{"pwd"},
	})
	if isErr {
		t.Fatalf("single-repo exec default cwd failed: %s", txt)
	}
	var execRes contracts.ExecResponse
	_ = json.Unmarshal([]byte(txt), &execRes)
	if strings.TrimSpace(execRes.Stdout) != "/workspaces/demo-vault" {
		t.Fatalf("expected default cwd /workspaces/demo-vault, got %q", execRes.Stdout)
	}

	txt, isErr = rwMCP.callTool(t, 5, "exec", map[string]any{
		"slot_id": createdSlotID,
		"cwd":     "demo-vault/.devcontainer",
		"command": []string{"pwd"},
	})
	if isErr {
		t.Fatalf("single-repo exec relative cwd failed: %s", txt)
	}
	_ = json.Unmarshal([]byte(txt), &execRes)
	if strings.TrimSpace(execRes.Stdout) != "/workspaces/demo-vault/.devcontainer" {
		t.Fatalf("expected relative cwd -> /workspaces/demo-vault/.devcontainer, got %q", execRes.Stdout)
	}

	txt, isErr = rwMCP.callTool(t, 6, "release", map[string]any{
		"slot_id": createdSlotID,
		"holder":  "it-mm",
		"discard": true,
	})
	if isErr {
		t.Fatalf("release --discard failed: %s", txt)
	}
}
