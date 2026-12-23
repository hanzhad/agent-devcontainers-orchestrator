package contracts

// DevcontainerConfig models the normalized Microsoft Dev Containers configuration.
type DevcontainerConfig struct {
	Name                 string            `json:"name,omitempty"`
	Image                string            `json:"image,omitempty"`
	Build                *BuildConfig      `json:"build,omitempty"`
	DockerComposeFile    []string          `json:"dockerComposeFile,omitempty"`
	Service              string            `json:"service,omitempty"`
	RunServices          []string          `json:"runServices,omitempty"`
	WorkspaceFolder      string            `json:"workspaceFolder,omitempty"`
	WorkspaceMount       string            `json:"workspaceMount,omitempty"`
	Mounts               []MountSpec       `json:"mounts,omitempty"`
	Features             map[string]any    `json:"features,omitempty"`
	ForwardPorts         []PortSpec        `json:"forwardPorts,omitempty"`
	ContainerEnv         map[string]string `json:"containerEnv,omitempty"`
	RemoteEnv            map[string]string `json:"remoteEnv,omitempty"`
	RemoteUser           string            `json:"remoteUser,omitempty"`
	ContainerUser        string            `json:"containerUser,omitempty"`
	InitializeCommand    any               `json:"initializeCommand,omitempty"`
	OnCreateCommand      any               `json:"onCreateCommand,omitempty"`
	UpdateContentCommand any               `json:"updateContentCommand,omitempty"`
	PostCreateCommand    any               `json:"postCreateCommand,omitempty"`
	PostStartCommand     any               `json:"postStartCommand,omitempty"`
	PostAttachCommand    any               `json:"postAttachCommand,omitempty"`
	RunArgs              []string          `json:"runArgs,omitempty"`
	CapAdd               []string          `json:"capAdd,omitempty"`
	SecurityOpt          []string          `json:"securityOpt,omitempty"`
	Privileged           *bool             `json:"privileged,omitempty"`
	HostRequirements     *HostRequirements `json:"hostRequirements,omitempty"`
	Customizations       *Customizations   `json:"customizations,omitempty"`
	Raw                  map[string]any    `json:"-"`
}

// BuildConfig represents devcontainer.json build settings.
type BuildConfig struct {
	Dockerfile string            `json:"dockerfile,omitempty"`
	Context    string            `json:"context,omitempty"`
	Args       map[string]string `json:"args,omitempty"`
	Target     string            `json:"target,omitempty"`
	CacheFrom  []string          `json:"cacheFrom,omitempty"`
	Options    []string          `json:"options,omitempty"`
}

// MountSpec represents either a string or object mount entry in devcontainer.json.
type MountSpec struct {
	Raw      string `json:"raw,omitempty"`
	Type     string `json:"type,omitempty"`
	Source   string `json:"source,omitempty"`
	Target   string `json:"target,omitempty"`
	ReadOnly bool   `json:"readonly,omitempty"`
	IsObject bool   `json:"is_object,omitempty"`
}

// PortSpec represents an integer or "host:port" forwardPorts entry.
type PortSpec struct {
	Port  int    `json:"port"`
	Label string `json:"label,omitempty"`
	Raw   any    `json:"raw,omitempty"`
}

// HostRequirements declares container CPU, memory, and storage requirements.
type HostRequirements struct {
	CPUs        float64 `json:"cpus,omitempty"`
	Memory      string  `json:"memory,omitempty"`
	MemoryBytes int64   `json:"memory_bytes,omitempty"`
	Storage     string  `json:"storage,omitempty"`
}

// Customizations holds Dev Containers tool and orchestrator customization blocks.
type Customizations struct {
	Codespaces        *CodespacesCustomizations        `json:"codespaces,omitempty"`
	AgentDevcontainer *AgentDevcontainerCustomizations `json:"agentDevcontainer,omitempty"`
	Extra             map[string]any                   `json:"extra,omitempty"`
}

// CodespacesCustomizations declares additional repositories per GitHub Codespaces schema.
type CodespacesCustomizations struct {
	Repositories map[string]CodespacesRepoConfig `json:"repositories,omitempty"`
}

