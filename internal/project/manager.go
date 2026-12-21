package project

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/config"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	tempCommitAuthorName  = "agent-devcontainers-orchestrator"
	tempCommitAuthorEmail = "noreply@localhost"
	maxArchiveFileBytes   = 64 * 1024 * 1024
)

var (
	ownerRepoSlugRe    = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	windowsDrivePrefRe = regexp.MustCompile(`^[A-Za-z]:(/|$)`)
	workspaceMarkers   = []string{
		"/ideaprojects/",
		"/projects/",
		"/repos/",
		"/workspace/",
		"/workspaces/",
	}
)

// Manager implements contracts.ProjectManager for project identity, sticky labels, init, create, sync, and set_remote.
type Manager struct {
	projectsRoot      string
	stateDir          string
	gitExec           func(ctx context.Context, dir string, args ...string) error
	gitCmd            func(ctx context.Context, dir string, env []string, args ...string) (string, string, error)
	cloneBaseURL      string
	tokenResolverMu   sync.RWMutex
	tokenResolver     func(ctx context.Context, remoteOrSlug string) (token string, ramKey string, ramLocked bool, err error)
	repoTokenResolver func(ctx context.Context, repoRoot string, remoteOrSlug string) (token string, ramKey string, ramLocked bool, err error)
	repoLocksMu       sync.Mutex
	repoLocks         map[string]*sync.Mutex
	warnWriter        io.Writer
}

type labelClaim struct {
	ProjectKey    string `json:"project_key"`
	ProjectLabel  string `json:"project_label"`
	CanonicalRoot string `json:"canonical_root"`
}

// NewManager constructs a ProjectManager rooted at projectsRoot and persisting sticky labels in stateDir.
func NewManager(projectsRoot, stateDir string) *Manager {
	return &Manager{
		projectsRoot: projectsRoot,
		stateDir:     stateDir,
	}
}

// ResolveIdentity canonicalizes projectPath (including owner/repo slugs and client paths mapped to PROJECTS_ROOT),
// computes its 8-hex SHA-256 project_key, and atomically claims a collision-free sticky label via O_EXCL.
func (m *Manager) ResolveIdentity(_ context.Context, projectPath string) (*contracts.ProjectIdentity, error) {
	resolvedPath, err := m.resolveProjectPathInput(projectPath)
	if err != nil {
		return nil, err
	}
	canonical, err := canonicalizePath(resolvedPath)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrProjectNotFound, fmt.Sprintf("resolve project path %q", projectPath), err)
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.IsDir() {
		return nil, contracts.NewError(contracts.ErrProjectNotFound, fmt.Sprintf("project directory does not exist: %s", canonical))
	}

	sum := sha256.Sum256([]byte(canonical))
	key := hex.EncodeToString(sum[:4])
	base := sanitizeLabel(filepath.Base(canonical))

	label, err := m.claimStickyLabel(key, base, canonical)
	if err != nil {
		return nil, err
	}

	return &contracts.ProjectIdentity{
		ProjectKey:    key,
		ProjectLabel:  label,
		CanonicalRoot: canonical,
		BaseName:      base,
	}, nil
}

// LookupByKeyOrLabel resolves a project root from a sticky label claim, 8-hex project_key,
// owner/repo slug, client path, or directory path.
func (m *Manager) LookupByKeyOrLabel(ctx context.Context, keyOrLabel string) (*contracts.ProjectIdentity, error) {
	trimmed := strings.TrimSpace(keyOrLabel)
	if trimmed == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "project identifier is required")
	}

	for _, claim := range m.readLabelClaims() {
		if claim.ProjectKey == trimmed || claim.ProjectLabel == trimmed || claim.CanonicalRoot == trimmed {
			if dirExists(claim.CanonicalRoot) {
				return &contracts.ProjectIdentity{
					ProjectKey:    claim.ProjectKey,
					ProjectLabel:  claim.ProjectLabel,
					CanonicalRoot: claim.CanonicalRoot,
					BaseName:      sanitizeLabel(filepath.Base(claim.CanonicalRoot)),
				}, nil
			}
		}
	}

	return m.ResolveIdentity(ctx, trimmed)
}

