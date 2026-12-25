package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/auth"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/cache"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/config"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/devcontainer"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/gateway"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/gitops"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/lease"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/project"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/rescue"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/scheduler"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/slotfs"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/validator"
)

type leaseStoreAdapter struct {
	mgr *lease.Manager
}

func (a leaseStoreAdapter) ListLeases(ctx context.Context) ([]contracts.LeaseRecord, error) {
	slots, _, err := a.mgr.Status(ctx, "")
	if err != nil {
		return nil, err
	}
	out := make([]contracts.LeaseRecord, 0, len(slots))
	for _, s := range slots {
		if rec, ok := a.mgr.GetSlot(s.SlotID); ok && rec != nil {
			out = append(out, *rec)
		}
	}
	return out, nil
}

func (a leaseStoreAdapter) GetLease(_ context.Context, slotID string) (*contracts.LeaseRecord, error) {
	rec, ok := a.mgr.GetSlot(slotID)
	if !ok || rec == nil {
		return nil, contracts.NewError(contracts.ErrSlotNotFound, "slot not found: "+slotID)
	}
	return rec, nil
}

func (a leaseStoreAdapter) IsPaused() bool {
	return a.mgr.Paused()
}

func (a leaseStoreAdapter) SetPaused(paused bool) error {
	return a.mgr.SetPaused(context.Background(), paused)
}

func (a leaseStoreAdapter) GetQuotas() map[string]int {
	return a.mgr.GetQuotas(context.Background())
}

func (a leaseStoreAdapter) SetQuota(holderPrefix string, maxSlots *int) (map[string]int, error) {
	if err := a.mgr.SetQuota(context.Background(), holderPrefix, maxSlots); err != nil {
		return nil, err
	}
	return a.mgr.GetQuotas(context.Background()), nil
}

func (a leaseStoreAdapter) CleanersStatus() contracts.CleanersTelemetryV1 {
	return a.mgr.CleanerTelemetry()
}

