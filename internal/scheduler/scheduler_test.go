package scheduler

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type fakeMemReader struct {
	used atomic.Int64
}

func (f *fakeMemReader) ReadPoolUsedBytes(_ context.Context) (int64, error) {
	return f.used.Load(), nil
}

func TestValidateSlotPeakExceedsPool(t *testing.T) {
	s := New(Config{
		PoolLimitBytes: 4 * 1024,
		CgroupRoot:     t.TempDir(),
	})

	if err := s.ValidateSlotPeak(4 * 1024); err != nil {
		t.Fatalf("expected exact pool limit to pass, got %v", err)
	}

	err := s.ValidateSlotPeak(4*1024 + 1)
	if !contracts.IsCode(err, contracts.ErrSlotExceedsPoolRAM) {
		t.Fatalf("expected %s, got %v", contracts.ErrSlotExceedsPoolRAM, err)
	}

	_, err = s.AdmitExec(context.Background(), "slot-big", 5*1024)
	if !contracts.IsCode(err, contracts.ErrSlotExceedsPoolRAM) {
		t.Fatalf("AdmitExec expected %s, got %v", contracts.ErrSlotExceedsPoolRAM, err)
	}
}

func TestSameSlotRefcountingWithoutDoubleCounting(t *testing.T) {
	mr := &fakeMemReader{}
	s := New(Config{
		PoolLimitBytes: 1000,
		PollInterval:   10 * time.Millisecond,
		CgroupRoot:     t.TempDir(),
		MemReader:      mr,
	})

	ctx := context.Background()
	rel1, err := s.AdmitExec(ctx, "slot-1", 600)
	if err != nil {
		t.Fatalf("first AdmitExec failed: %v", err)
	}
	rel2, err := s.AdmitExec(ctx, "slot-1", 600)
	if err != nil {
		t.Fatalf("second same-slot AdmitExec failed: %v", err)
	}

	snap, depth, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}
	if snap.AdmittedPeakBytes != 600 || snap.PoolUsedBytes != 600 || depth != 0 {
		t.Fatalf("unexpected snapshot: %+v depth=%d", snap, depth)
	}

	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		rel3, err := s.AdmitExec(ctx, "slot-2", 500)
		if err != nil {
			t.Errorf("slot-2 AdmitExec failed: %v", err)
			return
		}
		rel3()
	}()

	time.Sleep(25 * time.Millisecond)
	_, depth, _ = s.Snapshot(ctx)
	if depth != 1 {
		t.Fatalf("expected queue depth 1 while slot-1 active, got %d", depth)
	}

	rel1()
	select {
	case <-waitDone:
		t.Fatal("slot-2 admitted before all same-slot refs released")
	case <-time.After(25 * time.Millisecond):
	}

	rel2()
	rel2()

	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("slot-2 was not woken after final release")
	}
}

func TestIdleOvercommitAndLiveCgroupWakeup(t *testing.T) {
	cgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cgDir, "memory.current"), []byte("900\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cgDir, "memory.stat"), []byte("anon 700\ninactive_file 200\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := New(Config{
		PoolLimitBytes: 1000,
		PollInterval:   15 * time.Millisecond,
		CgroupRoot:     cgDir,
	})

	admitted := make(chan func(), 1)
	go func() {
		rel, err := s.AdmitExec(context.Background(), "slot-1", 500)
		if err != nil {
			t.Errorf("AdmitExec failed: %v", err)
			return
		}
		admitted <- rel
	}()

	select {
	case <-admitted:
		t.Fatal("admitted despite live cgroup memory exceeding budget")
	case <-time.After(40 * time.Millisecond):
	}

	if err := os.WriteFile(filepath.Join(cgDir, "memory.current"), []byte("500\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	select {
	case rel := <-admitted:
		rel()
	case <-time.After(2 * time.Second):
		t.Fatal("did not admit after cgroup usage dropped")
	}
}

func TestAdmitExecContextCancelAndFIFO(t *testing.T) {
	mr := &fakeMemReader{}
	s := New(Config{
		PoolLimitBytes: 1000,
		PollInterval:   50 * time.Millisecond,
		CgroupRoot:     t.TempDir(),
		MemReader:      mr,
	})

	rel1, err := s.AdmitExec(context.Background(), "slot-hold", 800)
	if err != nil {
		t.Fatal(err)
	}
	defer rel1()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	_, err = s.AdmitExec(ctx, "slot-wait", 400)
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected wrapped context.DeadlineExceeded, got %v", err)
	}
	if !contracts.IsCode(err, contracts.ErrTimeout) {
		t.Fatalf("expected %s, got %v", contracts.ErrTimeout, err)
	}

	_, depth, _ := s.Snapshot(context.Background())
	if depth != 0 {
		t.Fatalf("expected waiter to be removed on cancel, depth=%d", depth)
	}
}