func (m *Manager) resolveProjectPathInput(p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return "", contracts.NewError(contracts.ErrInvalidArgument, "project identifier is required")
	}

	norm := strings.ReplaceAll(trimmed, "\\", "/")
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("project path %q contains parent traversal", p))
		}
	}

	// 1. Direct local absolute path (or relative path when projectsRoot is unset).
	if !isWindowsOrUNCPath(trimmed, norm) {
		if filepath.IsAbs(trimmed) && dirExists(trimmed) {
			return trimmed, nil
		}
		if m.projectsRoot == "" && dirExists(trimmed) {
			return trimmed, nil
		}
		if m.projectsRoot != "" && !strings.HasPrefix(norm, "/") {
			joined := filepath.Join(m.projectsRoot, filepath.FromSlash(norm))
			if dirExists(joined) {
				return joined, nil
			}
		}
	}

	// 2. Registered project key or sticky label lookup.
	for _, claim := range m.readLabelClaims() {
		if claim.ProjectKey == trimmed || claim.ProjectLabel == trimmed {
			if dirExists(claim.CanonicalRoot) {
				return claim.CanonicalRoot, nil
			}
		}
	}

	// 3. owner/repo repository slug.
	if owner, repo, ok := parseOwnerRepoSlug(norm); ok {
		if resolved := m.resolveByOwnerRepo(owner, repo); resolved != "" {
			return resolved, nil
		}
		return "", contracts.NewError(contracts.ErrProjectNotFound, fmt.Sprintf("project repository %q not found under PROJECTS_ROOT", trimmed)).
			WithHint("Clone or sync the repository into PROJECTS_ROOT, or pass an existing project directory path.")
	}

	// 4. Client host path (Windows drive, UNC WSL path, macOS /Users/..., Linux /opt/...).
	if isClientPath(trimmed, norm) {
		if resolved := m.resolveClientPath(norm); resolved != "" {
			return resolved, nil
		}
		return "", contracts.NewError(contracts.ErrProjectNotFound, fmt.Sprintf("client path %q could not be mapped to a project in PROJECTS_ROOT", trimmed)).
			WithHint("Sync the project with project_sync or verify the directory exists under PROJECTS_ROOT.")
	}

	// 5. Fallback relative path check against cwd or PROJECTS_ROOT.
	if m.projectsRoot != "" {
		return filepath.Join(m.projectsRoot, filepath.FromSlash(norm)), nil
	}
	return trimmed, nil
}

func (m *Manager) resolveByOwnerRepo(owner, repo string) string {
	// 3a. Direct PROJECTS_ROOT/<owner>/<repo>.
	if m.projectsRoot != "" {
		direct := filepath.Join(m.projectsRoot, owner, repo)
		if dirExists(direct) {
			return direct
		}
	}

	// 3b. Registered label claims with matching origin remote.
	for _, claim := range m.readLabelClaims() {
		if !dirExists(claim.CanonicalRoot) {
			continue
		}
		if remoteURL := readOriginRemoteURL(claim.CanonicalRoot); remoteURL != "" && matchesOriginSlug(remoteURL, owner, repo) {
			return claim.CanonicalRoot
		}
	}

	// 3c. Repositories up to 2 levels deep under PROJECTS_ROOT with matching origin remote.
	if m.projectsRoot != "" {
		for _, dir := range m.listProjectDirs(2) {
			if remoteURL := readOriginRemoteURL(dir); remoteURL != "" && matchesOriginSlug(remoteURL, owner, repo) {
				return dir
			}
		}

		// 3d. Fallback to unique PROJECTS_ROOT/<repo> when origin is unset or non-conflicting.
		byRepo := filepath.Join(m.projectsRoot, repo)
		if dirExists(byRepo) {
			remoteURL := readOriginRemoteURL(byRepo)
			if remoteURL == "" || matchesOriginSlug(remoteURL, owner, repo) {
				return byRepo
			}
		}
	}

	return ""
}

