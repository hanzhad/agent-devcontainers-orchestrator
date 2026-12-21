package slotfs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	defaultMaxBytes     int64 = 1024 * 1024
	defaultMaxPutBytes  int64 = 16 * 1024 * 1024
	defaultMaxMatches         = 500
	maxSymlinkHops            = 16
	defaultGrepMaxBytes int64 = 4 * 1024 * 1024
)

// CommandRunner executes external docker/helper commands with optional stdin.
type CommandRunner interface {
	Run(ctx context.Context, stdin []byte, name string, args ...string) (stdout, stderr string, err error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

// Config configures the helper-container SlotFS Manager.
type Config struct {
	EngineImage       string
	DockerBin         string
	ProjectsRoot      string
	LeaseLookup       func(slotID string) (*contracts.LeaseRecord, bool)
	AuthorizeMutation func(slotID, sessionID string, operator bool) error
	TouchActivity     func(slotID string)
	ProjectResolver   contracts.ProjectManager
	Runner            CommandRunner
}

type dockerMount struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
}

// Manager implements contracts.SlotFS by running file ops inside --rm --network none helper containers.
type Manager struct {
	cfg Config

	mountsMu     sync.Mutex
	cachedMounts []dockerMount
	mountsLoaded bool
}

// New constructs a SlotFS Manager.
func New(cfg Config) *Manager {
	if cfg.DockerBin == "" {
		cfg.DockerBin = "docker"
	}
	if cfg.EngineImage == "" {
		cfg.EngineImage = "devcontainer-orchestrator:local"
	}
	if cfg.Runner == nil {
		cfg.Runner = execRunner{}
	}
	return &Manager{cfg: cfg}
}

type helperInput struct {
	Root   string                  `json:"root,omitempty"`
	Req    contracts.SlotFSRequest `json:"req"`
	Repos  []contracts.RepoStatus  `json:"repos,omitempty"`
	IsMain bool                    `json:"is_main,omitempty"`
}

type helperOutput struct {
	Resp  *contracts.SlotFSResponse `json:"resp,omitempty"`
	Error *contracts.EngineError    `json:"error,omitempty"`
}

func clearSlotFSCredentials(creds *contracts.EphemeralCredentials) {
	if creds != nil {
		*creds = contracts.EphemeralCredentials{}
	}
}

// Execute validates slot/target permissions and executes the requested SlotFS operation in a helper container.
func (m *Manager) Execute(ctx context.Context, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	callerCreds := req.Credentials
	defer clearSlotFSCredentials(callerCreds)
	req.Credentials = nil

	if req.SlotID == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "slot_id (slot_id or @main) is required")
	}
	if !isValidOp(req.Op) {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unsupported slotfs op %q", req.Op))
	}

	mutating := isMutatingOp(req.Op)
	var mountSrc string
	helperRoot := "/workspaces"
	mountMode := "ro"
	var repos []contracts.RepoStatus
	var isMain bool

	if req.SlotID == "@main" {
		if mutating {
			return nil, contracts.NewError(contracts.ErrReadOnlyRepo, "cannot modify @main; acquire an isolated slot to edit files").
				WithHint("Run acquire to create or lease an active slot before writing.")
		}
		isMain = true
		if m.cfg.ProjectResolver == nil {
			return nil, contracts.NewError(contracts.ErrInternal, "project resolver is not configured")
		}
		if strings.TrimSpace(req.Project) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "project is required when targeting @main")
		}
		var (
			id  *contracts.ProjectIdentity
			err error
		)
		prof, creds := req.Profile, callerCreds
		if prof == nil {
			prof, creds = contracts.ProfileAuthFromContext(ctx)
		}
		if prof != nil {
			if err = contracts.ValidateProjectProfile(prof); err != nil {
				return nil, err
			}
			mainCtx := contracts.WithProfileAuth(ctx, prof, creds)
			if cloner, ok := m.cfg.ProjectResolver.(contracts.ProjectCloner); ok {
				id, err = cloner.EnsureRepo(mainCtx, req.Project, "")
			} else {
				id, err = m.cfg.ProjectResolver.ResolveIdentity(mainCtx, req.Project)
			}
		} else {
			id, err = m.cfg.ProjectResolver.ResolveIdentity(ctx, req.Project)
			if err == nil {
				if cloner, ok := m.cfg.ProjectResolver.(contracts.ProjectCloner); ok {
					id, err = cloner.EnsureRepo(ctx, req.Project, "")
				}
			} else if contracts.IsCode(err, contracts.ErrProjectNotFound) {
				if legacy, ok := m.cfg.ProjectResolver.(interface {
					HasTransitionalRemoteAuth(context.Context, string) bool
				}); ok && legacy.HasTransitionalRemoteAuth(ctx, req.Project) {
					if cloner, cOK := m.cfg.ProjectResolver.(contracts.ProjectCloner); cOK {
						id, err = cloner.EnsureRepo(ctx, req.Project, "")
					}
				} else {
					err = contracts.NewError(contracts.ErrIdentityMissing, "identity profile is required to clone @main repository").
						WithHint("Configure .devcontainer/agent-devcontainer/profile.json with 'profile init'.")
				}
			}
		}
		if err != nil {
			return nil, mapAuthLockedToRAMLocked(err)
		}
		mountSrc, helperRoot = m.resolveMainMount(ctx, id.CanonicalRoot)
	} else {
		if m.cfg.LeaseLookup == nil {
			return nil, contracts.NewError(contracts.ErrInternal, "lease lookup is not configured")
		}
		lease, ok := m.cfg.LeaseLookup(req.SlotID)
		if !ok || lease == nil {
			return nil, contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q was not found", req.SlotID)).
				WithHint("Run status to list active or parked slots.")
		}
		allowParked := req.Op == contracts.FSOpLog || req.Op == contracts.FSOpCompare
		if lease.State != contracts.SlotStateActive && !(allowParked && lease.State == contracts.SlotStateParked) {
			return nil, contracts.NewError(contracts.ErrInvalidState, fmt.Sprintf("slot %q is in state %q; must be active", req.SlotID, lease.State)).
				WithHint("Resume or acquire an active slot before running slotfs operations.")
		}
		if mutating {
			if m.cfg.AuthorizeMutation != nil {
				if err := m.cfg.AuthorizeMutation(req.SlotID, req.SessionID, req.Operator); err != nil {
					return nil, err
				}
			} else if !req.Operator && lease.SessionSHA256 != "" {
				callerHash := hashSessionID(req.SessionID)
				if callerHash == "" || !constantTimeHexEqual(callerHash, lease.SessionSHA256) {
					return nil, contracts.NewError(contracts.ErrForeignSession, fmt.Sprintf("slot %q is owned by another session", req.SlotID))
				}
			}
		}
		if lease.State == contracts.SlotStateActive && m.cfg.TouchActivity != nil {
			m.cfg.TouchActivity(req.SlotID)
		}
		mountSrc = lease.WorkspaceVolume
		if mountSrc == "" {
			return nil, contracts.NewError(contracts.ErrInternal, fmt.Sprintf("slot %q has no workspace volume configured", req.SlotID))
		}
		repos = lease.Repos
		if mutating {
			mountMode = "rw"
		}
	}

	in := helperInput{
		Root:   helperRoot,
		Req:    req,
		Repos:  repos,
		IsMain: isMain,
	}
	payload, err := json.Marshal(in)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "marshal slotfs helper input", err)
	}

	args := []string{
		"run", "--rm", "-i",
		"--network", "none",
		"-v", fmt.Sprintf("%s:/workspaces:%s", mountSrc, mountMode),
		m.cfg.EngineImage,
		"slotfs-helper", "--root", helperRoot,
	}

	stdout, stderr, runErr := m.cfg.Runner.Run(ctx, payload, m.cfg.DockerBin, args...)
	var out helperOutput
	if strings.TrimSpace(stdout) != "" {
		if uErr := json.Unmarshal([]byte(stdout), &out); uErr == nil {
			if out.Error != nil {
				return nil, out.Error
			}
			if out.Resp != nil {
				return out.Resp, nil
			}
		}
	}
	if runErr != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("slotfs helper container failed: %s", strings.TrimSpace(stderr)), runErr)
	}
	return nil, contracts.NewError(contracts.ErrInternal, "slotfs helper returned empty output")
}

