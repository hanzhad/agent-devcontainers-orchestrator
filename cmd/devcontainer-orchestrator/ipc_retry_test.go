package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func setCLIIPCRetryTimingsForTest(t *testing.T, initial, maxBackoff, maxElapsed time.Duration) {
	t.Helper()
	origInit := cliIPCRetryInitialBackoff
	origMax := cliIPCRetryMaxBackoff
	origElapsed := cliIPCRetryMaxElapsed
	cliIPCRetryInitialBackoff = initial
	cliIPCRetryMaxBackoff = maxBackoff
	cliIPCRetryMaxElapsed = maxElapsed
	t.Cleanup(func() {
		cliIPCRetryInitialBackoff = origInit
		cliIPCRetryMaxBackoff = origMax
		cliIPCRetryMaxElapsed = origElapsed
	})
}

func TestCliIPC_RetriesTemporaryENOENT(t *testing.T) {
	setCLIIPCRetryTimingsForTest(t, 5*time.Millisecond, 10*time.Millisecond, 2*time.Second)

	dir, err := os.MkdirTemp("", "ado-cli-ipc-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "orch.sock")

	serverDone := make(chan error, 1)
	go func() {
		time.Sleep(30 * time.Millisecond)
		ln, lErr := net.Listen("unix", sockPath)
		if lErr != nil {
			serverDone <- lErr
			return
		}
		defer ln.Close()

		conn, aErr := ln.Accept()
		if aErr != nil {
			serverDone <- aErr
			return
		}
		defer conn.Close()

		line, rErr := bufio.NewReader(conn).ReadBytes('\n')
		if rErr != nil {
			serverDone <- rErr
			return
		}
		var req contracts.IPCRequest
		if uErr := json.Unmarshal(line, &req); uErr != nil {
			serverDone <- uErr
			return
		}
		payload, _ := json.Marshal(contracts.PoolStatusV1{
			Version: contracts.OperatorAPIVersion,
			Paused:  false,
		})
		resp, _ := json.Marshal(contracts.IPCResponse{
			OK:        true,
			RequestID: req.RequestID,
			Payload:   payload,
		})
		_, _ = conn.Write(append(resp, '\n'))
		serverDone <- nil
	}()

	pr, pw := io.Pipe()
	defer pw.Close()

	reqLine, err := json.Marshal(contracts.IPCRequest{
		Method:    contracts.MethodStatus,
		RequestID: "req-retry-1",
		Payload:   json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("marshal IPCRequest: %v", err)
	}
	go func() {
		_, _ = pw.Write(append(reqLine, '\n'))
	}()

	var stdout bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	code, err := cliIPC(ctx, []string{"--socket", sockPath}, pr, &stdout)
	elapsed := time.Since(start)
	_ = pw.Close()

	if sErr := <-serverDone; sErr != nil {
		t.Fatalf("mock daemon error: %v", sErr)
	}
	if err != nil {
		t.Fatalf("cliIPC returned error: %v", err)
	}
	if code != 0 {
		t.Fatalf("cliIPC exit code = %d, want 0 (stdout=%s)", code, stdout.String())
	}
	if elapsed > time.Second {
		t.Fatalf("cliIPC retry took too long: %v", elapsed)
	}

	var ipcResp contracts.IPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &ipcResp); err != nil {
		t.Fatalf("decode cliIPC stdout: %v (raw=%q)", err, stdout.String())
	}
	if !ipcResp.OK || ipcResp.RequestID != "req-retry-1" {
		t.Fatalf("unexpected IPCResponse: %+v", ipcResp)
	}
	var status contracts.PoolStatusV1
	if err := json.Unmarshal(ipcResp.Payload, &status); err != nil {
		t.Fatalf("decode PoolStatusV1 payload: %v", err)
	}
	if status.Version != contracts.OperatorAPIVersion {
		t.Fatalf("unexpected PoolStatusV1 version: %q", status.Version)
	}
}

func TestCliIPC_CancelAbortsRetry(t *testing.T) {
	setCLIIPCRetryTimingsForTest(t, 5*time.Second, 5*time.Second, 30*time.Second)

	dir, err := os.MkdirTemp("", "ado-cli-ipc-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "missing.sock")

	pr, pw := io.Pipe()
	defer pw.Close()

	reqLine, err := json.Marshal(contracts.IPCRequest{
		Method:    contracts.MethodStatus,
		RequestID: "req-cancel-1",
		Payload:   json.RawMessage(`{}`),
	})
	if err != nil {
		t.Fatalf("marshal IPCRequest: %v", err)
	}
	go func() {
		_, _ = pw.Write(append(reqLine, '\n'))
	}()

	var stdout bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	code, err := cliIPC(ctx, []string{"--socket", sockPath}, pr, &stdout)
	elapsed := time.Since(start)
	_ = pw.Close()

	if err != nil {
		t.Fatalf("cliIPC returned unexpected Go error: %v", err)
	}
	if code != 1 {
		t.Fatalf("cliIPC exit code = %d, want 1", code)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("context cancellation did not abort cliIPC retry promptly: elapsed=%v", elapsed)
	}

	var ipcResp contracts.IPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &ipcResp); err != nil {
		t.Fatalf("decode cliIPC stdout: %v (raw=%q)", err, stdout.String())
	}
	if ipcResp.OK || ipcResp.Error == nil || ipcResp.Error.Code != contracts.ErrCallerCancelled {
		t.Fatalf("expected ErrCallerCancelled IPCResponse, got %+v", ipcResp)
	}
}
