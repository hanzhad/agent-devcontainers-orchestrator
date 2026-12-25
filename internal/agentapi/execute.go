package agentapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

// ExecOptions configures optional policy enforcement and local config scanning for ExecuteWithOptions.
type ExecOptions struct {
	ReadOnly       bool
	AllowDedicated bool
	HolderPrefix   string
	WorkspaceRoot  string
}

// AgentStatusResponse is the agent-safe projection of contracts.PoolStatusV1.
// Daemon-internal operator telemetry (RAM/CPU limits, exec queue depth, caches,
// cleaners, holder quotas) is stripped so agents do not self-throttle.
type AgentStatusResponse struct {
	Version  string                         `json:"version"`
	Paused   bool                           `json:"paused"`
	Slots    []AgentSlotStatus              `json:"slots"`
	Projects []contracts.ProjectTelemetryV1 `json:"projects"`
}

// AgentSlotStatus is one slot entry in AgentStatusResponse.
type AgentSlotStatus struct {
	SlotID         string                 `json:"slot_id"`
	ProjectKey     string                 `json:"project_key"`
	ProjectLabel   string                 `json:"project_label"`
	RepoRoot       string                 `json:"repo_root,omitempty"`
	State          contracts.SlotState    `json:"state"`
	Holder         string                 `json:"holder,omitempty"`
	SessionSHA256  string                 `json:"session_sha256,omitempty"`
	Ephemeral      bool                   `json:"ephemeral"`
	CreatedAt      time.Time              `json:"created_at"`
	LastActivityAt time.Time              `json:"last_activity_at"`
	LeaseAgeSec    int64                  `json:"lease_age_sec"`
	Branch         string                 `json:"branch,omitempty"`
	Branches       map[string]string      `json:"branches,omitempty"`
	ForwardPorts   map[string]string      `json:"forward_ports,omitempty"`
	AllowedHosts   []string               `json:"allowed_hosts,omitempty"`
	Repos          []contracts.RepoStatus `json:"repos,omitempty"`
}

// Execute runs an agent action against client using default ExecOptions.
func Execute(ctx context.Context, client contracts.EngineClient, action string, rawJSON json.RawMessage) (any, error) {
	wd, _ := os.Getwd()
	return ExecuteWithOptions(ctx, client, action, rawJSON, ExecOptions{
		WorkspaceRoot: wd,
	})
}

