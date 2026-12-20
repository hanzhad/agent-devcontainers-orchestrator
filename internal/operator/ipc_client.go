package operator

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const DefaultSocketPath = "/run/devcontainer-orchestrator/orchestrator.sock"

// IPCClient implements contracts.EngineClient over the daemon Unix domain socket.
type IPCClient struct {
	socketPath string
	seq        atomic.Uint64
	retryMu    sync.RWMutex
	retryCfg   RetryConfig
}

// NewIPCClient returns an IPCClient targeting socketPath (or DefaultSocketPath if empty).
func NewIPCClient(socketPath string) *IPCClient {
	if socketPath == "" {
		socketPath = DefaultSocketPath
	}
	return &IPCClient{
		socketPath: socketPath,
		retryCfg:   DefaultRetryConfig(),
	}
}

// SetRetryConfig overrides the restart retry backoff settings for subsequent Call invocations.
func (c *IPCClient) SetRetryConfig(cfg RetryConfig) {
	c.retryMu.Lock()
	c.retryCfg = normalizeRetryConfig(cfg)
	c.retryMu.Unlock()
}

func (c *IPCClient) getRetryConfig() RetryConfig {
	c.retryMu.RLock()
	cfg := c.retryCfg
	c.retryMu.RUnlock()
	if cfg.InitialBackoff == 0 && cfg.MaxBackoff == 0 && cfg.MaxElapsed == 0 {
		return DefaultRetryConfig()
	}
	return cfg
}

// Call executes one synchronous IPC request/response cycle, binding connection lifetime to ctx.
func (c *IPCClient) Call(ctx context.Context, method string, req any, resp any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var rawPayload json.RawMessage
	if req != nil {
		b, err := json.Marshal(req)
		if err != nil {
			return contracts.WrapError(contracts.ErrInvalidArgument, "marshal IPC request payload", err)
		}
		rawPayload = b
	}
	if ctx.Err() != nil {
		return contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled", ctx.Err())
	}

	retryCfg := c.getRetryConfig()
	start := time.Now()
	backoff := retryCfg.InitialBackoff

	for {
		err, retryable := c.callOnce(ctx, method, rawPayload, resp)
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

func (c *IPCClient) callOnce(ctx context.Context, method string, rawPayload json.RawMessage, resp any) (error, bool) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", c.socketPath)
	if err != nil {
		if ctx.Err() != nil {
			return contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled while connecting to daemon", ctx.Err()), false
		}
		wrapped := contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("connect to devcontainer-orchestrator daemon at %s", c.socketPath), err).
			WithHint("Ensure devcontainer-orchestrator daemon is running and /run/devcontainer-orchestrator/orchestrator.sock is accessible.")
		return wrapped, isRetryableDialError(err)
	}
	defer conn.Close()

	// Cancel-close watcher propagates caller disconnect/cancellation immediately for Caller Lifeline.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()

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
	if _, err := conn.Write(line); err != nil {
		if ctx.Err() != nil {
			return contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled", ctx.Err()), false
		}
		return contracts.WrapError(contracts.ErrInternal, "write IPC request", err), false
	}

	reader := bufio.NewReader(conn)
	respLine, err := reader.ReadBytes('\n')
	if err != nil {
		if ctx.Err() != nil {
			return contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled while awaiting daemon response", ctx.Err()), false
		}
		return contracts.WrapError(contracts.ErrInternal, "read IPC response", err), false
	}

	var ipcResp contracts.IPCResponse
	if err := json.Unmarshal(respLine, &ipcResp); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "decode IPC response", err), false
	}
	if !ipcResp.OK {
		if ipcResp.Error != nil {
			return ipcResp.Error, ipcResp.Error.Code == contracts.ErrRestarting
		}
		return contracts.NewError(contracts.ErrInternal, "daemon returned failure without error details"), false
	}

	if resp != nil && len(ipcResp.Payload) > 0 && string(ipcResp.Payload) != "null" {
		if err := json.Unmarshal(ipcResp.Payload, resp); err != nil {
			return contracts.WrapError(contracts.ErrInternal, "decode IPC response payload", err), false
		}
	}
	return nil, false
}

// CallStream executes an IPC call and writes ExecResponse stdout/stderr streams if applicable.
func (c *IPCClient) CallStream(ctx context.Context, method string, req any, stdout io.Writer, stderr io.Writer) error {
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