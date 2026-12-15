//go:build !windows

package devcontainer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type processGroupRunner struct{}

func (processGroupRunner) Run(ctx context.Context, cwd string, env map[string]string, name string, args ...string) (int, string, string, error) {
	if err := ctx.Err(); err != nil {
		return -1, "", "", wrapContextErr(err)
	}

	cmd := exec.Command(name, args...)
	if cwd != "" {
		cmd.Dir = cwd
	}
	if len(env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), env)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var stdout, stderr syncBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return -1, "", "", err
	}

	pgid := cmd.Process.Pid
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	select {
	case err := <-waitCh:
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				return exitErr.ExitCode(), stdout.String(), stderr.String(), err
			}
			return -1, stdout.String(), stderr.String(), err
		}
		return 0, stdout.String(), stderr.String(), nil

	case <-ctx.Done():
		// Caller Lifeline: immediately SIGKILL the entire child process group.
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		select {
		case <-waitCh:
		case <-time.After(2 * time.Second):
		}
		return -1, stdout.String(), stderr.String(), wrapContextErr(ctx.Err())
	}
}

func wrapContextErr(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return contracts.WrapError(contracts.ErrTimeout, "command timed out", err)
	}
	return contracts.WrapError(contracts.ErrCallerCancelled, "command cancelled by caller", err)
}
