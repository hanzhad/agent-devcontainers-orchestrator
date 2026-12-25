package agentapi

import (
	"strings"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

// AccessClass classifies an action's permission tier across CLI and MCP.
type AccessClass string

const (
	AccessRead      AccessClass = "Read"
	AccessMutate    AccessClass = "Mutate"
	AccessLifecycle AccessClass = "Lifecycle"
	AccessOperator  AccessClass = "Operator"
)

// ParamType describes the JSON Schema and CLI flag type of an action parameter.
type ParamType string

const (
	ParamString      ParamType = "string"
	ParamInt         ParamType = "integer"
	ParamBool        ParamType = "boolean"
	ParamStringSlice ParamType = "string_slice"
	ParamStringMap   ParamType = "string_map"
	ParamEdits       ParamType = "edits"
)

// ParamSpec describes one parameter shared by MCP JSON Schema and CLI flags.
type ParamSpec struct {
	Name        string
	CLIFlag     string
	CLIAliases  []string
	Type        ParamType
	Required    bool
	Description string
	Enum        []string
	Duration    bool // true when CLI accepts Go duration strings (e.g. "30s") as integer seconds
}

// PrimaryCLIFlag returns the primary kebab-case CLI flag name for this parameter.
func (p ParamSpec) PrimaryCLIFlag() string {
	if p.CLIFlag != "" {
		return p.CLIFlag
	}
	return strings.ReplaceAll(p.Name, "_", "-")
}

// ActionSpec is the single source of truth for an agent command/tool across CLI and MCP.
type ActionSpec struct {
	Name        string
	Access      AccessClass
	Description string
	Params      []ParamSpec

	// CLI convenience wrapper capabilities.
	SupportsContentB64 bool
	SupportsPatchB64   bool
	SupportsDataB64    bool
	SupportsStdin      bool
	SupportsStdinJSON  bool
	SupportsCommandPos bool
}

// InputSchema builds a strict JSON Schema object for MCP tools/list.
func (a ActionSpec) InputSchema() map[string]any {
	props := make(map[string]any, len(a.Params))
	var required []string
	for _, p := range a.Params {
		props[p.Name] = p.jsonSchema()
		if p.Required {
			required = append(required, p.Name)
		}
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func (p ParamSpec) jsonSchema() map[string]any {
	switch p.Type {
	case ParamString:
		m := map[string]any{"type": "string", "description": p.Description}
		if len(p.Enum) > 0 {
			enumCopy := append([]string(nil), p.Enum...)
			m["enum"] = enumCopy
		}
		return m
	case ParamInt:
		return map[string]any{"type": "integer", "description": p.Description}
	case ParamBool:
		return map[string]any{"type": "boolean", "description": p.Description}
	case ParamStringSlice:
		return map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string"},
			"description": p.Description,
		}
	case ParamStringMap:
		return map[string]any{
			"type":                 "object",
			"additionalProperties": map[string]any{"type": "string"},
			"description":          p.Description,
		}
	case ParamEdits:
		return map[string]any{
			"type":        "array",
			"description": p.Description,
			"items": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target":      map[string]any{"type": "string", "description": "Exact text block to replace"},
					"replacement": map[string]any{"type": "string", "description": "Replacement text"},
				},
				"required":             []string{"target", "replacement"},
				"additionalProperties": false,
			},
		}
	default:
		return map[string]any{"type": "string", "description": p.Description}
	}
}

// Actions returns all agent-exposed ActionSpecs in deterministic order.
// Operator actions (operator_*, rescue_purge, auth_unlock) are intentionally excluded.
func Actions() []ActionSpec {
	out := make([]ActionSpec, len(catalog))
	for i, spec := range catalog {
		cp := spec
		cp.Params = append([]ParamSpec(nil), spec.Params...)
		for j := range cp.Params {
			if len(cp.Params[j].CLIAliases) > 0 {
				cp.Params[j].CLIAliases = append([]string(nil), cp.Params[j].CLIAliases...)
			}
			if len(cp.Params[j].Enum) > 0 {
				cp.Params[j].Enum = append([]string(nil), cp.Params[j].Enum...)
			}
		}
		out[i] = cp
	}
	return out
}