func loadDaemonRuntimeConfig() (*daemonRuntimeConfig, error) {
	cfg := daemonRuntimeConfig{
		ProjectsRoot:          envOrDefault("PROJECTS_ROOT", "/projects"),
		StateDir:              envOrDefault("STATE_DIR", "/state"),
		SocketPath:            envOrDefault("DEVCONTAINER_ORCHESTRATOR_SOCKET", operator.DefaultSocketPath),
		EngineImage:           envOrDefault("DEVCONTAINER_ORCHESTRATOR_IMAGE", "devcontainer-orchestrator:local"),
		DockerBin:             envOrDefault("DOCKER_BIN", "docker"),
		ExternalNet:           envOrDefault("GATEWAY_EXTERNAL_NET", "bridge"),
		CgroupParent:          strings.TrimSpace(os.Getenv("POOL_CGROUP_PARENT")),
		CacheMaxGB:            envFloatOrDefault("CACHE_MAX_GB", 10),
		BuildKitMaxGB:         envFloatOrDefault("BUILDKIT_MAX_GB", 20),
		IdleLimitSec:          envInt64OrDefault("IDLE_LIMIT_SEC", 7200),
		EphemeralIdleLimitSec: envInt64OrDefault("EPHEMERAL_IDLE_LIMIT_SEC", 900),
		GitHubAPIBaseURL:      strings.TrimSpace(os.Getenv("ADO_GITHUB_API_BASE")),
	}
	if rawLim := strings.TrimSpace(os.Getenv("POOL_RAM_LIMIT")); rawLim != "" {
		if b, err := config.ParseMemoryBytes(rawLim); err == nil && b > 0 {
			cfg.PoolRAMLimitBytes = b
		}
	}
	if rawCPU := strings.TrimSpace(os.Getenv("POOL_CPU_LIMIT")); rawCPU != "" {
		cpus, err := scheduler.ParseCPULimit(rawCPU)
		if err != nil {
			return nil, contracts.WrapError(contracts.ErrInvalidArgument, "invalid POOL_CPU_LIMIT", err)
		}
		cfg.PoolCPULimit = cpus
	}
	stdParkedMaxAge, err := envNonNegativeInt64OrDefault("STANDARD_PARKED_MAX_AGE_SEC", 259200)
	if err != nil {
		return nil, err
	}
	cfg.StandardParkedMaxAgeSec = &stdParkedMaxAge
	maxParkedSlots, err := envNonNegativeIntOrDefault("MAX_PARKED_SLOTS", 16)
	if err != nil {
		return nil, err
	}
	cfg.MaxParkedSlots = &maxParkedSlots

	dedMaxActive, err := envNonNegativeIntOrDefault("DEDICATED_MAX_ACTIVE", 2)
	if err != nil {
		return nil, err
	}
	cfg.DedicatedMaxActive = &dedMaxActive
	dedMaxTotal, err := envNonNegativeIntOrDefault("DEDICATED_MAX_TOTAL", 4)
	if err != nil {
		return nil, err
	}
	cfg.DedicatedMaxTotal = &dedMaxTotal
	dedMaxRAM, err := envNonNegativeInt64OrDefault("DEDICATED_MAX_RAM_BYTES", 0)
	if err != nil {
		return nil, err
	}
	cfg.DedicatedMaxRAMBytes = &dedMaxRAM
	dedDefaultTTL, err := envNonNegativeInt64OrDefault("DEDICATED_DEFAULT_TTL_SEC", 86400)
	if err != nil {
		return nil, err
	}
	cfg.DedicatedDefaultTTLSec = &dedDefaultTTL
	dedMaxTTL, err := envNonNegativeInt64OrDefault("DEDICATED_MAX_TTL_SEC", 259200)
	if err != nil {
		return nil, err
	}
	cfg.DedicatedMaxTTLSec = &dedMaxTTL
	if _, _, err := contracts.ValidateDedicatedTTL(nil, dedDefaultTTL, dedMaxTTL); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func buildDaemonHandlers(cfg daemonRuntimeConfig) (*DaemonHandlers, error) {
	cfgLoader := config.NewLoader()
	cfgVal := validator.NewValidator()
	projMgr := project.NewManager(cfg.ProjectsRoot, cfg.StateDir)

	var dockerCgroupDriver string
	if strings.TrimSpace(cfg.CgroupParent) == "" {
		dockerCgroupDriver = detectDockerCgroupDriver(context.Background(), cfg.DockerBin)
	}
	cgroupRoot, defaultCgroupParent := resolvePoolCgroupConfig(cfg.CgroupParent, dockerCgroupDriver)

	var dedMaxRAM int64
	if cfg.DedicatedMaxRAMBytes != nil {
		dedMaxRAM = *cfg.DedicatedMaxRAMBytes
	}
	ramSched := scheduler.New(scheduler.Config{
		PoolLimitBytes:       cfg.PoolRAMLimitBytes,
		DedicatedMaxRAMBytes: dedMaxRAM,
		PoolCPULimit:         cfg.PoolCPULimit,
		CgroupRoot:           cgroupRoot,
	})
	if err := ramSched.EnsurePoolCgroup(context.Background()); err != nil {
		_, _ = os.Stderr.WriteString("daemon warning: EnsurePoolCgroup: " + err.Error() + "\n")
	}
	cgroupParent := strings.TrimSpace(cfg.CgroupParent)
	if cgroupParent == "" {
		if info, err := os.Stat(cgroupRoot); err == nil && info.IsDir() {
			cgroupParent = defaultCgroupParent
		}
	}
	instID := contracts.ResolveInstanceID("", cfg.StateDir)
	cacheMgr := cache.New(cache.Config{
		CacheMaxGB:    cfg.CacheMaxGB,
		BuildKitMaxGB: cfg.BuildKitMaxGB,
		EngineImage:   cfg.EngineImage,
		DockerBin:     cfg.DockerBin,
		InstanceID:    instID,
	})
	gwMgr := gateway.New(gateway.Config{
		EngineImage: cfg.EngineImage,
		DockerBin:   cfg.DockerBin,
		ExternalNet: cfg.ExternalNet,
		StateDir:    cfg.StateDir,
		InstanceID:  instID,
	})
	dcRunner := devcontainer.New(devcontainer.Config{
		DockerBin:    cfg.DockerBin,
		CgroupParent: cgroupParent,
		InstanceID:   instID,
	})
	ghAPIBase := strings.TrimSpace(cfg.GitHubAPIBaseURL)
	if ghAPIBase == "" {
		ghAPIBase = strings.TrimSpace(os.Getenv("ADO_GITHUB_API_BASE"))
	}
	authMgr := auth.New(auth.Config{
		StateDir:         cfg.StateDir,
		RequireTmpfs:     true,
		GitHubAPIBaseURL: ghAPIBase,
	})
	projMgr.SetTokenResolver(func(ctx context.Context, remoteOrSlug string) (string, string, bool, error) {
		prof, creds := contracts.ProfileAuthFromContext(ctx)
		if prof == nil {
			return "", "", false, nil
		}
		tok, _, err := authMgr.MintTokenForProfile(ctx, prof, creds, remoteOrSlug)
		if err != nil {
			if ee, ok := contracts.AsEngineError(err); ok && ee.Code == contracts.ErrRAMLocked {
				return "", ee.Key, true, nil
			}
			return "", "", false, err
		}
		return tok, "", false, nil
	})
	gitMgr := gitops.New(gitops.Config{
		EngineImage: cfg.EngineImage,
	})
	rescueMgr := rescue.New(rescue.Config{
		StateDir:      cfg.StateDir,
		EngineImage:   cfg.EngineImage,
		GitHubAPIBase: ghAPIBase,
		Auth:          authMgr,
		GitOps:        gitMgr,
	})
	leaseMgr := lease.New(lease.Dependencies{
		StateDir:                cfg.StateDir,
		InstanceID:              instID,
		DockerBin:               cfg.DockerBin,
		CgroupParent:            cgroupParent,
		IdleLimitSec:            cfg.IdleLimitSec,
		EphemeralIdleLimitSec:   cfg.EphemeralIdleLimitSec,
		StandardParkedMaxAgeSec: cfg.StandardParkedMaxAgeSec,
		MaxParkedSlots:          cfg.MaxParkedSlots,
		DedicatedMaxActive:      cfg.DedicatedMaxActive,
		DedicatedMaxTotal:       cfg.DedicatedMaxTotal,
		DedicatedDefaultTTLSec:  cfg.DedicatedDefaultTTLSec,
		DedicatedMaxTTLSec:      cfg.DedicatedMaxTTLSec,
		ConfigLoader:            cfgLoader,
		Validator:             cfgVal,
		ProjectMgr:            projMgr,
		Scheduler:             ramSched,
		CachePruner:           cacheMgr,
		Gateway:               gwMgr,
		Devcontainer:          dcRunner,
		Auth:                  authMgr,
		GitOps:                gitMgr,
		Rescue:                rescueMgr,
	})
	if notifier, ok := any(leaseMgr).(interface{ NotifyWaiters() }); ok {
		ramSched.SetOnCapacityChange(notifier.NotifyWaiters)
	}
	cacheMgr.SetProtectedSlotsProvider(func(_ context.Context) (map[string]struct{}, error) {
		return leaseMgr.ProtectedSlotIDs(), nil
	})

	slotFSMgr := slotfs.New(slotfs.Config{
		EngineImage:     cfg.EngineImage,
		DockerBin:       cfg.DockerBin,
		ProjectsRoot:    cfg.ProjectsRoot,
		ProjectResolver: projMgr,
		LeaseLookup:     leaseMgr.GetSlot,
		TouchActivity:   leaseMgr.TouchActivity,
	})

	opSvc := operator.New(operator.Dependencies{
		StateDir:              cfg.StateDir,
		DockerBin:             cfg.DockerBin,
		Lease:                 leaseStoreAdapter{mgr: leaseMgr},
		RAM:                   ramSched,
		Cache:                 cacheMgr,
		Rescue:                rescueMgr,
		Auth:                  authMgr,
		ContainerRAM:          dcContainerRAMReader{dc: dcRunner, cgroupRoot: ramSched.CgroupRoot()},
		IdleLimitSec:            cfg.IdleLimitSec,
		EphemeralIdleLimitSec:   cfg.EphemeralIdleLimitSec,
		StandardParkedMaxAgeSec: derefInt64(cfg.StandardParkedMaxAgeSec),
		MaxParkedSlots:          derefInt(cfg.MaxParkedSlots),
		DedicatedMaxActive:      derefInt(cfg.DedicatedMaxActive),
		DedicatedMaxTotal:       derefInt(cfg.DedicatedMaxTotal),
		DedicatedDefaultTTLSec:  derefInt64(cfg.DedicatedDefaultTTLSec),
		DedicatedMaxTTLSec:      derefInt64(cfg.DedicatedMaxTTLSec),
	})

	return &DaemonHandlers{
		Lease:        leaseMgr,
		Operator:     opSvc,
		SlotFS:       slotFSMgr,
		Project:      projMgr,
		Auth:         authMgr,
		Rescue:       rescueMgr,
		Cache:        cacheMgr,
		RAM:          ramSched,
		ConfigLoader: cfgLoader,
		Validator:    cfgVal,
		ProjectsRoot: cfg.ProjectsRoot,
		StateDir:     cfg.StateDir,
		DockerBin:    cfg.DockerBin,
		CgroupRoot:   cgroupRoot,
	}, nil
}

func detectDockerCgroupDriver(ctx context.Context, dockerBin string) string {
	bin := strings.TrimSpace(dockerBin)
	if bin == "" {
		bin = "docker"
	}
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(tctx, bin, "info", "--format", "{{.CgroupDriver}}").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func resolvePoolCgroupConfig(configuredParent, dockerCgroupDriver string) (cgroupRoot, defaultCgroupParent string) {
	p := strings.TrimSpace(configuredParent)
	if p != "" {
		if strings.HasPrefix(p, "/sys/fs/cgroup/") {
			return p, p
		}
		return filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(p, "/")), p
	}
	if strings.EqualFold(strings.TrimSpace(dockerCgroupDriver), "systemd") {
		return "/sys/fs/cgroup/agent-devcontainer.slice", "agent-devcontainer.slice"
	}
	return scheduler.DefaultCgroupRoot, "/agent-devcontainer"
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func envOrDefault(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envFloatOrDefault(key string, def float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if parsed, err := strconv.ParseFloat(v, 64); err == nil && parsed > 0 {
			return parsed
		}
	}
	return def
}

func envInt64OrDefault(key string, def int64) int64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil && parsed > 0 {
			return parsed
		}
	}
	return def
}