var (
	mountinfoContainerIDRe = regexp.MustCompile(`/containers/([0-9a-f]{12,64})/`)
	cgroupContainerIDRe    = regexp.MustCompile(`(?:docker[-/]|containers/|cri-containerd[-/])([0-9a-f]{12,64})(?:\.scope|/|$)`)
)

func (m *Manager) resolveMainMount(ctx context.Context, canonicalRoot string) (string, string) {
	mounts := m.selfMounts(ctx)
	if len(mounts) == 0 {
		return canonicalRoot, "/workspaces"
	}
	return translateMainMount(canonicalRoot, mounts)
}

func (m *Manager) selfMounts(ctx context.Context) []dockerMount {
	if m.cfg.Runner == nil {
		return nil
	}
	m.mountsMu.Lock()
	if m.mountsLoaded {
		mounts := append([]dockerMount(nil), m.cachedMounts...)
		m.mountsMu.Unlock()
		return mounts
	}
	m.mountsMu.Unlock()

	for _, cand := range selfContainerCandidates() {
		stdout, _, err := m.cfg.Runner.Run(ctx, nil, m.cfg.DockerBin, "inspect", "--format", "{{json .Mounts}}", cand)
		if err != nil {
			continue
		}
		trimmed := strings.TrimSpace(stdout)
		if trimmed == "" {
			continue
		}
		var parsed []dockerMount
		if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
			continue
		}
		m.mountsMu.Lock()
		m.cachedMounts = append([]dockerMount(nil), parsed...)
		m.mountsLoaded = true
		m.mountsMu.Unlock()
		return parsed
	}
	return nil
}

func selfContainerCandidates() []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}

	if h, err := os.Hostname(); err == nil {
		add(h)
	}
	add(os.Getenv("DEVCONTAINER_ORCHESTRATOR_CONTAINER"))

	if data, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
		for _, match := range mountinfoContainerIDRe.FindAllStringSubmatch(string(data), -1) {
			if len(match) > 1 {
				add(match[1])
			}
		}
	}
	if data, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		for _, match := range cgroupContainerIDRe.FindAllStringSubmatch(string(data), -1) {
			if len(match) > 1 {
				add(match[1])
			}
		}
	}
	return out
}

