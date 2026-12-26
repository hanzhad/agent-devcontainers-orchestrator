package contracts

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"time"
)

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
		return to == SlotStateRemoved || to == SlotStateParked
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

// SlotClass identifies the lifecycle and capacity class of a slot.
type SlotClass string

const (
	SlotClassStandard  SlotClass = "standard"
	SlotClassEphemeral SlotClass = "ephemeral"
	SlotClassDedicated SlotClass = "dedicated"
)

// ValidSlotClass reports whether c is a recognized SlotClass value.
func ValidSlotClass(c SlotClass) bool {
	switch c {
	case SlotClassStandard, SlotClassEphemeral, SlotClassDedicated:
		return true
	default:
		return false
	}
}

// ResolveAcquireSlotClass resolves the canonical SlotClass for an acquire request.
func ResolveAcquireSlotClass(raw SlotClass, ephemeral, hasProject bool) (SlotClass, error) {
	c := SlotClass(strings.TrimSpace(string(raw)))
	switch c {
	case "":
		if ephemeral || !hasProject {
			return SlotClassEphemeral, nil
		}
		return SlotClassStandard, nil
	case SlotClassDedicated, SlotClassStandard:
		if ephemeral {
			return "", NewError(ErrInvalidArgument, fmt.Sprintf("slot_class %q cannot be combined with ephemeral=true", c))
		}
		return c, nil
	case SlotClassEphemeral:
		return SlotClassEphemeral, nil
	default:
		return "", NewError(ErrInvalidArgument, fmt.Sprintf("invalid slot_class %q: must be standard, ephemeral, or dedicated", raw))
	}
}

// ValidateDedicatedTTL validates an optional dedicated slot TTL against daemon defaults and caps.
func ValidateDedicatedTTL(ttlSec *int64, defaultTTLSec, maxTTLSec int64) (effectiveTTLSec int64, disableAutoPark bool, err error) {
	if defaultTTLSec < 0 || maxTTLSec < 0 {
		return 0, false, NewError(ErrInvalidArgument, "dedicated TTL configuration must be non-negative")
	}
	if maxTTLSec > 0 && defaultTTLSec == 0 {
		return 0, false, NewError(ErrInvalidArgument, "DEDICATED_DEFAULT_TTL_SEC cannot be 0 when DEDICATED_MAX_TTL_SEC > 0")
	}
	if ttlSec == nil {
		if defaultTTLSec == 0 {
			return 0, true, nil
		}
		if maxTTLSec > 0 && defaultTTLSec > maxTTLSec {
			return 0, false, NewError(ErrInvalidArgument, fmt.Sprintf("default TTL %d exceeds max TTL %d", defaultTTLSec, maxTTLSec))
		}
		return defaultTTLSec, false, nil
	}
	v := *ttlSec
	if v < 0 {
		return 0, false, NewError(ErrInvalidArgument, "ttl_sec must be non-negative")
	}
	if v == 0 {
		if maxTTLSec > 0 {
			return 0, false, NewError(ErrInvalidArgument, "ttl_sec=0 is not allowed when DEDICATED_MAX_TTL_SEC > 0")
		}
		return 0, true, nil
	}
	if maxTTLSec > 0 && v > maxTTLSec {
		return 0, false, NewError(ErrInvalidArgument, fmt.Sprintf("ttl_sec %d exceeds max TTL %d", v, maxTTLSec))
	}
	return v, false, nil
}

// IsDedicatedActiveState reports whether a dedicated slot in state s counts toward DEDICATED_MAX_ACTIVE.
func IsDedicatedActiveState(s SlotState) bool {
	return s == SlotStateCreating || s == SlotStateActive || s == SlotStateReleasing
}

// IsDedicatedTotalState reports whether a dedicated slot in state s counts toward DEDICATED_MAX_TOTAL.
func IsDedicatedTotalState(s SlotState) bool {
	return s == SlotStateCreating || s == SlotStateActive || s == SlotStateParked || s == SlotStateReleasing
}

// CanTransitionForClass checks state transitions with class-specific invariants.
// Dedicated slots never transition into evicting.
func CanTransitionForClass(class SlotClass, from, to SlotState) bool {
	if (class == SlotClassDedicated || (class != "" && !ValidSlotClass(class))) && to == SlotStateEvicting {
		return false
	}
	return CanTransition(from, to)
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
)

// SecretKind identifies the category of a RAM-stored secret.
type SecretKind string