// ActionsForMode returns all agent actions when readOnly is false,
// or only AccessRead actions when readOnly is true.
func ActionsForMode(readOnly bool) []ActionSpec {
	all := Actions()
	if !readOnly {
		return all
	}
	filtered := make([]ActionSpec, 0, len(all))
	for _, a := range all {
		if a.Access == AccessRead {
			filtered = append(filtered, a)
		}
	}
	return filtered
}

// Lookup returns the ActionSpec for an exact snake_case action name.
func Lookup(name string) (ActionSpec, bool) {
	idx, ok := catalogIndex[name]
	if !ok {
		return ActionSpec{}, false
	}
	spec := catalog[idx]
	spec.Params = append([]ParamSpec(nil), spec.Params...)
	return spec, true
}

// StableErrorCodes lists the stable machine-readable error codes shared across CLI, MCP, and daemon.
func StableErrorCodes() []contracts.ErrorCode {
	return []contracts.ErrorCode{
		contracts.ErrSlotExceedsPoolRAM,
		contracts.ErrSlotExceedsPoolCPU,
		contracts.ErrConfigValidation,
		contracts.ErrPaused,
		contracts.ErrQuotaExceeded,
		contracts.ErrSlotNotFound,
		contracts.ErrSlotBusy,
		contracts.ErrInvalidState,
		contracts.ErrHolderForbidden,
		contracts.ErrForeignSession,
		contracts.ErrLeaseTokenInvalid,
		contracts.ErrDirtyWorkspace,
		contracts.ErrUndeliveredCommits,
		contracts.ErrAuthLocked,
		contracts.ErrRAMLocked,
		contracts.ErrAuthFailed,
		contracts.ErrIdentityMissing,
		contracts.ErrIdentityMismatch,
		contracts.ErrIdentityDrift,
		contracts.ErrDevcontainerMissing,
		contracts.ErrPathEscape,
		contracts.ErrCASMismatch,
		contracts.ErrReadOnlyRepo,
		contracts.ErrTimeout,
		contracts.ErrCallerCancelled,
		contracts.ErrProjectNotFound,
		contracts.ErrRefNotFound,
		contracts.ErrInvalidArgument,
		contracts.ErrArchiveInvalid,
		contracts.ErrEgressDenied,
		contracts.ErrSSRFBlocked,
		contracts.ErrInternal,
	}
}

var (
	paramSlotID = ParamSpec{
		Name:        "slot_id",
		CLIFlag:     "slot",
		CLIAliases:  []string{"slot-id"},
		Type:        ParamString,
		Required:    true,
		Description: "Target slot ID",
	}
	paramSlotIDOrMain = ParamSpec{
		Name:        "slot_id",
		CLIFlag:     "slot",
		CLIAliases:  []string{"slot-id"},
		Type:        ParamString,
		Required:    true,
		Description: "Active slot_id or '@main' for read-only default branch inspection",
	}
	paramSessionID = ParamSpec{
		Name:        "session_id",
		CLIFlag:     "session",
		CLIAliases:  []string{"session-id"},
		Type:        ParamString,
		Description: "Caller session identifier (stored as sha256)",
	}
	paramRootSessionID = ParamSpec{
		Name:        "root_session_id",
		CLIFlag:     "root-session",
		CLIAliases:  []string{"root-session-id"},
		Type:        ParamString,
		Description: "Optional coordinator root session identifier (stored as sha256)",
	}
	paramProjectOpt = ParamSpec{
		Name:        "project",
		CLIFlag:     "project",
		Type:        ParamString,
		Description: "Project identifier: owner/repo slug, client path, sticky label, or 8-hex project_key",
	}
	paramProjectMain = ParamSpec{
		Name:        "project",
		CLIFlag:     "project",
		Type:        ParamString,
		Description: "Project identifier: owner/repo slug (auto-cloned on @main), client path, sticky label, or 8-hex project_key (required when slot_id is '@main')",
	}
	paramRefOpt = ParamSpec{
		Name:        "ref",
		CLIFlag:     "ref",
		Type:        ParamString,
		Description: "Optional remote branch name (without origin/ prefix) to inspect read-only when slot_id is '@main'",
	}
	paramTTLSec = ParamSpec{
		Name:        "ttl_sec",
		CLIFlag:     "ttl",
		CLIAliases:  []string{"ttl-sec"},
		Type:        ParamInt,
		Duration:    true,
		Description: "Optional TTL in seconds for dedicated slots",
	}
)