func (m *Manager) resolveClientPath(norm string) string {
	tail, base := extractClientPathTail(norm)
	if tail == "" && base == "" {
		return ""
	}

	if m.projectsRoot != "" {
		if tail != "" {
			candidate := filepath.Join(m.projectsRoot, filepath.FromSlash(tail))
			if dirExists(candidate) {
				return candidate
			}
		}
		if base != "" && base != tail {
			candidate := filepath.Join(m.projectsRoot, base)
			if dirExists(candidate) {
				return candidate
			}
		}
	}

	// Match registered label claims by tail or basename.
	var claimMatches []string
	for _, claim := range m.readLabelClaims() {
		if !dirExists(claim.CanonicalRoot) {
			continue
		}
		canonSlash := filepath.ToSlash(claim.CanonicalRoot)
		if tail != "" && (strings.HasSuffix(strings.ToLower(canonSlash), "/"+strings.ToLower(tail)) || strings.EqualFold(claim.ProjectLabel, tail)) {
			claimMatches = append(claimMatches, claim.CanonicalRoot)
			continue
		}
		if base != "" && (strings.EqualFold(filepath.Base(claim.CanonicalRoot), base) || strings.EqualFold(claim.ProjectLabel, base)) {
			claimMatches = append(claimMatches, claim.CanonicalRoot)
		}
	}
	if len(claimMatches) == 1 {
		return claimMatches[0]
	}

	// Unique match up to 2 levels deep under PROJECTS_ROOT by tail or basename.
	if m.projectsRoot != "" {
		var matches []string
		for _, dir := range m.listProjectDirs(2) {
			dirSlash := filepath.ToSlash(dir)
			if tail != "" && strings.HasSuffix(strings.ToLower(dirSlash), "/"+strings.ToLower(tail)) {
				matches = append(matches, dir)
			}
		}
		if len(matches) == 1 {
			return matches[0]
		}
		if len(matches) == 0 && base != "" {
			for _, dir := range m.listProjectDirs(2) {
				if strings.EqualFold(filepath.Base(dir), base) {
					matches = append(matches, dir)
				}
			}
			if len(matches) == 1 {
				return matches[0]
			}
		}
	}

	return ""
}

func extractClientPathTail(norm string) (tail string, base string) {
	s := strings.TrimRight(norm, "/")
	if s == "" {
		return "", ""
	}
	// Strip UNC prefix //host/share
	if strings.HasPrefix(s, "//") {
		parts := strings.SplitN(strings.TrimPrefix(s, "//"), "/", 3)
		if len(parts) == 3 {
			s = "/" + parts[2]
		} else {
			s = ""
		}
	}
	// Strip Windows drive prefix C:
	if windowsDrivePrefRe.MatchString(s) {
		s = s[2:]
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}

	lower := strings.ToLower(s)
	bestIdx := -1
	bestLen := 0
	for _, marker := range workspaceMarkers {
		if idx := strings.LastIndex(lower, marker); idx >= 0 {
			if idx > bestIdx {
				bestIdx = idx
				bestLen = len(marker)
			}
		}
	}
	if bestIdx >= 0 {
		tail = strings.Trim(s[bestIdx+bestLen:], "/")
	}
	base = path.Base(s)
	if base == "/" || base == "." {
		base = ""
	}
	if tail == "" {
		tail = base
	}
	return tail, base
}

func parseOwnerRepoSlug(norm string) (owner, repo string, ok bool) {
	if strings.Contains(norm, ":") || strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, ".") {
		return "", "", false
	}
	trimmed := strings.TrimSuffix(strings.TrimSuffix(norm, "/"), ".git")
	if !ownerRepoSlugRe.MatchString(trimmed) {
		return "", "", false
	}
	parts := strings.SplitN(trimmed, "/", 2)
	if parts[0] == "" || parts[1] == "" || strings.HasPrefix(parts[0], ".") || strings.HasPrefix(parts[1], ".") {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func isWindowsOrUNCPath(raw, norm string) bool {
	return windowsDrivePrefRe.MatchString(norm) || strings.HasPrefix(norm, "//") || strings.Contains(raw, "\\")
}

func isClientPath(raw, norm string) bool {
	if isWindowsOrUNCPath(raw, norm) || strings.HasPrefix(norm, "/") {
		return true
	}
	return false
}

func (m *Manager) listProjectDirs(maxDepth int) []string {
	if m.projectsRoot == "" || maxDepth <= 0 {
		return nil
	}
	var out []string
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, ent := range entries {
			if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			sub := filepath.Join(dir, ent.Name())
			out = append(out, sub)
			if depth < maxDepth {
				walk(sub, depth+1)
			}
		}
	}
	walk(m.projectsRoot, 1)
	return out
}

