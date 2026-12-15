//go:build windows

package devcontainer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type processGroupRunner struct{}

func (processGroupRunner) Run(ctx context.Context, cwd string, env map[string]string, name string, args ...string) (int, string, string, error) {
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return -1, "", "", contracts.WrapError(contracts.ErrTimeout, "command timed out", err)
		}
		return -1, "", "", contracts.WrapError(contracts.ErrCallerCancelled, "command cancelled by caller", err)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	if len(env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), env)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), stdout.String(), stderr.String(), err
		}
		return -1, stdout.String(), stderr.String(), err
	}
	return 0, stdout.String(), stderr.String(), nil
}
