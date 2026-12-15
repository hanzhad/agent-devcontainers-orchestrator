package cache

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type recordedCall struct {
	name string
	args []string
}

type mockRunner struct {
	mu       sync.Mutex
	calls    []recordedCall
	systemDF string
	slotVols string
	runHook  func(name string, args []string) (string, string, error)
}

func (m *mockRunner) Run(_ context.Context, name string, args ...string) (string, string, error) {
	m.mu.Lock()
	m.calls = append(m.calls, recordedCall{name: name, args: append([]string(nil), args...)})
	hook := m.runHook
	df := m.systemDF
	sv := m.slotVols
	m.mu.Unlock()

	if hook != nil {
		return hook(name, args)
	}
	joined := strings.Join(args, " ")
	if strings.HasPrefix(joined, "volume ls") {
		return sv, "", nil
	}
	if strings.HasPrefix(joined, "system df") {
		return df, "", nil
	}
	if strings.HasPrefix(joined, "run --rm --network none") {
		return `{"reclaimed_bytes":1024,"remaining_bytes":2048}`, "", nil
	}
	return "", "", nil
}

func TestDiscoverCacheVolumesFiltering(t *testing.T) {
	runner := &mockRunner{
		slotVols: "slot-labeled-vol\n",
	}
	mgr := New(Config{
		Runner: runner,
	})

	configs := []*contracts.DevcontainerConfig{
		{
			Mounts: []contracts.MountSpec{
				{Type: "volume", Source: "npm-cache", Target: "/root/.npm"},
				{Type: "volume", Source: "go-mod-cache", Target: "/go/pkg/mod"},
				{Type: "volume", Source: "postgres-data", Target: "/var/lib/postgresql/data"},
				{Type: "volume", Source: "ws-vol-1", Target: "/workspaces"},
				{Type: "volume", Source: "ws-vol-2", Target: "/workspaces/repo"},
				{Type: "volume", Source: "slot-labeled-vol", Target: "/cache/slot"},
				{Type: "bind", Source: "/host/bad", Target: "/bad"},
				{Type: "tmpfs", Source: "", Target: "/tmp"},
			},
			Customizations: &contracts.Customizations{
				AgentDevcontainer: &contracts.AgentDevcontainerCustomizations{
					DataVolumes: []string{"postgres-data"},
				},
			},
		},
		{
			Mounts: []contracts.MountSpec{
				{Type: "volume", Source: "npm-cache", Target: "/root/.npm"},
				{Type: "volume", Source: "pip-cache", Target: "/root/.cache/pip"},
			},
		},
	}

	vols, err := mgr.DiscoverCacheVolumes(context.Background(), configs)
	if err != nil {
		t.Fatalf("DiscoverCacheVolumes failed: %v", err)
	}

	want := []string{"go-mod-cache", "npm-cache", "pip-cache"}
	if !slices.Equal(vols, want) {
		t.Fatalf("got volumes %v, want %v", vols, want)
	}
}

func TestPruneDirectoryLRUAndOneHourProtection(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()

	old1 := filepath.Join(dir, "old1.bin")
	old2 := filepath.Join(dir, "sub", "old2.bin")
	recent := filepath.Join(dir, "recent.bin")
	if err := os.MkdirAll(filepath.Dir(old2), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(old1, make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old2, make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recent, make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}

	// Set old1 oldest (5h ago), old2 older (2h ago), recent protected (30m ago).
	tOld1 := now.Add(-5 * time.Hour)
	tOld2 := now.Add(-2 * time.Hour)
	tRecent := now.Add(-30 * time.Minute)
	if err := os.Chtimes(old1, tOld1, tOld1); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old2, tOld2, tOld2); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(recent, tRecent, tRecent); err != nil {
		t.Fatal(err)
	}

	// Limit 150 bytes: total is 300. Should delete old1 (100 bytes), leaving 200 > 150,
	// then delete old2 (100 bytes), leaving 100 <= 150.
	reclaimed, remaining, err := PruneDirectoryStats(dir, 150, now)
	if err != nil {
		t.Fatalf("PruneDirectoryStats failed: %v", err)
	}
	if reclaimed != 200 || remaining != 100 {
		t.Fatalf("expected reclaimed=200 remaining=100, got reclaimed=%d remaining=%d", reclaimed, remaining)
	}
	if _, err := os.Stat(old1); !os.IsNotExist(err) {
		t.Fatalf("expected old1 to be deleted")
	}
	if _, err := os.Stat(old2); !os.IsNotExist(err) {
		t.Fatalf("expected old2 to be deleted")
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("expected recent file to be preserved: %v", err)
	}

	// Even if limit is 0, a file newer than 1 hour must strictly NOT be deleted.
	reclaimed2, err := PruneDirectory(dir, 0, now)
	if err != nil {
		t.Fatalf("second PruneDirectory failed: %v", err)
	}
	if reclaimed2 != 0 {
		t.Fatalf("expected 0 reclaimed under 1h protection, got %d", reclaimed2)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatalf("recent file under 1h protection was deleted: %v", err)
	}
}

