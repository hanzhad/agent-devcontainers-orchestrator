package operator

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func shortTestSocketPath(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ado-retry-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, name)
}

func TestIPCClient_TransparentRetryOnRestartingAndENOENT(t *testing.T) {
	cases := []struct {
		name      string
		method    string
		req       any
		buildResp func() (json.RawMessage, error)
		verify    func(t *testing.T, payload json.RawMessage)
	}{
		{
			name:   "status",
			method: contracts.MethodStatus,
			req:    contracts.StatusRequest{Project: "owner/repo"},
			buildResp: func() (json.RawMessage, error) {
				return json.Marshal(contracts.PoolStatusV1{
					Version: contracts.OperatorAPIVersion,
					Paused:  false,
				})
			},
			verify: func(t *testing.T, payload json.RawMessage) {
				var out contracts.PoolStatusV1
				if err := json.Unmarshal(payload, &out); err != nil {
					t.Fatalf("unmarshal PoolStatusV1: %v", err)
				}
				if out.Version != contracts.OperatorAPIVersion {
					t.Fatalf("unexpected PoolStatusV1 version: %q", out.Version)
				}
			},
		},
		{
			name:   "exec",
			method: contracts.MethodExec,
			req:    contracts.ExecRequest{SlotID: "slot-1", Command: []string{"echo", "ok"}},
			buildResp: func() (json.RawMessage, error) {
				return json.Marshal(contracts.ExecResponse{
					SlotID:   "slot-1",
					ExitCode: 0,
					Stdout:   "restarted-ok\n",
				})
			},
			verify: func(t *testing.T, payload json.RawMessage) {
				var out contracts.ExecResponse
				if err := json.Unmarshal(payload, &out); err != nil {
					t.Fatalf("unmarshal ExecResponse: %v", err)
				}
				if out.SlotID != "slot-1" || out.Stdout != "restarted-ok\n" {
					t.Fatalf("unexpected ExecResponse: %+v", out)
				}
			},
		},
		{
			name:   "acquire",
			method: contracts.MethodAcquire,
			req:    contracts.AcquireRequest{Holder: "h1", Project: "owner/repo"},
			buildResp: func() (json.RawMessage, error) {
				return json.Marshal(contracts.AcquireResponse{
					SlotID: "slot-42",
					Holder: "h1",
					State:  contracts.SlotStateActive,
				})
			},
			verify: func(t *testing.T, payload json.RawMessage) {
				var out contracts.AcquireResponse
				if err := json.Unmarshal(payload, &out); err != nil {
					t.Fatalf("unmarshal AcquireResponse: %v", err)
				}
				if out.SlotID != "slot-42" || out.State != contracts.SlotStateActive {
					t.Fatalf("unexpected AcquireResponse: %+v", out)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sockPath := shortTestSocketPath(t, "orch.sock")
			ln1, err := net.Listen("unix", sockPath)
			if err != nil {
				t.Fatalf("listen #1: %v", err)
			}

			var phase1Hits, phase2Hits atomic.Int32
			serverDone := make(chan error, 1)

			go func() {
				// Phase 1: accept one request, unlink socket so next dial hits ENOENT, then return ERR_RESTARTING.
				conn1, err := ln1.Accept()
				if err != nil {
					_ = ln1.Close()
					serverDone <- err
					return
				}
				_ = ln1.Close()
				_ = os.Remove(sockPath)

				line, rErr := bufio.NewReader(conn1).ReadBytes('\n')
				if rErr != nil {
					_ = conn1.Close()
					serverDone <- rErr
					return
				}
				var req1 contracts.IPCRequest
				if uErr := json.Unmarshal(line, &req1); uErr != nil {
					_ = conn1.Close()
					serverDone <- uErr
					return
				}
				if req1.Method == tc.method {
					phase1Hits.Add(1)
				}
				resp1, _ := json.Marshal(contracts.IPCResponse{
					OK:        false,
					RequestID: req1.RequestID,
					Error:     contracts.NewError(contracts.ErrRestarting, "daemon is restarting"),
				})
				_, _ = conn1.Write(append(resp1, '\n'))
				_ = conn1.Close()

				// Keep socket absent briefly so client retries through ENOENT.
				time.Sleep(30 * time.Millisecond)

				// Phase 2: bind restarted Unix socket and serve success.
				ln2, lErr := net.Listen("unix", sockPath)
				if lErr != nil {
					serverDone <- lErr
					return
				}
				defer ln2.Close()

				conn2, aErr := ln2.Accept()
				if aErr != nil {
					serverDone <- aErr
					return
				}
				defer conn2.Close()

				line2, rErr2 := bufio.NewReader(conn2).ReadBytes('\n')
				if rErr2 != nil {
					serverDone <- rErr2
					return
				}
				var req2 contracts.IPCRequest
				if uErr2 := json.Unmarshal(line2, &req2); uErr2 != nil {
					serverDone <- uErr2
					return
				}
				if req2.Method == tc.method {
					phase2Hits.Add(1)
				}
				payload, bErr := tc.buildResp()
				if bErr != nil {
					serverDone <- bErr
					return
				}
				resp2, _ := json.Marshal(contracts.IPCResponse{
					OK:        true,
					RequestID: req2.RequestID,
					Payload:   payload,
				})
				_, _ = conn2.Write(append(resp2, '\n'))
				serverDone <- nil
			}()

			client := NewIPCClient(sockPath)
			client.SetRetryConfig(RetryConfig{
				InitialBackoff: 5 * time.Millisecond,
				MaxBackoff:     10 * time.Millisecond,
				MaxElapsed:     2 * time.Second,
			})

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			var rawOut json.RawMessage
			start := time.Now()
			err = client.Call(ctx, tc.method, tc.req, &rawOut)
			elapsed := time.Since(start)

			if sErr := <-serverDone; sErr != nil {
				t.Fatalf("mock daemon error: %v", sErr)
			}
			if err != nil {
				t.Fatalf("IPCClient.Call(%s) failed after restart window: %v", tc.method, err)
			}
			if phase1Hits.Load() != 1 || phase2Hits.Load() != 1 {
				t.Fatalf("expected 1 hit per phase, got phase1=%d phase2=%d", phase1Hits.Load(), phase2Hits.Load())
			}
			if elapsed > time.Second {
				t.Fatalf("retry took too long: %v", elapsed)
			}
			tc.verify(t, rawOut)
		})
	}
}

func TestIPCClient_NoRetryMutatingAfterTransmitEOF(t *testing.T) {
	cases := []struct {
		name   string
		method string
		req    any
	}{
		{
			name:   "exec",
			method: contracts.MethodExec,
			req:    contracts.ExecRequest{SlotID: "slot-1", Command: []string{"touch", "a"}},
		},
		{
			name:   "fs_write",
			method: contracts.MethodFS,
			req:    contracts.SlotFSRequest{Op: contracts.FSOpWrite, SlotID: "slot-1", Path: "a.txt", Content: "hi"},
		},
		{
			name:   "fs_edit",
			method: contracts.MethodFS,
			req:    contracts.SlotFSRequest{Op: contracts.FSOpEdit, SlotID: "slot-1", Path: "a.txt", EditTarget: "a", Replacement: "b"},
		},
		{
			name:   "fs_put",
			method: contracts.MethodFS,
			req:    contracts.SlotFSRequest{Op: contracts.FSOpPut, SlotID: "slot-1", Path: "a.bin", DataBase64: "YQ=="},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sockPath := shortTestSocketPath(t, "eof.sock")
			ln, err := net.Listen("unix", sockPath)
			if err != nil {
				t.Fatalf("listen: %v", err)
			}
			defer ln.Close()

			var attempts atomic.Int32
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					conn, aErr := ln.Accept()
					if aErr != nil {
						return
					}
					attempts.Add(1)
					_, _ = bufio.NewReader(conn).ReadBytes('\n')
					// Drop connection without returning ERR_RESTARTING after request was received.
					_ = conn.Close()
				}
			}()

			client := NewIPCClient(sockPath)
			client.SetRetryConfig(RetryConfig{
				InitialBackoff: 5 * time.Millisecond,
				MaxBackoff:     10 * time.Millisecond,
				MaxElapsed:     500 * time.Millisecond,
			})

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()

			err = client.Call(ctx, tc.method, tc.req, nil)
			_ = ln.Close()
			<-done

			if err == nil {
				t.Fatalf("expected error on EOF drop for %s, got nil", tc.name)
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("mutating call %s must not retry after post-transmit EOF; got %d attempts", tc.name, got)
			}
		})
	}
}

