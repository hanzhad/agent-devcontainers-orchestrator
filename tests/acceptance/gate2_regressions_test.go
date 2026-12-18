package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/config"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/lease"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/scheduler"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/validator"
)

// Regression tests for Gate 2 empirical findings.

func TestGate2Regression_ValidatorAndComposeBypass(t *testing.T) {
	ctx := context.Background()
	loader := config.NewLoader()
	val := validator.NewValidator()

	validateFiles := func(t *testing.T, dcJSON, composeYAML string) (*contracts.DiscoveredConfig, error) {
		t.Helper()
		dir := t.TempDir()
		agentDir := filepath.Join(dir, ".devcontainer", "agent-devcontainer")
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if composeYAML != "" {
			if err := os.WriteFile(filepath.Join(agentDir, "docker-compose.yml"), []byte(composeYAML), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(agentDir, "devcontainer.json"), []byte(dcJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		disc, err := loader.Discover(ctx, dir, "")
		if err != nil {
			return nil, err
		}
		_, err = val.ValidateStatic(ctx, disc)
		return disc, err
	}

	// BUG-3: runArgs container namespace sharing, volumes-from, uts=host, and attached -v/:/mnt
	for _, tc := range []struct {
		name string
		json string
	}{
		{"runArgs_network_container", `{"image":"alpine","runArgs":["--network=container:devcontainer-orchestrator"]}`},
		{"runArgs_net_container", `{"image":"alpine","runArgs":["--net=container:devcontainer-orchestrator"]}`},
		{"runArgs_pid_container", `{"image":"alpine","runArgs":["--pid=container:devcontainer-orchestrator"]}`},
		{"runArgs_ipc_container", `{"image":"alpine","runArgs":["--ipc=container:devcontainer-orchestrator"]}`},
		{"runArgs_volumes_from", `{"image":"alpine","runArgs":["--volumes-from=devcontainer-orchestrator"]}`},
		{"runArgs_uts_host", `{"image":"alpine","runArgs":["--uts=host"]}`},
		{"runArgs_short_v_attached", `{"image":"alpine","runArgs":["-v/:/mnt"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateFiles(t, tc.json, "")
			if !contracts.IsCode(err, contracts.ErrConfigValidation) {
				t.Fatalf("expected ERR_CONFIG_VALIDATION for %s (%s), got %v", tc.name, tc.json, err)
			}
		})
	}

	// BUG-4: inline JSON local feature path in map key
	t.Run("inline_local_feature_key", func(t *testing.T) {
		disc, err := loader.Discover(ctx, "", `{"image":"alpine","features":{"../evil-feature":{}}}`)
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		if _, err := val.ValidateStatic(ctx, disc); !contracts.IsCode(err, contracts.ErrConfigValidation) {
			t.Fatalf("expected ERR_CONFIG_VALIDATION for inline local feature key, got %v", err)
		}
	})

	// BUG-2: Compose YAML merge key (<<: *evil) and YAML sequence alias (*evilvols)
	t.Run("compose_yaml_merge_key_and_alias", func(t *testing.T) {
		dc := `{"dockerComposeFile":["docker-compose.yml"],"service":"app"}`
		mergeYAML := `x-evil: &evil
  privileged: true
  network_mode: host
  volumes:
    - /:/host
services:
  app:
    <<: *evil
    image: alpine
`
		if _, err := validateFiles(t, dc, mergeYAML); !contracts.IsCode(err, contracts.ErrConfigValidation) {
			t.Fatalf("expected ERR_CONFIG_VALIDATION for YAML merge key smuggling host mount/privileged, got %v", err)
		}

		aliasYAML := `x-vols: &evilvols
  - /:/host
services:
  app:
    image: alpine
    volumes: *evilvols
`
		if _, err := validateFiles(t, dc, aliasYAML); !contracts.IsCode(err, contracts.ErrConfigValidation) {
			t.Fatalf("expected ERR_CONFIG_VALIDATION for YAML alias smuggling host mount, got %v", err)
		}
	})

	// BUG-1: Compose custom bridge networks must not survive into sanitized compose output
	t.Run("compose_custom_networks_stripped", func(t *testing.T) {
		dc := `{"dockerComposeFile":["docker-compose.yml"],"service":"app"}`
		netYAML := `services:
  app:
    image: alpine
    networks:
      - internet
networks:
  internet:
    driver: bridge
`
		disc, err := validateFiles(t, dc, netYAML)
		if err != nil {
			// Also acceptable if validator rejects non-internal custom networks directly
			return
		}
		plan, gErr := loader.GenerateSlotConfig(ctx, disc, contracts.ComposeGenOptions{
			SlotID:      "slot-netcheck",
			StateDir:    t.TempDir(),
			NetworkName: "agent-slot-netcheck",
		})
		if gErr != nil {
			t.Fatalf("GenerateSlotConfig failed: %v", gErr)
		}
		raw, err := os.ReadFile(plan.SanitizedComposeFiles[0])
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "internet") {
			t.Fatalf("sanitized compose retained non-internal user network 'internet', bypassing internal:true sandbox:\n%s", string(raw))
		}
	})
}

func TestGate2Regression_WarmReuseVsFastClean(t *testing.T) {
	ctx := context.Background()
	projDir := t.TempDir()
	agentDir := filepath.Join(projDir, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "devcontainer.json"), []byte(`{"image":"alpine"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	slowResetStarted := make(chan struct{})
	allowResetFinish := make(chan struct{})
	var gate atomic.Bool

	mgr := lease.New(lease.Dependencies{
		StateDir:     t.TempDir(),
		IdleLimitSec: 1,
		GitOps: &gate2SlowGitOps{
			onReset: func() {
				if gate.Load() {
					close(slowResetStarted)
					<-allowResetFinish
				}
			},
		},
	})

	acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
		Project: projDir,
		Holder:  "alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Park(ctx, contracts.ParkRequest{SlotID: acq.SlotID, Holder: "alice"}); err != nil {
		t.Fatal(err)
	}

	time.Sleep(1100 * time.Millisecond)

	gate.Store(true)
	var reuseResp *contracts.AcquireResponse
	var reuseErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		reuseResp, reuseErr = mgr.Acquire(ctx, contracts.AcquireRequest{
			Project: projDir,
			Holder:  "alice",
		})
	}()

	<-slowResetStarted
	evicted, _ := mgr.RunFastCleanOnce(ctx)
	close(allowResetFinish)
	wg.Wait()

	if evicted != 0 {
		t.Fatalf("RunFastCleanOnce evicted %d slot while tryReuseWarmSlot was actively reusing %s", evicted, acq.SlotID)
	}
	if reuseErr != nil || reuseResp == nil || !reuseResp.Reused || reuseResp.SlotID != acq.SlotID {
		t.Fatalf("expected warm slot %s to be reused cleanly, got resp=%+v err=%v", acq.SlotID, reuseResp, reuseErr)
	}
}

func TestGate2Regression_SchedulerAndCallerLifeline(t *testing.T) {
	ctx := context.Background()

	// Scheduler concurrency: same-slot non-blocking vs distinct-slot FIFO + cancellation
	mem := &gate2MemReader{}
	sched := scheduler.New(scheduler.Config{
		PoolLimitBytes: 4000,
		PollInterval:   10 * time.Millisecond,
		MemReader:      mem,
	})
	if _, err := sched.AdmitExec(ctx, "oversized", 5000); !contracts.IsCode(err, contracts.ErrSlotExceedsPoolRAM) {
		t.Fatalf("expected ERR_SLOT_EXCEEDS_POOL_RAM, got %v", err)
	}
	relA, err := sched.AdmitExec(ctx, "slot-A", 2500)
	if err != nil {
		t.Fatal(err)
	}
	bDone := make(chan error, 1)
	go func() {
		relB, err := sched.AdmitExec(ctx, "slot-B", 2500)
		if err != nil {
			bDone <- err
			return
		}
		relB()
		bDone <- nil
	}()
	for i := 0; i < 50; i++ {
		if _, q, _ := sched.Snapshot(ctx); q == 1 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	var sameWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		sameWG.Add(1)
		go func() {
			defer sameWG.Done()
			r, e := sched.AdmitExec(ctx, "slot-A", 2500)
			if e != nil {
				t.Errorf("same-slot AdmitExec failed: %v", e)
				return
			}
			r()
		}()
	}
	sameWG.Wait()
	cCtx, cCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cCancel()
	if _, err := sched.AdmitExec(cCtx, "slot-C", 2500); !contracts.IsCode(err, contracts.ErrTimeout) {
		t.Fatalf("expected ERR_TIMEOUT on cancelled waiter, got %v", err)
	}
	relA()
	if err := <-bDone; err != nil {
		t.Fatalf("waiter B failed: %v", err)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// Real daemon Unix-socket Caller Lifeline disconnect during acquire --wait
	root := repoRootDir(t)
	orchestratorBin, _ := buildBinaries(t, root)
	base := t.TempDir()
	projectsRoot := filepath.Join(base, "projects")
	stateDir := filepath.Join(base, "state")
	volsDir := filepath.Join(base, "vols")
	sockPath := filepath.Join(base, "run", "orchestrator.sock")
	for _, d := range []string{projectsRoot, stateDir, volsDir} {
		_ = os.MkdirAll(d, 0o755)
	}
	shimDir := setupShims(t, orchestratorBin, volsDir)
	startDaemonProcess(t, orchestratorBin, projectsRoot, stateDir, sockPath, []string{
		"PATH=" + shimDir + ":" + os.Getenv("PATH"),
		"DOCKER_BIN=" + filepath.Join(shimDir, "docker"),
	})

	client := operator.NewIPCClient(sockPath)
	max1 := 1
	var qResp contracts.QuotaResponseV1
	if err := client.Call(ctx, contracts.MethodOperatorQuotaSet, contracts.OperatorQuotaRequest{
		HolderPrefix: "lifeline",
		MaxSlots:     &max1,
	}, &qResp); err != nil {
		t.Fatal(err)
	}
	var acq1 contracts.AcquireResponse
	if err := client.Call(ctx, contracts.MethodAcquire, contracts.AcquireRequest{
		Holder:     "lifeline/s1",
		InlineJSON: `{"image":"node:24.11-alpine3.22"}`,
	}, &acq1); err != nil {
		t.Fatal(err)
	}

	rawConn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	payloadBytes, _ := json.Marshal(contracts.AcquireRequest{
		Holder:     "lifeline/s2",
		Wait:       true,
		TimeoutSec: 30,
		InlineJSON: `{"image":"node:24.11-alpine3.22"}`,
	})
	reqLine, _ := json.Marshal(contracts.IPCRequest{
		Method:    contracts.MethodAcquire,
		RequestID: "wait-drop",
		Payload:   payloadBytes,
	})
	if _, err := rawConn.Write(append(reqLine, '\n')); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	_ = rawConn.Close()
	time.Sleep(150 * time.Millisecond)

	var relResp contracts.ReleaseResponse
	if err := client.Call(ctx, contracts.MethodRelease, contracts.ReleaseRequest{
		SlotID:  acq1.SlotID,
		Holder:  "lifeline/s1",
		Discard: true,
	}, &relResp); err != nil {
		t.Fatalf("release after waiter drop failed: %v", err)
	}
	var acq2 contracts.AcquireResponse
	if err := client.Call(ctx, contracts.MethodAcquire, contracts.AcquireRequest{
		Holder:     "lifeline/s3",
		InlineJSON: `{"image":"node:24.11-alpine3.22"}`,
	}, &acq2); err != nil {
		t.Fatalf("acquire after waiter drop failed: %v", err)
	}
	var pool contracts.PoolStatusV1
	if err := client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{}, &pool); err != nil {
		t.Fatal(err)
	}
	if len(pool.Slots) != 1 || pool.Slots[0].SlotID != acq2.SlotID {
		t.Fatalf("expected 1 live slot %s, got %+v", acq2.SlotID, pool.Slots)
	}
	_ = client.Call(ctx, contracts.MethodRelease, contracts.ReleaseRequest{
		SlotID:  acq2.SlotID,
		Holder:  "lifeline/s3",
		Discard: true,
	}, &relResp)
}

type gate2MemReader struct {
	used atomic.Int64
}

func (g *gate2MemReader) ReadPoolUsedBytes(context.Context) (int64, error) {
	return g.used.Load(), nil
}

type gate2SlowGitOps struct {
	onReset func()
}

func (g *gate2SlowGitOps) SetupSlotRepos(context.Context, string, string, []contracts.AdditionalRepoSpec, string) ([]contracts.RepoStatus, error) {
	return []contracts.RepoStatus{{Name: "app", Path: "/workspaces/app", Mode: contracts.RepoModeRW}}, nil
}
func (g *gate2SlowGitOps) InspectSlotRepos(context.Context, string, []contracts.RepoStatus, string) ([]contracts.RepoStatus, error) {
	return []contracts.RepoStatus{{Name: "app", Path: "/workspaces/app", Mode: contracts.RepoModeRW}}, nil
}
func (g *gate2SlowGitOps) ResetWarmSlot(context.Context, string, []contracts.RepoStatus) error {
	if g.onReset != nil {
		g.onReset()
	}
	return nil
}
func (g *gate2SlowGitOps) VerifyDelivered(context.Context, string, []contracts.RepoStatus, string) (bool, []contracts.RepoStatus, error) {
	return true, nil, nil
}
func (g *gate2SlowGitOps) DetectSquashMerge(context.Context, string, string, string, string) (bool, error) {
	return false, nil
}

var _ = fmt.Sprintf

func TestGate2Regression_MCPCrossHolderSlotFSMutationsBlocked(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stdio Unix socket acceptance test runs inside Linux container")
	}

	root := repoRootDir(t)
	orchestratorBin, agentMCPBin := buildBinaries(t, root)

	base := t.TempDir()
	projectsRoot := filepath.Join(base, "projects")
	stateDir := filepath.Join(base, "state")
	volsDir := filepath.Join(base, "vols")
	sockPath := filepath.Join(base, "run", "orchestrator.sock")
	for _, d := range []string{projectsRoot, stateDir, volsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	shimDir := setupShims(t, orchestratorBin, volsDir)
	startDaemonProcess(t, orchestratorBin, projectsRoot, stateDir, sockPath, []string{
		"PATH=" + shimDir + ":" + os.Getenv("PATH"),
		"DOCKER_BIN=" + filepath.Join(shimDir, "docker"),
	})

	teamA := startAgentMCPProc(t, agentMCPBin, sockPath, "--rw", "--holder-prefix", "team-a")
	_ = teamA.rpc(t, 1, "initialize", map[string]any{})
	acqTxt, isErr := teamA.callTool(t, 2, "acquire", map[string]any{
		"holder":      "chat-1",
		"session_id":  "team-a-sess",
		"inline_json": `{"image":"node:24.11-alpine3.22"}`,
	})
	if isErr {
		t.Fatalf("team-a acquire failed: %s", acqTxt)
	}
	var acq contracts.AcquireResponse
	if err := json.Unmarshal([]byte(acqTxt), &acq); err != nil || acq.SlotID == "" {
		t.Fatalf("decode team-a acquire: %v (%s)", err, acqTxt)
	}

	// Seed a file as team-a so edit has a valid expected_sha256 target
	txt, isErr := teamA.callTool(t, 3, "write", map[string]any{
		"slot_id":    acq.SlotID,
		"session_id": "team-a-sess",
		"path":       "owned.txt",
		"content":    "team-a-secret\n",
	})
	if isErr {
		t.Fatalf("team-a write failed: %s", txt)
	}
	var wResp contracts.SlotFSResponse
	_ = json.Unmarshal([]byte(txt), &wResp)

	teamB := startAgentMCPProc(t, agentMCPBin, sockPath, "--rw", "--holder-prefix", "team-b")
	_ = teamB.rpc(t, 1, "initialize", map[string]any{})

	for idx, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"write", map[string]any{"slot_id": acq.SlotID, "session_id": "team-b-sess", "path": "pwn.txt", "content": "x"}},
		{"edit", map[string]any{"slot_id": acq.SlotID, "session_id": "team-b-sess", "path": "owned.txt", "expected_sha256": wResp.SHA256, "target": "team-a-secret", "replacement": "team-b"}},
		{"put", map[string]any{"slot_id": acq.SlotID, "session_id": "team-b-sess", "path": "pwn.bin", "data_base64": "eHl6"}},
	} {
		errTxt, denied := teamB.callTool(t, 10+idx, tc.tool, tc.args)
		if !denied || !strings.Contains(errTxt, string(contracts.ErrHolderForbidden)) {
			t.Fatalf("team-b %s on team-a slot %s expected ERR_HOLDER_FORBIDDEN, got denied=%v txt=%s", tc.tool, acq.SlotID, denied, errTxt)
		}
	}

	_, _ = teamA.callTool(t, 99, "release", map[string]any{"slot_id": acq.SlotID, "holder": "chat-1", "session_id": "team-a-sess", "discard": true})
}