func profileAuthParamSpecs(requireAuth bool) []ParamSpec {
	return []ParamSpec{
		{Name: "auth", CLIFlag: "auth", Type: ParamString, Required: requireAuth, Enum: []string{"app", "token"}, Description: "GitHub authentication mode: 'app' or 'token'"},
		{Name: "app_id", CLIFlag: "app-id", Type: ParamString, Description: "Numeric GitHub App ID (required when auth is 'app')"},
		{Name: "secret_source", CLIFlag: "secret-source", Type: ParamString, Required: requireAuth, Enum: []string{"ram", "file"}, Description: "Forge credential source: 'ram' or 'file'"},
		{Name: "secret_key", CLIFlag: "secret-key", Type: ParamString, Description: "Named RAM forge key (when secret_source is 'ram')"},
		{Name: "secret_file", CLIFlag: "secret-file", Type: ParamString, Description: "Relative forge secret file path under .devcontainer/agent-devcontainer/ (when secret_source is 'file')"},
		{Name: "signing_source", CLIFlag: "signing-source", Type: ParamString, Enum: []string{"ram", "file"}, Description: "SSH commit signing key source: 'ram' or 'file' (when auth is 'token')"},
		{Name: "signing_key", CLIFlag: "signing-key", Type: ParamString, Description: "Named RAM SSH signing key (when auth is 'token' and signing_source is 'ram')"},
		{Name: "signing_file", CLIFlag: "signing-file", Type: ParamString, Description: "Relative SSH signing key file path under .devcontainer/agent-devcontainer/ (when auth is 'token' and signing_source is 'file')"},
		{Name: "git_user_name", CLIFlag: "git-user-name", Type: ParamString, Description: "Optional Git user.name (auto-discovered on profile_init when omitted)"},
		{Name: "git_user_email", CLIFlag: "git-user-email", Type: ParamString, Description: "Optional Git user.email (auto-discovered on profile_init when omitted)"},
	}
}

