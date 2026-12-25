package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
)

type quiesceFakeLeaseMgr struct {
	mu           sync.Mutex
	blockExec    chan struct{}
	execStarted  chan struct{}
	acquireCalls atomic.Int32
	resumeCalls  atomic.Int32
	execCalls    atomic.Int32
	parkCalls    atomic.Int32
	releaseCalls atomic.Int32
	checkCalls   atomic.Int32
}

func (f *quiesceFakeLeaseMgr) ReconcileStartup(context.Context) error { return nil }

func (f *quiesceFakeLeaseMgr) Acquire(_ context.Context, req contracts.AcquireRequest) (*contracts.AcquireResponse, error) {
	f.acquireCalls.Add(1)
	return &contracts.AcquireResponse{
		SlotID: "slot-q1",
		Holder: req.Holder,
		State:  contracts.SlotStateActive,
	}, nil
}

func (f *quiesceFakeLeaseMgr) Release(_ context.Context, req contracts.ReleaseRequest) (*contracts.ReleaseResponse, error) {
	f.releaseCalls.Add(1)
	return &contracts.ReleaseResponse{
		SlotID:   req.SlotID,
		State:    contracts.SlotStateRemoved,
		Released: true,
	}, nil
}

func (f *quiesceFakeLeaseMgr) Park(_ context.Context, req contracts.ParkRequest) (*contracts.ParkResponse, error) {
	f.parkCalls.Add(1)
	return &contracts.ParkResponse{
		SlotID: req.SlotID,
		State:  contracts.SlotStateParked,
	}, nil
}

func (f *quiesceFakeLeaseMgr) Resume(_ context.Context, req contracts.ResumeRequest) (*contracts.ResumeResponse, error) {
	f.resumeCalls.Add(1)
	slotID := req.SlotID
	if slotID == "" {
		slotID = req.Target
	}
	return &contracts.ResumeResponse{
		AcquireResponse: contracts.AcquireResponse{
			SlotID: slotID,
			Holder: req.Holder,
			State:  contracts.SlotStateActive,
		},
	}, nil
}

func (f *quiesceFakeLeaseMgr) Exec(ctx context.Context, req contracts.ExecRequest) (*contracts.ExecResponse, error) {
	f.execCalls.Add(1)
	f.mu.Lock()
	started := f.execStarted
	block := f.blockExec
	f.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, contracts.WrapError(contracts.ErrCallerCancelled, "exec cancelled", ctx.Err())
		}
	}
	return &contracts.ExecResponse{
		SlotID:   req.SlotID,
		ExitCode: 0,
		Stdout:   "ok\n",
	}, nil
}

func (f *quiesceFakeLeaseMgr) Renew(_ context.Context, req contracts.RenewRequest) (*contracts.RenewResponse, error) {
	return &contracts.RenewResponse{SlotID: req.SlotID, State: contracts.SlotStateActive, SlotClass: contracts.SlotClassDedicated}, nil
}

func (f *quiesceFakeLeaseMgr) LeaseCheck(_ context.Context, req contracts.LeaseCheckRequest) (*contracts.LeaseCheckResponse, error) {
	f.checkCalls.Add(1)
	return &contracts.LeaseCheckResponse{
		Valid:  true,
		SlotID: req.SlotID,
		State:  contracts.SlotStateActive,
	}, nil
}

type quiesceFakeFS struct {
	calls atomic.Int32
}

func (f *quiesceFakeFS) Execute(_ context.Context, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	f.calls.Add(1)
	return &contracts.SlotFSResponse{
		Target:  req.SlotID,
		Path:    req.Path,
		Content: "ok",
	}, nil
}

type quiesceFakeOpSvc struct {
	mu    sync.Mutex
	slots []contracts.SlotTelemetryV1
}

func (f *quiesceFakeOpSvc) setSlots(slots []contracts.SlotTelemetryV1) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]contracts.SlotTelemetryV1, len(slots))
	copy(cp, slots)
	f.slots = cp
}