func translateMainMount(canonicalRoot string, mounts []dockerMount) (mountSrc string, helperRoot string) {
	normRoot := path.Clean(strings.ReplaceAll(strings.TrimSpace(canonicalRoot), "\\", "/"))
	bestLen := -1
	var bestMount dockerMount
	var bestRel string

	for _, mt := range mounts {
		dest := strings.TrimSpace(mt.Destination)
		if dest == "" {
			continue
		}
		if (mt.Type != "bind" || strings.TrimSpace(mt.Source) == "") &&
			(mt.Type != "volume" || strings.TrimSpace(mt.Name) == "") {
			continue
		}
		normDest := path.Clean(strings.ReplaceAll(dest, "\\", "/"))
		var rel string
		switch {
		case normDest == "/":
			if normRoot == "/" {
				rel = "."
			} else if strings.HasPrefix(normRoot, "/") {
				rel = strings.TrimPrefix(normRoot, "/")
			} else {
				continue
			}
		case normRoot == normDest:
			rel = "."
		case strings.HasPrefix(normRoot, normDest+"/"):
			rel = strings.TrimPrefix(normRoot, normDest+"/")
		default:
			continue
		}
		if len(normDest) > bestLen {
			bestLen = len(normDest)
			bestMount = mt
			bestRel = rel
		}
	}

	if bestLen < 0 {
		return canonicalRoot, "/workspaces"
	}

	switch bestMount.Type {
	case "bind":
		src := strings.TrimSpace(bestMount.Source)
		if bestRel == "." || bestRel == "" {
			return src, "/workspaces"
		}
		if strings.HasPrefix(src, "/") {
			return path.Join(src, bestRel), "/workspaces"
		}
		return filepath.Join(src, filepath.FromSlash(bestRel)), "/workspaces"
	case "volume":
		name := strings.TrimSpace(bestMount.Name)
		if bestRel == "." || bestRel == "" {
			return name, "/workspaces"
		}
		return name, path.Join("/workspaces", bestRel)
	default:
		return canonicalRoot, "/workspaces"
	}
}

// RunHelper is the entrypoint invoked inside `devcontainer-orchestrator slotfs-helper`.
func RunHelper(ctx context.Context, args []string) error {
	fsFlags := flag.NewFlagSet("slotfs-helper", flag.ContinueOnError)
	fsFlags.SetOutput(io.Discard)
	rootFlag := fsFlags.String("root", "/workspaces", "workspace root directory")
	if err := fsFlags.Parse(args); err != nil {
		return contracts.WrapError(contracts.ErrInvalidArgument, "parse slotfs-helper flags", err)
	}

	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		return contracts.WrapError(contracts.ErrInvalidArgument, "read helper stdin", err)
	}
	var in helperInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return contracts.WrapError(contracts.ErrInvalidArgument, "decode helper input JSON", err)
	}
	root := in.Root
	if root == "" {
		root = *rootFlag
	}

	resp, opErr := RunOpOnRoot(ctx, root, in.Req, in.Repos)
	out := helperOutput{Resp: resp}
	if opErr != nil {
		if ee, ok := contracts.AsEngineError(opErr); ok {
			out.Error = ee
		} else {
			out.Error = contracts.WrapError(contracts.ErrInternal, opErr.Error(), opErr)
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, "marshal helper output", err)
	}
	_, err = os.Stdout.Write(append(encoded, '\n'))
	return err
}

// RunOpOnRoot executes a single SlotFS operation directly against rootDir with O_NOFOLLOW safety checks.
func RunOpOnRoot(ctx context.Context, rootDir string, req contracts.SlotFSRequest, repos []contracts.RepoStatus) (*contracts.SlotFSResponse, error) {
	if !isValidOp(req.Op) {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unsupported slotfs op %q", req.Op))
	}
	if req.SlotID == "@main" && isMutatingOp(req.Op) {
		return nil, contracts.NewError(contracts.ErrReadOnlyRepo, "cannot modify @main; acquire an isolated slot to edit files")
	}

	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "resolve root path", err)
	}
	canonRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInvalidArgument, "canonicalize workspace root", err)
	}

	switch req.Op {
	case contracts.FSOpRead:
		return opRead(canonRoot, req)
	case contracts.FSOpWrite:
		return opWrite(canonRoot, req, repos)
	case contracts.FSOpEdit:
		return opEdit(canonRoot, req, repos)
	case contracts.FSOpPut:
		return opPut(canonRoot, req, repos)
	case contracts.FSOpGet:
		return opGet(canonRoot, req)
	case contracts.FSOpGrep:
		return opGrep(canonRoot, req)
	case contracts.FSOpGlob:
		return opGlob(canonRoot, req)
	case contracts.FSOpDiff:
		return opDiff(ctx, canonRoot, req, repos)
	case contracts.FSOpLog:
		return opLog(ctx, canonRoot, req, repos)
	case contracts.FSOpCompare:
		return opCompare(ctx, canonRoot, req, repos)
	default:
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unsupported op %q", req.Op))
	}
}

func opRead(canonRoot string, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	if strings.TrimSpace(req.Path) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "path is required for read")
	}
	f, rel, err := openFileReadSafe(canonRoot, req.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "read file", err)
	}
	fullHash := sha256Hex(data)
	outText := string(data)

	if req.StartLine > 0 || req.EndLine > 0 {
		outText = sliceLines(outText, req.StartLine, req.EndLine)
	}

	maxB := req.MaxBytes
	if maxB <= 0 {
		maxB = defaultMaxBytes
	}
	truncated := false
	if int64(len(outText)) > maxB {
		outText = outText[:maxB]
		truncated = true
	}

	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Path:      rel,
		Content:   outText,
		SHA256:    fullHash,
		SizeBytes: int64(len(data)),
		Truncated: truncated,
	}, nil
}

func opWrite(canonRoot string, req contracts.SlotFSRequest, repos []contracts.RepoStatus) (*contracts.SlotFSResponse, error) {
	if strings.TrimSpace(req.Path) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "path is required for write")
	}
	if err := checkWriteAllowed(req.Path, repos); err != nil {
		return nil, err
	}
	data := []byte(req.Content)
	f, rel, err := openFileWriteSafe(canonRoot, req.Path, repos)
	if err != nil {
		return nil, err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "write file", writeErr)
	}
	if closeErr != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "close file", closeErr)
	}

	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Path:      rel,
		SHA256:    sha256Hex(data),
		SizeBytes: int64(len(data)),
	}, nil
}

