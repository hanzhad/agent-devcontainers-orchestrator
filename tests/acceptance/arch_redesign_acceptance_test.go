package acceptance

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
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
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/agentapi"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type archTestEnv struct {
	root            string
	orchestratorBin string
	agentMCPBin     string
	base            string
	remoteRoot      string
	projectsRoot    string
	stateDir        string
	volsDir         string
	logDir          string
	sockPath        string
	shimDir         string
	gitSRV          *httptest.Server
	authHits        *atomic.Int32
	totalHits       *atomic.Int32
}

type devcontainerCallLog struct {
	Op                string         `json:"op"`
	SlotID            string         `json:"slot_id"`
	WorkspaceFolder   string         `json:"workspace_folder"`
	ConfigPath        string         `json:"config_path"`
	ParsedConfig      map[string]any `json:"parsed_config"`
	BuildContext      string         `json:"build_context"`
	DockerfilePath    string         `json:"dockerfile_path"`
	DockerfileContent string         `json:"dockerfile_content"`
	ContextFiles      []string       `json:"context_files"`
}

func findArchGitHTTPBackend(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "--exec-path").CombinedOutput()
	if err != nil {
		t.Fatalf("git --exec-path failed: %v\n%s", err, string(out))
	}
	backend := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Fatalf("git-http-backend not found at %s: %v", backend, err)
	}
	return backend
}

