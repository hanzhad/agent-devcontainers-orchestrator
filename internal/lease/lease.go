package lease

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/config"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/gateway"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/gitops"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/scheduler"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/validator"
)

const (
	defaultIdleLimitSec          int64 = 7200
	defaultEphemeralIdleLimitSec int64 = 900
	defaultSlotMemoryBytes       int64 = 2 * 1024 * 1024 * 1024
	defaultFastCleanInterval           = 30 * time.Second
	defaultSlowCleanInterval           = 1 * time.Hour
	fastCleanCPUTreshold               = 5.0
)

// LabeledContainer describes a Docker container carrying agent-devcontainer labels.
type LabeledContainer struct {
	ID         string
	SlotID     string
	Role       string
	InstanceID string
}

// ContainerInspector queries and removes Docker resources during startup reconciliation and Fast clean.
type ContainerInspector interface {
	ContainerExists(ctx context.Context, containerID string) (bool, error)
	ContainerCPUUsagePercent(ctx context.Context, containerID string) (float64, error)
	ListLabeledResources(ctx context.Context) (containers []LabeledContainer, networks []string, err error)
	RemoveContainer(ctx context.Context, containerID string) error
	RemoveNetwork(ctx context.Context, networkName string) error
	EnsureVolume(ctx context.Context, volumeName string, labels map[string]string) error
	RemoveVolume(ctx context.Context, volumeName string) error
}

type containerLifecycleInspector interface {
	StopContainer(ctx context.Context, containerID string) error
	StartContainer(ctx context.Context, containerID string) error
	StopSlotContainers(ctx context.Context, slotID string) error
	StartSlotContainers(ctx context.Context, slotID string) error
	RemoveSlotContainers(ctx context.Context, slotID string) error
}

type gatewayPauserResumer interface {
	PauseGateway(ctx context.Context, slotID string) error
	ResumeGateway(ctx context.Context, slotID string, allowedDomains []string, forwardPorts []contracts.PortSpec) (containerID string, networkName string, mappings map[string]string, recreated bool, err error)
}

type gatewayGitProxyController interface {
	SetGitTokenProvider(fn gateway.GitTokenProvider)
	EnsureTokenBroker(slotID string) (string, error)
	StopTokenBroker(slotID string)
	UpdateGitRepos(ctx context.Context, slotID string, repos []gateway.GitRepoRule) error
}

type slotGHInstaller interface {
	InstallSlotGH(ctx context.Context, slotID string) error
}

type devcontainerFilesValidator interface {
	ValidateDevcontainerFiles(files map[string]string) error
}

var validRemoteUserRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

type instanceIDSetter interface {
	SetInstanceID(id string)
}

// Dependencies wires all orchestrator subsystems into the Lease Manager.
type Dependencies struct {
	StateDir              string
	InstanceID            string
	IdleLimitSec          int64
	EphemeralIdleLimitSec int64
	ConfigLoader          contracts.ConfigLoader
	Validator             contracts.ConfigValidator
	ProjectMgr            contracts.ProjectManager
	Scheduler             contracts.RAMScheduler
	CachePruner           contracts.CachePruner
	Gateway               contracts.GatewayManager
	Devcontainer          contracts.DevcontainerRunner
	Auth                  contracts.AuthProvider
	GitOps                contracts.GitOps
	Rescue                contracts.RescueManager
	DockerInspect         ContainerInspector
	CgroupParent          string
	FastCleanInterval     time.Duration
	SlowCleanInterval     time.Duration
}

type controlState struct {
	Paused       bool           `json:"paused"`
	HolderQuotas map[string]int `json:"holder_quotas,omitempty"`
}

type internalLeaseToken struct {
	token         string
	sessionSHA256 string
}

// Manager implements contracts.LeaseManager and exposes telemetry and operator controls.
type Manager struct {
	deps                  Dependencies
	instanceID            string
	idleLimitSec          int64
	ephemeralIdleLimitSec int64
	fastInterval          time.Duration
	slowInterval          time.Duration

	mu             sync.Mutex
	slots          map[string]*contracts.LeaseRecord
	leaseTokens    map[string]internalLeaseToken
	activeExecs    map[string]int
	execQueueDepth int
	paused         bool
	quotas         map[string]int
	waiters        map[uint64]chan struct{}
	nextWaiterID   uint64

	cleanerMu     sync.Mutex
	cleanerCancel context.CancelFunc
	cleanerWG     sync.WaitGroup
	cleaners      contracts.CleanersTelemetryV1
}

// New constructs a Lease Manager with persisted state and cleaner support.
func New(deps Dependencies) *Manager {
	if deps.IdleLimitSec <= 0 {
		deps.IdleLimitSec = defaultIdleLimitSec
	}
	if deps.EphemeralIdleLimitSec <= 0 {
		deps.EphemeralIdleLimitSec = defaultEphemeralIdleLimitSec
	}
	if deps.ConfigLoader == nil {
		deps.ConfigLoader = config.NewLoader()
	}
	if deps.Validator == nil {
		deps.Validator = validator.NewValidator()
	}
	instID := contracts.ResolveInstanceID(deps.InstanceID, deps.StateDir)
	if deps.DockerInspect == nil {
		deps.DockerInspect = &dockerCLIInspector{instanceID: instID}
	}
	if instID != "" {
		if setter, ok := deps.Gateway.(instanceIDSetter); ok {
			setter.SetInstanceID(instID)
		}
		if setter, ok := deps.Devcontainer.(instanceIDSetter); ok {
			setter.SetInstanceID(instID)
		}
	}
	fastInt := deps.FastCleanInterval
	if fastInt <= 0 {
		fastInt = defaultFastCleanInterval
	}
	slowInt := deps.SlowCleanInterval
	if slowInt <= 0 {
		slowInt = defaultSlowCleanInterval
	}

	m := &Manager{
		deps:                  deps,
		instanceID:            instID,
		idleLimitSec:          deps.IdleLimitSec,
		ephemeralIdleLimitSec: deps.EphemeralIdleLimitSec,
		fastInterval:          fastInt,
		slowInterval:          slowInt,
		slots:                 make(map[string]*contracts.LeaseRecord),
		leaseTokens:           make(map[string]internalLeaseToken),
		activeExecs:           make(map[string]int),
		quotas:                make(map[string]int),
		waiters:               make(map[uint64]chan struct{}),
	}

	if deps.StateDir != "" {
		_ = os.MkdirAll(filepath.Join(deps.StateDir, "leases"), 0o700)
		m.loadControlState()
	}
	if gwCtrl, ok := deps.Gateway.(gatewayGitProxyController); ok {
		gwCtrl.SetGitTokenProvider(m.mintSlotGitToken)
	}
	return m
}

// InstanceID returns the resolved orchestrator instance identifier used for resource isolation.
func (m *Manager) InstanceID() string {
	return m.instanceID
}

// ReconcileStartup scans STATE_DIR/leases/*.json and labeled Docker resources on daemon startup.
func (m *Manager) ReconcileStartup(ctx context.Context) error {
	leasesDir := filepath.Join(m.deps.StateDir, "leases")
	if m.deps.StateDir != "" {
		if err := os.MkdirAll(leasesDir, 0o700); err != nil {
			return contracts.WrapError(contracts.ErrInternal, "create leases directory", err)
		}
	}

	var containers []LabeledContainer
	var networks []string
	if m.deps.DockerInspect != nil {
		var err error
		containers, networks, err = m.deps.DockerInspect.ListLabeledResources(ctx)
		if err != nil {
			containers = nil
			networks = nil
		}
	}

	liveSlotIDs := make(map[string]bool)
	liveNetworks := make(map[string]bool)
	liveContainers := make(map[string]bool)

	if entries, err := os.ReadDir(leasesDir); err == nil {
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") || ent.Name() == "control.json" {
				continue
			}
			leasePath := filepath.Join(leasesDir, ent.Name())
			raw, err := os.ReadFile(leasePath)
			if err != nil {
				continue
			}
			var rec contracts.LeaseRecord
			if err := json.Unmarshal(raw, &rec); err != nil {
				_ = os.Remove(leasePath)
				continue
			}

			switch rec.State {
			case contracts.SlotStateActive, contracts.SlotStateParked:
				exists := true
				if rec.State == contracts.SlotStateActive && rec.PrimaryContainerID != "" && m.deps.DockerInspect != nil {
					ex, exErr := m.deps.DockerInspect.ContainerExists(ctx, rec.PrimaryContainerID)
					if exErr == nil {
						exists = ex
					}
				}
				if exists {
					if m.deps.Gateway != nil && len(rec.ForwardPorts) > 0 {
						var portSpecs []contracts.PortSpec
						for k := range rec.ForwardPorts {
							if p, convErr := strconv.Atoi(k); convErr == nil && p > 0 {
								portSpecs = append(portSpecs, contracts.PortSpec{Port: p})
							}
						}
						if len(portSpecs) > 0 {
							if updatedPorts, pErr := m.deps.Gateway.InspectPorts(ctx, rec.SlotID, portSpecs); pErr == nil && len(updatedPorts) > 0 {
								rec.ForwardPorts = updatedPorts
							}
						}
					}
					if rec.State == contracts.SlotStateActive {
						if tok, tokErr := generateRandomHex(32); tokErr == nil {
							rec.LeaseTokenSHA256 = sha256Hex(tok)
							m.mu.Lock()
							m.leaseTokens[rec.SlotID] = internalLeaseToken{
								token:         tok,
								sessionSHA256: rec.SessionSHA256,
							}
							m.mu.Unlock()
						}
					}
					m.mu.Lock()
					m.slots[rec.SlotID] = &rec
					m.mu.Unlock()
					_ = m.persistLease(&rec)
					if rec.State == contracts.SlotStateActive {
						if gwCtrl, ok := m.deps.Gateway.(gatewayGitProxyController); ok {
							_, _ = gwCtrl.EnsureTokenBroker(rec.SlotID)
						}
						m.syncGatewayGitPolicy(ctx, rec.SlotID, rec.Repos)
					}
					liveSlotIDs[rec.SlotID] = true
					if rec.NetworkName != "" {
						liveNetworks[rec.NetworkName] = true
					}
					if rec.PrimaryContainerID != "" {
						liveContainers[rec.PrimaryContainerID] = true
					}
					if rec.GatewayContainerID != "" {
						liveContainers[rec.GatewayContainerID] = true
					}
				} else {
					// Vanished container: transition to evicting -> removed and clean residual resources.
					if contracts.CanTransition(rec.State, contracts.SlotStateEvicting) {
						rec.State = contracts.SlotStateEvicting
						_ = m.persistLease(&rec)
					}
					m.cleanupSlotResources(ctx, &rec, true)
					if contracts.CanTransition(rec.State, contracts.SlotStateRemoved) {
						rec.State = contracts.SlotStateRemoved
					}
					_ = os.Remove(leasePath)
				}

			default:
				// Stale creating, failed, releasing, evicting, or removed lease from previous crash.
				m.cleanupSlotResources(ctx, &rec, true)
				_ = os.Remove(leasePath)
			}
		}
	}

	// Clean up orphaned labeled containers and networks not belonging to any live re-attached slot
	// within this orchestrator instance.
	if m.deps.DockerInspect != nil {
		for _, ctr := range containers {
			if ctr.InstanceID != "" && m.instanceID != "" && ctr.InstanceID != m.instanceID {
				continue
			}
			if ctr.SlotID != "" && !liveSlotIDs[ctr.SlotID] && !liveContainers[ctr.ID] {
				_ = m.deps.DockerInspect.RemoveContainer(ctx, ctr.ID)
			}
		}
		for _, netName := range networks {
			if netName != "" && !liveNetworks[netName] {
				_ = m.deps.DockerInspect.RemoveNetwork(ctx, netName)
			}
		}
	}

	return nil
}