func (f *quiesceFakeOpSvc) PoolStatus(_ context.Context, _ string) (*contracts.PoolStatusV1, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]contracts.SlotTelemetryV1, len(f.slots))
	copy(cp, f.slots)
	return &contracts.PoolStatusV1{
		Version:      contracts.OperatorAPIVersion,
		HolderQuotas: map[string]int{},
		Slots:        cp,
		Projects:     []contracts.ProjectTelemetryV1{},
	}, nil
}

func (f *quiesceFakeOpSvc) Logs(context.Context, contracts.OperatorLogsRequest) (*contracts.LogsResponseV1, error) {
	return &contracts.LogsResponseV1{Version: contracts.OperatorAPIVersion, SlotID: "slot-q1", Logs: "ok"}, nil
}

func (f *quiesceFakeOpSvc) SetPaused(context.Context, bool) (*contracts.PoolStatusV1, error) {
	return f.PoolStatus(context.Background(), "")
}

func (f *quiesceFakeOpSvc) GetQuotas(context.Context) (*contracts.QuotaResponseV1, error) {
	return &contracts.QuotaResponseV1{Version: contracts.OperatorAPIVersion, HolderQuotas: map[string]int{}}, nil
}

func (f *quiesceFakeOpSvc) SetQuota(context.Context, string, *int) (*contracts.QuotaResponseV1, error) {
	return f.GetQuotas(context.Background())
}

func (f *quiesceFakeOpSvc) PruneCaches(context.Context, bool) (*contracts.CachePruneResponseV1, error) {
	return &contracts.CachePruneResponseV1{Version: contracts.OperatorAPIVersion, Triggered: true, Completed: true}, nil
}

type recordingQuiesceClient struct {
	mu      sync.Mutex
	calls   int
	method  string
	rawReq  []byte
	resp    contracts.QuiesceStatusV1
	callErr error
}

func (c *recordingQuiesceClient) Call(_ context.Context, method string, req any, resp any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.method = method
	if req != nil {
		b, err := json.Marshal(req)
		if err != nil {
			return err
		}
		c.rawReq = b
	}
	if c.callErr != nil {
		return c.callErr
	}
	if resp != nil {
		b, err := json.Marshal(c.resp)
		if err != nil {
			return err
		}
		return json.Unmarshal(b, resp)
	}
	return nil
}

func (c *recordingQuiesceClient) CallStream(context.Context, string, any, io.Writer, io.Writer) error {
	return nil
}

func assertErrRestartingRetryable(t *testing.T, op string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected ERR_RESTARTING error, got nil", op)
	}
	ee, ok := contracts.AsEngineError(err)
	if !ok {
		t.Fatalf("%s: expected EngineError, got %T (%v)", op, err, err)
	}
	if ee.Code != contracts.ErrRestarting {
		t.Fatalf("%s: expected code %s, got %s (%v)", op, contracts.ErrRestarting, ee.Code, ee)
	}
	if !ee.Retryable {
		t.Fatalf("%s: expected Retryable=true on ERR_RESTARTING, got false (%+v)", op, ee)
	}
}

func TestQuiesceContracts_ErrRestartingAndMethod(t *testing.T) {
	if contracts.ErrRestarting != contracts.ErrorCode("ERR_RESTARTING") {
		t.Fatalf("expected ErrRestarting=%q, got %q", "ERR_RESTARTING", contracts.ErrRestarting)
	}
	if contracts.MethodOperatorQuiesce != "operator_quiesce" {
		t.Fatalf("expected MethodOperatorQuiesce=%q, got %q", "operator_quiesce", contracts.MethodOperatorQuiesce)
	}

	ee := contracts.NewError(contracts.ErrRestarting, "daemon is quiescing for restart")
	if ee.Code != contracts.ErrRestarting {
		t.Fatalf("expected code %s, got %s", contracts.ErrRestarting, ee.Code)
	}
	if !ee.Retryable {
		t.Fatalf("expected NewError(ErrRestarting, ...) to set Retryable=true, got false")
	}
}

