package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	defaultEngineImage       = "devcontainer-orchestrator:local"
	defaultDockerBin         = "docker"
	defaultCacheMaxGB        = 10.0
	defaultBuildKitMaxGB     = 20.0
	defaultOrphanGraceWindow = 10 * time.Minute
	defaultDockerCmdTimeout  = 30 * time.Second
	defaultPruneCmdTimeout   = 2 * time.Minute
	bytesPerGiB              = float64(1024 * 1024 * 1024)
)

// ProtectedSlotsProvider returns the set of slot IDs that must not be garbage-collected.
type ProtectedSlotsProvider func(ctx context.Context) (map[string]struct{}, error)

// CommandRunner executes external CLI commands for volume discovery and pruning.
type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (stdout string, stderr string, err error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// Config configures shared cache volume discovery, orphan GC, and async LRU pruning.
type Config struct {
	CacheMaxGB        float64
	BuildKitMaxGB     float64
	EngineImage       string
	DockerBin         string
	Runner            CommandRunner
	InstanceID        string
	ProtectedSlots    ProtectedSlotsProvider
	OrphanGraceWindow time.Duration
	DockerCmdTimeout  time.Duration
	PruneCmdTimeout   time.Duration
	Now               func() time.Time
}

type pruneFlightResult struct {
	reclaimedBytes       int64
	orphanImagesRemoved  int
	orphanVolumesRemoved int
	err                  error
}

type pruneFlight struct {
	done   chan struct{}
	result pruneFlightResult
}

// Manager implements contracts.CachePruner.
type Manager struct {
	cfg Config

	mu                       sync.Mutex
	instanceID               string
	protectedSlots           ProtectedSlotsProvider
	knownVolumes             []string
	activeFlight             *pruneFlight
	lastVolumesBytes         int64
	lastBuildKitByte         int64
	orphanImagesPrunedLast   int
	orphanVolumesPrunedLast  int
	orphanImagesPrunedTotal  int64
	orphanVolumesPrunedTotal int64
	lastOrphanGCAt           *time.Time
	lastOrphanGCError        string

	wg sync.WaitGroup
}

var _ contracts.CachePruner = (*Manager)(nil)

// New constructs a cache Manager.
func New(cfg Config) *Manager {
	if cfg.DockerBin == "" {
		cfg.DockerBin = defaultDockerBin
	}
	if cfg.EngineImage == "" {
		cfg.EngineImage = defaultEngineImage
	}
	if cfg.CacheMaxGB <= 0 {
		cfg.CacheMaxGB = defaultCacheMaxGB
	}
	if cfg.BuildKitMaxGB <= 0 {
		cfg.BuildKitMaxGB = defaultBuildKitMaxGB
	}
	if cfg.Runner == nil {
		cfg.Runner = execRunner{}
	}
	if cfg.OrphanGraceWindow <= 0 {
		cfg.OrphanGraceWindow = defaultOrphanGraceWindow
	}
	if cfg.DockerCmdTimeout <= 0 {
		cfg.DockerCmdTimeout = defaultDockerCmdTimeout
	}
	if cfg.PruneCmdTimeout <= 0 {
		cfg.PruneCmdTimeout = defaultPruneCmdTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Manager{
		cfg:            cfg,
		instanceID:     cfg.InstanceID,
		protectedSlots: cfg.ProtectedSlots,
	}
}

// SetInstanceID updates the orchestrator instance ID used to fence orphan GC.
func (m *Manager) SetInstanceID(id string) {
	m.mu.Lock()
	m.instanceID = id
	m.mu.Unlock()
}

// InstanceID returns the orchestrator instance ID used to fence orphan GC.
func (m *Manager) InstanceID() string {
	m.mu.Lock()
	id := m.instanceID
	m.mu.Unlock()
	return id
}

// SetProtectedSlotsProvider installs or replaces the protected-slot provider callback.
func (m *Manager) SetProtectedSlotsProvider(fn ProtectedSlotsProvider) {
	m.mu.Lock()
	m.protectedSlots = fn
	m.mu.Unlock()
}

func (m *Manager) now() time.Time {
	if m.cfg.Now != nil {
		return m.cfg.Now()
	}
	return time.Now()
}

// DiscoverCacheVolumes extracts named type=volume sources from registered/active
// project configs, excluding customizations.agentDevcontainer.dataVolumes and
// slot /workspaces volumes (and any agent-devcontainer.slot labeled volumes).
func (m *Manager) DiscoverCacheVolumes(ctx context.Context, configs []*contracts.DevcontainerConfig) ([]string, error) {
	excluded := make(map[string]struct{})
	for _, cfg := range configs {
		if cfg == nil || cfg.Customizations == nil || cfg.Customizations.AgentDevcontainer == nil {
			continue
		}
		for _, dv := range cfg.Customizations.AgentDevcontainer.DataVolumes {
			if name := strings.TrimSpace(dv); name != "" {
				excluded[name] = struct{}{}
			}
		}
	}

	// Best-effort exclusion of any Docker volumes labeled as slot volumes.
	if m.cfg.Runner != nil {
		cmdCtx, cancel := context.WithTimeout(ctx, m.cfg.DockerCmdTimeout)
		out, _, err := m.cfg.Runner.Run(cmdCtx, m.cfg.DockerBin,
			"volume", "ls", "--filter", "label=agent-devcontainer.slot", "--format", "{{.Name}}")
		cancel()
		if err == nil {
			for _, line := range strings.Split(out, "\n") {
				if name := strings.TrimSpace(line); name != "" {
					excluded[name] = struct{}{}
				}
			}
		}
	}

	seen := make(map[string]struct{})
	var result []string

	for _, cfg := range configs {
		if cfg == nil {
			continue
		}
		for _, ms := range cfg.Mounts {
			if !strings.EqualFold(strings.TrimSpace(ms.Type), "volume") {
				continue
			}
			src := strings.TrimSpace(ms.Source)
			if src == "" {
				continue
			}
			target := strings.TrimSpace(ms.Target)
			if target == "/workspaces" || strings.HasPrefix(target, "/workspaces/") {
				continue
			}
			if _, isExcluded := excluded[src]; isExcluded {
				continue
			}
			if _, dup := seen[src]; dup {
				continue
			}
			seen[src] = struct{}{}
			result = append(result, src)
		}
	}

	sort.Strings(result)

	m.mu.Lock()
	m.knownVolumes = append([]string(nil), result...)
	m.mu.Unlock()

	return result, nil
}

func (m *Manager) startOrJoinFlight(ctx context.Context) *pruneFlight {
	m.mu.Lock()
	if m.activeFlight != nil {
		flight := m.activeFlight
		m.mu.Unlock()
		return flight
	}
	flight := &pruneFlight{done: make(chan struct{})}
	m.activeFlight = flight
	m.wg.Add(1)
	m.mu.Unlock()

	flightCtx := context.WithoutCancel(ctx)
	go func() {
		defer m.wg.Done()
		res := m.executePrune(flightCtx)
		flight.result = res
		close(flight.done)

		m.mu.Lock()
		if m.activeFlight == flight {
			m.activeFlight = nil
		}
		m.mu.Unlock()
	}()
	return flight
}

// TriggerAsync launches a non-blocking background prune pass, coalescing
// concurrent triggers with a single-flight guard.
func (m *Manager) TriggerAsync(ctx context.Context) {
	_ = m.startOrJoinFlight(ctx)
}

// WaitAsync waits for any in-flight async prune pass to finish.
func (m *Manager) WaitAsync() {
	m.wg.Wait()
}

// PruneNow runs or joins a single-flight cache, orphan GC, and BuildKit prune pass.
// Cancelling the caller context returns ctx.Err() without cancelling the shared flight.
func (m *Manager) PruneNow(ctx context.Context) (contracts.CachePruneResponseV1, error) {
	flight := m.startOrJoinFlight(ctx)
	select {
	case <-ctx.Done():
		return contracts.CachePruneResponseV1{
			Version:   contracts.OperatorAPIVersion,
			Triggered: true,
			Completed: false,
		}, ctx.Err()
	case <-flight.done:
		res := flight.result
		return contracts.CachePruneResponseV1{
			Version:              contracts.OperatorAPIVersion,
			Triggered:            true,
			Completed:            res.err == nil,
			ReclaimedBytes:       res.reclaimedBytes,
			OrphanImagesRemoved:  res.orphanImagesRemoved,
			OrphanVolumesRemoved: res.orphanVolumesRemoved,
		}, res.err
	}
}

// Telemetry reports configured ceilings and latest observed cache/BuildKit/orphan GC stats.
func (m *Manager) Telemetry(ctx context.Context) (contracts.CacheTelemetryV1, error) {
	volLimit := int64(m.cfg.CacheMaxGB * bytesPerGiB)
	bkLimit := int64(m.cfg.BuildKitMaxGB * bytesPerGiB)

	if bkBytes, ok := m.queryBuildKitAndImagesBytes(ctx); ok {
		m.mu.Lock()
		m.lastBuildKitByte = bkBytes
		m.mu.Unlock()
	}

	m.mu.Lock()
	volBytes := m.lastVolumesBytes
	bkBytes := m.lastBuildKitByte
	imgLast := m.orphanImagesPrunedLast
	volLast := m.orphanVolumesPrunedLast
	imgTotal := m.orphanImagesPrunedTotal
	volTotal := m.orphanVolumesPrunedTotal
	lastGCAt := m.lastOrphanGCAt
	var lastGCAtCopy *time.Time
	if lastGCAt != nil {
		t := *lastGCAt
		lastGCAtCopy = &t
	}
	lastGCErr := m.lastOrphanGCError
	m.mu.Unlock()

	return contracts.CacheTelemetryV1{
		VolumesBytes:             volBytes,
		VolumesLimitBytes:        volLimit,
		BuildKitBytes:            bkBytes,
		BuildKitLimitBytes:       bkLimit,
		OrphanImagesPrunedLast:   imgLast,
		OrphanVolumesPrunedLast:  volLast,
		OrphanImagesPrunedTotal:  imgTotal,
		OrphanVolumesPrunedTotal: volTotal,
		LastOrphanGCAt:           lastGCAtCopy,
		LastOrphanGCError:        lastGCErr,
	}, nil
}

func (m *Manager) executePrune(ctx context.Context) pruneFlightResult {
	m.mu.Lock()
	volumes := append([]string(nil), m.knownVolumes...)
	instID := m.instanceID
	provider := m.protectedSlots
	m.mu.Unlock()

	cacheLimitBytes := int64(m.cfg.CacheMaxGB * bytesPerGiB)
	bkLimitBytes := int64(m.cfg.BuildKitMaxGB * bytesPerGiB)

	var res pruneFlightResult
	var totalRemaining int64
	var sawRemaining bool

	// Stage 1: Shared cache volume LRU prune.
	for _, vol := range volumes {
		if err := ctx.Err(); err != nil {
			res.err = err
			return res
		}
		cmdCtx, cancel := context.WithTimeout(ctx, m.cfg.PruneCmdTimeout)
		out, stderr, err := m.cfg.Runner.Run(cmdCtx, m.cfg.DockerBin,
			"run", "--rm", "--network", "none",
			"-v", fmt.Sprintf("%s:/cache", vol),
			m.cfg.EngineImage,
			"devcontainer-orchestrator", "cache-prune-helper",
			"--dir", "/cache",
			"--limit-bytes", strconv.FormatInt(cacheLimitBytes, 10),
		)
		cancel()
		if err != nil {
			if res.err == nil {
				res.err = contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("prune cache volume %q (%s)", vol, strings.TrimSpace(stderr)), err)
			}
			continue
		}
		rec, rem, hasRem := parseHelperOutput(out)
		res.reclaimedBytes += rec
		if hasRem {
			totalRemaining += rem
			sawRemaining = true
		}
	}

	if sawRemaining || (len(volumes) == 0 && res.err == nil) {
		m.mu.Lock()
		m.lastVolumesBytes = totalRemaining
		m.mu.Unlock()
	}

	// Stages 2 & 3: Unconditional orphan per-slot image and volume GC.
	if provider != nil {
		knownSet := make(map[string]struct{}, len(volumes))
		for _, v := range volumes {
			knownSet[v] = struct{}{}
		}
		imgsRemoved, volsRemoved, gcErr := m.runOrphanGC(ctx, instID, knownSet, provider)
		res.orphanImagesRemoved = imgsRemoved
		res.orphanVolumesRemoved = volsRemoved

		now := m.now()
		m.mu.Lock()
		m.lastOrphanGCAt = &now
		m.orphanImagesPrunedLast = imgsRemoved
		m.orphanVolumesPrunedLast = volsRemoved
		m.orphanImagesPrunedTotal += int64(imgsRemoved)
		m.orphanVolumesPrunedTotal += int64(volsRemoved)
		if gcErr != nil {
			m.lastOrphanGCError = gcErr.Error()
		} else {
			m.lastOrphanGCError = ""
		}
		m.mu.Unlock()

		if gcErr != nil && res.err == nil {
			res.err = gcErr
		}
	}

	// Stage 4: BuildKit and dangling image prune.
	bkUsage, hasDF := m.queryBuildKitAndImagesBytes(ctx)
	if hasDF {
		m.mu.Lock()
		m.lastBuildKitByte = bkUsage
		m.mu.Unlock()
	}

	// Always pass --filter until=1h and --keep-storage to BuildKit pruner.
	if err := ctx.Err(); err != nil {
		if res.err == nil {
			res.err = err
		}
		return res
	}
	cmdCtx, cancel := context.WithTimeout(ctx, m.cfg.PruneCmdTimeout)
	_, stderr, err := m.cfg.Runner.Run(cmdCtx, m.cfg.DockerBin,
		"builder", "prune", "--force",
		"--filter", "until=1h",
		"--keep-storage", strconv.FormatInt(bkLimitBytes, 10),
	)
	cancel()
	if err != nil && res.err == nil {
		res.err = contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("docker builder prune (%s)", strings.TrimSpace(stderr)), err)
	}

	if hasDF && bkUsage > bkLimitBytes {
		imgCtx, imgCancel := context.WithTimeout(ctx, m.cfg.PruneCmdTimeout)
		_, stderr, err := m.cfg.Runner.Run(imgCtx, m.cfg.DockerBin,
			"image", "prune", "--force", "--filter", "until=1h",
		)
		imgCancel()
		if err != nil && res.err == nil {
			res.err = contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("docker image prune (%s)", strings.TrimSpace(stderr)), err)
		}
	}

	return res
}

