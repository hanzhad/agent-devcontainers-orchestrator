package main

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/cache"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/lease"
)

type recordingLeaseMgr struct {
	mu          sync.Mutex
	events      *[]string
	acquireErr  error
	resumeErr   error
	releaseErr  error
	reconcileFn func() error
}

func (f *recordingLeaseMgr) record(ev string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.events != nil {
		*f.events = append(*f.events, ev)
	}
}

func (f *recordingLeaseMgr) ReconcileStartup(context.Context) error {
	f.record("reconcile-startup")
	if f.reconcileFn != nil {
		return f.reconcileFn()
	}
	return nil
}

func (f *recordingLeaseMgr) Acquire(_ context.Context, req contracts.AcquireRequest) (*contracts.AcquireResponse, error) {
	f.record("acquire")
	if f.acquireErr != nil {
		return nil, f.acquireErr
	}
	return &contracts.AcquireResponse{SlotID: "slot-1", Holder: req.Holder, State: contracts.SlotStateActive}, nil
}

func (f *recordingLeaseMgr) Release(_ context.Context, req contracts.ReleaseRequest) (*contracts.ReleaseResponse, error) {
	f.record("release")
	if f.releaseErr != nil {
		return nil, f.releaseErr
	}
	return &contracts.ReleaseResponse{SlotID: req.SlotID, State: contracts.SlotStateRemoved, Released: true}, nil
}

func (f *recordingLeaseMgr) Park(_ context.Context, req contracts.ParkRequest) (*contracts.ParkResponse, error) {
	return &contracts.ParkResponse{SlotID: req.SlotID, State: contracts.SlotStateParked}, nil
}

func (f *recordingLeaseMgr) Resume(_ context.Context, req contracts.ResumeRequest) (*contracts.ResumeResponse, error) {
	f.record("resume")
	if f.resumeErr != nil {
		return nil, f.resumeErr
	}
	return &contracts.ResumeResponse{
		AcquireResponse: contracts.AcquireResponse{SlotID: req.Target, Holder: req.Holder, State: contracts.SlotStateActive},
	}, nil
}

func (f *recordingLeaseMgr) Renew(_ context.Context, req contracts.RenewRequest) (*contracts.RenewResponse, error) {
	f.record("renew")
	return &contracts.RenewResponse{SlotID: req.SlotID, State: contracts.SlotStateActive, SlotClass: contracts.SlotClassDedicated}, nil
}

func (f *recordingLeaseMgr) Exec(_ context.Context, req contracts.ExecRequest) (*contracts.ExecResponse, error) {
	return &contracts.ExecResponse{SlotID: req.SlotID}, nil
}

func (f *recordingLeaseMgr) LeaseCheck(_ context.Context, req contracts.LeaseCheckRequest) (*contracts.LeaseCheckResponse, error) {
	return &contracts.LeaseCheckResponse{Valid: true, SlotID: req.SlotID, State: contracts.SlotStateActive}, nil
}

type recordingCachePruner struct {
	mu     sync.Mutex
	events *[]string
}

func (f *recordingCachePruner) record(ev string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.events != nil {
		*f.events = append(*f.events, ev)
	}
}

func (f *recordingCachePruner) DiscoverCacheVolumes(_ context.Context, _ []*contracts.DevcontainerConfig) ([]string, error) {
	f.record("discover-cache-volumes")
	return nil, nil
}
func (f *recordingCachePruner) TriggerAsync(context.Context) {
	f.record("trigger-async")
}
func (f *recordingCachePruner) PruneNow(context.Context) (contracts.CachePruneResponseV1, error) {
	return contracts.CachePruneResponseV1{}, nil
}
func (f *recordingCachePruner) Telemetry(context.Context) (contracts.CacheTelemetryV1, error) {
	return contracts.CacheTelemetryV1{}, nil
}