func TestDaemonQuiesce_RPCMode_InFlightRejectControlWaitDisableAndMemoryOnly(t *testing.T) {
	stateDir := t.TempDir()
	leaseMock := &quiesceFakeLeaseMgr{
		blockExec:   make(chan struct{}),
		execStarted: make(chan struct{}, 1),
	}
	fsMock := &quiesceFakeFS{}
	opMock := &quiesceFakeOpSvc{}
	handlers := &DaemonHandlers{
		Lease:    leaseMock,
		Operator: opMock,
		SlotFS:   fsMock,
		Project:  fakeProj{},
		Auth:     &fakeAuth{},
		Rescue:   fakeRescue{},
		StateDir: stateDir,
	}
	sockPath := startTestIPCServer(t, handlers)
	client := operator.NewIPCClient(sockPath)
	client.SetRetryConfig(operator.RetryConfig{MaxElapsed: -1})
	ctx := context.Background()

	// 1. Start an in-flight non-control RPC (exec) and wait until it enters the handler.
	execDone := make(chan error, 1)
	var execResp contracts.ExecResponse
	go func() {
		execDone <- client.Call(ctx, contracts.MethodExec, contracts.ExecRequest{
			SlotID:  "slot-q1",
			Command: []string{"echo", "hi"},
		}, &execResp)
	}()
	select {
	case <-leaseMock.execStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight exec RPC to enter handler")
	}

	// 2. Call operator_quiesce in rpc mode with wait=true in background; it must block while exec is in flight.
	type quiesceResult struct {
		status contracts.QuiesceStatusV1
		err    error
	}
	waitCh := make(chan quiesceResult, 1)
	go func() {
		var st contracts.QuiesceStatusV1
		err := client.Call(ctx, contracts.MethodOperatorQuiesce, map[string]any{
			"enabled":     true,
			"mode":        "rpc",
			"wait":        true,
			"timeout_sec": 5,
			"ttl_sec":     30,
		}, &st)
		waitCh <- quiesceResult{status: st, err: err}
	}()

	// Give the daemon a brief window to engage the quiesce gate, then verify wait=true is still blocked.
	select {
	case res := <-waitCh:
		t.Fatalf("operator_quiesce(wait=true) returned before in-flight RPC completed: status=%+v err=%v", res.status, res.err)
	case <-time.After(120 * time.Millisecond):
	}

	// 3. Verify new non-control RPCs are rejected immediately with retryable ERR_RESTARTING without invoking handlers.
	var acqResp contracts.AcquireResponse
	assertErrRestartingRetryable(t, "acquire during rpc quiesce", client.Call(ctx, contracts.MethodAcquire, contracts.AcquireRequest{
		Project: "acme/demo",
		Holder:  "agent-1",
	}, &acqResp))
	if got := leaseMock.acquireCalls.Load(); got != 0 {
		t.Fatalf("expected Acquire handler not to be invoked during rpc quiesce, got %d calls", got)
	}

	var fsResp contracts.SlotFSResponse
	assertErrRestartingRetryable(t, "fs during rpc quiesce", client.Call(ctx, contracts.MethodFS, contracts.SlotFSRequest{
		Op:     contracts.FSOpRead,
		SlotID: "slot-q1",
		Path:   "README.md",
	}, &fsResp))
	if got := fsMock.calls.Load(); got != 0 {
		t.Fatalf("expected SlotFS handler not to be invoked during rpc quiesce, got %d calls", got)
	}

	var checkResp contracts.LeaseCheckResponse
	assertErrRestartingRetryable(t, "lease_check during rpc quiesce", client.Call(ctx, contracts.MethodLeaseCheck, contracts.LeaseCheckRequest{
		SlotID: "slot-q1",
	}, &checkResp))
	if got := leaseMock.checkCalls.Load(); got != 0 {
		t.Fatalf("expected LeaseCheck handler not to be invoked during rpc quiesce, got %d calls", got)
	}

	// 4. Control methods (status, operator_pool, doctor, operator_quiesce) remain allowed and report Quiescing=true.
	var statusResp contracts.PoolStatusV1
	if err := client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{}, &statusResp); err != nil {
		t.Fatalf("status failed during rpc quiesce: %v", err)
	}
	if !statusResp.Quiescing {
		t.Fatalf("expected status PoolStatusV1.Quiescing=true during rpc quiesce, got false")
	}

	var poolResp contracts.PoolStatusV1
	if err := client.Call(ctx, contracts.MethodOperatorPool, contracts.StatusRequest{}, &poolResp); err != nil {
		t.Fatalf("operator_pool failed during rpc quiesce: %v", err)
	}
	if !poolResp.Quiescing {
		t.Fatalf("expected operator_pool PoolStatusV1.Quiescing=true during rpc quiesce, got false")
	}

	var docResp contracts.DoctorResponse
	if err := client.Call(ctx, contracts.MethodDoctor, contracts.DoctorRequest{}, &docResp); err != nil {
		t.Fatalf("doctor failed during rpc quiesce: %v", err)
	}

	// 5. Release the in-flight exec RPC; it must complete normally and unblock wait=true with InFlightRPCs=0.
	close(leaseMock.blockExec)
	select {
	case err := <-execDone:
		if err != nil {
			t.Fatalf("in-flight exec failed during rpc quiesce: %v", err)
		}
		if execResp.Stdout != "ok\n" {
			t.Fatalf("unexpected in-flight exec response: %+v", execResp)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight exec to finish")
	}

	select {
	case res := <-waitCh:
		if res.err != nil {
			t.Fatalf("operator_quiesce(wait=true) failed: %v", res.err)
		}
		if !res.status.Quiesced {
			t.Fatalf("expected QuiesceStatusV1.Quiesced=true, got false (%+v)", res.status)
		}
		if res.status.InFlightRPCs != 0 {
			t.Fatalf("expected QuiesceStatusV1.InFlightRPCs=0 after drain, got %d (%+v)", res.status.InFlightRPCs, res.status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for operator_quiesce(wait=true) to unblock after in-flight RPC completed")
	}

	// 6. Quiesce state must be in-memory only and NOT persisted to control.json.
	ctrlPath := filepath.Join(stateDir, "leases", "control.json")
	if raw, err := os.ReadFile(ctrlPath); err == nil {
		if strings.Contains(strings.ToLower(string(raw)), "quiesc") {
			t.Fatalf("quiesce state must not be persisted to control.json, found: %s", string(raw))
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("unexpected error reading %s: %v", ctrlPath, err)
	}

	// 7. Disabling quiesce (enabled=false) immediately re-enables normal RPC handling.
	var offStatus contracts.QuiesceStatusV1
	if err := client.Call(ctx, contracts.MethodOperatorQuiesce, map[string]any{
		"enabled": false,
	}, &offStatus); err != nil {
		t.Fatalf("operator_quiesce(enabled=false) failed: %v", err)
	}
	if offStatus.Quiesced {
		t.Fatalf("expected QuiesceStatusV1.Quiesced=false after disable, got true (%+v)", offStatus)
	}

	statusResp = contracts.PoolStatusV1{}
	if err := client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{}, &statusResp); err != nil {
		t.Fatalf("status failed after disabling quiesce: %v", err)
	}
	if statusResp.Quiescing {
		t.Fatalf("expected PoolStatusV1.Quiescing=false after disable, got true")
	}

	if err := client.Call(ctx, contracts.MethodAcquire, contracts.AcquireRequest{
		Project: "acme/demo",
		Holder:  "agent-1",
	}, &acqResp); err != nil {
		t.Fatalf("acquire failed after disabling quiesce: %v", err)
	}
	if got := leaseMock.acquireCalls.Load(); got != 1 {
		t.Fatalf("expected Acquire handler to run once after disabling quiesce, got %d", got)
	}
}

func TestDaemonQuiesce_RPCMode_TTLAutoExpires(t *testing.T) {
	leaseMock := &quiesceFakeLeaseMgr{}
	handlers := &DaemonHandlers{
		Lease:    leaseMock,
		Operator: &quiesceFakeOpSvc{},
		SlotFS:   &quiesceFakeFS{},
		Project:  fakeProj{},
		Auth:     &fakeAuth{},
		Rescue:   fakeRescue{},
		StateDir: t.TempDir(),
	}
	sockPath := startTestIPCServer(t, handlers)
	client := operator.NewIPCClient(sockPath)
	client.SetRetryConfig(operator.RetryConfig{MaxElapsed: -1})
	ctx := context.Background()

	var qResp contracts.QuiesceStatusV1
	if err := client.Call(ctx, contracts.MethodOperatorQuiesce, map[string]any{
		"enabled": true,
		"mode":    "rpc",
		"ttl_sec": 1,
	}, &qResp); err != nil {
		t.Fatalf("operator_quiesce(ttl_sec=1) failed: %v", err)
	}
	if !qResp.Quiesced {
		t.Fatalf("expected Quiesced=true immediately after enabling, got false")
	}

	var acqResp contracts.AcquireResponse
	assertErrRestartingRetryable(t, "acquire while ttl active", client.Call(ctx, contracts.MethodAcquire, contracts.AcquireRequest{
		Project: "acme/demo",
		Holder:  "agent-1",
	}, &acqResp))

	deadline := time.Now().Add(3 * time.Second)
	for {
		var st contracts.PoolStatusV1
		if err := client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{}, &st); err != nil {
			t.Fatalf("status failed while waiting for ttl expiry: %v", err)
		}
		if !st.Quiescing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("quiesce did not auto-expire after ttl_sec=1")
		}
		time.Sleep(50 * time.Millisecond)
	}

	if err := client.Call(ctx, contracts.MethodAcquire, contracts.AcquireRequest{
		Project: "acme/demo",
		Holder:  "agent-1",
	}, &acqResp); err != nil {
		t.Fatalf("acquire failed after ttl auto-expiry: %v", err)
	}
	if got := leaseMock.acquireCalls.Load(); got != 1 {
		t.Fatalf("expected Acquire handler to be invoked after ttl expiry, got %d", got)
	}
}