// Acquire creates or reuses a warm slot lease, enforcing pause, hierarchical holder quotas,
// --wait channel wakeups, config_source selection, snapshot builds, RAM-unlock preflight,
// and Caller Lifeline cleanup.
func (m *Manager) Acquire(ctx context.Context, req contracts.AcquireRequest) (*contracts.AcquireResponse, error) {
	holder := normalizeHolder(req.Holder)
	if holder == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "holder is required")
	}

	if m.Paused() {
		return nil, contracts.NewError(contracts.ErrPaused, "orchestrator is paused; new acquire requests are disabled")
	}

	isInline := strings.TrimSpace(req.InlineJSON) != ""
	hasDFInput := len(req.DevcontainerFiles) > 0
	if isInline && hasDFInput {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "inline_json and devcontainer_files cannot be used together")
	}

	cfgSource, err := normalizeConfigSource(req.ConfigSource)
	if err != nil {
		return nil, err
	}

	var sanitizedFiles map[string]string
	if hasDFInput {
		sanitizedFiles, err = config.ValidateAndSanitizeDevcontainerFiles(req.DevcontainerFiles)
		if err != nil {
			return nil, err
		}
		if fv, ok := m.deps.Validator.(devcontainerFilesValidator); ok {
			if err := fv.ValidateDevcontainerFiles(sanitizedFiles); err != nil {
				return nil, err
			}
		}
	}

	hasProject := strings.TrimSpace(req.Project) != ""
	if !isInline && !hasProject && !hasDFInput {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "either project, inline_json, or devcontainer_files is required")
	}

	ephemeral := req.Ephemeral || !hasProject

	var (
		projectKey         string
		projectLabel       string
		repoRoot           string
		mainRepoName       string
		devcontainerSource string
		devcontainerSHA    string
		differsFromRemote  *bool
		discovered         *contracts.DiscoveredConfig
	)

	if hasProject {
		if m.deps.ProjectMgr != nil {
			var id *contracts.ProjectIdentity
			if cloner, ok := m.deps.ProjectMgr.(contracts.ProjectCloner); ok {
				id, err = cloner.EnsureRepo(ctx, req.Project, req.ProjectRemoteHint)
			} else {
				id, err = m.deps.ProjectMgr.ResolveIdentity(ctx, req.Project)
			}
			if err != nil {
				return nil, mapAuthLockedError(err, contracts.SecretKindForge)
			}
			projectKey = id.ProjectKey
			projectLabel = id.ProjectLabel
			repoRoot = id.CanonicalRoot
			mainRepoName = filepath.Base(repoRoot)
		} else {
			abs, absErr := filepath.Abs(req.Project)
			if absErr != nil {
				return nil, contracts.WrapError(contracts.ErrProjectNotFound, "resolve project path", absErr)
			}
			if res, symErr := filepath.EvalSymlinks(abs); symErr == nil {
				abs = res
			}
			sum := sha256.Sum256([]byte(abs))
			projectKey = hex.EncodeToString(sum[:4])
			projectLabel = filepath.Base(abs)
			repoRoot = abs
			mainRepoName = filepath.Base(abs)
		}
	}

	if isInline {
		devcontainerSource = "inline"
		devcontainerSHA = sha256Hex(strings.TrimSpace(req.InlineJSON))
		if !hasProject {
			projectKey = devcontainerSHA[:8]
			projectLabel = "inline-" + projectKey
			mainRepoName = "workspace"
		}
		discovered, err = m.deps.ConfigLoader.Discover(ctx, "", req.InlineJSON)
		if err != nil {
			return nil, err
		}
		if _, err := m.deps.Validator.ValidateStatic(ctx, discovered); err != nil {
			return nil, err
		}
	} else {
		var (
			remoteFiles map[string]string
			hasRemote   bool
			remoteSHA   string
		)
		if repoRoot != "" {
			remoteFiles, err = config.ReadFilteredDevcontainerDir(repoRoot)
			if err != nil {
				return nil, err
			}
			hasRemote = config.HasDevcontainerJSON(remoteFiles)
			if hasRemote {
				remoteSHA = config.ComputeDevcontainerSHA256(remoteFiles)
			}
		}

		hasLocal := config.HasDevcontainerJSON(sanitizedFiles)
		localSHA := ""
		if hasLocal {
			localSHA = config.ComputeDevcontainerSHA256(sanitizedFiles)
		}

		switch cfgSource {
		case contracts.ConfigSourceLocal:
			if !hasLocal {
				return nil, contracts.NewDevcontainerMissingError("config_source=local requires devcontainer_files containing devcontainer.json")
			}
			devcontainerSource = "local"
			devcontainerSHA = localSHA
		case contracts.ConfigSourceRemote:
			if !hasRemote {
				loc := ".devcontainer"
				if repoRoot != "" {
					loc = filepath.Join(repoRoot, ".devcontainer")
				}
				return nil, contracts.NewDevcontainerMissingError(fmt.Sprintf("no devcontainer.json found in %s", loc))
			}
			devcontainerSource = "remote"
			devcontainerSHA = remoteSHA
		default:
			if hasLocal {
				devcontainerSource = "local"
				devcontainerSHA = localSHA
			} else if hasRemote {
				devcontainerSource = "remote"
				devcontainerSHA = remoteSHA
			} else {
				loc := ".devcontainer"
				if repoRoot != "" {
					loc = filepath.Join(repoRoot, ".devcontainer")
				}
				return nil, contracts.NewDevcontainerMissingError(fmt.Sprintf("no devcontainer.json found in %s", loc))
			}
		}

		if hasLocal && hasRemote && cfgSource != contracts.ConfigSourceRemote {
			differs := localSHA != remoteSHA
			differsFromRemote = &differs
		}

		if !hasProject {
			projectKey = devcontainerSHA[:8]
			projectLabel = "local-" + projectKey
			mainRepoName = "workspace"
		}

		if devcontainerSource == "local" {
			discovered, err = m.preflightLocalDevcontainer(ctx, repoRoot, sanitizedFiles)
			if err != nil {
				return nil, err
			}
		} else {
			discovered, err = m.deps.ConfigLoader.Discover(ctx, repoRoot, "")
			if err != nil {
				return nil, err
			}
			if _, err := m.deps.Validator.ValidateStatic(ctx, discovered); err != nil {
				return nil, err
			}
		}
	}

	mergedCfg := (*contracts.DevcontainerConfig)(nil)
	var additionalRepos []contracts.AdditionalRepoSpec
	if discovered != nil {
		mergedCfg = discovered.Merged
		additionalRepos = discovered.AdditionalRepos
	}

	var baseDomains, dataVolumes []string
	var forwardPorts []contracts.PortSpec
	var remoteUser string
	peakBytes := defaultSlotMemoryBytes
	var slotCPUs float64

	if mergedCfg != nil {
		if mergedCfg.HostRequirements != nil {
			if mergedCfg.HostRequirements.MemoryBytes != 0 {
				peakBytes = mergedCfg.HostRequirements.MemoryBytes
			}
			if mergedCfg.HostRequirements.CPUs > 0 {
				slotCPUs = mergedCfg.HostRequirements.CPUs
			}
		}
		forwardPorts = mergedCfg.ForwardPorts
		remoteUser = strings.TrimSpace(mergedCfg.RemoteUser)
		if remoteUser == "" {
			remoteUser = strings.TrimSpace(mergedCfg.ContainerUser)
		}
		if mergedCfg.Customizations != nil && mergedCfg.Customizations.AgentDevcontainer != nil {
			baseDomains = mergedCfg.Customizations.AgentDevcontainer.FirewallExtraDomains
			dataVolumes = mergedCfg.Customizations.AgentDevcontainer.DataVolumes
		}
	}

	if m.deps.Scheduler != nil {
		if err := m.deps.Scheduler.ValidateSlotPeak(peakBytes); err != nil {
			return nil, err
		}
		if err := m.deps.Scheduler.ValidateSlotCPU(slotCPUs); err != nil {
			return nil, err
		}
	}

	if repoRoot != "" && m.deps.Auth != nil {
		authCfg, authErr := m.deps.Auth.ResolveAuthConfig(ctx, repoRoot, projectKey)
		if authErr != nil {
			return nil, mapAuthLockedError(authErr, contracts.SecretKindForge)
		}
		if authCfg != nil {
			ctx = contracts.WithGitIdentity(ctx, authCfg.GitUserName, authCfg.GitUserEmail)
			if authCfg.SecretSource == contracts.SecretSourceRAM {
				forgeKey := strings.TrimSpace(authCfg.SecretKey)
				if forgeKey == "" {
					forgeKey = projectKey
				}
				if !m.deps.Auth.IsRAMUnlocked(contracts.SecretKindForge, forgeKey) {
					return nil, contracts.NewRAMLockedError(forgeKey, contracts.SecretKindForge, "")
				}
			}
			if authCfg.SigningSource == contracts.SigningSourceRAM {
				signingKey := strings.TrimSpace(authCfg.SigningKey)
				if signingKey == "" {
					signingKey = projectKey
				}
				if !m.deps.Auth.IsRAMUnlocked(contracts.SecretKindSigning, signingKey) {
					return nil, contracts.NewRAMLockedError(signingKey, contracts.SecretKindSigning, "")
				}
			}
		}
	}

	allowedHosts := mergeUniqueStrings(baseDomains, req.AllowHosts)

	// Warm clean slot reuse when neither --fresh-db, --refresh, nor inline mode is requested.
	if !req.FreshDB && !req.Refresh && !isInline {
		if reusedResp, ok, err := m.tryReuseWarmSlot(ctx, projectKey, holder, req, allowedHosts, devcontainerSource, devcontainerSHA, differsFromRemote); err != nil {
			return nil, err
		} else if ok {
			return reusedResp, nil
		}
	}

	idleLimit := m.idleLimitSec
	if ephemeral {
		idleLimit = m.ephemeralIdleLimitSec
	}

	slotID, rec, err := m.reserveSlotWithQuotaWait(ctx, holder, req, projectKey, projectLabel, repoRoot, mainRepoName, ephemeral, idleLimit, peakBytes, isInline, devcontainerSource, devcontainerSHA, differsFromRemote, allowedHosts, dataVolumes)
	if err != nil {
		return nil, err
	}

	var snapshotDir string
	abortCreating := func(cause error) (*contracts.AcquireResponse, error) {
		if snapshotDir != "" {
			_ = os.RemoveAll(snapshotDir)
			snapshotDir = ""
		}
		m.mu.Lock()
		if cur, ok := m.slots[slotID]; ok {
			if contracts.CanTransition(cur.State, contracts.SlotStateFailed) {
				cur.State = contracts.SlotStateFailed
				_ = m.persistLease(cur)
			}
			if contracts.CanTransition(cur.State, contracts.SlotStateRemoved) {
				cur.State = contracts.SlotStateRemoved
			}
			delete(m.slots, slotID)
			delete(m.leaseTokens, slotID)
		}
		m.mu.Unlock()

		// Use a short background cleanup context so cancelled caller ctx still cleans up containers/networks.
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		m.cleanupSlotResources(cleanCtx, rec, true)
		cancel()
		m.removeLeaseFile(slotID)
		m.notifyWaiters()

		if ctx.Err() != nil {
			return nil, contracts.WrapError(contracts.ErrCallerCancelled, "acquire cancelled by caller", ctx.Err())
		}
		return nil, cause
	}

	if ctx.Err() != nil {
		return abortCreating(ctx.Err())
	}

	// Start per-slot internal: true network & egress gateway BEFORE lifecycle hooks.
	if m.deps.Gateway != nil {
		gwID, netName, mappings, err := m.deps.Gateway.StartGateway(ctx, slotID, allowedHosts, forwardPorts)
		if err != nil {
			return abortCreating(err)
		}
		rec.GatewayContainerID = gwID
		if netName != "" {
			rec.NetworkName = netName
		}
		rec.ForwardPorts = mappings
	}

	if ctx.Err() != nil {
		return abortCreating(ctx.Err())
	}

	// Reset dataVolumes only when --fresh-db is requested.
	if req.FreshDB && len(dataVolumes) != 0 && m.deps.DockerInspect != nil {
		for _, dv := range dataVolumes {
			if volName := config.SlotDataVolumeName(slotID, dv); volName != "" {
				_ = m.deps.DockerInspect.RemoveVolume(ctx, volName)
			}
		}
	}

	if m.deps.DockerInspect != nil {
		if rec.WorkspaceVolume != "" {
			volLabels := map[string]string{
				"agent-devcontainer.slot": slotID,
				"agent-devcontainer.role": "workspace",
			}
			if m.instanceID != "" {
				volLabels[contracts.InstanceLabelKey] = m.instanceID
			}
			if err := m.deps.DockerInspect.EnsureVolume(ctx, rec.WorkspaceVolume, volLabels); err != nil {
				return abortCreating(err)
			}
		}
		for _, dv := range dataVolumes {
			if volName := config.SlotDataVolumeName(slotID, dv); volName != "" {
				volLabels := map[string]string{
					"agent-devcontainer.slot": slotID,
					"agent-devcontainer.role": "data",
				}
				if m.instanceID != "" {
					volLabels[contracts.InstanceLabelKey] = m.instanceID
				}
				if err := m.deps.DockerInspect.EnsureVolume(ctx, volName, volLabels); err != nil {
					return abortCreating(err)
				}
			}
		}
	}

	localRootDir := ""
	if devcontainerSource == "local" {
		if repoRoot != "" {
			if m.deps.StateDir != "" {
				snapshotDir = filepath.Join(m.deps.StateDir, "generated", slotID, "snapshot")
			} else {
				var mkErr error
				snapshotDir, mkErr = os.MkdirTemp("", "ado-snapshot-*")
				if mkErr != nil {
					return abortCreating(contracts.WrapError(contracts.ErrInternal, "create snapshot directory", mkErr))
				}
			}
			defer func() {
				if snapshotDir != "" {
					_ = os.RemoveAll(snapshotDir)
				}
			}()
			if err := extractGitHeadSnapshot(ctx, repoRoot, snapshotDir); err != nil {
				return abortCreating(err)
			}
			snapshotDC := filepath.Join(snapshotDir, ".devcontainer")
			if err := os.RemoveAll(snapshotDC); err != nil {
				return abortCreating(contracts.WrapError(contracts.ErrInternal, "clear snapshot .devcontainer", err))
			}
			if err := config.UnpackDevcontainerFiles(snapshotDC, sanitizedFiles); err != nil {
				return abortCreating(err)
			}
			localRootDir = snapshotDir
		} else {
			if m.deps.StateDir != "" {
				localRootDir = filepath.Join(m.deps.StateDir, "generated", slotID, "local-config")
			} else {
				tmpLocal, mkErr := os.MkdirTemp("", "ado-local-config-*")
				if mkErr != nil {
					return abortCreating(contracts.WrapError(contracts.ErrInternal, "create local-config directory", mkErr))
				}
				localRootDir = tmpLocal
				defer os.RemoveAll(tmpLocal)
			}
			localDC := filepath.Join(localRootDir, ".devcontainer")
			if err := os.RemoveAll(localDC); err != nil {
				return abortCreating(contracts.WrapError(contracts.ErrInternal, "clear local-config .devcontainer", err))
			}
			if err := config.UnpackDevcontainerFiles(localDC, sanitizedFiles); err != nil {
				return abortCreating(err)
			}
			if err := config.ValidateDevcontainerBuildPaths(localDC, localDC); err != nil {
				return abortCreating(err)
			}
		}

		discovered, err = m.deps.ConfigLoader.Discover(ctx, localRootDir, "")
		if err != nil {
			return abortCreating(err)
		}
		if _, err := m.deps.Validator.ValidateStatic(ctx, discovered); err != nil {
			return abortCreating(err)
		}
	}

	var plan *contracts.SanitizedComposePlan
	if m.deps.ConfigLoader != nil && discovered != nil && m.deps.StateDir != "" {
		plan, err = m.deps.ConfigLoader.GenerateSlotConfig(ctx, discovered, contracts.ComposeGenOptions{
			SlotID:          slotID,
			StateDir:        m.deps.StateDir,
			MainRepoName:    mainRepoName,
			WorkspaceVolume: rec.WorkspaceVolume,
			NetworkName:     rec.NetworkName,
			GatewayHost:     "gateway-" + slotID,
			GatewayPort:     3128,
			CPUs:            slotCPUs,
			MemoryBytes:     peakBytes,
			CgroupParent:    effectiveCgroupParent(m.deps.CgroupParent),
			DataVolumes:     dataVolumes,
		})
		if err != nil {
			return abortCreating(err)
		}
	}

	if ctx.Err() != nil {
		return abortCreating(ctx.Err())
	}

	var ctrID string
	if m.deps.Devcontainer != nil {
		if m.deps.Scheduler != nil {
			if err := m.deps.Scheduler.ValidateSlotPeak(peakBytes); err != nil {
				return abortCreating(err)
			}
			m.mu.Lock()
			m.execQueueDepth++
			m.mu.Unlock()

			releaseAdmit, err := m.deps.Scheduler.AdmitExec(ctx, slotID, peakBytes)

			m.mu.Lock()
			if m.execQueueDepth != 0 {
				m.execQueueDepth--
			}
			m.mu.Unlock()

			if err != nil {
				return abortCreating(err)
			}
			if releaseAdmit != nil {
				defer releaseAdmit()
			}
		}

		wsFolder := ""
		if plan != nil && plan.SlotDir != "" {
			wsFolder = plan.SlotDir
		} else if localRootDir != "" {
			wsFolder = localRootDir
		} else if repoRoot != "" {
			wsFolder = repoRoot
		} else {
			wsFolder = os.TempDir()
		}
		cfgPath := ""
		if plan != nil {
			cfgPath = plan.DevcontainerJSONPath
		}
		if cfgPath != "" {
			if postCfg, rcErr := m.deps.Devcontainer.ReadConfiguration(ctx, wsFolder, cfgPath); rcErr == nil && postCfg != nil {
				filteredCfg := sanitizeEngineInjectedPostRead(postCfg, rec.NetworkName)
				if _, vErr := m.deps.Validator.ValidatePostRead(ctx, filteredCfg, cfgPath); vErr != nil {
					return abortCreating(vErr)
				}
				if remoteUser == "" {
					if u := strings.TrimSpace(postCfg.RemoteUser); u != "" {
						remoteUser = u
					} else if u := strings.TrimSpace(postCfg.ContainerUser); u != "" {
						remoteUser = u
					}
				}
			}
			if req.Refresh || devcontainerSource == "local" {
				if err := m.deps.Devcontainer.Build(ctx, wsFolder, cfgPath, req.Refresh); err != nil {
					return abortCreating(err)
				}
			}
		}
		ctrID, err = m.deps.Devcontainer.Up(ctx, slotID, wsFolder, cfgPath)
		if snapshotDir != "" {
			_ = os.RemoveAll(snapshotDir)
			snapshotDir = ""
		}
		if err != nil {
			return abortCreating(err)
		}
		rec.PrimaryContainerID = ctrID
		remoteUser = m.resolveEffectiveRemoteUser(ctx, slotID, remoteUser)
		rec.RemoteUser = remoteUser
	} else if snapshotDir != "" {
		_ = os.RemoveAll(snapshotDir)
		snapshotDir = ""
	}

	if ctx.Err() != nil {
		return abortCreating(ctx.Err())
	}

	if m.deps.GitOps != nil && repoRoot != "" {
		var gitToken string
		if m.deps.Auth != nil {
			tok, tokErr := m.deps.Auth.MintGitToken(ctx, repoRoot, projectKey)
			if tokErr != nil {
				if contracts.IsCode(tokErr, contracts.ErrAuthLocked) || contracts.IsCode(tokErr, contracts.ErrRAMLocked) {
					return abortCreating(mapAuthLockedError(tokErr, contracts.SecretKindForge))
				}
				if len(additionalRepos) != 0 {
					return abortCreating(tokErr)
				}
			} else {
				gitToken = tok
			}
		}
		gitCtx := contracts.WithRemoteUser(ctx, remoteUser)
		repos, err := m.deps.GitOps.SetupSlotRepos(gitCtx, slotID, repoRoot, additionalRepos, gitToken)
		if err != nil {
			return abortCreating(err)
		}
		rec.Repos = repos
		m.syncGatewayGitPolicy(ctx, slotID, repos)
	}

	if repoRoot != "" && m.deps.Auth != nil && ctrID != "" {
		if _, err := m.deps.Auth.ProvisionSigningKey(ctx, repoRoot, projectKey, ctrID, remoteUser); err != nil {
			return abortCreating(mapAuthLockedError(err, contracts.SecretKindSigning))
		}
	}

	if ctx.Err() != nil {
		return abortCreating(ctx.Err())
	}

	leaseToken, err := generateRandomHex(32)
	if err != nil {
		return abortCreating(contracts.WrapError(contracts.ErrInternal, "generate lease token", err))
	}

	now := time.Now().UTC()
	m.mu.Lock()
	cur, ok := m.slots[slotID]
	if !ok || !contracts.CanTransition(cur.State, contracts.SlotStateActive) {
		m.mu.Unlock()
		return abortCreating(contracts.NewError(contracts.ErrInvalidState, "slot reservation lost before activation"))
	}
	rec.State = contracts.SlotStateActive
	rec.LeaseTokenSHA256 = sha256Hex(leaseToken)
	rec.SessionSHA256 = hashSessionID(req.SessionID)
	rec.RootSessionSHA256 = hashSessionID(req.RootSessionID)
	rec.LastActivityAt = now
	*cur = *rec
	m.leaseTokens[slotID] = internalLeaseToken{
		token:         leaseToken,
		sessionSHA256: cur.SessionSHA256,
	}
	err = m.persistLease(cur)
	m.mu.Unlock()
	if err != nil {
		return abortCreating(err)
	}

	return buildAcquireResponse(rec, false), nil
}

