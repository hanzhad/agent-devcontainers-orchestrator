package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"text/template"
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

// --- Issue #56 Slice 3 tests: Orphan Image & Volume GC ---

type fakeImage struct {
	ID          string
	Repository  string
	Tag         string
	Digest      string
	RepoDigests []string
	Created     string
	Labels      map[string]string
}

type fakeVolume struct {
	Name      string
	CreatedAt string
	Labels    map[string]string
}

type fakeContainer struct {
	ID          string
	Image       string
	ConfigImage string
	Labels      map[string]string
	MountNames  []string
}

type fakeDockerWorld struct {
	mu sync.Mutex

	images     []fakeImage
	volumes    []fakeVolume
	containers []fakeContainer

	systemDF string

	removedImages  []string
	removedVolumes []string
	events         []string

	imageLSArgs    []string
	imageRmArgs    [][]string
	volumeRmArgs   [][]string
	psAErr         error
	imageInspErr   func(ids []string) (stdout, stderr string, err error)
	volumeInspErr  func(names []string) (stdout, stderr string, err error)
	containInspErr func(ids []string) (stdout, stderr string, err error)
	onHelperRun    func() (string, string, error)
}

func formatValue(tmplStr string, obj any) string {
	if tmplStr == "" || strings.Contains(tmplStr, "json .") {
		b, _ := json.Marshal(obj)
		return string(b)
	}
	fm := template.FuncMap{
		"json": func(v any) string {
			b, _ := json.Marshal(v)
			return string(b)
		},
	}
	tpl, err := template.New("f").Funcs(fm).Parse(tmplStr)
	if err != nil {
		b, _ := json.Marshal(obj)
		return string(b)
	}
	var buf bytes.Buffer
	if err := tpl.Execute(&buf, obj); err != nil {
		b, _ := json.Marshal(obj)
		return string(b)
	}
	return buf.String()
}

func flagValue(args []string, flag string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == flag && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(args[i], flag+"=") {
			return strings.TrimPrefix(args[i], flag+"=")
		}
	}
	return ""
}

func nonFlagArgsAfter(args []string, start int) []string {
	var out []string
	for i := start; i < len(args); i++ {
		a := args[i]
		if a == "--format" || a == "-f" || a == "--filter" || a == "--type" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		out = append(out, a)
	}
	return out
}

func (w *fakeDockerWorld) runner() CommandRunner {
	return &mockRunner{
		runHook: func(_ string, args []string) (string, string, error) {
			return w.handle(args)
		},
	}
}

func (w *fakeDockerWorld) handle(args []string) (string, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	joined := strings.Join(args, " ")
	w.events = append(w.events, joined)
	fmtStr := flagValue(args, "--format")

	if len(args) >= 2 && args[0] == "image" && args[1] == "ls" {
		w.imageLSArgs = append([]string(nil), args...)
		var lines []string
		for _, img := range w.images {
			row := map[string]any{
				"ID":         img.ID,
				"Repository": img.Repository,
				"Tag":        img.Tag,
				"Digest":     img.Digest,
				"CreatedAt":  img.Created,
			}
			lines = append(lines, formatValue(fmtStr, row))
		}
		return strings.Join(lines, "\n") + "\n", "", nil
	}

	if len(args) >= 2 && args[0] == "image" && args[1] == "inspect" {
		ids := nonFlagArgsAfter(args, 2)
		if w.imageInspErr != nil {
			if out, se, err := w.imageInspErr(ids); err != nil {
				return out, se, err
			}
		}
		return w.inspectImages(ids, fmtStr)
	}

	if len(args) >= 2 && args[0] == "image" && args[1] == "rm" {
		w.imageRmArgs = append(w.imageRmArgs, append([]string(nil), args...))
		refs := nonFlagArgsAfter(args, 2)
		w.removedImages = append(w.removedImages, refs...)
		return "", "", nil
	}

	if len(args) >= 2 && args[0] == "volume" && args[1] == "ls" {
		filter := flagValue(args, "--filter")
		var lines []string
		for _, v := range w.volumes {
			if strings.HasPrefix(filter, "label=") {
				key := strings.TrimPrefix(filter, "label=")
				if val, hasEq := strings.CutPrefix(key, ""); hasEq {
					if k, expected, ok := strings.Cut(val, "="); ok {
						if v.Labels[k] != expected {
							continue
						}
					} else if _, exists := v.Labels[k]; !exists {
						continue
					}
				}
			}
			if fmtStr == "" {
				lines = append(lines, v.Name)
				continue
			}
			row := map[string]any{
				"Name":   v.Name,
				"Labels": formatLabels(v.Labels),
			}
			lines = append(lines, formatValue(fmtStr, row))
		}
		return strings.Join(lines, "\n") + "\n", "", nil
	}

	if len(args) >= 2 && args[0] == "volume" && args[1] == "inspect" {
		names := nonFlagArgsAfter(args, 2)
		if w.volumeInspErr != nil {
			if out, se, err := w.volumeInspErr(names); err != nil {
				return out, se, err
			}
		}
		return w.inspectVolumes(names, fmtStr)
	}

	if len(args) >= 2 && args[0] == "volume" && args[1] == "rm" {
		w.volumeRmArgs = append(w.volumeRmArgs, append([]string(nil), args...))
		names := nonFlagArgsAfter(args, 2)
		w.removedVolumes = append(w.removedVolumes, names...)
		return "", "", nil
	}

	if len(args) >= 1 && args[0] == "ps" {
		if w.psAErr != nil {
			return "", "daemon unreachable", w.psAErr
		}
		var lines []string
		for _, c := range w.containers {
			lines = append(lines, c.ID)
		}
		return strings.Join(lines, "\n") + "\n", "", nil
	}

	if len(args) >= 1 && args[0] == "inspect" {
		ids := nonFlagArgsAfter(args, 1)
		if w.containInspErr != nil {
			if out, se, err := w.containInspErr(ids); err != nil {
				return out, se, err
			}
		}
		return w.inspectContainers(ids, fmtStr)
	}

	if len(args) >= 2 && args[0] == "container" && args[1] == "inspect" {
		ids := nonFlagArgsAfter(args, 2)
		if w.containInspErr != nil {
			if out, se, err := w.containInspErr(ids); err != nil {
				return out, se, err
			}
		}
		return w.inspectContainers(ids, fmtStr)
	}

	if strings.HasPrefix(joined, "system df") {
		if w.systemDF != "" {
			return w.systemDF, "", nil
		}
		return "{\"Type\":\"Images\",\"Size\":\"1GB\"}\n{\"Type\":\"Build Cache\",\"Size\":\"1GB\"}\n", "", nil
	}

	if strings.HasPrefix(joined, "run --rm --network none") {
		if w.onHelperRun != nil {
			w.mu.Unlock()
			out, se, err := w.onHelperRun()
			w.mu.Lock()
			return out, se, err
		}
		return `{"reclaimed_bytes":1024,"remaining_bytes":2048}`, "", nil
	}

	return "", "", nil
}

