package acceptance

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const fakeDockerShimScript = `#!/usr/bin/env bash
set -euo pipefail

printf '%s\n' "$*" >> "${FAKE_DOCKER_LOG}"

cmd="${1:-}"
shift || true

case "${cmd}" in
  compose)
    while [[ $# -gt 0 ]]; do
      case "$1" in
        -f|--file|-p|--project-name)
          shift 2
          ;;
        -*)
          shift
          ;;
        *)
          break
          ;;
      esac
    done
    sub="${1:-}"
    shift || true
    case "${sub}" in
      pull|build|restart|up|down)
        exit 0
        ;;
      config)
        if [[ " $* " == *" --images "* ]]; then
          printf '%s\n' "${FAKE_IMAGE_REF:-ghcr.io/hanzhad/agent-devcontainers-orchestrator:latest}"
        else
          printf 'image: %s\n' "${FAKE_IMAGE_REF:-ghcr.io/hanzhad/agent-devcontainers-orchestrator:latest}"
        fi
        exit 0
        ;;
      images)
        printf '%s\n' "${FAKE_TARGET_IMAGE_ID:-sha256:target}"
        exit 0
        ;;
      ps)
        printf '%s\n' "${FAKE_CONTAINER_ID:-fake-container-id}"
        exit 0
        ;;
      *)
        exit 0
        ;;
    esac
    ;;
  image)
    sub="${1:-}"
    shift || true
    if [[ "${sub}" == "inspect" ]]; then
      printf '%s\n' "${FAKE_TARGET_IMAGE_ID:-sha256:target}"
      exit 0
    fi
    exit 0
    ;;
  inspect)
    all_args=" $* "
    if [[ "${all_args}" == *"{{.Config.Image}}"* ]]; then
      printf '%s\n' "${FAKE_IMAGE_REF:-ghcr.io/hanzhad/agent-devcontainers-orchestrator:latest}"
      exit 0
    fi
    if [[ "${all_args}" == *"{{.State.Running}}"* ]]; then
      printf 'true\n'
      exit 0
    fi
    if [[ "${all_args}" == *"{{.State.Status}}"* ]]; then
      printf 'running\n'
      exit 0
    fi
    if [[ "${all_args}" == *"{{.Image}}"* ]]; then
      printf '%s\n' "${FAKE_RUNNING_IMAGE_ID:-sha256:running}"
      exit 0
    fi
    if [[ "${all_args}" == *"{{.Id}}"* ]]; then
      printf '%s\n' "${FAKE_TARGET_IMAGE_ID:-sha256:target}"
      exit 0
    fi
    last_arg=""
    if [[ $# -gt 0 ]]; then
      last_arg="${!#}"
    fi
    if [[ "${last_arg}" == "${FAKE_CONTAINER_NAME:-test-ado-container}" || "${last_arg}" == "${FAKE_CONTAINER_ID:-fake-container-id}" ]]; then
      printf '%s\n' "${FAKE_RUNNING_IMAGE_ID:-sha256:running}"
    else
      printf '%s\n' "${FAKE_TARGET_IMAGE_ID:-sha256:target}"
    fi
    exit 0
    ;;
  exec)
    all_args=" $* "
    if [[ "${all_args}" == *" quiesce "* ]]; then
      if [[ "${all_args}" == *" --off "* ]]; then
        printf '{"enabled":false}\n'
        exit 0
      fi
      code="${FAKE_QUIESCE_EXIT_CODE:-0}"
      if [[ "${code}" != "0" ]]; then
        printf 'quiesce failed (simulated)\n' >&2
        exit "${code}"
      fi
      printf '{"enabled":true}\n'
      exit 0
    fi
    if [[ "${all_args}" == *" status "* || "${all_args}" == *" doctor "* ]]; then
      fail_target="${FAKE_READY_FAIL_COUNT:-0}"
      count=0
      if [[ -f "${FAKE_READY_COUNT_FILE}" ]]; then
        count="$(cat "${FAKE_READY_COUNT_FILE}")"
      fi
      count=$((count + 1))
      printf '%s' "${count}" > "${FAKE_READY_COUNT_FILE}"
      if [[ "${count}" -le "${fail_target}" ]]; then
        printf 'daemon not ready yet (attempt %s)\n' "${count}" >&2
        exit 1
      fi
      printf '{"ok":true}\n'
      exit 0
    fi
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`

type fakeDockerOptions struct {
	runningImageID string
	targetImageID  string
	quiesceExit    int
	readyFailCount int
	containerName  string
}