func (m *Manager) tryReuseWarmSlot(
	ctx context.Context,
	projectKey string,
	holder string,
	req contracts.AcquireRequest,
	allowedHosts []string,
	devcontainerSource string,
	devcontainerSHA string,
	differsFromRemote *bool,
) (*contracts.AcquireResponse, bool, error) {
	callerSessHash := hashSessionID(req.SessionID)
	callerRootHash := hashSessionID(req.RootSessionID)
	m.mu.Lock()
	var candidate *contracts.LeaseRecord
	for _, s := range m.slots {
		if s.State != contracts.SlotStateParked || s.ProjectKey != projectKey {
			continue
		}
		if req.SlotID != "" && s.SlotID != req.SlotID {
			continue
		}
		if s.Holder != "" && s.Holder != holder {
			continue
		}
		if s.SessionSHA256 != "" {
			sameOwner := callerSessHash != "" && constantTimeHexEqual(callerSessHash, s.SessionSHA256)
			sameCoord := s.RootSessionSHA256 != "" && ((callerSessHash != "" && constantTimeHexEqual(callerSessHash, s.RootSessionSHA256)) || (callerRootHash != "" && constantTimeHexEqual(callerRootHash, s.RootSessionSHA256)))
			if !sameOwner && !sameCoord {
				continue
			}
		}
		if s.DevcontainerSHA256 != devcontainerSHA || s.DevcontainerSource != devcontainerSource {
			continue
		}
		if !contracts.CanTransition(s.State, contracts.SlotStateActive) {
			continue
		}
		// Claim candidate under lock so no concurrent acquire or FastClean picks/evicts it.
		s.State = contracts.SlotStateActive
		s.LastActivityAt = time.Now().UTC()
		m.activeExecs[s.SlotID]++
		cp := *s
		candidate = &cp
		break
	}
	m.mu.Unlock()

	if candidate == nil {
		return nil, false, nil
	}
	defer func() {
		m.mu.Lock()
		if m.activeExecs[candidate.SlotID] <= 1 {
			delete(m.activeExecs, candidate.SlotID)
		} else {
			m.activeExecs[candidate.SlotID]--
		}
		m.mu.Unlock()
	}()

	revertParked := func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = m.stopSlotContainers(cleanCtx, candidate)
		cancel()
		m.mu.Lock()
		if cur, ok := m.slots[candidate.SlotID]; ok && contracts.CanTransition(cur.State, contracts.SlotStateParked) {
			cur.State = contracts.SlotStateParked
		}
		m.mu.Unlock()
	}

	// Parked slots have stopped containers; start gateway first and ensure devcontainer is running.
	candidateForStart := *candidate
	candidateForStart.State = contracts.SlotStateParked
	if _, err := m.ensureSlotRunning(ctx, &candidateForStart, allowedHosts); err != nil {
		revertParked()
		return nil, false, err
	}
	candidate.GatewayContainerID = candidateForStart.GatewayContainerID
	candidate.PrimaryContainerID = candidateForStart.PrimaryContainerID
	candidate.NetworkName = candidateForStart.NetworkName
	candidate.ForwardPorts = candidateForStart.ForwardPorts
	candidate.RemoteUser = candidateForStart.RemoteUser

	if m.deps.GitOps != nil && len(candidate.Repos) != 0 {
		gitCtx := contracts.WithRemoteUser(ctx, candidate.RemoteUser)
		inspected, err := m.deps.GitOps.InspectSlotRepos(gitCtx, candidate.SlotID, candidate.Repos, "")
		if err != nil {
			revertParked()
			return nil, false, nil
		}
		for _, r := range inspected {
			if r.Dirty || r.Untracked != 0 {
				revertParked()
				return nil, false, nil
			}
		}
		if err := m.deps.GitOps.ResetWarmSlot(gitCtx, candidate.SlotID, inspected); err != nil {
			revertParked()
			return nil, false, err
		}
		candidate.Repos = inspected
	}
	m.syncGatewayGitPolicy(ctx, candidate.SlotID, candidate.Repos)

	if m.deps.Gateway != nil {
		if _, isResumer := m.deps.Gateway.(gatewayPauserResumer); !isResumer {
			if err := m.deps.Gateway.UpdateAllowedHosts(ctx, candidate.SlotID, allowedHosts); err != nil {
				revertParked()
				return nil, false, err
			}
		}
	}

	leaseToken, err := generateRandomHex(32)
	if err != nil {
		revertParked()
		return nil, false, contracts.WrapError(contracts.ErrInternal, "generate lease token", err)
	}

	m.mu.Lock()
	cur, ok := m.slots[candidate.SlotID]
	if !ok {
		m.mu.Unlock()
		return nil, false, nil
	}
	cur.Holder = holder
	cur.AllowedHosts = append([]string(nil), allowedHosts...)
	cur.PrimaryContainerID = candidate.PrimaryContainerID
	cur.GatewayContainerID = candidate.GatewayContainerID
	cur.NetworkName = candidate.NetworkName
	if candidate.RemoteUser != "" {
		cur.RemoteUser = candidate.RemoteUser
	}
	cur.ForwardPorts = copyStringMap(candidate.ForwardPorts)
	cur.DiffersFromRemote = copyBoolPtr(differsFromRemote)
	cur.LeaseTokenSHA256 = sha256Hex(leaseToken)
	cur.SessionSHA256 = hashSessionID(req.SessionID)
	cur.RootSessionSHA256 = hashSessionID(req.RootSessionID)
	m.leaseTokens[cur.SlotID] = internalLeaseToken{
		token:         leaseToken,
		sessionSHA256: cur.SessionSHA256,
	}
	cur.LastActivityAt = time.Now().UTC()
	cur.Repos = candidate.Repos
	cur.Reason = ""
	cp := *cur
	cp.DiffersFromRemote = copyBoolPtr(cur.DiffersFromRemote)
	_ = m.persistLease(cur)
	m.mu.Unlock()

	return buildAcquireResponse(&cp, true), true, nil
}

func (m *Manager) reserveSlotWithQuotaWait(
	ctx context.Context,
	holder string,
	req contracts.AcquireRequest,
	projectKey, projectLabel, repoRoot, mainRepoName string,
	ephemeral bool,
	idleLimit, peakBytes int64,
	isInline bool,
	devcontainerSource, devcontainerSHA string,
	differsFromRemote *bool,
	allowedHosts, dataVolumes []string,
) (string, *contracts.LeaseRecord, error) {
	var deadline time.Time
	hasTimeout := req.TimeoutSec != 0
	if hasTimeout {
		deadline = time.Now().Add(time.Duration(req.TimeoutSec) * time.Second)
	}

	for {
		m.mu.Lock()
		if m.paused {
			m.mu.Unlock()
			return "", nil, contracts.NewError(contracts.ErrPaused, "orchestrator is paused; new acquire requests are disabled")
		}

		if req.SlotID != "" {
			if existing, exists := m.slots[req.SlotID]; exists && existing.State.IsLive() {
				m.mu.Unlock()
				return "", nil, contracts.NewError(contracts.ErrSlotBusy, fmt.Sprintf("slot %q is already in state %s", req.SlotID, existing.State))
			}
		}

		quotaPrefix, quotaErr := m.checkHolderQuotaLocked(holder)
		if quotaErr == nil {
			slotID := strings.TrimSpace(req.SlotID)
			if slotID == "" {
				slotID = "slot-" + randHex6()
			}
			now := time.Now().UTC()
			rec := &contracts.LeaseRecord{
				SlotID:             slotID,
				ProjectKey:         projectKey,
				ProjectLabel:       projectLabel,
				RepoRoot:           repoRoot,
				MainRepoName:       mainRepoName,
				State:              contracts.SlotStateCreating,
				Holder:             holder,
				Ephemeral:          ephemeral,
				IdleLimitSec:       idleLimit,
				CreatedAt:          now,
				LastActivityAt:     now,
				InlineConfig:       isInline,
				InlineConfigJSON:   req.InlineJSON,
				DevcontainerSource: devcontainerSource,
				DevcontainerSHA256: devcontainerSHA,
				DiffersFromRemote:  copyBoolPtr(differsFromRemote),
				AllowedHosts:       append([]string(nil), allowedHosts...),
				DataVolumes:        append([]string(nil), dataVolumes...),
				WorkspaceVolume:    "ado-ws-" + slotID,
				NetworkName:        "ado-net-" + slotID,
				RAMPeakBytes:       peakBytes,
				RAMLimitBytes:      peakBytes,
			}
			m.slots[slotID] = rec
			_ = m.persistLease(rec)
			cp := *rec
			cp.DiffersFromRemote = copyBoolPtr(rec.DiffersFromRemote)
			m.mu.Unlock()
			return slotID, &cp, nil
		}

		// Try evicting an unclaimed or expired slot before rejecting/waiting.
		evictTarget := m.popEvictableSlotLocked()
		if evictTarget != nil {
			m.mu.Unlock()
			m.evictClaimedSlot(ctx, evictTarget)
			continue
		}

		if !req.Wait {
			m.mu.Unlock()
			return "", nil, contracts.NewError(
				contracts.ErrQuotaExceeded,
				fmt.Sprintf("holder quota exceeded for prefix %q", quotaPrefix),
			).WithRetryable(true)
		}

		// Register channel waiter before releasing lock.
		waitID, ch := m.addWaiterLocked()
		m.mu.Unlock()

		var timerC <-chan time.Time
		var timer *time.Timer
		if hasTimeout {
			rem := time.Until(deadline)
			if rem <= 0 {
				m.removeWaiter(waitID)
				return "", nil, contracts.NewError(contracts.ErrTimeout, "timed out waiting for slot quota")
			}
			timer = time.NewTimer(rem)
			timerC = timer.C
		}

		select {
		case <-ch:
			if timer != nil {
				timer.Stop()
			}
			m.removeWaiter(waitID)
		case <-timerC:
			m.removeWaiter(waitID)
			return "", nil, contracts.NewError(contracts.ErrTimeout, "timed out waiting for slot quota")
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			m.removeWaiter(waitID)
			return "", nil, contracts.WrapError(contracts.ErrCallerCancelled, "caller cancelled while waiting for slot quota", ctx.Err())
		}
	}
}

// Release verifies clean/delivered workspace (unless --discard or ephemeral), tears down slot resources,
// transitions to removed, and wakes any --wait acquirers.
func (m *Manager) Release(ctx context.Context, req contracts.ReleaseRequest) (*contracts.ReleaseResponse, error) {
	holder := normalizeHolder(req.Holder)

	m.mu.Lock()
	rec, ok := m.slots[req.SlotID]
	if !ok {
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q not found", req.SlotID))
	}
	if err := m.authorizeLifecycleLocked(rec, holder, req.SessionID, req.RootSessionID, req.Takeover, req.Operator); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if rec.State != contracts.SlotStateActive && rec.State != contracts.SlotStateParked {
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("slot %q cannot be released from state %s", req.SlotID, rec.State))
	}
	if m.activeExecs[req.SlotID] != 0 {
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrSlotBusy, fmt.Sprintf("slot %q has active foreground exec commands", req.SlotID))
	}
	cp := *rec
	cp.Repos = append([]contracts.RepoStatus(nil), rec.Repos...)
	m.mu.Unlock()

	if !req.Discard && !cp.Ephemeral && m.deps.GitOps != nil && len(cp.Repos) != 0 {
		var gitToken string
		needsRemoteToken := false
		for _, r := range cp.Repos {
			if r.Mode == contracts.RepoModeRW && r.HasRemote {
				needsRemoteToken = true
				break
			}
		}
		if needsRemoteToken && m.deps.Auth != nil && cp.RepoRoot != "" {
			tok, tokErr := m.deps.Auth.MintGitToken(ctx, cp.RepoRoot, cp.ProjectKey)
			if tokErr != nil {
				return nil, mapAuthLockedError(tokErr, contracts.SecretKindForge)
			}
			gitToken = tok
		}

		allDelivered, updated, err := m.deps.GitOps.VerifyDelivered(contracts.WithRemoteUser(ctx, cp.RemoteUser), req.SlotID, cp.Repos, gitToken)
		if err != nil {
			return nil, err
		}
		for _, r := range updated {
			if r.Mode == contracts.RepoModeRW && (r.Dirty || r.Untracked != 0) {
				return nil, contracts.NewError(
					contracts.ErrDirtyWorkspace,
					fmt.Sprintf("repository %q has uncommitted or untracked changes", r.Name),
				).WithHint("Commit and push your changes, or pass --discard.")
			}
		}
		if !allDelivered {
			return nil, contracts.NewError(
				contracts.ErrUndeliveredCommits,
				"repository has undelivered local commits",
			).WithHint("Push or merge commits to origin (or run set_remote + push), or pass --discard.")
		}
	}

	m.mu.Lock()
	cur, ok := m.slots[req.SlotID]
	if !ok {
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q not found", req.SlotID))
	}
	if !contracts.CanTransition(cur.State, contracts.SlotStateReleasing) {
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("slot %q cannot transition from %s to releasing", req.SlotID, cur.State))
	}
	cur.State = contracts.SlotStateReleasing
	_ = m.persistLease(cur)
	cp = *cur
	m.mu.Unlock()

	m.cleanupSlotResources(ctx, &cp, true)

	m.mu.Lock()
	if cur2, ok := m.slots[req.SlotID]; ok {
		if contracts.CanTransition(cur2.State, contracts.SlotStateRemoved) {
			cur2.State = contracts.SlotStateRemoved
		}
		delete(m.slots, req.SlotID)
		delete(m.leaseTokens, req.SlotID)
	}
	m.mu.Unlock()
	m.removeLeaseFile(req.SlotID)
	m.notifyWaiters()

	return &contracts.ReleaseResponse{
		SlotID:   req.SlotID,
		State:    contracts.SlotStateRemoved,
		Released: true,
	}, nil
}