func formatLabels(labels map[string]string) string {
	var parts []string
	for k, v := range labels {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, ",")
}

func (w *fakeDockerWorld) inspectImages(ids []string, fmtStr string) (string, string, error) {
	var arr []map[string]any
	var lines []string
	var missing []string
	for _, id := range ids {
		found := false
		for _, img := range w.images {
			ref := img.Repository + ":" + img.Tag
			if img.ID == id || ref == id {
				repoDigests := img.RepoDigests
				if repoDigests == nil {
					repoDigests = []string{}
				}
				obj := map[string]any{
					"Id":          img.ID,
					"RepoTags":    []string{ref},
					"RepoDigests": repoDigests,
					"Created":     img.Created,
					"Config": map[string]any{
						"Labels": img.Labels,
					},
				}
				arr = append(arr, obj)
				lines = append(lines, formatValue(fmtStr, obj))
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, fmt.Sprintf("Error: No such image: %s", id))
		}
	}
	var stdout string
	if fmtStr != "" {
		stdout = strings.Join(lines, "\n") + "\n"
	} else {
		b, _ := json.Marshal(arr)
		stdout = string(b)
	}
	if len(missing) > 0 {
		return stdout, strings.Join(missing, "\n"), errors.New("exit status 1")
	}
	return stdout, "", nil
}

func (w *fakeDockerWorld) inspectVolumes(names []string, fmtStr string) (string, string, error) {
	var arr []map[string]any
	var lines []string
	var missing []string
	for _, name := range names {
		found := false
		for _, v := range w.volumes {
			if v.Name == name {
				obj := map[string]any{
					"Name":      v.Name,
					"CreatedAt": v.CreatedAt,
					"Labels":    v.Labels,
				}
				arr = append(arr, obj)
				lines = append(lines, formatValue(fmtStr, obj))
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, fmt.Sprintf("Error: No such volume: %s", name))
		}
	}
	var stdout string
	if fmtStr != "" {
		stdout = strings.Join(lines, "\n") + "\n"
	} else {
		b, _ := json.Marshal(arr)
		stdout = string(b)
	}
	if len(missing) > 0 {
		return stdout, strings.Join(missing, "\n"), errors.New("exit status 1")
	}
	return stdout, "", nil
}

func (w *fakeDockerWorld) inspectContainers(ids []string, fmtStr string) (string, string, error) {
	var arr []map[string]any
	var lines []string
	var missing []string
	for _, id := range ids {
		found := false
		for _, c := range w.containers {
			if c.ID == id {
				var mounts []map[string]any
				for _, m := range c.MountNames {
					mounts = append(mounts, map[string]any{
						"Type": "volume",
						"Name": m,
					})
				}
				obj := map[string]any{
					"Id":    c.ID,
					"Image": c.Image,
					"Config": map[string]any{
						"Image":  c.ConfigImage,
						"Labels": c.Labels,
					},
					"Mounts": mounts,
				}
				arr = append(arr, obj)
				lines = append(lines, formatValue(fmtStr, obj))
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, fmt.Sprintf("Error: No such object: %s", id))
		}
	}
	var stdout string
	if fmtStr != "" {
		stdout = strings.Join(lines, "\n") + "\n"
	} else {
		b, _ := json.Marshal(arr)
		stdout = string(b)
	}
	if len(missing) > 0 {
		return stdout, strings.Join(missing, "\n"), errors.New("exit status 1")
	}
	return stdout, "", nil
}