func TestEnsurePoolCgroupWritesMemoryHigh(t *testing.T) {
	cgDir := filepath.Join(t.TempDir(), "pool")
	s := New(Config{
		PoolLimitBytes:  10000,
		MemoryHighRatio: 0.85,
		CgroupRoot:      cgDir,
	})

	if err := s.EnsurePoolCgroup(context.Background()); err != nil {
		t.Fatalf("EnsurePoolCgroup failed: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(cgDir, "memory.high"))
	if err != nil {
		t.Fatalf("read memory.high: %v", err)
	}
	if strings.TrimSpace(string(got)) != "8500" {
		t.Fatalf("expected memory.high=8500, got %q", string(got))
	}
}

func TestConcurrentAdmissionRace(t *testing.T) {
	mr := &fakeMemReader{}
	s := New(Config{
		PoolLimitBytes: 1000,
		PollInterval:   5 * time.Millisecond,
		CgroupRoot:     t.TempDir(),
		MemReader:      mr,
	})

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			slotID := "slot-" + string(rune('a'+(id%4)))
			rel, err := s.AdmitExec(context.Background(), slotID, 300)
			if err != nil {
				t.Errorf("AdmitExec %s failed: %v", slotID, err)
				return
			}
			snap, _, _ := s.Snapshot(context.Background())
			if snap.AdmittedPeakBytes > 1000 {
				t.Errorf("admitted peak exceeded pool limit: %d", snap.AdmittedPeakBytes)
			}
			time.Sleep(5 * time.Millisecond)
			rel()
		}(i)
	}
	wg.Wait()

	snap, depth, _ := s.Snapshot(context.Background())
	if snap.AdmittedPeakBytes != 0 || depth != 0 {
		t.Fatalf("expected clean state after all releases, got %+v depth=%d", snap, depth)
	}
}

func TestParseProcMeminfo(t *testing.T) {
	raw := `MemTotal:       16384000 kB
MemFree:         1000000 kB
MemAvailable:    6000000 kB
Buffers:          200000 kB
Cached:          4000000 kB
`
	info, err := ParseProcMeminfo(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if info.MemTotalBytes != 16384000*1024 {
		t.Fatalf("unexpected MemTotalBytes: %d", info.MemTotalBytes)
	}
	if info.UsedBytes() != (16384000-6000000)*1024 {
		t.Fatalf("unexpected UsedBytes: %d", info.UsedBytes())
	}
}

func TestParseCPULimitAndValidateSlotCPU(t *testing.T) {
	if v, err := ParseCPULimit(""); err != nil || v != 0 {
		t.Fatalf("expected (0, nil) for empty string, got (%v, %v)", v, err)
	}
	if v, err := ParseCPULimit("  2.5 "); err != nil || v != 2.5 {
		t.Fatalf("expected (2.5, nil), got (%v, %v)", v, err)
	}
	if v, err := ParseCPULimit("0.01"); err != nil || v != 0.01 {
		t.Fatalf("expected (0.01, nil), got (%v, %v)", v, err)
	}
	for _, bad := range []string{"abc", "0", "-1", "0.005", "1e14", "1000001", "NaN", "Inf", "-Inf"} {
		if _, err := ParseCPULimit(bad); err == nil {
			t.Fatalf("expected ParseCPULimit(%q) to fail", bad)
		}
	}

	s := New(Config{
		PoolLimitBytes: 10000,
		PoolCPULimit:   4.0,
		CgroupRoot:     t.TempDir(),
	})
	if s.PoolCPULimit() != 4.0 {
		t.Fatalf("expected PoolCPULimit=4.0, got %v", s.PoolCPULimit())
	}
	if err := s.ValidateSlotCPU(0); err != nil {
		t.Fatalf("expected 0 CPUs to pass, got %v", err)
	}
	if err := s.ValidateSlotCPU(4.0); err != nil {
		t.Fatalf("expected exact pool CPU limit to pass, got %v", err)
	}
	err := s.ValidateSlotCPU(4.1)
	if !contracts.IsCode(err, contracts.ErrSlotExceedsPoolCPU) {
		t.Fatalf("expected %s, got %v", contracts.ErrSlotExceedsPoolCPU, err)
	}
	if ee, ok := contracts.AsEngineError(err); !ok || !strings.Contains(ee.Hint, "POOL_CPU_LIMIT") {
		t.Fatalf("expected POOL_CPU_LIMIT hint, got %+v", ee)
	}
	for _, badVal := range []float64{-1, math.NaN(), math.Inf(1)} {
		if err := s.ValidateSlotCPU(badVal); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for %v, got %v", badVal, err)
		}
	}

	sUnlimited := New(Config{PoolLimitBytes: 10000, CgroupRoot: t.TempDir()})
	if err := sUnlimited.ValidateSlotCPU(128); err != nil {
		t.Fatalf("expected unlimited PoolCPULimit=0 to allow 128 CPUs, got %v", err)
	}
}