// Park suspends an active slot while stopping all slot containers (devcontainer and gateway)
// and preserving its lease and workspace volume.
func (m *Manager) Park(ctx context.Context, req contracts.ParkRequest) (*contracts.ParkResponse, error) {
	holder := normalizeHolder(req.Holder)

	m.mu.Lock()
	rec, ok := m.slots[req.SlotID]
	if !ok {
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q not found", req.SlotID))
	}
	if err := m.authorizeLifecycleLocked(rec, holder, req.SessionID, req.RootSessionID, req.Takeover, req.Operator); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if !contracts.CanTransition(rec.State, contracts.SlotStateParked) {
		state := rec.State
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("cannot park slot in state %s", state))
	}
	if m.activeExecs[req.SlotID] != 0 {
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrSlotBusy, fmt.Sprintf("slot %q has active foreground exec commands", req.SlotID))
	}
	snap := *rec
	m.activeExecs[req.SlotID]++
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if m.activeExecs[req.SlotID] <= 1 {
			delete(m.activeExecs, req.SlotID)
		} else {
			m.activeExecs[req.SlotID]--
		}
		m.mu.Unlock()
	}()

	if err := m.stopSlotContainers(ctx, &snap); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.slots[req.SlotID]
	if !ok {
		return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q not found", req.SlotID))
	}
	if !contracts.CanTransition(cur.State, contracts.SlotStateParked) {
		return nil, contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("cannot park slot in state %s", cur.State))
	}
	cur.State = contracts.SlotStateParked
	cur.Reason = req.Reason
	cur.LastActivityAt = time.Now().UTC()
	delete(m.leaseTokens, cur.SlotID)
	if err := m.persistLease(cur); err != nil {
		return nil, err
	}
	return &contracts.ParkResponse{
		SlotID: cur.SlotID,
		State:  cur.State,
	}, nil
}

// Resume returns a matching live slot, restores a rescue archive into a fresh slot,
// or acquires a slot and checks out a branch from origin.
func (m *Manager) Resume(ctx context.Context, req contracts.ResumeRequest) (*contracts.ResumeResponse, error) {
	target := strings.TrimSpace(req.SlotID)
	if target == "" {
		target = strings.TrimSpace(req.Target)
	}
	if target == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "resume target or slot_id is required")
	}
	holder := normalizeHolder(req.Holder)

	// 1. Check matching live slot by SlotID or branch name.
	m.mu.Lock()
	var matched *contracts.LeaseRecord
	for _, s := range m.slots {
		if s.State != contracts.SlotStateActive && s.State != contracts.SlotStateParked {
			continue
		}
		if s.SlotID == target {
			matched = s
			break
		}
		for _, r := range s.Repos {
			if r.Branch == target {
				matched = s
				break
			}
		}
		if matched != nil {
			break
		}
	}
	if matched != nil {
		if err := m.authorizeLifecycleLocked(matched, holder, req.SessionID, req.RootSessionID, req.Takeover, req.Operator); err != nil {
			m.mu.Unlock()
			return nil, err
		}
		newSessHash := hashSessionID(req.SessionID)
		sessionChanging := newSessHash != "" && !constantTimeHexEqual(newSessHash, matched.SessionSHA256)
		if (req.Takeover || sessionChanging) && m.activeExecs[matched.SlotID] != 0 {
			m.mu.Unlock()
			return nil, contracts.NewError(contracts.ErrSlotBusy, fmt.Sprintf("slot %q has active foreground exec commands", matched.SlotID))
		}
		snap := *matched
		snap.AllowedHosts = append([]string(nil), matched.AllowedHosts...)
		snap.DataVolumes = append([]string(nil), matched.DataVolumes...)
		snap.ForwardPorts = copyStringMap(matched.ForwardPorts)
		snap.Repos = append([]contracts.RepoStatus(nil), matched.Repos...)
		m.activeExecs[matched.SlotID]++
		m.mu.Unlock()

		releaseActive := func() {
			m.mu.Lock()
			if m.activeExecs[snap.SlotID] <= 1 {
				delete(m.activeExecs, snap.SlotID)
			} else {
				m.activeExecs[snap.SlotID]--
			}
			m.mu.Unlock()
		}

		recreated, ensureErr := m.ensureSlotRunning(ctx, &snap, req.AllowHosts)
		if ensureErr != nil {
			releaseActive()
			return nil, ensureErr
		}
		m.syncGatewayGitPolicy(ctx, snap.SlotID, snap.Repos)
		if ghInst, ok := m.deps.GitOps.(slotGHInstaller); ok {
			_ = ghInst.InstallSlotGH(ctx, snap.SlotID)
		}

		leaseToken, err := generateRandomHex(32)
		if err != nil {
			releaseActive()
			return nil, contracts.WrapError(contracts.ErrInternal, "generate lease token", err)
		}

		m.mu.Lock()
		if m.activeExecs[snap.SlotID] <= 1 {
			delete(m.activeExecs, snap.SlotID)
		} else {
			m.activeExecs[snap.SlotID]--
		}
		cur, ok := m.slots[snap.SlotID]
		if !ok {
			m.mu.Unlock()
			return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q not found", snap.SlotID))
		}
		if cur.State == contracts.SlotStateParked && contracts.CanTransition(cur.State, contracts.SlotStateActive) {
			cur.State = contracts.SlotStateActive
		}
		if holder != "" {
			cur.Holder = holder
		}
		cur.PrimaryContainerID = snap.PrimaryContainerID
		cur.GatewayContainerID = snap.GatewayContainerID
		cur.NetworkName = snap.NetworkName
		if snap.RemoteUser != "" {
			cur.RemoteUser = snap.RemoteUser
		}
		cur.ForwardPorts = copyStringMap(snap.ForwardPorts)
		cur.AllowedHosts = mergeUniqueStrings(cur.AllowedHosts, req.AllowHosts)
		cur.LeaseTokenSHA256 = sha256Hex(leaseToken)
		if newSessHash != "" {
			cur.SessionSHA256 = newSessHash
		}
		newRootHash := hashSessionID(req.RootSessionID)
		if req.Takeover {
			if newRootHash != "" {
				cur.RootSessionSHA256 = newRootHash
			} else {
				cur.RootSessionSHA256 = cur.SessionSHA256
			}
		} else if newRootHash != "" {
			cur.RootSessionSHA256 = newRootHash
		}
		m.leaseTokens[cur.SlotID] = internalLeaseToken{
			token:         leaseToken,
			sessionSHA256: cur.SessionSHA256,
		}
		cur.LastActivityAt = time.Now().UTC()
		cur.Reason = ""
		cp := *cur
		_ = m.persistLease(cur)
		m.mu.Unlock()

		return &contracts.ResumeResponse{
			AcquireResponse: *buildAcquireResponse(&cp, !recreated),
			RestoredFrom:    "slot:" + cp.SlotID,
		}, nil
	}
	m.mu.Unlock()

	if holder == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "holder is required")
	}

	// 2. Check rescue archive by ID.
	if m.deps.Rescue != nil {
		if insp, err := m.deps.Rescue.Inspect(ctx, target); err == nil && insp != nil {
			proj := strings.TrimSpace(req.Project)
			if proj == "" {
				proj = insp.Metadata.RepoRoot
			}
			acq, err := m.Acquire(ctx, contracts.AcquireRequest{
				Project:       proj,
				Holder:        holder,
				SessionID:     req.SessionID,
				RootSessionID: req.RootSessionID,
				AllowHosts:    req.AllowHosts,
			})
			if err != nil {
				return nil, err
			}
			if _, err := m.deps.Rescue.RestoreArchive(ctx, target, acq.SlotID, insp.Metadata.RepoRoot); err != nil {
				cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_, _ = m.Release(cleanCtx, contracts.ReleaseRequest{
					SlotID:   acq.SlotID,
					Holder:   holder,
					Discard:  true,
					Operator: true,
				})
				cancel()
				if ctx.Err() != nil {
					return nil, contracts.WrapError(contracts.ErrCallerCancelled, "resume cancelled by caller", ctx.Err())
				}
				return nil, err
			}
			return &contracts.ResumeResponse{
				AcquireResponse: *acq,
				RestoredFrom:    "archive:" + target,
			}, nil
		}
	}

	// 3. Resume from remote branch on project.
	if strings.TrimSpace(req.Project) == "" {
		return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("no live slot or rescue archive found for %q (provide project to resume branch)", target))
	}
	acq, err := m.Acquire(ctx, contracts.AcquireRequest{
		Project:       req.Project,
		Holder:        holder,
		SessionID:     req.SessionID,
		RootSessionID: req.RootSessionID,
		AllowHosts:    req.AllowHosts,
	})
	if err != nil {
		return nil, err
	}
	if m.deps.Devcontainer != nil {
		if m.deps.Scheduler != nil {
			peak := defaultSlotMemoryBytes
			if slotRec, ok := m.GetSlot(acq.SlotID); ok && slotRec.RAMPeakBytes != 0 {
				peak = slotRec.RAMPeakBytes
			}
			if err := m.deps.Scheduler.ValidateSlotPeak(peak); err == nil {
				if rel, aErr := m.deps.Scheduler.AdmitExec(ctx, acq.SlotID, peak); aErr == nil && rel != nil {
					defer rel()
				} else if aErr != nil {
					cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					_, _ = m.Release(cleanCtx, contracts.ReleaseRequest{SlotID: acq.SlotID, Holder: holder, Discard: true, Operator: true})
					cancel()
					return nil, aErr
				}
			}
		}
		repoPath := "/workspaces/" + acq.ProjectLabel
		if len(acq.Repos) != 0 && acq.Repos[0].Path != "" {
			repoPath = acq.Repos[0].Path
		}
		code, _, stderr, execErr := m.deps.Devcontainer.Exec(ctx, acq.SlotID, "", []string{"git", "-C", repoPath, "checkout", target}, nil)
		if execErr != nil || code != 0 {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			_, _ = m.Release(cleanCtx, contracts.ReleaseRequest{
				SlotID:   acq.SlotID,
				Holder:   holder,
				Discard:  true,
				Operator: true,
			})
			cancel()
			if ctx.Err() != nil {
				return nil, contracts.WrapError(contracts.ErrCallerCancelled, "resume cancelled by caller", ctx.Err())
			}
			return nil, contracts.WrapError(contracts.ErrSlotNotFound, fmt.Sprintf("checkout branch %q failed (%s)", target, strings.TrimSpace(stderr)), execErr)
		}
	}
	return &contracts.ResumeResponse{
		AcquireResponse: *acq,
		RestoredFrom:    "branch:" + target,
	}, nil
}

// Exec validates lease_token via constant-time SHA-256 comparison, rejects non-active slots,
// admits via Scheduler.AdmitExec without injecting forge tokens, and updates LastActivityAt.
func (m *Manager) Exec(ctx context.Context, req contracts.ExecRequest) (*contracts.ExecResponse, error) {
	if strings.TrimSpace(req.SlotID) == "" || len(req.Command) == 0 {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "slot_id and command are required")
	}

	m.mu.Lock()
	rec, ok := m.slots[req.SlotID]
	if !ok {
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q not found", req.SlotID))
	}
	if !rec.State.AllowsExecAndWrite() {
		state := rec.State
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("slot %q is in state %s (must be active for exec)", req.SlotID, state))
	}
	if err := m.authorizeMutationLocked(rec, req.SessionID, req.LeaseToken, req.Operator); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	resolvedCwd, err := resolveExecCwd(req.Cwd)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	peakBytes := rec.RAMPeakBytes
	if peakBytes <= 0 {
		peakBytes = defaultSlotMemoryBytes
	}
	ramLimitBytes := rec.RAMLimitBytes
	if ramLimitBytes <= 0 {
		ramLimitBytes = peakBytes
	}
	containerID := rec.PrimaryContainerID
	cgroupPath := rec.CgroupPath
	copiedRepos := append([]contracts.RepoStatus(nil), rec.Repos...)
	mainRepoName := rec.MainRepoName
	hasRepoRoot := strings.TrimSpace(rec.RepoRoot) != ""
	rec.LastActivityAt = time.Now().UTC()
	m.activeExecs[req.SlotID]++
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if cur, exists := m.slots[req.SlotID]; exists {
			cur.LastActivityAt = time.Now().UTC()
			_ = m.persistLease(cur)
		}
		if m.activeExecs[req.SlotID] <= 1 {
			delete(m.activeExecs, req.SlotID)
		} else {
			m.activeExecs[req.SlotID]--
		}
		m.mu.Unlock()
	}()

	if m.deps.Scheduler != nil {
		if err := m.deps.Scheduler.ValidateSlotPeak(peakBytes); err != nil {
			return nil, err
		}
		m.mu.Lock()
		m.execQueueDepth++
		m.mu.Unlock()

		releaseAdmit, err := m.deps.Scheduler.AdmitExec(ctx, req.SlotID, peakBytes)

		m.mu.Lock()
		if m.execQueueDepth > 0 {
			m.execQueueDepth--
		}
		m.mu.Unlock()

		if err != nil {
			return nil, err
		}
		if releaseAdmit != nil {
			defer releaseAdmit()
		}
	}

	if m.deps.Devcontainer == nil {
		return nil, contracts.NewError(contracts.ErrInternal, "DevcontainerRunner is not configured")
	}

	execCtx := ctx
	var cancel context.CancelFunc
	if req.TimeoutSec > 0 {
		execCtx, cancel = context.WithTimeout(ctx, time.Duration(req.TimeoutSec)*time.Second)
		defer cancel()
	}

	// Never inject forge tokens into slot_exec; copy caller-supplied env only.
	safeEnv := copyEnvWithoutForgeTokens(req.Env)

	execCwd := resolvedCwd
	cmdToRun := req.Command
	if execCwd == "" {
		mainDir := ""
		if len(copiedRepos) > 0 && strings.TrimSpace(copiedRepos[0].Path) != "" {
			mainDir = strings.TrimSpace(copiedRepos[0].Path)
		} else if hasRepoRoot && strings.TrimSpace(mainRepoName) != "" {
			mainDir = "/workspaces/" + strings.TrimSpace(mainRepoName)
		}
		var shellCmd string
		if mainDir != "" {
			qDir := "'" + strings.ReplaceAll(mainDir, "'", `'\''`) + "'"
			shellCmd = fmt.Sprintf("if [ -d %s ]; then cd %s; elif [ -d /workspaces ]; then cd /workspaces; fi; exec \"$@\"", qDir, qDir)
		} else {
			shellCmd = `if [ -d /workspaces ]; then cd /workspaces; fi; exec "$@"`
		}
		cmdToRun = append([]string{"sh", "-c", shellCmd, "_"}, req.Command...)
	}

	cgroupRoot := scheduler.DefaultCgroupRoot
	if cp := strings.TrimSpace(m.deps.CgroupParent); cp != "" {
		cgroupRoot = filepath.Join("/sys/fs/cgroup", strings.TrimPrefix(cp, "/"))
	}
	cgroupDir := scheduler.ResolveContainerCgroupDir(cgroupRoot, cgroupPath, containerID)
	beforeOOMKills, _, _ := scheduler.ReadCgroupOOMKills(cgroupDir)

	start := time.Now()
	code, stdout, stderr, err := m.deps.Devcontainer.Exec(execCtx, req.SlotID, execCwd, cmdToRun, safeEnv)
	durMs := time.Since(start).Milliseconds()

	resp := &contracts.ExecResponse{
		SlotID:     req.SlotID,
		ExitCode:   code,
		Stdout:     stdout,
		Stderr:     stderr,
		DurationMs: durMs,
	}
	if cgroupDir == "" {
		cgroupDir = scheduler.ResolveContainerCgroupDir(cgroupRoot, cgroupPath, containerID)
	}
	if afterOOMKills, oomOK, _ := scheduler.ReadCgroupOOMKills(cgroupDir); oomOK && afterOOMKills > beforeOOMKills {
		resp.OOMKilled = true
		resp.RAMLimitBytes = ramLimitBytes
		if obsPeak, peakOK, _ := scheduler.ReadCgroupMemoryPeak(cgroupDir); peakOK && obsPeak > 0 {
			resp.RAMObservedPeakBytes = obsPeak
		}
		var poolLimit int64
		if m.deps.Scheduler != nil {
			if snap, _, snapErr := m.deps.Scheduler.Snapshot(ctx); snapErr == nil && snap.PoolLimitBytes > 0 {
				poolLimit = snap.PoolLimitBytes
			}
		}
		if poolLimit > 0 {
			resp.RAMHint = fmt.Sprintf("Command was killed by container OOM (slot limit %d bytes, pool max %d bytes). Raise hostRequirements.memory in .devcontainer/devcontainer.json after measuring /sys/fs/cgroup/memory.peak.", ramLimitBytes, poolLimit)
		} else {
			resp.RAMHint = fmt.Sprintf("Command was killed by container OOM (slot limit %d bytes). Raise hostRequirements.memory in .devcontainer/devcontainer.json after measuring /sys/fs/cgroup/memory.peak.", ramLimitBytes)
		}
	}

	if err != nil {
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			return nil, contracts.WrapError(contracts.ErrTimeout, "exec command timed out", err)
		}
		return resp, err
	}

	return resp, nil
}