type deployScriptResult struct {
	exitCode    int
	stdout      string
	stderr      string
	dockerCalls []string
	composeFile string
	container   string
}

func runDeployScript(t *testing.T, opts fakeDockerOptions, args ...string) deployScriptResult {
	t.Helper()

	root := repoRootDir(t)
	scriptPath := filepath.Join(root, "deploy", "devcontainer-orchestrator.sh")
	composeFile := filepath.Join(root, "deploy", "docker-compose.yml")

	container := opts.containerName
	if container == "" {
		container = "test-ado-container"
	}
	runningID := opts.runningImageID
	if runningID == "" {
		runningID = "sha256:old111111111111111111111111111111111111111111111111111111111111111"
	}
	targetID := opts.targetImageID
	if targetID == "" {
		targetID = "sha256:new222222222222222222222222222222222222222222222222222222222222222"
	}

	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir fake bin dir: %v", err)
	}
	dockerPath := filepath.Join(binDir, "docker")
	if err := os.WriteFile(dockerPath, []byte(fakeDockerShimScript), 0o755); err != nil {
		t.Fatalf("write fake docker shim: %v", err)
	}
	logPath := filepath.Join(tmpDir, "docker.log")
	readyCountPath := filepath.Join(tmpDir, "ready.count")

	cmdArgs := append([]string{scriptPath}, args...)
	cmd := exec.Command("bash", cmdArgs...)
	cmd.Dir = root
	// Non-TTY stdin/stdout/stderr
	cmd.Stdin = strings.NewReader("")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	cmd.Env = append(os.Environ(),
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"DEVCONTAINER_ORCHESTRATOR_COMPOSE_FILE="+composeFile,
		"DEVCONTAINER_ORCHESTRATOR_CONTAINER="+container,
		"FAKE_DOCKER_LOG="+logPath,
		"FAKE_READY_COUNT_FILE="+readyCountPath,
		"FAKE_CONTAINER_NAME="+container,
		"FAKE_RUNNING_IMAGE_ID="+runningID,
		"FAKE_TARGET_IMAGE_ID="+targetID,
		"FAKE_QUIESCE_EXIT_CODE="+strconv.Itoa(opts.quiesceExit),
		"FAKE_READY_FAIL_COUNT="+strconv.Itoa(opts.readyFailCount),
	)

	exitCode := 0
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("run deploy script %v: %v", args, err)
		}
	}

	var calls []string
	if raw, err := os.ReadFile(logPath); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.TrimSpace(line) != "" {
				calls = append(calls, line)
			}
		}
	}

	return deployScriptResult{
		exitCode:    exitCode,
		stdout:      stdout.String(),
		stderr:      stderr.String(),
		dockerCalls: calls,
		composeFile: composeFile,
		container:   container,
	}
}

func findCallIndex(calls []string, pred func(string) bool) int {
	for i, c := range calls {
		if pred(c) {
			return i
		}
	}
	return -1
}

func countCalls(calls []string, pred func(string) bool) int {
	n := 0
	for _, c := range calls {
		if pred(c) {
			n++
		}
	}
	return n
}

func isExecNoTTY(call, container string) bool {
	return strings.HasPrefix(call, "exec -i "+container+" devcontainer-orchestrator ")
}

func isQuiesceWaitCall(call, container, mode string) bool {
	if !isExecNoTTY(call, container) {
		return false
	}
	return strings.Contains(call, " quiesce ") &&
		strings.Contains(call, "--mode "+mode) &&
		strings.Contains(call, "--wait") &&
		!strings.Contains(call, "--off")
}

func isQuiesceOffCall(call, container string) bool {
	if !isExecNoTTY(call, container) {
		return false
	}
	return strings.Contains(call, " quiesce ") && strings.Contains(call, "--off")
}

func isReadinessPollCall(call, container string) bool {
	if !isExecNoTTY(call, container) {
		return false
	}
	return strings.Contains(call, " status") || strings.Contains(call, " doctor")
}

func isComposeSubcommand(call, composeFile, subcmd string) bool {
	prefix := "compose -f " + composeFile + " " + subcmd
	return call == prefix || strings.HasPrefix(call, prefix+" ")
}