func TestBuildDaemonHandlers_WiresInstanceIDDockerBinAndProtectedSlots(t *testing.T) {
	stateDir := t.TempDir()
	projectsRoot := t.TempDir()
	customDocker := filepath.Join(t.TempDir(), "custom-docker.sh")
	dockerLog := filepath.Join(t.TempDir(), "docker.log")
	script := "#!/bin/sh\necho \"$@\" >> \"" + dockerLog + "\"\nexit 0\n"
	if err := os.WriteFile(customDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	h, err := buildDaemonHandlers(daemonRuntimeConfig{
		StateDir:     stateDir,
		ProjectsRoot: projectsRoot,
		DockerBin:    customDocker,
		EngineImage:  "test:local",
	})
	if err != nil {
		t.Fatalf("buildDaemonHandlers failed: %v", err)
	}

	wantInstID := contracts.ResolveInstanceID("", stateDir)
	cacheMgr, ok := h.Cache.(*cache.Manager)
	if !ok {
		t.Fatalf("expected h.Cache to be *cache.Manager, got %T", h.Cache)
	}
	if got := cacheMgr.InstanceID(); got != wantInstID {
		t.Fatalf("cacheMgr.InstanceID() = %q, want %q", got, wantInstID)
	}

	// Verify lease.Manager received custom DockerBin by running ReconcileStartup.
	if err := h.Lease.ReconcileStartup(context.Background()); err != nil {
		t.Fatalf("ReconcileStartup failed: %v", err)
	}
	if _, err := os.Stat(dockerLog); err != nil {
		t.Fatalf("expected leaseMgr to invoke custom DockerBin %q during ReconcileStartup: %v", customDocker, err)
	}

	// Verify wiring.go passes InstanceID: instID to cache, devcontainer, gateway, and lease,
	// DockerBin: cfg.DockerBin to lease, and wires SetProtectedSlotsProvider -> leaseMgr.ProtectedSlotIDs.
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "wiring.go", nil, 0)
	if err != nil {
		t.Fatalf("parse wiring.go: %v", err)
	}

	foundInstanceID := map[string]bool{}
	foundLeaseDockerBin := false
	foundSetProtectedProvider := false
	foundProtectedSlotIDsCall := false

	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}

		if sel.Sel.Name == "New" && len(call.Args) == 1 {
			if comp, ok := call.Args[0].(*ast.CompositeLit); ok {
				for _, elt := range comp.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					key, ok := kv.Key.(*ast.Ident)
					if !ok {
						continue
					}
					valIdent, isIdent := kv.Value.(*ast.Ident)
					if key.Name == "InstanceID" && isIdent && valIdent.Name == "instID" {
						foundInstanceID[ident.Name] = true
					}
					if ident.Name == "lease" && key.Name == "DockerBin" {
						if vSel, ok := kv.Value.(*ast.SelectorExpr); ok && vSel.Sel.Name == "DockerBin" {
							foundLeaseDockerBin = true
						}
					}
				}
			}
		}

		if sel.Sel.Name == "SetProtectedSlotsProvider" {
			foundSetProtectedProvider = true
			ast.Inspect(call, func(inner ast.Node) bool {
				if innerSel, ok := inner.(*ast.SelectorExpr); ok && innerSel.Sel.Name == "ProtectedSlotIDs" {
					foundProtectedSlotIDsCall = true
				}
				return true
			})
		}
		return true
	})

	for _, pkg := range []string{"cache", "devcontainer", "gateway", "lease"} {
		if !foundInstanceID[pkg] {
			t.Errorf("wiring.go: expected %s.New config to pass InstanceID: instID", pkg)
		}
	}
	if !foundLeaseDockerBin {
		t.Errorf("wiring.go: expected lease.New Dependencies to pass DockerBin: cfg.DockerBin")
	}
	if !foundSetProtectedProvider || !foundProtectedSlotIDsCall {
		t.Errorf("wiring.go: expected cacheMgr.SetProtectedSlotsProvider calling leaseMgr.ProtectedSlotIDs() (set=%v, call=%v)",
			foundSetProtectedProvider, foundProtectedSlotIDsCall)
	}
	if _, ok := h.Lease.(*lease.Manager); !ok {
		t.Fatalf("expected h.Lease to be *lease.Manager, got %T", h.Lease)
	}
}