// ExecuteWithOptions validates rawJSON against the action contract, applies
// ReadOnly / HolderPrefix / local .devcontainer scanning, invokes the daemon
// via client, and guarantees lease_token is never emitted in responses.
func ExecuteWithOptions(ctx context.Context, client contracts.EngineClient, action string, rawJSON json.RawMessage, opts ExecOptions) (any, error) {
	spec, ok := Lookup(action)
	if !ok {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unknown agent action %q", action)).
			WithHint("Use a supported snake_case agent action.")
	}
	if opts.ReadOnly && spec.Access != AccessRead {
		return nil, contracts.NewError(contracts.ErrHolderForbidden, fmt.Sprintf("action %q is disabled in read-only mode", action)).
			WithHint("Use read-only actions (read, glob, grep, diff, get, status, doctor, rescue_inspect) or run in read-write mode.")
	}
	if client == nil {
		return nil, contracts.NewError(contracts.ErrInternal, "engine client is nil")
	}
	if len(bytes.TrimSpace(rawJSON)) == 0 {
		rawJSON = json.RawMessage("{}")
	}

	holderPrefix := strings.Trim(strings.TrimSpace(opts.HolderPrefix), "/")

	switch action {
	case "profile_init":
		return executeProfileInit(ctx, client, opts, rawJSON)

	case "project_clone":
		var in projectCloneActionInput
		if err := decodeStrictJSON(rawJSON, &in); err != nil {
			return nil, err
		}
		if strings.TrimSpace(in.Repo) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "repo is required")
		}
		prof, creds, err := resolveProjectCloneProfile(ctx, client, opts, in)
		if err != nil {
			return nil, err
		}
		var out contracts.ProjectCloneResponse
		if err := client.Call(ctx, contracts.MethodProjectClone, contracts.ProjectCloneRequest{Repo: in.Repo, Profile: prof, Credentials: creds}, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "project_create":
		var req contracts.ProjectCreateRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.Name) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "name is required")
		}
		if holderPrefix != "" {
			req.Holder = ApplyHolderPrefix(holderPrefix, req.Holder)
		}
		var out contracts.ProjectCreateResponse
		if err := client.Call(ctx, contracts.MethodProjectCreate, req, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "project_sync":
		var req contracts.ProjectSyncRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.Name) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "name is required")
		}
		var out contracts.ProjectSyncResponse
		if err := client.Call(ctx, contracts.MethodProjectSync, req, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "set_remote":
		var req contracts.SetRemoteRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.Project) == "" || strings.TrimSpace(req.RemoteURL) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "project and remote_url are required")
		}
		var out contracts.SetRemoteResponse
		if err := client.Call(ctx, contracts.MethodSetRemote, req, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "init":
		var req contracts.InitRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.Project) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "project is required")
		}
		var err error
		if req.Profile, req.Credentials, err = LoadClientProfile(ctx, client, opts, req.Project, ""); err != nil {
			return nil, err
		}
		var out contracts.InitResponse
		if err := client.Call(ctx, contracts.MethodInit, req, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "doctor":
		var req contracts.DoctorRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		var loadErr error
		if strings.TrimSpace(req.Project) != "" {
			req.Profile, req.Credentials, loadErr = LoadClientProfile(ctx, client, opts, req.Project, "")
		} else if strings.TrimSpace(opts.WorkspaceRoot) != "" {
			req.Profile, req.Credentials, loadErr = loadWorkspaceProfile(opts.WorkspaceRoot, true)
		}
		if ee, ok := contracts.AsEngineError(loadErr); ok {
			req.ProfileLoadError = ee
		} else if loadErr != nil {
			req.ProfileLoadError = contracts.NewError(contracts.ErrInvalidArgument, loadErr.Error())
		}
		var out contracts.DoctorResponse
		if err := client.Call(ctx, contracts.MethodDoctor, req, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "status":
		var req struct {
			Project string `json:"project,omitempty"`
			SlotID  string `json:"slot_id,omitempty"`
		}
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		stProf, _, err := LoadClientProfile(ctx, client, opts, req.Project, "")
		if err != nil {
			return nil, err
		}
		var out contracts.PoolStatusV1
		if err := client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{Project: req.Project, Profile: stProf}, &out); err != nil {
			return nil, err
		}
		resp := projectSlotStatusForAgent(out)
		if slotFilter := strings.TrimSpace(req.SlotID); slotFilter != "" {
			filtered := make([]AgentSlotStatus, 0, 1)
			for _, sl := range resp.Slots {
				if sl.SlotID == slotFilter {
					filtered = append(filtered, sl)
				}
			}
			resp.Slots = filtered
		}
		return resp, nil

	case "acquire":
		var req contracts.AcquireRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		normConfigSource := contracts.ConfigSourceMode(strings.ToLower(strings.TrimSpace(string(req.ConfigSource))))
		switch normConfigSource {
		case "", contracts.ConfigSourceAuto, contracts.ConfigSourceLocal, contracts.ConfigSourceRemote:
			req.ConfigSource = normConfigSource
		default:
			return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid config_source %q (must be auto, local, or remote)", req.ConfigSource))
		}
		if holderPrefix != "" {
			req.Holder = ApplyHolderPrefix(holderPrefix, req.Holder)
		}
		if strings.TrimSpace(req.Holder) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "holder is required")
		}
		hasProject := strings.TrimSpace(req.Project) != ""
		resolvedClass, err := contracts.ResolveAcquireSlotClass(req.SlotClass, req.Ephemeral, hasProject)
		if err != nil {
			return nil, err
		}
		if req.TTLSec != nil {
			if *req.TTLSec < 0 {
				return nil, contracts.NewError(contracts.ErrInvalidArgument, "ttl_sec must be non-negative")
			}
			if resolvedClass != contracts.SlotClassDedicated {
				return nil, contracts.NewError(contracts.ErrInvalidArgument, "ttl_sec is only supported for dedicated slots")
			}
		}
		if resolvedClass == contracts.SlotClassDedicated && !opts.AllowDedicated {
			return nil, contracts.NewError(contracts.ErrHolderForbidden, "dedicated slots require --allow-dedicated on the MCP server").
				WithHint("Start 'ado mcp --allow-dedicated' on an authorized host MCP session to acquire dedicated slots.")
		}
		if req.BaseRef, err = contracts.ValidateGitBranchRef("base_ref", req.BaseRef); err != nil {
			return nil, err
		}
		if req, err = PrepareAcquireRequest(req, opts.WorkspaceRoot); err != nil {
			return nil, err
		}
		if req.Profile, req.Credentials, err = LoadClientProfile(ctx, client, opts, req.Project, ""); err != nil {
			return nil, err
		}
		var out contracts.AcquireResponse
		if err := client.Call(ctx, contracts.MethodAcquire, req, &out); err != nil {
			return nil, err
		}
		// Never expose lease_token to agent callers.
		out.LeaseToken = ""
		return out, nil

	case "resume":
		var req contracts.ResumeRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		if req.Operator {
			return nil, contracts.NewError(contracts.ErrHolderForbidden, "operator flag is forbidden in agent mode")
		}
		req.Operator = false
		if strings.TrimSpace(req.SlotID) == "" && strings.TrimSpace(req.Target) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "slot_id or target is required")
		}
		if req.TTLSec != nil && *req.TTLSec < 0 {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "ttl_sec must be non-negative")
		}
		target := strings.TrimSpace(req.SlotID)
		if target == "" {
			target = strings.TrimSpace(req.Target)
		}
		if holderPrefix != "" {
			if !req.Takeover {
				if err := verifyTargetSlotOwnershipIfLive(ctx, client, holderPrefix, target); err != nil {
					return nil, err
				}
			}
			req.Holder = ApplyHolderPrefix(holderPrefix, req.Holder)
		}
		var err error
		if req.Profile, req.Credentials, err = LoadClientProfile(ctx, client, opts, req.Project, target); err != nil {
			return nil, err
		}
		var out contracts.ResumeResponse
		if err := client.Call(ctx, contracts.MethodResume, req, &out); err != nil {
			return nil, err
		}
		// Never expose lease_token to agent callers.
		out.LeaseToken = ""
		return out, nil

	case "renew":
		var req contracts.RenewRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		if req.Operator {
			return nil, contracts.NewError(contracts.ErrHolderForbidden, "operator flag is forbidden in agent mode")
		}
		req.Operator = false
		if strings.TrimSpace(req.SlotID) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
		}
		if req.TTLSec != nil && *req.TTLSec < 0 {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "ttl_sec must be non-negative")
		}
		if holderPrefix != "" {
			if !req.Takeover {
				owner, err := verifySlotOwnership(ctx, client, holderPrefix, req.SlotID)
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(req.Holder) == "" {
					req.Holder = owner
				} else {
					req.Holder = ApplyHolderPrefix(holderPrefix, req.Holder)
				}
			} else if strings.TrimSpace(req.Holder) != "" {
				req.Holder = ApplyHolderPrefix(holderPrefix, req.Holder)
			}
		}
		var out contracts.RenewResponse
		if err := client.Call(ctx, contracts.MethodRenew, req, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "park":
		var req contracts.ParkRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		if req.Operator {
			return nil, contracts.NewError(contracts.ErrHolderForbidden, "operator flag is forbidden in agent mode")
		}
		req.Operator = false
		if strings.TrimSpace(req.SlotID) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
		}
		if holderPrefix != "" {
			if !req.Takeover {
				owner, err := verifySlotOwnership(ctx, client, holderPrefix, req.SlotID)
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(req.Holder) == "" {
					req.Holder = owner
				} else {
					req.Holder = ApplyHolderPrefix(holderPrefix, req.Holder)
				}
			} else if strings.TrimSpace(req.Holder) != "" {
				req.Holder = ApplyHolderPrefix(holderPrefix, req.Holder)
			}
		}
		var out contracts.ParkResponse
		if err := client.Call(ctx, contracts.MethodPark, req, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "release":
		var req contracts.ReleaseRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		if req.Operator {
			return nil, contracts.NewError(contracts.ErrHolderForbidden, "operator flag is forbidden in agent mode")
		}
		req.Operator = false
		if strings.TrimSpace(req.SlotID) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
		}
		if holderPrefix != "" {
			if !req.Takeover {
				owner, err := verifySlotOwnership(ctx, client, holderPrefix, req.SlotID)
				if err != nil {
					return nil, err
				}
				if strings.TrimSpace(req.Holder) == "" {
					req.Holder = owner
				} else {
					req.Holder = ApplyHolderPrefix(holderPrefix, req.Holder)
				}
			} else if strings.TrimSpace(req.Holder) != "" {
				req.Holder = ApplyHolderPrefix(holderPrefix, req.Holder)
			}
		}
		var out contracts.ReleaseResponse
		if err := client.Call(ctx, contracts.MethodRelease, req, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "read", "glob", "grep", "diff", "get", "write", "edit", "put":
		return executeFS(ctx, client, contracts.FSOperation(action), rawJSON, opts, holderPrefix)

	case "exec":
		var req contracts.ExecRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		if req.Operator {
			return nil, contracts.NewError(contracts.ErrHolderForbidden, "operator flag is forbidden in agent mode")
		}
		if strings.TrimSpace(req.LeaseToken) != "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "lease_token is not accepted in agent mode")
		}
		req.Operator = false
		req.LeaseToken = ""
		if strings.TrimSpace(req.SlotID) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
		}
		if len(req.Command) == 0 {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "command is required")
		}
		if holderPrefix != "" {
			if _, err := verifySlotOwnership(ctx, client, holderPrefix, req.SlotID); err != nil {
				return nil, err
			}
			if strings.TrimSpace(req.Holder) != "" {
				req.Holder = ApplyHolderPrefix(holderPrefix, req.Holder)
			}
		}
		var out contracts.ExecResponse
		if err := client.Call(ctx, contracts.MethodExec, req, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "rescue_inspect":
		var req contracts.RescueInspectRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.ArchiveID) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "archive_id is required")
		}
		var out contracts.RescueInspectResponse
		if err := client.Call(ctx, contracts.MethodRescueInspect, req, &out); err != nil {
			return nil, err
		}
		return out, nil

	case "rescue_annotate":
		var req contracts.RescueAnnotateRequest
		if err := decodeStrictJSON(rawJSON, &req); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.ArchiveID) == "" || strings.TrimSpace(req.Note) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "archive_id and note are required")
		}
		var out contracts.RescueMetadata
		if err := client.Call(ctx, contracts.MethodRescueAnnotate, req, &out); err != nil {
			return nil, err
		}
		return out, nil

	default:
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unsupported agent action %q", action))
	}
}