func resolveExecCwd(rawCwd string) (string, error) {
	trimmed := strings.TrimSpace(rawCwd)
	if trimmed == "" {
		return "", nil
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", contracts.NewError(contracts.ErrPathEscape, "exec cwd must not contain NUL bytes")
	}
	if len(trimmed) >= 2 && ((trimmed[0] >= 'A' && trimmed[0] <= 'Z') || (trimmed[0] >= 'a' && trimmed[0] <= 'z')) && trimmed[1] == ':' {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("exec cwd %q escapes /workspaces", rawCwd))
	}
	norm := strings.ReplaceAll(trimmed, "\\", "/")
	if strings.HasPrefix(norm, "//") {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("exec cwd %q escapes /workspaces", rawCwd))
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("exec cwd %q contains parent traversal", rawCwd))
		}
	}
	if strings.HasPrefix(norm, "/") {
		cleaned := path.Clean(norm)
		if cleaned != "/workspaces" && !strings.HasPrefix(cleaned, "/workspaces/") {
			return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("exec cwd %q must be inside /workspaces", rawCwd))
		}
		return cleaned, nil
	}
	cleaned := path.Clean(norm)
	if cleaned == "." || cleaned == "" {
		return "/workspaces", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("exec cwd %q escapes /workspaces", rawCwd))
	}
	return path.Join("/workspaces", cleaned), nil
}

// LeaseCheck verifies an active lease and optional project, session_id (sha256), and token_sha256.
func (m *Manager) LeaseCheck(ctx context.Context, req contracts.LeaseCheckRequest) (*contracts.LeaseCheckResponse, error) {
	resolvedProjectKey := ""
	if p := strings.TrimSpace(req.Project); p != "" && m.deps.ProjectMgr != nil {
		type keyLabelLookuper interface {
			LookupByKeyOrLabel(ctx context.Context, keyOrLabel string) (*contracts.ProjectIdentity, error)
		}
		if lk, ok := m.deps.ProjectMgr.(keyLabelLookuper); ok {
			if id, err := lk.LookupByKeyOrLabel(ctx, p); err == nil && id != nil {
				resolvedProjectKey = id.ProjectKey
			}
		}
		if resolvedProjectKey == "" {
			if id, err := m.deps.ProjectMgr.ResolveIdentity(ctx, p); err == nil && id != nil {
				resolvedProjectKey = id.ProjectKey
			}
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	rec, ok := m.slots[req.SlotID]
	if !ok {
		return &contracts.LeaseCheckResponse{
			Valid:  false,
			SlotID: req.SlotID,
			Reason: "slot not found",
		}, nil
	}
	if rec.State != contracts.SlotStateActive {
		return &contracts.LeaseCheckResponse{
			Valid:             false,
			SlotID:            rec.SlotID,
			State:             rec.State,
			Holder:            rec.Holder,
			SessionSHA256:     rec.SessionSHA256,
			RootSessionSHA256: rec.RootSessionSHA256,
			Reason:            fmt.Sprintf("slot is in state %s", rec.State),
		}, nil
	}
	if p := strings.TrimSpace(req.Project); p != "" {
		matched := rec.ProjectKey == p || rec.ProjectLabel == p || rec.RepoRoot == p ||
			(resolvedProjectKey != "" && rec.ProjectKey == resolvedProjectKey)
		if !matched {
			return &contracts.LeaseCheckResponse{
				Valid:             false,
				SlotID:            rec.SlotID,
				State:             rec.State,
				Holder:            rec.Holder,
				SessionSHA256:     rec.SessionSHA256,
				RootSessionSHA256: rec.RootSessionSHA256,
				Reason:            "project mismatch",
			}, nil
		}
	}
	if s := strings.TrimSpace(req.SessionID); s != "" {
		want := sha256Hex(s)
		if !constantTimeHexEqual(want, rec.SessionSHA256) {
			return &contracts.LeaseCheckResponse{
				Valid:             false,
				SlotID:            rec.SlotID,
				State:             rec.State,
				Holder:            rec.Holder,
				SessionSHA256:     rec.SessionSHA256,
				RootSessionSHA256: rec.RootSessionSHA256,
				Reason:            "session_id mismatch",
			}, nil
		}
	}
	if t := strings.TrimSpace(req.TokenSHA256); t != "" {
		if !constantTimeHexEqual(strings.ToLower(t), strings.ToLower(rec.LeaseTokenSHA256)) {
			return &contracts.LeaseCheckResponse{
				Valid:             false,
				SlotID:            rec.SlotID,
				State:             rec.State,
				Holder:            rec.Holder,
				SessionSHA256:     rec.SessionSHA256,
				RootSessionSHA256: rec.RootSessionSHA256,
				Reason:            "token_sha256 mismatch",
			}, nil
		}
	}

	return &contracts.LeaseCheckResponse{
		Valid:             true,
		SlotID:            rec.SlotID,
		State:             rec.State,
		Holder:            rec.Holder,
		SessionSHA256:     rec.SessionSHA256,
		RootSessionSHA256: rec.RootSessionSHA256,
	}, nil
}

// Status returns v1 telemetry for all live/transitioning slots (filtered optionally by project)
// along with the current exec Admission Queue depth. Active slots refresh live repo git state.
func (m *Manager) Status(ctx context.Context, projectFilter string) ([]contracts.SlotTelemetryV1, int, error) {
	filter := strings.TrimSpace(projectFilter)

	type inspectTarget struct {
		slotID     string
		remoteUser string
		repos      []contracts.RepoStatus
	}
	var toInspect []inspectTarget

	m.mu.Lock()
	if m.deps.GitOps != nil {
		for _, rec := range m.slots {
			if rec.State != contracts.SlotStateActive || len(rec.Repos) == 0 {
				continue
			}
			if filter != "" && rec.ProjectKey != filter && rec.ProjectLabel != filter && rec.RepoRoot != filter {
				continue
			}
			toInspect = append(toInspect, inspectTarget{
				slotID:     rec.SlotID,
				remoteUser: rec.RemoteUser,
				repos:      append([]contracts.RepoStatus(nil), rec.Repos...),
			})
		}
	}
	m.mu.Unlock()

	refreshed := make(map[string][]contracts.RepoStatus, len(toInspect))
	if len(toInspect) > 0 && m.deps.GitOps != nil {
		inspectCtx := ctx
		if inspectCtx == nil {
			inspectCtx = context.Background()
		}
		var cancel context.CancelFunc
		if _, hasDeadline := inspectCtx.Deadline(); !hasDeadline {
			inspectCtx, cancel = context.WithTimeout(inspectCtx, 5*time.Second)
		}
		for _, item := range toInspect {
			if inspectCtx.Err() != nil {
				break
			}
			if updated, err := m.deps.GitOps.InspectSlotRepos(contracts.WithRemoteUser(inspectCtx, item.remoteUser), item.slotID, item.repos, ""); err == nil && len(updated) > 0 {
				refreshed[item.slotID] = updated
			}
		}
		if cancel != nil {
			cancel()
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	for slotID, updated := range refreshed {
		if rec, ok := m.slots[slotID]; ok && rec.State == contracts.SlotStateActive {
			rec.Repos = updated
			_ = m.persistLease(rec)
		}
	}

	now := time.Now().UTC()
	slots := make([]contracts.SlotTelemetryV1, 0, len(m.slots))
	for _, rec := range m.slots {
		if filter != "" && rec.ProjectKey != filter && rec.ProjectLabel != filter && rec.RepoRoot != filter {
			continue
		}
		branches := make(map[string]string, len(rec.Repos))
		primaryBranch := ""
		for _, r := range rec.Repos {
			if r.Branch != "" {
				branches[r.Name] = r.Branch
				if primaryBranch == "" {
					primaryBranch = r.Branch
				}
			}
		}
		slots = append(slots, contracts.SlotTelemetryV1{
			SlotID:         rec.SlotID,
			ProjectKey:     rec.ProjectKey,
			ProjectLabel:   rec.ProjectLabel,
			RepoRoot:       rec.RepoRoot,
			State:          rec.State,
			Holder:         rec.Holder,
			SessionSHA256:  rec.SessionSHA256,
			Ephemeral:      rec.Ephemeral,
			CreatedAt:      rec.CreatedAt,
			LastActivityAt: rec.LastActivityAt,
			LeaseAgeSec:    int64(now.Sub(rec.CreatedAt).Seconds()),
			Branch:         primaryBranch,
			Branches:       branches,
			RAMPeakBytes:   rec.RAMPeakBytes,
			RAMLimitBytes:  rec.RAMLimitBytes,
			ForwardPorts:   copyStringMap(rec.ForwardPorts),
			AllowedHosts:   append([]string(nil), rec.AllowedHosts...),
			Repos:          append([]contracts.RepoStatus(nil), rec.Repos...),
		})
	}
	sort.Slice(slots, func(i, j int) bool {
		return slots[i].CreatedAt.Before(slots[j].CreatedAt)
	})
	return slots, m.execQueueDepth, nil
}

// ListProjects aggregates telemetry for projects with active or parked slots.
func (m *Manager) ListProjects(ctx context.Context) ([]contracts.ProjectTelemetryV1, error) {
	m.mu.Lock()
	byProj := make(map[string]*contracts.ProjectTelemetryV1)
	for _, rec := range m.slots {
		pt, ok := byProj[rec.ProjectKey]
		if !ok {
			pt = &contracts.ProjectTelemetryV1{
				ProjectKey:   rec.ProjectKey,
				ProjectLabel: rec.ProjectLabel,
				RepoRoot:     rec.RepoRoot,
			}
			byProj[rec.ProjectKey] = pt
		}
		switch rec.State {
		case contracts.SlotStateActive:
			pt.ActiveSlots++
		case contracts.SlotStateParked:
			pt.ParkedSlots++
		}
	}
	m.mu.Unlock()

	out := make([]contracts.ProjectTelemetryV1, 0, len(byProj))
	for _, pt := range byProj {
		if m.deps.Auth != nil {
			if pt.RepoRoot != "" {
				if cfg, err := m.deps.Auth.ResolveAuthConfig(ctx, pt.RepoRoot, pt.ProjectKey); err == nil && cfg != nil {
					pt.AuthMode = cfg.AuthMode
					pt.SecretSource = cfg.SecretSource
					pt.SecretKey = cfg.SecretKey
					pt.SigningSource = cfg.SigningSource
					pt.SigningKey = cfg.SigningKey
				}
			}
			forgeKey := pt.SecretKey
			if forgeKey == "" {
				forgeKey = pt.ProjectKey
			}
			if pt.SecretSource == "" || pt.SecretSource == contracts.SecretSourceRAM {
				pt.RAMUnlocked = m.deps.Auth.IsRAMUnlocked(contracts.SecretKindForge, forgeKey)
			}
			signingKey := pt.SigningKey
			if signingKey == "" {
				signingKey = pt.ProjectKey
			}
			if pt.SigningSource == contracts.SigningSourceRAM {
				pt.SigningUnlocked = m.deps.Auth.IsRAMUnlocked(contracts.SecretKindSigning, signingKey)
			}
		}
		out = append(out, *pt)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ProjectLabel < out[j].ProjectLabel
	})
	return out, nil
}

// GetSlot returns a copy of a live/tracked slot LeaseRecord.
func (m *Manager) GetSlot(slotID string) (*contracts.LeaseRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.slots[slotID]
	if !ok {
		return nil, false
	}
	cp := *rec
	cp.DiffersFromRemote = copyBoolPtr(rec.DiffersFromRemote)
	cp.AllowedHosts = append([]string(nil), rec.AllowedHosts...)
	cp.DataVolumes = append([]string(nil), rec.DataVolumes...)
	cp.ForwardPorts = copyStringMap(rec.ForwardPorts)
	cp.Repos = append([]contracts.RepoStatus(nil), rec.Repos...)
	return &cp, true
}

// TouchActivity resets LastActivityAt on slotfs or exec activity.
func (m *Manager) TouchActivity(slotID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec, ok := m.slots[slotID]; ok {
		rec.LastActivityAt = time.Now().UTC()
		_ = m.persistLease(rec)
	}
}

// StartCleaners launches background Fast clean and Slow clean loops.
func (m *Manager) StartCleaners(ctx context.Context) {
	m.cleanerMu.Lock()
	defer m.cleanerMu.Unlock()
	if m.cleanerCancel != nil {
		return
	}
	cctx, cancel := context.WithCancel(ctx)
	m.cleanerCancel = cancel

	m.cleanerWG.Add(2)
	go func() {
		defer m.cleanerWG.Done()
		ticker := time.NewTicker(m.fastInterval)
		defer ticker.Stop()
		for {
			select {
			case <-cctx.Done():
				return
			case <-ticker.C:
				_, _ = m.RunFastCleanOnce(cctx)
			}
		}
	}()

	go func() {
		defer m.cleanerWG.Done()
		ticker := time.NewTicker(m.slowInterval)
		defer ticker.Stop()
		for {
			select {
			case <-cctx.Done():
				return
			case <-ticker.C:
				_, _ = m.RunSlowCleanOnce(cctx)
			}
		}
	}()
}

// StopCleaners stops background cleaner goroutines and waits for them to exit.
func (m *Manager) StopCleaners() {
	m.cleanerMu.Lock()
	cancel := m.cleanerCancel
	m.cleanerCancel = nil
	m.cleanerMu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.cleanerWG.Wait()
}

// CleanerTelemetry returns the latest status snapshots for Fast and Slow cleaners.
func (m *Manager) CleanerTelemetry() contracts.CleanersTelemetryV1 {
	m.cleanerMu.Lock()
	defer m.cleanerMu.Unlock()
	return m.cleaners
}

// ExecQueueDepth returns the number of callers currently waiting in the Admission Queue.
func (m *Manager) ExecQueueDepth() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.execQueueDepth
}

// Paused reports whether global acquire pause is enabled.
func (m *Manager) Paused() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.paused
}

// SetPaused toggles the global server pause flag and notifies waiters on unpause.
func (m *Manager) SetPaused(_ context.Context, paused bool) error {
	m.mu.Lock()
	m.paused = paused
	err := m.saveControlStateLocked()
	m.mu.Unlock()
	if !paused {
		m.notifyWaiters()
	}
	return err
}

// GetQuotas returns a copy of the configured hierarchical holder quotas.
func (m *Manager) GetQuotas(_ context.Context) map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]int, len(m.quotas))
	for k, v := range m.quotas {
		out[k] = v
	}
	return out
}

