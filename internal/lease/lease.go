package lease

import (
	"archive/tar"
	"bytes"
	"cmp"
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
	"slices"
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
	defaultIdleLimitSec            int64 = 7200
	defaultEphemeralIdleLimitSec   int64 = 900
	defaultStandardParkedMaxAgeSec int64 = 259200
	defaultMaxParkedSlots          int   = 16
	defaultDedicatedMaxActive      int   = 2
	defaultDedicatedMaxTotal       int   = 4
	defaultDedicatedDefaultTTLSec  int64 = 86400
	defaultDedicatedMaxTTLSec      int64 = 259200
	defaultSlotMemoryBytes         int64 = 2 * 1024 * 1024 * 1024
	defaultFastCleanInterval             = 30 * time.Second
	defaultSlowCleanInterval             = 1 * time.Hour
	archiveFailedStopTimeout             = 15 * time.Second
	fastCleanCPUTreshold                 = 5.0
)

// LabeledContainer describes a Docker container carrying agent-devcontainer labels.
type LabeledContainer struct {
	ID         string
	SlotID     string
	Role       string
	InstanceID string
}

// LabeledVolume describes a Docker volume carrying agent-devcontainer labels.
type LabeledVolume struct {
	Name       string
	SlotID     string
	InstanceID string
}

type startupVolumeInspector interface {
	ListLabeledVolumes(ctx context.Context) ([]LabeledVolume, error)
}

type slotCleanupRunner interface {
	CleanupSlot(ctx context.Context, slotID, configPath, workspaceVolume string, dataVolumes []string, removeVolumes bool) error
}

type slotImageCleaner interface {
	RemoveSlotImages(ctx context.Context, slotID string) error
}

type gatewayActivityReader interface {
	LastGatewayActivity(slotID string) (time.Time, bool)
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

type gatewayRepoPolicyController interface {
	SetGitRepoTokenProvider(fn gateway.GitRepoTokenProvider)
	UpdateGitPolicy(ctx context.Context, slotID string, authMode contracts.AuthMode, repos []gateway.GitRepoRule) error
}

type slotGHInstaller interface {
	InstallSlotGH(ctx context.Context, slotID string) error
}

type slotIdentityReconciler interface {
	CheckUnpushedAuthorDrift(ctx context.Context, slotID string, repos []contracts.RepoStatus, expectedEmail string) error
	ReconcileSlotGitConfig(ctx context.Context, slotID string, repos []contracts.RepoStatus, profile *contracts.ProjectProfile, remoteUser string) error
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
	StateDir                string
	InstanceID              string
	IdleLimitSec            int64
	EphemeralIdleLimitSec   int64
	StandardParkedMaxAgeSec *int64
	MaxParkedSlots          *int
	DedicatedMaxActive      *int
	DedicatedMaxTotal       *int
	DedicatedDefaultTTLSec  *int64
	DedicatedMaxTTLSec      *int64
	ConfigLoader            contracts.ConfigLoader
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
	DockerBin             string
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
	deps                    Dependencies
	instanceID              string
	idleLimitSec            int64
	ephemeralIdleLimitSec   int64
	standardParkedMaxAgeSec int64
	maxParkedSlots          int
	dedicatedMaxActive      int
	dedicatedMaxTotal       int
	dedicatedDefaultTTLSec  int64
	dedicatedMaxTTLSec      int64
	fastInterval            time.Duration
	slowInterval            time.Duration

	mu                sync.Mutex
	slots             map[string]*contracts.LeaseRecord
	leaseTokens       map[string]internalLeaseToken
	wakingProfiles    map[string]*contracts.ProjectProfile
	resumingDedicated map[string]bool
	parkingSlots      map[string]bool
	activeExecs       map[string]int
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
		deps.DockerInspect = &dockerCLIInspector{
			instanceID: instID,
			dockerBin:  strings.TrimSpace(deps.DockerBin),
		}
	}
	if instID != "" {
		if setter, ok := deps.Gateway.(instanceIDSetter); ok {
			setter.SetInstanceID(instID)
		}
		if setter, ok := deps.Devcontainer.(instanceIDSetter); ok {
			setter.SetInstanceID(instID)
		}
		if setter, ok := deps.CachePruner.(instanceIDSetter); ok {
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
	stdParkedMaxAgeSec := defaultStandardParkedMaxAgeSec
	if deps.StandardParkedMaxAgeSec != nil && *deps.StandardParkedMaxAgeSec >= 0 {
		stdParkedMaxAgeSec = *deps.StandardParkedMaxAgeSec
	}
	maxParkedSlots := defaultMaxParkedSlots
	if deps.MaxParkedSlots != nil && *deps.MaxParkedSlots >= 0 {
		maxParkedSlots = *deps.MaxParkedSlots
	}
	dedMaxActive := defaultDedicatedMaxActive
	if deps.DedicatedMaxActive != nil && *deps.DedicatedMaxActive >= 0 {
		dedMaxActive = *deps.DedicatedMaxActive
	}
	dedMaxTotal := defaultDedicatedMaxTotal
	if deps.DedicatedMaxTotal != nil && *deps.DedicatedMaxTotal >= 0 {
		dedMaxTotal = *deps.DedicatedMaxTotal
	}
	dedDefaultTTLSec := defaultDedicatedDefaultTTLSec
	if deps.DedicatedDefaultTTLSec != nil && *deps.DedicatedDefaultTTLSec >= 0 {
		dedDefaultTTLSec = *deps.DedicatedDefaultTTLSec
	}
	dedMaxTTLSec := defaultDedicatedMaxTTLSec
	if deps.DedicatedMaxTTLSec != nil && *deps.DedicatedMaxTTLSec >= 0 {
		dedMaxTTLSec = *deps.DedicatedMaxTTLSec
	}

	m := &Manager{
		deps:                    deps,
		instanceID:              instID,
		idleLimitSec:            deps.IdleLimitSec,
		ephemeralIdleLimitSec:   deps.EphemeralIdleLimitSec,
		standardParkedMaxAgeSec: stdParkedMaxAgeSec,
		maxParkedSlots:          maxParkedSlots,
		dedicatedMaxActive:      dedMaxActive,
		dedicatedMaxTotal:       dedMaxTotal,
		dedicatedDefaultTTLSec:  dedDefaultTTLSec,
		dedicatedMaxTTLSec:      dedMaxTTLSec,
		fastInterval:            fastInt,
		slowInterval:            slowInt,
		slots:                   make(map[string]*contracts.LeaseRecord),
		leaseTokens:             make(map[string]internalLeaseToken),
		wakingProfiles:          make(map[string]*contracts.ProjectProfile),
		resumingDedicated:       make(map[string]bool),
		parkingSlots:            make(map[string]bool),
		activeExecs:             make(map[string]int),
		quotas:                make(map[string]int),
		waiters:               make(map[uint64]chan struct{}),
	}

	if deps.StateDir != "" {
		_ = os.MkdirAll(filepath.Join(deps.StateDir, "leases"), 0o700)
		m.loadControlState()
	}
	if gwRepo, ok := deps.Gateway.(gatewayRepoPolicyController); ok {
		gwRepo.SetGitRepoTokenProvider(m.mintSlotGitTokenForRepo)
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

// ProtectedSlotIDs returns a copied set of all non-removed slot IDs currently tracked.
func (m *Manager) ProtectedSlotIDs() map[string]struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]struct{}, len(m.slots))
	for id, rec := range m.slots {
		if rec == nil || rec.State == contracts.SlotStateRemoved {
			continue
		}
		out[id] = struct{}{}
	}
	return out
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
	var volumes []LabeledVolume
	if m.deps.DockerInspect != nil {
		var err error
		containers, networks, err = m.deps.DockerInspect.ListLabeledResources(ctx)
		if err != nil {
			containers = nil
			networks = nil
		}
		if volInsp, ok := m.deps.DockerInspect.(startupVolumeInspector); ok && volInsp != nil {
			if vs, vErr := volInsp.ListLabeledVolumes(ctx); vErr == nil {
				volumes = vs
			}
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
				if rec.PrimaryContainerID != "" && m.deps.DockerInspect != nil {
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
					if pErr := m.persistLease(&rec); pErr != nil {
						fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) in ReconcileStartup: %v\n", rec.SlotID, pErr)
					}
					if rec.State == contracts.SlotStateActive {
						m.syncGatewayGitPolicy(ctx, rec.SlotID, rec.Profile, rec.Repos)
					} else {
						m.clearSlotCredentials(rec.SlotID)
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
				} else if isProtectedParkedRecord(&rec) {
					// Protect dirty or failure/recovery-marked non-ephemeral slots (both active and parked)
					// whose container vanished: never delete their workspace volume; transition/keep parked and mark live.
					m.clearSlotCredentials(rec.SlotID)
					if rec.State != contracts.SlotStateParked && contracts.CanTransition(rec.State, contracts.SlotStateParked) {
						rec.State = contracts.SlotStateParked
					}
					if rec.Reason != "archive_failed" {
						rec.Reason = "container_vanished"
					}
					if rec.ParkedAt == nil {
						now := time.Now().UTC()
						rec.ParkedAt = &now
					}
					m.mu.Lock()
					m.slots[rec.SlotID] = &rec
					m.mu.Unlock()
					if pErr := m.persistLease(&rec); pErr != nil {
						fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) on container_vanished: %v\n", rec.SlotID, pErr)
					}
					liveSlotIDs[rec.SlotID] = true
					if rec.NetworkName != "" {
						liveNetworks[rec.NetworkName] = true
					}
					if rec.GatewayContainerID != "" {
						liveContainers[rec.GatewayContainerID] = true
					}
				} else {
					// Vanished container on clean or ephemeral slot: transition to evicting -> removed and clean residual resources.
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

			case contracts.SlotStateEvicting:
				if rec.IsDedicated() || !rec.IsEphemeral() {
					// Recover crashed evicting non-ephemeral slot to parked without deleting volume.
					stopCtx, cancel := context.WithTimeout(ctx, archiveFailedStopTimeout)
					_ = m.stopSlotContainers(stopCtx, &rec)
					cancel()
					m.clearSlotCredentials(rec.SlotID)
					if contracts.CanTransition(rec.State, contracts.SlotStateParked) {
						rec.State = contracts.SlotStateParked
					}
					rec.Reason = "evict_interrupted"
					if rec.ParkedAt == nil {
						now := time.Now().UTC()
						rec.ParkedAt = &now
					}
					m.mu.Lock()
					m.slots[rec.SlotID] = &rec
					m.mu.Unlock()
					if pErr := m.persistLease(&rec); pErr != nil {
						fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) on evict_interrupted: %v\n", rec.SlotID, pErr)
					}
					liveSlotIDs[rec.SlotID] = true
					if rec.NetworkName != "" {
						liveNetworks[rec.NetworkName] = true
					}
					if rec.GatewayContainerID != "" {
						liveContainers[rec.GatewayContainerID] = true
					}
				} else {
					m.cleanupSlotResources(ctx, &rec, true)
					_ = os.Remove(leasePath)
				}

			default:
				// Stale creating, failed, releasing, or removed lease from previous crash.
				m.cleanupSlotResources(ctx, &rec, true)
				_ = os.Remove(leasePath)
			}
		}
	}

	// Clean up orphaned labeled containers, networks, volumes, and per-slot images not belonging
	// to any live re-attached slot within this orchestrator instance (fail-closed on foreign instance).
	orphanSlotIDs := make(map[string]struct{})
	if m.deps.DockerInspect != nil {
		for _, ctr := range containers {
			if ctr.InstanceID != "" && ctr.InstanceID != m.instanceID {
				continue
			}
			if ctr.SlotID != "" && !liveSlotIDs[ctr.SlotID] && !liveContainers[ctr.ID] {
				_ = m.deps.DockerInspect.RemoveContainer(ctx, ctr.ID)
				orphanSlotIDs[ctr.SlotID] = struct{}{}
			}
		}
		for _, netName := range networks {
			if netName != "" && !liveNetworks[netName] {
				_ = m.deps.DockerInspect.RemoveNetwork(ctx, netName)
			}
		}
		for _, vol := range volumes {
			if vol.InstanceID != "" && vol.InstanceID != m.instanceID {
				continue
			}
			if vol.Name != "" && vol.SlotID != "" && !liveSlotIDs[vol.SlotID] {
				_ = m.deps.DockerInspect.RemoveVolume(ctx, vol.Name)
				orphanSlotIDs[vol.SlotID] = struct{}{}
			}
		}
	}
	if imgCleaner, ok := m.deps.Devcontainer.(slotImageCleaner); ok && imgCleaner != nil && len(orphanSlotIDs) > 0 {
		slotList := make([]string, 0, len(orphanSlotIDs))
		for sid := range orphanSlotIDs {
			slotList = append(slotList, sid)
		}
		sort.Strings(slotList)
		for _, sid := range slotList {
			_ = imgCleaner.RemoveSlotImages(ctx, sid)
		}
	}

	if m.deps.Scheduler != nil {
		m.mu.Lock()
		activeDedicated := make(map[string]int64)
		for _, rec := range m.slots {
			if rec != nil && rec.IsDedicated() && contracts.IsDedicatedActiveState(rec.State) {
				activeDedicated[rec.SlotID] = rec.RAMPeakBytes
			}
		}
		m.mu.Unlock()
		m.deps.Scheduler.ReconcileDedicated(activeDedicated)
	}

	return nil
}