func startArchGitHTTPServer(t *testing.T, reposRoot string, expectedToken string) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	backend := findArchGitHTTPBackend(t)
	var authHits atomic.Int32
	var totalHits atomic.Int32
	expectedAuth := ""
	if expectedToken != "" {
		expectedAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+expectedToken))
	}

	handler := &cgi.Handler{
		Path: backend,
		Env: []string{
			"GIT_PROJECT_ROOT=" + reposRoot,
			"GIT_HTTP_EXPORT_ALL=1",
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHits.Add(1)
		if expectedAuth != "" {
			if r.Header.Get("Authorization") != expectedAuth {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			authHits.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &authHits, &totalHits
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "safe.directory=*"}, args...)
	cmd := exec.Command("git", full...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Seed",
		"GIT_AUTHOR_EMAIL=seed@example.com",
		"GIT_COMMITTER_NAME=Seed",
		"GIT_COMMITTER_EMAIL=seed@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v (dir=%s) failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func createBareRemoteRepo(t *testing.T, remoteRoot, owner, repo string, files map[string]string) (bareDir string, seedWork string) {
	t.Helper()
	bareDir = filepath.Join(remoteRoot, owner, repo+".git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, bareDir, "init", "--bare", "-b", "main")
	runGit(t, bareDir, "config", "http.receivepack", "true")

	seedWork = filepath.Join(t.TempDir(), owner+"-"+repo+"-seed")
	if err := os.MkdirAll(seedWork, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, seedWork, "init", "-b", "main")
	for rel, content := range files {
		dst := filepath.Join(seedWork, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, seedWork, "add", "-A")
	runGit(t, seedWork, "commit", "-m", "initial commit")
	runGit(t, seedWork, "remote", "add", "origin", bareDir)
	runGit(t, seedWork, "push", "-u", "origin", "main")
	return bareDir, seedWork
}

func setupArchShims(t *testing.T, orchestratorBin, volsDir, gitHTTPURL, logDir string) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate real git: %v", err)
	}
	shimDir := t.TempDir()
	stateFile := filepath.Join(logDir, "docker_state.json")
	dcLogFile := filepath.Join(logDir, "devcontainer_calls.jsonl")
	startsLog := filepath.Join(logDir, "container_starts.log")
	sshLog := filepath.Join(logDir, "ssh_calls.log")

	gitShim := fmt.Sprintf(`#!/usr/bin/env python3
import os, sys

real_git = %q
git_http = %q.rstrip("/") + "/"

env = dict(os.environ)
pairs = []
try:
    cnt = int(env.get("GIT_CONFIG_COUNT", "0"))
except ValueError:
    cnt = 0

extra_header_val = ""
for i in range(cnt):
    k = env.get(f"GIT_CONFIG_KEY_{i}", "")
    v = env.get(f"GIT_CONFIG_VALUE_{i}", "")
    if k:
        pairs.append((k, v))
        if k == "http.https://github.com/.extraheader" and v:
            extra_header_val = v

pairs.append((f"url.{git_http}.insteadOf", "https://github.com/"))
if extra_header_val:
    pairs.append((f"http.{git_http}.extraheader", extra_header_val))

env["GIT_CONFIG_COUNT"] = str(len(pairs))
for i, (k, v) in enumerate(pairs):
    env[f"GIT_CONFIG_KEY_{i}"] = k
    env[f"GIT_CONFIG_VALUE_{i}"] = v

os.execve(real_git, [real_git] + sys.argv[1:], env)
`, realGit, gitHTTPURL)

	dockerShim := fmt.Sprintf(`#!/usr/bin/env python3
import fcntl, json, os, re, shutil, subprocess, sys

args = sys.argv[1:]
vols_dir = %q
orchestrator = %q
state_file = %q
starts_log = %q
log_dir = %q

def load_state():
    if not os.path.exists(state_file):
        return {"containers": {}}
    try:
        with open(state_file, "r") as f:
            return json.load(f)
    except Exception:
        return {"containers": {}}

def save_state(st):
    tmp = state_file + ".tmp"
    with open(tmp, "w") as f:
        json.dump(st, f)
    os.replace(tmp, state_file)

def with_state(fn):
    lock_path = state_file + ".lock"
    with open(lock_path, "w") as lf:
        fcntl.flock(lf, fcntl.LOCK_EX)
        st = load_state()
        res = fn(st)
        save_state(st)
        return res

def record_start(kind):
    with open(starts_log, "a") as f:
        f.write(kind + "\n")

def rewrite_slot_script(script, ws_dir, ssh_dir):
    s = script.replace("/workspaces", ws_dir)
    s = s.replace("/tmp/.ado_main.bundle", os.path.join(ws_dir, ".ado_main.bundle"))
    s = s.replace("/root/.ssh", os.path.join(ssh_dir, "root", ".ssh"))
    s = re.sub(r"/home/[^/\s'\"]+/.ssh", os.path.join(ssh_dir, "user", ".ssh"), s)
    s = re.sub(r"git config --system ([^\n;|&]+)", r"git config --file " + os.path.join(ssh_dir, "gitconfig") + r" \1", s)
    s = re.sub(r"chown -R [^\s;&|]+", "true", s)
    os.makedirs(os.path.join(ssh_dir, "root", ".ssh"), exist_ok=True)
    os.makedirs(os.path.join(ssh_dir, "user", ".ssh"), exist_ok=True)
    return s

if not args:
    sys.exit(0)

cmd = args[0]

if cmd == "info":
    print("cgroupfs")
    sys.exit(0)

if cmd == "network":
    if len(args) > 1 and args[1] == "inspect":
        print("true")
    sys.exit(0)

if cmd == "volume":
    if len(args) >= 3 and args[1] == "create":
        os.makedirs(os.path.join(vols_dir, args[-1]), exist_ok=True)
    elif len(args) >= 3 and args[1] == "rm":
        for v in args[2:]:
            if not v.startswith("-"):
                shutil.rmtree(os.path.join(vols_dir, v), ignore_errors=True)
    sys.exit(0)

if cmd == "port":
    print("3000/tcp -> 127.0.0.1:42001")
    sys.exit(0)

if cmd == "kill":
    sys.exit(0)

if cmd == "stop":
    def do_stop(st):
        for cid in args[1:]:
            if cid in st["containers"]:
                st["containers"][cid]["running"] = False
    with_state(do_stop)
    sys.exit(0)

if cmd == "start":
    def do_start(st):
        for cid in args[1:]:
            if cid in st["containers"]:
                st["containers"][cid]["running"] = True
    with_state(do_start)
    sys.exit(0)

if cmd == "rm":
    def do_rm(st):
        for cid in args[1:]:
            if not cid.startswith("-"):
                st["containers"].pop(cid, None)
    with_state(do_rm)
    sys.exit(0)

if cmd == "inspect":
    cid = args[-1]
    st = load_state()
    c = st["containers"].get(cid)
    if not c:
        sys.stderr.write(f"Error: No such object: {cid}\n")
        sys.exit(1)
    fmt = ""
    for i, a in enumerate(args):
        if a in ("-f", "--format") and i + 1 < len(args):
            fmt = args[i + 1]
    if "Running" in fmt:
        print("true" if c.get("running", True) else "false")
    else:
        print(json.dumps([c]))
    sys.exit(0)

if cmd == "ps":
    show_all = "-a" in args or "-aq" in args
    quiet = "-q" in args or "-aq" in args
    fmt = ""
    filters = []
    i = 1
    while i < len(args):
        if args[i] == "--filter" and i + 1 < len(args):
            filters.append(args[i + 1])
            i += 2
            continue
        if args[i] in ("--format", "-f") and i + 1 < len(args):
            fmt = args[i + 1]
            i += 2
            continue
        i += 1
    st = load_state()
    for cid, c in st["containers"].items():
        if not show_all and not c.get("running", True):
            continue
        labels = c.get("labels", {})
        matched = True
        for flt in filters:
            if flt.startswith("label="):
                kv = flt[len("label="):]
                if "=" in kv:
                    lk, lv = kv.split("=", 1)
                    if labels.get(lk) != lv:
                        matched = False
                        break
                else:
                    if kv not in labels:
                        matched = False
                        break
        if not matched:
            continue
        if fmt:
            if "agent-devcontainer.role" in fmt:
                sep = "\t" if "\t" in fmt else "|"
                print(f"{cid}{sep}{labels.get('agent-devcontainer.role', '')}")
            elif "agent-devcontainer.slot" in fmt:
                print(labels.get("agent-devcontainer.slot", ""))
            else:
                print(cid)
        else:
            print(cid)
    sys.exit(0)

if cmd == "exec":
    # Thin MCP --transport docker bridge: docker exec -i <ctr> devcontainer-orchestrator ipc --socket ...
    if "devcontainer-orchestrator" in args:
        idx = args.index("devcontainer-orchestrator")
        os.execvp(orchestrator, [orchestrator] + args[idx + 1:])
    # Parse flags before container ID
    env = dict(os.environ)
    i = 1
    ctr_id = ""
    cmd_args = []
    while i < len(args):
        a = args[i]
        if a in ("-i", "-t", "-it"):
            i += 1
            continue
        if a in ("-w", "-u", "-e") and i + 1 < len(args):
            if a == "-e" and "=" in args[i + 1]:
                ek, ev = args[i + 1].split("=", 1)
                env[ek] = ev
            i += 2
            continue
        ctr_id = a
        cmd_args = args[i + 1:]
        break
    st = load_state()
    c = st["containers"].get(ctr_id, {})
    slot_id = c.get("labels", {}).get("agent-devcontainer.slot", ctr_id)
    ws_dir = os.path.join(vols_dir, "ado-ws-" + slot_id)
    os.makedirs(ws_dir, exist_ok=True)
    ssh_dir = os.path.join(log_dir, "ctr-ssh", ctr_id)
    if len(cmd_args) >= 3 and cmd_args[0] == "sh" and cmd_args[1] == "-c":
        rewritten = rewrite_slot_script(cmd_args[2], ws_dir, ssh_dir)
        p = subprocess.run(["/bin/sh", "-c", rewritten], env=env)
        sys.exit(p.returncode)
    p = subprocess.run(cmd_args, env=env)
    sys.exit(p.returncode)

if cmd == "run":
    labels = {}
    name = ""
    mount_spec = ""
    env = dict(os.environ)
    is_detached = False
    entrypoint = ""
    i = 1
    rest = []
    while i < len(args):
        a = args[i]
        if a == "-d":
            is_detached = True
            i += 1
            continue
        if a in ("--rm", "-i", "--init"):
            i += 1
            continue
        if a in ("--network", "--cpus", "--memory", "--memory-swap", "--cgroup-parent", "--user"):
            i += 2
            continue
        if a == "--name" and i + 1 < len(args):
            name = args[i + 1]
            i += 2
            continue
        if a == "--entrypoint" and i + 1 < len(args):
            entrypoint = args[i + 1]
            i += 2
            continue
        if a == "--label" and i + 1 < len(args):
            kv = args[i + 1]
            if "=" in kv:
                lk, lv = kv.split("=", 1)
                labels[lk] = lv
            i += 2
            continue
        if a == "-e" and i + 1 < len(args):
            if "=" in args[i + 1]:
                ek, ev = args[i + 1].split("=", 1)
                env[ek] = ev
            i += 2
            continue
        if a == "-v" and i + 1 < len(args):
            mount_spec = args[i + 1]
            i += 2
            continue
        rest = args[i:]
        break

    if is_detached:
        record_start("docker-run-detached")
        cid = name or ("gw-" + labels.get("agent-devcontainer.slot", "shim"))
        def do_add(st):
            st["containers"][cid] = {"id": cid, "labels": labels, "running": True}
        with_state(do_add)
        print(cid)
        sys.exit(0)

    if "slotfs-helper" in rest:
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

    if entrypoint == "/bin/sh" and len(rest) >= 3 and rest[1] == "-c":
        src = mount_spec.split(":", 1)[0]
        ws_dir = src if os.path.isabs(src) else os.path.join(vols_dir, src)
        os.makedirs(ws_dir, exist_ok=True)
        ssh_dir = os.path.join(log_dir, "ctr-ssh", os.path.basename(ws_dir))
        rewritten = rewrite_slot_script(rest[2], ws_dir, ssh_dir)
        p = subprocess.run(["/bin/sh", "-c", rewritten], env=env)
        sys.exit(p.returncode)

    sys.exit(0)

sys.exit(0)
`, volsDir, orchestratorBin, stateFile, startsLog, logDir)

	devcontainerShim := fmt.Sprintf(`#!/usr/bin/env python3
import fcntl, json, os, sys

args = sys.argv[1:]
state_file = %q
dc_log_file = %q
starts_log = %q

def load_cfg(ws_folder, cfg_path):
    candidates = []
    if cfg_path:
        candidates.append(cfg_path)
    if ws_folder:
        candidates.append(os.path.join(ws_folder, ".devcontainer", "devcontainer.json"))
        candidates.append(os.path.join(ws_folder, ".devcontainer", "agent-devcontainer", "devcontainer.json"))
    for p in candidates:
        if p and os.path.exists(p):
            try:
                with open(p, "r") as f:
                    return json.load(f), p
            except Exception:
                pass
    return {"image": "node:24.11-alpine3.22"}, cfg_path

def inspect_build(cfg_obj, ws_folder, cfg_path):
    build_ctx = ""
    df_path = ""
    df_content = ""
    ctx_files = []
    b = cfg_obj.get("build")
    if isinstance(b, dict):
        build_ctx = b.get("context", "")
        df_path = b.get("dockerfile", "")
    elif isinstance(cfg_obj.get("dockerFile"), str):
        df_path = cfg_obj.get("dockerFile", "")
        build_ctx = cfg_obj.get("context", "")
    base_dir = os.path.dirname(cfg_path) if cfg_path else ws_folder
    if df_path and not os.path.isabs(df_path) and base_dir:
        df_path = os.path.normpath(os.path.join(base_dir, df_path))
    if build_ctx and not os.path.isabs(build_ctx) and base_dir:
        build_ctx = os.path.normpath(os.path.join(base_dir, build_ctx))
    if df_path and os.path.exists(df_path):
        with open(df_path, "r") as f:
            df_content = f.read()
    if build_ctx and os.path.isdir(build_ctx):
        for root, dirs, files in os.walk(build_ctx):
            dirs[:] = [d for d in dirs if d != ".git"]
            for fn in files:
                rel = os.path.relpath(os.path.join(root, fn), build_ctx).replace("\\", "/")
                ctx_files.append(rel)
        ctx_files.sort()
    return build_ctx, df_path, df_content, ctx_files

def append_log(entry):
    with open(dc_log_file, "a") as f:
        f.write(json.dumps(entry) + "\n")

def record_start(kind):
    with open(starts_log, "a") as f:
        f.write(kind + "\n")

def register_container(slot_id, labels):
    cid = "ctr-" + slot_id
    lock_path = state_file + ".lock"
    with open(lock_path, "w") as lf:
        fcntl.flock(lf, fcntl.LOCK_EX)
        st = {"containers": {}}
        if os.path.exists(state_file):
            try:
                with open(state_file, "r") as f:
                    st = json.load(f)
            except Exception:
                st = {"containers": {}}
        st["containers"][cid] = {"id": cid, "labels": labels, "running": True}
        tmp = state_file + ".tmp"
        with open(tmp, "w") as f:
            json.dump(st, f)
        os.replace(tmp, state_file)
    return cid

if not args:
    sys.exit(0)

sub = args[0]
ws_folder = ""
cfg_path = ""
id_labels = {}
i = 1
while i < len(args):
    a = args[i]
    if a == "--workspace-folder" and i + 1 < len(args):
        ws_folder = args[i + 1]
        i += 2
        continue
    if a == "--config" and i + 1 < len(args):
        cfg_path = args[i + 1]
        i += 2
        continue
    if a == "--id-label" and i + 1 < len(args):
        kv = args[i + 1]
        if "=" in kv:
            lk, lv = kv.split("=", 1)
            id_labels[lk] = lv
        i += 2
        continue
    i += 1

if sub == "read-configuration":
    cfg_obj, _ = load_cfg(ws_folder, cfg_path)
    print(json.dumps({"configuration": cfg_obj}))
    sys.exit(0)

if sub in ("build", "up"):
    cfg_obj, resolved_cfg = load_cfg(ws_folder, cfg_path)
    build_ctx, df_path, df_content, ctx_files = inspect_build(cfg_obj, ws_folder, resolved_cfg)
    slot_id = id_labels.get("agent-devcontainer.primary", "")
    if not slot_id and ws_folder:
        slot_id = os.path.basename(ws_folder.rstrip("/"))
    record_start("devcontainer-" + sub)
    append_log({
        "op": sub,
        "slot_id": slot_id,
        "workspace_folder": ws_folder,
        "config_path": resolved_cfg,
        "parsed_config": cfg_obj,
        "build_context": build_ctx,
        "dockerfile_path": df_path,
        "dockerfile_content": df_content,
        "context_files": ctx_files,
    })
    if sub == "up":
        labels = dict(id_labels)
        if "agent-devcontainer.primary" in labels and "agent-devcontainer.slot" not in labels:
            labels["agent-devcontainer.slot"] = labels["agent-devcontainer.primary"]
        labels["agent-devcontainer.role"] = "primary"
        cid = register_container(slot_id or "shim-1", labels)
        print(json.dumps({"outcome": "success", "containerId": cid}))
    sys.exit(0)

if sub == "exec":
    if "--" in args:
        idx = args.index("--")
        cmd = args[idx + 1:]
        if cmd == ["id", "-un"]:
            print("vscode")
        else:
            print("exec:" + " ".join(cmd))
    sys.exit(0)

sys.exit(0)
`, stateFile, dcLogFile, startsLog)

	sshShim := fmt.Sprintf(`#!/usr/bin/env python3
import json, os, subprocess, sys

ssh_log = %q
shim_dir = %q
args = sys.argv[1:]
with open(ssh_log, "a") as f:
    f.write(json.dumps(args) + "\n")

if not args:
    sys.exit(1)

remote_cmd = args[-1]
env = dict(os.environ)
env["PATH"] = shim_dir + ":" + env.get("PATH", "")
p = subprocess.run(["/bin/sh", "-c", remote_cmd], env=env)
sys.exit(p.returncode)
`, sshLog, shimDir)

	writeExec := func(name, content string) {
		if err := os.WriteFile(filepath.Join(shimDir, name), []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeExec("git", gitShim)
	writeExec("docker", dockerShim)
	writeExec("devcontainer", devcontainerShim)
	writeExec("ssh", sshShim)

	return shimDir
}

func newArchTestEnv(t *testing.T, orchestratorBin, agentMCPBin string, expectedToken string) *archTestEnv {
	t.Helper()
	root := repoRootDir(t)
	base := t.TempDir()
	remoteRoot := filepath.Join(base, "remotes")
	projectsRoot := filepath.Join(base, "projects")
	stateDir := filepath.Join(base, "state")
	volsDir := filepath.Join(base, "vols")
	logDir := filepath.Join(base, "logs")
	sockPath := filepath.Join(base, "run", "orchestrator.sock")
	for _, d := range []string{remoteRoot, projectsRoot, stateDir, volsDir, logDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	srv, authHits, totalHits := startArchGitHTTPServer(t, remoteRoot, expectedToken)
	shimDir := setupArchShims(t, orchestratorBin, volsDir, srv.URL, logDir)
	extraEnv := []string{
		"PATH=" + shimDir + ":" + os.Getenv("PATH"),
		"DOCKER_BIN=" + filepath.Join(shimDir, "docker"),
	}
	startDaemonProcess(t, orchestratorBin, projectsRoot, stateDir, sockPath, extraEnv)

	return &archTestEnv{
		root:            root,
		orchestratorBin: orchestratorBin,
		agentMCPBin:     agentMCPBin,
		base:            base,
		remoteRoot:      remoteRoot,
		projectsRoot:    projectsRoot,
		stateDir:        stateDir,
		volsDir:         volsDir,
		logDir:          logDir,
		sockPath:        sockPath,
		shimDir:         shimDir,
		gitSRV:          srv,
		authHits:        authHits,
		totalHits:       totalHits,
	}
}

func (e *archTestEnv) writeProfiles(t *testing.T, profiles contracts.IdentityProfilesFile) {
	t.Helper()
	b, err := json.MarshalIndent(profiles, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.stateDir, "profiles.json"), append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (e *archTestEnv) unlockRAMKey(t *testing.T, key, kind, secret string) {
	t.Helper()
	args := []string{"auth-unlock", "--socket", e.sockPath, "--key", key}
	if kind != "" {
		args = append(args, "--kind", kind)
	}
	args = append(args, "--json")
	_, stderr, code := runOperatorCLIWithPTY(t, e.orchestratorBin, nil, secret+"\n", args...)
	if code != 0 {
		t.Fatalf("auth-unlock --key %s failed (code=%d): %s", key, code, stderr)
	}
}

func (e *archTestEnv) startMCPWithTransport(t *testing.T, args ...string) *mcpClientProc {
	t.Helper()
	fullArgs := append([]string{"--socket", e.sockPath}, args...)
	cmd := exec.Command(e.agentMCPBin, fullArgs...)
	cmd.Env = append(os.Environ(), "PATH="+e.shimDir+":"+os.Getenv("PATH"))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr syncBuffer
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
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	return newMCPClientProcFromPipes(cmd, stdin, stdout)
}

func newMCPClientProcFromPipes(cmd *exec.Cmd, stdin io.WriteCloser, stdout io.Reader) *mcpClientProc {
	return &mcpClientProc{
		cmd:    cmd,
		stdin:  stdin,
		reader: bufio.NewReader(stdout),
	}
}

func (e *archTestEnv) readDevcontainerLogs(t *testing.T) []devcontainerCallLog {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(e.logDir, "devcontainer_calls.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []devcontainerCallLog
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var item devcontainerCallLog
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			t.Fatalf("decode devcontainer log line %q: %v", line, err)
		}
		out = append(out, item)
	}
	return out
}

func (e *archTestEnv) containerStartCount(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(e.logDir, "container_starts.log"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	cnt := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) != "" {
			cnt++
		}
	}
	return cnt
}

func (e *archTestEnv) clearContainerStarts(t *testing.T) {
	t.Helper()
	_ = os.Remove(filepath.Join(e.logDir, "container_starts.log"))
	_ = os.Remove(filepath.Join(e.logDir, "devcontainer_calls.jsonl"))
}

func TestArchRedesign_EndToEndAcceptance(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("arch redesign acceptance tests require Linux/Unix domain sockets and POSIX shims")
	}

	root := repoRootDir(t)
	orchestratorBin, agentMCPBin := buildBinaries(t, root)

	t.Run("1_AutoCloneAndIdentityProfile", func(t *testing.T) {
		const tok = "ghp_hanzhadSecretToken123456"
		env := newArchTestEnv(t, orchestratorBin, agentMCPBin, tok)
		createBareRemoteRepo(t, env.remoteRoot, "hanzhad", "new-repo", map[string]string{
			".devcontainer/devcontainer.json": `{"name":"remote-new","image":"node:24.11-alpine3.22","remoteUser":"vscode"}`,
			"README.md":                       "# Auto-cloned repo\n",
		})
		env.writeProfiles(t, contracts.IdentityProfilesFile{
			Version: 1,
			Profiles: []contracts.IdentityProfile{
				{
					Pattern:           "github.com/hanzhad/*",
					GitUserName:       "Hanzhad Agent",
					GitUserEmail:      "agent@hanzhad.example",
					ForgeAuth:         contracts.AuthModeToken,
					ForgeSecretSource: contracts.SecretSourceRAM,
					ForgeSecretKey:    "hanzhad-agent",
				},
			},
		})
		env.unlockRAMKey(t, "hanzhad-agent", "forge", tok)

		// Verify repo does NOT pre-exist under /projects
		clonedDir := filepath.Join(env.projectsRoot, "hanzhad", "new-repo")
		if _, err := os.Stat(clonedDir); !os.IsNotExist(err) {
			t.Fatalf("expected %s not to exist before acquire", clonedDir)
		}

		emptyWS := t.TempDir()
		mcp := env.startMCPWithTransport(t, "--rw", "--workspace-root", emptyWS)
		_ = mcp.rpc(t, 1, "initialize", map[string]any{})

		txt, isErr := mcp.callTool(t, 2, "acquire", map[string]any{
			"project": "hanzhad/new-repo",
			"holder":  "agent-1",
		})
		if isErr {
			t.Fatalf("acquire failed: %s", txt)
		}
		if strings.Contains(txt, "lease_token") || strings.Contains(txt, tok) {
			t.Fatalf("acquire output leaked lease_token or RAM secret: %s", txt)
		}
		var acq contracts.AcquireResponse
		if err := json.Unmarshal([]byte(txt), &acq); err != nil {
			t.Fatalf("decode acquire response: %v\n%s", err, txt)
		}
		if acq.State != contracts.SlotStateActive || acq.SlotID == "" {
			t.Fatalf("expected active slot, got %+v", acq)
		}
		if acq.DevcontainerSource != "remote" {
			t.Fatalf("devcontainer_source = %q, want remote", acq.DevcontainerSource)
		}
		if acq.DevcontainerSHA256 == "" {
			t.Fatalf("expected non-empty devcontainer_sha256")
		}
		if acq.DiffersFromRemote != nil {
			t.Fatalf("expected differs_from_remote nil when no local .devcontainer, got %v", *acq.DiffersFromRemote)
		}

		// Repo was auto-cloned into /projects/hanzhad/new-repo without agent.env and without persisting token
		if _, err := os.Stat(filepath.Join(clonedDir, ".git", "ado-mirror")); err != nil {
			t.Fatalf("expected .git/ado-mirror marker: %v", err)
		}
		if _, err := os.Stat(filepath.Join(clonedDir, ".devcontainer", "agent-devcontainer", "agent.env")); !os.IsNotExist(err) {
			t.Fatalf("expected no agent.env in cloned repo")
		}
		gitCfg, _ := os.ReadFile(filepath.Join(clonedDir, ".git", "config"))
		if strings.Contains(string(gitCfg), tok) {
			t.Fatalf(".git/config leaked RAM token")
		}
		if env.authHits.Load() == 0 {
			t.Fatalf("expected authenticated git-http-backend hits using unlocked RAM token")
		}

		// Slot repo received profile-resolved Git identity
		slotRepo := filepath.Join(env.volsDir, "ado-ws-"+acq.SlotID, "new-repo")
		if gotName := runGit(t, slotRepo, "config", "--get", "user.name"); gotName != "Hanzhad Agent" {
			t.Fatalf("slot user.name = %q, want Hanzhad Agent", gotName)
		}
		if gotEmail := runGit(t, slotRepo, "config", "--get", "user.email"); gotEmail != "agent@hanzhad.example" {
			t.Fatalf("slot user.email = %q, want agent@hanzhad.example", gotEmail)
		}

		_, _ = mcp.callTool(t, 3, "release", map[string]any{"slot_id": acq.SlotID, "holder": "agent-1", "discard": true})
	})

	t.Run("2_LocalDevcontainerDockerAndSSH_BuildContext_Differs_WarmInvalidation", func(t *testing.T) {
		const tok = "ghp_localTransferToken12345"
		// Allow unauthenticated fetch from inside the shimmed slot container during ResetWarmSlot
		// (where no live gateway HTTP reverse-proxy sidecar is running); RAM auth + token minting
		// remain active on the daemon side and token enforcement is verified in subtests 1 and 5.
		env := newArchTestEnv(t, orchestratorBin, agentMCPBin, "")
		createBareRemoteRepo(t, env.remoteRoot, "hanzhad", "local-app", map[string]string{
			".devcontainer/devcontainer.json": `{"name":"remote-cfg","image":"node:24.11-alpine3.22"}`,
			"app.txt":                         "from-head\n",
		})
		env.writeProfiles(t, contracts.IdentityProfilesFile{
			Version: 1,
			Profiles: []contracts.IdentityProfile{
				{
					Pattern:           "github.com/hanzhad/*",
					GitUserName:       "Hanzhad Agent",
					GitUserEmail:      "agent@hanzhad.example",
					ForgeAuth:         contracts.AuthModeToken,
					ForgeSecretSource: contracts.SecretSourceRAM,
					ForgeSecretKey:    "hanzhad-agent",
				},
			},
		})
		env.unlockRAMKey(t, "hanzhad-agent", "forge", tok)

		wsRoot := filepath.Join(env.base, "host-ws")
		localCheckout := filepath.Join(wsRoot, "hanzhad", "local-app")
		if err := os.MkdirAll(filepath.Join(localCheckout, ".devcontainer"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(localCheckout, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localCheckout, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/hanzhad/local-app.git\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		localDCJSON := `{"name":"local-cfg","build":{"dockerfile":"Dockerfile","context":".."},"remoteUser":"vscode"}`
		if err := os.WriteFile(filepath.Join(localCheckout, ".devcontainer", "devcontainer.json"), []byte(localDCJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localCheckout, ".devcontainer", "Dockerfile"), []byte("FROM node:24.11-alpine3.22\nRUN echo v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// A. Acquire over --transport docker
		dockerMCP := env.startMCPWithTransport(t, "--rw", "--transport", "docker", "--container", "ado-daemon", "--workspace-root", wsRoot)
		_ = dockerMCP.rpc(t, 1, "initialize", map[string]any{})
		txt, isErr := dockerMCP.callTool(t, 2, "acquire", map[string]any{
			"project": "hanzhad/local-app",
			"holder":  "h1",
		})
		if isErr {
			t.Fatalf("docker transport acquire failed: %s", txt)
		}
		var acq1 contracts.AcquireResponse
		if err := json.Unmarshal([]byte(txt), &acq1); err != nil {
			t.Fatalf("decode acq1: %v\n%s", err, txt)
		}
		if acq1.DevcontainerSource != "local" || acq1.DevcontainerSHA256 == "" {
			t.Fatalf("expected local source & sha256, got %+v", acq1)
		}
		if acq1.DiffersFromRemote == nil || !*acq1.DiffersFromRemote {
			t.Fatalf("expected differs_from_remote=true, got %+v", acq1.DiffersFromRemote)
		}

		// Verify build saw Dockerfile v1 AND build.context: ".." snapshot containing app.txt from HEAD
		dcLogs := env.readDevcontainerLogs(t)
		var sawBuildV1 bool
		for _, entry := range dcLogs {
			if entry.Op == "build" && strings.Contains(entry.DockerfileContent, "RUN echo v1") {
				hasAppTxt := false
				for _, f := range entry.ContextFiles {
					if f == "app.txt" {
						hasAppTxt = true
						break
					}
				}
				if !hasAppTxt {
					t.Fatalf("expected build.context '..' snapshot to include app.txt from HEAD, got %v", entry.ContextFiles)
				}
				sawBuildV1 = true
			}
		}
		if !sawBuildV1 {
			t.Fatalf("expected devcontainer build with Dockerfile v1, logs=%+v", dcLogs)
		}

		// Verify shared /projects cache was NOT mutated and snapshot dir was cleaned up
		cachedMirror := filepath.Join(env.projectsRoot, "hanzhad", "local-app")
		if _, err := os.Stat(filepath.Join(cachedMirror, ".devcontainer", "Dockerfile")); !os.IsNotExist(err) {
			t.Fatalf("shared /projects cache was mutated with local Dockerfile")
		}
		if _, err := os.Stat(filepath.Join(env.stateDir, "generated", acq1.SlotID, "snapshot")); !os.IsNotExist(err) {
			t.Fatalf("temporary snapshot dir was not cleaned up for %s", acq1.SlotID)
		}

		// Park slot1
		if pkTxt, pkErr := dockerMCP.callTool(t, 3, "park", map[string]any{"slot_id": acq1.SlotID, "holder": "h1"}); pkErr {
			t.Fatalf("park failed: %s", pkTxt)
		}

		// B. Edit Dockerfile locally -> acquire over --transport ssh -> MUST invalidate warm parked slot and rebuild with v2
		if err := os.WriteFile(filepath.Join(localCheckout, ".devcontainer", "Dockerfile"), []byte("FROM node:24.11-alpine3.22\nRUN echo v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		sshMCP := env.startMCPWithTransport(t,
			"--rw",
			"--transport", "ssh",
			"--ssh-target", "ci@orch.local",
			"--ssh-opt", "-p",
			"--ssh-opt", "2222",
			"--container", "ado-daemon",
			"--workspace-root", wsRoot,
		)
		_ = sshMCP.rpc(t, 1, "initialize", map[string]any{})
		txt, isErr = sshMCP.callTool(t, 2, "acquire", map[string]any{
			"project": "hanzhad/local-app",
			"holder":  "h1",
		})
		if isErr {
			t.Fatalf("ssh transport acquire failed: %s", txt)
		}
		var acq2 contracts.AcquireResponse
		if err := json.Unmarshal([]byte(txt), &acq2); err != nil {
			t.Fatalf("decode acq2: %v\n%s", err, txt)
		}
		if acq2.SlotID == acq1.SlotID || acq2.Reused {
			t.Fatalf("expected warm parked slot %s NOT to be reused after Dockerfile edit, got %+v", acq1.SlotID, acq2)
		}
		if acq2.DevcontainerSHA256 == acq1.DevcontainerSHA256 {
			t.Fatalf("expected updated devcontainer_sha256 after Dockerfile edit")
		}
		dcLogs = env.readDevcontainerLogs(t)
		sawBuildV2 := false
		for _, entry := range dcLogs {
			if entry.Op == "build" && entry.SlotID == acq2.SlotID && strings.Contains(entry.DockerfileContent, "RUN echo v2") {
				sawBuildV2 = true
			}
		}
		if !sawBuildV2 {
			t.Fatalf("expected devcontainer build for %s with Dockerfile v2", acq2.SlotID)
		}
		sshRaw, err := os.ReadFile(filepath.Join(env.logDir, "ssh_calls.log"))
		if err != nil || !strings.Contains(string(sshRaw), "ci@orch.local") {
			t.Fatalf("expected ssh shim invocation log, got err=%v raw=%q", err, string(sshRaw))
		}
		if _, err := os.Stat(filepath.Join(env.stateDir, "generated", acq2.SlotID, "snapshot")); !os.IsNotExist(err) {
			t.Fatalf("temporary snapshot dir was not cleaned up for %s", acq2.SlotID)
		}

		// C. Unchanged Dockerfile -> park & acquire reuses warm slot
		if pkTxt, pkErr := sshMCP.callTool(t, 3, "park", map[string]any{"slot_id": acq2.SlotID, "holder": "h1"}); pkErr {
			t.Fatalf("park slot2 failed: %s", pkTxt)
		}
		txt, isErr = sshMCP.callTool(t, 4, "acquire", map[string]any{
			"project": "hanzhad/local-app",
			"holder":  "h1",
		})
		if isErr {
			t.Fatalf("warm reuse acquire failed: %s", txt)
		}
		var acq3 contracts.AcquireResponse
		_ = json.Unmarshal([]byte(txt), &acq3)
		if acq3.SlotID != acq2.SlotID || !acq3.Reused {
			t.Fatalf("expected warm reuse of %s when Dockerfile unchanged, got %+v", acq2.SlotID, acq3)
		}

		_, _ = dockerMCP.callTool(t, 4, "release", map[string]any{"slot_id": acq1.SlotID, "holder": "h1", "discard": true})
		_, _ = sshMCP.callTool(t, 5, "release", map[string]any{"slot_id": acq2.SlotID, "holder": "h1", "discard": true})
	})

	t.Run("3_ConfigSourceRemoteIgnoresLocal", func(t *testing.T) {
		const tok = "ghp_remoteOverrideToken12345"
		env := newArchTestEnv(t, orchestratorBin, agentMCPBin, tok)
		createBareRemoteRepo(t, env.remoteRoot, "hanzhad", "cfg-mode", map[string]string{
			".devcontainer/devcontainer.json": `{"name":"remote-only","image":"node:24.11-alpine3.22"}`,
			"README.md":                       "ok\n",
		})
		env.writeProfiles(t, contracts.IdentityProfilesFile{
			Version: 1,
			Profiles: []contracts.IdentityProfile{
				{
					Pattern:           "github.com/hanzhad/*",
					GitUserName:       "Hanzhad Agent",
					GitUserEmail:      "agent@hanzhad.example",
					ForgeAuth:         contracts.AuthModeToken,
					ForgeSecretSource: contracts.SecretSourceRAM,
					ForgeSecretKey:    "hanzhad-agent",
				},
			},
		})
		env.unlockRAMKey(t, "hanzhad-agent", "forge", tok)

		wsRoot := filepath.Join(env.base, "host-ws")
		localCheckout := filepath.Join(wsRoot, "hanzhad", "cfg-mode")
		if err := os.MkdirAll(filepath.Join(localCheckout, ".devcontainer"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(localCheckout, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localCheckout, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/hanzhad/cfg-mode.git\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localCheckout, ".devcontainer", "devcontainer.json"), []byte(`{"name":"local-ignored","build":{"dockerfile":"Dockerfile","context":"."}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(localCheckout, ".devcontainer", "Dockerfile"), []byte("FROM alpine:3.20\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		mcp := env.startMCPWithTransport(t, "--rw", "--transport", "docker", "--container", "ado-daemon", "--workspace-root", wsRoot)
		_ = mcp.rpc(t, 1, "initialize", map[string]any{})
		txt, isErr := mcp.callTool(t, 2, "acquire", map[string]any{
			"project":       "hanzhad/cfg-mode",
			"holder":        "h-remote",
			"config_source": "remote",
		})
		if isErr {
			t.Fatalf("acquire config_source=remote failed: %s", txt)
		}
		var acq contracts.AcquireResponse
		if err := json.Unmarshal([]byte(txt), &acq); err != nil {
			t.Fatalf("decode response: %v\n%s", err, txt)
		}
		if acq.DevcontainerSource != "remote" {
			t.Fatalf("devcontainer_source = %q, want remote", acq.DevcontainerSource)
		}
		if acq.DiffersFromRemote != nil {
			t.Fatalf("expected differs_from_remote omitted when config_source=remote, got %v", *acq.DiffersFromRemote)
		}
		for _, entry := range env.readDevcontainerLogs(t) {
			if entry.Op == "up" && entry.SlotID == acq.SlotID {
				if name, _ := entry.ParsedConfig["name"].(string); name != "remote-only" {
					t.Fatalf("expected remote-only config, got %+v", entry.ParsedConfig)
				}
			}
		}

		_, _ = mcp.callTool(t, 3, "release", map[string]any{"slot_id": acq.SlotID, "holder": "h-remote", "discard": true})
	})

	t.Run("4_DevcontainerMissingFailFast", func(t *testing.T) {
		const tok = "ghp_missingDCToken12345"
		env := newArchTestEnv(t, orchestratorBin, agentMCPBin, tok)
		createBareRemoteRepo(t, env.remoteRoot, "hanzhad", "no-dc-repo", map[string]string{
			"README.md": "no devcontainer anywhere\n",
		})
		createBareRemoteRepo(t, env.remoteRoot, "hanzhad", "has-remote-dc", map[string]string{
			".devcontainer/devcontainer.json": `{"name":"remote","image":"node:24.11-alpine3.22"}`,
		})
		env.writeProfiles(t, contracts.IdentityProfilesFile{
			Version: 1,
			Profiles: []contracts.IdentityProfile{
				{
					Pattern:           "github.com/hanzhad/*",
					GitUserName:       "Hanzhad Agent",
					GitUserEmail:      "agent@hanzhad.example",
					ForgeAuth:         contracts.AuthModeToken,
					ForgeSecretSource: contracts.SecretSourceRAM,
					ForgeSecretKey:    "hanzhad-agent",
				},
			},
		})
		env.unlockRAMKey(t, "hanzhad-agent", "forge", tok)

		emptyWS := t.TempDir()
		mcp := env.startMCPWithTransport(t, "--rw", "--workspace-root", emptyWS)
		_ = mcp.rpc(t, 1, "initialize", map[string]any{})
		env.clearContainerStarts(t)

		// A. Missing both locally and remotely
		txt, isErr := mcp.callTool(t, 2, "acquire", map[string]any{
			"project": "hanzhad/no-dc-repo",
			"holder":  "h-missing",
		})
		if !isErr || !strings.Contains(txt, string(contracts.ErrDevcontainerMissing)) {
			t.Fatalf("expected ERR_DEVCONTAINER_MISSING, got isErr=%v txt=%s", isErr, txt)
		}
		if !strings.Contains(txt, "inline_json") && !strings.Contains(txt, "devcontainer.json") {
			t.Fatalf("expected actionable hint in ERR_DEVCONTAINER_MISSING, got: %s", txt)
		}

		// B. config_source="local" when local .devcontainer/ is absent (even though remote exists)
		txt, isErr = mcp.callTool(t, 3, "acquire", map[string]any{
			"project":       "hanzhad/has-remote-dc",
			"holder":        "h-missing",
			"config_source": "local",
		})
		if !isErr || !strings.Contains(txt, string(contracts.ErrDevcontainerMissing)) {
			t.Fatalf("expected ERR_DEVCONTAINER_MISSING for config_source=local without local .devcontainer, got isErr=%v txt=%s", isErr, txt)
		}

		if cnt := env.containerStartCount(t); cnt != 0 {
			t.Fatalf("expected ZERO containers started on ERR_DEVCONTAINER_MISSING, got %d", cnt)
		}
	})

	t.Run("5_SecurityRejectionsAndRAMLocked", func(t *testing.T) {
		const tok = "ghp_RamLockedSecretMustNotLeak999"
		env := newArchTestEnv(t, orchestratorBin, agentMCPBin, tok)
		createBareRemoteRepo(t, env.remoteRoot, "hanzhad", "sec-repo", map[string]string{
			".devcontainer/devcontainer.json": `{"name":"remote-sec","image":"node:24.11-alpine3.22"}`,
		})
		env.writeProfiles(t, contracts.IdentityProfilesFile{
			Version: 1,
			Profiles: []contracts.IdentityProfile{
				{
					Pattern:           "github.com/hanzhad/*",
					GitUserName:       "Hanzhad Agent",
					GitUserEmail:      "agent@hanzhad.example",
					ForgeAuth:         contracts.AuthModeToken,
					ForgeSecretSource: contracts.SecretSourceRAM,
					ForgeSecretKey:    "locked-key",
				},
			},
		})

		wsRoot := filepath.Join(env.base, "sec-ws")
		if err := os.MkdirAll(wsRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		mcp := env.startMCPWithTransport(t, "--rw", "--workspace-root", wsRoot)
		_ = mcp.rpc(t, 1, "initialize", map[string]any{})
		env.clearContainerStarts(t)

		// A. ERR_RAM_LOCKED when RAM key is locked (and zero tokens leaked)
		txt, isErr := mcp.callTool(t, 2, "acquire", map[string]any{
			"project": "hanzhad/sec-repo",
			"holder":  "h-locked",
		})
		if !isErr || !strings.Contains(txt, string(contracts.ErrRAMLocked)) || !strings.Contains(txt, "auth-unlock --key locked-key") {
			t.Fatalf("expected ERR_RAM_LOCKED with auth-unlock --key locked-key hint, got isErr=%v txt=%s", isErr, txt)
		}
		if strings.Contains(txt, tok) {
			t.Fatalf("ERR_RAM_LOCKED leaked secret token: %s", txt)
		}

		// B. Explicit devcontainer_files security rejections before any image build
		validDC := `{"image":"node:24.11-alpine3.22"}`
		badFilesCases := []struct {
			name  string
			files map[string]string
		}{
			{"agent_env", map[string]string{"devcontainer.json": validDC, "agent-devcontainer/agent.env": "GH_TOKEN=ghp_123"}},
			{"dot_env", map[string]string{"devcontainer.json": validDC, ".env": "SECRET=1"}},
			{"foo_env", map[string]string{"devcontainer.json": validDC, "foo.env": "SECRET=1"}},
			{"cert_pem", map[string]string{"devcontainer.json": validDC, "cert.pem": "CERT"}},
			{"priv_key", map[string]string{"devcontainer.json": validDC, "priv.key": "KEY"}},
			{"traversal", map[string]string{"devcontainer.json": validDC, "../escape": "bad"}},
			{"abs_path", map[string]string{"devcontainer.json": validDC, "/abs/path": "bad"}},
			{"oversized_1mb", map[string]string{"devcontainer.json": validDC, "big.txt": strings.Repeat("a", (1<<20)+100)}},
			{"privileged_true", map[string]string{"devcontainer.json": `{"image":"node:24.11-alpine3.22","privileged":true}`}},
			{"docker_sock", map[string]string{"devcontainer.json": `{"image":"node:24.11-alpine3.22","mounts":["type=bind,source=/var/run/docker.sock,target=/var/run/docker.sock"]}`}},
		}
		for idx, tc := range badFilesCases {
			txt, isErr = mcp.callTool(t, 10+idx, "acquire", map[string]any{
				"holder":             "h-sec",
				"devcontainer_files": tc.files,
			})
			if !isErr {
				t.Fatalf("case %s: expected acquire rejection, got success: %s", tc.name, txt)
			}
		}

		// C. inline_json security rejections
		for idx, badInline := range []string{
			`{"image":"node:24.11-alpine3.22","privileged":true}`,
			`{"image":"node:24.11-alpine3.22","mounts":["type=bind,source=/var/run/docker.sock,target=/var/run/docker.sock"]}`,
		} {
			txt, isErr = mcp.callTool(t, 30+idx, "acquire", map[string]any{
				"holder":      "h-sec",
				"inline_json": badInline,
			})
			if !isErr || !strings.Contains(txt, string(contracts.ErrConfigValidation)) {
				t.Fatalf("expected ERR_CONFIG_VALIDATION for inline %s, got isErr=%v txt=%s", badInline, isErr, txt)
			}
		}

		// D. Symlink inside local .devcontainer/ blocked before image build
		symProj := filepath.Join(wsRoot, "sym-proj")
		if err := os.MkdirAll(filepath.Join(symProj, ".devcontainer"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(symProj, ".devcontainer", "devcontainer.json"), []byte(validDC), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc/passwd", filepath.Join(symProj, ".devcontainer", "leak.txt")); err != nil {
			t.Fatal(err)
		}
		txt, isErr = mcp.callTool(t, 40, "acquire", map[string]any{
			"project": symProj,
			"holder":  "h-sec",
		})
		if !isErr || !strings.Contains(txt, string(contracts.ErrPathEscape)) {
			t.Fatalf("expected ERR_PATH_ESCAPE for symlink in local .devcontainer, got isErr=%v txt=%s", isErr, txt)
		}

		if cnt := env.containerStartCount(t); cnt != 0 {
			t.Fatalf("expected ZERO containers started across security rejections, got %d", cnt)
		}

		// E. Host auto-scan strips on-disk agent.env without leaking it
		env.unlockRAMKey(t, "locked-key", "forge", tok)
		createBareRemoteRepo(t, env.remoteRoot, "hanzhad", "strip-proj", map[string]string{
			"README.md": "strip test\n",
		})
		stripProj := filepath.Join(wsRoot, "hanzhad", "strip-proj")
		if err := os.MkdirAll(filepath.Join(stripProj, ".devcontainer", "agent-devcontainer"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stripProj, ".devcontainer", "devcontainer.json"), []byte(validDC), 0o644); err != nil {
			t.Fatal(err)
		}
		const diskSecret = "ghp_onDiskSecretShouldNotLeak999"
		if err := os.WriteFile(filepath.Join(stripProj, ".devcontainer", "agent-devcontainer", "agent.env"), []byte("GH_TOKEN="+diskSecret+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		txt, isErr = mcp.callTool(t, 50, "acquire", map[string]any{
			"project": "hanzhad/strip-proj",
			"holder":  "h-strip",
		})
		if isErr {
			t.Fatalf("expected auto-scan acquire with stripped agent.env to succeed, got: %s", txt)
		}
		if strings.Contains(txt, diskSecret) {
			t.Fatalf("acquire leaked on-disk agent.env secret")
		}
		var acqStrip contracts.AcquireResponse
		_ = json.Unmarshal([]byte(txt), &acqStrip)
		if acqStrip.DevcontainerSource != "local" {
			t.Fatalf("expected devcontainer_source=local, got %+v", acqStrip)
		}
		genRaw, _ := os.ReadFile(filepath.Join(env.stateDir, "generated", acqStrip.SlotID, "devcontainer.json"))
		if strings.Contains(string(genRaw), diskSecret) {
			t.Fatalf("generated config leaked on-disk agent.env secret")
		}
		leaseRaw, _ := os.ReadFile(filepath.Join(env.stateDir, "leases", acqStrip.SlotID+".json"))
		if strings.Contains(string(leaseRaw), diskSecret) {
			t.Fatalf("lease state leaked on-disk agent.env secret")
		}
		if _, err := os.Stat(filepath.Join(env.volsDir, "ado-ws-"+acqStrip.SlotID, "strip-proj", ".devcontainer", "agent-devcontainer", "agent.env")); !os.IsNotExist(err) {
			t.Fatalf("stripped agent.env must not be unpacked into slot workspace")
		}
		_, _ = mcp.callTool(t, 51, "release", map[string]any{"slot_id": acqStrip.SlotID, "holder": "h-strip", "discard": true})

		// F. profiles.json rejects embedded plaintext ghp_* / PEM secrets
		const badProfileTok = "ghp_EmbeddedPlaintextSecret123456"
		env.writeProfiles(t, contracts.IdentityProfilesFile{
			Version: 1,
			Profiles: []contracts.IdentityProfile{
				{
					Pattern:        "github.com/hanzhad/*",
					GitUserName:    "Bad",
					GitUserEmail:   "bad@example.com",
					ForgeAuth:      contracts.AuthModeToken,
					ForgeSecretKey: badProfileTok,
				},
			},
		})
		txt, isErr = mcp.callTool(t, 60, "acquire", map[string]any{
			"project": "hanzhad/sec-repo",
			"holder":  "h-badprof",
		})
		if !isErr || !strings.Contains(txt, string(contracts.ErrAuthFailed)) {
			t.Fatalf("expected ERR_AUTH_FAILED for plaintext secret in profiles.json, got isErr=%v txt=%s", isErr, txt)
		}
		if strings.Contains(txt, badProfileTok) {
			t.Fatalf("error leaked plaintext token from profiles.json: %s", txt)
		}

		// Also verify PEM private key header rejection in profiles.json
		if err := os.WriteFile(filepath.Join(env.stateDir, "profiles.json"), []byte(`{"version":1,"profiles":[{"pattern":"github.com/hanzhad/*","git_user_name":"Bad","git_user_email":"bad@example.com","forge_auth":"token","git_signing_key":"-----BEGIN OPENSSH PRIVATE KEY-----"}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		txt, isErr = mcp.callTool(t, 61, "acquire", map[string]any{
			"project": "hanzhad/sec-repo",
			"holder":  "h-badpem",
		})
		if !isErr || !strings.Contains(txt, string(contracts.ErrAuthFailed)) {
			t.Fatalf("expected ERR_AUTH_FAILED for PEM key in profiles.json, got isErr=%v txt=%s", isErr, txt)
		}
	})

	t.Run("6_InlineWithProject_MainAutoCloneFetch_And_ProjectClone", func(t *testing.T) {
		const tok = "ghp_streamCloneToken12345"
		env := newArchTestEnv(t, orchestratorBin, agentMCPBin, tok)
		_, seedStream := createBareRemoteRepo(t, env.remoteRoot, "hanzhad", "stream-repo", map[string]string{
			"file.txt": "v1\n",
		})
		_, seedClone := createBareRemoteRepo(t, env.remoteRoot, "hanzhad", "clone-only-repo", map[string]string{
			"hello.txt": "clone-v1\n",
		})
		env.writeProfiles(t, contracts.IdentityProfilesFile{
			Version: 1,
			Profiles: []contracts.IdentityProfile{
				{
					Pattern:           "github.com/hanzhad/*",
					GitUserName:       "Hanzhad Agent",
					GitUserEmail:      "agent@hanzhad.example",
					ForgeAuth:         contracts.AuthModeToken,
					ForgeSecretSource: contracts.SecretSourceRAM,
					ForgeSecretKey:    "hanzhad-agent",
				},
			},
		})
		env.unlockRAMKey(t, "hanzhad-agent", "forge", tok)

		mcp := env.startMCPWithTransport(t, "--rw", "--workspace-root", t.TempDir())
		_ = mcp.rpc(t, 1, "initialize", map[string]any{})

		// A. @main auto-clones uncloned repo
		txt, isErr := mcp.callTool(t, 2, "read", map[string]any{
			"slot_id": "@main",
			"project": "hanzhad/stream-repo",
			"path":    "file.txt",
		})
		if isErr || !strings.Contains(txt, "v1") {
			t.Fatalf("@main auto-clone read failed: isErr=%v txt=%s", isErr, txt)
		}

		// B. Push new remote commit -> @main auto-fetches it
		if err := os.WriteFile(filepath.Join(seedStream, "file.txt"), []byte("v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, seedStream, "add", "file.txt")
		runGit(t, seedStream, "commit", "-m", "v2")
		runGit(t, seedStream, "push", "origin", "main")

		txt, isErr = mcp.callTool(t, 3, "read", map[string]any{
			"slot_id": "@main",
			"project": "hanzhad/stream-repo",
			"path":    "file.txt",
		})
		if isErr || !strings.Contains(txt, "v2") {
			t.Fatalf("@main auto-fetch did not pick up v2: isErr=%v txt=%s", isErr, txt)
		}

		// C. @main read-only enforcement
		txt, isErr = mcp.callTool(t, 4, "write", map[string]any{
			"slot_id": "@main",
			"project": "hanzhad/stream-repo",
			"path":    "file.txt",
			"content": "hack",
		})
		if !isErr || !strings.Contains(txt, string(contracts.ErrReadOnlyRepo)) {
			t.Fatalf("expected ERR_READ_ONLY_REPO on @main write, got isErr=%v txt=%s", isErr, txt)
		}

		// D. project_clone initial clone & refresh fetch
		txt, isErr = mcp.callTool(t, 5, "project_clone", map[string]any{
			"repo": "hanzhad/clone-only-repo",
		})
		if isErr {
			t.Fatalf("project_clone failed: %s", txt)
		}
		var clone1 contracts.ProjectCloneResponse
		if err := json.Unmarshal([]byte(txt), &clone1); err != nil || !clone1.Cloned || clone1.Branch != "main" {
			t.Fatalf("unexpected project_clone response: %s (err=%v)", txt, err)
		}

		if err := os.WriteFile(filepath.Join(seedClone, "hello.txt"), []byte("clone-v2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, seedClone, "add", "hello.txt")
		runGit(t, seedClone, "commit", "-m", "clone v2")
		runGit(t, seedClone, "push", "origin", "main")

		txt, isErr = mcp.callTool(t, 6, "project_clone", map[string]any{
			"repo": "hanzhad/clone-only-repo",
		})
		if isErr {
			t.Fatalf("second project_clone failed: %s", txt)
		}
		var clone2 contracts.ProjectCloneResponse
		_ = json.Unmarshal([]byte(txt), &clone2)
		if clone2.Cloned {
			t.Fatalf("expected Cloned=false on second project_clone, got %+v", clone2)
		}
		txt, isErr = mcp.callTool(t, 7, "read", map[string]any{
			"slot_id": "@main",
			"project": "hanzhad/clone-only-repo",
			"path":    "hello.txt",
		})
		if isErr || !strings.Contains(txt, "clone-v2") {
			t.Fatalf("expected @main after project_clone refresh to see clone-v2, got isErr=%v txt=%s", isErr, txt)
		}

		// E. Combined inline_json + project
		txt, isErr = mcp.callTool(t, 8, "acquire", map[string]any{
			"project":     "hanzhad/stream-repo",
			"holder":      "h-inline-proj",
			"inline_json": `{"name":"inline-proj","image":"node:24.11-alpine3.22"}`,
		})
		if isErr {
			t.Fatalf("acquire inline_json + project failed: %s", txt)
		}
		var acq contracts.AcquireResponse
		if err := json.Unmarshal([]byte(txt), &acq); err != nil {
			t.Fatalf("decode acquire inline+project: %v\n%s", err, txt)
		}
		if acq.DevcontainerSource != "inline" || acq.SlotID == "" {
			t.Fatalf("expected devcontainer_source=inline and non-empty slot_id, got %+v", acq)
		}
		txt, isErr = mcp.callTool(t, 9, "read", map[string]any{
			"slot_id": acq.SlotID,
			"path":    "stream-repo/file.txt",
		})
		if isErr || !strings.Contains(txt, "v2") {
			t.Fatalf("expected stream-repo mounted inside inline+project slot with v2, got isErr=%v txt=%s", isErr, txt)
		}
		_, _ = mcp.callTool(t, 10, "release", map[string]any{"slot_id": acq.SlotID, "holder": "h-inline-proj", "discard": true})
	})

	t.Run("7_MCPInstructionsAndToolSchemaAudit", func(t *testing.T) {
		env := newArchTestEnv(t, orchestratorBin, agentMCPBin, "")
		rwMCP := env.startMCPWithTransport(t, "--rw")
		initResp := rwMCP.rpc(t, 1, "initialize", map[string]any{})
		initRes := initResp["result"].(map[string]any)
		instr, _ := initRes["instructions"].(string)
		if strings.TrimSpace(instr) == "" {
			t.Fatal("expected non-empty initialize instructions")
		}
		lines := strings.Split(strings.TrimSpace(instr), "\n")
		if len(lines) > 15 {
			t.Fatalf("expected initialize instructions <= 15 lines, got %d:\n%s", len(lines), instr)
		}

		rwList := rwMCP.rpc(t, 2, "tools/list", map[string]any{})
		rwTools := rwList["result"].(map[string]any)["tools"].([]any)
		if len(rwTools) != len(agentapi.Actions()) {
			t.Fatalf("expected %d --rw tools, got %d", len(agentapi.Actions()), len(rwTools))
		}

		roMCP := env.startMCPWithTransport(t, "--ro")
		_ = roMCP.rpc(t, 1, "initialize", map[string]any{})
		roList := roMCP.rpc(t, 2, "tools/list", map[string]any{})
		roTools := roList["result"].(map[string]any)["tools"].([]any)
		if len(roTools) != len(agentapi.ActionsForMode(true)) {
			t.Fatalf("expected %d --ro tools, got %d", len(agentapi.ActionsForMode(true)), len(roTools))
		}

		var sawAcquireConfigSource bool
		var sawProjectClone bool
		var allText strings.Builder
		allText.WriteString(instr + "\n")
		for _, raw := range rwTools {
			tm := raw.(map[string]any)
			name, _ := tm["name"].(string)
			desc, _ := tm["description"].(string)
			allText.WriteString(desc + "\n")
			if name == "project_clone" {
				sawProjectClone = true
			}
			if schema, ok := tm["inputSchema"].(map[string]any); ok {
				if props, ok := schema["properties"].(map[string]any); ok {
					for pName, pVal := range props {
						if pm, ok := pVal.(map[string]any); ok {
							if pDesc, ok := pm["description"].(string); ok {
								allText.WriteString(pDesc + "\n")
							}
							if name == "acquire" && pName == "config_source" {
								sawAcquireConfigSource = true
								enumVals, _ := pm["enum"].([]any)
								if len(enumVals) != 3 {
									t.Fatalf("expected acquire.config_source enum [auto local remote], got %v", enumVals)
								}
							}
						}
					}
				}
			}
		}
		if !sawAcquireConfigSource || !sawProjectClone {
			t.Fatalf("missing acquire.config_source (%v) or project_clone (%v)", sawAcquireConfigSource, sawProjectClone)
		}

		lowerAudit := strings.ToLower(allText.String())
		for _, forbidden := range []string{
			"manually clone",
			"manual git clone",
			"git clone into projects_root",
			"must contain agent.env",
			"requires agent.env",
		} {
			if strings.Contains(lowerAudit, forbidden) {
				t.Fatalf("MCP instructions/schemas still contain outdated guidance %q", forbidden)
			}
		}
		_ = fmt.Sprintf("audited %d rw tools and %d instruction lines", len(rwTools), len(lines))
	})
}
