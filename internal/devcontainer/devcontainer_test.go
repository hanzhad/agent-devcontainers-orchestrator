package devcontainer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type recordedCall struct {
	cwd  string
	env  map[string]string
	name string
	args []string
}

type mockRunner struct {
	mu    sync.Mutex
	calls []recordedCall
	hook  func(cwd string, env map[string]string, name string, args []string) (int, string, string, error)
}

func (m *mockRunner) Run(_ context.Context, cwd string, env map[string]string, name string, args ...string) (int, string, string, error) {
	m.mu.Lock()
	m.calls = append(m.calls, recordedCall{
		cwd:  cwd,
		env:  env,
		name: name,
		args: append([]string(nil), args...),
	})
	hook := m.hook
	m.mu.Unlock()

	if hook != nil {
		return hook(cwd, env, name, args)
	}
	return 0, "", "", nil
}

func TestReadConfigurationBuildUpExecDown(t *testing.T) {
	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "read-configuration"):
				return 0, `{"configuration":{"name":"go-dev","image":"golang:1.25","mounts":["type=volume,source=go-mod,target=/go/pkg/mod"],"forwardPorts":[3000],"hostRequirements":{"memory":"4gb"}}}`, "", nil
			case strings.HasPrefix(joined, "up "):
				return 0, "log line\n{\"outcome\":\"success\",\"containerId\":\"cid-slot-1\"}\n", "", nil
			case strings.HasPrefix(joined, "exec "):
				return 2, "out", "err", fmt.Errorf("exit status 2")
			case strings.HasPrefix(joined, "ps -aq"):
				return 0, "cid-slot-1\ngw-slot-1\n", "", nil
			case strings.HasPrefix(joined, "volume ls -q"):
				return 0, "ws-slot-1\n", "", nil
			case strings.HasPrefix(joined, "network ls -q"):
				return 0, "net-slot-1\n", "", nil
			default:
				return 0, "", "", nil
			}
		},
	}

	r := New(Config{CgroupParent: "/sys/fs/cgroup/agent-devcontainer", Runner: runner})
	if r.CgroupParent() != "/sys/fs/cgroup/agent-devcontainer" {
		t.Fatalf("unexpected CgroupParent: %q", r.CgroupParent())
	}
	ctx := context.Background()

	cfg, err := r.ReadConfiguration(ctx, "/ws", "/cfg/devcontainer.json")
	if err != nil {
		t.Fatalf("ReadConfiguration failed: %v", err)
	}
	if cfg.Name != "go-dev" || cfg.HostRequirements.MemoryBytes != 4*1024*1024*1024 {
		t.Fatalf("unexpected ReadConfiguration result: %+v", cfg)
	}
	if len(cfg.Mounts) != 1 || cfg.Mounts[0].Source != "go-mod" {
		t.Fatalf("unexpected mounts: %+v", cfg.Mounts)
	}

	if err := r.Build(ctx, "/ws", "/cfg/devcontainer.json", true); err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	cid, err := r.Up(ctx, "slot-1", "/ws", "/cfg/devcontainer.json")
	if err != nil {
		t.Fatalf("Up failed: %v", err)
	}
	if cid != "cid-slot-1" {
		t.Fatalf("expected cid-slot-1, got %q", cid)
	}

	exitCode, out, errOut, err := r.Exec(ctx, "slot-1", "/workspaces/app", []string{"go", "test"}, map[string]string{"FOO": "bar"})
	if err != nil {
		t.Fatalf("non-zero child exit should return nil error, got %v", err)
	}
	if exitCode != 2 || out != "out" || errOut != "err" {
		t.Fatalf("unexpected exec output: code=%d out=%q err=%q", exitCode, out, errOut)
	}

	runner.mu.Lock()
	var upArgs, execArgs []string
	for _, c := range runner.calls {
		if len(c.args) != 0 && c.args[0] == "up" {
			upArgs = c.args
		}
		if len(c.args) != 0 && c.args[0] == "exec" {
			execArgs = c.args
		}
	}
	runner.mu.Unlock()
	if !strings.Contains(strings.Join(upArgs, " "), "--id-label agent-devcontainer.primary=slot-1") {
		t.Fatalf("Up must pass --id-label agent-devcontainer.primary=slot-1, got %v", upArgs)
	}
	if !strings.Contains(strings.Join(upArgs, " "), "--update-remote-user-uid-default off") {
		t.Fatalf("Up must pass --update-remote-user-uid-default off, got %v", upArgs)
	}
	if !strings.Contains(strings.Join(execArgs, " "), "--id-label agent-devcontainer.primary=slot-1") {
		t.Fatalf("Exec must pass --id-label agent-devcontainer.primary=slot-1, got %v", execArgs)
	}
	if slices.Contains(execArgs, "--workspace-folder") {
		t.Fatalf("Exec must not pass --workspace-folder for in-container cwd, got %v", execArgs)
	}
	joinedExec := strings.Join(execArgs, " ")
	if !strings.Contains(joinedExec, `sh -c cd '/workspaces/app' && exec "$@" _ go test`) {
		t.Fatalf("expected sh -c cd wrapper in Exec args, got %v", execArgs)
	}

	if err := r.Down(ctx, "slot-1", "", true); err != nil {
		t.Fatalf("Down failed: %v", err)
	}
}

func TestLogsStatsCleanupAndListLabeledSlots(t *testing.T) {
	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "ps -aq"):
				return 0, "cid-1\n", "", nil
			case strings.HasPrefix(joined, "logs --tail 50 cid-1"):
				return 0, "hello logs", "", nil
			case strings.HasPrefix(joined, "stats --no-stream"):
				return 0, "12.50%|256MiB / 2GiB\n", "", nil
			case strings.HasPrefix(joined, "ps -a --filter label=agent-devcontainer.slot"):
				return 0, "slot-b\nslot-a\nslot-b\n", "", nil
			case strings.HasPrefix(joined, "volume ls -q"):
				return 0, "ws-vol\n", "", nil
			default:
				return 0, "", "", nil
			}
		},
	}

	r := New(Config{Runner: runner})
	ctx := context.Background()

	logs, err := r.Logs(ctx, "slot-a", "app", 50)
	if err != nil || logs != "hello logs" {
		t.Fatalf("Logs unexpected: logs=%q err=%v", logs, err)
	}

	cpu, mem, err := r.StatsCPUAndMem(ctx, "cid-1")
	if err != nil {
		t.Fatalf("StatsCPUAndMem failed: %v", err)
	}
	if cpu != 12.50 || mem != 256*1024*1024 {
		t.Fatalf("unexpected stats: cpu=%v mem=%d", cpu, mem)
	}

	slots, err := r.ListLabeledSlots(ctx)
	if err != nil {
		t.Fatalf("ListLabeledSlots failed: %v", err)
	}
	if !slices.Equal(slots, []string{"slot-a", "slot-b"}) {
		t.Fatalf("unexpected labeled slots: %v", slots)
	}

	if err := r.CleanupSlotContainersAndVolumes(ctx, "slot-a", "ws-vol", []string{"pg-data"}); err != nil {
		t.Fatalf("CleanupSlotContainersAndVolumes failed: %v", err)
	}

	runner.mu.Lock()
	defer runner.mu.Unlock()
	var sawVolRm bool
	for _, c := range runner.calls {
		cmd := strings.Join(c.args, " ")
		if strings.HasPrefix(cmd, "volume rm -f") && strings.Contains(cmd, "ws-vol") && strings.Contains(cmd, "pg-data") {
			sawVolRm = true
		}
	}
	if !sawVolRm {
		t.Fatalf("expected volume rm for workspaceVolume and dataVolumes")
	}
}

func TestProcessGroupKillOnContextCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group kill test runs on Unix/Linux")
	}

	pidFile := filepath.Join(t.TempDir(), "child.pid")
	runner := processGroupRunner{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Spawn a shell that spawns a background sleep grandchild and records its PID.
	script := fmt.Sprintf("sleep 30 & echo $! > %q; wait", pidFile)

	done := make(chan error, 1)
	go func() {
		_, _, _, err := runner.Run(ctx, "", nil, "sh", "-c", script)
		done <- err
	}()

	// Wait until grandchild PID is written.
	var childPID int
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(pidFile)
		if err == nil {
			if p, pErr := strconv.Atoi(strings.TrimSpace(string(raw))); pErr == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatal("grandchild process never wrote PID file")
	}

	// Verify grandchild is alive before cancellation.
	if err := syscall.Kill(childPID, 0); err != nil {
		t.Fatalf("expected grandchild %d to be alive, got %v", childPID, err)
	}

	// Cancel context -> Caller Lifeline must SIGKILL the entire process group immediately.
	cancel()

	select {
	case err := <-done:
		if !contracts.IsCode(err, contracts.ErrCallerCancelled) {
			t.Fatalf("expected %s, got %v", contracts.ErrCallerCancelled, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("processGroupRunner.Run did not return promptly after ctx cancel")
	}

	// In containers, PID 1 may not reap reparented grandchildren immediately,
	// leaving them in 'Z' (zombie) state. Treat gone or zombie as terminated.
	dead := false
	for i := 0; i < 40; i++ {
		if isPIDDeadOrZombie(childPID) {
			dead = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !dead {
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("grandchild PID %d survived process-group kill", childPID)
	}
}

func isPIDDeadOrZombie(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return true
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	if idx := strings.LastIndexByte(string(data), ')'); idx >= 0 {
		rest := strings.TrimSpace(string(data[idx+1:]))
		if strings.HasPrefix(rest, "Z") || strings.HasPrefix(rest, "X") {
			return true
		}
	}
	return false
}

func TestLogsPrefersPrimaryAndExcludesGatewayFallback(t *testing.T) {
	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "label=agent-devcontainer.primary=slot-x"):
				return 0, "", "", nil
			case strings.Contains(joined, "label=agent-devcontainer.slot=slot-x"):
				return 0, "gw-1|gateway\nslot-ctr-1|\n", "", nil
			case strings.HasPrefix(joined, "logs --tail 25 slot-ctr-1"):
				return 0, "slot-log-line", "", nil
			default:
				return 0, "", "", nil
			}
		},
	}

	r := New(Config{Runner: runner})
	out, err := r.Logs(context.Background(), "slot-x", "", 25)
	if err != nil {
		t.Fatalf("Logs fallback failed: %v", err)
	}
	if out != "slot-log-line" {
		t.Fatalf("expected logs from slot-ctr-1 (excluding gateway), got %q", out)
	}
}

func TestExecWrapsDevcontainerCLIFailuresWithoutStackTraces(t *testing.T) {
	nodeNotFoundErr := `[2026-12-15T19:00:00.000Z] @devcontainers/cli 0.72.0. Node.js v20.18.0. linux 6.6.0 x64.
Error: Dev container not found.
    at yQ (/usr/local/lib/node_modules/@devcontainers/cli/dist/spec-node/devContainersSpecCLI.js:465:1234)
    at async sQ (/usr/local/lib/node_modules/@devcontainers/cli/dist/spec-node/devContainersSpecCLI.js:462:567)
Node.js v20.18.0`

	nodeCrashErr := `[2026-12-15T19:00:00.000Z] @devcontainers/cli 0.72.0. Node.js v20.18.0.
Error: Unexpected Docker API failure
    at run (/usr/local/lib/node_modules/@devcontainers/cli/dist/spec-node/devContainersSpecCLI.js:99:12)`

	t.Run("missing container maps to ErrSlotNotFound without stack trace", func(t *testing.T) {
		runner := &mockRunner{
			hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
				return 1, "", nodeNotFoundErr, fmt.Errorf("exit status 1")
			},
		}
		r := New(Config{Runner: runner})
		code, stdout, stderr, err := r.Exec(context.Background(), "slot-dead", "", []string{"echo", "hi"}, nil)
		if !contracts.IsCode(err, contracts.ErrSlotNotFound) {
			t.Fatalf("expected ErrSlotNotFound, got %v", err)
		}
		if code != -1 || stdout != "" || stderr != "" {
			t.Fatalf("expected empty output on CLI failure, got code=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		if strings.Contains(err.Error(), "\n") || strings.Contains(err.Error(), "devContainersSpecCLI.js") {
			t.Fatalf("error must not leak multi-line Node.js stack trace, got: %q", err.Error())
		}
	})

	t.Run("generic CLI crash maps to ErrInternal without stack trace", func(t *testing.T) {
		runner := &mockRunner{
			hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
				return 1, "", nodeCrashErr, fmt.Errorf("exit status 1")
			},
		}
		r := New(Config{Runner: runner})
		_, _, _, err := r.Exec(context.Background(), "slot-err", "", []string{"echo", "hi"}, nil)
		if !contracts.IsCode(err, contracts.ErrInternal) {
			t.Fatalf("expected ErrInternal, got %v", err)
		}
		if strings.Contains(err.Error(), "\n") || strings.Contains(err.Error(), "devContainersSpecCLI.js") {
			t.Fatalf("error must not leak multi-line Node.js stack trace, got: %q", err.Error())
		}
	})
}