// Acquire creates or reuses a warm slot lease, enforcing pause, hierarchical holder quotas,
// --wait channel wakeups, config_source selection, snapshot builds, RAM-unlock preflight,
// and Caller Lifeline cleanup.
func (m *Manager) Acquire(ctx context.Context, req contracts.AcquireRequest) (*contracts.AcquireResponse, error) {
	defer wipeEphemeralCredentials(req.Credentials)
	holder := normalizeHolder(req.Holder)
	if holder == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "holder is required")
	}
	baseRef, err := contracts.ValidateGitBranchRef("base_ref", req.BaseRef)
	if err != nil {
		return nil, err
	}
	req.BaseRef = baseRef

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

	slotClass, err := contracts.ResolveAcquireSlotClass(req.SlotClass, req.Ephemeral, hasProject)
	if err != nil {
		return nil, err
	}
	ephemeral := slotClass == contracts.SlotClassEphemeral
	isDedicated := slotClass == contracts.SlotClassDedicated
	var (
		dedicatedTTLSec   int64
		dedicatedNoAutoPk bool
	)
	if !isDedicated && req.TTLSec != nil {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "ttl_sec is only supported for dedicated slots")
	}
	if isDedicated {
		dedicatedTTLSec, dedicatedNoAutoPk, err = contracts.ValidateDedicatedTTL(req.TTLSec, m.dedicatedDefaultTTLSec, m.dedicatedMaxTTLSec)
		if err != nil {
			return nil, err
		}
	}

	var (
		projectKey         string
		projectLabel       string
		repoRoot           string
		mainRepoName       string
		devcontainerSource string
		devcontainerSHA    string
		differsFromRemote  *bool
		discovered         *contracts.DiscoveredConfig
		preVerifiedRepos   []string
	)
	if hasProject {
		if m.deps.Auth != nil && req.Profile == nil {
			return nil, contracts.NewError(contracts.ErrIdentityMissing, "project identity profile is required").
				WithHint("Configure .devcontainer/agent-devcontainer/profile.json with 'profile init'.")
		}
		ensureCtx := ctx
		if req.Profile != nil {
			preVerifiedRepos = m.collectPreEnsureTargetRepos(ctx, req.Project, req.ProjectRemoteHint, req.InlineJSON, sanitizedFiles)
			if err := m.verifyProfileV3(ctx, req.Profile, req.Credentials, preVerifiedRepos); err != nil {
				return nil, err
			}
			ensureCtx = contracts.WithProfileAuth(contracts.WithGitIdentity(ctx, req.Profile.GitUserName, req.Profile.GitUserEmail), req.Profile, req.Credentials)
		}
		if m.deps.ProjectMgr != nil {
			var id *contracts.ProjectIdentity
			if cloner, ok := m.deps.ProjectMgr.(contracts.ProjectCloner); ok {
				id, err = cloner.EnsureRepo(ensureCtx, req.Project, req.ProjectRemoteHint)
			} else {
				id, err = m.deps.ProjectMgr.ResolveIdentity(ensureCtx, req.Project)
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

	if req.Profile != nil {
		if full := collectGitHubSlugs(repoSources(repoRoot, req.ProjectRemoteHint, req.Project, additionalRepos)...); hasProject && !slices.EqualFunc(preVerifiedRepos, full, strings.EqualFold) {
			if err := m.verifyProfileV3(ctx, req.Profile, req.Credentials, full); err != nil {
				return nil, err
			}
		}
		ctx = contracts.WithProfileAuth(contracts.WithGitIdentity(ctx, req.Profile.GitUserName, req.Profile.GitUserEmail), req.Profile, nil)
	}

	allowedHosts := mergeUniqueStrings(baseDomains, req.AllowHosts)

	// Warm clean slot reuse when neither dedicated, --fresh-db, --refresh, nor inline mode is requested.
	if !isDedicated && !req.FreshDB && !req.Refresh && !isInline {
		if reusedResp, ok, err := m.tryReuseWarmSlot(ctx, projectKey, holder, req, allowedHosts, devcontainerSource, devcontainerSHA, differsFromRemote); err != nil {
			return nil, err
		} else if ok {
			return reusedResp, nil
		}
	}
	if err := m.checkActiveSlotBaseRefConflict(ctx, req.SlotID, req.BaseRef); err != nil {
		return nil, err
	}

	idleLimit := m.idleLimitSec
	if ephemeral {
		idleLimit = m.ephemeralIdleLimitSec
	}

	slotID, rec, err := m.reserveSlotWithQuotaWaitForClass(ctx, holder, req, projectKey, projectLabel, repoRoot, mainRepoName, slotClass, ephemeral, dedicatedTTLSec, dedicatedNoAutoPk, idleLimit, peakBytes, isInline, devcontainerSource, devcontainerSHA, differsFromRemote, allowedHosts, dataVolumes)
	if err != nil {
		return nil, err
	}

	var snapshotDir string
	abortCreating := func(cause error) (*contracts.AcquireResponse, error) {
		m.clearSlotCredentials(slotID)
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
		}
		m.mu.Unlock()

		// Clean up resources BEFORE deleting m.slots[slotID] or waking waiters so
		// ProtectedSlotIDs() continues to protect this slot throughout teardown.
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		m.cleanupSlotResources(cleanCtx, rec, true)
		cancel()

		m.mu.Lock()
		if cur, ok := m.slots[slotID]; ok {
			if contracts.CanTransition(cur.State, contracts.SlotStateRemoved) {
				cur.State = contracts.SlotStateRemoved
			}
			delete(m.slots, slotID)
			delete(m.leaseTokens, slotID)
		}
		m.mu.Unlock()

		m.removeLeaseFile(slotID)
		if rec.IsDedicated() && m.deps.Scheduler != nil {
			m.deps.Scheduler.ReleaseDedicated(slotID)
		}
		m.notifyWaiters()

		if ctx.Err() != nil {
			return nil, contracts.WrapError(contracts.ErrCallerCancelled, "acquire cancelled by caller", ctx.Err())
		}
		return nil, cause
	}

	if req.Profile != nil && hasProject && m.deps.Auth != nil {
		if err := m.deps.Auth.BindSlotCredentials(ctx, slotID, firstGitHubSlug(repoSources(repoRoot, req.ProjectRemoteHint, req.Project, additionalRepos)...), req.Profile, req.Credentials); err != nil {
			return abortCreating(mapAuthLockedError(err, contracts.SecretKindForge))
		}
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
			InstanceID:      m.instanceID,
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
		gitCtx := contracts.WithBaseRef(contracts.WithRemoteUser(ctx, remoteUser), req.BaseRef)
		if req.Profile != nil && m.deps.Auth != nil {
			if primary := firstGitHubSlug(repoSources(repoRoot, req.ProjectRemoteHint, req.Project, additionalRepos)...); req.Profile.Auth == contracts.AuthModeToken || primary != "" {
				if tok, _, tokErr := m.deps.Auth.MintSlotGitToken(ctx, slotID, primary, req.Profile); tokErr == nil {
					gitToken = tok
				} else if contracts.IsCode(tokErr, contracts.ErrAuthLocked) || contracts.IsCode(tokErr, contracts.ErrRAMLocked) || len(additionalRepos) != 0 {
					return abortCreating(mapAuthLockedError(tokErr, contracts.SecretKindForge))
				}
			}
			gitCtx = m.withSlotRepoMinter(gitCtx, slotID, req.Profile)
		}
		repos, err := m.deps.GitOps.SetupSlotRepos(gitCtx, slotID, repoRoot, additionalRepos, gitToken)
		if err != nil {
			return abortCreating(err)
		}
		rec.Repos = repos
		m.syncGatewayGitPolicy(ctx, slotID, req.Profile, repos)
	}

	if repoRoot != "" && m.deps.Auth != nil && ctrID != "" && req.Profile != nil && req.Profile.Auth == contracts.AuthModeToken {
		if _, signErr := m.deps.Auth.ProvisionSlotSigningKey(ctx, slotID, ctrID, remoteUser); signErr != nil {
			return abortCreating(mapAuthLockedError(signErr, contracts.SecretKindSigning))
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
	if isDedicated {
		if dedicatedNoAutoPk || dedicatedTTLSec == 0 {
			rec.ExpiresAt = nil
		} else {
			exp := now.Add(time.Duration(dedicatedTTLSec) * time.Second)
			rec.ExpiresAt = &exp
		}
	}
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

func (m *Manager) tryReuseWarmSlot(ctx context.Context, projectKey, holder string, req contracts.AcquireRequest, allowedHosts []string, devcontainerSource, devcontainerSHA string, differsFromRemote *bool) (*contracts.AcquireResponse, bool, error) {
	for tried := make(map[string]bool); ; {
		if resp, ok, retry, err := m.tryReuseWarmSlotOnce(ctx, projectKey, holder, req, allowedHosts, devcontainerSource, devcontainerSHA, differsFromRemote, tried); !retry {
			return resp, ok, err
		}
	}
}

func (m *Manager) tryReuseWarmSlotOnce(ctx context.Context, projectKey, holder string, req contracts.AcquireRequest, allowedHosts []string, devcontainerSource, devcontainerSHA string, differsFromRemote *bool, tried map[string]bool) (*contracts.AcquireResponse, bool, bool, error) {
	callerSessHash := hashSessionID(req.SessionID)
	callerRootHash := hashSessionID(req.RootSessionID)
	m.mu.Lock()
	var candidate *contracts.LeaseRecord
	for _, s := range m.slots {
		if s.IsDedicated() || !contracts.ValidSlotClass(s.EffectiveClass()) {
			continue
		}
		if tried[s.SlotID] || s.State != contracts.SlotStateParked || s.ProjectKey != projectKey || ((s.Profile != nil || ((len(s.Repos) != 0 || strings.TrimSpace(s.RepoRoot) != "") && m.deps.Auth != nil)) && req.Profile == nil) {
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
		cp.Profile = copyProjectProfile(s.Profile)
		candidate = &cp
		break
	}
	m.mu.Unlock()

	if candidate == nil {
		return nil, false, false, nil
	}
	tried[candidate.SlotID] = true
	defer func() {
		m.mu.Lock()
		delete(m.wakingProfiles, candidate.SlotID)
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
		delete(m.wakingProfiles, candidate.SlotID)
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
		return nil, false, false, err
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
			return nil, false, strings.TrimSpace(req.SlotID) == "", nil
		}
		for i, r := range inspected {
			if r.Dirty || r.Untracked != 0 {
				revertParked()
				if i == 0 && req.BaseRef != "" && strings.TrimSpace(req.SlotID) != "" && (r.Branch == "" || r.Branch != req.BaseRef) {
					return nil, false, false, contracts.NewError(contracts.ErrDirtyWorkspace, fmt.Sprintf("slot %q has uncommitted changes; cannot switch base_ref to %q", candidate.SlotID, req.BaseRef)).
						WithHint("Commit, push, or discard uncommitted changes before switching base_ref.")
				}
				return nil, false, strings.TrimSpace(req.SlotID) == "", nil
			}
		}
		if reconciler, ok := m.deps.GitOps.(slotIdentityReconciler); ok && req.Profile != nil {
			if driftErr := reconciler.CheckUnpushedAuthorDrift(gitCtx, candidate.SlotID, inspected, req.Profile.GitUserEmail); driftErr != nil {
				revertParked()
				if contracts.IsCode(driftErr, contracts.ErrIdentityDrift) && strings.TrimSpace(req.SlotID) == "" {
					return nil, false, true, nil
				}
				return nil, false, false, driftErr
			}
		}
		candidate.Repos = inspected
	}
	if req.Profile != nil {
		if _, err := m.reconcileSlotV3(ctx, candidate, req.Profile, req.Credentials, req.Project, req.ProjectRemoteHint, false); err != nil {
			revertParked()
			return nil, false, false, err
		}
	} else {
		m.syncGatewayGitPolicy(ctx, candidate.SlotID, nil, candidate.Repos)
		m.setWakingProfile(candidate.SlotID, nil)
	}
	if m.deps.GitOps != nil && len(candidate.Repos) != 0 {
		resetCtx := contracts.WithBaseRef(contracts.WithRemoteUser(ctx, candidate.RemoteUser), req.BaseRef)
		if err := m.deps.GitOps.ResetWarmSlot(resetCtx, candidate.SlotID, candidate.Repos); err != nil {
			revertParked()
			return nil, false, false, err
		}
	}

	if m.deps.Gateway != nil {
		if _, isResumer := m.deps.Gateway.(gatewayPauserResumer); !isResumer {
			if err := m.deps.Gateway.UpdateAllowedHosts(ctx, candidate.SlotID, allowedHosts); err != nil {
				revertParked()
				return nil, false, false, err
			}
		}
	}

	leaseToken, err := generateRandomHex(32)
	if err != nil {
		revertParked()
		return nil, false, false, contracts.WrapError(contracts.ErrInternal, "generate lease token", err)
	}

	m.mu.Lock()
	delete(m.wakingProfiles, candidate.SlotID)
	cur, ok := m.slots[candidate.SlotID]
	if !ok {
		m.mu.Unlock()
		return nil, false, false, nil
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
	cur.Profile = cmp.Or(copyProjectProfile(req.Profile), cur.Profile)
	cur.LeaseTokenSHA256 = sha256Hex(leaseToken)
	cur.SessionSHA256 = hashSessionID(req.SessionID)
	cur.RootSessionSHA256 = hashSessionID(req.RootSessionID)
	m.leaseTokens[cur.SlotID] = internalLeaseToken{
		token:         leaseToken,
		sessionSHA256: cur.SessionSHA256,
	}
	cur.LastActivityAt = time.Now().UTC()
	cur.ParkedAt = nil
	cur.Repos = candidate.Repos
	cur.Reason = ""
	cp := *cur
	cp.DiffersFromRemote = copyBoolPtr(cur.DiffersFromRemote)
	cp.Profile = copyProjectProfile(cur.Profile)
	_ = m.persistLease(cur)
	m.mu.Unlock()

	return buildAcquireResponse(&cp, true), true, false, nil
}

func (m *Manager) checkActiveSlotBaseRefConflict(ctx context.Context, slotID, baseRef string) error {
	if strings.TrimSpace(slotID) == "" || baseRef == "" || m.deps.GitOps == nil {
		return nil
	}
	m.mu.Lock()
	existing, ok := m.slots[slotID]
	if !ok || existing.State != contracts.SlotStateActive || len(existing.Repos) == 0 {
		m.mu.Unlock()
		return nil
	}
	remoteUser := existing.RemoteUser
	repos := append([]contracts.RepoStatus(nil), existing.Repos...)
	m.mu.Unlock()

	inspected, err := m.deps.GitOps.InspectSlotRepos(contracts.WithRemoteUser(ctx, remoteUser), slotID, repos, "")
	if err != nil {
		return nil
	}
	if len(inspected) != 0 {
		mainRepo := inspected[0]
		if (mainRepo.Dirty || mainRepo.Untracked != 0) && (mainRepo.Branch == "" || mainRepo.Branch != baseRef) {
			return contracts.NewError(contracts.ErrDirtyWorkspace, fmt.Sprintf("slot %q has uncommitted changes; cannot switch base_ref to %q", slotID, baseRef)).
				WithHint("Commit, push, or discard uncommitted changes before switching base_ref.")
		}
	}
	return nil
}

func (m *Manager) countDedicatedLocked() (active int, total int) {
	for _, rec := range m.slots {
		if rec == nil || !rec.IsDedicated() {
			continue
		}
		if contracts.IsDedicatedTotalState(rec.State) {
			total++
		}
		if contracts.IsDedicatedActiveState(rec.State) || (rec.State == contracts.SlotStateParked && m.resumingDedicated[rec.SlotID]) {
			active++
		}
	}
	return active, total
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
	slotClass := contracts.SlotClassStandard
	if ephemeral {
		slotClass = contracts.SlotClassEphemeral
	}
	return m.reserveSlotWithQuotaWaitForClass(ctx, holder, req, projectKey, projectLabel, repoRoot, mainRepoName, slotClass, ephemeral, 0, false, idleLimit, peakBytes, isInline, devcontainerSource, devcontainerSHA, differsFromRemote, allowedHosts, dataVolumes)
}

func (m *Manager) reserveSlotWithQuotaWaitForClass(
	ctx context.Context,
	holder string,
	req contracts.AcquireRequest,
	projectKey, projectLabel, repoRoot, mainRepoName string,
	slotClass contracts.SlotClass,
	ephemeral bool,
	dedicatedTTLSec int64,
	dedicatedNoAutoPk bool,
	idleLimit, peakBytes int64,
	isInline bool,
	devcontainerSource, devcontainerSHA string,
	differsFromRemote *bool,
	allowedHosts, dataVolumes []string,
) (string, *contracts.LeaseRecord, error) {
	isDedicated := slotClass == contracts.SlotClassDedicated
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
			if existing, exists := m.slots[req.SlotID]; exists {
				m.mu.Unlock()
				return "", nil, contracts.NewError(contracts.ErrSlotBusy, fmt.Sprintf("slot %q is already in state %s", req.SlotID, existing.State))
			}
		}

		quotaPrefix, quotaErr := m.checkHolderQuotaLocked(holder)
		var dedicatedLimitErr error
		if isDedicated {
			activeCount, totalCount := m.countDedicatedLocked()
			if totalCount >= m.dedicatedMaxTotal {
				dedicatedLimitErr = contracts.NewError(
					contracts.ErrQuotaExceeded,
					fmt.Sprintf("dedicated total slot limit (%d) reached", m.dedicatedMaxTotal),
				).WithRetryable(true)
			} else if activeCount >= m.dedicatedMaxActive {
				dedicatedLimitErr = contracts.NewError(
					contracts.ErrQuotaExceeded,
					fmt.Sprintf("dedicated active slot limit (%d) reached", m.dedicatedMaxActive),
				).WithRetryable(true)
			}
		}

		if quotaErr == nil && dedicatedLimitErr == nil {
			slotID := strings.TrimSpace(req.SlotID)
			if slotID == "" {
				slotID = "slot-" + randHex6()
			}
			if isDedicated && m.deps.Scheduler != nil {
				if ramErr := m.deps.Scheduler.ReserveDedicated(slotID, peakBytes); ramErr != nil {
					if ee, ok := contracts.AsEngineError(ramErr); !ok || !ee.Retryable {
						m.mu.Unlock()
						return "", nil, ramErr
					}
					dedicatedLimitErr = ramErr
				}
			}
			if dedicatedLimitErr == nil {
				now := time.Now().UTC()
				var ttlSec int64
				var expiresAt *time.Time
				if isDedicated && !dedicatedNoAutoPk && dedicatedTTLSec > 0 {
					ttlSec = dedicatedTTLSec
					exp := now.Add(time.Duration(dedicatedTTLSec) * time.Second)
					expiresAt = &exp
				}
				rec := &contracts.LeaseRecord{
					SlotID:             slotID,
					ProjectKey:         projectKey,
					ProjectLabel:       projectLabel,
					RepoRoot:           repoRoot,
					MainRepoName:       mainRepoName,
					State:              contracts.SlotStateCreating,
					Holder:             holder,
					Ephemeral:          ephemeral,
					SlotClass:          slotClass,
					IdleLimitSec:       idleLimit,
					CreatedAt:          now,
					LastActivityAt:     now,
					ExpiresAt:          expiresAt,
					TTLSec:             ttlSec,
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
					Profile:            copyProjectProfile(req.Profile),
				}
				m.slots[slotID] = rec
				_ = m.persistLease(rec)
				cp := *rec
				cp.DiffersFromRemote = copyBoolPtr(rec.DiffersFromRemote)
				cp.ExpiresAt = copyTimePtr(rec.ExpiresAt)
				m.mu.Unlock()
				return slotID, &cp, nil
			}
		}

		// Try evicting an unclaimed or expired non-dedicated slot before rejecting/waiting on holder quota.
		if quotaErr != nil {
			evictTarget := m.popEvictableSlotLocked()
			if evictTarget != nil {
				m.mu.Unlock()
				_ = m.evictClaimedSlot(ctx, evictTarget)
				continue
			}
		}

		if !req.Wait {
			m.mu.Unlock()
			if dedicatedLimitErr != nil {
				return "", nil, dedicatedLimitErr
			}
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
		fallbackTick := time.NewTicker(time.Second)

		select {
		case <-ch:
			fallbackTick.Stop()
			if timer != nil {
				timer.Stop()
			}
			m.removeWaiter(waitID)
		case <-fallbackTick.C:
			fallbackTick.Stop()
			if timer != nil {
				timer.Stop()
			}
			m.removeWaiter(waitID)
		case <-timerC:
			fallbackTick.Stop()
			m.removeWaiter(waitID)
			return "", nil, contracts.NewError(contracts.ErrTimeout, "timed out waiting for slot quota")
		case <-ctx.Done():
			fallbackTick.Stop()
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

	if !req.Discard && !cp.IsEphemeral() && m.deps.GitOps != nil && len(cp.Repos) != 0 {
		var gitToken string
		needsRemoteToken := false
		for _, r := range cp.Repos {
			if r.Mode == contracts.RepoModeRW && r.HasRemote {
				needsRemoteToken = true
				break
			}
		}
		verifyCtx := contracts.WithRemoteUser(ctx, cp.RemoteUser)
		if needsRemoteToken && m.deps.Auth != nil && cp.RepoRoot != "" {
			var tokErr error
			gitToken, verifyCtx, tokErr = m.resolveReleaseToken(ctx, verifyCtx, &cp)
			if tokErr != nil {
				return nil, tokErr
			}
		}

		allDelivered, updated, err := m.deps.GitOps.VerifyDelivered(verifyCtx, req.SlotID, cp.Repos, gitToken)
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
	if cp.IsDedicated() && m.deps.Scheduler != nil {
		m.deps.Scheduler.ReleaseDedicated(req.SlotID)
	}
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
	m.parkingSlots[req.SlotID] = true
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		delete(m.parkingSlots, req.SlotID)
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
	cur, ok := m.slots[req.SlotID]
	if !ok {
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q not found", req.SlotID))
	}
	if !contracts.CanTransition(cur.State, contracts.SlotStateParked) {
		state := cur.State
		m.mu.Unlock()
		return nil, contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("cannot park slot in state %s", state))
	}
	now := time.Now().UTC()
	cur.State = contracts.SlotStateParked
	cur.Reason = req.Reason
	cur.ParkedAt = &now
	cur.LastActivityAt = now
	delete(m.leaseTokens, cur.SlotID)
	if err := m.persistLease(cur); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	wasDedicated := cur.IsDedicated()
	resp := &contracts.ParkResponse{
		SlotID: cur.SlotID,
		State:  cur.State,
	}
	m.mu.Unlock()

	if wasDedicated && m.deps.Scheduler != nil {
		m.deps.Scheduler.ReleaseDedicated(resp.SlotID)
	}
	m.notifyWaiters()
	return resp, nil
}

// Renew extends the TTL expiration of an active dedicated slot.
func (m *Manager) Renew(_ context.Context, req contracts.RenewRequest) (*contracts.RenewResponse, error) {
	slotID := strings.TrimSpace(req.SlotID)
	if slotID == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
	}
	holder := normalizeHolder(req.Holder)

	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.slots[slotID]
	if !ok {
		return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q not found", slotID))
	}
	if !rec.IsDedicated() {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("slot %q is class %q; renew is only supported for dedicated slots", slotID, rec.EffectiveClass()))
	}
	if err := m.authorizeLifecycleLocked(rec, holder, req.SessionID, req.RootSessionID, req.Takeover, req.Operator); err != nil {
		return nil, err
	}
	if rec.State == contracts.SlotStateParked {
		return nil, contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("slot %q is parked; cannot renew", slotID)).
			WithHint("Call resume (with optional ttl_sec) to reactivate a parked dedicated slot.")
	}
	if rec.State != contracts.SlotStateActive {
		return nil, contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("slot %q cannot be renewed in state %s", slotID, rec.State))
	}
	if m.parkingSlots[slotID] {
		return nil, contracts.NewError(contracts.ErrSlotBusy, fmt.Sprintf("slot %q is currently parking; cannot renew", slotID)).
			WithHint("Wait for park to complete, then call resume (with optional ttl_sec).")
	}
	effectiveTTLSec, disableAutoPark, err := contracts.ValidateDedicatedTTL(req.TTLSec, m.dedicatedDefaultTTLSec, m.dedicatedMaxTTLSec)
	if err != nil {
		return nil, err
	}

	prevTTLSec := rec.TTLSec
	prevExpiresAt := copyTimePtr(rec.ExpiresAt)
	prevLastActivity := rec.LastActivityAt
	now := time.Now().UTC()
	if disableAutoPark || effectiveTTLSec == 0 {
		rec.TTLSec = 0
		rec.ExpiresAt = nil
	} else {
		rec.TTLSec = effectiveTTLSec
		exp := now.Add(time.Duration(effectiveTTLSec) * time.Second)
		rec.ExpiresAt = &exp
	}
	rec.LastActivityAt = now

	if err := m.persistLease(rec); err != nil {
		rec.TTLSec = prevTTLSec
		rec.ExpiresAt = prevExpiresAt
		rec.LastActivityAt = prevLastActivity
		return nil, err
	}

	return &contracts.RenewResponse{
		SlotID:    rec.SlotID,
		State:     rec.State,
		SlotClass: rec.EffectiveClass(),
		ExpiresAt: copyTimePtr(rec.ExpiresAt),
	}, nil
}

// Resume returns a matching live slot, restores a rescue archive into a fresh slot,
// or acquires a slot and checks out a branch from origin.
func (m *Manager) Resume(ctx context.Context, req contracts.ResumeRequest) (*contracts.ResumeResponse, error) {
	defer wipeEphemeralCredentials(req.Credentials)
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
		if !matched.IsDedicated() && req.TTLSec != nil {
			m.mu.Unlock()
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "ttl_sec is only supported for dedicated slots")
		}
		var (
			resumeUpdateTTL   bool
			resumeExplicitTTL bool
			resumeTTLSec      int64
			resumeNoAutoPark  bool
			reservedDedicated bool
		)
		if matched.IsDedicated() {
			if req.TTLSec != nil {
				var ttlErr error
				resumeTTLSec, resumeNoAutoPark, ttlErr = contracts.ValidateDedicatedTTL(req.TTLSec, m.dedicatedDefaultTTLSec, m.dedicatedMaxTTLSec)
				if ttlErr != nil {
					m.mu.Unlock()
					return nil, ttlErr
				}
				resumeUpdateTTL = true
				resumeExplicitTTL = true
			} else if matched.ExpiresAt != nil {
				resumeTTLSec = m.dedicatedTTLForRecord(matched)
				if resumeTTLSec > 0 {
					resumeUpdateTTL = true
				}
			}
		}
		newSessHash := hashSessionID(req.SessionID)
		sessionChanging := newSessHash != "" && !constantTimeHexEqual(newSessHash, matched.SessionSHA256)
		if (req.Takeover || sessionChanging) && m.activeExecs[matched.SlotID] != 0 {
			m.mu.Unlock()
			return nil, contracts.NewError(contracts.ErrSlotBusy, fmt.Sprintf("slot %q has active foreground exec commands", matched.SlotID))
		}
		if matched.IsDedicated() && matched.State == contracts.SlotStateParked {
			activeCount, _ := m.countDedicatedLocked()
			if activeCount >= m.dedicatedMaxActive {
				m.mu.Unlock()
				return nil, contracts.NewError(
					contracts.ErrQuotaExceeded,
					fmt.Sprintf("dedicated active slot limit (%d) reached", m.dedicatedMaxActive),
				).WithRetryable(true)
			}
			if m.deps.Scheduler != nil {
				if ramErr := m.deps.Scheduler.ReserveDedicated(matched.SlotID, matched.RAMPeakBytes); ramErr != nil {
					m.mu.Unlock()
					return nil, ramErr
				}
				reservedDedicated = true
			}
			m.resumingDedicated[matched.SlotID] = true
		}
		snap := *matched
		snap.AllowedHosts = append([]string(nil), matched.AllowedHosts...)
		snap.DataVolumes = append([]string(nil), matched.DataVolumes...)
		snap.ForwardPorts = copyStringMap(matched.ForwardPorts)
		snap.Repos = append([]contracts.RepoStatus(nil), matched.Repos...)
		snap.Profile = copyProjectProfile(matched.Profile)
		snap.ExpiresAt = copyTimePtr(matched.ExpiresAt)
		m.activeExecs[matched.SlotID]++
		m.mu.Unlock()

		releaseActive := func() {
			m.mu.Lock()
			delete(m.wakingProfiles, snap.SlotID)
			delete(m.resumingDedicated, snap.SlotID)
			if m.activeExecs[snap.SlotID] <= 1 {
				delete(m.activeExecs, snap.SlotID)
			} else {
				m.activeExecs[snap.SlotID]--
			}
			m.mu.Unlock()
			if reservedDedicated && m.deps.Scheduler != nil {
				m.deps.Scheduler.ReleaseDedicated(snap.SlotID)
				m.notifyWaiters()
			}
		}

		isRepoBacked, wasParked := strings.TrimSpace(snap.RepoRoot) != "" || len(snap.Repos) != 0, snap.State == contracts.SlotStateParked
		if isRepoBacked && (snap.Profile != nil || m.deps.Auth != nil) && req.Profile == nil {
			releaseActive()
			return nil, contracts.NewError(contracts.ErrIdentityMissing, "project profile is required to resume repository-backed slot")
		}
		if req.Profile != nil {
			if err := m.verifyProfileV3(ctx, req.Profile, req.Credentials, collectGitHubSlugs(statusSources(snap.Repos, snap.RepoRoot)...)); err != nil {
				releaseActive()
				return nil, err
			}
		}
		recreated, ensureErr := m.ensureSlotRunning(ctx, &snap, req.AllowHosts)
		if ensureErr != nil {
			releaseActive()
			return nil, ensureErr
		}
		rollbackResume := func(clearCreds bool) {
			if wasParked || clearCreds {
				m.clearSlotCredentials(snap.SlotID)
			}
			if wasParked {
				cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_ = m.stopSlotContainers(cleanCtx, &snap)
				cancel()
			}
			releaseActive()
		}
		if req.Profile != nil {
			if bound, err := m.reconcileSlotV3(ctx, &snap, req.Profile, req.Credentials, req.Project, "", true); err != nil {
				rollbackResume(bound)
				return nil, err
			}
		} else {
			m.syncGatewayGitPolicy(ctx, snap.SlotID, snap.Profile, snap.Repos)
			if ghInst, ok := m.deps.GitOps.(slotGHInstaller); ok {
				_ = ghInst.InstallSlotGH(ctx, snap.SlotID)
			}
		}

		leaseToken, err := generateRandomHex(32)
		if err != nil {
			rollbackResume(req.Profile != nil)
			return nil, contracts.WrapError(contracts.ErrInternal, "generate lease token", err)
		}

		m.mu.Lock()
		delete(m.wakingProfiles, snap.SlotID)
		delete(m.resumingDedicated, snap.SlotID)
		if m.activeExecs[snap.SlotID] <= 1 {
			delete(m.activeExecs, snap.SlotID)
		} else {
			m.activeExecs[snap.SlotID]--
		}
		cur, ok := m.slots[snap.SlotID]
		if !ok {
			m.mu.Unlock()
			if reservedDedicated && m.deps.Scheduler != nil {
				m.deps.Scheduler.ReleaseDedicated(snap.SlotID)
				m.notifyWaiters()
			}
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
		cur.Profile = cmp.Or(copyProjectProfile(req.Profile), cur.Profile)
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
		resumeNow := time.Now().UTC()
		cur.LastActivityAt = resumeNow
		cur.ParkedAt = nil
		cur.Reason = ""
		if cur.IsDedicated() && resumeUpdateTTL {
			if resumeExplicitTTL {
				if resumeNoAutoPark || resumeTTLSec == 0 {
					cur.TTLSec = 0
					cur.ExpiresAt = nil
				} else {
					cur.TTLSec = resumeTTLSec
					exp := resumeNow.Add(time.Duration(resumeTTLSec) * time.Second)
					cur.ExpiresAt = &exp
				}
			} else if cur.ExpiresAt != nil {
				m.slideDedicatedTTLLocked(cur, resumeNow)
			}
		}
		cp := *cur
		cp.ExpiresAt = copyTimePtr(cur.ExpiresAt)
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
			if (insp.Metadata.Profile != nil || ((strings.TrimSpace(proj) != "" || len(insp.Metadata.Repos) != 0) && m.deps.Auth != nil)) && req.Profile == nil {
				return nil, contracts.NewError(contracts.ErrIdentityMissing, "project profile is required to restore repository-backed rescue archive")
			}
			acq, err := m.Acquire(ctx, contracts.AcquireRequest{
				Project: proj, Holder: holder, SessionID: req.SessionID, RootSessionID: req.RootSessionID,
				AllowHosts: req.AllowHosts, Profile: req.Profile, Credentials: req.Credentials,
			})
			if err != nil {
				return nil, err
			}
			teardownRestored := func() {
				cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_, _ = m.Release(cleanCtx, contracts.ReleaseRequest{SlotID: acq.SlotID, Holder: holder, Discard: true, Operator: true})
				cancel()
			}
			if _, err := m.deps.Rescue.RestoreArchive(ctx, target, acq.SlotID, insp.Metadata.RepoRoot); err != nil {
				teardownRestored()
				if ctx.Err() != nil {
					return nil, contracts.WrapError(contracts.ErrCallerCancelled, "resume cancelled by caller", ctx.Err())
				}
				return nil, err
			}
			if err := m.verifyRestoredArchiveV3(ctx, acq, insp.Metadata.Repos, req.Profile); err != nil {
				teardownRestored()
				return nil, err
			}
			return &contracts.ResumeResponse{AcquireResponse: *acq, RestoredFrom: "archive:" + target}, nil
		}
	}

	// 3. Resume from remote branch on project.
	if strings.TrimSpace(req.Project) == "" {
		return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("no live slot or rescue archive found for %q (provide project to resume branch)", target))
	}
	acq, err := m.Acquire(ctx, contracts.AcquireRequest{
		Project: req.Project, Holder: holder, SessionID: req.SessionID, RootSessionID: req.RootSessionID,
		AllowHosts: req.AllowHosts, Profile: req.Profile, Credentials: req.Credentials,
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
	execStartNow := time.Now().UTC()
	rec.LastActivityAt = execStartNow
	m.slideDedicatedTTLLocked(rec, execStartNow)
	m.activeExecs[req.SlotID]++
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if cur, exists := m.slots[req.SlotID]; exists {
			execEndNow := time.Now().UTC()
			cur.LastActivityAt = execEndNow
			m.slideDedicatedTTLLocked(cur, execEndNow)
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
			pt = &contracts.ProjectTelemetryV1{ProjectKey: rec.ProjectKey, ProjectLabel: rec.ProjectLabel, RepoRoot: rec.RepoRoot}
			byProj[rec.ProjectKey] = pt
		}
		if p := rec.Profile; p != nil && pt.AuthMode == "" {
			pt.AuthMode, pt.SecretSource, pt.SecretKey, pt.SigningSource, pt.SigningKey = p.Auth, p.SecretSource, p.SecretKey, p.SigningSource, p.SigningKey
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
			if pt.SecretSource == contracts.SecretSourceRAM && pt.SecretKey != "" {
				pt.RAMUnlocked = m.deps.Auth.IsRAMUnlocked(contracts.SecretKindForge, pt.SecretKey)
			}
			if pt.SigningSource == contracts.SigningSourceRAM && pt.SigningKey != "" {
				pt.SigningUnlocked = m.deps.Auth.IsRAMUnlocked(contracts.SecretKindSigning, pt.SigningKey)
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
	cp.ParkedAt = copyTimePtr(rec.ParkedAt)
	cp.DiffersFromRemote = copyBoolPtr(rec.DiffersFromRemote)
	cp.AllowedHosts = append([]string(nil), rec.AllowedHosts...)
	cp.DataVolumes = append([]string(nil), rec.DataVolumes...)
	cp.ForwardPorts = copyStringMap(rec.ForwardPorts)
	cp.Repos = append([]contracts.RepoStatus(nil), rec.Repos...)
	cp.Profile = copyProjectProfile(rec.Profile)
	return &cp, true
}

func (m *Manager) dedicatedTTLForRecord(rec *contracts.LeaseRecord) int64 {
	if rec != nil && rec.TTLSec > 0 {
		return rec.TTLSec
	}
	return m.dedicatedDefaultTTLSec
}

func (m *Manager) slideDedicatedTTLLocked(rec *contracts.LeaseRecord, at time.Time) bool {
	if rec == nil || !rec.IsDedicated() || rec.State != contracts.SlotStateActive || rec.ExpiresAt == nil {
		return false
	}
	ttl := m.dedicatedTTLForRecord(rec)
	if ttl <= 0 {
		return false
	}
	next := at.Add(time.Duration(ttl) * time.Second)
	if next.After(*rec.ExpiresAt) {
		rec.ExpiresAt = &next
		return true
	}
	return false
}

func (m *Manager) touchActivityAt(slotID string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec, ok := m.slots[slotID]; ok {
		if at.After(rec.LastActivityAt) {
			rec.LastActivityAt = at
		}
		m.slideDedicatedTTLLocked(rec, at)
		if err := m.persistLease(rec); err != nil {
			fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) in TouchActivity: %v\n", slotID, err)
		}
	}
}

// TouchActivity resets LastActivityAt on slotfs or exec activity and slides dedicated ExpiresAt forward.
func (m *Manager) TouchActivity(slotID string) {
	m.touchActivityAt(slotID, time.Now().UTC())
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

// Shutdown stops background cleaners and zero-wipes all active RAM slot credentials.
func (m *Manager) Shutdown() {
	m.StopCleaners()
	if m.deps.Auth != nil {
		m.deps.Auth.ClearAllSlotCredentials()
	}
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

// StandardParkedMaxAgeSec returns the configured max age in seconds for parked standard slots (0 disables).
func (m *Manager) StandardParkedMaxAgeSec() int64 {
	return m.standardParkedMaxAgeSec
}

// MaxParkedSlots returns the configured max parked slot count before Pass 3 cleanup (0 disables).
func (m *Manager) MaxParkedSlots() int {
	return m.maxParkedSlots
}

// DedicatedMaxActive returns the daemon-wide maximum number of active dedicated slots.
func (m *Manager) DedicatedMaxActive() int {
	return m.dedicatedMaxActive
}

// DedicatedMaxTotal returns the daemon-wide maximum number of total (active + parked) dedicated slots.
func (m *Manager) DedicatedMaxTotal() int {
	return m.dedicatedMaxTotal
}

// DedicatedDefaultTTLSec returns the default TTL in seconds for dedicated slots (0 disables auto-park).
func (m *Manager) DedicatedDefaultTTLSec() int64 {
	return m.dedicatedDefaultTTLSec
}

// DedicatedMaxTTLSec returns the maximum allowed TTL in seconds for dedicated slots (0 means unlimited).
func (m *Manager) DedicatedMaxTTLSec() int64 {
	return m.dedicatedMaxTTLSec
}

// NotifyWaiters wakes all callers waiting for slot or capacity availability.
func (m *Manager) NotifyWaiters() {
	m.notifyWaiters()
}

func isRepoDirty(r contracts.RepoStatus) bool {
	return r.Mode == contracts.RepoModeRW &&
		(r.Dirty || r.Untracked != 0 || r.Ahead != 0 ||
			(!r.HasRemote && (!r.Delivered || (r.Branch != "" && r.Branch != "main"))))
}

func isRecordDirty(rec *contracts.LeaseRecord) bool {
	if rec == nil {
		return false
	}
	for _, r := range rec.Repos {
		if isRepoDirty(r) {
			return true
		}
	}
	return false
}

func isProtectedFailureReason(reason string) bool {
	switch reason {
	case "archive_failed", "container_vanished", "evict_interrupted":
		return true
	default:
		return false
	}
}

func isProtectedParkedRecord(rec *contracts.LeaseRecord) bool {
	if rec == nil {
		return false
	}
	if rec.IsDedicated() || !contracts.ValidSlotClass(rec.EffectiveClass()) {
		return true
	}
	if rec.IsEphemeral() {
		return false
	}
	return isRecordDirty(rec) || isProtectedFailureReason(rec.Reason)
}

func parkedSince(rec *contracts.LeaseRecord) time.Time {
	if rec == nil {
		return time.Time{}
	}
	if rec.ParkedAt != nil && !rec.ParkedAt.IsZero() {
		return *rec.ParkedAt
	}
	if !rec.LastActivityAt.IsZero() {
		return rec.LastActivityAt
	}
	return rec.CreatedAt
}

func copyTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

// RunFastCleanOnce runs two cleanup passes:
//   - Pass 2: inspects idle active slots (CPU <= 5% and 0 active execs); evicts clean or ephemeral slots,
//     and parks dirty non-ephemeral standard slots with ParkedAt set.
//   - Pass 3: enforces STANDARD_PARKED_MAX_AGE_SEC and MAX_PARKED_SLOTS on parked slots,
//     re-verifying activeExecs == 0 under lock and prioritizing clean slots before dirty slots.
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
	evicted := 0
	var lastErr string

	// Pass 1: active dedicated slots whose TTL has expired auto-park (never archive/delete).
	// Before auto-parking, check container CPU (> 5%) and gateway traffic timestamps to slide TTL.
	m.mu.Lock()
	var ttlExpired []*contracts.LeaseRecord
	for _, rec := range m.slots {
		if !rec.IsDedicated() || rec.State != contracts.SlotStateActive || m.activeExecs[rec.SlotID] != 0 {
			continue
		}
		if rec.ExpiresAt == nil || now.Before(*rec.ExpiresAt) {
			continue
		}
		cp := *rec
		cp.ParkedAt = copyTimePtr(rec.ParkedAt)
		cp.ExpiresAt = copyTimePtr(rec.ExpiresAt)
		ttlExpired = append(ttlExpired, &cp)
	}
	m.mu.Unlock()

	for _, cand := range ttlExpired {
		if ctx.Err() != nil {
			break
		}
		if cand.PrimaryContainerID != "" && m.deps.DockerInspect != nil {
			cpu, cpuErr := m.deps.DockerInspect.ContainerCPUUsagePercent(ctx, cand.PrimaryContainerID)
			if cpuErr == nil && cpu > fastCleanCPUTreshold {
				m.touchActivityAt(cand.SlotID, time.Now().UTC())
				continue
			}
		}
		if gwAct, ok := m.deps.Gateway.(gatewayActivityReader); ok {
			if gwAt, hasGW := gwAct.LastGatewayActivity(cand.SlotID); hasGW {
				checkNow := time.Now().UTC()
				if gwAt.After(checkNow) {
					gwAt = checkNow
				}
				m.mu.Lock()
				if cur, exists := m.slots[cand.SlotID]; exists && cur.IsDedicated() && cur.State == contracts.SlotStateActive && cur.ExpiresAt != nil && gwAt.After(cur.LastActivityAt) {
					cur.LastActivityAt = gwAt
					m.slideDedicatedTTLLocked(cur, gwAt)
					if pErr := m.persistLease(cur); pErr != nil {
						fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) on gateway activity: %v\n", cur.SlotID, pErr)
					}
				}
				m.mu.Unlock()
			}
		}
		m.mu.Lock()
		cur, ok := m.slots[cand.SlotID]
		if !ok || !cur.IsDedicated() || cur.State != contracts.SlotStateActive || m.activeExecs[cand.SlotID] != 0 {
			m.mu.Unlock()
			continue
		}
		if cur.ExpiresAt == nil || time.Now().UTC().Before(*cur.ExpiresAt) || !contracts.CanTransition(cur.State, contracts.SlotStateParked) {
			m.mu.Unlock()
			continue
		}
		m.activeExecs[cand.SlotID]++
		m.parkingSlots[cand.SlotID] = true
		snap := *cur
		m.mu.Unlock()

		stopErr := m.stopSlotContainers(ctx, &snap)
		m.mu.Lock()
		delete(m.parkingSlots, cand.SlotID)
		if m.activeExecs[cand.SlotID] <= 1 {
			delete(m.activeExecs, cand.SlotID)
		} else {
			m.activeExecs[cand.SlotID]--
		}
		if stopErr != nil {
			m.mu.Unlock()
			lastErr = stopErr.Error()
			continue
		}
		parked := false
		if cur2, exists := m.slots[cand.SlotID]; exists && cur2.IsDedicated() && contracts.CanTransition(cur2.State, contracts.SlotStateParked) {
			parkNow := time.Now().UTC()
			cur2.State = contracts.SlotStateParked
			cur2.Reason = "ttl_expired"
			cur2.ParkedAt = &parkNow
			cur2.LastActivityAt = parkNow
			delete(m.leaseTokens, cur2.SlotID)
			if pErr := m.persistLease(cur2); pErr != nil {
				fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) on ttl_expired park: %v\n", cur2.SlotID, pErr)
				lastErr = pErr.Error()
			}
			parked = true
		}
		m.mu.Unlock()
		if parked {
			if m.deps.Scheduler != nil {
				m.deps.Scheduler.ReleaseDedicated(cand.SlotID)
			}
			m.notifyWaiters()
		}
	}

	m.mu.Lock()
	var candidates []*contracts.LeaseRecord
	for _, rec := range m.slots {
		// Pass 2 inspects only active non-dedicated idle slots with 0 active execs.
		if rec.IsDedicated() || !contracts.ValidSlotClass(rec.EffectiveClass()) {
			continue
		}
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
		cp.ParkedAt = copyTimePtr(rec.ParkedAt)
		cp.Repos = append([]contracts.RepoStatus(nil), rec.Repos...)
		candidates = append(candidates, &cp)
	}
	m.mu.Unlock()

	// Pass 2: idle active slots.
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

		// Re-inspect Git cleanliness for non-ephemeral repo-backed slots before deciding evict vs park.
		dirty := false
		if !cand.Ephemeral {
			dirty = isRecordDirty(cand)
			if len(cand.Repos) > 0 && m.deps.GitOps != nil {
				inspected, inspErr := m.deps.GitOps.InspectSlotRepos(contracts.WithRemoteUser(ctx, cand.RemoteUser), cand.SlotID, cand.Repos, "")
				if inspErr == nil {
					cand.Repos = inspected
					dirty = isRecordDirty(cand)
				} else {
					// Fail-closed: treat non-ephemeral repo-backed slot as dirty when inspection fails.
					dirty = true
				}
			}
		}

		if cand.Ephemeral || !dirty {
			// Clean or ephemeral: evict.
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
			if len(cand.Repos) > 0 {
				cur.Repos = append([]contracts.RepoStatus(nil), cand.Repos...)
			}
			if pErr := m.persistLease(cur); pErr != nil {
				fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) in RunFastCleanOnce pass 2: %v\n", cur.SlotID, pErr)
				lastErr = pErr.Error()
			}
			snap := *cur
			snap.ParkedAt = copyTimePtr(cur.ParkedAt)
			snap.Repos = append([]contracts.RepoStatus(nil), cur.Repos...)
			m.mu.Unlock()

			m.clearSlotCredentials(snap.SlotID)
			if err := m.archiveAndTeardown(ctx, &snap); err != nil {
				lastErr = err.Error()
				if pErr := m.rollbackEvictingToParked(snap.SlotID, snap.Repos, "archive_failed"); pErr != nil {
					lastErr = pErr.Error()
				}
				continue
			}
			m.finalizeEvictedSlot(snap.SlotID)
			evicted++
			continue
		}

		// Dirty non-ephemeral standard slot: park with ParkedAt instead of deleting.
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
		if !contracts.CanTransition(cur.State, contracts.SlotStateParked) {
			m.mu.Unlock()
			continue
		}
		m.activeExecs[cand.SlotID]++
		snap := *cur
		snap.ParkedAt = copyTimePtr(cur.ParkedAt)
		snap.Repos = append([]contracts.RepoStatus(nil), cur.Repos...)
		m.mu.Unlock()

		stopErr := m.stopSlotContainers(ctx, &snap)
		m.mu.Lock()
		if m.activeExecs[cand.SlotID] <= 1 {
			delete(m.activeExecs, cand.SlotID)
		} else {
			m.activeExecs[cand.SlotID]--
		}
		if stopErr != nil {
			m.mu.Unlock()
			lastErr = stopErr.Error()
			continue
		}
		if cur2, exists := m.slots[cand.SlotID]; exists && contracts.CanTransition(cur2.State, contracts.SlotStateParked) {
			parkNow := time.Now().UTC()
			cur2.State = contracts.SlotStateParked
			cur2.Reason = "idle_dirty"
			cur2.ParkedAt = &parkNow
			cur2.LastActivityAt = parkNow
			if len(cand.Repos) > 0 {
				cur2.Repos = append([]contracts.RepoStatus(nil), cand.Repos...)
			}
			delete(m.leaseTokens, cur2.SlotID)
			if pErr := m.persistLease(cur2); pErr != nil {
				fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) on idle park: %v\n", cur2.SlotID, pErr)
				lastErr = pErr.Error()
			}
		}
		m.mu.Unlock()
		m.notifyWaiters()
	}

	// Pass 3: enforce STANDARD_PARKED_MAX_AGE_SEC and MAX_PARKED_SLOTS on parked slots.
	type parkedCandidate struct {
		slotID string
		dirty  bool
		since  time.Time
	}
	pass3Now := time.Now().UTC()
	m.mu.Lock()
	totalParked := 0
	var ageExpired []parkedCandidate
	var remaining []parkedCandidate
	for _, rec := range m.slots {
		if rec.IsDedicated() || !contracts.ValidSlotClass(rec.EffectiveClass()) {
			continue
		}
		if rec.State != contracts.SlotStateParked {
			continue
		}
		totalParked++
		if m.activeExecs[rec.SlotID] != 0 {
			continue
		}
		since := parkedSince(rec)
		cand := parkedCandidate{
			slotID: rec.SlotID,
			dirty:  isProtectedParkedRecord(rec),
			since:  since,
		}
		if m.standardParkedMaxAgeSec > 0 && pass3Now.Sub(since) > time.Duration(m.standardParkedMaxAgeSec)*time.Second {
			ageExpired = append(ageExpired, cand)
		} else {
			remaining = append(remaining, cand)
		}
	}
	m.mu.Unlock()

	sortParked := func(list []parkedCandidate) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].dirty != list[j].dirty {
				return !list[i].dirty // clean before dirty
			}
			if !list[i].since.Equal(list[j].since) {
				return list[i].since.Before(list[j].since) // oldest first
			}
			return list[i].slotID < list[j].slotID
		})
	}
	sortParked(ageExpired)
	sortParked(remaining)

	pass3Targets := make([]parkedCandidate, 0, len(ageExpired))
	pass3Targets = append(pass3Targets, ageExpired...)
	if m.maxParkedSlots > 0 {
		remainingAfterAge := totalParked - len(ageExpired)
		if remainingAfterAge > m.maxParkedSlots {
			excess := remainingAfterAge - m.maxParkedSlots
			if excess > len(remaining) {
				excess = len(remaining)
			}
			pass3Targets = append(pass3Targets, remaining[:excess]...)
		}
	}
	sortParked(pass3Targets)

	for _, target := range pass3Targets {
		if ctx.Err() != nil {
			break
		}
		// Re-verify under lock that slot is still parked and has activeExecs == 0.
		m.mu.Lock()
		cur, ok := m.slots[target.slotID]
		if !ok || cur.IsDedicated() || !contracts.ValidSlotClass(cur.EffectiveClass()) || cur.State != contracts.SlotStateParked || m.activeExecs[target.slotID] != 0 {
			m.mu.Unlock()
			continue
		}
		if !contracts.CanTransition(cur.State, contracts.SlotStateEvicting) {
			m.mu.Unlock()
			continue
		}
		cur.State = contracts.SlotStateEvicting
		if pErr := m.persistLease(cur); pErr != nil {
			fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) in RunFastCleanOnce pass 3: %v\n", cur.SlotID, pErr)
			lastErr = pErr.Error()
		}
		snap := *cur
		snap.ParkedAt = copyTimePtr(cur.ParkedAt)
		snap.Repos = append([]contracts.RepoStatus(nil), cur.Repos...)
		m.mu.Unlock()

		m.clearSlotCredentials(snap.SlotID)
		if err := m.archiveAndTeardown(ctx, &snap); err != nil {
			lastErr = err.Error()
			if pErr := m.rollbackEvictingToParked(snap.SlotID, snap.Repos, "archive_failed"); pErr != nil {
				lastErr = pErr.Error()
			}
			continue
		}
		m.finalizeEvictedSlot(snap.SlotID)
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