var catalog = []ActionSpec{
	// --- Lifecycle & mirrors ---
	{
		Name:              "project_clone",
		Access:            AccessLifecycle,
		Description:       "Clone or refresh a repository (owner/repo slug or HTTPS/SSH remote URL) into the daemon project cache using a verified project profile.",
		SupportsStdinJSON: true,
		Params: append([]ParamSpec{
			{Name: "repo", CLIFlag: "repo", Type: ParamString, Required: true, Description: "Repository slug (owner/repo) or HTTPS/SSH remote URL"},
			{Name: "profile_json", CLIFlag: "profile-json", Type: ParamString, Description: "Optional path to a profile.json file for cold-start clone"},
		}, profileAuthParamSpecs(false)...),
	},
	{
		Name:              "project_create",
		Access:            AccessLifecycle,
		Description:       "Create a fresh git init -b main repository under the daemon project root and initialize .devcontainer/agent-devcontainer/ templates.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			{Name: "name", CLIFlag: "name", Type: ParamString, Required: true, Description: "Project directory name"},
			{Name: "holder", CLIFlag: "holder", Type: ParamString, Description: "Optional holder identifier"},
		},
	},
	{
		Name:              "project_sync",
		Access:            AccessLifecycle,
		Description:       "Import a file map or tar.gz base64 archive into the daemon project root, stripping profile.json, secrets/, .env*, key files, and .git/ before initializing git main.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			{Name: "name", CLIFlag: "name", Type: ParamString, Required: true, Description: "Target project name"},
			{Name: "files", CLIFlag: "files", Type: ParamStringMap, Description: "Map of relative path to UTF-8 file contents"},
			{Name: "archive_base64", CLIFlag: "archive-base64", Type: ParamString, Description: "Base64-encoded tar.gz archive"},
			{Name: "remote_url", CLIFlag: "remote-url", CLIAliases: []string{"remote"}, Type: ParamString, Description: "Optional origin remote URL"},
		},
	},
	{
		Name:              "set_remote",
		Access:            AccessLifecycle,
		Description:       "Bind or update the origin remote URL on an existing project repository.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			{Name: "project", CLIFlag: "project", Type: ParamString, Required: true, Description: "Project identifier: owner/repo slug, client path, sticky label, or 8-hex project_key"},
			{Name: "remote_url", CLIFlag: "remote-url", CLIAliases: []string{"remote"}, Type: ParamString, Required: true, Description: "Git origin remote URL"},
		},
	},
	{
		Name:              "init",
		Access:            AccessLifecycle,
		Description:       "Generate .devcontainer/agent-devcontainer/ templates (.gitignore, devcontainer.json, README.md, AGENTS.md) without modifying existing team files.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			{Name: "project", CLIFlag: "project", Type: ParamString, Required: true, Description: "Project identifier: owner/repo slug (auto-cloned when missing), client path, sticky label, or 8-hex project_key"},
			{Name: "force", CLIFlag: "force", Type: ParamBool, Description: "Overwrite existing files inside .devcontainer/agent-devcontainer/"},
		},
	},
	{
		Name:              "profile_init",
		Access:            AccessLifecycle,
		Description:       "Verify live GitHub App or token identity via the daemon and write .devcontainer/agent-devcontainer/profile.json and .gitignore on the client workspace.",
		SupportsStdinJSON: true,
		Params: append([]ParamSpec{
			{Name: "project", CLIFlag: "project", Type: ParamString, Description: "Optional client workspace directory (defaults to current directory or workspace root)"},
		}, profileAuthParamSpecs(true)...),
	},
	{
		Name:              "doctor",
		Access:            AccessRead,
		Description:       "Check Docker socket, cgroups v2, STATE_DIR/PROJECTS_ROOT, profile.json and GitHub identity verification, config security validation, and optional live GitHub API check.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramProjectOpt,
			{Name: "live", CLIFlag: "live", Type: ParamBool, Description: "Verify forge credentials against remote API"},
		},
	},
	{
		Name:              "acquire",
		Access:            AccessLifecycle,
		Description:       "Acquire or create an isolated active slot. Auto-clones owner/repo projects, transfers local .devcontainer/ configs when present, and supports inline_json sandboxes.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			{Name: "project", CLIFlag: "project", Type: ParamString, Description: "Project identifier: owner/repo slug (auto-cloned when missing), client path, sticky label, or 8-hex project_key (optional with inline_json)"},
			{Name: "holder", CLIFlag: "holder", Type: ParamString, Required: true, Description: "Holder identifier (prefixed automatically if --holder-prefix is set)"},
			paramSessionID,
			paramRootSessionID,
			{Name: "slot_id", CLIFlag: "slot", CLIAliases: []string{"slot-id"}, Type: ParamString, Description: "Optional specific slot ID to acquire or reuse"},
			{Name: "base_ref", CLIFlag: "base-ref", Type: ParamString, Description: "Optional remote branch name (without origin/ prefix) to check out as the slot base instead of the default branch"},
			{Name: "ephemeral", CLIFlag: "ephemeral", Type: ParamBool, Description: "Use 15m idle limit and skip rescue archive on release/reap"},
			{Name: "slot_class", CLIFlag: "slot-class", Type: ParamString, Enum: []string{"standard", "ephemeral", "dedicated"}, Description: "Slot lifecycle class: 'standard', 'ephemeral', or 'dedicated'"},
			paramTTLSec,
			{Name: "wait", CLIFlag: "wait", Type: ParamBool, Description: "Wait on holder quota notification channel until timeout_sec"},
			{Name: "timeout_sec", CLIFlag: "timeout", CLIAliases: []string{"timeout-sec"}, Type: ParamInt, Duration: true, Description: "Maximum seconds to wait when wait=true"},
			{Name: "fresh_db", CLIFlag: "fresh-db", Type: ParamBool, Description: "Reset customizations.agentDevcontainer.dataVolumes"},
			{Name: "refresh", CLIFlag: "refresh", Type: ParamBool, Description: "Rebuild image with --build-no-cache"},
			{Name: "allow_hosts", CLIFlag: "allow-host", CLIAliases: []string{"allow-hosts"}, Type: ParamStringSlice, Description: "Extra egress domains allowed for this lease only"},
			{Name: "inline_json", CLIFlag: "inline-json", Type: ParamString, Description: "Raw devcontainer.json string for standalone ephemeral sandbox or combined with project"},
			{Name: "config_source", CLIFlag: "config-source", Type: ParamString, Enum: []string{"auto", "local", "remote"}, Description: "Configuration source: 'auto' (default: local .devcontainer/, else remote), 'local', or 'remote'"},
			{Name: "devcontainer_files", CLIFlag: "devcontainer-files", Type: ParamStringMap, Description: "Optional map of relative .devcontainer/ file paths to UTF-8 contents (auto-populated from local .devcontainer/ when omitted unless config_source is 'remote')"},
			{Name: "project_remote_hint", CLIFlag: "remote-hint", CLIAliases: []string{"project-remote-hint"}, Type: ParamString, Description: "Optional sanitized remote URL or owner/repo hint"},
		},
	},
	{
		Name:              "resume",
		Access:            AccessLifecycle,
		Description:       "Resume an existing live/parked slot, take over an idle slot from another session with takeover=true, restore a rescue archive, or check out a remote branch into a fresh slot.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			{Name: "target", CLIFlag: "target", Type: ParamString, Description: "Slot ID, rescue archive ID, or branch name"},
			{Name: "slot_id", CLIFlag: "slot", CLIAliases: []string{"slot-id"}, Type: ParamString, Description: "Explicit slot ID to resume or take over"},
			paramProjectOpt,
			{Name: "holder", CLIFlag: "holder", Type: ParamString, Description: "Holder identifier"},
			paramSessionID,
			paramRootSessionID,
			{Name: "takeover", CLIFlag: "takeover", Type: ParamBool, Description: "Take over a slot from another session when no exec is running"},
			{Name: "allow_hosts", CLIFlag: "allow-host", CLIAliases: []string{"allow-hosts"}, Type: ParamStringSlice, Description: "Extra egress domains allowed for this lease"},
			paramTTLSec,
		},
	},
	{
		Name:              "renew",
		Access:            AccessLifecycle,
		Description:       "Extend the TTL of an active dedicated slot.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramSlotID,
			{Name: "holder", CLIFlag: "holder", Type: ParamString, Description: "Owning holder identifier"},
			paramSessionID,
			paramRootSessionID,
			{Name: "takeover", CLIFlag: "takeover", Type: ParamBool, Description: "Allow renewing another session's idle dedicated slot"},
			paramTTLSec,
		},
	},
	{
		Name:              "status",
		Access:            AccessRead,
		Description:       "Return versioned v1 JSON slot and project status including states, holders, session hashes, port mappings, allowed hosts, and Git repo cleanliness.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramProjectOpt,
			{Name: "slot_id", CLIFlag: "slot", CLIAliases: []string{"slot-id"}, Type: ParamString, Description: "Optional slot ID to filter returned slots"},
		},
	},
	{
		Name:              "park",
		Access:            AccessLifecycle,
		Description:       "Suspend an active slot while preserving its workspace volume and lease ownership.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramSlotID,
			{Name: "holder", CLIFlag: "holder", Type: ParamString, Description: "Owning holder identifier"},
			paramSessionID,
			paramRootSessionID,
			{Name: "takeover", CLIFlag: "takeover", Type: ParamBool, Description: "Allow parking another session's idle slot"},
			{Name: "reason", CLIFlag: "reason", Type: ParamString, Description: "Optional reason for parking"},
		},
	},
	{
		Name:              "release",
		Access:            AccessLifecycle,
		Description:       "Release a slot after verifying clean working trees and commit delivery across rw repos (or pass discard=true to drop changes).",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramSlotID,
			{Name: "holder", CLIFlag: "holder", Type: ParamString, Description: "Owning holder identifier"},
			paramSessionID,
			paramRootSessionID,
			{Name: "takeover", CLIFlag: "takeover", Type: ParamBool, Description: "Allow releasing another session's idle slot"},
			{Name: "discard", CLIFlag: "discard", Type: ParamBool, Description: "Discard uncommitted or unpushed changes instead of blocking"},
		},
	},

	// --- Read (including @main without acquiring a slot) ---
	{
		Name:              "read",
		Access:            AccessRead,
		Description:       "Read a file or line slice from an active slot or @main via a --network none helper container. Auto-clones/fetches owner/repo on @main. Returns full-file sha256 for CAS edits.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramSlotIDOrMain,
			paramProjectMain,
			paramSessionID,
			paramRootSessionID,
			{Name: "path", CLIFlag: "path", Type: ParamString, Required: true, Description: "Relative file path inside /workspaces"},
			{Name: "start_line", CLIFlag: "start-line", Type: ParamInt, Description: "Optional 1-based start line"},
			{Name: "end_line", CLIFlag: "end-line", Type: ParamInt, Description: "Optional 1-based inclusive end line"},
			{Name: "max_bytes", CLIFlag: "max-bytes", Type: ParamInt, Description: "Optional maximum bytes to return"},
			paramRefOpt,
		},
	},
	{
		Name:              "glob",
		Access:            AccessRead,
		Description:       "Find files matching a glob pattern (supports '**') inside an active slot or @main.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramSlotIDOrMain,
			paramProjectMain,
			paramSessionID,
			paramRootSessionID,
			{Name: "pattern", CLIFlag: "pattern", Type: ParamString, Required: true, Description: "Glob pattern such as '**/*.go'"},
			{Name: "subdir", CLIFlag: "subdir", Type: ParamString, Description: "Optional relative subdirectory"},
			paramRefOpt,
		},
	},
	{
		Name:              "grep",
		Access:            AccessRead,
		Description:       "Search text files in an active slot or @main using a Go regular expression, skipping .git directories and binary files.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramSlotIDOrMain,
			paramProjectMain,
			paramSessionID,
			paramRootSessionID,
			{Name: "pattern", CLIFlag: "pattern", Type: ParamString, Required: true, Description: "Go regular expression pattern"},
			{Name: "subdir", CLIFlag: "subdir", Type: ParamString, Description: "Optional relative subdirectory to search"},
			{Name: "path", CLIFlag: "path", Type: ParamString, Description: "Optional relative path filter"},
			paramRefOpt,
		},
	},
	{
		Name:              "diff",
		Access:            AccessRead,
		Description:       "Run safe git diff inside an active slot or @main, optionally scoped to a sub-repository directory.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramSlotIDOrMain,
			paramProjectMain,
			paramSessionID,
			paramRootSessionID,
			{Name: "subdir", CLIFlag: "subdir", Type: ParamString, Description: "Optional relative repository subdirectory"},
			{Name: "max_bytes", CLIFlag: "max-bytes", Type: ParamInt, Description: "Optional maximum diff output bytes"},
			paramRefOpt,
		},
	},
	{
		Name:              "get",
		Access:            AccessRead,
		Description:       "Read binary or large file contents (base64) from an active slot or @main.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramSlotIDOrMain,
			paramProjectMain,
			paramSessionID,
			paramRootSessionID,
			{Name: "path", CLIFlag: "path", Type: ParamString, Required: true, Description: "Relative file path inside /workspaces"},
			{Name: "max_bytes", CLIFlag: "max-bytes", Type: ParamInt, Description: "Optional byte cap"},
		},
	},

	// --- Mutate & exec ---
	{
		Name:               "write",
		Access:             AccessMutate,
		Description:        "Create or overwrite a UTF-8 file inside an active slot volume. Allows .devcontainer/ and .env; blocks @main, .git/, and ro sub-repos.",
		SupportsContentB64: true,
		SupportsStdin:      true,
		SupportsStdinJSON:  true,
		Params: []ParamSpec{
			paramSlotID,
			paramSessionID,
			paramRootSessionID,
			{Name: "path", CLIFlag: "path", Type: ParamString, Required: true, Description: "Relative file path inside /workspaces"},
			{Name: "content", CLIFlag: "content", Type: ParamString, Required: true, Description: "Full UTF-8 file contents"},
		},
	},
	{
		Name:              "edit",
		Access:            AccessMutate,
		Description:       "Perform an atomic compare-and-swap text replacement inside an active slot using expected_sha256 returned by read. Supports single {target, replacement} or batch {edits: [{target, replacement}]}.",
		SupportsPatchB64:  true,
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramSlotID,
			paramSessionID,
			paramRootSessionID,
			{Name: "path", CLIFlag: "path", Type: ParamString, Required: true, Description: "Relative file path inside /workspaces"},
			{Name: "expected_sha256", CLIFlag: "expected-sha256", Type: ParamString, Required: true, Description: "SHA-256 hex digest from read"},
			{Name: "target", CLIFlag: "target", Type: ParamString, Description: "Exact unique text block to replace (single-edit mode)"},
			{Name: "replacement", CLIFlag: "replacement", Type: ParamString, Description: "Replacement text (single-edit mode)"},
			{Name: "edits", CLIFlag: "edits", Type: ParamEdits, Description: "Atomic list of {target, replacement} edits"},
		},
	},
	{
		Name:              "put",
		Access:            AccessMutate,
		Description:       "Write binary or large file contents (base64) into an active slot volume.",
		SupportsDataB64:   true,
		SupportsStdin:     true,
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			paramSlotID,
			paramSessionID,
			paramRootSessionID,
			{Name: "path", CLIFlag: "path", Type: ParamString, Required: true, Description: "Relative file path inside /workspaces"},
			{Name: "data_base64", CLIFlag: "data-b64", CLIAliases: []string{"data-base64"}, Type: ParamString, Required: true, Description: "Base64-encoded file bytes"},
			{Name: "max_bytes", CLIFlag: "max-bytes", Type: ParamInt, Description: "Optional payload size cap"},
		},
	},
	{
		Name:               "exec",
		Access:             AccessMutate,
		Description:        "Run a command inside an active slot via the Admission Queue. Authenticated by session ownership on the daemon; forge tokens are never injected.",
		SupportsStdinJSON:  true,
		SupportsCommandPos: true,
		Params: []ParamSpec{
			paramSlotID,
			paramSessionID,
			paramRootSessionID,
			{Name: "holder", CLIFlag: "holder", Type: ParamString, Description: "Optional holder identifier"},
			{Name: "cwd", CLIFlag: "cwd", Type: ParamString, Description: "Optional relative working directory inside /workspaces"},
			{Name: "command", CLIFlag: "command", Type: ParamStringSlice, Required: true, Description: "Command and arguments to execute"},
			{Name: "env", CLIFlag: "env", Type: ParamStringMap, Description: "Optional non-secret environment overrides"},
			{Name: "timeout_sec", CLIFlag: "timeout", CLIAliases: []string{"timeout-sec"}, Type: ParamInt, Duration: true, Description: "Optional command timeout in seconds"},
		},
	},

	// --- Rescue (non-destructive) ---
	{
		Name:              "rescue_inspect",
		Access:            AccessRead,
		Description:       "Inspect a rescue archive's metadata, new file list, and git patch for external review.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			{Name: "archive_id", CLIFlag: "archive-id", Type: ParamString, Required: true, Description: "Rescue archive ID"},
		},
	},
	{
		Name:              "rescue_annotate",
		Access:            AccessMutate,
		Description:       "Attach an external review note to a rescue archive.",
		SupportsStdinJSON: true,
		Params: []ParamSpec{
			{Name: "archive_id", CLIFlag: "archive-id", Type: ParamString, Required: true, Description: "Rescue archive ID"},
			{Name: "author", CLIFlag: "author", Type: ParamString, Description: "Optional annotation author"},
			{Name: "note", CLIFlag: "note", Type: ParamString, Required: true, Description: "Annotation text"},
		},
	},
}

var catalogIndex = func() map[string]int {
	m := make(map[string]int, len(catalog))
	for i, a := range catalog {
		m[a.Name] = i
	}
	return m
}()