func TestDispatchIPC_AcquireAndResumeTriggerCacheAfterSuccessOnly(t *testing.T) {
	cases := []struct {
		name      string
		method    string
		payload   any
		leaseErr  error
		wantOrder []string
	}{
		{
			name:      "acquire success triggers cache after acquire",
			method:    contracts.MethodAcquire,
			payload:   contracts.AcquireRequest{Holder: "h1", Project: "owner/repo"},
			wantOrder: []string{"acquire", "trigger-async"},
		},
		{
			name:      "acquire error does not trigger cache",
			method:    contracts.MethodAcquire,
			payload:   contracts.AcquireRequest{Holder: "h1", Project: "owner/repo"},
			leaseErr:  errors.New("acquire boom"),
			wantOrder: []string{"acquire"},
		},
		{
			name:      "resume success triggers cache after resume",
			method:    contracts.MethodResume,
			payload:   contracts.ResumeRequest{Holder: "h1", Target: "slot-1"},
			wantOrder: []string{"resume", "trigger-async"},
		},
		{
			name:      "resume error does not trigger cache",
			method:    contracts.MethodResume,
			payload:   contracts.ResumeRequest{Holder: "h1", Target: "slot-1"},
			leaseErr:  errors.New("resume boom"),
			wantOrder: []string{"resume"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var events []string
			lm := &recordingLeaseMgr{events: &events}
			if tc.method == contracts.MethodAcquire {
				lm.acquireErr = tc.leaseErr
			} else if tc.method == contracts.MethodResume {
				lm.resumeErr = tc.leaseErr
			}
			h := &DaemonHandlers{
				Lease: lm,
				Cache: &recordingCachePruner{events: &events},
			}
			raw, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatal(err)
			}
			_, callErr := dispatchIPC(context.Background(), context.Background(), h, contracts.IPCRequest{
				Method:  tc.method,
				Payload: raw,
			})
			if tc.leaseErr != nil && callErr == nil {
				t.Fatalf("expected error %v, got nil", tc.leaseErr)
			}
			if tc.leaseErr == nil && callErr != nil {
				t.Fatalf("unexpected error: %v", callErr)
			}
			if !reflect.DeepEqual(events, tc.wantOrder) {
				t.Fatalf("events = %v, want %v", events, tc.wantOrder)
			}
		})
	}
}

func TestRunDaemonWithHandlers_TriggersCacheOnceAfterStartupReconcileAndDiscover(t *testing.T) {
	stateDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stateDir, "labels"), 0o755); err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("", "ado-s4-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sockDir)
	sockPath := filepath.Join(sockDir, "o.sock")

	var events []string
	lm := &recordingLeaseMgr{events: &events}
	cp := &recordingCachePruner{events: &events}

	h := &DaemonHandlers{
		Lease:        lm,
		Cache:        cp,
		ConfigLoader: &fakeConfigLoaderForTest{},
		StateDir:     stateDir,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- runDaemonWithHandlers(ctx, sockPath, h)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		select {
		case err := <-doneCh:
			t.Fatalf("runDaemonWithHandlers exited before socket ready: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("timed out waiting for daemon socket")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("runDaemonWithHandlers failed: %v", err)
	}

	lm.mu.Lock()
	got := append([]string(nil), events...)
	lm.mu.Unlock()

	recIdx := slices.Index(got, "reconcile-startup")
	trigIdx := slices.Index(got, "trigger-async")
	if recIdx < 0 {
		t.Fatalf("expected reconcile-startup event, got %v", got)
	}
	if trigIdx < 0 {
		t.Fatalf("expected trigger-async right after ReconcileStartup + discoverProjectCacheVolumes, got %v", got)
	}
	if trigIdx <= recIdx {
		t.Fatalf("expected trigger-async after reconcile-startup, got %v", got)
	}
	if gotCount := countOccurrences(got, "trigger-async"); gotCount != 1 {
		t.Fatalf("expected trigger-async exactly once on startup, got %d in %v", gotCount, got)
	}
}

type fakeConfigLoaderForTest struct{}

func (fakeConfigLoaderForTest) Discover(_ context.Context, _ string, _ string) (*contracts.DiscoveredConfig, error) {
	return &contracts.DiscoveredConfig{}, nil
}
func (fakeConfigLoaderForTest) GenerateSlotConfig(_ context.Context, _ *contracts.DiscoveredConfig, _ contracts.ComposeGenOptions) (*contracts.SanitizedComposePlan, error) {
	return &contracts.SanitizedComposePlan{}, nil
}

func countOccurrences(items []string, target string) int {
	n := 0
	for _, item := range items {
		if item == target {
			n++
		}
	}
	return n
}