func TestConfigInstanceIDAndProtectedSlotsProvider(t *testing.T) {
	if defaultBuildKitMaxGB != 20.0 {
		t.Fatalf("defaultBuildKitMaxGB must stay 20.0, got %v", defaultBuildKitMaxGB)
	}

	now := time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)
	var firstCalled, secondCalled atomic.Int32

	var firstProvider ProtectedSlotsProvider = func(_ context.Context) (map[string]struct{}, error) {
		firstCalled.Add(1)
		return map[string]struct{}{}, nil
	}
	var secondProvider ProtectedSlotsProvider = func(_ context.Context) (map[string]struct{}, error) {
		secondCalled.Add(1)
		return map[string]struct{}{}, nil
	}

	world := &fakeDockerWorld{}
	mgr := New(Config{
		InstanceID:        "inst-1",
		ProtectedSlots:    firstProvider,
		OrphanGraceWindow: 15 * time.Minute,
		DockerCmdTimeout:  15 * time.Second,
		PruneCmdTimeout:   90 * time.Second,
		Now:               func() time.Time { return now },
		Runner:            world.runner(),
	})

	if got := mgr.InstanceID(); got != "inst-1" {
		t.Fatalf("expected InstanceID inst-1, got %q", got)
	}
	mgr.SetInstanceID("inst-2")
	if got := mgr.InstanceID(); got != "inst-2" {
		t.Fatalf("expected InstanceID inst-2 after SetInstanceID, got %q", got)
	}

	if _, err := mgr.PruneNow(context.Background()); err != nil {
		t.Fatalf("first PruneNow failed: %v", err)
	}
	if firstCalled.Load() != 1 || secondCalled.Load() != 0 {
		t.Fatalf("expected first provider called once, got first=%d second=%d", firstCalled.Load(), secondCalled.Load())
	}

	mgr.SetProtectedSlotsProvider(secondProvider)
	if _, err := mgr.PruneNow(context.Background()); err != nil {
		t.Fatalf("second PruneNow failed: %v", err)
	}
	if firstCalled.Load() != 1 || secondCalled.Load() != 1 {
		t.Fatalf("expected second provider called after SetProtectedSlotsProvider, got first=%d second=%d", firstCalled.Load(), secondCalled.Load())
	}
}

func TestExecutePruneDecoupledOrderAndBuildKitLimit(t *testing.T) {
	if defaultBuildKitMaxGB != 20.0 {
		t.Fatalf("defaultBuildKitMaxGB must stay 20.0, got %v", defaultBuildKitMaxGB)
	}

	now := time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)
	old := now.Add(-15 * time.Minute).Format(time.RFC3339)

	world := &fakeDockerWorld{
		systemDF: "{\"Type\":\"Images\",\"Size\":\"1GB\"}\n{\"Type\":\"Build Cache\",\"Size\":\"1GB\"}\n",
		images: []fakeImage{
			{
				ID:         "sha256:dead0001",
				Repository: "vsc-slot-dead-0123456789ab",
				Tag:        "latest",
				Digest:     "<none>",
				Created:    old,
				Labels:     map[string]string{"ado.instance": "inst-a"},
			},
		},
		volumes: []fakeVolume{
			{
				Name:      "ado-ws-slot-dead",
				CreatedAt: old,
				Labels:    map[string]string{"agent-devcontainer.slot": "slot-dead", "ado.instance": "inst-a"},
			},
		},
	}

	mgr := New(Config{
		InstanceID:     "inst-a",
		CacheMaxGB:     1,
		BuildKitMaxGB:  20,
		ProtectedSlots: func(_ context.Context) (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		Now:            func() time.Time { return now },
		Runner:         world.runner(),
	})

	if _, err := mgr.DiscoverCacheVolumes(context.Background(), []*contracts.DevcontainerConfig{
		{Mounts: []contracts.MountSpec{{Type: "volume", Source: "shared-npm", Target: "/root/.npm"}}},
	}); err != nil {
		t.Fatal(err)
	}

	resp, err := mgr.PruneNow(context.Background())
	if err != nil {
		t.Fatalf("PruneNow failed: %v", err)
	}
	if !resp.Completed || resp.OrphanImagesRemoved != 1 || resp.OrphanVolumesRemoved != 1 {
		t.Fatalf("unexpected PruneNow response: %+v", resp)
	}

	world.mu.Lock()
	events := append([]string(nil), world.events...)
	imgRmArgs := append([][]string(nil), world.imageRmArgs...)
	volRmArgs := append([][]string(nil), world.volumeRmArgs...)
	world.mu.Unlock()

	var helperIdx, imgRmIdx, volRmIdx, builderIdx = -1, -1, -1, -1
	var sawImagePrune bool
	for i, ev := range events {
		switch {
		case helperIdx < 0 && strings.Contains(ev, "cache-prune-helper"):
			helperIdx = i
		case imgRmIdx < 0 && strings.HasPrefix(ev, "image rm "):
			imgRmIdx = i
		case volRmIdx < 0 && strings.HasPrefix(ev, "volume rm "):
			volRmIdx = i
		case builderIdx < 0 && strings.HasPrefix(ev, "builder prune"):
			builderIdx = i
		case strings.HasPrefix(ev, "image prune"):
			sawImagePrune = true
		}
	}
	if helperIdx < 0 || imgRmIdx < 0 || volRmIdx < 0 || builderIdx < 0 {
		t.Fatalf("missing stage in events: helper=%d imgRm=%d volRm=%d builder=%d events=%v", helperIdx, imgRmIdx, volRmIdx, builderIdx, events)
	}
	if !(helperIdx < imgRmIdx && imgRmIdx < volRmIdx && volRmIdx < builderIdx) {
		t.Fatalf("expected 4-stage order helper < image rm < volume rm < builder prune, got helper=%d imgRm=%d volRm=%d builder=%d", helperIdx, imgRmIdx, volRmIdx, builderIdx)
	}
	if sawImagePrune {
		t.Fatalf("docker image prune should not run when bkUsage <= bkLimitBytes")
	}
	for _, a := range imgRmArgs {
		if slices.Contains(a, "-f") || slices.Contains(a, "--force") {
			t.Fatalf("docker image rm must not pass -f/--force: %v", a)
		}
	}
	for _, a := range volRmArgs {
		if slices.Contains(a, "-f") || slices.Contains(a, "--force") {
			t.Fatalf("docker volume rm must not pass -f/--force: %v", a)
		}
	}

	tel, err := mgr.Telemetry(context.Background())
	if err != nil {
		t.Fatalf("Telemetry failed: %v", err)
	}
	if tel.OrphanImagesPrunedLast != 1 || tel.OrphanVolumesPrunedLast != 1 ||
		tel.OrphanImagesPrunedTotal != 1 || tel.OrphanVolumesPrunedTotal != 1 ||
		tel.LastOrphanGCAt == nil || tel.LastOrphanGCError != "" {
		t.Fatalf("unexpected orphan GC telemetry after first prune: %+v", tel)
	}

	// Simulate removed resources and run a second prune to verify last vs total telemetry.
	world.mu.Lock()
	world.images = nil
	world.volumes = nil
	world.mu.Unlock()

	if _, err := mgr.PruneNow(context.Background()); err != nil {
		t.Fatalf("second PruneNow failed: %v", err)
	}
	tel2, err := mgr.Telemetry(context.Background())
	if err != nil {
		t.Fatalf("second Telemetry failed: %v", err)
	}
	if tel2.OrphanImagesPrunedLast != 0 || tel2.OrphanVolumesPrunedLast != 0 ||
		tel2.OrphanImagesPrunedTotal != 1 || tel2.OrphanVolumesPrunedTotal != 1 ||
		tel2.LastOrphanGCAt == nil || tel2.LastOrphanGCError != "" {
		t.Fatalf("unexpected orphan GC telemetry after second prune: %+v", tel2)
	}
}