func executeFS(ctx context.Context, client contracts.EngineClient, op contracts.FSOperation, rawJSON json.RawMessage, opts ExecOptions, holderPrefix string) (any, error) {
	var req contracts.SlotFSRequest
	if err := decodeStrictJSON(rawJSON, &req); err != nil {
		return nil, err
	}
	if req.Operator {
		return nil, contracts.NewError(contracts.ErrHolderForbidden, "operator flag is forbidden in agent mode")
	}
	req.Operator = false
	req.Op = op

	if strings.TrimSpace(req.SlotID) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
	}
	if strings.TrimSpace(req.Ref) != "" {
		switch op {
		case contracts.FSOpRead, contracts.FSOpGlob, contracts.FSOpGrep, contracts.FSOpDiff:
		default:
			return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("ref is not supported for %s", op))
		}
		if strings.TrimSpace(req.SlotID) != "@main" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "ref is only supported when slot_id is '@main'")
		}
		ref, err := contracts.ValidateGitBranchRef("ref", req.Ref)
		if err != nil {
			return nil, err
		}
		req.Ref = ref
	}

	switch op {
	case contracts.FSOpRead, contracts.FSOpGet:
		if strings.TrimSpace(req.Path) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "path is required")
		}
	case contracts.FSOpGlob, contracts.FSOpGrep:
		if strings.TrimSpace(req.Pattern) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "pattern is required")
		}
	case contracts.FSOpWrite:
		if strings.TrimSpace(req.Path) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "path is required")
		}
	case contracts.FSOpEdit:
		if strings.TrimSpace(req.Path) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "path is required")
		}
		if strings.TrimSpace(req.ExpectedSHA256) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "expected_sha256 is required")
		}
		if len(req.Edits) == 0 && req.EditTarget == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "target or edits is required")
		}
	case contracts.FSOpPut:
		if strings.TrimSpace(req.Path) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "path is required")
		}
		if strings.TrimSpace(req.DataBase64) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "data_base64 is required")
		}
	}

	if holderPrefix != "" && isMutatingFSOp(op) && req.SlotID != "@main" {
		if _, err := verifySlotOwnership(ctx, client, holderPrefix, req.SlotID); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(req.SlotID) == "@main" {
		var err error
		if req.Profile, req.Credentials, err = LoadClientProfile(ctx, client, opts, req.Project, ""); err != nil {
			return nil, err
		}
	}

	var out contracts.SlotFSResponse
	if err := client.Call(ctx, contracts.MethodFS, req, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func isMutatingFSOp(op contracts.FSOperation) bool {
	switch op {
	case contracts.FSOpWrite, contracts.FSOpEdit, contracts.FSOpPut:
		return true
	default:
		return false
	}
}

func decodeStrictJSON(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return contracts.WrapError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid action arguments: %v", err), err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return contracts.NewError(contracts.ErrInvalidArgument, "invalid action arguments: trailing JSON content")
	}
	return nil
}

func projectSlotStatusForAgent(in contracts.PoolStatusV1) AgentStatusResponse {
	slots := make([]AgentSlotStatus, 0, len(in.Slots))
	for _, sl := range in.Slots {
		slots = append(slots, AgentSlotStatus{
			SlotID:         sl.SlotID,
			ProjectKey:     sl.ProjectKey,
			ProjectLabel:   sl.ProjectLabel,
			RepoRoot:       sl.RepoRoot,
			State:          sl.State,
			Holder:         sl.Holder,
			SessionSHA256:  sl.SessionSHA256,
			Ephemeral:      sl.Ephemeral,
			CreatedAt:      sl.CreatedAt,
			LastActivityAt: sl.LastActivityAt,
			LeaseAgeSec:    sl.LeaseAgeSec,
			Branch:         sl.Branch,
			Branches:       sl.Branches,
			ForwardPorts:   sl.ForwardPorts,
			AllowedHosts:   sl.AllowedHosts,
			Repos:          sl.Repos,
		})
	}
	projects := in.Projects
	if projects == nil {
		projects = []contracts.ProjectTelemetryV1{}
	}
	return AgentStatusResponse{
		Version:  in.Version,
		Paused:   in.Paused,
		Slots:    slots,
		Projects: projects,
	}
}

func verifySlotOwnership(ctx context.Context, client contracts.EngineClient, holderPrefix, slotID string) (string, error) {
	if strings.TrimSpace(slotID) == "" {
		return "", contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
	}
	var pool contracts.PoolStatusV1
	if err := client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{}, &pool); err != nil {
		return "", err
	}
	for _, sl := range pool.Slots {
		if sl.SlotID == slotID {
			if !HolderMatchesPrefix(sl.Holder, holderPrefix) {
				return "", contracts.NewError(contracts.ErrHolderForbidden,
					fmt.Sprintf("slot %q is owned by holder %q, outside holder prefix %q", slotID, sl.Holder, holderPrefix)).
					WithHint("Only operate on slots owned by your holder prefix or acquire a new slot.")
			}
			return sl.Holder, nil
		}
	}
	return "", contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q was not found", slotID)).
		WithHint("Call status to list live slots.")
}