func opEdit(canonRoot string, req contracts.SlotFSRequest, repos []contracts.RepoStatus) (*contracts.SlotFSResponse, error) {
	if strings.TrimSpace(req.Path) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "path is required for edit")
	}
	if strings.TrimSpace(req.ExpectedSHA256) == "" {
		return nil, contracts.NewError(contracts.ErrCASMismatch, "expected_sha256 is required for CAS edit").
			WithHint("Call read first to obtain the current file sha256.")
	}
	if len(req.Edits) > 0 && (req.EditTarget != "" || req.Replacement != "") {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "specify either target/replacement or edits, not both")
	}
	var edits []contracts.SlotFSEdit
	if len(req.Edits) > 0 {
		edits = req.Edits
	} else if req.EditTarget != "" {
		edits = []contracts.SlotFSEdit{{Target: req.EditTarget, Replacement: req.Replacement}}
	} else {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "target or edits is required for edit")
	}
	for i, ed := range edits {
		if ed.Target == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("edits[%d].target cannot be empty", i))
		}
	}
	if err := checkWriteAllowed(req.Path, repos); err != nil {
		return nil, err
	}

	rf, rel, err := openFileReadSafe(canonRoot, req.Path)
	if err != nil {
		return nil, err
	}
	raw, readErr := io.ReadAll(rf)
	_ = rf.Close()
	if readErr != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "read file for edit", readErr)
	}

	currentHash := sha256Hex(raw)
	if !strings.EqualFold(currentHash, strings.TrimSpace(req.ExpectedSHA256)) {
		return nil, contracts.NewError(contracts.ErrCASMismatch,
			fmt.Sprintf("file %q changed on disk (expected %s, actual %s)", rel, req.ExpectedSHA256, currentHash)).
			WithHint("Re-read the file with read and retry with the updated sha256.")
	}

	// Apply all edits atomically in memory; if any edit fails, nothing is written to disk.
	working := string(raw)
	for i, ed := range edits {
		count := strings.Count(working, ed.Target)
		if count == 0 {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("edit[%d] target not found in %q", i, rel)).
				WithHint("Verify exact whitespace and indentation using read.")
		}
		if count > 1 {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("edit[%d] target matched %d locations in %q; provide more surrounding context", i, count, rel))
		}
		working = strings.Replace(working, ed.Target, ed.Replacement, 1)
	}

	updatedBytes := []byte(working)

	wf, _, err := openFileWriteSafe(canonRoot, rel, repos)
	if err != nil {
		return nil, err
	}
	_, writeErr := wf.Write(updatedBytes)
	closeErr := wf.Close()
	if writeErr != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "write edited file", writeErr)
	}
	if closeErr != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "close edited file", closeErr)
	}

	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Path:      rel,
		SHA256:    sha256Hex(updatedBytes),
		SizeBytes: int64(len(updatedBytes)),
	}, nil
}

func opPut(canonRoot string, req contracts.SlotFSRequest, repos []contracts.RepoStatus) (*contracts.SlotFSResponse, error) {
	if strings.TrimSpace(req.Path) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "path is required for put")
	}
	if err := checkWriteAllowed(req.Path, repos); err != nil {
		return nil, err
	}
	data, err := base64.StdEncoding.DecodeString(req.DataBase64)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInvalidArgument, "invalid data_base64 payload", err)
	}
	maxB := req.MaxBytes
	if maxB <= 0 {
		maxB = defaultMaxPutBytes
	}
	if int64(len(data)) > maxB {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("payload size %d exceeds limit %d bytes", len(data), maxB))
	}

	f, rel, err := openFileWriteSafe(canonRoot, req.Path, repos)
	if err != nil {
		return nil, err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "write binary file", writeErr)
	}
	if closeErr != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "close binary file", closeErr)
	}

	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Path:      rel,
		SHA256:    sha256Hex(data),
		SizeBytes: int64(len(data)),
	}, nil
}

func opGet(canonRoot string, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	if strings.TrimSpace(req.Path) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "path is required for get")
	}
	f, rel, err := openFileReadSafe(canonRoot, req.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "read binary file", err)
	}
	fullHash := sha256Hex(data)
	maxB := req.MaxBytes
	if maxB <= 0 {
		maxB = defaultMaxPutBytes
	}
	truncated := false
	outData := data
	if int64(len(outData)) > maxB {
		outData = outData[:maxB]
		truncated = true
	}

	return &contracts.SlotFSResponse{
		Target:     req.SlotID,
		Path:       rel,
		DataBase64: base64.StdEncoding.EncodeToString(outData),
		SHA256:     fullHash,
		SizeBytes:  int64(len(data)),
		Truncated:  truncated,
	}, nil
}