func TestOrphanGCTOCTOUSafeScanOrder(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)
	old := now.Add(-15 * time.Minute).Format(time.RFC3339)

	world := &fakeDockerWorld{
		images: []fakeImage{
			{
				ID:         "sha256:scan01",
				Repository: "vsc-slot-scan-0123456789ab",
				Tag:        "latest",
				Digest:     "<none>",
				Created:    old,
			},
		},
		volumes: []fakeVolume{
			{
				Name:      "ado-ws-slot-scan",
				CreatedAt: old,
				Labels:    map[string]string{"agent-devcontainer.slot": "slot-scan"},
			},
		},
		containers: []fakeContainer{
			{
				ID:    "cid-active-1",
				Image: "sha256:other",
			},
		},
	}

	var providerIdx = -1
	mgr := New(Config{
		InstanceID: "inst-a",
		Now:        func() time.Time { return now },
		Runner:     world.runner(),
		ProtectedSlots: func(_ context.Context) (map[string]struct{}, error) {
			world.mu.Lock()
			providerIdx = len(world.events)
			world.events = append(world.events, "PROVIDER_CALL")
			world.mu.Unlock()
			return map[string]struct{}{}, nil
		},
	})

	if _, err := mgr.PruneNow(context.Background()); err != nil {
		t.Fatalf("PruneNow failed: %v", err)
	}

	world.mu.Lock()
	events := append([]string(nil), world.events...)
	world.mu.Unlock()

	if providerIdx < 0 {
		t.Fatalf("provider was never called")
	}

	var sawImageLS, sawVolumeLS, sawPsA, sawImgInspect, sawVolInspect, sawImgRm, sawVolRm bool
	for i, ev := range events {
		if i < providerIdx {
			switch {
			case strings.HasPrefix(ev, "image ls"):
				sawImageLS = true
			case strings.HasPrefix(ev, "volume ls"):
				sawVolumeLS = true
			case strings.HasPrefix(ev, "ps "):
				sawPsA = true
			case strings.HasPrefix(ev, "image inspect"):
				sawImgInspect = true
			case strings.HasPrefix(ev, "volume inspect"):
				sawVolInspect = true
			case strings.HasPrefix(ev, "image rm "), strings.HasPrefix(ev, "volume rm "):
				t.Fatalf("TOCTOU violation: %q ran before provider(ctx) at index %d (provider=%d)", ev, i, providerIdx)
			}
		} else if i > providerIdx {
			if strings.HasPrefix(ev, "image rm ") {
				sawImgRm = true
			}
			if strings.HasPrefix(ev, "volume rm ") {
				sawVolRm = true
			}
		}
	}

	if !sawImageLS || !sawVolumeLS || !sawPsA || !sawImgInspect || !sawVolInspect {
		t.Fatalf("expected Docker discovery (image ls, volume ls, ps -a, image inspect, volume inspect) before provider(ctx); got imageLS=%v volLS=%v psA=%v imgInsp=%v volInsp=%v events=%v",
			sawImageLS, sawVolumeLS, sawPsA, sawImgInspect, sawVolInspect, events)
	}
	if !sawImgRm || !sawVolRm {
		t.Fatalf("expected image rm and volume rm after provider(ctx); got imgRm=%v volRm=%v events=%v", sawImgRm, sawVolRm, events)
	}
}

