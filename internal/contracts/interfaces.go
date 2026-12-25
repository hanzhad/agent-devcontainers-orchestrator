package contracts

import (
	"context"
	"io"
	"time"
)

// ConfigLoader discovers, normalizes, merges, and materializes devcontainer configurations.
type ConfigLoader interface {
	Discover(ctx context.Context, projectRoot string, inlineJSON string) (*DiscoveredConfig, error)
	GenerateSlotConfig(ctx context.Context, discovered *DiscoveredConfig, opts ComposeGenOptions) (*SanitizedComposePlan, error)
}

// ConfigValidator validates raw and merged configs before and after devcontainer read-configuration.
type ConfigValidator interface {
	ValidateStatic(ctx context.Context, discovered *DiscoveredConfig) (*ValidationReport, error)
	ValidatePostRead(ctx context.Context, merged *DevcontainerConfig, sourceLabel string) (*ValidationReport, error)
}

// ProjectManager manages project identity, sticky labels, init templates, project_create, and project_sync.
type ProjectManager interface {
	ResolveIdentity(ctx context.Context, projectPath string) (*ProjectIdentity, error)
	Init(ctx context.Context, req InitRequest) (*InitResponse, error)
	Create(ctx context.Context, req ProjectCreateRequest) (*ProjectCreateResponse, error)
	Sync(ctx context.Context, req ProjectSyncRequest) (*ProjectSyncResponse, error)
	SetRemote(ctx context.Context, req SetRemoteRequest) (*SetRemoteResponse, error)
}

// ProjectCloner is an optional extension interface for cloning and updating project mirrors.
type ProjectCloner interface {
	Clone(ctx context.Context, req ProjectCloneRequest) (*ProjectCloneResponse, error)
	EnsureRepo(ctx context.Context, projectRef string, remoteHint string) (*ProjectIdentity, error)
}

// RAMScheduler enforces the 3-layer RAM budget, Admission Queue, and cgroups v2 pool limits.
type RAMScheduler interface {
	EnsurePoolCgroup(ctx context.Context) error
	ValidateSlotPeak(peakBytes int64) error
	ValidateSlotCPU(cpus float64) error
	PoolCPULimit() float64
	AdmitExec(ctx context.Context, slotID string, peakBytes int64) (release func(), err error)
	ReserveDedicated(slotID string, peakBytes int64) error
	ReleaseDedicated(slotID string)
	ReconcileDedicated(active map[string]int64)
	DedicatedReservedBytes() int64
	DedicatedMaxRAMBytes() int64
	Snapshot(ctx context.Context) (RAMTelemetryV1, int, error)
}

// CachePruner discovers shared named cache volumes and prunes old entries and BuildKit state asynchronously.
type CachePruner interface {
	DiscoverCacheVolumes(ctx context.Context, configs []*DevcontainerConfig) ([]string, error)
	TriggerAsync(ctx context.Context)
	PruneNow(ctx context.Context) (CachePruneResponseV1, error)
	Telemetry(ctx context.Context) (CacheTelemetryV1, error)
}

// GatewayManager manages per-slot internal: true networks, egress proxy containers, and ephemeral port bindings.
type GatewayManager interface {
	StartGateway(ctx context.Context, slotID string, allowedDomains []string, forwardPorts []PortSpec) (containerID string, networkName string, mappings map[string]string, err error)
	UpdateAllowedHosts(ctx context.Context, slotID string, allowedDomains []string) error
	StopGateway(ctx context.Context, slotID string) error
	InspectPorts(ctx context.Context, slotID string, forwardPorts []PortSpec) (map[string]string, error)
}

// DevcontainerRunner executes @devcontainers/cli and Docker CLI commands in isolated process groups.
type DevcontainerRunner interface {
	ReadConfiguration(ctx context.Context, workspaceFolder string, configPath string) (*DevcontainerConfig, error)
	Build(ctx context.Context, workspaceFolder string, configPath string, noCache bool) error
	Up(ctx context.Context, slotID string, workspaceFolder string, configPath string) (primaryContainerID string, err error)
	Exec(ctx context.Context, slotID string, cwd string, command []string, env map[string]string) (exitCode int, stdout string, stderr string, err error)
	Down(ctx context.Context, slotID string, configPath string, removeVolumes bool) error
}

// VerifiedIdentity captures GitHub account metadata verified against live API endpoints.
type VerifiedIdentity struct {
	Login      string
	DatabaseID int64
	GitName    string
	GitEmail   string
}