func opGrep(canonRoot string, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	if req.Pattern == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "pattern is required for grep")
	}
	re, err := regexp.Compile(req.Pattern)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInvalidArgument, "invalid grep regex pattern", err)
	}

	sub := req.Subdir
	if sub == "" {
		sub = req.Path
	}

	var walkRoot, baseRel string
	trimmed := strings.TrimSpace(sub)
	if trimmed == "" || trimmed == "." {
		walkRoot = canonRoot
	} else {
		f, rel, openErr := openFileReadSafe(canonRoot, trimmed)
		if openErr != nil {
			return nil, openErr
		}
		info, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return nil, contracts.WrapError(contracts.ErrInternal, "stat grep target", statErr)
		}
		if hasHiddenMetadataSegment(rel) {
			_ = f.Close()
			return &contracts.SlotFSResponse{Target: req.SlotID}, nil
		}
		if !info.IsDir() {
			defer f.Close()
			if !info.Mode().IsRegular() || info.Size() > defaultGrepMaxBytes {
				return &contracts.SlotFSResponse{Target: req.SlotID}, nil
			}
			var matches []string
			truncated := grepOpenFile(f, filepath.ToSlash(rel), re, &matches)
			return &contracts.SlotFSResponse{
				Target:    req.SlotID,
				Matches:   matches,
				Truncated: truncated,
			}, nil
		}
		_ = f.Close()
		walkRoot = filepath.Join(canonRoot, filepath.FromSlash(rel))
		baseRel = rel
	}
	if hasHiddenMetadataSegment(baseRel) {
		return &contracts.SlotFSResponse{Target: req.SlotID}, nil
	}

	var matches []string
	truncated := false
	walkErr := filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return nil
		}
		if isHiddenMetadataName(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, iErr := d.Info()
		if iErr != nil || info.Size() > defaultGrepMaxBytes {
			return nil
		}
		rel, rErr := filepath.Rel(canonRoot, p)
		if rErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)

		f, fErr := os.Open(p)
		if fErr != nil {
			return nil
		}
		hitLimit := grepOpenFile(f, rel, re, &matches)
		_ = f.Close()
		if hitLimit {
			truncated = true
			return fs.SkipAll
		}
		return nil
	})
	if walkErr != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "grep walk failed", walkErr)
	}

	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Matches:   matches,
		Truncated: truncated,
	}, nil
}

func grepOpenFile(f *os.File, rel string, re *regexp.Regexp, matches *[]string) bool {
	head := make([]byte, 512)
	n, _ := f.Read(head)
	if bytes.IndexByte(head[:n], 0) >= 0 {
		return false // skip binary files
	}
	if _, sErr := f.Seek(0, io.SeekStart); sErr != nil {
		return false
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		if re.MatchString(line) {
			*matches = append(*matches, fmt.Sprintf("%s:%d:%s", rel, lineNo, line))
			if len(*matches) >= defaultMaxMatches {
				return true
			}
		}
	}
	return false
}

func opGlob(canonRoot string, req contracts.SlotFSRequest) (*contracts.SlotFSResponse, error) {
	if strings.TrimSpace(req.Pattern) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "pattern is required for glob")
	}
	walkRoot, baseRel, err := resolveSafeDirPath(canonRoot, req.Subdir)
	if err != nil {
		return nil, err
	}
	if hasHiddenMetadataSegment(baseRel) {
		return &contracts.SlotFSResponse{Target: req.SlotID}, nil
	}

	pattern := strings.TrimPrefix(path.Clean(strings.ReplaceAll(req.Pattern, "\\", "/")), "./")
	var matches []string
	truncated := false
	walkErr := filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return nil
		}
		if isHiddenMetadataName(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		relFromWalk, rErr := filepath.Rel(walkRoot, p)
		if rErr != nil {
			return nil
		}
		relFromWalk = filepath.ToSlash(relFromWalk)
		if globMatch(pattern, relFromWalk) {
			fullRel := relFromWalk
			if baseRel != "" && baseRel != "." {
				fullRel = path.Join(baseRel, relFromWalk)
			}
			matches = append(matches, fullRel)
			if len(matches) >= defaultMaxMatches {
				truncated = true
				return fs.SkipAll
			}
		}
		return nil
	})
	if walkErr != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "glob walk failed", walkErr)
	}
	sort.Strings(matches)

	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Matches:   matches,
		Truncated: truncated,
	}, nil
}

func resolveGitRepoDirs(canonRoot, subdir string, repos []contracts.RepoStatus) ([]string, error) {
	if strings.TrimSpace(subdir) != "" {
		targetDir, _, err := resolveSafeDirPath(canonRoot, subdir)
		if err != nil {
			return nil, err
		}
		return []string{targetDir}, nil
	}
	if dirExists(filepath.Join(canonRoot, ".git")) {
		return []string{canonRoot}, nil
	}
	if len(repos) > 0 {
		var dirs []string
		for _, r := range repos {
			rel := normalizeRepoRel(r)
			if rel != "" {
				candidate := filepath.Join(canonRoot, filepath.FromSlash(rel))
				if dirExists(filepath.Join(candidate, ".git")) {
					dirs = append(dirs, candidate)
				}
			}
		}
		if len(dirs) > 0 {
			return dirs, nil
		}
	}
	return []string{canonRoot}, nil
}

func validateGitRef(field, raw string) error {
	if raw == "" {
		return nil
	}
	if strings.HasPrefix(raw, "-") {
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("%s %q cannot start with '-'", field, raw))
	}
	for _, r := range raw {
		if r == 0 || unicode.IsSpace(r) || unicode.IsControl(r) {
			return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("%s contains invalid whitespace or control characters", field))
		}
	}
	return nil
}

