package operator

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

// TransportMode selects how the host client reaches the devcontainer-orchestrator daemon.
type TransportMode string

const (
	TransportUnix   TransportMode = "unix"
	TransportDocker TransportMode = "docker"
	TransportWSL    TransportMode = "wsl"
	TransportSSH    TransportMode = "ssh"
)

const defaultBridgeWaitDelay = 2 * time.Second

var containerNameRe = regexp.MustCompile(`\A[A-Za-z0-9][A-Za-z0-9_.-]*\z`)

// StdioProxyConfig configures StdioProxyClient for unix, docker, wsl, or ssh IPC transport.
type StdioProxyConfig struct {
	Transport      TransportMode
	SocketPath     string
	Container      string
	SSHTarget      string
	SSHOpts        []string
	DockerBin      string
	WSLBin         string
	SSHBin         string
	RemoteBin      string
	WaitDelay      time.Duration
	CommandBuilder func(ctx context.Context, cfg StdioProxyConfig) (*exec.Cmd, error)
}

// StdioProxyClient implements contracts.EngineClient over direct Unix sockets or
// stdio-bridged `devcontainer-orchestrator ipc` subprocesses (Docker, WSL, or SSH).
type StdioProxyClient struct {
	cfg        StdioProxyConfig
	unixClient *IPCClient
	seq        atomic.Uint64
	retryMu    sync.RWMutex
	retryCfg   RetryConfig
}

var _ contracts.EngineClient = (*StdioProxyClient)(nil)

// NewStdioProxyClient validates cfg and returns a configured StdioProxyClient.
func NewStdioProxyClient(cfg StdioProxyConfig) (*StdioProxyClient, error) {
	normalized, err := normalizeAndValidateProxyConfig(cfg)
	if err != nil {
		return nil, err
	}
	var unixClient *IPCClient
	if normalized.Transport == TransportUnix && normalized.CommandBuilder == nil {
		unixClient = NewIPCClient(normalized.SocketPath)
	}
	return &StdioProxyClient{
		cfg:        normalized,
		unixClient: unixClient,
		retryCfg:   DefaultRetryConfig(),
	}, nil
}

// SetRetryConfig overrides the restart retry backoff settings for subsequent Call invocations.
func (c *StdioProxyClient) SetRetryConfig(cfg RetryConfig) {
	normalized := normalizeRetryConfig(cfg)
	c.retryMu.Lock()
	c.retryCfg = normalized
	uc := c.unixClient
	c.retryMu.Unlock()
	if uc != nil {
		uc.SetRetryConfig(normalized)
	}
}

func (c *StdioProxyClient) getRetryConfig() RetryConfig {
	c.retryMu.RLock()
	cfg := c.retryCfg
	c.retryMu.RUnlock()
	if cfg.InitialBackoff == 0 && cfg.MaxBackoff == 0 && cfg.MaxElapsed == 0 {
		return DefaultRetryConfig()
	}
	return cfg
}

// ValidateContainerName verifies that name is a safe Docker container identifier.
func ValidateContainerName(name string) error {
	if !containerNameRe.MatchString(name) {
		return contracts.NewError(
			contracts.ErrInvalidArgument,
			fmt.Sprintf("invalid container name %q: must match ^[A-Za-z0-9][A-Za-z0-9_.-]*$", name),
		)
	}
	return nil
}

// ShellQuote quotes s for safe POSIX remote shell execution.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if isSafeShellWord(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isSafeShellWord(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLower := c >= 'a' && c <= 'z'
		isUpper := c >= 'A' && c <= 'Z'
		isDigit := c >= '0' && c <= '9'
		switch {
		case isLower || isUpper || isDigit:
		case c == '_' || c == '.' || c == '-' || c == '/' || c == ':' || c == '=' || c == '@' || c == ',' || c == '+':
		default:
			return false
		}
	}
	return true
}