func TestInstanceIDLabelPropagation(t *testing.T) {
	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			joined := strings.Join(args, " ")
			if strings.HasPrefix(joined, "up ") {
				return 0, `{"outcome":"success","containerId":"cid-inst-1"}`, "", nil
			}
			return 0, "", "", nil
		},
	}

	r := New(Config{InstanceID: "inst-iso-1", Runner: runner})
	ctx := context.Background()

	if _, err := r.Up(ctx, "slot-1", "/ws", "/cfg/devcontainer.json"); err != nil {
		t.Fatalf("Up failed: %v", err)
	}
	if _, err := r.ListLabeledSlots(ctx); err != nil {
		t.Fatalf("ListLabeledSlots failed: %v", err)
	}
	if err := r.Down(ctx, "slot-1", "", true); err != nil {
		t.Fatalf("Down failed: %v", err)
	}

	runner.mu.Lock()
	calls := append([]recordedCall(nil), runner.calls...)
	runner.mu.Unlock()

	var sawUpLabel, sawListFilter bool
	for _, c := range calls {
		cmd := strings.Join(c.args, " ")
		if strings.HasPrefix(cmd, "up ") && strings.Contains(cmd, "--id-label ado.instance=inst-iso-1") {
			sawUpLabel = true
		}
		if strings.HasPrefix(cmd, "ps -a ") && strings.Contains(cmd, "--filter label=ado.instance=inst-iso-1") {
			sawListFilter = true
		}
	}
	if !sawUpLabel || !sawListFilter {
		t.Fatalf("expected ado.instance label propagation: up=%v list=%v", sawUpLabel, sawListFilter)
	}
}

func TestStopAndStartSlotContainersIncludesComposeSidecars(t *testing.T) {
	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "ps -q --filter label=agent-devcontainer.slot=slot-comp"):
				return 0, "ctr-app\nctr-db\nctr-gw\n", "", nil
			case strings.HasPrefix(joined, "ps -a --filter label=agent-devcontainer.slot=slot-comp"):
				return 0, "ctr-gw|gateway\nctr-db|\nctr-app|\n", "", nil
			default:
				return 0, "", "", nil
			}
		},
	}

	r := New(Config{InstanceID: "inst-1", Runner: runner})
	ctx := context.Background()

	if err := r.StopSlotContainers(ctx, "slot-comp"); err != nil {
		t.Fatalf("StopSlotContainers failed: %v", err)
	}
	if err := r.StartSlotContainers(ctx, "slot-comp"); err != nil {
		t.Fatalf("StartSlotContainers failed: %v", err)
	}

	runner.mu.Lock()
	calls := append([]recordedCall(nil), runner.calls...)
	runner.mu.Unlock()

	var sawStopAll, sawStartNonGW bool
	for _, c := range calls {
		cmd := strings.Join(c.args, " ")
		if cmd == "stop ctr-app ctr-db ctr-gw" {
			sawStopAll = true
		}
		if cmd == "start ctr-db ctr-app" {
			sawStartNonGW = true
		}
	}
	if !sawStopAll || !sawStartNonGW {
		t.Fatalf("expected stop all and start non-gateway sidecars+app: stopAll=%v startNonGW=%v calls=%+v",
			sawStopAll, sawStartNonGW, calls)
	}
}

func TestSanitizeCLIErrorMessagePreservesDockerBuildAndRunDetails(t *testing.T) {
	t.Run("docker build failure preserves preceding build errors without stack trace", func(t *testing.T) {
		longCmd := "Error: Command failed: docker build -f /tmp/devcontainercli/container-features/Dockerfile-with-features -t vsc-slot-1234567890-abcdef1234567890 --build-arg FOO=bar --build-arg BAZ=qux --label devcontainer.metadata=very-long-metadata-payload-that-exceeds-240-characters-by-a-wide-margin /workspaces/project"
		stderr := strings.Join([]string{
			"[2026-12-15T22:10:00.000Z] @devcontainers/cli 0.92.0. Node.js v24.1.0. linux 6.6.0 x64.",
			"[2026-12-15T22:10:01.000Z] Start: Run: docker buildx build --load -f /tmp/Dockerfile /ws",
			"#0 building with \"default\" instance using docker driver",
			"#4 [2/4] RUN apt-get update && apt-get install -y nonexistent-pkg",
			"#4 1.234 E: Unable to locate package nonexistent-pkg",
			"------",
			"ERROR: failed to solve: process \"/bin/sh -c apt-get update && apt-get install -y nonexistent-pkg\" did not complete successfully: exit code: 100",
			"[2026-12-15T22:10:05.000Z] " + longCmd,
			"    at xY (/usr/local/lib/node_modules/@devcontainers/cli/dist/spec-node/devContainersSpecCLI.js:123:456)",
			"Node.js v24.1.0",
		}, "\n")

		err := wrapRunnerErr("devcontainer up", stderr, fmt.Errorf("exit status 1"))
		msg := err.Error()
		if !strings.Contains(msg, "E: Unable to locate package nonexistent-pkg") {
			t.Fatalf("expected underlying apt error in message, got: %q", msg)
		}
		if !strings.Contains(msg, "ERROR: failed to solve:") {
			t.Fatalf("expected buildx solve error in message, got: %q", msg)
		}
		if !strings.Contains(msg, "Error: Command failed: docker build") {
			t.Fatalf("expected command failed header in message, got: %q", msg)
		}
		if strings.Contains(msg, "devContainersSpecCLI.js") || strings.Contains(msg, "@devcontainers/cli 0.92.0") || strings.Contains(msg, "Node.js v24.1.0") {
			t.Fatalf("expected stack trace and banner noise to be stripped, got: %q", msg)
		}
		if strings.Contains(msg, "\n") {
			t.Fatalf("expected single-line sanitized message, got: %q", msg)
		}
		sanitized := sanitizeCLIErrorMessage("", stderr)
		if len(sanitized) > maxCLIErrorLen {
			t.Fatalf("expected sanitized length <= %d, got %d", maxCLIErrorLen, len(sanitized))
		}
	})

	t.Run("docker run failure preserves daemon error and redacts tokens", func(t *testing.T) {
		stderr := strings.Join([]string{
			"[2026-12-15T22:15:00.000Z] @devcontainers/cli 0.92.0. Node.js v24.1.0.",
			"docker: Error response from daemon: invalid mount config for type \"bind\": bind source path does not exist: /missing/path (token ghp_SecretToken1234567890).",
			"See 'docker run --help'.",
			"Error: Command failed: docker run --sig-proxy=false --mount type=bind,source=/missing/path,target=/ws image:latest",
			"    at run (/usr/local/lib/node_modules/@devcontainers/cli/dist/spec-node/devContainersSpecCLI.js:99:12)",
		}, "\n")

		msg := sanitizeCLIErrorMessage("", stderr)
		if !strings.Contains(msg, "invalid mount config for type \"bind\"") {
			t.Fatalf("expected docker run daemon error in message, got: %q", msg)
		}
		if strings.Contains(msg, "ghp_SecretToken1234567890") {
			t.Fatalf("expected token to be redacted, got: %q", msg)
		}
		if !strings.Contains(msg, "[REDACTED]") {
			t.Fatalf("expected [REDACTED] placeholder in message, got: %q", msg)
		}
	})
}

type mockContainerRow struct {
	id       string
	slot     string
	instance string
	project  string
	service  string
	role     string
}

type mockImageRow struct {
	repo   string
	tag    string
	digest string
	id     string
}