func opDiff(ctx context.Context, canonRoot string, req contracts.SlotFSRequest, repos []contracts.RepoStatus) (*contracts.SlotFSResponse, error) {
	diffDirs, err := resolveGitRepoDirs(canonRoot, req.Subdir, repos)
	if err != nil {
		return nil, err
	}

	var combined strings.Builder
	for _, dir := range diffDirs {
		cmd := exec.CommandContext(ctx, "git",
			"-c", "safe.directory=*",
			"-c", "core.hooksPath=/dev/null",
			"-c", "core.fsmonitor=false",
			"-C", dir,
			"diff",
		)
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("git diff failed in %s: %s", dir, strings.TrimSpace(errBuf.String())), err)
		}
		if outBuf.Len() > 0 {
			if len(diffDirs) > 1 {
				relDir, _ := filepath.Rel(canonRoot, dir)
				combined.WriteString(fmt.Sprintf("=== %s ===\n", filepath.ToSlash(relDir)))
			}
			combined.Write(outBuf.Bytes())
		}
	}

	diffText := combined.String()
	maxB := req.MaxBytes
	if maxB <= 0 {
		maxB = defaultMaxBytes
	}
	truncated := false
	if int64(len(diffText)) > maxB {
		diffText = diffText[:maxB]
		truncated = true
	}

	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Path:      req.Subdir,
		Diff:      diffText,
		Truncated: truncated,
	}, nil
}

func opLog(ctx context.Context, canonRoot string, req contracts.SlotFSRequest, repos []contracts.RepoStatus) (*contracts.SlotFSResponse, error) {
	if err := validateGitRef("base_ref", req.BaseRef); err != nil {
		return nil, err
	}
	dirs, err := resolveGitRepoDirs(canonRoot, req.Subdir, repos)
	if err != nil {
		return nil, err
	}
	dir := dirs[0]

	rev := "HEAD"
	if req.BaseRef != "" {
		rev = req.BaseRef + "..HEAD"
	}

	cmd := exec.CommandContext(ctx, "git",
		"-c", "safe.directory=*",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-C", dir,
		"log", "--reverse", "--format=%x1e%H%x1f%P%x1f%B", rev, "--",
	)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("git log failed in %s: %s", dir, strings.TrimSpace(errBuf.String())), err)
	}

	var commits []contracts.CommitInfo
	for _, rec := range strings.Split(outBuf.String(), "\x1e") {
		if rec == "" {
			continue
		}
		parts := strings.SplitN(rec, "\x1f", 3)
		if len(parts) < 3 {
			continue
		}
		sha := strings.TrimSpace(parts[0])
		if sha == "" {
			continue
		}
		commits = append(commits, contracts.CommitInfo{
			SHA:     sha,
			Parents: strings.Fields(parts[1]),
			Message: strings.TrimRight(parts[2], "\r\n"),
		})
	}

	return &contracts.SlotFSResponse{
		Target:  req.SlotID,
		Path:    req.Subdir,
		Commits: commits,
	}, nil
}

func opCompare(ctx context.Context, canonRoot string, req contracts.SlotFSRequest, repos []contracts.RepoStatus) (*contracts.SlotFSResponse, error) {
	if req.BaseOID == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "base_oid is required for compare")
	}
	if req.HeadOID == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "head_oid is required for compare")
	}
	if err := validateGitRef("base_oid", req.BaseOID); err != nil {
		return nil, err
	}
	if err := validateGitRef("head_oid", req.HeadOID); err != nil {
		return nil, err
	}

	dirs, err := resolveGitRepoDirs(canonRoot, req.Subdir, repos)
	if err != nil {
		return nil, err
	}
	dir := dirs[0]

	cmd := exec.CommandContext(ctx, "git",
		"-c", "safe.directory=*",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-C", dir,
		"diff", "-M", "--no-color", "--no-ext-diff", req.BaseOID, req.HeadOID, "--",
	)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("git diff failed in %s: %s", dir, strings.TrimSpace(errBuf.String())), err)
	}

	diffText := outBuf.String()
	maxB := req.MaxBytes
	if maxB <= 0 {
		maxB = defaultMaxBytes
	}
	truncated := false
	if int64(len(diffText)) > maxB {
		diffText = diffText[:maxB]
		truncated = true
	}

	return &contracts.SlotFSResponse{
		Target:    req.SlotID,
		Path:      req.Subdir,
		Diff:      diffText,
		Truncated: truncated,
	}, nil
}

// resolveSafePath walks components from canonRoot using O_NOFOLLOW to prevent symlink escapes outside canonRoot.
func resolveSafePath(canonRoot, rawPath string) ([]string, string, error) {
	norm := strings.ReplaceAll(strings.TrimSpace(rawPath), "\\", "/")
	if norm == "" || strings.ContainsRune(norm, 0) {
		return nil, "", contracts.NewError(contracts.ErrInvalidArgument, "invalid empty or NUL path")
	}
	if strings.HasPrefix(norm, "/") || filepath.IsAbs(rawPath) {
		return nil, "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("absolute path %q is forbidden", rawPath))
	}
	cleaned := path.Clean(norm)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("path %q escapes workspace root", rawPath))
	}
	return strings.Split(cleaned, "/"), cleaned, nil
}

func openFileReadSafe(canonRoot, rawPath string) (*os.File, string, error) {
	parts, cleaned, err := resolveSafePath(canonRoot, rawPath)
	if err != nil {
		return nil, "", err
	}

	curParts := parts
	curRel := cleaned
	for hop := 0; hop <= maxSymlinkHops; hop++ {
		f, nextParts, nextRel, retry, err := walkAndOpenFile(canonRoot, curParts, false)
		if err != nil {
			return nil, "", err
		}
		if retry {
			curParts = nextParts
			curRel = nextRel
			continue
		}
		return f, curRel, nil
	}
	return nil, "", contracts.NewError(contracts.ErrPathEscape, "symlink resolution exceeded maximum depth")
}