func (m *Manager) rollbackEvictingToParked(slotID string, repos []contracts.RepoStatus, reason string) error {
	now := time.Now().UTC()
	m.mu.Lock()
	cur, exists := m.slots[slotID]
	if !exists {
		m.mu.Unlock()
		return nil
	}
	if contracts.CanTransition(cur.State, contracts.SlotStateParked) {
		cur.State = contracts.SlotStateParked
	}
	cur.Reason = reason
	cur.ParkedAt = &now
	cur.LastActivityAt = now
	if len(repos) > 0 {
		cur.Repos = append([]contracts.RepoStatus(nil), repos...)
	}
	delete(m.leaseTokens, slotID)
	persistErr := m.persistLease(cur)
	m.mu.Unlock()
	if persistErr != nil {
		fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) on rollback to parked: %v\n", slotID, persistErr)
	}
	m.notifyWaiters()
	return persistErr
}

func (m *Manager) finalizeEvictedSlot(slotID string) {
	m.mu.Lock()
	if cur, exists := m.slots[slotID]; exists {
		if contracts.CanTransition(cur.State, contracts.SlotStateRemoved) {
			cur.State = contracts.SlotStateRemoved
		}
		delete(m.slots, slotID)
		delete(m.leaseTokens, slotID)
	}
	m.mu.Unlock()
	m.removeLeaseFile(slotID)
	m.notifyWaiters()
}