func envNonNegativeInt64OrDefault(key string, def int64) (int64, error) {
	raw, ok := os.LookupEnv(key)
	if !ok {
		return def, nil
	}
	v := strings.TrimSpace(raw)
	if v == "" {
		return def, nil
	}
	parsed, err := strconv.ParseInt(v, 10, 64)
	if err != nil || parsed < 0 {
		return 0, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid %s %q: must be a non-negative integer", key, raw))
	}
	return parsed, nil
}

func envNonNegativeIntOrDefault(key string, def int) (int, error) {
	v, err := envNonNegativeInt64OrDefault(key, int64(def))
	if err != nil {
		return 0, err
	}
	if v > math.MaxInt {
		return 0, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid %s %d: overflows int", key, v))
	}
	return int(v), nil
}

type dcContainerRAMReader struct {
	dc         *devcontainer.Runner
	cgroupRoot string
}

func (r dcContainerRAMReader) ReadContainerMemoryBytes(ctx context.Context, containerID string, cgroupPath string) int64 {
	if dir := scheduler.ResolveContainerCgroupDir(r.cgroupRoot, cgroupPath, containerID); dir != "" {
		if raw, err := os.ReadFile(filepath.Join(dir, "memory.current")); err == nil {
			if v, pErr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); pErr == nil && v >= 0 {
				return v
			}
		}
	}
	if r.dc != nil && strings.TrimSpace(containerID) != "" {
		if _, mem, err := r.dc.StatsCPUAndMem(ctx, containerID); err == nil && mem >= 0 {
			return mem
		}
	}
	return 0
}

func (r dcContainerRAMReader) ReadContainerMemoryPeakBytes(_ context.Context, containerID string, cgroupPath string) int64 {
	if dir := scheduler.ResolveContainerCgroupDir(r.cgroupRoot, cgroupPath, containerID); dir != "" {
		if peak, ok, err := scheduler.ReadCgroupMemoryPeak(dir); err == nil && ok && peak > 0 {
			return peak
		}
	}
	return 0
}