func (m *Manager) readLabelClaims() []labelClaim {
	if m.stateDir == "" {
		return nil
	}
	labelsDir := filepath.Join(m.stateDir, "labels")
	entries, err := os.ReadDir(labelsDir)
	if err != nil {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var claims []labelClaim
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(labelsDir, ent.Name()))
		if err != nil || len(raw) == 0 {
			continue
		}
		var claim labelClaim
		if err := json.Unmarshal(raw, &claim); err == nil {
			claims = append(claims, claim)
		}
	}
	return claims
}

func readOriginRemoteURL(repoRoot string) string {
	cfgPath := filepath.Join(repoRoot, ".git", "config")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return ""
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	inOrigin := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inOrigin = strings.EqualFold(line, `[remote "origin"]`)
			continue
		}
		if inOrigin {
			if strings.HasPrefix(strings.ToLower(line), "url") {
				parts := strings.SplitN(line, "=", 2)
				if len(parts) == 2 && strings.TrimSpace(strings.ToLower(parts[0])) == "url" {
					return strings.TrimSpace(parts[1])
				}
			}
		}
	}
	return ""
}

func matchesOriginSlug(remoteURL, owner, repo string) bool {
	u := strings.TrimSpace(remoteURL)
	if u == "" {
		return false
	}
	u = strings.TrimSuffix(strings.TrimSuffix(u, "/"), ".git")
	target := strings.ToLower(owner + "/" + repo)
	lowerU := strings.ToLower(u)
	return strings.HasSuffix(lowerU, "/"+target) || strings.HasSuffix(lowerU, ":"+target)
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func (m *Manager) claimStickyLabel(key, base, canonical string) (string, error) {
	if m.stateDir == "" {
		return base, nil
	}
	labelsDir := filepath.Join(m.stateDir, "labels")
	if err := os.MkdirAll(labelsDir, 0o755); err != nil {
		return "", contracts.WrapError(contracts.ErrInternal, "create labels directory", err)
	}

	claimed, err := tryClaimLabelFile(filepath.Join(labelsDir, base+".json"), labelClaim{
		ProjectKey:    key,
		ProjectLabel:  base,
		CanonicalRoot: canonical,
	})
	if err != nil {
		return "", err
	}
	if claimed {
		return base, nil
	}

	// Collision with a different canonical root -> claim <base>_<key>.
	suffixed := base + "_" + key
	if _, err := tryClaimLabelFile(filepath.Join(labelsDir, suffixed+".json"), labelClaim{
		ProjectKey:    key,
		ProjectLabel:  suffixed,
		CanonicalRoot: canonical,
	}); err != nil {
		return "", err
	}
	return suffixed, nil
}

func tryClaimLabelFile(claimPath string, claim labelClaim) (bool, error) {
	payload, err := json.MarshalIndent(claim, "", "  ")
	if err != nil {
		return false, contracts.WrapError(contracts.ErrInternal, "marshal label claim", err)
	}
	payload = append(payload, '\n')

	f, err := os.OpenFile(claimPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, wErr := f.Write(payload)
		cErr := f.Close()
		if wErr != nil {
			return false, contracts.WrapError(contracts.ErrInternal, "write label claim", wErr)
		}
		if cErr != nil {
			return false, contracts.WrapError(contracts.ErrInternal, "close label claim", cErr)
		}
		return true, nil
	}
	if !os.IsExist(err) {
		return false, contracts.WrapError(contracts.ErrInternal, "create label claim", err)
	}

	// File exists: wait briefly if a concurrent creator just opened it before flushing.
	var existing labelClaim
	for attempt := 0; attempt < 25; attempt++ {
		raw, rErr := os.ReadFile(claimPath)
		if rErr == nil && len(bytes.TrimSpace(raw)) > 0 {
			if jErr := json.Unmarshal(raw, &existing); jErr == nil {
				break
			}
		}
		time.Sleep(2 * time.Millisecond)
	}

	if existing.CanonicalRoot == claim.CanonicalRoot && existing.ProjectKey == claim.ProjectKey {
		return true, nil
	}
	return false, nil
}

// Init generates .devcontainer/agent-devcontainer/{.gitignore,devcontainer.json,README.md,AGENTS.md}.
func (m *Manager) Init(ctx context.Context, req contracts.InitRequest) (*contracts.InitResponse, error) {
	defer clearEphemeralCredentials(req.Credentials)
	id, err := m.ResolveIdentity(ctx, req.Project)
	if err != nil {
		if contracts.IsCode(err, contracts.ErrProjectNotFound) {
			norm := strings.ReplaceAll(strings.TrimSpace(req.Project), "\\", "/")
			if _, _, ok := parseOwnerRepoSlug(norm); ok {
				prof, creds := req.Profile, req.Credentials
				if prof == nil {
					prof, creds = contracts.ProfileAuthFromContext(ctx)
				}
				if prof == nil {
					return nil, contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("identity profile is required to clone %q for init", norm)).
						WithHint("Configure .devcontainer/agent-devcontainer/profile.json with 'profile init', or pass an existing local project directory.")
				}
				if vErr := contracts.ValidateProjectProfile(prof); vErr != nil {
					return nil, vErr
				}
				id, err = m.EnsureRepo(contracts.WithProfileAuth(ctx, prof, creds), req.Project, "")
			}
		}
		if err != nil {
			return nil, err
		}
	}

	uid, gid, applyOwner := resolveTargetOwner(id.CanonicalRoot, "")
	devDir := filepath.Join(id.CanonicalRoot, ".devcontainer")
	agentDir := filepath.Join(devDir, "agent-devcontainer")
	if err := mkdirAllWithOwner(agentDir, 0o755, uid, gid, applyOwner); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "create .devcontainer/agent-devcontainer", err)
	}

	baseExists := fileExists(filepath.Join(devDir, "devcontainer.json"))
	dcContent := standaloneDevcontainerTemplate(id.ProjectLabel)
	if baseExists {
		dcContent = overlayDevcontainerTemplate(id.ProjectLabel)
	}

	files := []struct {
		name    string
		content string
	}{
		{".gitignore", gitignoreTemplate},
		{"devcontainer.json", dcContent},
		{"README.md", readmeTemplate(id.ProjectKey, id.ProjectLabel)},
		{"AGENTS.md", agentsTemplate(id.ProjectKey, id.ProjectLabel)},
	}

	resp := &contracts.InitResponse{
		ProjectKey:   id.ProjectKey,
		ProjectLabel: id.ProjectLabel,
		RepoRoot:     id.CanonicalRoot,
	}

	for _, f := range files {
		target := filepath.Join(agentDir, f.name)
		if !req.Force && fileExists(target) {
			resp.SkippedFiles = append(resp.SkippedFiles, target)
			continue
		}
		if err := os.WriteFile(target, []byte(f.content), 0o644); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "write template "+f.name, err)
		}
		if applyOwner {
			chownPath(target, uid, gid)
		}
		resp.CreatedFiles = append(resp.CreatedFiles, target)
	}

	return resp, nil
}