func (m *Manager) archiveAndTeardown(ctx context.Context, snap *contracts.LeaseRecord) error {
	if snap == nil {
		return nil
	}
	if snap.IsDedicated() || !contracts.ValidSlotClass(snap.EffectiveClass()) {
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("slot %q with class %q cannot be archived or evicted", snap.SlotID, snap.EffectiveClass()))
	}
	if !snap.Ephemeral && m.deps.Rescue != nil && len(snap.Repos) > 0 {
		needsArchive := true
		if m.deps.GitOps != nil {
			inspected, err := m.deps.GitOps.InspectSlotRepos(contracts.WithRemoteUser(ctx, snap.RemoteUser), snap.SlotID, snap.Repos, "")
			if err == nil {
				snap.Repos = inspected
				needsArchive = isRecordDirty(snap)
			}
		}
		if needsArchive {
			if _, err := m.deps.Rescue.ArchiveSlot(ctx, snap); err != nil {
				// Never delete volume or lease on ArchiveSlot error: stop containers (15s timeout) and return error.
				stopCtx, cancel := context.WithTimeout(context.Background(), archiveFailedStopTimeout)
				_ = m.stopSlotContainers(stopCtx, snap)
				cancel()
				return err
			}
		}
	}
	m.cleanupSlotResources(ctx, snap, true)
	return nil
}