const (
	SecretKindForge   SecretKind = "forge"
	SecretKindSigning SecretKind = "signing"
)

// ProfileJSONVersion is the schema version required in .devcontainer/agent-devcontainer/profile.json.
const ProfileJSONVersion = 1

var (
	profileKeyNameRe      = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	profileAppIDRe        = regexp.MustCompile(`^[1-9][0-9]*$`)
	profileInlineSecretRe = regexp.MustCompile(`(?:(?i:-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----)|(?:^|[^A-Za-z0-9])gh[pousr]_[A-Za-z0-9]{36,}|(?:^|[^A-Za-z0-9])github_pat_[A-Za-z0-9_]{50,}|(?:^|[^A-Za-z0-9])eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})`)
)

// ProjectProfile is the non-secret v3 identity profile stored at
// .devcontainer/agent-devcontainer/profile.json on the client workspace.
type ProjectProfile struct {
	Version       int           `json:"version"`
	Auth          AuthMode      `json:"auth"`
	AppID         string        `json:"app_id,omitempty"`
	GitUserName   string        `json:"git_user_name"`
	GitUserEmail  string        `json:"git_user_email"`
	SecretSource  SecretSource  `json:"secret_source"`
	SecretKey     string        `json:"secret_key,omitempty"`
	SecretFile    string        `json:"secret_file,omitempty"`
	SigningSource SigningSource `json:"signing_source,omitempty"`
	SigningKey    string        `json:"signing_key,omitempty"`
	SigningFile   string        `json:"signing_file,omitempty"`
}

// EphemeralCredentials carries raw secret material in memory over IPC only.
// Warning: Never persist this struct to LeaseRecord, RescueMetadata, or disk.
type EphemeralCredentials struct {
	ForgeSecret       string `json:"forge_secret,omitempty"`
	SigningPrivateKey string `json:"signing_private_key,omitempty"`
}

