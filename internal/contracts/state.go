package contracts

import "time"

// SlotState enumerates the persisted lifecycle states of an isolated slot.
type SlotState string

const (
	SlotStateCreating  SlotState = "creating"
	SlotStateActive    SlotState = "active"
	SlotStateParked    SlotState = "parked"
	SlotStateReleasing SlotState = "releasing"
	SlotStateEvicting  SlotState = "evicting"
	SlotStateFailed    SlotState = "failed"
	SlotStateRemoved   SlotState = "removed"
)

// ValidSlotState reports whether s is a defined SlotState value.
func ValidSlotState(s SlotState) bool {
	switch s {
	case SlotStateCreating,
		SlotStateActive,
		SlotStateParked,
		SlotStateReleasing,
		SlotStateEvicting,
		SlotStateFailed,
		SlotStateRemoved:
		return true
	default:
		return false
	}
}

// CanTransition reports whether a slot may transition atomically from from to to.
func CanTransition(from, to SlotState) bool {
	switch from {
	case SlotStateCreating:
		return to == SlotStateActive || to == SlotStateFailed
	case SlotStateActive:
		return to == SlotStateParked || to == SlotStateReleasing || to == SlotStateEvicting
	case SlotStateParked:
		return to == SlotStateActive || to == SlotStateReleasing || to == SlotStateEvicting
	case SlotStateReleasing:
		return to == SlotStateRemoved
	case SlotStateEvicting:
		return to == SlotStateRemoved
	case SlotStateFailed:
		return to == SlotStateRemoved
	default:
		return false
	}
}

// IsLive reports whether the slot currently reserves or owns container resources.
func (s SlotState) IsLive() bool {
	return s == SlotStateCreating || s == SlotStateActive || s == SlotStateParked
}

// AllowsExecAndWrite reports whether slot_exec and slotfs mutations are permitted.
func (s SlotState) AllowsExecAndWrite() bool {
	return s == SlotStateActive
}

// RepoMode controls write permissions for a repository inside a slot.
type RepoMode string

const (
	RepoModeRW RepoMode = "rw"
	RepoModeRO RepoMode = "ro"
)

// AuthMode identifies how a project authenticates to its Git forge.
type AuthMode string

const (
	AuthModeToken AuthMode = "token"
	AuthModeApp   AuthMode = "app"
)

// SecretSource identifies where a project's forge secret is stored.
type SecretSource string

const (
	SecretSourceRAM  SecretSource = "ram"
	SecretSourceFile SecretSource = "file"
)

// SigningSource identifies where a project's SSH commit signing key is sourced from.
type SigningSource string

const (
	SigningSourceRAM  SigningSource = "ram"
	SigningSourceFile SigningSource = "file"
	SigningSourceAuto SigningSource = "auto"
)

// SecretKind identifies the category of a RAM-stored secret.
type SecretKind string

const (
	SecretKindForge   SecretKind = "forge"
	SecretKindSigning SecretKind = "signing"
)

// ProjectAuthConfig describes resolved per-project Git identity, forge auth, and commit signing settings.
type ProjectAuthConfig struct {
	GitUserName   string        `json:"git_user_name"`
	GitUserEmail  string        `json:"git_user_email"`
	AuthMode      AuthMode      `json:"auth_mode"`
	SecretSource  SecretSource  `json:"secret_source"`
	SecretKey     string        `json:"secret_key,omitempty"`
	SigningSource SigningSource `json:"signing_source"`
	SigningKey    string        `json:"signing_key,omitempty"`
}

// IdentityProfile defines pattern-matched Git identity, forge auth, and signing defaults in STATE_DIR/profiles.json.
type IdentityProfile struct {
	Pattern                string        `json:"pattern"`
	GitUserName            string        `json:"git_user_name,omitempty"`
	GitUserEmail           string        `json:"git_user_email,omitempty"`
	ForgeAuth              AuthMode      `json:"forge_auth,omitempty"`
	ForgeSecretSource      SecretSource  `json:"forge_secret_source,omitempty"`
	ForgeSecretKey         string        `json:"forge_secret_key,omitempty"`
	ForgeAppID             string        `json:"forge_app_id,omitempty"`
	ForgeAppInstallationID string        `json:"forge_app_installation_id,omitempty"`
	ForgeAppKeyFile        string        `json:"forge_app_key_file,omitempty"`
	ForgeAppRepos          string        `json:"forge_app_repos,omitempty"`
	GitSigningSource       SigningSource `json:"git_signing_source,omitempty"`
	GitSigningKey          string        `json:"git_signing_key,omitempty"`
	GitSigningKeyFile      string        `json:"git_signing_key_file,omitempty"`
}

// IdentityProfilesFile represents the versioned identity profile store in STATE_DIR/profiles.json.
type IdentityProfilesFile struct {
	Version  int               `json:"version"`
	Profiles []IdentityProfile `json:"profiles"`
}