func TestDeployScript_RestartGraceful(t *testing.T) {
	res := runDeployScript(t, fakeDockerOptions{
		readyFailCount: 1,
	}, "restart", "--mode", "rpc", "--timeout", "15")

	if res.exitCode != 0 {
		t.Fatalf("expected exit 0, got %d\nstdout:\n%s\nstderr:\n%s\ncalls:\n%s",
			res.exitCode, res.stdout, res.stderr, strings.Join(res.dockerCalls, "\n"))
	}

	for _, c := range res.dockerCalls {
		if strings.HasPrefix(c, "exec -it ") {
			t.Fatalf("non-TTY invocation must not use docker exec -it: %q", c)
		}
	}

	quiesceIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isQuiesceWaitCall(c, res.container, "rpc") &&
			(strings.Contains(c, "--timeout 15s") || strings.Contains(c, "--timeout 15"))
	})
	if quiesceIdx < 0 {
		t.Fatalf("expected quiesce --mode rpc --wait --timeout 15(s), got calls:\n%s",
			strings.Join(res.dockerCalls, "\n"))
	}

	restartIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isComposeSubcommand(c, res.composeFile, "restart")
	})
	if restartIdx < 0 {
		t.Fatalf("expected docker compose -f <compose> restart, got calls:\n%s",
			strings.Join(res.dockerCalls, "\n"))
	}
	if restartIdx <= quiesceIdx {
		t.Fatalf("expected compose restart after quiesce (quiesce=%d, restart=%d):\n%s",
			quiesceIdx, restartIdx, strings.Join(res.dockerCalls, "\n"))
	}

	readyIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isReadinessPollCall(c, res.container)
	})
	if readyIdx < 0 {
		t.Fatalf("expected readiness poll (status --json or doctor), got calls:\n%s",
			strings.Join(res.dockerCalls, "\n"))
	}
	if readyIdx <= restartIdx {
		t.Fatalf("expected readiness poll after compose restart (restart=%d, ready=%d):\n%s",
			restartIdx, readyIdx, strings.Join(res.dockerCalls, "\n"))
	}
	readyCount := countCalls(res.dockerCalls, func(c string) bool {
		return isReadinessPollCall(c, res.container)
	})
	if readyCount < 2 {
		t.Fatalf("expected at least 2 readiness poll attempts when first fails, got %d:\n%s",
			readyCount, strings.Join(res.dockerCalls, "\n"))
	}

	if offIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isQuiesceOffCall(c, res.container)
	}); offIdx >= 0 {
		t.Fatalf("did not expect quiesce --off on successful restart, got calls:\n%s",
			strings.Join(res.dockerCalls, "\n"))
	}
}

func TestDeployScript_UpdateWhenImageChanged(t *testing.T) {
	res := runDeployScript(t, fakeDockerOptions{
		runningImageID: "sha256:old111111111111111111111111111111111111111111111111111111111111111",
		targetImageID:  "sha256:new222222222222222222222222222222222222222222222222222222222222222",
	}, "update", "--mode", "rpc", "--timeout", "15")

	if res.exitCode != 0 {
		t.Fatalf("expected exit 0, got %d\nstdout:\n%s\nstderr:\n%s\ncalls:\n%s",
			res.exitCode, res.stdout, res.stderr, strings.Join(res.dockerCalls, "\n"))
	}

	pullIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isComposeSubcommand(c, res.composeFile, "pull")
	})
	if pullIdx < 0 {
		t.Fatalf("expected docker compose -f <compose> pull, got calls:\n%s",
			strings.Join(res.dockerCalls, "\n"))
	}

	quiesceIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isQuiesceWaitCall(c, res.container, "rpc") &&
			(strings.Contains(c, "--timeout 15s") || strings.Contains(c, "--timeout 15"))
	})
	if quiesceIdx < 0 {
		t.Fatalf("expected quiesce --mode rpc --wait --timeout 15(s), got calls:\n%s",
			strings.Join(res.dockerCalls, "\n"))
	}
	if pullIdx >= quiesceIdx {
		t.Fatalf("expected pull BEFORE quiesce (pull=%d, quiesce=%d):\n%s",
			pullIdx, quiesceIdx, strings.Join(res.dockerCalls, "\n"))
	}

	upIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isComposeSubcommand(c, res.composeFile, "up -d")
	})
	if upIdx < 0 {
		t.Fatalf("expected docker compose -f <compose> up -d, got calls:\n%s",
			strings.Join(res.dockerCalls, "\n"))
	}
	if upIdx <= quiesceIdx {
		t.Fatalf("expected compose up -d after quiesce (quiesce=%d, up=%d):\n%s",
			quiesceIdx, upIdx, strings.Join(res.dockerCalls, "\n"))
	}

	readyIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isReadinessPollCall(c, res.container)
	})
	if readyIdx < 0 || readyIdx <= upIdx {
		t.Fatalf("expected readiness poll after compose up -d (up=%d, ready=%d):\n%s",
			upIdx, readyIdx, strings.Join(res.dockerCalls, "\n"))
	}
}