func openFileWriteSafe(canonRoot, rawPath string, repos []contracts.RepoStatus) (*os.File, string, error) {
	parts, cleaned, err := resolveSafePath(canonRoot, rawPath)
	if err != nil {
		return nil, "", err
	}

	curParts := parts
	curRel := cleaned
	for hop := 0; hop <= maxSymlinkHops; hop++ {
		if err := checkWriteAllowed(curRel, repos); err != nil {
			return nil, "", err
		}
		f, nextParts, nextRel, retry, err := walkAndOpenFile(canonRoot, curParts, true)
		if err != nil {
			return nil, "", err
		}
		if retry {
			curParts = nextParts
			curRel = nextRel
			continue
		}
		return f, curRel, nil
	}
	return nil, "", contracts.NewError(contracts.ErrPathEscape, "symlink resolution exceeded maximum depth")
}

func walkAndOpenFile(canonRoot string, parts []string, forWrite bool) (*os.File, []string, string, bool, error) {
	rootFD, err := openRootDir(canonRoot)
	if err != nil {
		return nil, nil, "", false, contracts.WrapError(contracts.ErrInternal, "open workspace root", err)
	}
	curFD := rootFD
	defer func() {
		closeFD(curFD)
	}()

	for i := 0; i < len(parts)-1; i++ {
		comp := parts[i]
		nextFD, err := openDirNoFollow(curFD, comp)
		if err != nil {
			if isELOOP(err) {
				prefix := path.Join(parts[:i+1]...)
				rem := parts[i+1:]
				nextParts, nextRel, rErr := resolveSymlinkHop(canonRoot, prefix, rem)
				if rErr != nil {
					return nil, nil, "", false, rErr
				}
				return nil, nextParts, nextRel, true, nil
			}
			if forWrite && isENOENT(err) {
				if mkErr := mkdirAtNoFollow(curFD, comp, 0o755); mkErr != nil {
					if isELOOP(mkErr) {
						prefix := path.Join(parts[:i+1]...)
						rem := parts[i+1:]
						nextParts, nextRel, rErr := resolveSymlinkHop(canonRoot, prefix, rem)
						if rErr != nil {
							return nil, nil, "", false, rErr
						}
						return nil, nextParts, nextRel, true, nil
					}
					return nil, nil, "", false, contracts.WrapError(contracts.ErrInternal, "create directory "+comp, mkErr)
				}
				nextFD, err = openDirNoFollow(curFD, comp)
				if err != nil {
					if isELOOP(err) {
						prefix := path.Join(parts[:i+1]...)
						rem := parts[i+1:]
						nextParts, nextRel, rErr := resolveSymlinkHop(canonRoot, prefix, rem)
						if rErr != nil {
							return nil, nil, "", false, rErr
						}
						return nil, nextParts, nextRel, true, nil
					}
					return nil, nil, "", false, contracts.WrapError(contracts.ErrInternal, "open created directory "+comp, err)
				}
			} else if isENOENT(err) {
				return nil, nil, "", false, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("path %q does not exist", path.Join(parts...)))
			} else {
				return nil, nil, "", false, contracts.WrapError(contracts.ErrInternal, "open directory "+comp, err)
			}
		}
		closeFD(curFD)
		curFD = nextFD
	}

	leaf := parts[len(parts)-1]
	var f *os.File
	if forWrite {
		f, err = openFileWriteNoFollow(curFD, leaf, 0o644)
	} else {
		f, err = openFileReadNoFollow(curFD, leaf)
	}
	if err != nil {
		if isELOOP(err) {
			prefix := path.Join(parts...)
			nextParts, nextRel, rErr := resolveSymlinkHop(canonRoot, prefix, nil)
			if rErr != nil {
				return nil, nil, "", false, rErr
			}
			return nil, nextParts, nextRel, true, nil
		}
		if isENOENT(err) {
			return nil, nil, "", false, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("file %q does not exist", path.Join(parts...)))
		}
		return nil, nil, "", false, contracts.WrapError(contracts.ErrInternal, "open file "+leaf, err)
	}
	return f, nil, "", false, nil
}

func resolveSymlinkHop(canonRoot, symlinkRel string, remaining []string) ([]string, string, error) {
	linkPath := filepath.Join(canonRoot, filepath.FromSlash(symlinkRel))
	target, err := os.Readlink(linkPath)
	if err != nil {
		return nil, "", contracts.WrapError(contracts.ErrPathEscape, "read symlink "+symlinkRel, err)
	}

	var resolvedRel string
	if filepath.IsAbs(target) {
		cleanTarget := filepath.Clean(target)
		if cleanTarget != canonRoot && !strings.HasPrefix(cleanTarget, canonRoot+string(filepath.Separator)) {
			return nil, "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("symlink %q points outside workspace root (%s)", symlinkRel, target))
		}
		rel, rErr := filepath.Rel(canonRoot, cleanTarget)
		if rErr != nil {
			return nil, "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("symlink %q escapes workspace root", symlinkRel))
		}
		resolvedRel = filepath.ToSlash(rel)
	} else {
		parent := path.Dir(symlinkRel)
		joined := path.Clean(path.Join(parent, filepath.ToSlash(target)))
		if joined == ".." || strings.HasPrefix(joined, "../") {
			return nil, "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("symlink %q escapes workspace root (%s)", symlinkRel, target))
		}
		resolvedRel = joined
	}

	full := resolvedRel
	if len(remaining) > 0 {
		full = path.Clean(path.Join(resolvedRel, path.Join(remaining...)))
	}
	if full == "." || full == ".." || strings.HasPrefix(full, "../") {
		return nil, "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("resolved path %q escapes workspace root", full))
	}
	return strings.Split(full, "/"), full, nil
}