// Create initializes a fresh git repository under PROJECTS_ROOT/<name> with an initial template commit.
func (m *Manager) Create(ctx context.Context, req contracts.ProjectCreateRequest) (*contracts.ProjectCreateResponse, error) {
	if err := validateProjectName(req.Name); err != nil {
		return nil, err
	}
	if strings.TrimSpace(m.projectsRoot) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "PROJECTS_ROOT is not configured")
	}

	target := filepath.Join(m.projectsRoot, req.Name)
	if entries, err := os.ReadDir(target); err == nil && len(entries) > 0 {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("project directory already exists and is not empty: %s", target))
	}
	uid, gid, applyOwner := resolveTargetOwner(target, m.projectsRoot)
	if err := mkdirAllWithOwner(target, 0o755, uid, gid, applyOwner); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "create project directory", err)
	}

	if err := m.runGit(ctx, target, "init", "-b", "main"); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "git init -b main", err)
	}

	initResp, err := m.Init(ctx, contracts.InitRequest{Project: target})
	if err != nil {
		return nil, err
	}

	if err := m.runGit(ctx, target, "add", "-A"); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "git add -A", err)
	}
	if err := m.runGit(ctx, target,
		"-c", "user.name="+tempCommitAuthorName,
		"-c", "user.email="+tempCommitAuthorEmail,
		"commit", "--allow-empty", "-m", "chore: initialize project devcontainer",
	); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "create initial commit", err)
	}
	if applyOwner {
		chownPathRecursive(filepath.Join(target, ".git"), uid, gid)
	}

	return &contracts.ProjectCreateResponse{
		ProjectKey:   initResp.ProjectKey,
		ProjectLabel: initResp.ProjectLabel,
		RepoRoot:     initResp.RepoRoot,
		Branch:       "main",
	}, nil
}