func formatMockContainerLines(args []string, rows []mockContainerRow) string {
	var format string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--format" {
			format = args[i+1]
			break
		}
	}
	var out []string
	for _, row := range rows {
		if format == "" || slices.Contains(args, "-aq") || slices.Contains(args, "-q") {
			out = append(out, row.id)
			continue
		}
		if strings.Contains(format, "json") {
			out = append(out, fmt.Sprintf(`{"ID":%q,"Labels":"agent-devcontainer.slot=%s,ado.instance=%s,com.docker.compose.project=%s,com.docker.compose.service=%s,agent-devcontainer.role=%s"}`,
				row.id, row.slot, row.instance, row.project, row.service, row.role))
			continue
		}
		line := format
		line = strings.ReplaceAll(line, "{{.ID}}", row.id)
		line = strings.ReplaceAll(line, `{{.Label "ado.instance"}}`, row.instance)
		line = strings.ReplaceAll(line, `{{.Label "com.docker.compose.project"}}`, row.project)
		line = strings.ReplaceAll(line, `{{.Label "com.docker.compose.service"}}`, row.service)
		line = strings.ReplaceAll(line, `{{.Label "agent-devcontainer.slot"}}`, row.slot)
		line = strings.ReplaceAll(line, `{{.Label "agent-devcontainer.role"}}`, row.role)
		out = append(out, line)
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

func formatMockImageLines(args []string, rows []mockImageRow) string {
	var format string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == "--format" {
			format = args[i+1]
			break
		}
	}
	var out []string
	for _, row := range rows {
		if format == "" {
			out = append(out, fmt.Sprintf("%s\t%s\t%s\t%s", row.repo, row.tag, row.digest, row.id))
			continue
		}
		if strings.Contains(format, "json") {
			out = append(out, fmt.Sprintf(`{"Repository":%q,"Tag":%q,"Digest":%q,"ID":%q}`,
				row.repo, row.tag, row.digest, row.id))
			continue
		}
		line := format
		line = strings.ReplaceAll(line, "{{.Repository}}", row.repo)
		line = strings.ReplaceAll(line, "{{.Tag}}", row.tag)
		line = strings.ReplaceAll(line, "{{.Digest}}", row.digest)
		line = strings.ReplaceAll(line, "{{.ID}}", row.id)
		out = append(out, line)
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

func isDockerImageList(args []string) bool {
	return (len(args) >= 2 && args[0] == "image" && args[1] == "ls") || (len(args) >= 1 && args[0] == "images")
}

func collectRMIs(calls []recordedCall) ([]string, []recordedCall) {
	var targets []string
	var raw []recordedCall
	for _, c := range calls {
		if len(c.args) >= 1 && c.args[0] == "rmi" {
			raw = append(raw, c)
			for _, a := range c.args[1:] {
				if !strings.HasPrefix(a, "-") {
					targets = append(targets, a)
				}
			}
		}
	}
	return targets, raw
}

func assertNoForceAndNoBareID(t *testing.T, rmiCalls []recordedCall, knownIDs []string) {
	t.Helper()
	idSet := make(map[string]struct{}, len(knownIDs))
	for _, id := range knownIDs {
		idSet[id] = struct{}{}
		idSet[strings.TrimPrefix(id, "sha256:")] = struct{}{}
	}
	for _, c := range rmiCalls {
		for _, a := range c.args[1:] {
			if a == "-f" || a == "--force" {
				t.Fatalf("docker rmi must NEVER use -f/--force, got args=%v", c.args)
			}
			if _, isID := idSet[a]; isID {
				t.Fatalf("docker rmi must NEVER be called with bare image ID %q, got args=%v", a, c.args)
			}
			if !strings.HasPrefix(a, "-") && !strings.Contains(a, ":") {
				t.Fatalf("docker rmi target must be <repo>:<tag>, got %q (args=%v)", a, c.args)
			}
		}
	}
}

func TestCleanupSlotUnifiedFourPhaseOrder(t *testing.T) {
	containers := []mockContainerRow{
		{id: "ctr-42-app", slot: "slot-42", instance: "inst-1"},
		{id: "ctr-42-gw", slot: "slot-42", instance: "inst-1", role: "gateway"},
	}
	images := []mockImageRow{
		{repo: "vsc-slot-42-0123456789ab", tag: "latest", digest: "<none>", id: "sha256:aaa111"},
		{repo: "golang", tag: "1.25", digest: "sha256:shared", id: "sha256:bbb222"},
	}
	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "ps -a"):
				return 0, formatMockContainerLines(args, containers), "", nil
			case isDockerImageList(args):
				return 0, formatMockImageLines(args, images), "", nil
			case strings.HasPrefix(joined, "volume ls -q"):
				return 0, "lbl-vol\n", "", nil
			case strings.HasPrefix(joined, "network ls -q"):
				return 0, "net-42\n", "", nil
			default:
				return 0, "", "", nil
			}
		},
	}

	r := New(Config{InstanceID: "inst-1", Runner: runner})
	if err := r.CleanupSlot(context.Background(), "slot-42", "", "ws-vol", []string{"data-vol-1"}, true); err != nil {
		t.Fatalf("CleanupSlot failed: %v", err)
	}

	runner.mu.Lock()
	calls := append([]recordedCall(nil), runner.calls...)
	runner.mu.Unlock()

	psIdx, rmIdx, imgLsIdx, rmiIdx, volLsIdx, volRmIdx, netLsIdx, netRmIdx := -1, -1, -1, -1, -1, -1, -1, -1
	for i, c := range calls {
		joined := strings.Join(c.args, " ")
		switch {
		case strings.HasPrefix(joined, "ps -a") && psIdx == -1:
			psIdx = i
		case strings.HasPrefix(joined, "rm -f") && rmIdx == -1:
			rmIdx = i
		case isDockerImageList(c.args) && imgLsIdx == -1:
			imgLsIdx = i
		case strings.HasPrefix(joined, "rmi ") && rmiIdx == -1:
			rmiIdx = i
		case strings.HasPrefix(joined, "volume ls") && volLsIdx == -1:
			volLsIdx = i
		case strings.HasPrefix(joined, "volume rm") && volRmIdx == -1:
			volRmIdx = i
		case strings.HasPrefix(joined, "network ls") && netLsIdx == -1:
			netLsIdx = i
		case strings.HasPrefix(joined, "network rm") && netRmIdx == -1:
			netRmIdx = i
		}
	}

	if psIdx < 0 || rmIdx < 0 || imgLsIdx < 0 || rmiIdx < 0 || volLsIdx < 0 || volRmIdx < 0 || netLsIdx < 0 || netRmIdx < 0 {
		t.Fatalf("missing expected cleanup phase(s): ps=%d rm=%d imgLs=%d rmi=%d volLs=%d volRm=%d netLs=%d netRm=%d calls=%+v",
			psIdx, rmIdx, imgLsIdx, rmiIdx, volLsIdx, volRmIdx, netLsIdx, netRmIdx, calls)
	}
	if !(psIdx < rmIdx && rmIdx < imgLsIdx && imgLsIdx < rmiIdx && rmiIdx < volLsIdx && volLsIdx < volRmIdx && volRmIdx < netLsIdx && netLsIdx < netRmIdx) {
		t.Fatalf("wrong teardown phase order: ps=%d rm=%d imgLs=%d rmi=%d volLs=%d volRm=%d netLs=%d netRm=%d",
			psIdx, rmIdx, imgLsIdx, rmiIdx, volLsIdx, volRmIdx, netLsIdx, netRmIdx)
	}

	targets, rmiCalls := collectRMIs(calls)
	assertNoForceAndNoBareID(t, rmiCalls, []string{"sha256:aaa111", "sha256:bbb222"})
	if !slices.Equal(targets, []string{"vsc-slot-42-0123456789ab:latest"}) {
		t.Fatalf("unexpected rmi targets: %v", targets)
	}
	volRmCmd := strings.Join(calls[volRmIdx].args, " ")
	for _, want := range []string{"ws-vol", "data-vol-1", "lbl-vol"} {
		if !strings.Contains(volRmCmd, want) {
			t.Fatalf("expected volume rm to include %q, got %q", want, volRmCmd)
		}
	}
}