func TestDaemonQuiesce_SlotsMode_BlocksNewAcquiresAllowsInFlightAndWaitsForNonParked(t *testing.T) {
	leaseMock := &quiesceFakeLeaseMgr{}
	fsMock := &quiesceFakeFS{}
	opMock := &quiesceFakeOpSvc{}
	opMock.setSlots([]contracts.SlotTelemetryV1{
		{SlotID: "slot-active", State: contracts.SlotStateActive},
		{SlotID: "slot-creating", State: contracts.SlotStateCreating},
		{SlotID: "slot-parked", State: contracts.SlotStateParked},
	})
	handlers := &DaemonHandlers{
		Lease:    leaseMock,
		Operator: opMock,
		SlotFS:   fsMock,
		Project:  fakeProj{},
		Auth:     &fakeAuth{},
		Rescue:   fakeRescue{},
		StateDir: t.TempDir(),
	}
	sockPath := startTestIPCServer(t, handlers)
	client := operator.NewIPCClient(sockPath)
	client.SetRetryConfig(operator.RetryConfig{MaxElapsed: -1})
	ctx := context.Background()

	// 1. Start slots-mode quiesce with wait=true; it must block while active/transitioning slots exist.
	type quiesceResult struct {
		status contracts.QuiesceStatusV1
		err    error
	}
	waitCh := make(chan quiesceResult, 1)
	go func() {
		var st contracts.QuiesceStatusV1
		err := client.Call(ctx, contracts.MethodOperatorQuiesce, map[string]any{
			"enabled":     true,
			"mode":        "slots",
			"wait":        true,
			"timeout_sec": 5,
			"ttl_sec":     30,
		}, &st)
		waitCh <- quiesceResult{status: st, err: err}
	}()

	select {
	case res := <-waitCh:
		t.Fatalf("slots quiesce(wait=true) returned while active/creating slots remained: status=%+v err=%v", res.status, res.err)
	case <-time.After(120 * time.Millisecond):
	}

	// 2. Rejects new acquire and resume with retryable ERR_RESTARTING without invoking handlers.
	var acqResp contracts.AcquireResponse
	assertErrRestartingRetryable(t, "acquire in slots mode", client.Call(ctx, contracts.MethodAcquire, contracts.AcquireRequest{
		Project: "acme/demo",
		Holder:  "agent-1",
	}, &acqResp))
	if got := leaseMock.acquireCalls.Load(); got != 0 {
		t.Fatalf("expected Acquire not invoked in slots quiesce mode, got %d", got)
	}

	var resResp contracts.ResumeResponse
	assertErrRestartingRetryable(t, "resume in slots mode", client.Call(ctx, contracts.MethodResume, contracts.ResumeRequest{
		SlotID: "slot-parked",
	}, &resResp))
	if got := leaseMock.resumeCalls.Load(); got != 0 {
		t.Fatalf("expected Resume not invoked in slots quiesce mode, got %d", got)
	}

	// 3. Allows exec, fs, park, and release to finish during slots mode.
	var execResp contracts.ExecResponse
	if err := client.Call(ctx, contracts.MethodExec, contracts.ExecRequest{
		SlotID:  "slot-active",
		Command: []string{"true"},
	}, &execResp); err != nil {
		t.Fatalf("exec must remain allowed in slots quiesce mode, got error: %v", err)
	}
	if got := leaseMock.execCalls.Load(); got != 1 {
		t.Fatalf("expected Exec to run once in slots quiesce mode, got %d", got)
	}

	var fsResp contracts.SlotFSResponse
	if err := client.Call(ctx, contracts.MethodFS, contracts.SlotFSRequest{
		Op:     contracts.FSOpRead,
		SlotID: "slot-active",
		Path:   "README.md",
	}, &fsResp); err != nil {
		t.Fatalf("fs must remain allowed in slots quiesce mode, got error: %v", err)
	}
	if got := fsMock.calls.Load(); got != 1 {
		t.Fatalf("expected SlotFS to run once in slots quiesce mode, got %d", got)
	}

	var parkResp contracts.ParkResponse
	if err := client.Call(ctx, contracts.MethodPark, contracts.ParkRequest{
		SlotID: "slot-active",
	}, &parkResp); err != nil {
		t.Fatalf("park must remain allowed in slots quiesce mode, got error: %v", err)
	}
	if got := leaseMock.parkCalls.Load(); got != 1 {
		t.Fatalf("expected Park to run once in slots quiesce mode, got %d", got)
	}

	var relResp contracts.ReleaseResponse
	if err := client.Call(ctx, contracts.MethodRelease, contracts.ReleaseRequest{
		SlotID: "slot-active",
	}, &relResp); err != nil {
		t.Fatalf("release must remain allowed in slots quiesce mode, got error: %v", err)
	}
	if got := leaseMock.releaseCalls.Load(); got != 1 {
		t.Fatalf("expected Release to run once in slots quiesce mode, got %d", got)
	}

	// 4. Transition active -> parked, leaving creating still in flight: wait=true must stay blocked.
	opMock.setSlots([]contracts.SlotTelemetryV1{
		{SlotID: "slot-active", State: contracts.SlotStateParked},
		{SlotID: "slot-creating", State: contracts.SlotStateCreating},
		{SlotID: "slot-parked", State: contracts.SlotStateParked},
	})
	select {
	case res := <-waitCh:
		t.Fatalf("slots quiesce(wait=true) returned while creating slot remained: status=%+v err=%v", res.status, res.err)
	case <-time.After(120 * time.Millisecond):
	}

	// 5. Transition creating -> parked so only parked slots remain: wait=true must unblock.
	opMock.setSlots([]contracts.SlotTelemetryV1{
		{SlotID: "slot-active", State: contracts.SlotStateParked},
		{SlotID: "slot-creating", State: contracts.SlotStateParked},
		{SlotID: "slot-parked", State: contracts.SlotStateParked},
	})
	select {
	case res := <-waitCh:
		if res.err != nil {
			t.Fatalf("slots quiesce(wait=true) failed: %v", res.err)
		}
		if !res.status.Quiesced {
			t.Fatalf("expected QuiesceStatusV1.Quiesced=true, got false (%+v)", res.status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slots quiesce(wait=true) to unblock when only parked slots remain")
	}
}

func TestCLIQuiesce_NonTTYAndValidation(t *testing.T) {
	origTTY := hasOwnerTTY
	defer func() { hasOwnerTTY = origTTY }()
	hasOwnerTTY = func() bool { return false }

	ctx := context.Background()

	// 1. Top-level `quiesce --mode rpc --wait --timeout 5s --ttl 30s --json` succeeds without TTY.
	client := &recordingQuiesceClient{
		resp: contracts.QuiesceStatusV1{
			Quiesced:     true,
			InFlightRPCs: 0,
		},
	}
	var out, errOut bytes.Buffer
	code, err := runCLIWithClient(ctx, []string{
		"quiesce", "--mode", "rpc", "--wait", "--timeout", "5s", "--ttl", "30s", "--json",
	}, client, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("quiesce without TTY failed: code=%d err=%v stderr=%s", code, err, errOut.String())
	}
	if client.method != contracts.MethodOperatorQuiesce {
		t.Fatalf("expected IPC method %q, got %q", contracts.MethodOperatorQuiesce, client.method)
	}
	var sent map[string]any
	if uErr := json.Unmarshal(client.rawReq, &sent); uErr != nil {
		t.Fatalf("unmarshal recorded quiesce request: %v", uErr)
	}
	if sent["enabled"] != true {
		t.Fatalf("expected enabled=true, got %#v", sent["enabled"])
	}
	if sent["mode"] != "rpc" {
		t.Fatalf("expected mode=rpc, got %#v", sent["mode"])
	}
	if sent["wait"] != true {
		t.Fatalf("expected wait=true, got %#v", sent["wait"])
	}
	if sent["timeout_sec"] != float64(5) {
		t.Fatalf("expected timeout_sec=5, got %#v", sent["timeout_sec"])
	}
	if sent["ttl_sec"] != float64(30) {
		t.Fatalf("expected ttl_sec=30, got %#v", sent["ttl_sec"])
	}
	var parsedOut contracts.QuiesceStatusV1
	if uErr := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &parsedOut); uErr != nil {
		t.Fatalf("expected valid QuiesceStatusV1 JSON on stdout, got %q (err=%v)", out.String(), uErr)
	}
	if !parsedOut.Quiesced || parsedOut.InFlightRPCs != 0 {
		t.Fatalf("unexpected stdout QuiesceStatusV1: %+v", parsedOut)
	}

	// 2. `operator quiesce --off --json` succeeds without TTY.
	clientOff := &recordingQuiesceClient{
		resp: contracts.QuiesceStatusV1{
			Quiesced:     false,
			InFlightRPCs: 0,
		},
	}
	out.Reset()
	errOut.Reset()
	code, err = runCLIWithClient(ctx, []string{
		"operator", "quiesce", "--off", "--json",
	}, clientOff, strings.NewReader(""), &out, &errOut)
	if err != nil || code != 0 {
		t.Fatalf("operator quiesce --off without TTY failed: code=%d err=%v stderr=%s", code, err, errOut.String())
	}
	if clientOff.method != contracts.MethodOperatorQuiesce {
		t.Fatalf("expected IPC method %q, got %q", contracts.MethodOperatorQuiesce, clientOff.method)
	}
	var sentOff map[string]any
	if uErr := json.Unmarshal(clientOff.rawReq, &sentOff); uErr != nil {
		t.Fatalf("unmarshal recorded operator quiesce --off request: %v", uErr)
	}
	if enabledVal, ok := sentOff["enabled"]; ok && enabledVal != false {
		t.Fatalf("expected enabled=false (or omitted false), got %#v", enabledVal)
	}

	// 3. Invalid --mode returns ERR_INVALID_ARGUMENT for both `quiesce` and `operator quiesce`.
	for _, args := range [][]string{
		{"quiesce", "--mode", "invalid", "--json"},
		{"operator", "quiesce", "--mode", "bogus", "--json"},
	} {
		badClient := &recordingQuiesceClient{}
		out.Reset()
		errOut.Reset()
		code, err = runCLIWithClient(ctx, args, badClient, strings.NewReader(""), &out, &errOut)
		if code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("args=%v: expected ErrInvalidArgument, got code=%d err=%v", args, code, err)
		}
		if badClient.calls != 0 {
			t.Fatalf("args=%v: expected 0 IPC calls on invalid --mode, got %d", args, badClient.calls)
		}
	}
}