func TestOrphanGCFailClosedBehavior(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)
	old := now.Add(-15 * time.Minute).Format(time.RFC3339)

	t.Run("NilProvider", func(t *testing.T) {
		world := &fakeDockerWorld{
			images: []fakeImage{
				{ID: "sha256:aaa", Repository: "vsc-slot-nil-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			},
			volumes: []fakeVolume{
				{Name: "ado-ws-slot-nil", CreatedAt: old},
			},
		}
		mgr := New(Config{
			InstanceID: "inst-a",
			Now:        func() time.Time { return now },
			Runner:     world.runner(),
		})
		resp, err := mgr.PruneNow(context.Background())
		if err != nil {
			t.Fatalf("expected nil error when provider is nil, got %v", err)
		}
		if resp.OrphanImagesRemoved != 0 || resp.OrphanVolumesRemoved != 0 {
			t.Fatalf("expected 0 orphans removed when provider is nil, got %+v", resp)
		}
		world.mu.Lock()
		events := append([]string(nil), world.events...)
		world.mu.Unlock()
		var sawBuilderPrune bool
		for _, ev := range events {
			if strings.HasPrefix(ev, "image ls") || strings.HasPrefix(ev, "image rm") || strings.HasPrefix(ev, "volume rm") {
				t.Fatalf("expected orphan GC skipped cleanly when provider is nil, saw %q", ev)
			}
			if strings.HasPrefix(ev, "builder prune") {
				sawBuilderPrune = true
			}
		}
		if !sawBuilderPrune {
			t.Fatalf("expected builder prune to still run when provider is nil")
		}
		tel, _ := mgr.Telemetry(context.Background())
		if tel.LastOrphanGCError != "" {
			t.Fatalf("expected empty LastOrphanGCError for nil provider, got %q", tel.LastOrphanGCError)
		}
	})

	t.Run("ProviderError", func(t *testing.T) {
		world := &fakeDockerWorld{
			images: []fakeImage{
				{ID: "sha256:bbb", Repository: "vsc-slot-err-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			},
			volumes: []fakeVolume{
				{Name: "ado-ws-slot-err", CreatedAt: old},
			},
		}
		mgr := New(Config{
			InstanceID: "inst-a",
			Now:        func() time.Time { return now },
			Runner:     world.runner(),
			ProtectedSlots: func(_ context.Context) (map[string]struct{}, error) {
				return nil, errors.New("lease store unavailable")
			},
		})
		_, _ = mgr.PruneNow(context.Background())
		world.mu.Lock()
		rmImgs := append([]string(nil), world.removedImages...)
		rmVols := append([]string(nil), world.removedVolumes...)
		events := append([]string(nil), world.events...)
		world.mu.Unlock()
		if len(rmImgs) != 0 || len(rmVols) != 0 {
			t.Fatalf("fail-closed violation on provider error: rmImgs=%v rmVols=%v", rmImgs, rmVols)
		}
		var sawBuilderPrune bool
		for _, ev := range events {
			if strings.HasPrefix(ev, "builder prune") {
				sawBuilderPrune = true
			}
		}
		if !sawBuilderPrune {
			t.Fatalf("expected builder prune to still run after provider error")
		}
		tel, _ := mgr.Telemetry(context.Background())
		if tel.LastOrphanGCError == "" {
			t.Fatalf("expected LastOrphanGCError to be populated on provider error")
		}
	})

	t.Run("PsAError", func(t *testing.T) {
		world := &fakeDockerWorld{
			psAErr: errors.New("docker ps failed"),
			images: []fakeImage{
				{ID: "sha256:ccc", Repository: "vsc-slot-ps-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			},
			volumes: []fakeVolume{
				{Name: "ado-ws-slot-ps", CreatedAt: old},
			},
		}
		mgr := New(Config{
			InstanceID:     "inst-a",
			Now:            func() time.Time { return now },
			Runner:         world.runner(),
			ProtectedSlots: func(_ context.Context) (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		})
		_, _ = mgr.PruneNow(context.Background())
		world.mu.Lock()
		rmImgs := append([]string(nil), world.removedImages...)
		rmVols := append([]string(nil), world.removedVolumes...)
		events := append([]string(nil), world.events...)
		world.mu.Unlock()
		if len(rmImgs) != 0 || len(rmVols) != 0 {
			t.Fatalf("fail-closed violation on ps -a error: rmImgs=%v rmVols=%v", rmImgs, rmVols)
		}
		var sawBuilderPrune bool
		for _, ev := range events {
			if strings.HasPrefix(ev, "builder prune") {
				sawBuilderPrune = true
			}
		}
		if !sawBuilderPrune {
			t.Fatalf("expected builder prune to still run after ps -a error")
		}
		tel, _ := mgr.Telemetry(context.Background())
		if tel.LastOrphanGCError == "" {
			t.Fatalf("expected LastOrphanGCError to be populated on ps -a error")
		}
	})

	t.Run("UnparseableTimestamps", func(t *testing.T) {
		world := &fakeDockerWorld{
			images: []fakeImage{
				{ID: "sha256:badts", Repository: "vsc-slot-badts-0123456789ab", Tag: "latest", Digest: "<none>", Created: "not-a-timestamp"},
				{ID: "sha256:goodts", Repository: "vsc-slot-goodts-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			},
			volumes: []fakeVolume{
				{Name: "ado-ws-slot-badts", CreatedAt: "invalid-date"},
				{Name: "ado-ws-slot-goodts", CreatedAt: old},
			},
		}
		mgr := New(Config{
			InstanceID:     "inst-a",
			Now:            func() time.Time { return now },
			Runner:         world.runner(),
			ProtectedSlots: func(_ context.Context) (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		})
		_, err := mgr.PruneNow(context.Background())
		if err != nil {
			t.Fatalf("PruneNow returned unexpected error: %v", err)
		}
		world.mu.Lock()
		rmImgs := append([]string(nil), world.removedImages...)
		rmVols := append([]string(nil), world.removedVolumes...)
		world.mu.Unlock()
		if !slices.Equal(rmImgs, []string{"vsc-slot-goodts-0123456789ab:latest"}) {
			t.Fatalf("expected only valid-timestamp image removed, got %v", rmImgs)
		}
		if !slices.Equal(rmVols, []string{"ado-ws-slot-goodts"}) {
			t.Fatalf("expected only valid-timestamp volume removed, got %v", rmVols)
		}
	})
}

func TestOrphanImageAllowlist(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)
	old := now.Add(-15 * time.Minute).Format(time.RFC3339)
	young := now.Add(-9 * time.Minute).Format(time.RFC3339)

	world := &fakeDockerWorld{
		images: []fakeImage{
			// Should REMOVE:
			{ID: "sha256:rem1", Repository: "vsc-slot-orphan-0123456789ab", Tag: "latest", Digest: "<none>", Created: old, Labels: map[string]string{"ado.instance": "inst-a"}},
			{ID: "sha256:rem2", Repository: "0-slot-orphan2-app", Tag: "latest", Digest: "<none>", Created: old},
			// Should SKIP:
			{ID: "sha256:sk-slash", Repository: "ghcr.io/org/vsc-slot-reg-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			{ID: "sha256:sk-nonerepo", Repository: "<none>", Tag: "latest", Digest: "<none>", Created: old},
			{ID: "sha256:sk-nonetag", Repository: "vsc-slot-notag-0123456789ab", Tag: "<none>", Digest: "<none>", Created: old},
			{ID: "sha256:sk-engine", Repository: "vsc-slot-engine-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			{ID: "sha256:sk-digest", Repository: "vsc-slot-digest-0123456789ab", Tag: "latest", Digest: "sha256:deadbeef", Created: old},
			{ID: "sha256:sk-repodigest", Repository: "vsc-slot-repodigest-0123456789ab", Tag: "latest", Digest: "<none>", RepoDigests: []string{"repo@sha256:abc"}, Created: old},
			{ID: "sha256:sk-customvsc", Repository: "vsc-custom-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			{ID: "sha256:sk-custom0", Repository: "0-custom-app", Tag: "latest", Digest: "<none>", Created: old},
			{ID: "sha256:sk-upstream", Repository: "golang", Tag: "1.25", Digest: "<none>", Created: old},
			{ID: "sha256:sk-foreign", Repository: "vsc-slot-foreign-0123456789ab", Tag: "latest", Digest: "<none>", Created: old, Labels: map[string]string{"ado.instance": "inst-b"}},
			{ID: "sha256:sk-inuse", Repository: "vsc-slot-inuse-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			{ID: "sha256:sk-prot", Repository: "vsc-slot-live-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			{ID: "sha256:sk-hyph1", Repository: "vsc-slot-abc-123-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			{ID: "sha256:sk-hyph2", Repository: "0-slot-abc-123-app", Tag: "latest", Digest: "<none>", Created: old},
			{ID: "sha256:sk-young", Repository: "vsc-slot-young-0123456789ab", Tag: "latest", Digest: "<none>", Created: young},
		},
		containers: []fakeContainer{
			{ID: "cid-inuse", Image: "sha256:sk-inuse", ConfigImage: "vsc-slot-inuse-0123456789ab:latest"},
		},
	}

	mgr := New(Config{
		InstanceID:  "inst-a",
		EngineImage: "vsc-slot-engine-0123456789ab:latest",
		Now:         func() time.Time { return now },
		Runner:      world.runner(),
		ProtectedSlots: func(_ context.Context) (map[string]struct{}, error) {
			return map[string]struct{}{
				"slot-live":    {},
				"slot-abc-123": {},
			}, nil
		},
	})

	resp, err := mgr.PruneNow(context.Background())
	if err != nil {
		t.Fatalf("PruneNow failed: %v", err)
	}

	world.mu.Lock()
	lsArgs := append([]string(nil), world.imageLSArgs...)
	rmImgs := append([]string(nil), world.removedImages...)
	rmArgs := append([][]string(nil), world.imageRmArgs...)
	world.mu.Unlock()

	if !slices.Contains(lsArgs, "--digests") {
		t.Fatalf("expected --digests in docker image ls args, got %v", lsArgs)
	}
	wantRemoved := []string{"0-slot-orphan2-app:latest", "vsc-slot-orphan-0123456789ab:latest"}
	gotSorted := append([]string(nil), rmImgs...)
	slices.Sort(gotSorted)
	if !slices.Equal(gotSorted, wantRemoved) {
		t.Fatalf("removed images mismatch: got %v, want %v", gotSorted, wantRemoved)
	}
	if resp.OrphanImagesRemoved != 2 {
		t.Fatalf("expected OrphanImagesRemoved=2, got %d", resp.OrphanImagesRemoved)
	}
	for _, a := range rmArgs {
		if slices.Contains(a, "-f") || slices.Contains(a, "--force") {
			t.Fatalf("docker image rm must not use -f/--force: %v", a)
		}
	}
}

func TestOrphanVolumeAllowlist(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)
	old := now.Add(-15 * time.Minute).Format(time.RFC3339)
	young := now.Add(-9 * time.Minute).Format(time.RFC3339)

	world := &fakeDockerWorld{
		volumes: []fakeVolume{
			// Should REMOVE:
			{Name: "ado-ws-slot-orphan", CreatedAt: old, Labels: map[string]string{"ado.instance": "inst-a"}},
			{Name: "ado-data-slot-orphan", CreatedAt: old},
			{Name: "custom-labeled-orphan", CreatedAt: old, Labels: map[string]string{"agent-devcontainer.slot": "slot-custom-old", "ado.instance": "inst-a"}},
			// Should SKIP:
			{Name: "shared-npm", CreatedAt: old, Labels: map[string]string{"agent-devcontainer.slot": "slot-known"}},
			{Name: "ado-ws-slot-foreign", CreatedAt: old, Labels: map[string]string{"ado.instance": "inst-b"}},
			{Name: "ado-ws-slot-mounted", CreatedAt: old},
			{Name: "ado-ws-slot-live", CreatedAt: old},
			{Name: "ado-ws-slot-abc-123", CreatedAt: old},
			{Name: "ado-ws-slot-young", CreatedAt: young},
			{Name: "unrelated-user-vol", CreatedAt: old},
		},
		containers: []fakeContainer{
			{ID: "cid-vol-user", Image: "sha256:app", MountNames: []string{"ado-ws-slot-mounted"}},
		},
	}

	mgr := New(Config{
		InstanceID: "inst-a",
		Now:        func() time.Time { return now },
		Runner:     world.runner(),
		ProtectedSlots: func(_ context.Context) (map[string]struct{}, error) {
			return map[string]struct{}{
				"slot-live":    {},
				"slot-abc-123": {},
			}, nil
		},
	})

	// Populate m.knownVolumes with shared-npm.
	mgr.mu.Lock()
	mgr.knownVolumes = []string{"shared-npm"}
	mgr.mu.Unlock()

	resp, err := mgr.PruneNow(context.Background())
	if err != nil {
		t.Fatalf("PruneNow failed: %v", err)
	}

	world.mu.Lock()
	rmVols := append([]string(nil), world.removedVolumes...)
	volRmArgs := append([][]string(nil), world.volumeRmArgs...)
	world.mu.Unlock()

	wantRemoved := []string{"ado-data-slot-orphan", "ado-ws-slot-orphan", "custom-labeled-orphan"}
	gotSorted := append([]string(nil), rmVols...)
	slices.Sort(gotSorted)
	if !slices.Equal(gotSorted, wantRemoved) {
		t.Fatalf("removed volumes mismatch: got %v, want %v", gotSorted, wantRemoved)
	}
	if resp.OrphanVolumesRemoved != 3 {
		t.Fatalf("expected OrphanVolumesRemoved=3, got %d", resp.OrphanVolumesRemoved)
	}
	for _, a := range volRmArgs {
		if slices.Contains(a, "-f") || slices.Contains(a, "--force") {
			t.Fatalf("docker volume rm must not use -f/--force: %v", a)
		}
	}
}

func TestChunkedInspectTransientNotFoundAndRealError(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)
	old := now.Add(-15 * time.Minute).Format(time.RFC3339)

	t.Run("TransientNotFound", func(t *testing.T) {
		world := &fakeDockerWorld{
			images: []fakeImage{
				{ID: "sha256:survive", Repository: "vsc-slot-survive-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
				{ID: "sha256:vanish", Repository: "vsc-slot-vanish-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			},
			volumes: []fakeVolume{
				{Name: "ado-ws-slot-survive", CreatedAt: old},
				{Name: "ado-ws-slot-vanish", CreatedAt: old},
			},
		}
		world.imageInspErr = func(ids []string) (string, string, error) {
			var lines []string
			for _, id := range ids {
				if id == "sha256:survive" || id == "vsc-slot-survive-0123456789ab:latest" {
					b, _ := json.Marshal(map[string]any{
						"Id":          "sha256:survive",
						"RepoTags":    []string{"vsc-slot-survive-0123456789ab:latest"},
						"RepoDigests": []string{},
						"Created":     old,
						"Config":      map[string]any{"Labels": map[string]string{}},
					})
					lines = append(lines, string(b))
				}
			}
			return strings.Join(lines, "\n") + "\n", "Error: No such image: sha256:vanish\n", errors.New("exit status 1")
		}
		world.volumeInspErr = func(names []string) (string, string, error) {
			var lines []string
			for _, n := range names {
				if n == "ado-ws-slot-survive" {
					b, _ := json.Marshal(map[string]any{
						"Name":      "ado-ws-slot-survive",
						"CreatedAt": old,
						"Labels":    map[string]string{},
					})
					lines = append(lines, string(b))
				}
			}
			return strings.Join(lines, "\n") + "\n", "Error: No such volume: ado-ws-slot-vanish\n", errors.New("exit status 1")
		}

		mgr := New(Config{
			InstanceID:     "inst-a",
			Now:            func() time.Time { return now },
			Runner:         world.runner(),
			ProtectedSlots: func(_ context.Context) (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		})

		if _, err := mgr.PruneNow(context.Background()); err != nil {
			t.Fatalf("expected transient not-found inspect lines not to abort GC, got %v", err)
		}

		world.mu.Lock()
		rmImgs := append([]string(nil), world.removedImages...)
		rmVols := append([]string(nil), world.removedVolumes...)
		world.mu.Unlock()
		if !slices.Equal(rmImgs, []string{"vsc-slot-survive-0123456789ab:latest"}) {
			t.Fatalf("expected surviving image removed and vanished image skipped, got %v", rmImgs)
		}
		if !slices.Equal(rmVols, []string{"ado-ws-slot-survive"}) {
			t.Fatalf("expected surviving volume removed and vanished volume skipped, got %v", rmVols)
		}
	})

	t.Run("RealDaemonError", func(t *testing.T) {
		world := &fakeDockerWorld{
			images: []fakeImage{
				{ID: "sha256:aaa", Repository: "vsc-slot-errimg-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
			},
			imageInspErr: func(_ []string) (string, string, error) {
				return "", "Cannot connect to the Docker daemon at unix:///var/run/docker.sock", errors.New("exit status 1")
			},
		}

		mgr := New(Config{
			InstanceID:     "inst-a",
			Now:            func() time.Time { return now },
			Runner:         world.runner(),
			ProtectedSlots: func(_ context.Context) (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		})

		_, _ = mgr.PruneNow(context.Background())

		world.mu.Lock()
		rmImgs := append([]string(nil), world.removedImages...)
		events := append([]string(nil), world.events...)
		world.mu.Unlock()
		if len(rmImgs) != 0 {
			t.Fatalf("expected orphan image GC to abort on real daemon error, removed=%v", rmImgs)
		}
		var sawBuilderPrune bool
		for _, ev := range events {
			if strings.HasPrefix(ev, "builder prune") {
				sawBuilderPrune = true
			}
		}
		if !sawBuilderPrune {
			t.Fatalf("expected builder prune to still run after real daemon inspect error")
		}
		tel, _ := mgr.Telemetry(context.Background())
		if tel.LastOrphanGCError == "" {
			t.Fatalf("expected LastOrphanGCError to be set on real daemon error")
		}
	})
}

func TestPruneFlightSingleFlightCoalescingAndCallerCancel(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)
	old := now.Add(-15 * time.Minute).Format(time.RFC3339)

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var helperRuns atomic.Int32

	world := &fakeDockerWorld{
		images: []fakeImage{
			{ID: "sha256:flt1", Repository: "vsc-slot-flt-0123456789ab", Tag: "latest", Digest: "<none>", Created: old},
		},
		volumes: []fakeVolume{
			{Name: "ado-ws-slot-flt", CreatedAt: old},
		},
		onHelperRun: func() (string, string, error) {
			helperRuns.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return `{"reclaimed_bytes":4096,"remaining_bytes":1024}`, "", nil
		},
	}

	mgr := New(Config{
		InstanceID:     "inst-a",
		CacheMaxGB:     1,
		Now:            func() time.Time { return now },
		Runner:         world.runner(),
		ProtectedSlots: func(_ context.Context) (map[string]struct{}, error) { return map[string]struct{}{}, nil },
	})
	mgr.mu.Lock()
	mgr.knownVolumes = []string{"shared-npm"}
	mgr.mu.Unlock()

	// Start async flight.
	mgr.TriggerAsync(context.Background())
	<-started

	// First PruneNow joins the flight with a context that gets cancelled.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelErrCh := make(chan error, 1)
	go func() {
		_, err := mgr.PruneNow(cancelCtx)
		cancelErrCh <- err
	}()
	time.Sleep(25 * time.Millisecond)
	cancel()
	if err := <-cancelErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancelled PruneNow caller to return context.Canceled, got %v", err)
	}

	// Second PruneNow joins the SAME still-running flight and must receive its full result.
	respCh := make(chan contracts.CachePruneResponseV1, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := mgr.PruneNow(context.Background())
		respCh <- resp
		errCh <- err
	}()
	time.Sleep(25 * time.Millisecond)

	// Unblock shared flight.
	close(release)

	if err := <-errCh; err != nil {
		t.Fatalf("coalesced PruneNow failed: %v", err)
	}
	resp := <-respCh
	mgr.WaitAsync()

	if got := helperRuns.Load(); got != 1 {
		t.Fatalf("expected single shared flight (helperRuns=1), got %d", got)
	}
	if resp.ReclaimedBytes != 4096 || resp.OrphanImagesRemoved != 1 || resp.OrphanVolumesRemoved != 1 || !resp.Completed {
		t.Fatalf("expected coalesced PruneNow to receive full flight result, got %+v", resp)
	}
}