func TestDownAndCleanupSlotContainersAndVolumesDelegateToCleanupSlot(t *testing.T) {
	containers := []mockContainerRow{
		{id: "ctr-del-1", slot: "slot-del", instance: "inst-d"},
	}
	images := []mockImageRow{
		{repo: "vsc-slot-del-abcdef012345", tag: "latest", digest: "<none>", id: "sha256:del111"},
	}

	newRunner := func() (*Runner, *mockRunner) {
		mr := &mockRunner{
			hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
				joined := strings.Join(args, " ")
				switch {
				case strings.HasPrefix(joined, "ps -a"):
					return 0, formatMockContainerLines(args, containers), "", nil
				case isDockerImageList(args):
					return 0, formatMockImageLines(args, images), "", nil
				case strings.HasPrefix(joined, "volume ls -q"):
					return 0, "lbl-del\n", "", nil
				case strings.HasPrefix(joined, "network ls -q"):
					return 0, "net-del\n", "", nil
				default:
					return 0, "", "", nil
				}
			},
		}
		return New(Config{InstanceID: "inst-d", Runner: mr}), mr
	}

	t.Run("Down with removeVolumes=true removes containers images volumes networks", func(t *testing.T) {
		r, mr := newRunner()
		if err := r.Down(context.Background(), "slot-del", "", true); err != nil {
			t.Fatalf("Down failed: %v", err)
		}
		mr.mu.Lock()
		calls := append([]recordedCall(nil), mr.calls...)
		mr.mu.Unlock()
		targets, rmiCalls := collectRMIs(calls)
		assertNoForceAndNoBareID(t, rmiCalls, []string{"sha256:del111"})
		if !slices.Equal(targets, []string{"vsc-slot-del-abcdef012345:latest"}) {
			t.Fatalf("expected Down to remove slot image, got %v", targets)
		}
		var sawVolRm, sawNetRm bool
		for _, c := range calls {
			j := strings.Join(c.args, " ")
			if strings.HasPrefix(j, "volume rm") {
				sawVolRm = true
			}
			if strings.HasPrefix(j, "network rm") {
				sawNetRm = true
			}
		}
		if !sawVolRm || !sawNetRm {
			t.Fatalf("expected Down(removeVolumes=true) to remove volumes and networks: vol=%v net=%v", sawVolRm, sawNetRm)
		}
	})

	t.Run("Down with removeVolumes=false removes images and networks but skips volumes", func(t *testing.T) {
		r, mr := newRunner()
		if err := r.Down(context.Background(), "slot-del", "", false); err != nil {
			t.Fatalf("Down(removeVolumes=false) failed: %v", err)
		}
		mr.mu.Lock()
		calls := append([]recordedCall(nil), mr.calls...)
		mr.mu.Unlock()
		targets, rmiCalls := collectRMIs(calls)
		assertNoForceAndNoBareID(t, rmiCalls, []string{"sha256:del111"})
		if !slices.Equal(targets, []string{"vsc-slot-del-abcdef012345:latest"}) {
			t.Fatalf("expected Down(removeVolumes=false) to remove slot image, got %v", targets)
		}
		var sawVol, sawNetRm bool
		for _, c := range calls {
			j := strings.Join(c.args, " ")
			if strings.HasPrefix(j, "volume ") {
				sawVol = true
			}
			if strings.HasPrefix(j, "network rm") {
				sawNetRm = true
			}
		}
		if sawVol || !sawNetRm {
			t.Fatalf("expected Down(removeVolumes=false) to skip volumes and remove networks: vol=%v net=%v", sawVol, sawNetRm)
		}
	})

	t.Run("CleanupSlotContainersAndVolumes removes images explicit volumes labeled volumes and networks", func(t *testing.T) {
		r, mr := newRunner()
		if err := r.CleanupSlotContainersAndVolumes(context.Background(), "slot-del", "ws-del", []string{"db-del"}); err != nil {
			t.Fatalf("CleanupSlotContainersAndVolumes failed: %v", err)
		}
		mr.mu.Lock()
		calls := append([]recordedCall(nil), mr.calls...)
		mr.mu.Unlock()
		targets, rmiCalls := collectRMIs(calls)
		assertNoForceAndNoBareID(t, rmiCalls, []string{"sha256:del111"})
		if !slices.Equal(targets, []string{"vsc-slot-del-abcdef012345:latest"}) {
			t.Fatalf("expected CleanupSlotContainersAndVolumes to remove slot image, got %v", targets)
		}
		var volRmCmd string
		var sawNetRm bool
		for _, c := range calls {
			j := strings.Join(c.args, " ")
			if strings.HasPrefix(j, "volume rm") {
				volRmCmd = j
			}
			if strings.HasPrefix(j, "network rm") {
				sawNetRm = true
			}
		}
		if !sawNetRm {
			t.Fatalf("expected network removal")
		}
		for _, want := range []string{"ws-del", "db-del", "lbl-del"} {
			if !strings.Contains(volRmCmd, want) {
				t.Fatalf("expected volume rm to include %q, got %q", want, volRmCmd)
			}
		}
	})
}