func normalizeAndValidateProxyConfig(cfg StdioProxyConfig) (StdioProxyConfig, error) {
	if cfg.Transport == "" {
		cfg.Transport = TransportUnix
	}
	if containsControlChar(cfg.SocketPath) {
		return cfg, contracts.NewError(contracts.ErrInvalidArgument, "socket path contains invalid control characters")
	}
	if cfg.WaitDelay <= 0 {
		cfg.WaitDelay = defaultBridgeWaitDelay
	}
	if cfg.DockerBin == "" {
		cfg.DockerBin = "docker"
	}
	if cfg.WSLBin == "" {
		cfg.WSLBin = "wsl.exe"
	}
	if cfg.SSHBin == "" {
		cfg.SSHBin = "ssh"
	}
	if cfg.RemoteBin == "" {
		cfg.RemoteBin = "devcontainer-orchestrator"
	}
	if containsControlChar(cfg.DockerBin) || containsControlChar(cfg.WSLBin) || containsControlChar(cfg.SSHBin) || containsControlChar(cfg.RemoteBin) {
		return cfg, contracts.NewError(contracts.ErrInvalidArgument, "binary name contains invalid control characters")
	}

	switch cfg.Transport {
	case TransportUnix:
		return cfg, nil
	case TransportDocker, TransportWSL:
		if err := ValidateContainerName(cfg.Container); err != nil {
			return cfg, err
		}
		return cfg, nil
	case TransportSSH:
		if err := ValidateContainerName(cfg.Container); err != nil {
			return cfg, err
		}
		if err := validateSSHTarget(cfg.SSHTarget); err != nil {
			return cfg, err
		}
		for _, opt := range cfg.SSHOpts {
			if containsControlChar(opt) {
				return cfg, contracts.NewError(contracts.ErrInvalidArgument, "ssh option contains invalid control characters")
			}
		}
		return cfg, nil
	default:
		return cfg, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unsupported transport %q (expected unix, docker, wsl, or ssh)", cfg.Transport))
	}
}

func validateSSHTarget(target string) error {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "ssh target is required for ssh transport")
	}
	if trimmed != target {
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("ssh target %q must not have leading or trailing whitespace", target))
	}
	if strings.HasPrefix(target, "-") {
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid ssh target %q: must not start with '-'", target))
	}
	for i := 0; i < len(target); i++ {
		c := target[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == 0 {
			return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid ssh target %q: whitespace and control characters are not allowed", target))
		}
	}
	return nil
}

func containsControlChar(s string) bool {
	return strings.ContainsAny(s, "\x00\r\n")
}

// BuildArgs returns the executable and argument slice for subprocess transports.
func (c *StdioProxyClient) BuildArgs() (string, []string, error) {
	cfg, err := normalizeAndValidateProxyConfig(c.cfg)
	if err != nil {
		return "", nil, err
	}

	remoteExecArgs := []string{cfg.DockerBin, "exec", "-i", cfg.Container, cfg.RemoteBin, "ipc"}
	if sock := strings.TrimSpace(cfg.SocketPath); sock != "" {
		remoteExecArgs = append(remoteExecArgs, "--socket", sock)
	}

	switch cfg.Transport {
	case TransportDocker:
		return cfg.DockerBin, remoteExecArgs[1:], nil
	case TransportWSL:
		args := make([]string, 0, 1+len(remoteExecArgs))
		args = append(args, "-e")
		args = append(args, remoteExecArgs...)
		return cfg.WSLBin, args, nil
	case TransportSSH:
		quoted := make([]string, len(remoteExecArgs))
		for i, arg := range remoteExecArgs {
			quoted[i] = ShellQuote(arg)
		}
		remoteCmd := strings.Join(quoted, " ")
		args := make([]string, 0, 3+len(cfg.SSHOpts))
		args = append(args, "-T")
		args = append(args, cfg.SSHOpts...)
		args = append(args, cfg.SSHTarget, remoteCmd)
		return cfg.SSHBin, args, nil
	case TransportUnix:
		return "", nil, contracts.NewError(contracts.ErrInvalidArgument, "unix transport does not invoke a subprocess")
	default:
		return "", nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unsupported transport %q", cfg.Transport))
	}
}