// CodespacesRepoConfig defines access permissions for an additional repository.
type CodespacesRepoConfig struct {
	Permissions CodespacesRepoPermissions `json:"permissions,omitempty"`
}

// CodespacesRepoPermissions specifies content permissions ("read" or "write").
type CodespacesRepoPermissions struct {
	Contents string `json:"contents,omitempty"`
}

// AgentDevcontainerCustomizations configures egress domains and resettable data volumes.
type AgentDevcontainerCustomizations struct {
	FirewallExtraDomains []string `json:"firewallExtraDomains,omitempty"`
	DataVolumes          []string `json:"dataVolumes,omitempty"`
}

// AdditionalRepoSpec represents a normalized extra repository extracted from customizations.codespaces.repositories.
type AdditionalRepoSpec struct {
	RepoSlug string   `json:"repo_slug"`
	Name     string   `json:"name"`
	Mode     RepoMode `json:"mode"`
}

// ConfigSource holds raw bytes for one discovered configuration file (JSONC or YAML).
type ConfigSource struct {
	Path     string `json:"path"`
	RawBytes []byte `json:"-"`
	IsInline bool   `json:"is_inline,omitempty"`
	IsYAML   bool   `json:"is_yaml,omitempty"`
}

// DiscoveredConfig bundles raw source files, the merged DevcontainerConfig, and normalized compose paths.
type DiscoveredConfig struct {
	ProjectRoot       string               `json:"project_root,omitempty"`
	BaseConfigPath    string               `json:"base_config_path,omitempty"`
	OverlayConfigPath string               `json:"overlay_config_path,omitempty"`
	InlineJSON        string               `json:"inline_json,omitempty"`
	Merged            *DevcontainerConfig  `json:"merged"`
	ComposeFiles      []string             `json:"compose_files,omitempty"`
	AdditionalRepos   []AdditionalRepoSpec `json:"additional_repos,omitempty"`
	Sources           []ConfigSource       `json:"sources,omitempty"`
}

// ComposeGenOptions supplies runtime slot parameters when generating sanitized compose files.
type ComposeGenOptions struct {
	SlotID          string   `json:"slot_id"`
	InstanceID      string   `json:"instance_id,omitempty"`
	StateDir        string   `json:"state_dir"`
	MainRepoName    string   `json:"main_repo_name"`
	WorkspaceVolume string   `json:"workspace_volume"`
	NetworkName     string   `json:"network_name"`
	GatewayHost     string   `json:"gateway_host"`
	GatewayPort     int      `json:"gateway_port"`
	CPUs            float64  `json:"cpus,omitempty"`
	MemoryBytes     int64    `json:"memory_bytes"`
	CgroupParent    string   `json:"cgroup_parent,omitempty"`
	Revision        string   `json:"revision,omitempty"`
	DataVolumes     []string `json:"data_volumes,omitempty"`
}

// SanitizedComposePlan describes the generated STATE_DIR/generated/<slot_id> artifacts.
type SanitizedComposePlan struct {
	SlotDir               string              `json:"slot_dir"`
	DevcontainerJSONPath  string              `json:"devcontainer_json_path"`
	SanitizedComposeFiles []string            `json:"sanitized_compose_files,omitempty"`
	OverrideComposeFile   string              `json:"override_compose_file,omitempty"`
	MergedConfig          *DevcontainerConfig `json:"merged_config"`
}

// ValidationIssue records a single static or post-CLI security validation finding.
type ValidationIssue struct {
	Code     ErrorCode `json:"code"`
	Severity string    `json:"severity"`
	File     string    `json:"file"`
	Line     int       `json:"line,omitempty"`
	Key      string    `json:"key,omitempty"`
	Message  string    `json:"message"`
	Hint     string    `json:"hint,omitempty"`
}

// ValidationReport summarizes security validation results for a configuration.
type ValidationReport struct {
	Valid  bool              `json:"valid"`
	Issues []ValidationIssue `json:"issues,omitempty"`
}