func TestRemoveSlotImagesStrictAllowlist(t *testing.T) {
	containers := []mockContainerRow{
		{id: "ctr-1", slot: "slot-1", instance: "inst-1", project: "proj-slot-1", service: "web"},
	}
	images := []mockImageRow{
		// Allowed: Pattern A (plain, -features, -uid, -features-uid, -uid-features)
		{repo: "vsc-slot-1-0123456789ab", tag: "latest", digest: "<none>", id: "sha256:a1"},
		{repo: "vsc-slot-1-0123456789abcdef-features", tag: "latest", digest: "<none>", id: "sha256:a2"},
		{repo: "vsc-slot-1-0123456789abcdef-uid", tag: "latest", digest: "<none>", id: "sha256:a3"},
		{repo: "vsc-slot-1-0123456789abcdef-features-uid", tag: "latest", digest: "<none>", id: "sha256:a4"},
		{repo: "vsc-slot-1-0123456789abcdef-uid-features", tag: "latest", digest: "<none>", id: "sha256:a5"},
		// Allowed: Pattern B
		{repo: "0-slot-1-app", tag: "latest", digest: "<none>", id: "sha256:b1"},
		{repo: "0-slot-1-worker", tag: "dev", digest: "<none>", id: "sha256:b2"},
		// Allowed: Pattern C from Step 0 Compose labels
		{repo: "proj-slot-1-web", tag: "latest", digest: "<none>", id: "sha256:c1"},

		// Rejected: repo containing '/'
		{repo: "ghcr.io/org/vsc-slot-1-0123456789abcdef", tag: "latest", digest: "<none>", id: "sha256:r1"},
		{repo: "docker.io/library/golang", tag: "1.25", digest: "<none>", id: "sha256:r2"},
		// Rejected: <none> repo or tag separately
		{repo: "<none>", tag: "latest", digest: "<none>", id: "sha256:r3"},
		{repo: "vsc-slot-1-0123456789abcdef", tag: "<none>", digest: "<none>", id: "sha256:r4"},
		// Rejected: non-<none> digest (shared/pulled base image)
		{repo: "vsc-slot-1-0123456789abcdef", tag: "pinned", digest: "sha256:deadbeef", id: "sha256:r5"},
		// Rejected: Pattern A hex shorter than 12 chars
		{repo: "vsc-slot-1-0123456789a", tag: "latest", digest: "<none>", id: "sha256:r6"},
		// Rejected: Pattern A unknown suffix
		{repo: "vsc-slot-1-0123456789abcdef-other", tag: "latest", digest: "<none>", id: "sha256:r7"},
		// Rejected: prefix collisions with slot-10
		{repo: "vsc-slot-10-0123456789abcdef", tag: "latest", digest: "<none>", id: "sha256:r8"},
		{repo: "0-slot-10-app", tag: "latest", digest: "<none>", id: "sha256:r9"},
		// Rejected: upstream shared base images
		{repo: "golang", tag: "1.25", digest: "<none>", id: "sha256:r10"},
		{repo: "postgres", tag: "16", digest: "<none>", id: "sha256:r11"},
		{repo: "alpine", tag: "3.20", digest: "<none>", id: "sha256:r12"},
	}

	var allIDs []string
	for _, img := range images {
		allIDs = append(allIDs, img.id)
	}

	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "ps -a"):
				return 0, formatMockContainerLines(args, containers), "", nil
			case isDockerImageList(args):
				return 0, formatMockImageLines(args, images), "", nil
			default:
				return 0, "", "", nil
			}
		},
	}

	r := New(Config{InstanceID: "inst-1", Runner: runner})
	if err := r.RemoveSlotImages(context.Background(), "slot-1"); err != nil {
		t.Fatalf("RemoveSlotImages failed: %v", err)
	}

	runner.mu.Lock()
	calls := append([]recordedCall(nil), runner.calls...)
	runner.mu.Unlock()

	targets, rmiCalls := collectRMIs(calls)
	assertNoForceAndNoBareID(t, rmiCalls, allIDs)

	want := []string{
		"0-slot-1-app:latest",
		"0-slot-1-worker:dev",
		"proj-slot-1-web:latest",
		"vsc-slot-1-0123456789ab:latest",
		"vsc-slot-1-0123456789abcdef-features-uid:latest",
		"vsc-slot-1-0123456789abcdef-features:latest",
		"vsc-slot-1-0123456789abcdef-uid-features:latest",
		"vsc-slot-1-0123456789abcdef-uid:latest",
	}
	slices.Sort(targets)
	slices.Sort(want)
	if !slices.Equal(targets, want) {
		t.Fatalf("allowlist mismatch:\ngot:  %v\nwant: %v", targets, want)
	}
}

func TestRemoveSlotImagesCustomNonSlotID(t *testing.T) {
	images := []mockImageRow{
		{repo: "vsc-my-custom-id-abcdef012345-features-uid", tag: "latest", digest: "<none>", id: "sha256:c1"},
		{repo: "0-my-custom-id-api", tag: "latest", digest: "<none>", id: "sha256:c2"},
		{repo: "vsc-other-id-abcdef012345", tag: "latest", digest: "<none>", id: "sha256:c3"},
		{repo: "golang", tag: "1.25", digest: "<none>", id: "sha256:c4"},
	}

	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			if isDockerImageList(args) {
				return 0, formatMockImageLines(args, images), "", nil
			}
			return 0, "", "", nil
		},
	}

	r := New(Config{InstanceID: "inst-1", Runner: runner})
	if err := r.RemoveSlotImages(context.Background(), "my-custom-id"); err != nil {
		t.Fatalf("RemoveSlotImages failed: %v", err)
	}

	runner.mu.Lock()
	calls := append([]recordedCall(nil), runner.calls...)
	runner.mu.Unlock()

	targets, rmiCalls := collectRMIs(calls)
	assertNoForceAndNoBareID(t, rmiCalls, []string{"sha256:c1", "sha256:c2", "sha256:c3", "sha256:c4"})
	slices.Sort(targets)
	want := []string{
		"0-my-custom-id-api:latest",
		"vsc-my-custom-id-abcdef012345-features-uid:latest",
	}
	if !slices.Equal(targets, want) {
		t.Fatalf("custom slot ID mismatch:\ngot:  %v\nwant: %v", targets, want)
	}
}