func TestIPCClient_CancelAbortsRetrySleep(t *testing.T) {
	sockPath := shortTestSocketPath(t, "cancel.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	var attempts atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			attempts.Add(1)
			line, _ := bufio.NewReader(conn).ReadBytes('\n')
			var req contracts.IPCRequest
			_ = json.Unmarshal(line, &req)
			resp, _ := json.Marshal(contracts.IPCResponse{
				OK:        false,
				RequestID: req.RequestID,
				Error:     contracts.NewError(contracts.ErrRestarting, "daemon quiescing"),
			})
			_, _ = conn.Write(append(resp, '\n'))
			_ = conn.Close()
		}
	}()

	client := NewIPCClient(sockPath)
	client.SetRetryConfig(RetryConfig{
		InitialBackoff: 5 * time.Second,
		MaxBackoff:     5 * time.Second,
		MaxElapsed:     30 * time.Second,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	err = client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{}, nil)
	elapsed := time.Since(start)

	_ = ln.Close()
	<-done

	if !contracts.IsCode(err, contracts.ErrCallerCancelled) {
		t.Fatalf("expected ErrCallerCancelled, got %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("context cancellation did not abort retry sleep promptly: elapsed=%v", elapsed)
	}
	if attempts.Load() < 1 {
		t.Fatalf("expected at least 1 attempt before retry sleep, got %d", attempts.Load())
	}
}

func TestStdioProxyClient_TransparentRetryOnRestartingAndContainerRestart(t *testing.T) {
	cases := []struct {
		name       string
		secondMode string
	}{
		{name: "not_running", secondMode: "container_not_running"},
		{name: "no_container", secondMode: "no_such_container"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			client, err := NewStdioProxyClient(StdioProxyConfig{
				Transport: TransportDocker,
				Container: "ado-daemon",
				CommandBuilder: func(ctx context.Context, _ StdioProxyConfig) (*exec.Cmd, error) {
					n := attempts.Add(1)
					mode := "ok"
					switch n {
					case 1:
						mode = "restarting"
					case 2:
						mode = tc.secondMode
					}
					cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestRetryBridgeHelperProcess", "--", mode)
					cmd.Env = append(os.Environ(), "GO_WANT_RETRY_BRIDGE_HELPER=1", "GORACE=atexit_sleep_ms=0")
					return cmd, nil
				},
			})
			if err != nil {
				t.Fatalf("NewStdioProxyClient: %v", err)
			}
			client.SetRetryConfig(RetryConfig{
				InitialBackoff: 5 * time.Millisecond,
				MaxBackoff:     10 * time.Millisecond,
				MaxElapsed:     2 * time.Second,
			})

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			var out contracts.ExecResponse
			start := time.Now()
			err = client.Call(ctx, contracts.MethodExec, contracts.ExecRequest{SlotID: "slot-7", Command: []string{"echo", "ok"}}, &out)
			elapsed := time.Since(start)

			if err != nil {
				t.Fatalf("StdioProxyClient.Call failed: %v", err)
			}
			if got := attempts.Load(); got != 3 {
				t.Fatalf("expected 3 attempts, got %d", got)
			}
			if out.SlotID != "slot-7" || out.Stdout != "bridge-ok\n" {
				t.Fatalf("unexpected ExecResponse: %+v", out)
			}
			if elapsed > time.Second {
				t.Fatalf("retry took too long: %v", elapsed)
			}
		})
	}
}