func (m *Manager) evictClaimedSlot(ctx context.Context, target *contracts.LeaseRecord) error {
	if target == nil {
		return nil
	}
	m.clearSlotCredentials(target.SlotID)
	if err := m.archiveAndTeardown(ctx, target); err != nil {
		persistErr := m.rollbackEvictingToParked(target.SlotID, target.Repos, "archive_failed")
		if persistErr != nil {
			return fmt.Errorf("%w (rollback persistLease: %v)", err, persistErr)
		}
		return err
	}
	m.finalizeEvictedSlot(target.SlotID)
	return nil
}

func (m *Manager) popEvictableSlotLocked() *contracts.LeaseRecord {
	now := time.Now().UTC()
	var fallbackExpired *contracts.LeaseRecord
	for _, rec := range m.slots {
		if rec.IsDedicated() || !contracts.ValidSlotClass(rec.EffectiveClass()) {
			continue
		}
		if (rec.State != contracts.SlotStateActive && rec.State != contracts.SlotStateParked) || m.activeExecs[rec.SlotID] != 0 {
			continue
		}
		// Protect dirty and failure/recovery-marked non-ephemeral parked slots from quota eviction.
		if rec.State == contracts.SlotStateParked && isProtectedParkedRecord(rec) {
			continue
		}
		if rec.Holder == "" {
			if contracts.CanTransition(rec.State, contracts.SlotStateEvicting) {
				rec.State = contracts.SlotStateEvicting
				if pErr := m.persistLease(rec); pErr != nil {
					fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) in popEvictableSlotLocked: %v\n", rec.SlotID, pErr)
				}
				cp := *rec
				cp.ParkedAt = copyTimePtr(rec.ParkedAt)
				cp.Repos = append([]contracts.RepoStatus(nil), rec.Repos...)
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
		if pErr := m.persistLease(fallbackExpired); pErr != nil {
			fmt.Fprintf(os.Stderr, "lease warning: persistLease(%s) in popEvictableSlotLocked: %v\n", fallbackExpired.SlotID, pErr)
		}
		cp := *fallbackExpired
		cp.ParkedAt = copyTimePtr(fallbackExpired.ParkedAt)
		cp.Repos = append([]contracts.RepoStatus(nil), fallbackExpired.Repos...)
		return &cp
	}
	return nil
}

func (m *Manager) stopSlotContainers(ctx context.Context, rec *contracts.LeaseRecord) error {
	if rec == nil {
		return nil
	}
	m.clearSlotCredentials(rec.SlotID)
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
				InstanceID:      m.instanceID,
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
	return m.mintSlotGitTokenForRepo(ctx, slotID, "")
}

func (m *Manager) mintSlotGitTokenForRepo(ctx context.Context, slotID, targetRepo string) (string, error) {
	if m.deps.Auth == nil {
		return "", contracts.NewError(contracts.ErrAuthFailed, "auth provider is not configured")
	}
	m.mu.Lock()
	rec, ok := m.slots[slotID]
	var primaryRepo string
	var state contracts.SlotState
	var waking bool
	var profile *contracts.ProjectProfile
	if ok && rec != nil {
		state, profile = rec.State, copyProjectProfile(rec.Profile)
		if wp, hasWP := m.wakingProfiles[slotID]; hasWP && m.activeExecs[slotID] > 0 {
			waking, profile = true, copyProjectProfile(wp)
		}
		primaryRepo = firstGitHubSlug(statusSources(rec.Repos, rec.RepoRoot)...)
	}
	m.mu.Unlock()
	if !ok || (state != contracts.SlotStateActive && state != contracts.SlotStateCreating && !waking) {
		return "", contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q is not active", slotID))
	}
	if profile == nil {
		return "", contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("slot %q has no bound project profile", slotID))
	}
	tok, _, err := m.deps.Auth.MintSlotGitToken(ctx, slotID, cmp.Or(strings.TrimSpace(targetRepo), primaryRepo), profile)
	return tok, mapAuthLockedError(err, contracts.SecretKindForge)
}

