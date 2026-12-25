package contracts

import (
	"encoding/json"
	"time"
)

// IPC method identifiers served over /run/devcontainer-orchestrator/orchestrator.sock.
const (
	MethodAcquire            = "acquire"
	MethodRelease            = "release"
	MethodPark               = "park"
	MethodResume             = "resume"
	MethodRenew              = "renew"
	MethodExec               = "exec"
	MethodFS                 = "fs"
	MethodLeaseCheck         = "lease_check"
	MethodStatus             = "status"
	MethodDoctor             = "doctor"
	MethodInit               = "init"
	MethodProjectCreate      = "project_create"
	MethodProjectClone       = "project_clone"
	MethodProjectSync        = "project_sync"
	MethodSetRemote          = "set_remote"
	MethodAuthUnlock         = "auth_unlock"
	MethodProfileInit        = "profile_init"
	MethodRescueList         = "rescue_list"
	MethodRescueInspect      = "rescue_inspect"
	MethodRescueAnnotate     = "rescue_annotate"
	MethodRescuePurge        = "rescue_purge"
	MethodOperatorPool       = "operator_pool"
	MethodOperatorLogs       = "operator_logs"
	MethodOperatorPause      = "operator_pause"
	MethodOperatorQuotaSet   = "operator_quota_set"
	MethodOperatorQuotaGet   = "operator_quota_get"
	MethodOperatorCachePrune = "operator_cache_prune"
	MethodOperatorQuiesce    = "operator_quiesce"
)