// AuthProvider manages Auth v3 project profiles, GitHub API verification, and RAM-only slot credentials.
type AuthProvider interface {
	UnlockRAM(ctx context.Context, kind SecretKind, key string, secret string) error
	LockRAM(ctx context.Context, key string) error
	IsRAMUnlocked(kind SecretKind, key string) bool

	ValidateProfile(profile *ProjectProfile) error
	VerifyProfile(ctx context.Context, profile *ProjectProfile, creds *EphemeralCredentials, targetRepos []string, bypassCache bool) (*VerifiedIdentity, error)
	InitProfile(ctx context.Context, req ProfileInitRequest) (*ProfileInitResponse, error)

	BindSlotCredentials(ctx context.Context, slotID string, primaryRepo string, profile *ProjectProfile, creds *EphemeralCredentials) error
	ClearSlotCredentials(slotID string)
	ClearAllSlotCredentials()

	MintSlotGitToken(ctx context.Context, slotID string, targetRepo string, activeProfile *ProjectProfile) (string, time.Time, error)
	MintTokenForProfile(ctx context.Context, profile *ProjectProfile, creds *EphemeralCredentials, targetRepo string) (string, time.Time, error)
	ProvisionSlotSigningKey(ctx context.Context, slotID, containerID, remoteUser string) (string, error)
}

// GitOps manages slot repository clones, status inspection, delivery checks, and Squash & Merge detection.
type GitOps interface {
	SetupSlotRepos(ctx context.Context, slotID string, repoRoot string, additional []AdditionalRepoSpec, token string) ([]RepoStatus, error)
	InspectSlotRepos(ctx context.Context, slotID string, repos []RepoStatus, token string) ([]RepoStatus, error)
	ResetWarmSlot(ctx context.Context, slotID string, repos []RepoStatus) error
	VerifyDelivered(ctx context.Context, slotID string, repos []RepoStatus, token string) (allDelivered bool, updated []RepoStatus, err error)
}

// RescueManager handles Fast clean archiving, Slow clean verification, inspect/annotate/purge, and sanitized restore.
type RescueManager interface {
	ArchiveSlot(ctx context.Context, lease *LeaseRecord) (*RescueMetadata, error)
	RestoreArchive(ctx context.Context, archiveID string, slotID string, repoRoot string) (*RescueMetadata, error)
	List(ctx context.Context, projectKey string) ([]RescueMetadata, error)
	Inspect(ctx context.Context, archiveID string) (*RescueInspectResponse, error)
	Annotate(ctx context.Context, req RescueAnnotateRequest) (*RescueMetadata, error)
	Purge(ctx context.Context, req RescuePurgeRequest) error
	RunSlowClean(ctx context.Context) (cleaned int, err error)
}

// LeaseManager coordinates slot acquisition, release, parking, resuming, quotas, and Caller Lifeline cleanup.
type LeaseManager interface {
	ReconcileStartup(ctx context.Context) error
	Acquire(ctx context.Context, req AcquireRequest) (*AcquireResponse, error)
	Release(ctx context.Context, req ReleaseRequest) (*ReleaseResponse, error)
	Park(ctx context.Context, req ParkRequest) (*ParkResponse, error)
	Resume(ctx context.Context, req ResumeRequest) (*ResumeResponse, error)
	Renew(ctx context.Context, req RenewRequest) (*RenewResponse, error)
	Exec(ctx context.Context, req ExecRequest) (*ExecResponse, error)
	LeaseCheck(ctx context.Context, req LeaseCheckRequest) (*LeaseCheckResponse, error)
}

// SlotFS executes O_NOFOLLOW helper-container file operations and safe git diffs on slots and @main.
type SlotFS interface {
	Execute(ctx context.Context, req SlotFSRequest) (*SlotFSResponse, error)
}

// OperatorService exposes versioned v1 pool telemetry and administrative control actions.
type OperatorService interface {
	PoolStatus(ctx context.Context, projectFilter string) (*PoolStatusV1, error)
	Logs(ctx context.Context, req OperatorLogsRequest) (*LogsResponseV1, error)
	SetPaused(ctx context.Context, paused bool) (*PoolStatusV1, error)
	GetQuotas(ctx context.Context) (*QuotaResponseV1, error)
	SetQuota(ctx context.Context, holderPrefix string, maxSlots *int) (*QuotaResponseV1, error)
	PruneCaches(ctx context.Context, wait bool) (*CachePruneResponseV1, error)
}

// EngineClient is the client-side IPC contract used by devcontainer-orchestrator CLI and agent-devcontainers-orchestrator-mcp over Unix socket.
type EngineClient interface {
	Call(ctx context.Context, method string, req any, resp any) error
	CallStream(ctx context.Context, method string, req any, stdout io.Writer, stderr io.Writer) error
}
