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
		if len(c.args)!=0 && c.args[0] == "up" {
			upArgs = c.args
		}
		if len(c.args)!=0 && c.args[0] == "exec" {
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