func (m *Manager) syncGatewayGitPolicy(ctx context.Context, slotID string, profile *contracts.ProjectProfile, repos []contracts.RepoStatus) {
	if gwCtrl, ok := m.deps.Gateway.(gatewayGitProxyController); ok {
		_, _ = gwCtrl.EnsureTokenBroker(slotID)
	}
	var authMode contracts.AuthMode
	if profile != nil {
		authMode = profile.Auth
	}
	rules := make([]gateway.GitRepoRule, 0, len(repos))
	for _, r := range repos {
		if owner, repo, ok := gitops.ParseGitHubOwnerRepo(r.RemoteURL); ok {
			rules = append(rules, gateway.GitRepoRule{Owner: owner, Repo: repo, Mode: cmp.Or(r.Mode, contracts.RepoModeRO)})
		}
	}
	if gwRepo, ok := m.deps.Gateway.(gatewayRepoPolicyController); ok {
		_ = gwRepo.UpdateGitPolicy(ctx, slotID, authMode, rules)
	} else if gwCtrl, ok := m.deps.Gateway.(gatewayGitProxyController); ok {
		_ = gwCtrl.UpdateGitRepos(ctx, slotID, rules)
	}
}

func (m *Manager) clearSlotCredentials(slotID string) {
	if m.deps.Auth != nil && strings.TrimSpace(slotID) != "" {
		m.deps.Auth.ClearSlotCredentials(slotID)
	}
}