type helperPruneOutput struct {
	ReclaimedBytes int64 `json:"reclaimed_bytes"`
	RemainingBytes int64 `json:"remaining_bytes"`
}

func parseHelperOutput(out string) (reclaimed int64, remaining int64, hasRemaining bool) {
	s := strings.TrimSpace(out)
	if s == "" {
		return 0, 0, false
	}
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "{") {
			var parsed helperPruneOutput
			if json.Unmarshal([]byte(line), &parsed) == nil {
				return parsed.ReclaimedBytes, parsed.RemainingBytes, true
			}
		}
	}
	if v, err := strconv.ParseInt(s, 10, 64); err == nil && v >= 0 {
		return v, 0, false
	}
	return 0, 0, false
}

type dockerSystemDFRow struct {
	Type string `json:"Type"`
	Size string `json:"Size"`
}

func (m *Manager) queryBuildKitAndImagesBytes(ctx context.Context) (int64, bool) {
	if m.cfg.Runner == nil {
		return 0, false
	}
	cmdCtx, cancel := context.WithTimeout(ctx, m.cfg.DockerCmdTimeout)
	out, _, err := m.cfg.Runner.Run(cmdCtx, m.cfg.DockerBin, "system", "df", "--format", "{{json .}}")
	cancel()
	if err != nil || strings.TrimSpace(out) == "" {
		return 0, false
	}

	var total int64
	var matched bool
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row dockerSystemDFRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			continue
		}
		t := strings.ToLower(strings.TrimSpace(row.Type))
		if t == "images" || t == "build cache" {
			if sz, ok := parseDockerSize(row.Size); ok {
				total += sz
				matched = true
			}
		}
	}
	return total, matched
}

func parseDockerSize(raw string) (int64, bool) {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return 0, false
	}
	units := []struct {
		suffix string
		mult   float64
	}{
		{"tib", 1024 * 1024 * 1024 * 1024},
		{"gib", 1024 * 1024 * 1024},
		{"mib", 1024 * 1024},
		{"kib", 1024},
		{"tb", 1e12},
		{"gb", 1e9},
		{"mb", 1e6},
		{"kb", 1e3},
		{"b", 1},
	}
	for _, u := range units {
		if strings.HasSuffix(s, u.suffix) {
			numStr := strings.TrimSpace(strings.TrimSuffix(s, u.suffix))
			val, err := strconv.ParseFloat(numStr, 64)
			if err != nil || val < 0 {
				return 0, false
			}
			return int64(val * u.mult), true
		}
	}
	val, err := strconv.ParseInt(s, 10, 64)
	if err != nil || val < 0 {
		return 0, false
	}
	return val, true
}