// Sync imports a project skeleton from files or archive_base64 into PROJECTS_ROOT/<name>,
// stripping secret files (.env, *.env, *.pem, *.key) and .git/, then initializes git + devcontainer templates.
func (m *Manager) Sync(ctx context.Context, req contracts.ProjectSyncRequest) (*contracts.ProjectSyncResponse, error) {
	if err := validateProjectName(req.Name); err != nil {
		return nil, err
	}
	if strings.TrimSpace(m.projectsRoot) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "PROJECTS_ROOT is not configured")
	}
	if len(req.Files) == 0 && strings.TrimSpace(req.ArchiveBase64) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "either files or archive_base64 must be provided")
	}

	target := filepath.Join(m.projectsRoot, req.Name)
	uid, gid, applyOwner := resolveTargetOwner(target, m.projectsRoot)
	if err := mkdirAllWithOwner(target, 0o755, uid, gid, applyOwner); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "create sync target directory", err)
	}

	incoming := map[string][]byte{}
	var stripped []string

	if len(req.Files) > 0 {
		keys := make([]string, 0, len(req.Files))
		for k := range req.Files {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, rawRel := range keys {
			cleanRel, err := sanitizeSyncRelPath(rawRel)
			if err != nil {
				return nil, err
			}
			if isStrippedSyncPath(cleanRel) {
				stripped = append(stripped, cleanRel)
				continue
			}
			incoming[cleanRel] = []byte(req.Files[rawRel])
		}
	}

	if strings.TrimSpace(req.ArchiveBase64) != "" {
		archFiles, archStripped, err := decodeSyncArchive(req.ArchiveBase64)
		if err != nil {
			return nil, err
		}
		stripped = append(stripped, archStripped...)
		for k, data := range archFiles {
			incoming[k] = data
		}
	}

	written := make([]string, 0, len(incoming))
	keys := make([]string, 0, len(incoming))
	for k := range incoming {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, rel := range keys {
		dst := filepath.Join(target, filepath.FromSlash(rel))
		if err := mkdirAllWithOwner(filepath.Dir(dst), 0o755, uid, gid, applyOwner); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "create directory for "+rel, err)
		}
		if err := os.WriteFile(dst, incoming[rel], 0o644); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "write synced file "+rel, err)
		}
		if applyOwner {
			chownPath(dst, uid, gid)
		}
		written = append(written, rel)
	}

	createdGit := false
	if !fileExists(filepath.Join(target, ".git")) {
		if err := m.runGit(ctx, target, "init", "-b", "main"); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "git init -b main", err)
		}
		createdGit = true
	}

	initResp, err := m.Init(ctx, contracts.InitRequest{Project: target})
	if err != nil {
		return nil, err
	}

	if strings.TrimSpace(req.RemoteURL) != "" {
		if _, err := m.SetRemote(ctx, contracts.SetRemoteRequest{
			Project:   target,
			RemoteURL: req.RemoteURL,
		}); err != nil {
			return nil, err
		}
	}

	madeInitialCommit := false
	if err := m.runGit(ctx, target, "rev-parse", "--verify", "HEAD"); err != nil {
		if err := m.runGit(ctx, target, "add", "-A"); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "git add -A", err)
		}
		if err := m.runGit(ctx, target,
			"-c", "user.name="+tempCommitAuthorName,
			"-c", "user.email="+tempCommitAuthorEmail,
			"commit", "--allow-empty", "-m", "chore: import synced project skeleton",
		); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "create initial sync commit", err)
		}
		madeInitialCommit = true
	}
	if applyOwner && (createdGit || madeInitialCommit) {
		chownPathRecursive(filepath.Join(target, ".git"), uid, gid)
	}

	sort.Strings(stripped)
	return &contracts.ProjectSyncResponse{
		ProjectKey:    initResp.ProjectKey,
		ProjectLabel:  initResp.ProjectLabel,
		RepoRoot:      initResp.RepoRoot,
		WrittenFiles:  written,
		StrippedFiles: stripped,
		InitialCommit: madeInitialCommit,
	}, nil
}