func TestStdioProxyClient_NoRetryMutatingAfterUnexpectedEOF(t *testing.T) {
	var attempts atomic.Int32
	client, err := NewStdioProxyClient(StdioProxyConfig{
		Transport: TransportDocker,
		Container: "ado-daemon",
		CommandBuilder: func(ctx context.Context, _ StdioProxyConfig) (*exec.Cmd, error) {
			attempts.Add(1)
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestRetryBridgeHelperProcess", "--", "unexpected_eof")
			cmd.Env = append(os.Environ(), "GO_WANT_RETRY_BRIDGE_HELPER=1")
			return cmd, nil
		},
	})
	if err != nil {
		t.Fatalf("NewStdioProxyClient: %v", err)
	}
	client.SetRetryConfig(RetryConfig{
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     10 * time.Millisecond,
		MaxElapsed:     500 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	err = client.Call(ctx, contracts.MethodExec, contracts.ExecRequest{SlotID: "slot-7", Command: []string{"touch", "x"}}, nil)
	if err == nil {
		t.Fatalf("expected error on unexpected EOF from bridge, got nil")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("mutating exec must not retry after unexpected EOF; got %d attempts", got)
	}
}

func TestStdioProxyClient_CancelAbortsRetrySleep(t *testing.T) {
	var attempts atomic.Int32
	client, err := NewStdioProxyClient(StdioProxyConfig{
		Transport: TransportDocker,
		Container: "ado-daemon",
		CommandBuilder: func(ctx context.Context, _ StdioProxyConfig) (*exec.Cmd, error) {
			attempts.Add(1)
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestRetryBridgeHelperProcess", "--", "restarting")
			cmd.Env = append(os.Environ(), "GO_WANT_RETRY_BRIDGE_HELPER=1")
			return cmd, nil
		},
	})
	if err != nil {
		t.Fatalf("NewStdioProxyClient: %v", err)
	}
	client.SetRetryConfig(RetryConfig{
		InitialBackoff: 5 * time.Second,
		MaxBackoff:     5 * time.Second,
		MaxElapsed:     30 * time.Second,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	err = client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{}, nil)
	elapsed := time.Since(start)

	if !contracts.IsCode(err, contracts.ErrCallerCancelled) {
		t.Fatalf("expected ErrCallerCancelled, got %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("context cancellation did not abort bridge retry sleep promptly: elapsed=%v", elapsed)
	}
	if attempts.Load() < 1 {
		t.Fatalf("expected at least 1 attempt before retry sleep, got %d", attempts.Load())
	}
}

func TestRetryBridgeHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_RETRY_BRIDGE_HELPER") != "1" {
		return
	}
	sep := -1
	for i, a := range os.Args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || len(os.Args) < sep+2 {
		os.Exit(2)
	}
	mode := os.Args[sep+1]

	switch mode {
	case "container_not_running":
		_, _ = io.WriteString(os.Stderr, "Error response from daemon: Container ado-daemon is not running\n")
		os.Exit(1)
	case "no_such_container":
		_, _ = io.WriteString(os.Stderr, "Error response from daemon: No such container: ado-daemon\n")
		os.Exit(1)
	}

	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		os.Exit(3)
	}
	var req contracts.IPCRequest
	if err := json.Unmarshal(line, &req); err != nil {
		os.Exit(4)
	}

	switch mode {
	case "restarting":
		resp, _ := json.Marshal(contracts.IPCResponse{
			OK:        false,
			RequestID: req.RequestID,
			Error:     contracts.NewError(contracts.ErrRestarting, "daemon is restarting"),
		})
		_, _ = os.Stdout.Write(append(resp, '\n'))
		os.Exit(1)
	case "unexpected_eof":
		_, _ = io.WriteString(os.Stderr, "bridge connection terminated unexpectedly\n")
		os.Exit(1)
	case "ok":
		payload, _ := json.Marshal(contracts.ExecResponse{
			SlotID:   "slot-7",
			ExitCode: 0,
			Stdout:   "bridge-ok\n",
		})
		resp, _ := json.Marshal(contracts.IPCResponse{
			OK:        true,
			RequestID: req.RequestID,
			Payload:   payload,
		})
		_, _ = os.Stdout.Write(append(resp, '\n'))
		os.Exit(0)
	default:
		os.Exit(5)
	}
}