func TestCleanupSlotPatternCFromComposeFileWithBuildOnly(t *testing.T) {
	dir := t.TempDir()
	composeYAML := strings.Join([]string{
		"name: myproj-slot-comp",
		"services:",
		"  app:",
		"    build: .",
		"  db:",
		"    image: postgres:16",
		"",
	}, "\n")
	overrideYAML := strings.Join([]string{
		"services:",
		"  override_svc:",
		"    build: .",
		"",
	}, "\n")
	configJSON := `{
  "name": "comp-slot",
  "dockerComposeFile": ["docker-compose.yml", "docker-compose.engine-override.yml"],
  "service": "app"
}`
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(composeYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.engine-override.yml"), []byte(overrideYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "devcontainer.json")
	if err := os.WriteFile(configPath, []byte(configJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	images := []mockImageRow{
		{repo: "myproj-slot-comp-app", tag: "latest", digest: "<none>", id: "sha256:p1"},
		{repo: "myproj-slot-comp-override_svc", tag: "latest", digest: "<none>", id: "sha256:p2"},
		{repo: "postgres", tag: "16", digest: "<none>", id: "sha256:p3"},
	}

	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			if isDockerImageList(args) {
				return 0, formatMockImageLines(args, images), "", nil
			}
			return 0, "", "", nil
		},
	}

	r := New(Config{InstanceID: "inst-1", Runner: runner})
	if err := r.CleanupSlot(context.Background(), "slot-comp", configPath, "", nil, false); err != nil {
		t.Fatalf("CleanupSlot failed: %v", err)
	}

	runner.mu.Lock()
	calls := append([]recordedCall(nil), runner.calls...)
	runner.mu.Unlock()

	targets, rmiCalls := collectRMIs(calls)
	assertNoForceAndNoBareID(t, rmiCalls, []string{"sha256:p1", "sha256:p2", "sha256:p3"})
	if !slices.Equal(targets, []string{"myproj-slot-comp-app:latest"}) {
		t.Fatalf("expected only build: service from non-override compose file to be removed, got %v", targets)
	}
}

func TestCleanupSlotMultiInstanceScoping(t *testing.T) {
	containers := []mockContainerRow{
		{id: "ctr-own", slot: "slot-shared", instance: "inst-a"},
		{id: "ctr-foreign", slot: "slot-shared", instance: "inst-b"},
	}
	images := []mockImageRow{
		{repo: "vsc-slot-shared-0123456789abcdef", tag: "latest", digest: "<none>", id: "sha256:s1"},
	}

	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "ps -a"):
				return 0, formatMockContainerLines(args, containers), "", nil
			case isDockerImageList(args):
				return 0, formatMockImageLines(args, images), "", nil
			default:
				return 0, "", "", nil
			}
		},
	}

	r := New(Config{InstanceID: "inst-a", Runner: runner})
	if err := r.CleanupSlot(context.Background(), "slot-shared", "", "", nil, false); err != nil {
		t.Fatalf("CleanupSlot failed: %v", err)
	}

	runner.mu.Lock()
	calls := append([]recordedCall(nil), runner.calls...)
	runner.mu.Unlock()

	var sawRmOwn, sawRmForeign bool
	for _, c := range calls {
		if len(c.args) >= 2 && c.args[0] == "rm" {
			if slices.Contains(c.args, "ctr-own") {
				sawRmOwn = true
			}
			if slices.Contains(c.args, "ctr-foreign") {
				sawRmForeign = true
			}
		}
	}
	if !sawRmOwn || sawRmForeign {
		t.Fatalf("expected only owned container removed: own=%v foreign=%v", sawRmOwn, sawRmForeign)
	}

	targets, _ := collectRMIs(calls)
	if len(targets) != 0 {
		t.Fatalf("name-based image removal must be skipped when Step 0 saw a foreign container, got rmi targets: %v", targets)
	}
}

func TestCleanupSlotRemoveVolumesFalseSkipsVolumes(t *testing.T) {
	containers := []mockContainerRow{
		{id: "ctr-nv", slot: "slot-nv", instance: "inst-1"},
	}
	images := []mockImageRow{
		{repo: "vsc-slot-nv-0123456789abcdef", tag: "latest", digest: "<none>", id: "sha256:nv1"},
	}
	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "ps -a"):
				return 0, formatMockContainerLines(args, containers), "", nil
			case isDockerImageList(args):
				return 0, formatMockImageLines(args, images), "", nil
			case strings.HasPrefix(joined, "network ls -q"):
				return 0, "net-nv\n", "", nil
			default:
				return 0, "", "", nil
			}
		},
	}

	r := New(Config{InstanceID: "inst-1", Runner: runner})
	if err := r.CleanupSlot(context.Background(), "slot-nv", "", "ws-vol", []string{"data-vol"}, false); err != nil {
		t.Fatalf("CleanupSlot(removeVolumes=false) failed: %v", err)
	}

	runner.mu.Lock()
	calls := append([]recordedCall(nil), runner.calls...)
	runner.mu.Unlock()

	targets, rmiCalls := collectRMIs(calls)
	assertNoForceAndNoBareID(t, rmiCalls, []string{"sha256:nv1"})
	if !slices.Equal(targets, []string{"vsc-slot-nv-0123456789abcdef:latest"}) {
		t.Fatalf("expected image removed even when removeVolumes=false, got %v", targets)
	}

	var sawVolumeCmd, sawNetworkRm bool
	for _, c := range calls {
		j := strings.Join(c.args, " ")
		if strings.HasPrefix(j, "volume ") {
			sawVolumeCmd = true
		}
		if strings.HasPrefix(j, "network rm") {
			sawNetworkRm = true
		}
	}
	if sawVolumeCmd {
		t.Fatalf("expected no volume commands when removeVolumes=false, calls=%+v", calls)
	}
	if !sawNetworkRm {
		t.Fatalf("expected network removal when removeVolumes=false, calls=%+v", calls)
	}
}

func TestRemoveSlotImagesIdempotentAndSoftSkipOnInUse(t *testing.T) {
	images := []mockImageRow{
		{repo: "vsc-slot-err-0123456789abcdef", tag: "latest", digest: "<none>", id: "sha256:e1"},
	}

	t.Run("no such image returns nil", func(t *testing.T) {
		runner := &mockRunner{
			hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
				if isDockerImageList(args) {
					return 0, formatMockImageLines(args, images), "", nil
				}
				if len(args) > 0 && args[0] == "rmi" {
					return 1, "", "Error response from daemon: No such image: vsc-slot-err-0123456789abcdef:latest", fmt.Errorf("exit status 1")
				}
				return 0, "", "", nil
			},
		}
		r := New(Config{InstanceID: "inst-1", Runner: runner})
		if err := r.RemoveSlotImages(context.Background(), "slot-err"); err != nil {
			t.Fatalf("expected nil on no such image, got %v", err)
		}
	})

	t.Run("image in use is soft skip and does not block volume or network cleanup", func(t *testing.T) {
		runner := &mockRunner{
			hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
				joined := strings.Join(args, " ")
				switch {
				case isDockerImageList(args):
					return 0, formatMockImageLines(args, images), "", nil
				case len(args) > 0 && args[0] == "rmi":
					return 1, "", "Error response from daemon: conflict: unable to remove repository reference \"vsc-slot-err-0123456789abcdef:latest\" (must force) - image is being used by running container abcdef", fmt.Errorf("exit status 1")
				case strings.HasPrefix(joined, "volume ls -q"):
					return 0, "vol-err\n", "", nil
				case strings.HasPrefix(joined, "network ls -q"):
					return 0, "net-err\n", "", nil
				default:
					return 0, "", "", nil
				}
			},
		}
		r := New(Config{InstanceID: "inst-1", Runner: runner})
		if err := r.CleanupSlot(context.Background(), "slot-err", "", "", nil, true); err != nil {
			t.Fatalf("expected image in-use soft skip to return nil, got %v", err)
		}
		runner.mu.Lock()
		calls := append([]recordedCall(nil), runner.calls...)
		runner.mu.Unlock()
		var sawVolRm, sawNetRm bool
		for _, c := range calls {
			j := strings.Join(c.args, " ")
			if strings.HasPrefix(j, "volume rm") {
				sawVolRm = true
			}
			if strings.HasPrefix(j, "network rm") {
				sawNetRm = true
			}
		}
		if !sawVolRm || !sawNetRm {
			t.Fatalf("image in-use must not block volume/network cleanup: vol=%v net=%v", sawVolRm, sawNetRm)
		}
	})
}