func TestDeployScript_UpdateUnchangedNoOpAndForce(t *testing.T) {
	const sameDigest = "sha256:same999999999999999999999999999999999999999999999999999999999999"

	t.Run("skips_swap_when_image_unchanged", func(t *testing.T) {
		res := runDeployScript(t, fakeDockerOptions{
			runningImageID: sameDigest,
			targetImageID:  sameDigest,
		}, "update")

		if res.exitCode != 0 {
			t.Fatalf("expected exit 0, got %d\nstdout:\n%s\nstderr:\n%s\ncalls:\n%s",
				res.exitCode, res.stdout, res.stderr, strings.Join(res.dockerCalls, "\n"))
		}

		if pullIdx := findCallIndex(res.dockerCalls, func(c string) bool {
			return isComposeSubcommand(c, res.composeFile, "pull")
		}); pullIdx < 0 {
			t.Fatalf("expected docker compose -f <compose> pull, got calls:\n%s",
				strings.Join(res.dockerCalls, "\n"))
		}

		if qIdx := findCallIndex(res.dockerCalls, func(c string) bool {
			return strings.Contains(c, " quiesce ")
		}); qIdx >= 0 {
			t.Fatalf("expected no quiesce when image ID is unchanged, got calls:\n%s",
				strings.Join(res.dockerCalls, "\n"))
		}

		if upIdx := findCallIndex(res.dockerCalls, func(c string) bool {
			return isComposeSubcommand(c, res.composeFile, "up -d")
		}); upIdx >= 0 {
			t.Fatalf("expected no compose up -d when image ID is unchanged, got calls:\n%s",
				strings.Join(res.dockerCalls, "\n"))
		}
	})

	t.Run("force_runs_pipeline_when_image_unchanged", func(t *testing.T) {
		res := runDeployScript(t, fakeDockerOptions{
			runningImageID: sameDigest,
			targetImageID:  sameDigest,
		}, "update", "--force")

		if res.exitCode != 0 {
			t.Fatalf("expected exit 0, got %d\nstdout:\n%s\nstderr:\n%s\ncalls:\n%s",
				res.exitCode, res.stdout, res.stderr, strings.Join(res.dockerCalls, "\n"))
		}

		pullIdx := findCallIndex(res.dockerCalls, func(c string) bool {
			return isComposeSubcommand(c, res.composeFile, "pull")
		})
		quiesceIdx := findCallIndex(res.dockerCalls, func(c string) bool {
			return isExecNoTTY(c, res.container) && strings.Contains(c, " quiesce ") && strings.Contains(c, "--wait")
		})
		upIdx := findCallIndex(res.dockerCalls, func(c string) bool {
			return isComposeSubcommand(c, res.composeFile, "up -d")
		})
		readyIdx := findCallIndex(res.dockerCalls, func(c string) bool {
			return isReadinessPollCall(c, res.container)
		})

		if pullIdx < 0 || quiesceIdx < 0 || upIdx < 0 || readyIdx < 0 {
			t.Fatalf("expected pull -> quiesce -> up -d -> readiness poll with --force (pull=%d quiesce=%d up=%d ready=%d):\n%s",
				pullIdx, quiesceIdx, upIdx, readyIdx, strings.Join(res.dockerCalls, "\n"))
		}
		if !(pullIdx < quiesceIdx && quiesceIdx < upIdx && upIdx < readyIdx) {
			t.Fatalf("expected strict order pull < quiesce < up -d < ready (pull=%d quiesce=%d up=%d ready=%d):\n%s",
				pullIdx, quiesceIdx, upIdx, readyIdx, strings.Join(res.dockerCalls, "\n"))
		}
	})
}

