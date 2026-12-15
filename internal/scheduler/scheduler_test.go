package scheduler

import (
	"context"
	"errors"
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