func (m *Manager) cleanupSlotResources(ctx context.Context, rec *contracts.LeaseRecord, removeWorkspace bool) {
	if rec == nil {
		return
	}
	m.clearSlotCredentials(rec.SlotID)
	if m.deps.Gateway != nil {
		_ = m.deps.Gateway.StopGateway(ctx, rec.SlotID)
	}
	cfgPath := ""
	if m.deps.StateDir != "" {
		candidate := filepath.Join(m.deps.StateDir, "generated", rec.SlotID, "devcontainer.json")
		if _, err := os.Stat(candidate); err == nil {
			cfgPath = candidate
		}
	}
	var resolvedDataVols []string
	for _, dv := range rec.DataVolumes {
		if volName := config.SlotDataVolumeName(rec.SlotID, dv); volName != "" {
			resolvedDataVols = append(resolvedDataVols, volName)
		}
	}
	needFallback := true
	if cleaner, ok := m.deps.Devcontainer.(slotCleanupRunner); ok && cleaner != nil {
		if err := cleaner.CleanupSlot(ctx, rec.SlotID, cfgPath, rec.WorkspaceVolume, resolvedDataVols, removeWorkspace); err == nil {
			needFallback = false
		}
	} else if m.deps.Devcontainer != nil {
		_ = m.deps.Devcontainer.Down(ctx, rec.SlotID, cfgPath, removeWorkspace)
	}
	if needFallback && m.deps.DockerInspect != nil {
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
			for _, volName := range resolvedDataVols {
				_ = m.deps.DockerInspect.RemoveVolume(ctx, volName)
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
		SlotClass:          rec.EffectiveClass(),
		ExpiresAt:          copyTimePtr(rec.ExpiresAt),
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
		if upper == "GH_TOKEN" || upper == "GITHUB_TOKEN" {
			continue
		}
		out[k] = v
	}
	return out
}

type dockerCLIInspector struct {
	instanceID string
	dockerBin  string
}

func (d *dockerCLIInspector) bin() string {
	if b := strings.TrimSpace(d.dockerBin); b != "" {
		return b
	}
	return "docker"
}

func (d *dockerCLIInspector) ContainerExists(ctx context.Context, containerID string) (bool, error) {
	if _, err := exec.LookPath(d.bin()); err != nil {
		return false, err
	}
	out, err := exec.CommandContext(ctx, d.bin(), "inspect", "-f", "{{.State.Running}}", containerID).Output()
	if err != nil {
		return false, nil
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

func (d *dockerCLIInspector) StopContainer(ctx context.Context, containerID string) error {
	if strings.TrimSpace(containerID) == "" {
		return nil
	}
	if _, err := exec.LookPath(d.bin()); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil
		}
		return err
	}
	out, err := exec.CommandContext(ctx, d.bin(), "stop", containerID).CombinedOutput()
	if err != nil && !isDockerNotFoundOutput(string(out)) {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("stop container %q (%s)", containerID, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) StartContainer(ctx context.Context, containerID string) error {
	if strings.TrimSpace(containerID) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "containerID is required")
	}
	if _, err := exec.LookPath(d.bin()); err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, d.bin(), "start", containerID).CombinedOutput()
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("start container %q (%s)", containerID, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) StopSlotContainers(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return nil
	}
	if _, err := exec.LookPath(d.bin()); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil
		}
		return err
	}
	// Do not require ado.instance here: Compose sidecars carry agent-devcontainer.slot=<slotID>
	// without ado.instance, and slotID is already owned by this orchestrator instance.
	args := []string{"ps", "-q", "--filter", "label=agent-devcontainer.slot=" + slotID}
	cOut, err := exec.CommandContext(ctx, d.bin(), args...).Output()
	if err != nil {
		return nil
	}
	ids := strings.Fields(string(cOut))
	if len(ids) == 0 {
		return nil
	}
	stopArgs := append([]string{"stop"}, ids...)
	out, err := exec.CommandContext(ctx, d.bin(), stopArgs...).CombinedOutput()
	if err != nil && !isDockerNotFoundOutput(string(out)) {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("stop containers for slot %q (%s)", slotID, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) StartSlotContainers(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return nil
	}
	if _, err := exec.LookPath(d.bin()); err != nil {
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
	cOut, err := exec.CommandContext(ctx, d.bin(), args...).Output()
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
	out, err := exec.CommandContext(ctx, d.bin(), startArgs...).CombinedOutput()
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("start containers for slot %q (%s)", slotID, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) RemoveSlotContainers(ctx context.Context, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return nil
	}
	if _, err := exec.LookPath(d.bin()); err != nil {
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
		cOut, err := exec.CommandContext(ctx, d.bin(), args...).Output()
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
	out, err := exec.CommandContext(ctx, d.bin(), rmArgs...).CombinedOutput()
	if err != nil && !isDockerNotFoundOutput(string(out)) {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("remove containers for slot %q (%s)", slotID, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) ContainerCPUUsagePercent(ctx context.Context, containerID string) (float64, error) {
	if _, err := exec.LookPath(d.bin()); err != nil {
		return 0, err
	}
	out, err := exec.CommandContext(ctx, d.bin(), "stats", "--no-stream", "--format", "{{.CPUPerc}}", containerID).Output()
	if err != nil {
		return 0, err
	}
	s := strings.TrimSuffix(strings.TrimSpace(string(out)), "%")
	return strconv.ParseFloat(s, 64)
}

func (d *dockerCLIInspector) ListLabeledResources(ctx context.Context) ([]LabeledContainer, []string, error) {
	if _, err := exec.LookPath(d.bin()); err != nil {
		return nil, nil, err
	}
	psArgs := []string{"ps", "-aq", "--filter", "label=agent-devcontainer.slot"}
	if d.instanceID != "" {
		psArgs = append(psArgs, "--filter", "label="+contracts.InstanceLabelKey+"="+d.instanceID)
	}
	var containers []LabeledContainer
	cOut, err := exec.CommandContext(ctx, d.bin(), psArgs...).Output()
	if err == nil {
		for _, id := range strings.Fields(string(cOut)) {
			slotOut, _ := exec.CommandContext(ctx, d.bin(), "inspect", "-f",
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
	nOut, err := exec.CommandContext(ctx, d.bin(), netArgs...).Output()
	if err == nil {
		networks = strings.Fields(string(nOut))
	}
	return containers, networks, nil
}

func (d *dockerCLIInspector) ListLabeledVolumes(ctx context.Context) ([]LabeledVolume, error) {
	bin := d.bin()
	if _, err := exec.LookPath(bin); err != nil {
		return nil, err
	}
	args := []string{
		"volume", "ls",
		"--filter", "label=agent-devcontainer.slot",
		"--format", `{{.Name}}|{{.Label "agent-devcontainer.slot"}}|{{.Label "ado.instance"}}`,
	}
	if d.instanceID != "" {
		args = append(args, "--filter", "label="+contracts.InstanceLabelKey+"="+d.instanceID)
	}
	out, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		return nil, err
	}
	var vols []LabeledVolume
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, "|")
		lv := LabeledVolume{Name: strings.TrimSpace(parts[0])}
		if len(parts) >= 2 {
			lv.SlotID = strings.TrimSpace(parts[1])
		}
		if len(parts) >= 3 {
			lv.InstanceID = strings.TrimSpace(parts[2])
		}
		if lv.Name != "" {
			vols = append(vols, lv)
		}
	}
	return vols, nil
}

func isDockerNotFoundOutput(out string) bool {
	lo := strings.ToLower(out)
	return strings.Contains(lo, "no such container") ||
		strings.Contains(lo, "no such volume") ||
		strings.Contains(lo, "no such network") ||
		strings.Contains(lo, "no such image") ||
		strings.Contains(lo, "is not running") ||
		strings.Contains(lo, "not found")
}

func (d *dockerCLIInspector) RemoveContainer(ctx context.Context, containerID string) error {
	if _, err := exec.LookPath(d.bin()); err != nil {
		return err
	}
	return exec.CommandContext(ctx, d.bin(), "rm", "-f", containerID).Run()
}

func (d *dockerCLIInspector) RemoveNetwork(ctx context.Context, networkName string) error {
	if _, err := exec.LookPath(d.bin()); err != nil {
		return err
	}
	return exec.CommandContext(ctx, d.bin(), "network", "rm", networkName).Run()
}

func (d *dockerCLIInspector) EnsureVolume(ctx context.Context, volumeName string, labels map[string]string) error {
	if strings.TrimSpace(volumeName) == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "volumeName is required")
	}
	if _, err := exec.LookPath(d.bin()); err != nil {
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
	if out, err := exec.CommandContext(ctx, d.bin(), args...).CombinedOutput(); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("create docker volume %q (%s)", volumeName, strings.TrimSpace(string(out))), err)
	}
	return nil
}

func (d *dockerCLIInspector) RemoveVolume(ctx context.Context, volumeName string) error {
	if _, err := exec.LookPath(d.bin()); err != nil {
		return err
	}
	return exec.CommandContext(ctx, d.bin(), "volume", "rm", "-f", volumeName).Run()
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

func copyProjectProfile(p *contracts.ProjectProfile) *contracts.ProjectProfile {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func wipeEphemeralCredentials(c *contracts.EphemeralCredentials) {
	if c != nil {
		c.ForgeSecret, c.SigningPrivateKey = "", ""
	}
}

func (m *Manager) verifyProfileV3(ctx context.Context, p *contracts.ProjectProfile, c *contracts.EphemeralCredentials, repos []string) error {
	if m.deps.Auth != nil {
		if err := m.deps.Auth.ValidateProfile(p); err != nil {
			return err
		}
		_, err := m.deps.Auth.VerifyProfile(ctx, p, c, repos, false)
		return mapAuthLockedError(err, contracts.SecretKindForge)
	}
	return contracts.ValidateProjectProfile(p)
}

func (m *Manager) withSlotRepoMinter(ctx context.Context, slotID string, p *contracts.ProjectProfile) context.Context {
	if m.deps.Auth != nil && p != nil {
		cp := copyProjectProfile(p)
		return gitops.WithRepoTokenMinter(ctx, func(mctx context.Context, targetRepo string) (string, error) {
			tok, _, err := m.deps.Auth.MintSlotGitToken(mctx, slotID, targetRepo, cp)
			return tok, err
		})
	}
	return ctx
}

func (m *Manager) setWakingProfile(slotID string, p *contracts.ProjectProfile) {
	m.mu.Lock()
	m.wakingProfiles[slotID] = copyProjectProfile(p)
	m.mu.Unlock()
}

func (m *Manager) reconcileSlotV3(ctx context.Context, snap *contracts.LeaseRecord, profile *contracts.ProjectProfile, creds *contracts.EphemeralCredentials, projRef, remoteHint string, checkDrift bool) (bound bool, _ error) {
	gitCtx := contracts.WithRemoteUser(ctx, snap.RemoteUser)
	reconciler, _ := m.deps.GitOps.(slotIdentityReconciler)
	if checkDrift && reconciler != nil && len(snap.Repos) != 0 {
		if err := reconciler.CheckUnpushedAuthorDrift(gitCtx, snap.SlotID, snap.Repos, profile.GitUserEmail); err != nil {
			return false, err
		}
	}
	if m.deps.Auth != nil && (strings.TrimSpace(snap.RepoRoot) != "" || len(snap.Repos) != 0) {
		bound = true
		if err := m.deps.Auth.BindSlotCredentials(ctx, snap.SlotID, firstGitHubSlug(statusSources(snap.Repos, snap.RepoRoot, remoteHint, projRef)...), profile, creds); err != nil {
			return true, mapAuthLockedError(err, contracts.SecretKindForge)
		}
	}
	m.setWakingProfile(snap.SlotID, profile)
	if profile.Auth == contracts.AuthModeToken && m.deps.Auth != nil && snap.PrimaryContainerID != "" {
		if _, err := m.deps.Auth.ProvisionSlotSigningKey(ctx, snap.SlotID, snap.PrimaryContainerID, snap.RemoteUser); err != nil {
			return bound, mapAuthLockedError(err, contracts.SecretKindSigning)
		}
	}
	if reconciler != nil && len(snap.Repos) != 0 {
		if err := reconciler.ReconcileSlotGitConfig(gitCtx, snap.SlotID, snap.Repos, profile, snap.RemoteUser); err != nil {
			return bound, err
		}
	}
	m.syncGatewayGitPolicy(ctx, snap.SlotID, profile, snap.Repos)
	if ghInst, ok := m.deps.GitOps.(slotGHInstaller); ok {
		_ = ghInst.InstallSlotGH(ctx, snap.SlotID)
	}
	return bound, nil
}

func (m *Manager) verifyRestoredArchiveV3(ctx context.Context, acq *contracts.AcquireResponse, fallbackRepos []contracts.RepoStatus, profile *contracts.ProjectProfile) error {
	reconciler, ok := m.deps.GitOps.(slotIdentityReconciler)
	repos := acq.Repos
	if len(repos) == 0 {
		repos = fallbackRepos
	}
	if profile == nil || !ok || len(repos) == 0 {
		return nil
	}
	var remoteUser string
	if slotRec, ok := m.GetSlot(acq.SlotID); ok {
		remoteUser = slotRec.RemoteUser
	}
	gitCtx := contracts.WithRemoteUser(ctx, remoteUser)
	if refreshed, err := m.deps.GitOps.InspectSlotRepos(gitCtx, acq.SlotID, repos, ""); err == nil && len(refreshed) != 0 {
		repos, acq.Repos = refreshed, refreshed
	}
	if err := reconciler.CheckUnpushedAuthorDrift(gitCtx, acq.SlotID, repos, profile.GitUserEmail); err != nil {
		return err
	}
	return reconciler.ReconcileSlotGitConfig(gitCtx, acq.SlotID, repos, profile, remoteUser)
}

func (m *Manager) resolveReleaseToken(ctx, verifyCtx context.Context, cp *contracts.LeaseRecord) (string, context.Context, error) {
	if m.deps.Auth == nil {
		return "", verifyCtx, nil
	}
	if cp.Profile == nil {
		return "", verifyCtx, contracts.NewError(contracts.ErrIdentityMissing, "project profile is required to verify slot delivery")
	}
	if primary := firstGitHubSlug(statusSources(cp.Repos, cp.RepoRoot)...); cp.Profile.Auth == contracts.AuthModeToken || primary != "" {
		if cp.State == contracts.SlotStateActive {
			tok, _, err := m.deps.Auth.MintSlotGitToken(ctx, cp.SlotID, primary, cp.Profile)
			return tok, m.withSlotRepoMinter(verifyCtx, cp.SlotID, cp.Profile), mapAuthLockedError(err, contracts.SecretKindForge)
		}
		if cp.State == contracts.SlotStateParked && cp.Profile.SecretSource == contracts.SecretSourceRAM {
			tok, _, err := m.deps.Auth.MintTokenForProfile(ctx, cp.Profile, nil, primary)
			return tok, verifyCtx, mapAuthLockedError(err, contracts.SecretKindForge)
		}
	}
	return "", verifyCtx, nil
}

var githubSlugCandidateRe = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

func extractGitHubSlug(raw string) (string, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(raw), ".git")
	if o, r, ok := gitops.ParseGitHubOwnerRepo(s); ok {
		return o + "/" + r, true
	}
	if info, err := os.Stat(raw); err == nil && info.IsDir() {
		if _, err := os.Stat(filepath.Join(raw, ".git")); err == nil {
			out, _ := exec.Command("git", "-c", "safe.directory=*", "-C", raw, "config", "--get", "remote.origin.url").Output()
			if o, r, ok := gitops.ParseGitHubOwnerRepo(strings.TrimSpace(string(out))); ok {
				return o + "/" + r, true
			}
		}
		return "", false
	}
	if p := strings.Split(s, "/"); len(p) == 2 && !strings.HasPrefix(s, ".") && githubSlugCandidateRe.MatchString(s) && p[1] != "." && p[1] != ".." {
		return p[0] + "/" + p[1], true
	}
	return "", false
}

func firstGitHubSlug(sources ...string) string {
	for _, raw := range sources {
		if slug, ok := extractGitHubSlug(raw); ok {
			return slug
		}
	}
	return ""
}

func collectGitHubSlugs(sources ...string) []string {
	seen, out := make(map[string]bool), make([]string, 0, len(sources))
	for _, raw := range sources {
		if slug, ok := extractGitHubSlug(raw); ok && !seen[strings.ToLower(slug)] {
			seen[strings.ToLower(slug)], out = true, append(out, slug)
		}
	}
	sort.Strings(out)
	return out
}

func repoSources(repoRoot, remoteHint, projectRef string, additional []contracts.AdditionalRepoSpec) []string {
	out := []string{repoRoot, remoteHint, projectRef}
	if _, ok := extractGitHubSlug(repoRoot); ok {
		out = []string{repoRoot}
	}
	for _, ar := range additional {
		out = append(out, ar.RepoSlug)
	}
	return out
}

func statusSources(repos []contracts.RepoStatus, fallbacks ...string) []string {
	out := make([]string, 0, len(repos)+len(fallbacks))
	for _, r := range repos {
		out = append(out, r.RemoteURL)
	}
	return append(out, fallbacks...)
}

func (m *Manager) collectPreEnsureTargetRepos(ctx context.Context, projectRef, remoteHint, inlineJSON string, sanitizedFiles map[string]string) []string {
	sources := []string{remoteHint, projectRef}
	if len(collectGitHubSlugs(sources...)) == 0 && m.deps.ProjectMgr != nil && strings.TrimSpace(projectRef) != "" {
		if id, err := m.deps.ProjectMgr.ResolveIdentity(ctx, projectRef); err == nil && id != nil {
			sources = append(sources, id.CanonicalRoot)
		}
	}
	var disc *contracts.DiscoveredConfig
	if strings.TrimSpace(inlineJSON) != "" && m.deps.ConfigLoader != nil {
		disc, _ = m.deps.ConfigLoader.Discover(ctx, "", inlineJSON)
	} else if config.HasDevcontainerJSON(sanitizedFiles) {
		disc, _ = m.preflightLocalDevcontainer(ctx, "", sanitizedFiles)
	}
	if disc != nil {
		sources = append(sources, repoSources("", "", "", disc.AdditionalRepos)[3:]...)
	}
	return collectGitHubSlugs(sources...)
}