// SetQuota sets or clears (when max == nil) the slot quota for a holder prefix.
func (m *Manager) SetQuota(_ context.Context, prefix string, max *int) error {
	norm := normalizeHolder(prefix)
	if norm == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "holder prefix is required")
	}
	if max != nil && *max < 0 {
		return contracts.NewError(contracts.ErrInvalidArgument, "quota max_slots must be >= 0")
	}
	m.mu.Lock()
	if max == nil {
		delete(m.quotas, norm)
	} else {
		m.quotas[norm] = *max
	}
	err := m.saveControlStateLocked()
	m.mu.Unlock()
	m.notifyWaiters()
	return err
}

// IdleLimitSec returns the default idle timeout in seconds.
func (m *Manager) IdleLimitSec() int64 {
	return m.idleLimitSec
}

// EphemeralIdleLimitSec returns the ephemeral idle timeout in seconds.
func (m *Manager) EphemeralIdleLimitSec() int64 {
	return m.ephemeralIdleLimitSec
}

// RunFastCleanOnce inspects active slots for idleness, checks CPU <= 5% and 0 active execs,
// archives non-ephemeral dirty slots via Rescue.ArchiveSlot, and tears down evicted slots.
func (m *Manager) RunFastCleanOnce(ctx context.Context) (int, error) {
	m.cleanerMu.Lock()
	m.cleaners.Fast.Running = true
	m.cleanerMu.Unlock()

	defer func() {
		now := time.Now().UTC()
		m.cleanerMu.Lock()
		m.cleaners.Fast.Running = false
		m.cleaners.Fast.LastRunAt = &now
		m.cleanerMu.Unlock()
	}()

	now := time.Now().UTC()
	m.mu.Lock()
	var candidates []*contracts.LeaseRecord
	for _, rec := range m.slots {
		// Fast clean skips creating, releasing, evicting, parked, failed, removed.
		if rec.State != contracts.SlotStateActive {
			continue
		}
		if m.activeExecs[rec.SlotID] != 0 {
			continue
		}
		limit := rec.IdleLimitSec
		if limit <= 0 {
			limit = m.idleLimitSec
		}
		if now.Sub(rec.LastActivityAt) <= time.Duration(limit)*time.Second {
			continue
		}
		cp := *rec
		cp.Repos = append([]contracts.RepoStatus(nil), rec.Repos...)
		candidates = append(candidates, &cp)
	}
	m.mu.Unlock()

	evicted := 0
	var lastErr string

	for _, cand := range candidates {
		if ctx.Err() != nil {
			break
		}
		// Check CPU usage outside lock; CPU > 5% counts as active work.
		if cand.PrimaryContainerID != "" && m.deps.DockerInspect != nil {
			cpu, cpuErr := m.deps.DockerInspect.ContainerCPUUsagePercent(ctx, cand.PrimaryContainerID)
			if cpuErr == nil && cpu > fastCleanCPUTreshold {
				m.TouchActivity(cand.SlotID)
				continue
			}
		}

		// Re-verify under lock that slot is still active, idle, and has 0 active execs.
		m.mu.Lock()
		cur, ok := m.slots[cand.SlotID]
		if !ok || cur.State != contracts.SlotStateActive || m.activeExecs[cand.SlotID] != 0 {
			m.mu.Unlock()
			continue
		}
		limit := cur.IdleLimitSec
		if limit <= 0 {
			limit = m.idleLimitSec
		}
		if time.Since(cur.LastActivityAt) <= time.Duration(limit)*time.Second {
			m.mu.Unlock()
			continue
		}
		if !contracts.CanTransition(cur.State, contracts.SlotStateEvicting) {
			m.mu.Unlock()
			continue
		}
		cur.State = contracts.SlotStateEvicting
		_ = m.persistLease(cur)
		snap := *cur
		snap.Repos = append([]contracts.RepoStatus(nil), cur.Repos...)
		m.mu.Unlock()

		if err := m.archiveAndTeardown(ctx, &snap); err != nil {
			lastErr = err.Error()
		}

		m.mu.Lock()
		if cur2, exists := m.slots[snap.SlotID]; exists {
			if contracts.CanTransition(cur2.State, contracts.SlotStateRemoved) {
				cur2.State = contracts.SlotStateRemoved
			}
			delete(m.slots, snap.SlotID)
			delete(m.leaseTokens, snap.SlotID)
		}
		m.mu.Unlock()
		m.removeLeaseFile(snap.SlotID)
		m.notifyWaiters()
		evicted++
	}

	m.cleanerMu.Lock()
	m.cleaners.Fast.CleanedLast = evicted
	m.cleaners.Fast.LastError = lastErr
	m.cleanerMu.Unlock()

	return evicted, nil
}

// RunSlowCleanOnce invokes Rescue.RunSlowClean and records telemetry.
func (m *Manager) RunSlowCleanOnce(ctx context.Context) (int, error) {
	if m.deps.Rescue == nil {
		return 0, nil
	}
	m.cleanerMu.Lock()
	m.cleaners.Slow.Running = true
	m.cleanerMu.Unlock()

	cleaned, err := m.deps.Rescue.RunSlowClean(ctx)

	now := time.Now().UTC()
	m.cleanerMu.Lock()
	m.cleaners.Slow.Running = false
	m.cleaners.Slow.LastRunAt = &now
	m.cleaners.Slow.CleanedLast = cleaned
	if err != nil {
		m.cleaners.Slow.LastError = err.Error()
	} else {
		m.cleaners.Slow.LastError = ""
	}
	m.cleanerMu.Unlock()

	return cleaned, err
}

func (m *Manager) archiveAndTeardown(ctx context.Context, snap *contracts.LeaseRecord) error {
	var archiveErr error
	if !snap.Ephemeral && m.deps.Rescue != nil {
		needsArchive := true
		if m.deps.GitOps != nil && len(snap.Repos) != 0 {
			inspected, err := m.deps.GitOps.InspectSlotRepos(contracts.WithRemoteUser(ctx, snap.RemoteUser), snap.SlotID, snap.Repos, "")
			if err == nil {
				snap.Repos = inspected
				dirty := false
				for _, r := range inspected {
					if r.Mode == contracts.RepoModeRW && (r.Dirty || r.Untracked != 0 || r.Ahead != 0 || (!r.HasRemote && (!r.Delivered || (r.Branch != "" && r.Branch != "main")))) {
						dirty = true
						break
					}
				}
				needsArchive = dirty
			}
		}
		if needsArchive {
			if _, err := m.deps.Rescue.ArchiveSlot(ctx, snap); err != nil {
				archiveErr = err
			}
		}
	}
	m.cleanupSlotResources(ctx, snap, true)
	return archiveErr
}

func (m *Manager) evictClaimedSlot(ctx context.Context, target *contracts.LeaseRecord) {
	_ = m.archiveAndTeardown(ctx, target)
	m.mu.Lock()
	if cur, ok := m.slots[target.SlotID]; ok {
		if contracts.CanTransition(cur.State, contracts.SlotStateRemoved) {
			cur.State = contracts.SlotStateRemoved
		}
		delete(m.slots, target.SlotID)
		delete(m.leaseTokens, target.SlotID)
	}
	m.mu.Unlock()
	m.removeLeaseFile(target.SlotID)
	m.notifyWaiters()
}

func (m *Manager) popEvictableSlotLocked() *contracts.LeaseRecord {
	now := time.Now().UTC()
	var fallbackExpired *contracts.LeaseRecord
	for _, rec := range m.slots {
		if (rec.State != contracts.SlotStateActive && rec.State != contracts.SlotStateParked) || m.activeExecs[rec.SlotID] != 0 {
			continue
		}
		if rec.Holder == "" {
			if contracts.CanTransition(rec.State, contracts.SlotStateEvicting) {
				rec.State = contracts.SlotStateEvicting
				_ = m.persistLease(rec)
				cp := *rec
				return &cp
			}
		}
		limit := rec.IdleLimitSec
		if limit <= 0 {
			limit = m.idleLimitSec
		}
		if now.Sub(rec.LastActivityAt) > time.Duration(limit)*time.Second {
			if fallbackExpired == nil || rec.LastActivityAt.Before(fallbackExpired.LastActivityAt) {
				fallbackExpired = rec
			}
		}
	}
	if fallbackExpired != nil && contracts.CanTransition(fallbackExpired.State, contracts.SlotStateEvicting) {
		fallbackExpired.State = contracts.SlotStateEvicting
		_ = m.persistLease(fallbackExpired)
		cp := *fallbackExpired
		return &cp
	}
	return nil
}