// ParseProjectProfileJSON strips an optional UTF-8 BOM, decodes raw JSON with
// DisallowUnknownFields, rejects trailing tokens, and validates all Auth v3 rules.
func ParseProjectProfileJSON(raw []byte) (*ProjectProfile, error) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF}))
	if len(trimmed) == 0 {
		return nil, NewError(ErrInvalidArgument, "invalid profile.json: empty payload")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()

	var p ProjectProfile
	if err := dec.Decode(&p); err != nil {
		return nil, WrapError(ErrInvalidArgument, fmt.Sprintf("invalid profile.json: %v", err), err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, NewError(ErrInvalidArgument, "invalid profile.json: unexpected trailing JSON data")
	}
	if err := ValidateProjectProfile(&p); err != nil {
		return nil, err
	}
	return &p, nil
}

// Validate validates p against the Auth v3 profile.json schema rules.
func (p *ProjectProfile) Validate() error {
	return ValidateProjectProfile(p)
}

// ValidateProjectProfile enforces the Auth v3 profile.json v1 schema and secret-isolation rules.
func ValidateProjectProfile(p *ProjectProfile) error {
	if p == nil {
		return NewError(ErrIdentityMissing, "project profile is required")
	}
	if p.Version != ProfileJSONVersion {
		return NewError(ErrInvalidArgument, fmt.Sprintf("unsupported profile.json version %d (expected %d)", p.Version, ProfileJSONVersion))
	}

	fields := []struct {
		name string
		val  string
	}{
		{"auth", string(p.Auth)},
		{"app_id", p.AppID},
		{"git_user_name", p.GitUserName},
		{"git_user_email", p.GitUserEmail},
		{"secret_source", string(p.SecretSource)},
		{"secret_key", p.SecretKey},
		{"secret_file", p.SecretFile},
		{"signing_source", string(p.SigningSource)},
		{"signing_key", p.SigningKey},
		{"signing_file", p.SigningFile},
	}
	for _, f := range fields {
		if hasASCIIControlByte(f.val) {
			return NewError(ErrInvalidArgument, fmt.Sprintf("profile.json field %q contains forbidden ASCII control characters", f.name))
		}
		if profileInlineSecretRe.MatchString(f.val) {
			return NewError(ErrInvalidArgument, fmt.Sprintf("profile.json field %q must not contain inline secret material", f.name))
		}
	}

	if p.Auth != AuthModeApp && p.Auth != AuthModeToken {
		return NewError(ErrInvalidArgument, fmt.Sprintf("invalid auth %q (expected \"app\" or \"token\")", p.Auth))
	}
	if strings.TrimSpace(p.GitUserName) == "" {
		return NewError(ErrInvalidArgument, "git_user_name is required")
	}
	email := strings.TrimSpace(p.GitUserEmail)
	at := strings.IndexByte(email, '@')
	if email == "" || email != p.GitUserEmail || strings.ContainsAny(email, " \t") || at <= 0 || strings.LastIndexByte(email, '@') != at || at == len(email)-1 {
		return NewError(ErrInvalidArgument, fmt.Sprintf("invalid git_user_email %q", p.GitUserEmail))
	}

	switch p.SecretSource {
	case SecretSourceRAM:
		if !profileKeyNameRe.MatchString(p.SecretKey) {
			return NewError(ErrInvalidArgument, "secret_key matching ^[a-zA-Z0-9._-]+$ is required when secret_source is \"ram\"")
		}
		if p.SecretFile != "" {
			return NewError(ErrInvalidArgument, "secret_file must be omitted when secret_source is \"ram\"")
		}
	case SecretSourceFile:
		if p.SecretKey != "" {
			return NewError(ErrInvalidArgument, "secret_key must be omitted when secret_source is \"file\"")
		}
		if _, err := ValidateProfileSecretRelPath(p.SecretFile, "secret_file"); err != nil {
			return err
		}
	default:
		return NewError(ErrInvalidArgument, fmt.Sprintf("invalid secret_source %q (expected \"ram\" or \"file\")", p.SecretSource))
	}

	switch p.Auth {
	case AuthModeApp:
		if !profileAppIDRe.MatchString(p.AppID) {
			return NewError(ErrInvalidArgument, "app_id matching ^[1-9][0-9]*$ is required when auth is \"app\"")
		}
		if p.SigningSource != "" || p.SigningKey != "" || p.SigningFile != "" {
			return NewError(ErrInvalidArgument, "signing_source, signing_key, and signing_file are forbidden when auth is \"app\"")
		}
	case AuthModeToken:
		if p.AppID != "" {
			return NewError(ErrInvalidArgument, "app_id is forbidden when auth is \"token\"")
		}
		switch p.SigningSource {
		case SigningSourceRAM:
			if !profileKeyNameRe.MatchString(p.SigningKey) {
				return NewError(ErrInvalidArgument, "signing_key matching ^[a-zA-Z0-9._-]+$ is required when signing_source is \"ram\"")
			}
			if p.SigningFile != "" {
				return NewError(ErrInvalidArgument, "signing_file must be omitted when signing_source is \"ram\"")
			}
		case SigningSourceFile:
			if p.SigningKey != "" {
				return NewError(ErrInvalidArgument, "signing_key must be omitted when signing_source is \"file\"")
			}
			if _, err := ValidateProfileSecretRelPath(p.SigningFile, "signing_file"); err != nil {
				return err
			}
		default:
			return NewError(ErrInvalidArgument, fmt.Sprintf("invalid signing_source %q (expected \"ram\" or \"file\")", p.SigningSource))
		}
	}

	return nil
}

// ValidateProfileSecretRelPath validates a relative secret_file or signing_file path
// under .devcontainer/agent-devcontainer/ and ensures static secret-filter alignment.
func ValidateProfileSecretRelPath(relPath string, field string) (string, error) {
	if relPath == "" || strings.TrimSpace(relPath) != relPath {
		return "", NewError(ErrInvalidArgument, fmt.Sprintf("%s is required", field))
	}
	if hasASCIIControlByte(relPath) {
		return "", NewError(ErrInvalidArgument, fmt.Sprintf("%s contains forbidden control characters", field))
	}
	if strings.Contains(relPath, "\\") || strings.HasPrefix(relPath, "/") || strings.HasSuffix(relPath, "/") {
		return "", NewError(ErrInvalidArgument, fmt.Sprintf("%s %q must be a clean forward-slash relative path", field, relPath))
	}
	if len(relPath) >= 2 && relPath[1] == ':' && ((relPath[0] >= 'a' && relPath[0] <= 'z') || (relPath[0] >= 'A' && relPath[0] <= 'Z')) {
		return "", NewError(ErrInvalidArgument, fmt.Sprintf("%s %q must not use a drive prefix", field, relPath))
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, ".git") {
			return "", NewError(ErrInvalidArgument, fmt.Sprintf("%s %q contains a forbidden path segment", field, relPath))
		}
	}

	cleanRel := path.Clean(relPath)
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || strings.HasPrefix(cleanRel, "/") {
		return "", NewError(ErrInvalidArgument, fmt.Sprintf("%s %q resolves outside .devcontainer/agent-devcontainer/", field, relPath))
	}

	lowerClean := strings.ToLower(cleanRel)
	base := strings.TrimRight(strings.ToLower(path.Base(cleanRel)), ".")
	if base == "" || base == "." || base == "/" || base == "profile.json" || base == "devcontainer.json" {
		return "", NewError(ErrInvalidArgument, fmt.Sprintf("%s %q names a reserved configuration file", field, relPath))
	}

	underSecrets := strings.HasPrefix(lowerClean, "secrets/") && len(lowerClean) > len("secrets/")
	allowedBase := strings.HasSuffix(base, ".pem") ||
		strings.HasSuffix(base, ".key") ||
		strings.HasSuffix(base, ".token") ||
		strings.HasSuffix(base, ".pat") ||
		strings.HasSuffix(base, ".secret") ||
		strings.HasPrefix(base, "id_rsa") ||
		strings.HasPrefix(base, "id_ed25519") ||
		strings.HasPrefix(base, "id_ecdsa")
	if !underSecrets && !allowedBase {
		return "", NewError(ErrInvalidArgument, fmt.Sprintf("%s %q must reside under secrets/ or match a secret key filename pattern", field, relPath))
	}

	return cleanRel, nil
}

func hasASCIIControlByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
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
	SlotClass          SlotClass         `json:"slot_class,omitempty"`
	IdleLimitSec       int64             `json:"idle_limit_sec"`
	CreatedAt          time.Time         `json:"created_at"`
	LastActivityAt     time.Time         `json:"last_activity_at"`
	ParkedAt           *time.Time        `json:"parked_at,omitempty"`
	ExpiresAt          *time.Time        `json:"expires_at,omitempty"`
	TTLSec             int64             `json:"ttl_sec,omitempty"`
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
	Profile            *ProjectProfile   `json:"profile,omitempty"`
	Reason             string            `json:"reason,omitempty"`
}

// EffectiveClass returns the slot's canonical class.
// Empty values fall back to Ephemeral/Standard for v1 compatibility; unknown non-empty values are returned verbatim (fail-closed).
func (r LeaseRecord) EffectiveClass() SlotClass {
	if r.SlotClass == "" {
		if r.Ephemeral {
			return SlotClassEphemeral
		}
		return SlotClassStandard
	}
	return r.SlotClass
}

// IsDedicated reports whether the lease belongs to the dedicated slot class.
func (r LeaseRecord) IsDedicated() bool {
	return r.EffectiveClass() == SlotClassDedicated
}

// IsEphemeral reports whether the lease belongs to the ephemeral slot class.
func (r LeaseRecord) IsEphemeral() bool {
	return r.EffectiveClass() == SlotClassEphemeral
}

// RescueAnnotation captures an operator or external LLM annotation attached to a rescue bundle.
type RescueAnnotation struct {
	Author    string    `json:"author,omitempty"`
	Note      string    `json:"note"`
	CreatedAt time.Time `json:"created_at"`
}

// RescueMetadata describes an archived dirty workspace produced by Fast clean.
type RescueMetadata struct {
	ArchiveID         string             `json:"archive_id"`
	SlotID            string             `json:"slot_id"`
	ProjectKey        string             `json:"project_key"`
	ProjectLabel      string             `json:"project_label"`
	RepoRoot          string             `json:"repo_root,omitempty"`
	MainRepoName      string             `json:"main_repo_name"`
	Holder            string             `json:"holder,omitempty"`
	Branch            string             `json:"branch,omitempty"`
	CreatedAt         time.Time          `json:"created_at"`
	Repos             []RepoStatus       `json:"repos,omitempty"`
	Files             []string           `json:"files,omitempty"`
	Annotations       []RescueAnnotation `json:"annotations,omitempty"`
	VerifiedDelivered bool               `json:"verified_delivered"`
	LastVerifiedAt    *time.Time         `json:"last_verified_at,omitempty"`
	Profile           *ProjectProfile    `json:"profile,omitempty"`
	BundleSHA256      string             `json:"bundle_sha256,omitempty"`
	ArchiveDir        string             `json:"archive_dir,omitempty"`
}