func verifyTargetSlotOwnershipIfLive(ctx context.Context, client contracts.EngineClient, holderPrefix, target string) error {
	if strings.TrimSpace(target) == "" {
		return nil
	}
	var pool contracts.PoolStatusV1
	if err := client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{}, &pool); err != nil {
		return err
	}
	for _, sl := range pool.Slots {
		if sl.SlotID == target {
			if !HolderMatchesPrefix(sl.Holder, holderPrefix) {
				return contracts.NewError(contracts.ErrHolderForbidden,
					fmt.Sprintf("slot %q is owned by holder %q, outside holder prefix %q", target, sl.Holder, holderPrefix)).
					WithHint("Acquire a new slot under your own holder prefix instead of resuming another holder's slot.")
			}
			return nil
		}
	}
	return nil
}

// ApplyHolderPrefix prefixes holder with prefix if not already prefixed.
func ApplyHolderPrefix(prefix, holder string) string {
	p := strings.Trim(strings.TrimSpace(prefix), "/")
	h := strings.Trim(strings.TrimSpace(holder), "/")
	if p == "" {
		return h
	}
	if h == "" {
		return p
	}
	if h == p || strings.HasPrefix(h, p+"/") {
		return h
	}
	return p + "/" + h
}

// HolderMatchesPrefix reports whether holder equals prefix or is a child under prefix/.
func HolderMatchesPrefix(holder, prefix string) bool {
	p := strings.Trim(strings.TrimSpace(prefix), "/")
	if p == "" {
		return true
	}
	return holder == p || strings.HasPrefix(holder, p+"/")
}