func TestDeployScript_UpdateWithBuild(t *testing.T) {
	res := runDeployScript(t, fakeDockerOptions{
		runningImageID: "sha256:old111111111111111111111111111111111111111111111111111111111111111",
		targetImageID:  "sha256:built33333333333333333333333333333333333333333333333333333333333",
	}, "update", "--build")

	if res.exitCode != 0 {
		t.Fatalf("expected exit 0, got %d\nstdout:\n%s\nstderr:\n%s\ncalls:\n%s",
			res.exitCode, res.stdout, res.stderr, strings.Join(res.dockerCalls, "\n"))
	}

	buildIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isComposeSubcommand(c, res.composeFile, "build")
	})
	if buildIdx < 0 {
		t.Fatalf("expected docker compose -f <compose> build, got calls:\n%s",
			strings.Join(res.dockerCalls, "\n"))
	}
	if pullIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isComposeSubcommand(c, res.composeFile, "pull")
	}); pullIdx >= 0 {
		t.Fatalf("expected update --build not to run compose pull, got calls:\n%s",
			strings.Join(res.dockerCalls, "\n"))
	}

	quiesceIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isExecNoTTY(c, res.container) && strings.Contains(c, " quiesce ") && strings.Contains(c, "--wait")
	})
	upIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isComposeSubcommand(c, res.composeFile, "up -d")
	})
	readyIdx := findCallIndex(res.dockerCalls, func(c string) bool {
		return isReadinessPollCall(c, res.container)
	})
	if !(buildIdx < quiesceIdx && quiesceIdx < upIdx && upIdx < readyIdx) {
		t.Fatalf("expected build < quiesce < up -d < ready (build=%d quiesce=%d up=%d ready=%d):\n%s",
			buildIdx, quiesceIdx, upIdx, readyIdx, strings.Join(res.dockerCalls, "\n"))
	}
}

func TestDeployScript_QuiesceFailureTriggersRollback(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "restart", args: []string{"restart", "--mode", "rpc", "--timeout", "15"}},
		{name: "update", args: []string{"update", "--mode", "rpc", "--timeout", "15"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runDeployScript(t, fakeDockerOptions{
				runningImageID: "sha256:old111111111111111111111111111111111111111111111111111111111111111",
				targetImageID:  "sha256:new222222222222222222222222222222222222222222222222222222222222222",
				quiesceExit:    1,
			}, tc.args...)

			if res.exitCode == 0 {
				t.Fatalf("expected non-zero exit when quiesce --wait fails\nstdout:\n%s\nstderr:\n%s\ncalls:\n%s",
					res.stdout, res.stderr, strings.Join(res.dockerCalls, "\n"))
			}

			waitIdx := findCallIndex(res.dockerCalls, func(c string) bool {
				return isQuiesceWaitCall(c, res.container, "rpc")
			})
			offIdx := findCallIndex(res.dockerCalls, func(c string) bool {
				return isQuiesceOffCall(c, res.container)
			})
			if waitIdx < 0 || offIdx < 0 || offIdx <= waitIdx {
				t.Fatalf("expected quiesce --off rollback after failed quiesce --wait (wait=%d, off=%d):\n%s",
					waitIdx, offIdx, strings.Join(res.dockerCalls, "\n"))
			}

			if restartIdx := findCallIndex(res.dockerCalls, func(c string) bool {
				return isComposeSubcommand(c, res.composeFile, "restart")
			}); restartIdx >= 0 {
				t.Fatalf("must not run compose restart after quiesce failure:\n%s",
					strings.Join(res.dockerCalls, "\n"))
			}
			if upIdx := findCallIndex(res.dockerCalls, func(c string) bool {
				return isComposeSubcommand(c, res.composeFile, "up -d")
			}); upIdx >= 0 {
				t.Fatalf("must not run compose up -d after quiesce failure:\n%s",
					strings.Join(res.dockerCalls, "\n"))
			}
		})
	}
}

func TestDeployScript_ModeSlotsForwarded(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "restart", args: []string{"restart", "--mode", "slots", "--timeout", "15"}},
		{name: "update", args: []string{"update", "--mode", "slots", "--timeout", "15"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runDeployScript(t, fakeDockerOptions{
				runningImageID: "sha256:old111111111111111111111111111111111111111111111111111111111111111",
				targetImageID:  "sha256:new222222222222222222222222222222222222222222222222222222222222222",
			}, tc.args...)

			if res.exitCode != 0 {
				t.Fatalf("expected exit 0, got %d\nstdout:\n%s\nstderr:\n%s\ncalls:\n%s",
					res.exitCode, res.stdout, res.stderr, strings.Join(res.dockerCalls, "\n"))
			}

			if idx := findCallIndex(res.dockerCalls, func(c string) bool {
				return isQuiesceWaitCall(c, res.container, "slots")
			}); idx < 0 {
				t.Fatalf("expected quiesce --mode slots --wait, got calls:\n%s",
					strings.Join(res.dockerCalls, "\n"))
			}
		})
	}
}