func TestEnsurePoolCgroupWritesCPUMax(t *testing.T) {
	cgDir := filepath.Join(t.TempDir(), "pool-cpu")
	s := New(Config{
		PoolLimitBytes:  10000,
		PoolCPULimit:    2.5,
		MemoryHighRatio: 0.85,
		CgroupRoot:      cgDir,
	})
	if err := s.EnsurePoolCgroup(context.Background()); err != nil {
		t.Fatalf("EnsurePoolCgroup failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(cgDir, "cpu.max"))
	if err != nil {
		t.Fatalf("read cpu.max: %v", err)
	}
	if strings.TrimSpace(string(got)) != "250000 100000" {
		t.Fatalf("expected cpu.max='250000 100000', got %q", string(got))
	}

	cgDirFrac := filepath.Join(t.TempDir(), "pool-cpu-frac")
	sFrac := New(Config{
		PoolLimitBytes:  10000,
		PoolCPULimit:    0.29,
		MemoryHighRatio: 0.85,
		CgroupRoot:      cgDirFrac,
	})
	if err := sFrac.EnsurePoolCgroup(context.Background()); err != nil {
		t.Fatalf("EnsurePoolCgroup 0.29 failed: %v", err)
	}
	gotFrac, err := os.ReadFile(filepath.Join(cgDirFrac, "cpu.max"))
	if err != nil {
		t.Fatalf("read cpu.max (0.29): %v", err)
	}
	if strings.TrimSpace(string(gotFrac)) != "29000 100000" {
		t.Fatalf("expected cpu.max='29000 100000', got %q", string(gotFrac))
	}

	cgDirUnlim := filepath.Join(t.TempDir(), "pool-nocpu")
	sUnlim := New(Config{
		PoolLimitBytes:  10000,
		MemoryHighRatio: 0.85,
		CgroupRoot:      cgDirUnlim,
	})
	if err := sUnlim.EnsurePoolCgroup(context.Background()); err != nil {
		t.Fatalf("EnsurePoolCgroup unlimited failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cgDirUnlim, "cpu.max")); !os.IsNotExist(err) {
		t.Fatalf("expected cpu.max not to be written when PoolCPULimit==0, err=%v", err)
	}
}

func TestReadCgroupMemoryPeakAndOOMKills(t *testing.T) {
	cgRoot := t.TempDir()
	ctrID := "abcdef1234567890"
	ctrDir := filepath.Join(cgRoot, "docker-"+ctrID+".scope")
	if err := os.MkdirAll(ctrDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctrDir, "memory.peak"), []byte("3221225472\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctrDir, "memory.events"), []byte("low 0\nhigh 1\nmax 2\noom 1\noom_kill 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	resolved := ResolveContainerCgroupDir(cgRoot, "", ctrID)
	if resolved != ctrDir {
		t.Fatalf("ResolveContainerCgroupDir = %q, want %q", resolved, ctrDir)
	}
	peak, ok, err := ReadCgroupMemoryPeak(resolved)
	if err != nil || !ok || peak != 3221225472 {
		t.Fatalf("ReadCgroupMemoryPeak = (%d, %v, %v), want (3221225472, true, nil)", peak, ok, err)
	}
	kills, ok, err := ReadCgroupOOMKills(resolved)
	if err != nil || !ok || kills != 3 {
		t.Fatalf("ReadCgroupOOMKills = (%d, %v, %v), want (3, true, nil)", kills, ok, err)
	}
}

func TestEnsurePoolCgroupEnablesSubtreeControllers(t *testing.T) {
	parentDir := t.TempDir()
	subtreeFile := filepath.Join(parentDir, "cgroup.subtree_control")
	if err := os.WriteFile(subtreeFile, []byte("pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cgDir := filepath.Join(parentDir, "agent-devcontainer")
	s := New(Config{
		PoolLimitBytes:  10000,
		PoolCPULimit:    4.0,
		MemoryHighRatio: 0.85,
		CgroupRoot:      cgDir,
	})
	if err := s.EnsurePoolCgroup(context.Background()); err != nil {
		t.Fatalf("EnsurePoolCgroup failed: %v", err)
	}
	gotSubtree, err := os.ReadFile(subtreeFile)
	if err != nil {
		t.Fatal(err)
	}
	// Last write enables +cpu (after +memory).
	if strings.TrimSpace(string(gotSubtree)) != "+cpu" {
		t.Fatalf("expected subtree_control to receive +cpu, got %q", string(gotSubtree))
	}
	if _, err := os.Stat(filepath.Join(cgDir, "memory.high")); err != nil {
		t.Fatalf("expected memory.high to exist: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cgDir, "cpu.max")); err != nil {
		t.Fatalf("expected cpu.max to exist: %v", err)
	}
}

func TestCheckCgroupV2(t *testing.T) {
	// 1. Missing cgroup.controllers
	baseEmpty := t.TempDir()
	status, _, hint := CheckCgroupV2(baseEmpty, filepath.Join(baseEmpty, "agent-devcontainer"), false)
	if status != "warn" || hint == "" {
		t.Fatalf("expected warn with hint when controllers missing, got status=%q hint=%q", status, hint)
	}

	// 2. cgroup.controllers missing memory
	baseNoMem := t.TempDir()
	if err := os.WriteFile(filepath.Join(baseNoMem, "cgroup.controllers"), []byte("cpu pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, _, _ = CheckCgroupV2(baseNoMem, filepath.Join(baseNoMem, "agent-devcontainer"), false)
	if status != "warn" {
		t.Fatalf("expected warn when memory controller missing, got %q", status)
	}

	// 3. cgroup.controllers has memory, but pool cgroup directory does not exist (false-ok regression)
	baseMissingPool := t.TempDir()
	if err := os.WriteFile(filepath.Join(baseMissingPool, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, msg, hint := CheckCgroupV2(baseMissingPool, filepath.Join(baseMissingPool, "agent-devcontainer"), false)
	if status != "warn" || !strings.Contains(hint, "cgroup: host") {
		t.Fatalf("expected warn with actionable compose hint when pool dir missing, got status=%q msg=%q hint=%q", status, msg, hint)
	}

	// 4. Pool dir exists, but memory.high is missing
	poolDir := filepath.Join(baseMissingPool, "agent-devcontainer")
	if err := os.MkdirAll(poolDir, 0o755); err != nil {
		t.Fatal(err)
	}
	status, _, hint = CheckCgroupV2(baseMissingPool, poolDir, false)
	if status != "warn" || !strings.Contains(hint, "cgroup.subtree_control") {
		t.Fatalf("expected warn when memory.high missing, got status=%q hint=%q", status, hint)
	}

	// 5. memory.high exists and is writable -> ok (when CPU not required)
	if err := os.WriteFile(filepath.Join(poolDir, "memory.high"), []byte("8500\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, _, _ = CheckCgroupV2(baseMissingPool, poolDir, false)
	if status != "ok" {
		t.Fatalf("expected ok when memory.high writable, got %q", status)
	}

	// 6. CPU required but cpu.max missing -> warn
	status, _, hint = CheckCgroupV2(baseMissingPool, poolDir, true)
	if status != "warn" || !strings.Contains(hint, "+cpu") {
		t.Fatalf("expected warn when cpu.max missing with requireCPU=true, got status=%q hint=%q", status, hint)
	}

	// 7. cpu.max writable -> ok
	if err := os.WriteFile(filepath.Join(poolDir, "cpu.max"), []byte("200000 100000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, _, _ = CheckCgroupV2(baseMissingPool, poolDir, true)
	if status != "ok" {
		t.Fatalf("expected ok when memory.high and cpu.max writable, got %q", status)
	}
}
