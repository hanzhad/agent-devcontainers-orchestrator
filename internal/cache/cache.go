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

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	defaultEngineImage   = "devcontainer-orchestrator:local"
	defaultDockerBin     = "docker"
	defaultCacheMaxGB    = 10.0
	defaultBuildKitMaxGB = 20.0
	bytesPerGiB          = float64(1024 * 1024 * 1024)
)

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

// Config configures shared cache volume discovery and async LRU pruning.
type Config struct {
	CacheMaxGB    float64
	BuildKitMaxGB float64
	EngineImage   string
	DockerBin     string
	Runner        CommandRunner
}

// Manager implements contracts.CachePruner.
type Manager struct {
	cfg Config

	mu               sync.Mutex
	knownVolumes     []string
	running          bool
	lastVolumesBytes int64
	lastBuildKitByte int64

	execMu sync.Mutex
	wg     sync.WaitGroup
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
	return &Manager{cfg: cfg}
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
		out, _, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin,
			"volume", "ls", "--filter", "label=agent-devcontainer.slot", "--format", "{{.Name}}")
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

// TriggerAsync launches a non-blocking background prune pass, coalescing
// concurrent triggers with a single-flight guard.
func (m *Manager) TriggerAsync(ctx context.Context) {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return
	}
	m.running = true
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			m.running = false
			m.mu.Unlock()
		}()
		_, _ = m.executePrune(ctx)
	}()
}

// WaitAsync waits for any in-flight async prune pass to finish.
func (m *Manager) WaitAsync() {
	m.wg.Wait()
}

// PruneNow runs a synchronous cache and BuildKit prune pass.
func (m *Manager) PruneNow(ctx context.Context) (contracts.CachePruneResponseV1, error) {
	m.mu.Lock()
	m.running = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.running = false
		m.mu.Unlock()
	}()

	reclaimed, err := m.executePrune(ctx)
	resp := contracts.CachePruneResponseV1{
		Version:        contracts.OperatorAPIVersion,
		Triggered:      true,
		Completed:      err == nil,
		ReclaimedBytes: reclaimed,
	}
	return resp, err
}

// Telemetry reports configured ceilings and latest observed cache/BuildKit usage.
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
	m.mu.Unlock()

	return contracts.CacheTelemetryV1{
		VolumesBytes:       volBytes,
		VolumesLimitBytes:  volLimit,
		BuildKitBytes:      bkBytes,
		BuildKitLimitBytes: bkLimit,
	}, nil
}

func (m *Manager) executePrune(ctx context.Context) (int64, error) {
	m.execMu.Lock()
	defer m.execMu.Unlock()

	m.mu.Lock()
	volumes := append([]string(nil), m.knownVolumes...)
	m.mu.Unlock()

	cacheLimitBytes := int64(m.cfg.CacheMaxGB * bytesPerGiB)
	bkLimitBytes := int64(m.cfg.BuildKitMaxGB * bytesPerGiB)

	var totalReclaimed int64
	var totalRemaining int64
	var sawRemaining bool
	var firstErr error

	for _, vol := range volumes {
		if err := ctx.Err(); err != nil {
			return totalReclaimed, err
		}
		out, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin,
			"run", "--rm", "--network", "none",
			"-v", fmt.Sprintf("%s:/cache", vol),
			m.cfg.EngineImage,
			"devcontainer-orchestrator", "cache-prune-helper",
			"--dir", "/cache",
			"--limit-bytes", strconv.FormatInt(cacheLimitBytes, 10),
		)
		if err != nil {
			if firstErr == nil {
				firstErr = contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("prune cache volume %q (%s)", vol, strings.TrimSpace(stderr)), err)
			}
			continue
		}
		rec, rem, hasRem := parseHelperOutput(out)
		totalReclaimed += rec
		if hasRem {
			totalRemaining += rem
			sawRemaining = true
		}
	}

	if sawRemaining || (len(volumes) == 0 && firstErr == nil) {
		m.mu.Lock()
		m.lastVolumesBytes = totalRemaining
		m.mu.Unlock()
	}

	bkUsage, hasDF := m.queryBuildKitAndImagesBytes(ctx)
	if hasDF {
		m.mu.Lock()
		m.lastBuildKitByte = bkUsage
		m.mu.Unlock()
	}

	// Always pass --filter until=1h and --keep-storage to BuildKit pruner.
	if err := ctx.Err(); err != nil {
		return totalReclaimed, err
	}
	if _, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin,
		"builder", "prune", "--force",
		"--filter", "until=1h",
		"--keep-storage", strconv.FormatInt(bkLimitBytes, 10),
	); err != nil && firstErr == nil {
		firstErr = contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("docker builder prune (%s)", strings.TrimSpace(stderr)), err)
	}

	if hasDF && bkUsage > bkLimitBytes {
		if _, stderr, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin,
			"image", "prune", "--force", "--filter", "until=1h",
		); err != nil && firstErr == nil {
			firstErr = contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("docker image prune (%s)", strings.TrimSpace(stderr)), err)
		}
	}

	return totalReclaimed, firstErr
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
	out, _, err := m.cfg.Runner.Run(ctx, m.cfg.DockerBin, "system", "df", "--format", "{{json .}}")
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