// BuildCommand constructs the *exec.Cmd used for subprocess IPC transports.
func (c *StdioProxyClient) BuildCommand(ctx context.Context) (*exec.Cmd, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := normalizeAndValidateProxyConfig(c.cfg)
	if err != nil {
		return nil, err
	}
	if cfg.CommandBuilder != nil {
		cmd, err := cfg.CommandBuilder(ctx, cfg)
		if err != nil {
			return nil, err
		}
		if cmd == nil {
			return nil, contracts.NewError(contracts.ErrInternal, "command builder returned nil command")
		}
		return cmd, nil
	}
	bin, args, err := c.BuildArgs()
	if err != nil {
		return nil, err
	}
	return exec.CommandContext(ctx, bin, args...), nil
}

// Call executes one synchronous IPC request/response cycle over the configured transport.
func (c *StdioProxyClient) Call(ctx context.Context, method string, req any, resp any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := normalizeAndValidateProxyConfig(c.cfg)
	if err != nil {
		return err
	}
	if cfg.Transport == TransportUnix && cfg.CommandBuilder == nil {
		uc := c.unixClient
		if uc == nil {
			uc = NewIPCClient(cfg.SocketPath)
			uc.SetRetryConfig(c.getRetryConfig())
		}
		return uc.Call(ctx, method, req, resp)
	}
	if ctx.Err() != nil {
		return contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled", ctx.Err())
	}

	var rawPayload json.RawMessage
	if req != nil {
		b, err := json.Marshal(req)
		if err != nil {
			return contracts.WrapError(contracts.ErrInvalidArgument, "marshal IPC request payload", err)
		}
		rawPayload = b
	}

	retryCfg := c.getRetryConfig()
	start := time.Now()
	backoff := retryCfg.InitialBackoff

	for {
		err, retryable := c.callOnce(ctx, cfg, method, rawPayload, resp)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			if contracts.IsCode(err, contracts.ErrCallerCancelled) {
				return err
			}
			return contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled", ctx.Err())
		}
		if !retryable {
			return err
		}
		delay, ok := computeRetryDelay(start, retryCfg, backoff)
		if !ok {
			return err
		}
		if sErr := sleepWithContext(ctx, delay); sErr != nil {
			return contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled during restart retry backoff", sErr)
		}
		backoff = nextRetryBackoff(backoff, retryCfg.MaxBackoff)
	}
}