// SetRemote sets or updates the origin remote URL for a project repository.
func (m *Manager) SetRemote(ctx context.Context, req contracts.SetRemoteRequest) (*contracts.SetRemoteResponse, error) {
	remoteURL := strings.TrimSpace(req.RemoteURL)
	if err := validateRemoteURL(remoteURL); err != nil {
		return nil, err
	}

	id, err := m.ResolveIdentity(ctx, req.Project)
	if err != nil {
		return nil, err
	}
	if !fileExists(filepath.Join(id.CanonicalRoot, ".git")) {
		return nil, contracts.NewError(contracts.ErrInvalidState, "project directory is not a git repository: "+id.CanonicalRoot)
	}

	uid, gid, applyOwner := resolveTargetOwner(id.CanonicalRoot, "")
	if err := m.runGit(ctx, id.CanonicalRoot, "remote", "get-url", "origin"); err == nil {
		if err := m.runGit(ctx, id.CanonicalRoot, "remote", "set-url", "origin", remoteURL); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "git remote set-url origin", err)
		}
	} else {
		if err := m.runGit(ctx, id.CanonicalRoot, "remote", "add", "origin", remoteURL); err != nil {
			return nil, contracts.WrapError(contracts.ErrInternal, "git remote add origin", err)
		}
	}
	if applyOwner {
		chownPathRecursive(filepath.Join(id.CanonicalRoot, ".git"), uid, gid)
	}

	return &contracts.SetRemoteResponse{
		ProjectKey: id.ProjectKey,
		RepoRoot:   id.CanonicalRoot,
		RemoteURL:  remoteURL,
	}, nil
}

func decodeSyncArchive(b64 string) (map[string][]byte, []string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, nil, contracts.WrapError(contracts.ErrArchiveInvalid, "decode archive_base64", err)
	}
	var tr *tar.Reader
	if len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, nil, contracts.WrapError(contracts.ErrArchiveInvalid, "open gzip archive", err)
		}
		defer gz.Close()
		tr = tar.NewReader(gz)
	} else {
		tr = tar.NewReader(bytes.NewReader(raw))
	}

	files := map[string][]byte{}
	var stripped []string

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, contracts.WrapError(contracts.ErrArchiveInvalid, "read tar entry", err)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			return nil, nil, contracts.NewError(contracts.ErrArchiveInvalid, fmt.Sprintf("unsupported non-regular tar entry %q (type %v)", hdr.Name, hdr.Typeflag))
		}
		if hdr.Size < 0 || hdr.Size > maxArchiveFileBytes {
			return nil, nil, contracts.NewError(contracts.ErrArchiveInvalid, fmt.Sprintf("tar entry %q exceeds max size", hdr.Name))
		}

		cleanRel, err := sanitizeSyncRelPath(hdr.Name)
		if err != nil {
			return nil, nil, err
		}
		if isStrippedSyncPath(cleanRel) {
			stripped = append(stripped, cleanRel)
			continue
		}

		data, err := io.ReadAll(io.LimitReader(tr, maxArchiveFileBytes+1))
		if err != nil {
			return nil, nil, contracts.WrapError(contracts.ErrArchiveInvalid, "read tar file "+cleanRel, err)
		}
		files[cleanRel] = data
	}

	return files, stripped, nil
}