func TestPruneDirectoryUsesMaxAtimeMtime(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	p := filepath.Join(dir, "recent-atime.bin")
	if err := os.WriteFile(p, make([]byte, 128), 0o644); err != nil {
		t.Fatal(err)
	}

	// mtime is 3 hours old, but atime is 10 minutes ago -> max(atime, mtime) < 1h old!
	if err := os.Chtimes(p, now.Add(-10*time.Minute), now.Add(-3*time.Hour)); err != nil {
		t.Fatal(err)
	}

	reclaimed, err := PruneDirectory(dir, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if reclaimed != 0 {
		t.Fatalf("expected recent atime to protect file from pruning, reclaimed=%d", reclaimed)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("file with recent atime should exist: %v", err)
	}
}

func TestTriggerAsyncSingleFlightAndBuildKitPrune(t *testing.T) {
	var runCount atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 1)

	runner := &mockRunner{
		runHook: func(name string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			if strings.HasPrefix(joined, "volume ls") {
				return "", "", nil
			}
			if strings.HasPrefix(joined, "system df") {
				return "{\"Type\":\"Images\",\"Size\":\"15GB\"}\n{\"Type\":\"Build Cache\",\"Size\":\"10GB\"}\n", "", nil
			}
			if strings.HasPrefix(joined, "run --rm --network none") {
				runCount.Add(1)
				select {
				case started <- struct{}{}:
				default:
				}
				<-gate
				return `{"reclaimed_bytes":512,"remaining_bytes":1024}`, "", nil
			}
			return "", "", nil
		},
	}

	mgr := New(Config{
		CacheMaxGB:    1,
		BuildKitMaxGB: 20, // 25GB > 20GB -> should also run image prune
		EngineImage:   "devcontainer-orchestrator:test",
		Runner:        runner,
	})

	_, err := mgr.DiscoverCacheVolumes(context.Background(), []*contracts.DevcontainerConfig{
		{Mounts: []contracts.MountSpec{{Type: "volume", Source: "shared-npm", Target: "/root/.npm"}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Trigger multiple async prunes concurrently; single-flight guard must coalesce them.
	mgr.TriggerAsync(context.Background())
	<-started
	mgr.TriggerAsync(context.Background())
	mgr.TriggerAsync(context.Background())
	close(gate)
	mgr.WaitAsync()

	if got := runCount.Load(); got != 1 {
		t.Fatalf("expected coalesced single-flight prune count=1, got %d", got)
	}

	// Verify helper container (--rm --network none), builder prune, and image prune ran.
	runner.mu.Lock()
	calls := append([]recordedCall(nil), runner.calls...)
	runner.mu.Unlock()
	var sawHelper, sawBuilderPrune, sawImagePrune bool
	for _, c := range calls {
		cmd := strings.Join(c.args, " ")
		if strings.Contains(cmd, "--rm --network none") && strings.Contains(cmd, "shared-npm:/cache") && strings.Contains(cmd, "cache-prune-helper") {
			sawHelper = true
		}
		if strings.Contains(cmd, "builder prune") && strings.Contains(cmd, "until=1h") && strings.Contains(cmd, "--keep-storage") {
			sawBuilderPrune = true
		}
		if strings.Contains(cmd, "image prune") && strings.Contains(cmd, "until=1h") {
			sawImagePrune = true
		}
	}
	if !sawHelper || !sawBuilderPrune || !sawImagePrune {
		t.Fatalf("missing expected prune commands: helper=%v builder=%v image=%v calls=%+v", sawHelper, sawBuilderPrune, sawImagePrune, calls)
	}

	tel, err := mgr.Telemetry(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tel.VolumesBytes != 1024 || tel.BuildKitBytes <= 0 {
		t.Fatalf("unexpected telemetry: %+v", tel)
	}
}