// IPCRequest is the wire envelope sent by devcontainer-orchestrator CLI and agent-devcontainers-orchestrator-mcp to the daemon.
type IPCRequest struct {
	Method    string          `json:"method"`
	RequestID string          `json:"request_id,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// IPCResponse is the wire envelope returned by the daemon over the Unix socket.
type IPCResponse struct {
	OK        bool            `json:"ok"`
	RequestID string          `json:"request_id,omitempty"`
	Error     *EngineError    `json:"error,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// ConfigSourceMode controls how acquire chooses between local and remote .devcontainer configurations.
type ConfigSourceMode string

const (
	ConfigSourceAuto   ConfigSourceMode = "auto"
	ConfigSourceLocal  ConfigSourceMode = "local"
	ConfigSourceRemote ConfigSourceMode = "remote"
)

// AcquireRequest requests leasing or creating an isolated slot.
type AcquireRequest struct {
	Project           string                `json:"project,omitempty"`
	Holder            string                `json:"holder"`
	SessionID         string                `json:"session_id,omitempty"`
	RootSessionID     string                `json:"root_session_id,omitempty"`
	SlotID            string                `json:"slot_id,omitempty"`
	BaseRef           string                `json:"base_ref,omitempty"`
	Ephemeral         bool                  `json:"ephemeral,omitempty"`
	SlotClass         SlotClass             `json:"slot_class,omitempty"`
	TTLSec            *int64                `json:"ttl_sec,omitempty"`
	Wait              bool                  `json:"wait,omitempty"`
	TimeoutSec        int64                 `json:"timeout_sec,omitempty"`
	FreshDB           bool                  `json:"fresh_db,omitempty"`
	Refresh           bool                  `json:"refresh,omitempty"`
	AllowHosts        []string              `json:"allow_hosts,omitempty"`
	InlineJSON        string                `json:"inline_json,omitempty"`
	DevcontainerFiles map[string]string     `json:"devcontainer_files,omitempty"`
	ConfigSource      ConfigSourceMode      `json:"config_source,omitempty"`
	ProjectRemoteHint string                `json:"project_remote_hint,omitempty"`
	Profile           *ProjectProfile       `json:"profile,omitempty"`
	Credentials       *EphemeralCredentials `json:"credentials,omitempty"`
}

// AcquireResponse returns the active slot lease details.
// LeaseToken is kept internal to the daemon and omitted from client responses.
type AcquireResponse struct {
	SlotID             string            `json:"slot_id"`
	LeaseToken         string            `json:"lease_token,omitempty"`
	ProjectKey         string            `json:"project_key"`
	ProjectLabel       string            `json:"project_label"`
	Holder             string            `json:"holder"`
	State              SlotState         `json:"state"`
	Ephemeral          bool              `json:"ephemeral"`
	SlotClass          SlotClass         `json:"slot_class,omitempty"`
	ExpiresAt          *time.Time        `json:"expires_at,omitempty"`
	Reused             bool              `json:"reused"`
	DevcontainerSource string            `json:"devcontainer_source"`
	DevcontainerSHA256 string            `json:"devcontainer_sha256"`
	DiffersFromRemote  *bool             `json:"differs_from_remote,omitempty"`
	ForwardPorts       map[string]string `json:"forward_ports,omitempty"`
	AllowedHosts       []string          `json:"allowed_hosts,omitempty"`
	Repos              []RepoStatus      `json:"repos,omitempty"`
	WorkspacePaths     map[string]string `json:"workspace_paths,omitempty"`
}

// ReleaseRequest requests returning or discarding a slot lease.
type ReleaseRequest struct {
	SlotID        string `json:"slot_id"`
	Holder        string `json:"holder,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
	RootSessionID string `json:"root_session_id,omitempty"`
	Takeover      bool   `json:"takeover,omitempty"`
	Discard       bool   `json:"discard,omitempty"`
	Operator      bool   `json:"operator,omitempty"`
}

// ReleaseResponse reports slot release completion.
type ReleaseResponse struct {
	SlotID   string    `json:"slot_id"`
	State    SlotState `json:"state"`
	Released bool      `json:"released"`
	Archived bool      `json:"archived,omitempty"`
}

// ParkRequest requests suspending an active slot while preserving its lease.
type ParkRequest struct {
	SlotID        string `json:"slot_id"`
	Holder        string `json:"holder,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
	RootSessionID string `json:"root_session_id,omitempty"`
	Takeover      bool   `json:"takeover,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Operator      bool   `json:"operator,omitempty"`
}

// ParkResponse reports slot parking completion.
type ParkResponse struct {
	SlotID string    `json:"slot_id"`
	State  SlotState `json:"state"`
}

// ResumeRequest requests resuming an existing slot, rescue archive, or remote branch.
type ResumeRequest struct {
	Target        string                `json:"target,omitempty"`
	SlotID        string                `json:"slot_id,omitempty"`
	Project       string                `json:"project,omitempty"`
	Holder        string                `json:"holder,omitempty"`
	SessionID     string                `json:"session_id,omitempty"`
	RootSessionID string                `json:"root_session_id,omitempty"`
	Takeover      bool                  `json:"takeover,omitempty"`
	AllowHosts    []string              `json:"allow_hosts,omitempty"`
	TTLSec        *int64                `json:"ttl_sec,omitempty"`
	Operator      bool                  `json:"operator,omitempty"`
	Profile       *ProjectProfile       `json:"profile,omitempty"`
	Credentials   *EphemeralCredentials `json:"credentials,omitempty"`
}

// ResumeResponse returns the resumed slot lease details.
type ResumeResponse struct {
	AcquireResponse
	RestoredFrom string `json:"restored_from,omitempty"`
}

// RenewRequest requests extending the TTL of an active dedicated slot.
type RenewRequest struct {
	SlotID        string `json:"slot_id"`
	Holder        string `json:"holder,omitempty"`
	SessionID     string `json:"session_id,omitempty"`
	RootSessionID string `json:"root_session_id,omitempty"`
	Takeover      bool   `json:"takeover,omitempty"`
	TTLSec        *int64 `json:"ttl_sec,omitempty"`
	Operator      bool   `json:"operator,omitempty"`
}

// RenewResponse reports the updated TTL expiration of an active dedicated slot.
type RenewResponse struct {
	SlotID    string     `json:"slot_id"`
	State     SlotState  `json:"state"`
	SlotClass SlotClass  `json:"slot_class"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// ExecRequest requests running a command inside an active slot via the Admission Queue.
type ExecRequest struct {
	SlotID        string            `json:"slot_id"`
	SessionID     string            `json:"session_id,omitempty"`
	RootSessionID string            `json:"root_session_id,omitempty"`
	Holder        string            `json:"holder,omitempty"`
	LeaseToken    string            `json:"lease_token,omitempty"`
	Cwd           string            `json:"cwd,omitempty"`
	Command       []string          `json:"command"`
	Env           map[string]string `json:"env,omitempty"`
	TimeoutSec    int64             `json:"timeout_sec,omitempty"`
	Operator      bool              `json:"operator,omitempty"`
}

// ExecResponse captures command exit status and output from slot execution.
type ExecResponse struct {
	SlotID               string `json:"slot_id"`
	ExitCode             int    `json:"exit_code"`
	Stdout               string `json:"stdout"`
	Stderr               string `json:"stderr"`
	DurationMs           int64  `json:"duration_ms"`
	OOMKilled            bool   `json:"oom_killed,omitempty"`
	RAMObservedPeakBytes int64  `json:"ram_observed_peak_bytes,omitempty"`
	RAMLimitBytes        int64  `json:"ram_limit_bytes,omitempty"`
	RAMHint              string `json:"ram_hint,omitempty"`
}

// FSOperation names a helper-container slotfs operation.
type FSOperation string

const (
	FSOpRead    FSOperation = "read"
	FSOpGrep    FSOperation = "grep"
	FSOpGlob    FSOperation = "glob"
	FSOpDiff    FSOperation = "diff"
	FSOpLog     FSOperation = "log"
	FSOpCompare FSOperation = "compare"
	FSOpWrite   FSOperation = "write"
	FSOpEdit    FSOperation = "edit"
	FSOpPut     FSOperation = "put"
	FSOpGet     FSOperation = "get"
)

// SlotFSEdit describes a single find-and-replace edit applied atomically by slotfs edit.
type SlotFSEdit struct {
	Target      string `json:"target"`
	Replacement string `json:"replacement"`
}

// SlotFSRequest carries parameters for any slotfs operation on a slot or @main.
type SlotFSRequest struct {
	Op             FSOperation           `json:"op"`
	SlotID         string                `json:"slot_id"`
	Project        string                `json:"project,omitempty"`
	SessionID      string                `json:"session_id,omitempty"`
	RootSessionID  string                `json:"root_session_id,omitempty"`
	Operator       bool                  `json:"operator,omitempty"`
	Path           string                `json:"path,omitempty"`
	Subdir         string                `json:"subdir,omitempty"`
	Pattern        string                `json:"pattern,omitempty"`
	StartLine      int                   `json:"start_line,omitempty"`
	EndLine        int                   `json:"end_line,omitempty"`
	Content        string                `json:"content,omitempty"`
	EditTarget     string                `json:"target,omitempty"`
	Replacement    string                `json:"replacement,omitempty"`
	Edits          []SlotFSEdit          `json:"edits,omitempty"`
	ExpectedSHA256 string                `json:"expected_sha256,omitempty"`
	DataBase64     string                `json:"data_base64,omitempty"`
	MaxBytes       int64                 `json:"max_bytes,omitempty"`
	Ref            string                `json:"ref,omitempty"`
	BaseRef        string                `json:"base_ref,omitempty"`
	BaseOID        string                `json:"base_oid,omitempty"`
	HeadOID        string                `json:"head_oid,omitempty"`
	Profile        *ProjectProfile       `json:"profile,omitempty"`
	Credentials    *EphemeralCredentials `json:"credentials,omitempty"`
}

// CommitInfo describes a single commit returned by slotfs log.
type CommitInfo struct {
	SHA     string   `json:"sha"`
	Message string   `json:"message"`
	Parents []string `json:"parents,omitempty"`
}

// SlotFSResponse returns structured output from a slotfs operation.
type SlotFSResponse struct {
	Target     string       `json:"target"`
	Path       string       `json:"path,omitempty"`
	Content    string       `json:"content,omitempty"`
	DataBase64 string       `json:"data_base64,omitempty"`
	SHA256     string       `json:"sha256,omitempty"`
	Matches    []string     `json:"matches,omitempty"`
	Diff       string       `json:"diff,omitempty"`
	Commits    []CommitInfo `json:"commits,omitempty"`
	SizeBytes  int64        `json:"size_bytes,omitempty"`
	Truncated  bool         `json:"truncated,omitempty"`
}

// LeaseCheckRequest verifies that a session still holds an active lease on a slot.
type LeaseCheckRequest struct {
	SlotID      string `json:"slot_id"`
	Project     string `json:"project,omitempty"`
	SessionID   string `json:"session_id,omitempty"`
	TokenSHA256 string `json:"token_sha256,omitempty"`
}

// LeaseCheckResponse reports whether the queried slot lease is valid and active.
type LeaseCheckResponse struct {
	Valid             bool      `json:"valid"`
	SlotID            string    `json:"slot_id"`
	State             SlotState `json:"state,omitempty"`
	Holder            string    `json:"holder,omitempty"`
	SessionSHA256     string    `json:"session_sha256,omitempty"`
	RootSessionSHA256 string    `json:"root_session_sha256,omitempty"`
	Reason            string    `json:"reason,omitempty"`
}

// StatusRequest queries pool, project, or single-slot status.
type StatusRequest struct {
	Project string          `json:"project,omitempty"`
	SlotID  string          `json:"slot_id,omitempty"`
	Profile *ProjectProfile `json:"profile,omitempty"`
}

// DoctorRequest invokes engine and project health diagnostics.
type DoctorRequest struct {
	Project          string                `json:"project,omitempty"`
	Live             bool                  `json:"live,omitempty"`
	Profile          *ProjectProfile       `json:"profile,omitempty"`
	Credentials      *EphemeralCredentials `json:"credentials,omitempty"`
	ProfileLoadError *EngineError          `json:"profile_load_error,omitempty"`
}

// DoctorCheck describes one diagnostic check result.
type DoctorCheck struct {
	Name    string    `json:"name"`
	Status  string    `json:"status"`
	Code    ErrorCode `json:"code,omitempty"`
	Message string    `json:"message"`
	Hint    string    `json:"hint,omitempty"`
}

// DoctorResponse aggregates diagnostic check results.
type DoctorResponse struct {
	OK     bool          `json:"ok"`
	Checks []DoctorCheck `json:"checks"`
}

// InitRequest initializes .devcontainer/agent-devcontainer/ in an existing repository.
type InitRequest struct {
	Project     string                `json:"project"`
	Force       bool                  `json:"force,omitempty"`
	Profile     *ProjectProfile       `json:"profile,omitempty"`
	Credentials *EphemeralCredentials `json:"credentials,omitempty"`
}

// InitResponse returns paths generated by init.
type InitResponse struct {
	ProjectKey   string   `json:"project_key"`
	ProjectLabel string   `json:"project_label"`
	RepoRoot     string   `json:"repo_root"`
	CreatedFiles []string `json:"created_files"`
	SkippedFiles []string `json:"skipped_files,omitempty"`
}

// ProjectCreateRequest creates a fresh local git repository in PROJECTS_ROOT and initializes it.
type ProjectCreateRequest struct {
	Name   string `json:"name"`
	Holder string `json:"holder,omitempty"`
}

// ProjectCreateResponse describes the created project repository.
type ProjectCreateResponse struct {
	ProjectKey   string `json:"project_key"`
	ProjectLabel string `json:"project_label"`
	RepoRoot     string `json:"repo_root"`
	Branch       string `json:"branch"`
}

// ProjectCloneRequest requests cloning or updating a repository mirror inside PROJECTS_ROOT.
type ProjectCloneRequest struct {
	Repo        string                `json:"repo"`
	Profile     *ProjectProfile       `json:"profile,omitempty"`
	Credentials *EphemeralCredentials `json:"credentials,omitempty"`
}

// ProjectCloneResponse describes the cloned or updated repository mirror.
type ProjectCloneResponse struct {
	ProjectKey   string `json:"project_key"`
	ProjectLabel string `json:"project_label"`
	RepoRoot     string `json:"repo_root"`
	RemoteURL    string `json:"remote_url"`
	Branch       string `json:"branch"`
	Cloned       bool   `json:"cloned"`
}

// ProjectSyncRequest imports an in-memory file map or tar.gz base64 archive into PROJECTS_ROOT.
type ProjectSyncRequest struct {
	Name          string            `json:"name"`
	Files         map[string]string `json:"files,omitempty"`
	ArchiveBase64 string            `json:"archive_base64,omitempty"`
	RemoteURL     string            `json:"remote_url,omitempty"`
}

// ProjectSyncResponse describes the synced project repository and stripped secret files.
type ProjectSyncResponse struct {
	ProjectKey    string   `json:"project_key"`
	ProjectLabel  string   `json:"project_label"`
	RepoRoot      string   `json:"repo_root"`
	WrittenFiles  []string `json:"written_files"`
	StrippedFiles []string `json:"stripped_files,omitempty"`
	InitialCommit bool     `json:"initial_commit"`
}

// SetRemoteRequest binds or updates the origin remote URL on a project repository.
type SetRemoteRequest struct {
	Project   string `json:"project"`
	RemoteURL string `json:"remote_url"`
}

// SetRemoteResponse confirms the updated origin remote.
type SetRemoteResponse struct {
	ProjectKey string `json:"project_key"`
	RepoRoot   string `json:"repo_root"`
	RemoteURL  string `json:"remote_url"`
}

// AuthUnlockRequest stores a RAM credential secret (forge or signing) in the daemon.
type AuthUnlockRequest struct {
	Key     string     `json:"key,omitempty"`
	Project string     `json:"project,omitempty"`
	Kind    SecretKind `json:"kind,omitempty"`
	Token   string     `json:"token"`
}

// AuthUnlockResponse confirms RAM credential unlocking for a key or project.
type AuthUnlockResponse struct {
	Key          string     `json:"key"`
	Kind         SecretKind `json:"kind"`
	ProjectKey   string     `json:"project_key,omitempty"`
	ProjectLabel string     `json:"project_label,omitempty"`
	UnlockedAt   time.Time  `json:"unlocked_at"`
}

// ProfileInitRequest requests live GitHub identity verification to generate client profile.json.
type ProfileInitRequest struct {
	Project       string                `json:"project,omitempty"`
	Auth          AuthMode              `json:"auth"`
	AppID         string                `json:"app_id,omitempty"`
	SecretSource  SecretSource          `json:"secret_source"`
	SecretKey     string                `json:"secret_key,omitempty"`
	SecretFile    string                `json:"secret_file,omitempty"`
	SigningSource SigningSource         `json:"signing_source,omitempty"`
	SigningKey    string                `json:"signing_key,omitempty"`
	SigningFile   string                `json:"signing_file,omitempty"`
	GitUserName   string                `json:"git_user_name,omitempty"`
	GitUserEmail  string                `json:"git_user_email,omitempty"`
	Credentials   *EphemeralCredentials `json:"credentials,omitempty"`
	TargetRepos   []string              `json:"target_repos,omitempty"`
}

// ProfileInitResponse returns the verified ProjectProfile and client write metadata.
type ProfileInitResponse struct {
	Profile            ProjectProfile `json:"profile"`
	ProfilePath        string         `json:"profile_path,omitempty"`
	GitignorePath      string         `json:"gitignore_path,omitempty"`
	GitignoreUpdated   bool           `json:"gitignore_updated"`
	VerifiedLogin      string         `json:"verified_login"`
	VerifiedDatabaseID int64          `json:"verified_database_id"`
}

// RescueListRequest lists rescue archives, optionally filtered by project.
type RescueListRequest struct {
	Project string `json:"project,omitempty"`
}

// RescueInspectRequest fetches metadata, file list, and patch diff for an archive.
type RescueInspectRequest struct {
	ArchiveID string `json:"archive_id"`
}

// RescueInspectResponse returns rescue archive metadata and patch contents for external inspection.
type RescueInspectResponse struct {
	Metadata RescueMetadata `json:"metadata"`
	Patch    string         `json:"patch,omitempty"`
	NewFiles []string       `json:"new_files,omitempty"`
}

// RescueAnnotateRequest attaches an external annotation to a rescue archive.
type RescueAnnotateRequest struct {
	ArchiveID string `json:"archive_id"`
	Author    string `json:"author,omitempty"`
	Note      string `json:"note"`
}

// RescuePurgeRequest deletes a rescue archive after review or delivery verification.
type RescuePurgeRequest struct {
	ArchiveID string `json:"archive_id"`
	Force     bool   `json:"force,omitempty"`
}

// OperatorLogsRequest fetches container logs for a slot.
type OperatorLogsRequest struct {
	SlotID  string `json:"slot_id"`
	Service string `json:"service,omitempty"`
	Tail    int    `json:"tail,omitempty"`
}

// OperatorPauseRequest toggles the global server pause flag.
type OperatorPauseRequest struct {
	Paused bool `json:"paused"`
}

// OperatorQuotaRequest sets or reads holder hierarchy quotas.
type OperatorQuotaRequest struct {
	HolderPrefix string `json:"holder_prefix,omitempty"`
	MaxSlots     *int   `json:"max_slots,omitempty"`
}

// OperatorCachePruneRequest triggers an immediate asynchronous or synchronous cache prune pass.
type OperatorCachePruneRequest struct {
	Wait bool `json:"wait,omitempty"`
}

// OperatorQuiesceRequest toggles the daemon's in-memory quiesce gate.
type OperatorQuiesceRequest struct {
	Enabled    bool   `json:"enabled"`
	Mode       string `json:"mode,omitempty"`
	Wait       bool   `json:"wait,omitempty"`
	TimeoutSec int64  `json:"timeout_sec,omitempty"`
	TTLSec     int64  `json:"ttl_sec,omitempty"`
}