func TestCleanupSlotVolumeAndNetworkErrorsAndPerVolumeFallback(t *testing.T) {
	t.Run("volume ls error is propagated", func(t *testing.T) {
		runner := &mockRunner{
			hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
				if strings.HasPrefix(strings.Join(args, " "), "volume ls") {
					return 1, "", "Cannot connect to the Docker daemon", fmt.Errorf("exit status 1")
				}
				return 0, "", "", nil
			},
		}
		r := New(Config{InstanceID: "inst-1", Runner: runner})
		err := r.CleanupSlot(context.Background(), "slot-vfail", "", "", nil, true)
		if err == nil {
			t.Fatal("expected volume ls error to be propagated, got nil")
		}
	})

	t.Run("network ls error is propagated", func(t *testing.T) {
		runner := &mockRunner{
			hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
				if strings.HasPrefix(strings.Join(args, " "), "network ls") {
					return 1, "", "Cannot connect to the Docker daemon", fmt.Errorf("exit status 1")
				}
				return 0, "", "", nil
			},
		}
		r := New(Config{InstanceID: "inst-1", Runner: runner})
		err := r.CleanupSlot(context.Background(), "slot-nfail", "", "", nil, false)
		if err == nil {
			t.Fatal("expected network ls error to be propagated, got nil")
		}
	})

	t.Run("batch volume rm failure falls back to per-volume rm", func(t *testing.T) {
		var volRmCalls [][]string
		runner := &mockRunner{
			hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
				joined := strings.Join(args, " ")
				if strings.HasPrefix(joined, "volume ls -q") {
					return 0, "vol-a\nvol-b\nvol-c\n", "", nil
				}
				if strings.HasPrefix(joined, "volume rm") {
					volRmCalls = append(volRmCalls, append([]string(nil), args...))
					if len(args) > 4 {
						return 1, "", "Error response from daemon: remove vol-b: volume is in use", fmt.Errorf("exit status 1")
					}
					if slices.Contains(args, "vol-b") {
						return 1, "", "Error response from daemon: no such volume", fmt.Errorf("exit status 1")
					}
					return 0, "", "", nil
				}
				return 0, "", "", nil
			},
		}
		r := New(Config{InstanceID: "inst-1", Runner: runner})
		if err := r.CleanupSlot(context.Background(), "slot-fb", "", "", nil, true); err != nil {
			t.Fatalf("expected per-volume fallback to succeed when failing volume is not found on retry, got %v", err)
		}
		if len(volRmCalls) < 4 {
			t.Fatalf("expected batch rm plus per-volume fallback calls for vol-a, vol-b, vol-c, got %v", volRmCalls)
		}
		var retried []string
		for _, call := range volRmCalls[1:] {
			retried = append(retried, call[len(call)-1])
		}
		for _, want := range []string{"vol-a", "vol-b", "vol-c"} {
			if !slices.Contains(retried, want) {
				t.Fatalf("expected per-volume fallback rm for %q, got calls=%v", want, volRmCalls)
			}
		}
	})
}

func TestCleanupSlotInspectErrorSkipsImageRemoval(t *testing.T) {
	images := []mockImageRow{
		{repo: "vsc-slot-insp-0123456789abcdef", tag: "latest", digest: "<none>", id: "sha256:i1"},
	}
	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "ps -a"):
				return 1, "", "Error response from daemon: Cannot connect to the Docker daemon", fmt.Errorf("exit status 1")
			case isDockerImageList(args):
				return 0, formatMockImageLines(args, images), "", nil
			default:
				return 0, "", "", nil
			}
		},
	}

	r := New(Config{InstanceID: "inst-1", Runner: runner})
	err := r.CleanupSlot(context.Background(), "slot-insp", "", "", nil, false)
	if err == nil {
		t.Fatal("expected CleanupSlot to return error when Step 0 docker ps -a fails, got nil")
	}

	runner.mu.Lock()
	calls := append([]recordedCall(nil), runner.calls...)
	runner.mu.Unlock()
	targets, rmiCalls := collectRMIs(calls)
	if len(rmiCalls) != 0 || len(targets) != 0 {
		t.Fatalf("expected zero docker rmi calls when Step 0 inspect fails, got rmiCalls=%v targets=%v", rmiCalls, targets)
	}
}

func TestCleanupSlotMixedBatchVolumeRmFallback(t *testing.T) {
	var volRmCalls [][]string
	runner := &mockRunner{
		hook: func(cwd string, env map[string]string, name string, args []string) (int, string, string, error) {
			joined := strings.Join(args, " ")
			if strings.HasPrefix(joined, "volume ls -q") {
				return 0, "vol-a\nvol-b\n", "", nil
			}
			if strings.HasPrefix(joined, "volume rm") {
				volRmCalls = append(volRmCalls, append([]string(nil), args...))
				if len(args) > 4 {
					return 1, "", "no such volume\nremove vol-b: volume is in use", fmt.Errorf("exit status 1")
				}
				if slices.Contains(args, "vol-a") {
					return 1, "", "Error response from daemon: no such volume", fmt.Errorf("exit status 1")
				}
				if slices.Contains(args, "vol-b") {
					return 1, "", "Error response from daemon: remove vol-b: volume is in use", fmt.Errorf("exit status 1")
				}
				return 0, "", "", nil
			}
			return 0, "", "", nil
		},
	}

	r := New(Config{InstanceID: "inst-1", Runner: runner})
	err := r.CleanupSlot(context.Background(), "slot-mixed", "", "", nil, true)
	if err == nil {
		t.Fatal("expected CleanupSlot to return error for vol-b in use, got nil")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "vol-b") || !strings.Contains(strings.ToLower(err.Error()), "in use") {
		t.Fatalf("expected error to mention vol-b volume in use, got %v", err)
	}
	if len(volRmCalls) < 3 {
		t.Fatalf("expected batch rm plus per-volume fallback for vol-a and vol-b, got calls=%v", volRmCalls)
	}
	var retried []string
	for _, call := range volRmCalls[1:] {
		retried = append(retried, call[len(call)-1])
	}
	for _, want := range []string{"vol-a", "vol-b"} {
		if !slices.Contains(retried, want) {
			t.Fatalf("expected per-volume fallback rm for %q, got calls=%v", want, volRmCalls)
		}
	}
}