func (m *Manager) stopSlotContainers(ctx context.Context, rec *contracts.LeaseRecord) error {
	if rec == nil {
		return nil
	}
	var firstErr error
	if lc, ok := m.deps.DockerInspect.(containerLifecycleInspector); ok {
		if err := lc.StopSlotContainers(ctx, rec.SlotID); err != nil && firstErr == nil {
			firstErr = err
		}
		if rec.PrimaryContainerID != "" {
			if err := lc.StopContainer(ctx, rec.PrimaryContainerID); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if m.deps.Gateway != nil {
		if pauser, ok := m.deps.Gateway.(gatewayPauserResumer); ok {
			if err := pauser.PauseGateway(ctx, rec.SlotID); err != nil && firstErr == nil {
				firstErr = err
			}
		} else if lc, ok := m.deps.DockerInspect.(containerLifecycleInspector); ok && rec.GatewayContainerID != "" {
			if err := lc.StopContainer(ctx, rec.GatewayContainerID); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (m *Manager) ensureSlotRunning(ctx context.Context, snap *contracts.LeaseRecord, extraAllowHosts []string) (bool, error) {
	if snap == nil {
		return false, nil
	}
	effectiveHosts := mergeUniqueStrings(snap.AllowedHosts, extraAllowHosts)
	var portSpecs []contracts.PortSpec
	for k := range snap.ForwardPorts {
		if p, err := strconv.Atoi(k); err == nil && p > 0 {
			portSpecs = append(portSpecs, contracts.PortSpec{Port: p})
		}
	}
	sort.Slice(portSpecs, func(i, j int) bool { return portSpecs[i].Port < portSpecs[j].Port })

	// 1. Start or resume gateway-slot-* BEFORE starting/resuming the devcontainer.
	gwRecreated := false
	if m.deps.Gateway != nil {
		if resumer, ok := m.deps.Gateway.(gatewayPauserResumer); ok {
			gwID, netName, mappings, recFlag, err := resumer.ResumeGateway(ctx, snap.SlotID, effectiveHosts, portSpecs)
			if err != nil {
				return false, err
			}
			snap.GatewayContainerID = gwID
			if netName != "" {
				snap.NetworkName = netName
			}
			if len(mappings) > 0 {
				snap.ForwardPorts = mappings
			}
			gwRecreated = recFlag
		} else if snap.State == contracts.SlotStateParked {
			gwID, netName, mappings, err := m.deps.Gateway.StartGateway(ctx, snap.SlotID, effectiveHosts, portSpecs)
			if err != nil {
				return false, err
			}
			snap.GatewayContainerID = gwID
			if netName != "" {
				snap.NetworkName = netName
			}
			if len(mappings) > 0 {
				snap.ForwardPorts = mappings
			}
			gwRecreated = true
		} else if len(extraAllowHosts) > 0 {
			if err := m.deps.Gateway.UpdateAllowedHosts(ctx, snap.SlotID, effectiveHosts); err != nil {
				return false, err
			}
		}
	}

	// 2. Start all stopped non-gateway slot containers (including Compose sidecars like db)
	// before verifying/starting the primary devcontainer.
	sidecarStartFailed := false
	if !gwRecreated {
		if lc, ok := m.deps.DockerInspect.(containerLifecycleInspector); ok {
			if err := lc.StartSlotContainers(ctx, snap.SlotID); err != nil {
				sidecarStartFailed = true
			}
		}
	}

	// 3. Verify the slot's devcontainer actually exists and is running; restart or recreate if not.
	running := false
	inspectedOK := false
	if !gwRecreated && !sidecarStartFailed && snap.PrimaryContainerID != "" && m.deps.DockerInspect != nil {
		ex, exErr := m.deps.DockerInspect.ContainerExists(ctx, snap.PrimaryContainerID)
		if exErr == nil {
			inspectedOK = true
			running = ex
		}
	}
	if running {
		return false, nil
	}

	if !gwRecreated && !sidecarStartFailed && snap.PrimaryContainerID != "" {
		if lc, ok := m.deps.DockerInspect.(containerLifecycleInspector); ok {
			if startErr := lc.StartContainer(ctx, snap.PrimaryContainerID); startErr == nil {
				if ex, exErr := m.deps.DockerInspect.ContainerExists(ctx, snap.PrimaryContainerID); exErr == nil && ex {
					return false, nil
				}
			}
		}
	}

	if m.deps.Devcontainer != nil && (inspectedOK || gwRecreated || sidecarStartFailed || snap.State == contracts.SlotStateParked || snap.PrimaryContainerID == "") {
		newCID, err := m.recreateSlotDevcontainer(ctx, snap)
		if err != nil {
			return false, err
		}
		snap.PrimaryContainerID = newCID
		return true, nil
	}

	return false, nil
}

func (m *Manager) recreateSlotDevcontainer(ctx context.Context, snap *contracts.LeaseRecord) (string, error) {
	wsFolder := ""
	cfgPath := ""
	remoteUser := strings.TrimSpace(snap.RemoteUser)

	if m.deps.StateDir != "" {
		genDir := filepath.Join(m.deps.StateDir, "generated", snap.SlotID)
		candidate := filepath.Join(genDir, "devcontainer.json")
		if _, err := os.Stat(candidate); err == nil {
			wsFolder = genDir
			cfgPath = candidate
		}
	}

	if cfgPath == "" && m.deps.ConfigLoader != nil && m.deps.StateDir != "" && (snap.RepoRoot != "" || snap.InlineConfigJSON != "") {
		discovered, err := m.deps.ConfigLoader.Discover(ctx, snap.RepoRoot, snap.InlineConfigJSON)
		if err == nil && discovered != nil {
			var slotCPUs float64
			if discovered.Merged != nil {
				remoteUser = discovered.Merged.RemoteUser
				if discovered.Merged.HostRequirements != nil && discovered.Merged.HostRequirements.CPUs > 0 {
					slotCPUs = discovered.Merged.HostRequirements.CPUs
				}
			}
			peakBytes := snap.RAMPeakBytes
			if peakBytes <= 0 {
				peakBytes = defaultSlotMemoryBytes
			}
			plan, genErr := m.deps.ConfigLoader.GenerateSlotConfig(ctx, discovered, contracts.ComposeGenOptions{
				SlotID:          snap.SlotID,
				StateDir:        m.deps.StateDir,
				MainRepoName:    snap.MainRepoName,
				WorkspaceVolume: snap.WorkspaceVolume,
				NetworkName:     snap.NetworkName,
				GatewayHost:     "gateway-" + snap.SlotID,
				GatewayPort:     3128,
				CPUs:            slotCPUs,
				MemoryBytes:     peakBytes,
				CgroupParent:    effectiveCgroupParent(m.deps.CgroupParent),
				DataVolumes:     snap.DataVolumes,
			})
			if genErr == nil && plan != nil {
				wsFolder = plan.SlotDir
				cfgPath = plan.DevcontainerJSONPath
			}
		}
	}

	if wsFolder == "" {
		if snap.RepoRoot != "" {
			wsFolder = snap.RepoRoot
		} else {
			wsFolder = os.TempDir()
		}
	}

	if lc, ok := m.deps.DockerInspect.(containerLifecycleInspector); ok {
		if err := lc.RemoveSlotContainers(ctx, snap.SlotID); err != nil {
			return "", err
		}
	} else if m.deps.DockerInspect != nil && snap.PrimaryContainerID != "" {
		_ = m.deps.DockerInspect.RemoveContainer(ctx, snap.PrimaryContainerID)
	}

	newCID, err := m.deps.Devcontainer.Up(ctx, snap.SlotID, wsFolder, cfgPath)
	if err != nil {
		return "", err
	}
	remoteUser = m.resolveEffectiveRemoteUser(ctx, snap.SlotID, remoteUser)
	snap.RemoteUser = remoteUser
	if snap.RepoRoot != "" && m.deps.Auth != nil && newCID != "" && snap.ProjectKey != "" {
		if _, signErr := m.deps.Auth.ProvisionSigningKey(ctx, snap.RepoRoot, snap.ProjectKey, newCID, remoteUser); signErr != nil {
			if contracts.IsCode(signErr, contracts.ErrAuthLocked) || contracts.IsCode(signErr, contracts.ErrRAMLocked) {
				return "", mapAuthLockedError(signErr, contracts.SecretKindSigning)
			}
		}
	}
	if ghInst, ok := m.deps.GitOps.(slotGHInstaller); ok {
		_ = ghInst.InstallSlotGH(ctx, snap.SlotID)
	}
	return newCID, nil
}

func (m *Manager) resolveEffectiveRemoteUser(ctx context.Context, slotID, configured string) string {
	u := strings.TrimSpace(configured)
	if u != "" && validRemoteUserRe.MatchString(u) {
		return u
	}
	if m.deps.Devcontainer == nil || strings.TrimSpace(slotID) == "" {
		return ""
	}
	execCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	code, stdout, _, err := m.deps.Devcontainer.Exec(execCtx, slotID, "", []string{"id", "-un"}, nil)
	if err != nil || code != 0 {
		return ""
	}
	line := strings.TrimSpace(stdout)
	if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	if line != "" && validRemoteUserRe.MatchString(line) {
		return line
	}
	return ""
}

func (m *Manager) mintSlotGitToken(ctx context.Context, slotID string) (string, error) {
	if m.deps.Auth == nil {
		return "", contracts.NewError(contracts.ErrAuthFailed, "auth provider is not configured")
	}
	m.mu.Lock()
	rec, ok := m.slots[slotID]
	var repoRoot, projectKey string
	var state contracts.SlotState
	if ok && rec != nil {
		repoRoot = rec.RepoRoot
		projectKey = rec.ProjectKey
		state = rec.State
	}
	m.mu.Unlock()
	if !ok || (state != contracts.SlotStateActive && state != contracts.SlotStateCreating) {
		return "", contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q is not active", slotID))
	}
	if strings.TrimSpace(repoRoot) == "" {
		return "", contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("slot %q has no repository root", slotID))
	}
	tok, err := m.deps.Auth.MintGitToken(ctx, repoRoot, projectKey)
	if err != nil {
		return "", mapAuthLockedError(err, contracts.SecretKindForge)
	}
	return tok, nil
}

func (m *Manager) syncGatewayGitPolicy(ctx context.Context, slotID string, repos []contracts.RepoStatus) {
	gwCtrl, ok := m.deps.Gateway.(gatewayGitProxyController)
	if !ok {
		return
	}
	rules := make([]gateway.GitRepoRule, 0, len(repos))
	for _, r := range repos {
		owner, repo, ok := gitops.ParseGitHubOwnerRepo(r.RemoteURL)
		if !ok {
			continue
		}
		mode := r.Mode
		if mode == "" {
			mode = contracts.RepoModeRO
		}
		rules = append(rules, gateway.GitRepoRule{
			Owner: owner,
			Repo:  repo,
			Mode:  mode,
		})
	}
	_ = gwCtrl.UpdateGitRepos(ctx, slotID, rules)
}

func (m *Manager) cleanupSlotResources(ctx context.Context, rec *contracts.LeaseRecord, removeWorkspace bool) {
	if rec == nil {
		return
	}
	if m.deps.Gateway != nil {
		_ = m.deps.Gateway.StopGateway(ctx, rec.SlotID)
	}
	if m.deps.Devcontainer != nil {
		cfgPath := ""
		if m.deps.StateDir != "" {
			candidate := filepath.Join(m.deps.StateDir, "generated", rec.SlotID, "devcontainer.json")
			if _, err := os.Stat(candidate); err == nil {
				cfgPath = candidate
			}
		}
		_ = m.deps.Devcontainer.Down(ctx, rec.SlotID, cfgPath, removeWorkspace)
	}
	if m.deps.DockerInspect != nil {
		if rec.PrimaryContainerID != "" {
			_ = m.deps.DockerInspect.RemoveContainer(ctx, rec.PrimaryContainerID)
		}
		if rec.GatewayContainerID != "" {
			_ = m.deps.DockerInspect.RemoveContainer(ctx, rec.GatewayContainerID)
		}
		if rec.NetworkName != "" {
			_ = m.deps.DockerInspect.RemoveNetwork(ctx, rec.NetworkName)
		}
		if removeWorkspace && rec.WorkspaceVolume != "" {
			_ = m.deps.DockerInspect.RemoveVolume(ctx, rec.WorkspaceVolume)
		}
		if removeWorkspace {
			for _, dv := range rec.DataVolumes {
				if volName := config.SlotDataVolumeName(rec.SlotID, dv); volName != "" {
					_ = m.deps.DockerInspect.RemoveVolume(ctx, volName)
				}
			}
		}
	}
	if m.deps.StateDir != "" {
		_ = os.RemoveAll(filepath.Join(m.deps.StateDir, "generated", rec.SlotID))
	}
}

func (m *Manager) checkHolderQuotaLocked(holder string) (string, error) {
	for _, prefix := range holderAncestors(holder) {
		limit, ok := m.quotas[prefix]
		if !ok {
			continue
		}
		if limit == 0 {
			return prefix, contracts.NewError(contracts.ErrQuotaExceeded, "quota paused for holder subtree "+prefix)
		}
		count := 0
		for _, rec := range m.slots {
			if !rec.State.IsLive() {
				continue
			}
			if holderMatchesPrefix(rec.Holder, prefix) {
				count++
			}
		}
		if count >= limit {
			return prefix, contracts.NewError(contracts.ErrQuotaExceeded, "quota exceeded for "+prefix)
		}
	}
	return "", nil
}

func holderAncestors(holder string) []string {
	parts := strings.Split(normalizeHolder(holder), "/")
	out := make([]string, 0, len(parts))
	for i := range parts {
		if parts[i] == "" {
			continue
		}
		out = append(out, strings.Join(parts[:i+1], "/"))
	}
	return out
}

func holderMatchesPrefix(holder, prefix string) bool {
	h := normalizeHolder(holder)
	p := normalizeHolder(prefix)
	return h == p || strings.HasPrefix(h, p+"/")
}

func normalizeHolder(h string) string {
	return strings.Trim(strings.TrimSpace(h), "/")
}

func (m *Manager) addWaiterLocked() (uint64, chan struct{}) {
	m.nextWaiterID++
	id := m.nextWaiterID
	ch := make(chan struct{}, 1)
	m.waiters[id] = ch
	return id, ch
}

func (m *Manager) removeWaiter(id uint64) {
	m.mu.Lock()
	delete(m.waiters, id)
	m.mu.Unlock()
}

func (m *Manager) notifyWaiters() {
	m.mu.Lock()
	for _, ch := range m.waiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	m.mu.Unlock()
}

func (m *Manager) persistLease(rec *contracts.LeaseRecord) error {
	if m.deps.StateDir == "" || rec == nil {
		return nil
	}
	leasesDir := filepath.Join(m.deps.StateDir, "leases")
	if err := os.MkdirAll(leasesDir, 0o700); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "create leases directory", err)
	}
	target := filepath.Join(leasesDir, rec.SlotID+".json")
	payload, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "marshal lease record", err)
	}
	payload = append(payload, '\n')
	return writeFileAtomic0600(target, payload)
}

func (m *Manager) removeLeaseFile(slotID string) {
	if m.deps.StateDir == "" {
		return
	}
	_ = os.Remove(filepath.Join(m.deps.StateDir, "leases", slotID+".json"))
}

func (m *Manager) loadControlState() {
	ctrlPath := filepath.Join(m.deps.StateDir, "leases", "control.json")
	raw, err := os.ReadFile(ctrlPath)
	if err != nil {
		return
	}
	var st controlState
	if err := json.Unmarshal(raw, &st); err == nil {
		m.paused = st.Paused
		if st.HolderQuotas != nil {
			m.quotas = st.HolderQuotas
		}
	}
}

func (m *Manager) saveControlStateLocked() error {
	if m.deps.StateDir == "" {
		return nil
	}
	leasesDir := filepath.Join(m.deps.StateDir, "leases")
	if err := os.MkdirAll(leasesDir, 0o700); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "create leases directory", err)
	}
	st := controlState{
		Paused:       m.paused,
		HolderQuotas: m.quotas,
	}
	payload, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "marshal control state", err)
	}
	payload = append(payload, '\n')
	return writeFileAtomic0600(filepath.Join(leasesDir, "control.json"), payload)
}

func writeFileAtomic0600(target string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), ".tmp-*")
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "create temp file", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return contracts.WrapError(contracts.ErrInternal, "chmod temp file", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return contracts.WrapError(contracts.ErrInternal, "write temp file", err)
	}
	if err := tmp.Close(); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "close temp file", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "rename temp file", err)
	}
	cleanup = false
	return nil
}

// AuthorizeMutation verifies that a mutating operation (write, edit, put, exec) on slotID
// is authorized by the active internal lease token and owning session_sha256 (or operator mode).
func (m *Manager) AuthorizeMutation(slotID, sessionID string, operator bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	rec, ok := m.slots[slotID]
	if !ok {
		return contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q not found", slotID))
	}
	if !rec.State.AllowsExecAndWrite() {
		return contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("slot %q is in state %s (must be active)", slotID, rec.State))
	}
	return m.authorizeMutationLocked(rec, sessionID, "", operator)
}

func (m *Manager) authorizeMutationLocked(rec *contracts.LeaseRecord, sessionID, legacyLeaseToken string, operator bool) error {
	if operator {
		return nil
	}
	tok, hasTok := m.leaseTokens[rec.SlotID]
	if !hasTok || !verifyTokenConstantTime(tok.token, rec.LeaseTokenSHA256) {
		return contracts.NewError(contracts.ErrLeaseTokenInvalid, "no active internal lease token for slot "+rec.SlotID)
	}
	if strings.TrimSpace(legacyLeaseToken) != "" && !verifyTokenConstantTime(legacyLeaseToken, rec.LeaseTokenSHA256) {
		return contracts.NewError(contracts.ErrLeaseTokenInvalid, "invalid lease_token for slot "+rec.SlotID)
	}
	callerHash := hashSessionID(sessionID)
	if rec.SessionSHA256 != "" {
		if callerHash == "" || !constantTimeHexEqual(callerHash, rec.SessionSHA256) || !constantTimeHexEqual(callerHash, tok.sessionSHA256) {
			return contracts.NewError(contracts.ErrForeignSession, fmt.Sprintf("slot %q is owned by another session", rec.SlotID))
		}
		return nil
	}
	if callerHash != "" {
		return contracts.NewError(contracts.ErrForeignSession, fmt.Sprintf("slot %q is not bound to session", rec.SlotID))
	}
	return nil
}

func (m *Manager) authorizeLifecycleLocked(rec *contracts.LeaseRecord, holder, sessionID, rootSessionID string, takeover, operator bool) error {
	if operator {
		return nil
	}
	sessHash := hashSessionID(sessionID)
	rootHash := hashSessionID(rootSessionID)

	if rec.SessionSHA256 != "" || rec.RootSessionSHA256 != "" {
		isOwner := rec.SessionSHA256 != "" && sessHash != "" && constantTimeHexEqual(sessHash, rec.SessionSHA256)
		isCoordinator := rec.RootSessionSHA256 != "" &&
			((sessHash != "" && constantTimeHexEqual(sessHash, rec.RootSessionSHA256)) ||
				(rootHash != "" && constantTimeHexEqual(rootHash, rec.RootSessionSHA256)))
		if isOwner || isCoordinator {
			return nil
		}
		if takeover {
			if m.activeExecs[rec.SlotID] != 0 {
				return contracts.NewError(contracts.ErrSlotBusy, fmt.Sprintf("slot %q has active foreground exec commands", rec.SlotID))
			}
			return nil
		}
		return contracts.NewError(contracts.ErrForeignSession, fmt.Sprintf("slot %q belongs to another session", rec.SlotID))
	}

	if takeover {
		if m.activeExecs[rec.SlotID] != 0 {
			return contracts.NewError(contracts.ErrSlotBusy, fmt.Sprintf("slot %q has active foreground exec commands", rec.SlotID))
		}
		return nil
	}
	if rec.Holder != "" && holder != rec.Holder {
		return contracts.NewError(contracts.ErrHolderForbidden, fmt.Sprintf("slot %q is held by %q, not %q", rec.SlotID, rec.Holder, holder))
	}
	return nil
}

func hashSessionID(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return ""
	}
	return sha256Hex(trimmed)
}

func buildAcquireResponse(rec *contracts.LeaseRecord, reused bool) *contracts.AcquireResponse {
	wsPaths := make(map[string]string, len(rec.Repos))
	for _, r := range rec.Repos {
		wsPaths[r.Name] = r.Path
	}
	return &contracts.AcquireResponse{
		SlotID:             rec.SlotID,
		ProjectKey:         rec.ProjectKey,
		ProjectLabel:       rec.ProjectLabel,
		Holder:             rec.Holder,
		State:              rec.State,
		Ephemeral:          rec.Ephemeral,
		Reused:             reused,
		DevcontainerSource: rec.DevcontainerSource,
		DevcontainerSHA256: rec.DevcontainerSHA256,
		DiffersFromRemote:  copyBoolPtr(rec.DiffersFromRemote),
		ForwardPorts:       copyStringMap(rec.ForwardPorts),
		AllowedHosts:       append([]string(nil), rec.AllowedHosts...),
		Repos:              append([]contracts.RepoStatus(nil), rec.Repos...),
		WorkspacePaths:     wsPaths,
	}
}

func verifyTokenConstantTime(rawToken, expectedHex string) bool {
	if strings.TrimSpace(rawToken) == "" || strings.TrimSpace(expectedHex) == "" {
		return false
	}
	got := sha256.Sum256([]byte(rawToken))
	exp, err := hex.DecodeString(expectedHex)
	if err != nil || len(exp) != len(got) {
		return false
	}
	return subtle.ConstantTimeCompare(got[:], exp) == 1
}