func (c *StdioProxyClient) callOnce(ctx context.Context, cfg StdioProxyConfig, method string, rawPayload json.RawMessage, resp any) (error, bool) {
	reqID := fmt.Sprintf("req-%d", c.seq.Add(1))
	env := contracts.IPCRequest{
		Method:    method,
		RequestID: reqID,
		Payload:   rawPayload,
	}
	line, err := json.Marshal(env)
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "marshal IPC envelope", err), false
	}
	line = append(line, '\n')

	cmd, err := c.BuildCommand(ctx)
	if err != nil {
		return err, false
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = cfg.WaitDelay
	}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "open IPC bridge stdin pipe", err), false
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return contracts.WrapError(contracts.ErrInternal, "open IPC bridge stdout pipe", err), false
	}
	var stderrBuf bytes.Buffer
	if cmd.Stderr == nil {
		cmd.Stderr = &stderrBuf
	}

	var closeOnce sync.Once
	closeStdin := func() {
		closeOnce.Do(func() {
			_ = stdinPipe.Close()
		})
	}

	if cmd.Cancel != nil {
		origCancel := cmd.Cancel
		cmd.Cancel = func() error {
			closeStdin()
			return origCancel()
		}
	}

	if err := cmd.Start(); err != nil {
		closeStdin()
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("start %s IPC bridge", cfg.Transport), err), false
	}

	done := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			closeStdin()
		case <-done:
		}
	}()

	finishCmd := func() error {
		close(done)
		<-watcherDone
		closeStdin()
		return cmd.Wait()
	}

	if _, err := stdinPipe.Write(line); err != nil {
		waitErr := finishCmd()
		if ctx.Err() != nil {
			return contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled while writing IPC bridge request", ctx.Err()), false
		}
		stderrText := stderrBuf.String()
		return formatBridgeError("write IPC bridge request", err, waitErr, stderrText), isRetryableBridgeStderr(stderrText)
	}

	reader := bufio.NewReader(stdoutPipe)
	var respLine []byte
	for {
		chunk, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(chunk)
		if len(trimmed) > 0 {
			respLine = trimmed
			break
		}
		if readErr != nil {
			waitErr := finishCmd()
			if ctx.Err() != nil {
				return contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled while awaiting IPC bridge response", ctx.Err()), false
			}
			stderrText := stderrBuf.String()
			retryable := isRetryableBridgeStderr(stderrText)
			if errors.Is(readErr, io.EOF) {
				if waitErr != nil {
					return formatBridgeError("IPC bridge exited without response", waitErr, nil, stderrText), retryable
				}
				return formatBridgeError("IPC bridge closed stdout without response", readErr, nil, stderrText), retryable
			}
			return formatBridgeError("read IPC bridge response", readErr, waitErr, stderrText), retryable
		}
	}

	waitErr := finishCmd()
	if ctx.Err() != nil {
		return contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled while awaiting IPC bridge response", ctx.Err()), false
	}

	var ipcResp contracts.IPCResponse
	if err := json.Unmarshal(respLine, &ipcResp); err != nil {
		stderrText := stderrBuf.String()
		return formatBridgeError("decode IPC bridge response", err, waitErr, stderrText), isRetryableBridgeStderr(stderrText)
	}
	if !ipcResp.OK {
		if ipcResp.Error != nil {
			return ipcResp.Error, ipcResp.Error.Code == contracts.ErrRestarting
		}
		return contracts.NewError(contracts.ErrInternal, "daemon returned failure without error details"), false
	}
	if waitErr != nil {
		return formatBridgeError("IPC bridge exited with error", waitErr, nil, stderrBuf.String()), false
	}

	if resp != nil && len(ipcResp.Payload) > 0 && string(ipcResp.Payload) != "null" {
		if err := json.Unmarshal(ipcResp.Payload, resp); err != nil {
			return contracts.WrapError(contracts.ErrInternal, "decode IPC bridge response payload", err), false
		}
	}
	return nil, false
}

// CallStream executes an IPC call and writes ExecResponse stdout/stderr streams if applicable.
func (c *StdioProxyClient) CallStream(ctx context.Context, method string, req any, stdout io.Writer, stderr io.Writer) error {
	if c.cfg.Transport == "" || (c.cfg.Transport == TransportUnix && c.cfg.CommandBuilder == nil) {
		uc := c.unixClient
		if uc == nil {
			uc = NewIPCClient(c.cfg.SocketPath)
		}
		return uc.CallStream(ctx, method, req, stdout, stderr)
	}
	var execResp contracts.ExecResponse
	err := c.Call(ctx, method, req, &execResp)
	if stdout != nil && execResp.Stdout != "" {
		_, _ = io.WriteString(stdout, execResp.Stdout)
	}
	if stderr != nil && execResp.Stderr != "" {
		_, _ = io.WriteString(stderr, execResp.Stderr)
	}
	return err
}

func formatBridgeError(prefix string, primary error, secondary error, stderrText string) error {
	msg := prefix
	if trimmedErr := strings.TrimSpace(stderrText); trimmedErr != "" {
		msg = fmt.Sprintf("%s: %s", prefix, trimmedErr)
	} else if secondary != nil {
		msg = fmt.Sprintf("%s: %v", prefix, secondary)
	}
	return contracts.WrapError(contracts.ErrInternal, msg, primary)
}