func resolveSafeDirPath(canonRoot, rawSubdir string) (string, string, error) {
	trimmed := strings.TrimSpace(rawSubdir)
	if trimmed == "" || trimmed == "." {
		return canonRoot, "", nil
	}
	parts, cleaned, err := resolveSafePath(canonRoot, trimmed)
	if err != nil {
		return "", "", err
	}

	curParts := parts
	curRel := cleaned
	for hop := 0; hop <= maxSymlinkHops; hop++ {
		rootFD, err := openRootDir(canonRoot)
		if err != nil {
			return "", "", contracts.WrapError(contracts.ErrInternal, "open workspace root", err)
		}
		curFD := rootFD
		restarted := false
		for i, comp := range curParts {
			nextFD, err := openDirNoFollow(curFD, comp)
			if err != nil {
				closeFD(curFD)
				if isELOOP(err) {
					prefix := path.Join(curParts[:i+1]...)
					rem := curParts[i+1:]
					nextParts, nextRel, rErr := resolveSymlinkHop(canonRoot, prefix, rem)
					if rErr != nil {
						return "", "", rErr
					}
					curParts = nextParts
					curRel = nextRel
					restarted = true
					break
				}
				if isENOENT(err) {
					return "", "", contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("directory %q does not exist", curRel))
				}
				return "", "", contracts.WrapError(contracts.ErrInternal, "open directory "+comp, err)
			}
			closeFD(curFD)
			curFD = nextFD
		}
		if !restarted {
			closeFD(curFD)
			return filepath.Join(canonRoot, filepath.FromSlash(curRel)), curRel, nil
		}
	}
	return "", "", contracts.NewError(contracts.ErrPathEscape, "symlink resolution exceeded maximum depth")
}

func checkWriteAllowed(relPath string, repos []contracts.RepoStatus) error {
	norm := path.Clean(strings.ReplaceAll(strings.TrimSpace(relPath), "\\", "/"))
	parts := strings.Split(norm, "/")
	for _, seg := range parts {
		if seg == ".git" {
			return contracts.NewError(contracts.ErrReadOnlyRepo, fmt.Sprintf("cannot modify .git internals (%s)", relPath)).
				WithHint("Use git operations or edit workspace files outside .git/.")
		}
	}
	for _, repo := range repos {
		if repo.Mode != contracts.RepoModeRO {
			continue
		}
		repoRel := normalizeRepoRel(repo)
		if repoRel == "" {
			continue
		}
		if norm == repoRel || strings.HasPrefix(norm, repoRel+"/") {
			return contracts.NewError(contracts.ErrReadOnlyRepo, fmt.Sprintf("repository %q is read-only (mode=ro)", repo.Name)).
				WithHint("Request contents: write permission in customizations.codespaces.repositories if edits are required.")
		}
	}
	return nil
}

func normalizeRepoRel(repo contracts.RepoStatus) string {
	p := strings.ReplaceAll(strings.TrimSpace(repo.Path), "\\", "/")
	p = strings.TrimPrefix(p, "/workspaces/")
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	if p == "" || p == "." {
		p = strings.TrimSpace(repo.Name)
	}
	return path.Clean(p)
}

func isHiddenMetadataName(name string) bool {
	return name == ".git" || name == ".ado-repos"
}

func hasHiddenMetadataSegment(relPath string) bool {
	if relPath == "" || relPath == "." {
		return false
	}
	for _, seg := range strings.Split(filepath.ToSlash(relPath), "/") {
		if isHiddenMetadataName(seg) {
			return true
		}
	}
	return false
}

func isValidOp(op contracts.FSOperation) bool {
	switch op {
	case contracts.FSOpRead, contracts.FSOpGrep, contracts.FSOpGlob, contracts.FSOpDiff,
		contracts.FSOpLog, contracts.FSOpCompare,
		contracts.FSOpWrite, contracts.FSOpEdit, contracts.FSOpPut, contracts.FSOpGet:
		return true
	default:
		return false
	}
}

func isMutatingOp(op contracts.FSOperation) bool {
	switch op {
	case contracts.FSOpWrite, contracts.FSOpEdit, contracts.FSOpPut:
		return true
	default:
		return false
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hashSessionID(sessionID string) string {
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return ""
	}
	return sha256Hex([]byte(trimmed))
}

func constantTimeHexEqual(a, b string) bool {
	if a == "" || b == "" || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func sliceLines(text string, startLine, endLine int) string {
	lines := strings.Split(text, "\n")
	if startLine <= 0 {
		startLine = 1
	}
	if endLine <= 0 || endLine > len(lines) {
		endLine = len(lines)
	}
	if startLine > len(lines) || startLine > endLine {
		return ""
	}
	return strings.Join(lines[startLine-1:endLine], "\n")
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// globMatch matches relative slash paths supporting "**" segment wildcards.
func globMatch(pattern, target string) bool {
	if !strings.Contains(pattern, "**") {
		matched, err := path.Match(pattern, target)
		return err == nil && matched
	}
	patSegs := strings.Split(pattern, "/")
	tgtSegs := strings.Split(target, "/")
	return matchSegs(patSegs, tgtSegs)
}

func matchSegs(pat, tgt []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(tgt); i++ {
				if matchSegs(pat[1:], tgt[i:]) {
					return true
				}
			}
			return false
		}
		if len(tgt) == 0 {
			return false
		}
		ok, err := path.Match(pat[0], tgt[0])
		if err != nil || !ok {
			return false
		}
		pat = pat[1:]
		tgt = tgt[1:]
	}
	return len(tgt) == 0
}

func mapAuthLockedToRAMLocked(err error) error {
	if err == nil {
		return nil
	}
	ee, ok := contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrAuthLocked {
		return err
	}
	return contracts.NewRAMLockedError(ee.Key, contracts.SecretKindForge, ee.Message)
}