func constantTimeHexEqual(a, b string) bool {
	if a == "" || b == "" || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func generateRandomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func randHex6() string {
	var buf [3]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

func mergeUniqueStrings(a, b []string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, item := range list {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			if _, ok := seen[trimmed]; ok {
				continue
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
	}
	return out
}

func copyStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func copyEnvWithoutForgeTokens(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		upper := strings.ToUpper(k)
		if upper == "GH_TOKEN" || upper == "GITHUB_TOKEN" || upper == "FORGE_APP_KEY_FILE" {
			continue
		}
		out[k] = v
	}
	return out
}

type dockerCLIInspector struct {
	instanceID string
}

func (d *dockerCLIInspector) ContainerExists(ctx context.Context, containerID string) (bool, error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return false, err
	}
	out, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{.State.Running}}", containerID).Output()
	if err != nil {
		return false, nil
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

func (d *dockerCLIInspector) StopContainer(ctx context.Context, containerID string) error {
	if strings.TrimSpace(containerID) == "" {
		return nil
	}
	if _, err := exec.LookPath("docker"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil
		}
		return err
	}
	out, err := exec.CommandContext(ctx, "docker", "stop", containerID).CombinedOutput()
	if err != nil && !isDockerNotFoundOutput(string(out)) {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("stop container %q (%s)", containerID, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) StartContainer(ctx context.Context, containerID string) error {
	if strings.TrimSpace(containerID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "containerID is required")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, "docker", "start", containerID).CombinedOutput()
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("start container %q (%s)", containerID, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) StopSlotContainers(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return nil
	}
	if _, err := exec.LookPath("docker"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil
		}
		return err
	}
	// Do not require ado.instance here: Compose sidecars carry agent-devcontainer.slot=<slotID>
	// without ado.instance, and slotID is already owned by this orchestrator instance.
	args := []string{"ps", "-q", "--filter", "label=agent-devcontainer.slot=" + slotID}
	cOut, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		return nil
	}
	ids := strings.Fields(string(cOut))
	if len(ids) == 0 {
		return nil
	}
	stopArgs := append([]string{"stop"}, ids...)
	out, err := exec.CommandContext(ctx, "docker", stopArgs...).CombinedOutput()
	if err != nil && !isDockerNotFoundOutput(string(out)) {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("stop containers for slot %q (%s)", slotID, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) StartSlotContainers(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return nil
	}
	if _, err := exec.LookPath("docker"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil
		}
		return err
	}
	args := []string{
		"ps", "-a",
		"--filter", "label=agent-devcontainer.slot=" + slotID,
		"--format", `{{.ID}}|{{.Label "agent-devcontainer.role"}}`,
	}
	cOut, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		return nil
	}
	var ids []string
	for _, line := range strings.Split(string(cOut), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		id, role, hasSep := strings.Cut(line, "|")
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if hasSep && strings.EqualFold(strings.TrimSpace(role), "gateway") {
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	startArgs := append([]string{"start"}, ids...)
	out, err := exec.CommandContext(ctx, "docker", startArgs...).CombinedOutput()
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("start containers for slot %q (%s)", slotID, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) RemoveSlotContainers(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return nil
	}
	if _, err := exec.LookPath("docker"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil
		}
		return err
	}
	seen := make(map[string]struct{})
	var ids []string
	for _, labelFilter := range []string{
		"label=agent-devcontainer.slot=" + slotID,
		"label=agent-devcontainer.primary=" + slotID,
	} {
		args := []string{
			"ps", "-a",
			"--filter", labelFilter,
			"--format", `{{.ID}}|{{.Label "agent-devcontainer.role"}}`,
		}
		cOut, err := exec.CommandContext(ctx, "docker", args...).Output()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(cOut), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			id, role, hasSep := strings.Cut(line, "|")
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if hasSep && strings.EqualFold(strings.TrimSpace(role), "gateway") {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rmArgs := append([]string{"rm", "-f"}, ids...)
	out, err := exec.CommandContext(ctx, "docker", rmArgs...).CombinedOutput()
	if err != nil && !isDockerNotFoundOutput(string(out)) {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("remove containers for slot %q (%s)", slotID, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) ContainerCPUUsagePercent(ctx context.Context, containerID string) (float64, error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return 0, err
	}
	out, err := exec.CommandContext(ctx, "docker", "stats", "--no-stream", "--format", "{{.CPUPerc}}", containerID).Output()
	if err != nil {
		return 0, err
	}
	s := strings.TrimSuffix(strings.TrimSpace(string(out)), "%")
	return strconv.ParseFloat(s, 64)
}

func (d *dockerCLIInspector) ListLabeledResources(ctx context.Context) ([]LabeledContainer, []string, error) {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, nil, err
	}
	psArgs := []string{"ps", "-aq", "--filter", "label=agent-devcontainer.slot"}
	if d.instanceID != "" {
		psArgs = append(psArgs, "--filter", "label="+contracts.InstanceLabelKey+"="+d.instanceID)
	}
	var containers []LabeledContainer
	cOut, err := exec.CommandContext(ctx, "docker", psArgs...).Output()
	if err == nil {
		for _, id := range strings.Fields(string(cOut)) {
			slotOut, _ := exec.CommandContext(ctx, "docker", "inspect", "-f",
				`{{index .Config.Labels "agent-devcontainer.slot"}}|{{index .Config.Labels "agent-devcontainer.role"}}|{{index .Config.Labels "ado.instance"}}`, id).Output()
			parts := strings.Split(strings.TrimSpace(string(slotOut)), "|")
			lc := LabeledContainer{ID: id}
			if len(parts) >= 1 {
				lc.SlotID = parts[0]
			}
			if len(parts) >= 2 {
				lc.Role = parts[1]
			}
			if len(parts) >= 3 {
				lc.InstanceID = parts[2]
			}
			containers = append(containers, lc)
		}
	}
	netArgs := []string{"network", "ls", "-q", "--filter", "label=agent-devcontainer.slot"}
	if d.instanceID != "" {
		netArgs = append(netArgs, "--filter", "label="+contracts.InstanceLabelKey+"="+d.instanceID)
	}
	var networks []string
	nOut, err := exec.CommandContext(ctx, "docker", netArgs...).Output()
	if err == nil {
		networks = strings.Fields(string(nOut))
	}
	return containers, networks, nil
}

func isDockerNotFoundOutput(out string) bool {
	lo := strings.ToLower(out)
	return strings.Contains(lo, "no such container") ||
		strings.Contains(lo, "is not running") ||
		strings.Contains(lo, "not found")
}

func (d *dockerCLIInspector) RemoveContainer(ctx context.Context, containerID string) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return err
	}
	return exec.CommandContext(ctx, "docker", "rm", "-f", containerID).Run()
}

func (d *dockerCLIInspector) RemoveNetwork(ctx context.Context, networkName string) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return err
	}
	return exec.CommandContext(ctx, "docker", "network", "rm", networkName).Run()
}

func (d *dockerCLIInspector) EnsureVolume(ctx context.Context, volumeName string, labels map[string]string) error {
	if strings.TrimSpace(volumeName) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "volumeName is required")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil
		}
		return err
	}
	args := []string{"volume", "create"}
	if len(labels) > 0 {
		keys := make([]string, 0, len(labels))
		for k := range labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "--label", fmt.Sprintf("%s=%s", k, labels[k]))
		}
	}
	args = append(args, volumeName)
	if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("create docker volume %q (%s)", volumeName, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) RemoveVolume(ctx context.Context, volumeName string) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return err
	}
	return exec.CommandContext(ctx, "docker", "volume", "rm", "-f", volumeName).Run()
}

func effectiveCgroupParent(configured string) string {
	if trimmed := strings.TrimSpace(configured); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(os.Getenv("CGROUP_PARENT"))
}

func sanitizeEngineInjectedPostRead(postCfg *contracts.DevcontainerConfig, networkName string) *contracts.DevcontainerConfig {
	if postCfg == nil || networkName == "" || len(postCfg.RunArgs) == 0 {
		return postCfg
	}
	engineNetFlag := "--network=" + networkName
	cp := *postCfg
	filtered := make([]string, 0, len(postCfg.RunArgs))
	removed := false
	for _, arg := range postCfg.RunArgs {
		if !removed && arg == engineNetFlag {
			removed = true
			continue
		}
		filtered = append(filtered, arg)
	}
	cp.RunArgs = filtered
	return &cp
}

func normalizeConfigSource(raw contracts.ConfigSourceMode) (contracts.ConfigSourceMode, error) {
	mode := contracts.ConfigSourceMode(strings.ToLower(strings.TrimSpace(string(raw))))
	switch mode {
	case "", contracts.ConfigSourceAuto:
		return contracts.ConfigSourceAuto, nil
	case contracts.ConfigSourceLocal:
		return contracts.ConfigSourceLocal, nil
	case contracts.ConfigSourceRemote:
		return contracts.ConfigSourceRemote, nil
	default:
		return "", contracts.NewError(
			contracts.ErrInvalidArgument,
			fmt.Sprintf("invalid config_source %q (must be auto, local, or remote)", raw),
		)
	}
}

func (m *Manager) preflightLocalDevcontainer(ctx context.Context, repoRoot string, sanitizedFiles map[string]string) (*contracts.DiscoveredConfig, error) {
	tmpRoot, err := os.MkdirTemp("", "ado-preflight-*")
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "create preflight directory", err)
	}
	defer os.RemoveAll(tmpRoot)

	dcDir := filepath.Join(tmpRoot, ".devcontainer")
	if err := config.UnpackDevcontainerFiles(dcDir, sanitizedFiles); err != nil {
		return nil, err
	}
	allowedRoot := tmpRoot
	if repoRoot == "" {
		allowedRoot = dcDir
	}
	if err := config.ValidateDevcontainerBuildPaths(dcDir, allowedRoot); err != nil {
		return nil, err
	}

	discovered, err := m.deps.ConfigLoader.Discover(ctx, tmpRoot, "")
	if err != nil && repoRoot != "" && errors.Is(err, os.ErrNotExist) {
		if archErr := extractGitHeadSnapshot(ctx, repoRoot, tmpRoot); archErr != nil {
			return nil, archErr
		}
		_ = os.RemoveAll(dcDir)
		if uErr := config.UnpackDevcontainerFiles(dcDir, sanitizedFiles); uErr != nil {
			return nil, uErr
		}
		discovered, err = m.deps.ConfigLoader.Discover(ctx, tmpRoot, "")
	}
	if err != nil {
		return nil, err
	}
	if _, err := m.deps.Validator.ValidateStatic(ctx, discovered); err != nil {
		return nil, err
	}
	return discovered, nil
}

func extractGitHeadSnapshot(ctx context.Context, repoRoot string, snapshotDir string) error {
	_ = os.RemoveAll(snapshotDir)
	if err := os.MkdirAll(snapshotDir, 0o755); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "create snapshot directory", err)
	}
	if strings.TrimSpace(repoRoot) == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(repoRoot, ".git")); err != nil {
		return nil
	}

	revCmd := exec.CommandContext(ctx, "git", "-c", "safe.directory=*", "-C", repoRoot, "rev-parse", "--verify", "--quiet", "HEAD")
	if err := revCmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Unborn HEAD (empty git repo without commits) has no snapshot files to extract.
		return nil
	}

	absRoot, err := filepath.Abs(snapshotDir)
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "resolve snapshot directory", err)
	}

	cmd := exec.CommandContext(ctx, "git", "-c", "safe.directory=*", "-C", repoRoot, "archive", "--format=tar", "HEAD")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "open git archive pipe", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "start git archive HEAD", err)
	}

	tr := tar.NewReader(stdout)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			_ = stdout.Close()
			_ = cmd.Wait()
			return contracts.WrapError(contracts.ErrArchiveInvalid, "read git archive stream", err)
		}
		switch hdr.Typeflag {
		case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			continue
		}

		cleanRel, err := sanitizeSnapshotTarPath(hdr.Name)
		if err != nil {
			_ = stdout.Close()
			_ = cmd.Wait()
			return err
		}
		if cleanRel == "" || cleanRel == ".git" || strings.HasPrefix(cleanRel, ".git/") {
			continue
		}
		// Skip symlinks, hardlinks, and non-regular entries so HEAD cannot plant escapes.
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			continue
		}
		if hdr.Typeflag != tar.TypeDir && hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}

		target := filepath.Join(absRoot, filepath.FromSlash(cleanRel))
		relCheck, relErr := filepath.Rel(absRoot, target)
		if relErr != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
			_ = stdout.Close()
			_ = cmd.Wait()
			return contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("tar entry %q escapes snapshot directory", hdr.Name))
		}

		if hdr.Typeflag == tar.TypeDir {
			if err := ensureSnapshotDirNoSymlink(absRoot, cleanRel); err != nil {
				_ = stdout.Close()
				_ = cmd.Wait()
				return err
			}
			continue
		}

		parentRel := path.Dir(cleanRel)
		if parentRel != "." && parentRel != "" {
			if err := ensureSnapshotDirNoSymlink(absRoot, parentRel); err != nil {
				_ = stdout.Close()
				_ = cmd.Wait()
				return err
			}
		}
		if info, lerr := os.Lstat(target); lerr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				_ = stdout.Close()
				_ = cmd.Wait()
				return contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("refusing to write through symlink %q", cleanRel))
			}
			if info.IsDir() {
				_ = stdout.Close()
				_ = cmd.Wait()
				return contracts.NewError(contracts.ErrArchiveInvalid, fmt.Sprintf("tar entry %q conflicts with directory", cleanRel))
			}
		} else if !os.IsNotExist(lerr) {
			_ = stdout.Close()
			_ = cmd.Wait()
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("stat snapshot target %q", cleanRel), lerr)
		}

		mode := os.FileMode(0o644)
		if hdr.Mode&0o111 != 0 {
			mode = 0o755
		}
		f, openErr := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if openErr != nil {
			_ = stdout.Close()
			_ = cmd.Wait()
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("create snapshot file %q", cleanRel), openErr)
		}
		_, copyErr := io.Copy(f, tr)
		closeErr := f.Close()
		if copyErr != nil {
			_ = stdout.Close()
			_ = cmd.Wait()
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("write snapshot file %q", cleanRel), copyErr)
		}
		if closeErr != nil {
			_ = stdout.Close()
			_ = cmd.Wait()
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("close snapshot file %q", cleanRel), closeErr)
		}
	}

	if err := cmd.Wait(); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("git archive HEAD failed: %s", strings.TrimSpace(stderr.String())), err)
	}
	return nil
}

func sanitizeSnapshotTarPath(raw string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", contracts.NewError(contracts.ErrPathEscape, "tar entry path contains NUL byte")
	}
	norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	norm = strings.TrimRight(norm, "/")
	if norm == "" || norm == "." {
		return "", nil
	}
	if strings.HasPrefix(norm, "/") {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("absolute tar entry %q is forbidden", raw))
	}
	if len(norm) >= 2 && norm[1] == ':' && ((norm[0] >= 'a' && norm[0] <= 'z') || (norm[0] >= 'A' && norm[0] <= 'Z')) {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("drive-prefixed tar entry %q is forbidden", raw))
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("tar entry %q contains parent traversal", raw))
		}
	}
	cleaned := path.Clean(norm)
	if cleaned == "." {
		return "", nil
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("unsafe tar entry %q", raw))
	}
	return cleaned, nil
}

func ensureSnapshotDirNoSymlink(absRoot, relDir string) error {
	cur := absRoot
	for _, seg := range strings.Split(relDir, "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			if mkErr := os.Mkdir(cur, 0o755); mkErr != nil {
				return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("create snapshot directory %q", relDir), mkErr)
			}
			continue
		}
		if err != nil {
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("stat snapshot directory %q", relDir), err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("symlink directory %q inside snapshot is forbidden", relDir))
		}
		if !info.IsDir() {
			return contracts.NewError(contracts.ErrArchiveInvalid, fmt.Sprintf("snapshot path %q is not a directory", relDir))
		}
	}
	return nil
}

func mapAuthLockedError(err error, defaultKind contracts.SecretKind) error {
	if err == nil {
		return nil
	}
	ee, ok := contracts.AsEngineError(err)
	if !ok {
		return err
	}
	if ee.Code == contracts.ErrRAMLocked {
		return err
	}
	if ee.Code != contracts.ErrAuthLocked {
		return err
	}
	kind := defaultKind
	if strings.Contains(ee.Hint, "--kind signing") || strings.Contains(strings.ToLower(ee.Message), "signing") {
		kind = contracts.SecretKindSigning
	}
	return contracts.NewRAMLockedError(ee.Key, kind, ee.Message)
}

func copyBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	b := *v
	return &b
}