func sanitizeSyncRelPath(raw string) (string, error) {
	norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	norm = strings.TrimPrefix(norm, "./")
	if norm == "" || strings.HasPrefix(norm, "/") {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("invalid sync path %q: absolute or empty path forbidden", raw))
	}
	if len(norm) >= 2 && norm[1] == ':' {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("invalid sync path %q: drive-letter path forbidden", raw))
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("invalid sync path %q: parent traversal forbidden", raw))
		}
	}
	cleaned := path.Clean(norm)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("invalid sync path %q", raw))
	}
	return cleaned, nil
}

func isStrippedSyncPath(cleanRel string) bool {
	parts := strings.Split(cleanRel, "/")
	for _, seg := range parts {
		if strings.EqualFold(seg, ".git") {
			return true
		}
	}
	if len(parts) > 1 && strings.TrimRight(strings.ToLower(parts[0]), ".") == ".devcontainer" &&
		config.IsForbiddenDevcontainerSecretPath(strings.Join(parts[1:], "/")) {
		return true
	}
	base := strings.TrimRight(strings.ToLower(parts[len(parts)-1]), ".")
	return base == ".env" ||
		strings.HasSuffix(base, ".env") ||
		strings.HasPrefix(base, ".env.") ||
		strings.HasSuffix(base, ".pem") ||
		strings.HasSuffix(base, ".key") ||
		strings.HasSuffix(base, ".token") ||
		strings.HasSuffix(base, ".pat") ||
		strings.HasSuffix(base, ".secret") ||
		base == "id_rsa" ||
		base == "id_ed25519" ||
		base == "id_ecdsa" ||
		base == "container_signing"
}

func validateProjectName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed == "." || trimmed == ".." || strings.HasPrefix(trimmed, ".") {
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid project name %q", name))
	}
	if strings.ContainsAny(trimmed, `/\:*?"<>|`) {
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("project name %q contains disallowed characters", name))
	}
	return nil
}

func validateRemoteURL(raw string) error {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return contracts.NewError(contracts.ErrInvalidArgument, "remote_url must be a non-empty URL without whitespace")
	}
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "ssh://") || strings.HasPrefix(raw, "git@") {
		return nil
	}
	return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unsupported remote_url scheme %q", raw))
}

func canonicalizePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(abs), nil
}

func sanitizeLabel(name string) string {
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	res := strings.Trim(b.String(), "-.")
	if res == "" {
		return "project"
	}
	return res
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func resolveTargetOwner(primary, fallback string) (uid, gid int, apply bool) {
	if !isRootProcess() {
		return 0, 0, false
	}
	if u, g, ok := ownerUIDGID(primary); ok {
		return u, g, u != 0 || g != 0
	}
	if fallback != "" {
		if u, g, ok := ownerUIDGID(fallback); ok {
			return u, g, u != 0 || g != 0
		}
	}
	return 0, 0, false
}

func mkdirAllWithOwner(dir string, perm os.FileMode, uid, gid int, apply bool) error {
	clean := filepath.Clean(dir)
	var toCreate []string
	if apply {
		cur := clean
		for {
			if _, err := os.Lstat(cur); err == nil {
				break
			}
			toCreate = append(toCreate, cur)
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	if err := os.MkdirAll(clean, perm); err != nil {
		return err
	}
	if apply {
		for i := len(toCreate) - 1; i >= 0; i-- {
			chownPath(toCreate[i], uid, gid)
		}
	}
	return nil
}

func (m *Manager) runGit(ctx context.Context, dir string, args ...string) error {
	fullArgs := append([]string{"-c", "safe.directory=*"}, args...)
	if m != nil && m.gitExec != nil {
		return m.gitExec(ctx, dir, fullArgs...)
	}
	return runGit(ctx, dir, fullArgs...)
}

func runGit(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