// ProjectIdentity uniquely identifies a repository root and its collision-free sticky label.
type ProjectIdentity struct {
	ProjectKey    string `json:"project_key"`
	ProjectLabel  string `json:"project_label"`
	CanonicalRoot string `json:"canonical_root"`
	BaseName      string `json:"base_name"`
}

// PortMapping records an ephemeral localhost port published for a slot service port.
type PortMapping struct {
	ContainerPort int    `json:"container_port"`
	HostAddr      string `json:"host_addr"`
	HostPort      int    `json:"host_port"`
	Service       string `json:"service,omitempty"`
}

// RepoStatus summarizes Git cleanliness and delivery status for a repository in a slot.
type RepoStatus struct {
	Name      string   `json:"name"`
	Path      string   `json:"path"`
	Mode      RepoMode `json:"mode"`
	Branch    string   `json:"branch"`
	HeadSHA   string   `json:"head_sha,omitempty"`
	Dirty     bool     `json:"dirty"`
	Untracked int      `json:"untracked"`
	Ahead     int      `json:"ahead"`
	Behind    int      `json:"behind"`
	Delivered bool     `json:"delivered"`
	HasRemote bool     `json:"has_remote"`
	RemoteURL string   `json:"remote_url,omitempty"`
}

// LeaseRecord represents persisted state for a single slot in STATE_DIR/leases/<slot_id>.json.
type LeaseRecord struct {
	SlotID             string            `json:"slot_id"`
	ProjectKey         string            `json:"project_key"`
	ProjectLabel       string            `json:"project_label"`
	RepoRoot           string            `json:"repo_root,omitempty"`
	MainRepoName       string            `json:"main_repo_name"`
	State              SlotState         `json:"state"`
	Holder             string            `json:"holder,omitempty"`
	SessionSHA256      string            `json:"session_sha256,omitempty"`
	RootSessionSHA256  string            `json:"root_session_sha256,omitempty"`
	LeaseTokenSHA256   string            `json:"lease_token_sha256,omitempty"`
	Ephemeral          bool              `json:"ephemeral"`
	IdleLimitSec       int64             `json:"idle_limit_sec"`
	CreatedAt          time.Time         `json:"created_at"`
	LastActivityAt     time.Time         `json:"last_activity_at"`
	InlineConfig       bool              `json:"inline_config,omitempty"`
	InlineConfigJSON   string            `json:"inline_config_json,omitempty"`
	DevcontainerSource string            `json:"devcontainer_source,omitempty"`
	DevcontainerSHA256 string            `json:"devcontainer_sha256,omitempty"`
	DiffersFromRemote  *bool             `json:"differs_from_remote,omitempty"`
	AllowedHosts       []string          `json:"allowed_hosts,omitempty"`
	DataVolumes        []string          `json:"data_volumes,omitempty"`
	WorkspaceVolume    string            `json:"workspace_volume"`
	NetworkName        string            `json:"network_name"`
	GatewayContainerID string            `json:"gateway_container_id,omitempty"`
	PrimaryContainerID string            `json:"primary_container_id,omitempty"`
	RemoteUser         string            `json:"remote_user,omitempty"`
	CgroupPath         string            `json:"cgroup_path,omitempty"`
	RAMPeakBytes       int64             `json:"ram_peak_bytes"`
	RAMLimitBytes      int64             `json:"ram_limit_bytes"`
	ForwardPorts       map[string]string `json:"forward_ports,omitempty"`
	Repos              []RepoStatus      `json:"repos,omitempty"`
	Reason             string            `json:"reason,omitempty"`
}

// RescueAnnotation captures an operator or external LLM annotation attached to a rescue bundle.
type RescueAnnotation struct {
	Author    string    `json:"author,omitempty"`
	Note      string    `json:"note"`
	CreatedAt time.Time `json:"created_at"`
}

// RescueMetadata describes an archived dirty workspace produced by Fast clean.
type RescueMetadata struct {
	ArchiveID          string             `json:"archive_id"`
	SlotID             string             `json:"slot_id"`
	ProjectKey         string             `json:"project_key"`
	ProjectLabel       string             `json:"project_label"`
	RepoRoot           string             `json:"repo_root,omitempty"`
	MainRepoName       string             `json:"main_repo_name"`
	Holder             string             `json:"holder,omitempty"`
	Branch             string             `json:"branch,omitempty"`
	CreatedAt          time.Time          `json:"created_at"`
	Repos              []RepoStatus       `json:"repos,omitempty"`
	Files              []string           `json:"files,omitempty"`
	Annotations        []RescueAnnotation `json:"annotations,omitempty"`
	VerifiedDelivered  bool               `json:"verified_delivered"`
	LastVerifiedAt     *time.Time         `json:"last_verified_at,omitempty"`
	BundleSHA256       string             `json:"bundle_sha256,omitempty"`
	ArchiveDir         string             `json:"archive_dir,omitempty"`
}