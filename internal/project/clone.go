package project

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const defaultGitHubCloneBaseURL = "https://github.com"

var (
	_ contracts.ProjectManager = (*Manager)(nil)
	_ contracts.ProjectCloner  = (*Manager)(nil)

	cloneSegmentRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	cloneSecretRe  = regexp.MustCompile(`(gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,}|Authorization:\s*Basic\s+[A-Za-z0-9+/=]+)`)
)

type cloneSpec struct {
	Raw            string
	Slug           string
	Owner          string
	Repo           string
	CloneURL       string
	ExtraHeaderKey string
	InputWasSlug   bool
}

// SetTokenResolver configures an optional callback that resolves RAM forge credentials
// and lock status for a remote URL or owner/repo slug before clone/fetch operations.
func (m *Manager) SetTokenResolver(fn func(ctx context.Context, remoteOrSlug string) (token string, ramKey string, ramLocked bool, err error)) {
	if m == nil {
		return
	}
	m.tokenResolverMu.Lock()
	defer m.tokenResolverMu.Unlock()
	m.tokenResolver = fn
}

// SetRepoTokenResolver configures an optional callback that resolves RAM forge credentials
// for an existing repository directory before fetch operations.
func (m *Manager) SetRepoTokenResolver(fn func(ctx context.Context, repoRoot string, remoteOrSlug string) (token string, ramKey string, ramLocked bool, err error)) {
	if m == nil {
		return
	}
	m.tokenResolverMu.Lock()
	defer m.tokenResolverMu.Unlock()
	m.repoTokenResolver = fn
}

func (m *Manager) resolveToken(ctx context.Context, remoteOrSlug string) (string, string, bool, error) {
	if m == nil {
		return "", "", false, nil
	}
	m.tokenResolverMu.RLock()
	fn := m.tokenResolver
	m.tokenResolverMu.RUnlock()
	if fn == nil {
		return "", "", false, nil
	}
	return fn(ctx, remoteOrSlug)
}

func clearEphemeralCredentials(creds *contracts.EphemeralCredentials) {
	if creds != nil {
		*creds = contracts.EphemeralCredentials{}
	}
}

// HasTransitionalRemoteAuth reports whether a transitional pre-3D token resolver matches remoteOrSlug.
func (m *Manager) HasTransitionalRemoteAuth(ctx context.Context, remoteOrSlug string) bool {
	if m == nil {
		return false
	}
	spec, err := m.parseCloneSpecIfRemoteOrSlug(remoteOrSlug)
	if err != nil || spec == nil {
		return false
	}
	return m.hasTransitionalSpecAuth(ctx, spec)
}

func (m *Manager) hasTransitionalSpecAuth(ctx context.Context, spec *cloneSpec) bool {
	if m == nil || spec == nil {
		return false
	}
	primary, secondary := specLookupPair(spec, false)
	tok, key, locked, err := m.resolveTokenForSpec(ctx, primary, secondary)
	return err != nil || locked || strings.TrimSpace(tok) != "" || strings.TrimSpace(key) != ""
}

func specLookupPair(spec *cloneSpec, hasProfile bool) (string, string) {
	if spec == nil {
		return "", ""
	}
	if (hasProfile || spec.InputWasSlug) && spec.Owner != "" && spec.Repo != "" && spec.Slug != "" {
		return spec.Slug, spec.CloneURL
	}
	return spec.CloneURL, ""
}

func (m *Manager) resolveRepoToken(ctx context.Context, repoRoot, remoteOrSlug string) (string, string, bool, error) {
	if m == nil {
		return "", "", false, nil
	}
	if prof, _ := contracts.ProfileAuthFromContext(ctx); prof != nil {
		return m.resolveToken(ctx, remoteOrSlug)
	}
	m.tokenResolverMu.RLock()
	repoFn := m.repoTokenResolver
	fallbackFn := m.tokenResolver
	m.tokenResolverMu.RUnlock()
	if repoRoot != "" && repoFn != nil {
		tok, key, locked, err := repoFn(ctx, repoRoot, remoteOrSlug)
		if err != nil || locked || tok != "" || key != "" {
			return tok, key, locked, err
		}
	}
	if fallbackFn == nil {
		return "", "", false, nil
	}
	return fallbackFn(ctx, remoteOrSlug)
}

func (m *Manager) resolveTokenForSpec(ctx context.Context, primary string, secondary string) (string, string, bool, error) {
	return m.resolveTokenWithLookup(ctx, primary, secondary, m.resolveToken)
}

func (m *Manager) resolveTokenForRepo(ctx context.Context, repoRoot string, primary string, secondary string) (string, string, bool, error) {
	if repoRoot == "" {
		return m.resolveTokenWithLookup(ctx, primary, secondary, m.resolveToken)
	}
	return m.resolveTokenWithLookup(ctx, primary, secondary, func(ctx context.Context, remoteOrSlug string) (string, string, bool, error) {
		return m.resolveRepoToken(ctx, repoRoot, remoteOrSlug)
	})
}

func (m *Manager) resolveTokenWithLookup(
	ctx context.Context,
	primary string,
	secondary string,
	lookup func(ctx context.Context, remoteOrSlug string) (string, string, bool, error),
) (string, string, bool, error) {
	if primary != "" {
		tok, key, locked, err := lookup(ctx, primary)
		if err != nil {
			if contracts.IsCode(err, contracts.ErrAuthLocked) || contracts.IsCode(err, contracts.ErrRAMLocked) {
				return "", key, true, contracts.NewRAMLockedError(key, contracts.SecretKindForge, err.Error())
			}
			return "", "", false, err
		}
		if locked || tok != "" || key != "" {
			return tok, key, locked, nil
		}
	}
	if secondary != "" && secondary != primary {
		tok, key, locked, err := lookup(ctx, secondary)
		if err != nil {
			if contracts.IsCode(err, contracts.ErrAuthLocked) || contracts.IsCode(err, contracts.ErrRAMLocked) {
				return "", key, true, contracts.NewRAMLockedError(key, contracts.SecretKindForge, err.Error())
			}
			return "", "", false, err
		}
		if locked || tok != "" || key != "" {
			return tok, key, locked, nil
		}
	}
	return "", "", false, nil
}

// Clone clones a repository (owner/repo slug or remote URL) into PROJECTS_ROOT/<owner>/<repo>
// or fetches origin updates into an existing matching mirror.
func (m *Manager) Clone(ctx context.Context, req contracts.ProjectCloneRequest) (*contracts.ProjectCloneResponse, error) {
	defer clearEphemeralCredentials(req.Credentials)
	spec, err := m.normalizeCloneSpec(req.Repo)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(m.projectsRoot) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "PROJECTS_ROOT is not configured")
	}
	prof, creds := req.Profile, req.Credentials
	if prof == nil {
		prof, creds = contracts.ProfileAuthFromContext(ctx)
	}
	if prof != nil {
		if err := contracts.ValidateProjectProfile(prof); err != nil {
			return nil, err
		}
		ctx = contracts.WithProfileAuth(ctx, prof, creds)
	} else if !m.hasTransitionalSpecAuth(ctx, spec) {
		return nil, contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("identity profile is required to clone %q", spec.Slug)).
			WithHint("Configure .devcontainer/agent-devcontainer/profile.json with 'profile init', or pass explicit profile flags to project_clone.")
	}

	resolvedDir := m.resolveOriginFirst(spec)
	targetDir := resolvedDir
	if targetDir == "" {
		targetDir = m.mirrorTargetDir(spec)
	}

	unlock := m.lockRepo(targetDir)
	defer unlock()

	// Re-check under the per-repo lock in case a concurrent clone just finished.
	if resolvedDir == "" {
		if again := m.resolveOriginFirst(spec); again != "" {
			resolvedDir = again
			targetDir = again
		} else if dirExists(filepath.Join(targetDir, ".git")) {
			resolvedDir = targetDir
		}
	}

	cloned := false
	if resolvedDir == "" {
		if err := m.cloneMirror(ctx, targetDir, spec); err != nil {
			return nil, err
		}
		resolvedDir = targetDir
		cloned = true
	} else {
		if err := m.syncExistingRepo(ctx, resolvedDir, spec, true); err != nil {
			return nil, err
		}
	}

	id, err := m.ResolveIdentity(ctx, resolvedDir)
	if err != nil {
		return nil, err
	}
	remoteURL := stripURLCredentials(readOriginRemoteURL(id.CanonicalRoot))
	if remoteURL == "" {
		remoteURL = stripURLCredentials(spec.CloneURL)
	}
	branch := m.currentRepoBranch(ctx, id.CanonicalRoot)

	return &contracts.ProjectCloneResponse{
		ProjectKey:   id.ProjectKey,
		ProjectLabel: id.ProjectLabel,
		RepoRoot:     id.CanonicalRoot,
		RemoteURL:    remoteURL,
		Branch:       branch,
		Cloned:       cloned,
	}, nil
}

// EnsureRepo resolves a project reference (local path, sticky label, owner/repo slug, or remote URL),
// auto-cloning missing remote repositories into PROJECTS_ROOT/<owner>/<repo> and fetching origin updates.
func (m *Manager) EnsureRepo(ctx context.Context, projectRef string, remoteHint string) (*contracts.ProjectIdentity, error) {
	trimmedRef := strings.TrimSpace(projectRef)
	trimmedHint := strings.TrimSpace(remoteHint)
	if trimmedRef == "" && trimmedHint == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "project identifier is required")
	}

	if err := checkNoTraversal(projectRef); err != nil {
		return nil, err
	}
	if err := checkNoTraversal(remoteHint); err != nil {
		return nil, err
	}

	var hintSpec *cloneSpec
	if trimmedHint != "" {
		var err error
		hintSpec, err = m.normalizeCloneSpec(trimmedHint)
		if err != nil {
			return nil, err
		}
	}

	var refSpec *cloneSpec
	if trimmedRef != "" {
		var err error
		refSpec, err = m.parseCloneSpecIfRemoteOrSlug(trimmedRef)
		if err != nil {
			return nil, err
		}
	}

	spec := mergeCloneSpecs(refSpec, hintSpec)

	// 1. Origin-first resolution before ambiguous basename fallback.
	var resolvedDir string
	if spec != nil {
		resolvedDir = m.resolveOriginFirst(spec)
	}

	// 2. If not resolved by exact owner/repo or matching origin, try local path/label/client-path resolution.
	if resolvedDir == "" && refSpec == nil && trimmedRef != "" {
		if cand, err := m.resolveProjectPathInput(trimmedRef); err == nil && dirExists(cand) {
			if spec != nil {
				if existingOrigin := readOriginRemoteURL(cand); existingOrigin == "" || matchesSpecOrigin(existingOrigin, spec) {
					resolvedDir = cand
				}
			} else {
				resolvedDir = cand
			}
		}
	}

	// 3. Fallback to origin-less PROJECTS_ROOT/<repo> when no remoteHint overrides it.
	if resolvedDir == "" && refSpec != nil && hintSpec == nil && refSpec.Owner != "" && m.projectsRoot != "" {
		byRepo := filepath.Join(m.projectsRoot, refSpec.Repo)
		if dirExists(byRepo) {
			existingOrigin := readOriginRemoteURL(byRepo)
			if existingOrigin == "" || matchesSpecOrigin(existingOrigin, refSpec) {
				resolvedDir = byRepo
			}
		}
	}

	// 4. Not found locally -> auto-clone when we have a valid slug/remote spec.
	if resolvedDir == "" {
		if spec == nil {
			return m.ResolveIdentity(ctx, trimmedRef)
		}
		if strings.TrimSpace(m.projectsRoot) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "PROJECTS_ROOT is not configured")
		}

		targetDir := m.mirrorTargetDir(spec)
		unlock := m.lockRepo(targetDir)
		defer unlock()

		if again := m.resolveOriginFirst(spec); again != "" {
			if err := m.syncExistingRepo(ctx, again, spec, false); err != nil {
				return nil, err
			}
			return m.ResolveIdentity(ctx, again)
		}
		if dirExists(filepath.Join(targetDir, ".git")) {
			if err := m.syncExistingRepo(ctx, targetDir, spec, false); err != nil {
				return nil, err
			}
			return m.ResolveIdentity(ctx, targetDir)
		}

		if err := m.cloneMirror(ctx, targetDir, spec); err != nil {
			return nil, err
		}
		return m.ResolveIdentity(ctx, targetDir)
	}

	// 5. Found locally -> serialize per-repo and sync origin if present.
	unlock := m.lockRepo(resolvedDir)
	defer unlock()

	if fileExists(filepath.Join(resolvedDir, ".git")) {
		if err := m.syncExistingRepo(ctx, resolvedDir, spec, false); err != nil {
			return nil, err
		}
	}
	return m.ResolveIdentity(ctx, resolvedDir)
}

func (m *Manager) cloneMirror(ctx context.Context, targetDir string, spec *cloneSpec) error {
	prof, _ := contracts.ProfileAuthFromContext(ctx)
	if prof != nil {
		if err := contracts.ValidateProjectProfile(prof); err != nil {
			return err
		}
	}
	primaryLookup, secondaryLookup := specLookupPair(spec, prof != nil)

	token, ramKey, ramLocked, err := m.resolveTokenForSpec(ctx, primaryLookup, secondaryLookup)
	if err != nil {
		return err
	}
	if ramLocked {
		return contracts.NewRAMLockedError(ramKey, contracts.SecretKindForge, "")
	}
	if strings.TrimSpace(token) == "" {
		return contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("identity profile is required to clone %q", spec.Slug)).
			WithHint("Configure .devcontainer/agent-devcontainer/profile.json with 'profile init'.")
	}

	uid, gid, applyOwner := resolveTargetOwner(filepath.Dir(targetDir), m.projectsRoot)
	existedBefore := fileExists(targetDir)
	if !existedBefore {
		if err := mkdirAllWithOwner(filepath.Dir(targetDir), 0o755, uid, gid, applyOwner); err != nil {
			return contracts.WrapError(contracts.ErrInternal, "create mirror parent directory", err)
		}
	}

	env := buildGitEnv(spec.ExtraHeaderKey, token)
	_, stderr, err := m.runGitCmd(ctx, "", env, "clone", spec.CloneURL, targetDir)
	if err != nil {
		if !existedBefore {
			_ = os.RemoveAll(targetDir)
		}
		if ramLocked {
			return contracts.NewRAMLockedError(ramKey, contracts.SecretKindForge, "")
		}
		msg := redactSecret(strings.TrimSpace(stderr), token)
		if msg == "" {
			msg = redactSecret(err.Error(), token)
		}
		return contracts.WrapError(
			contracts.ErrInternal,
			fmt.Sprintf("git clone %s failed: %s", stripURLCredentials(spec.CloneURL), msg),
			fmt.Errorf("%s", msg),
		)
	}

	// Mark daemon-owned mirror so subsequent EnsureRepo/Clone updates can checkout -B cleanly.
	mirrorMarker := filepath.Join(targetDir, ".git", "ado-mirror")
	if err := os.WriteFile(mirrorMarker, []byte("true\n"), 0o644); err != nil {
		return contracts.WrapError(contracts.ErrInternal, "write ado-mirror marker", err)
	}
	if applyOwner {
		chownPathRecursive(targetDir, uid, gid)
	}

	// Ensure default branch state is consistent (and handle empty/unborn repos cleanly).
	return m.ensureMirrorBranchAfterClone(ctx, targetDir, env)
}

func (m *Manager) ensureMirrorBranchAfterClone(ctx context.Context, repoDir string, env []string) error {
	// If HEAD already resolves to a commit, clone already checked out the default branch.
	if _, _, err := m.runGitCmd(ctx, repoDir, env, "rev-parse", "--verify", "HEAD"); err == nil {
		return nil
	}
	defaultBranch := m.resolveOriginDefaultBranch(ctx, repoDir, env)
	if defaultBranch == "" {
		// Unborn / empty remote repository: leave cleanly without failing on missing HEAD.
		return nil
	}
	if _, stderr, err := m.runGitCmd(ctx, repoDir, env, "checkout", "-B", defaultBranch, "origin/"+defaultBranch); err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("checkout default branch %s: %s", defaultBranch, strings.TrimSpace(stderr)), err)
	}
	return nil
}

func (m *Manager) syncExistingRepo(ctx context.Context, repoDir string, spec *cloneSpec, strictFetch bool) error {
	originURL := m.readGitOrigin(ctx, repoDir)
	if originURL == "" {
		return nil
	}

	prof, _ := contracts.ProfileAuthFromContext(ctx)
	if prof != nil {
		if err := contracts.ValidateProjectProfile(prof); err != nil {
			return err
		}
	}
	primary, secondary := originURL, ""
	if spec != nil && spec.Slug != "" {
		if prof != nil && spec.Owner != "" && spec.Repo != "" {
			primary, secondary = spec.Slug, originURL
		} else {
			secondary = spec.Slug
		}
	} else if prof != nil {
		if oSpec, oErr := m.parseCloneSpecIfRemoteOrSlug(originURL); oErr == nil && oSpec != nil && oSpec.Owner != "" && oSpec.Repo != "" {
			primary, secondary = oSpec.Slug, originURL
		}
	}
	token, ramKey, ramLocked, err := m.resolveTokenForRepo(ctx, repoDir, primary, secondary)
	if err != nil {
		return err
	}
	if ramLocked {
		return contracts.NewRAMLockedError(ramKey, contracts.SecretKindForge, "")
	}
	if strictFetch && strings.TrimSpace(token) == "" {
		return contracts.NewError(contracts.ErrIdentityMissing, "identity profile is required to refresh repository mirror").
			WithHint("Configure .devcontainer/agent-devcontainer/profile.json with 'profile init'.")
	}

	extraHeaderKey := extraHeaderKeyForURL(originURL)
	env := buildGitEnv(extraHeaderKey, token)

	_, stderr, err := m.runGitCmd(ctx, repoDir, env, "fetch", "origin", "--prune")
	if err != nil {
		if ramLocked {
			return contracts.NewRAMLockedError(ramKey, contracts.SecretKindForge, "")
		}
		redacted := redactSecret(strings.TrimSpace(stderr), token)
		if redacted == "" {
			redacted = redactSecret(err.Error(), token)
		}
		if !strictFetch {
			m.logWarning("warning: git fetch origin failed for %s: %s (continuing with cached HEAD)\n", repoDir, redacted)
			return nil
		}
		return contracts.WrapError(
			contracts.ErrInternal,
			fmt.Sprintf("git fetch origin failed: %s", redacted),
			fmt.Errorf("%s", redacted),
		)
	}

	defaultBranch := m.resolveOriginDefaultBranch(ctx, repoDir, env)
	if defaultBranch == "" {
		// Unborn / empty remote repository: nothing to check out.
		return nil
	}

	isMirror := fileExists(filepath.Join(repoDir, ".git", "ado-mirror"))
	if isMirror {
		if _, stderr, err := m.runGitCmd(ctx, repoDir, env, "checkout", "-B", defaultBranch, "origin/"+defaultBranch); err != nil {
			return contracts.WrapError(
				contracts.ErrInternal,
				fmt.Sprintf("checkout %s in mirror %s: %s", defaultBranch, repoDir, redactSecret(strings.TrimSpace(stderr), token)),
				fmt.Errorf("%s", redactSecret(err.Error(), token)),
			)
		}
		uid, gid, applyOwner := resolveTargetOwner(repoDir, m.projectsRoot)
		if applyOwner {
			chownPathRecursive(repoDir, uid, gid)
		}
		return nil
	}

	// User bind-mount checkout: fetch refs without overwriting dirty uncommitted edits.
	statusOut, _, statusErr := m.runGitCmd(ctx, repoDir, env, "status", "--porcelain")
	if statusErr == nil && strings.TrimSpace(statusOut) != "" {
		return nil
	}

	// Clean bind-mount checkout: fast-forward if on default branch (or unborn HEAD).
	if _, _, headErr := m.runGitCmd(ctx, repoDir, env, "rev-parse", "--verify", "HEAD"); headErr != nil {
		if _, stderr, err := m.runGitCmd(ctx, repoDir, env, "checkout", "-B", defaultBranch, "origin/"+defaultBranch); err != nil {
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("checkout %s: %s", defaultBranch, strings.TrimSpace(stderr)), err)
		}
		return nil
	}

	curBranch, _, _ := m.runGitCmd(ctx, repoDir, env, "symbolic-ref", "--short", "HEAD")
	curBranch = strings.TrimSpace(curBranch)
	if curBranch == defaultBranch {
		if _, _, ancErr := m.runGitCmd(ctx, repoDir, env, "merge-base", "--is-ancestor", "HEAD", "origin/"+defaultBranch); ancErr == nil {
			_, _, _ = m.runGitCmd(ctx, repoDir, env, "merge", "--ff-only", "origin/"+defaultBranch)
		}
	} else if curBranch != "" {
		// Update local default branch ref if fast-forwardable without disrupting the user's checked-out branch.
		localRef := "refs/heads/" + defaultBranch
		if _, _, refErr := m.runGitCmd(ctx, repoDir, env, "show-ref", "--verify", "--quiet", localRef); refErr == nil {
			if _, _, ancErr := m.runGitCmd(ctx, repoDir, env, "merge-base", "--is-ancestor", localRef, "origin/"+defaultBranch); ancErr == nil {
				_, _, _ = m.runGitCmd(ctx, repoDir, env, "update-ref", localRef, "origin/"+defaultBranch)
			}
		}
	}
	return nil
}

func (m *Manager) resolveOriginDefaultBranch(ctx context.Context, repoDir string, env []string) string {
	if out, _, err := m.runGitCmd(ctx, repoDir, env, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		candidate := strings.TrimPrefix(strings.TrimSpace(out), "origin/")
		if candidate != "" && candidate != "HEAD" {
			if _, _, refErr := m.runGitCmd(ctx, repoDir, env, "show-ref", "--verify", "--quiet", "refs/remotes/origin/"+candidate); refErr == nil {
				return candidate
			}
		}
	}
	for _, candidate := range []string{"main", "master"} {
		if _, _, err := m.runGitCmd(ctx, repoDir, env, "show-ref", "--verify", "--quiet", "refs/remotes/origin/"+candidate); err == nil {
			return candidate
		}
	}
	if out, _, err := m.runGitCmd(ctx, repoDir, env, "for-each-ref", "--format=%(refname:short)", "refs/remotes/origin"); err == nil {
		for _, line := range strings.Split(out, "\n") {
			ref := strings.TrimSpace(line)
			if ref == "" || ref == "origin/HEAD" {
				continue
			}
			if branch := strings.TrimPrefix(ref, "origin/"); branch != "" {
				return branch
			}
		}
	}
	return ""
}

func (m *Manager) currentRepoBranch(ctx context.Context, repoDir string) string {
	env := buildGitEnv("", "")
	if out, _, err := m.runGitCmd(ctx, repoDir, env, "symbolic-ref", "--short", "HEAD"); err == nil {
		if b := strings.TrimSpace(out); b != "" {
			return b
		}
	}
	if def := m.resolveOriginDefaultBranch(ctx, repoDir, env); def != "" {
		return def
	}
	return "main"
}

func (m *Manager) readGitOrigin(ctx context.Context, repoDir string) string {
	if urlStr := readOriginRemoteURL(repoDir); urlStr != "" {
		return urlStr
	}
	out, _, err := m.runGitCmd(ctx, repoDir, buildGitEnv("", ""), "remote", "get-url", "origin")
	if err == nil {
		return strings.TrimSpace(out)
	}
	return ""
}

func (m *Manager) resolveOriginFirst(spec *cloneSpec) string {
	if spec == nil {
		return ""
	}
	if m.projectsRoot != "" && spec.Owner != "" {
		direct := filepath.Join(m.projectsRoot, spec.Owner, spec.Repo)
		if dirExists(direct) {
			if existingOrigin := readOriginRemoteURL(direct); existingOrigin == "" || matchesSpecOrigin(existingOrigin, spec) {
				return direct
			}
		}
	}

	// Check label claims with exact URL match first, then slug match.
	claims := m.readLabelClaims()
	for _, claim := range claims {
		if !dirExists(claim.CanonicalRoot) {
			continue
		}
		if remoteURL := readOriginRemoteURL(claim.CanonicalRoot); remoteURL != "" && matchesExactRemoteURL(remoteURL, spec.CloneURL) {
			return claim.CanonicalRoot
		}
	}
	for _, claim := range claims {
		if !dirExists(claim.CanonicalRoot) {
			continue
		}
		if remoteURL := readOriginRemoteURL(claim.CanonicalRoot); remoteURL != "" && matchesSpecOrigin(remoteURL, spec) {
			return claim.CanonicalRoot
		}
	}

	// Check up to 2 levels deep under PROJECTS_ROOT with exact URL match first, then slug match.
	if m.projectsRoot != "" {
		dirs := m.listProjectDirs(2)
		for _, dir := range dirs {
			if remoteURL := readOriginRemoteURL(dir); remoteURL != "" && matchesExactRemoteURL(remoteURL, spec.CloneURL) {
				return dir
			}
		}
		for _, dir := range dirs {
			if remoteURL := readOriginRemoteURL(dir); remoteURL != "" && matchesSpecOrigin(remoteURL, spec) {
				return dir
			}
		}
		if spec.Owner == "" {
			byRepo := filepath.Join(m.projectsRoot, spec.Repo)
			if dirExists(byRepo) {
				if existingOrigin := readOriginRemoteURL(byRepo); existingOrigin == "" || matchesSpecOrigin(existingOrigin, spec) {
					return byRepo
				}
			}
		}
	}
	return ""
}

func (m *Manager) mirrorTargetDir(spec *cloneSpec) string {
	if spec.Owner != "" {
		return filepath.Join(m.projectsRoot, spec.Owner, spec.Repo)
	}
	return filepath.Join(m.projectsRoot, spec.Repo)
}

func (m *Manager) parseCloneSpecIfRemoteOrSlug(raw string) (*cloneSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "repository reference is required")
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(trimmed, "://") || strings.HasPrefix(lower, "git@") {
		return m.normalizeCloneSpec(trimmed)
	}
	norm := strings.ReplaceAll(trimmed, "\\", "/")
	if !isWindowsOrUNCPath(trimmed, norm) && !strings.HasPrefix(norm, "/") && !strings.HasPrefix(norm, ".") {
		if _, _, ok := parseOwnerRepoSlug(norm); ok {
			return m.normalizeCloneSpec(trimmed)
		}
	}
	return nil, nil
}

func (m *Manager) normalizeCloneSpec(raw string) (*cloneSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "repository reference is required")
	}
	if strings.ContainsAny(trimmed, " \t\r\n\x00") {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "repository reference must not contain whitespace")
	}
	if err := checkNoTraversal(trimmed); err != nil {
		return nil, err
	}

	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "file://") {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "file:// remote URLs are not allowed")
	}

	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "ssh://") {
		u, err := url.Parse(trimmed)
		if err != nil || strings.TrimSpace(u.Hostname()) == "" {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid remote URL %q", redactSecret(trimmed, "")))
		}
		scheme := strings.ToLower(u.Scheme)
		if (scheme == "http" || scheme == "https") && u.User != nil {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, "embedded credentials in remote URL are forbidden; use RAM auth")
		}
		owner, repo, err := extractOwnerRepoFromPath(u.Path)
		if err != nil {
			return nil, err
		}
		slug := repo
		if owner != "" {
			slug = owner + "/" + repo
		}
		return &cloneSpec{
			Raw:            trimmed,
			Slug:           slug,
			Owner:          owner,
			Repo:           repo,
			CloneURL:       trimmed,
			ExtraHeaderKey: extraHeaderKeyForURL(trimmed),
		}, nil
	}

	if strings.HasPrefix(lower, "git@") {
		if strings.Contains(trimmed, "\\") {
			return nil, contracts.NewError(contracts.ErrPathEscape, "invalid git@ remote URL")
		}
		rest := trimmed[len("git@"):]
		colonIdx := strings.IndexByte(rest, ':')
		if colonIdx <= 0 || colonIdx == len(rest)-1 {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid git@ remote URL %q", trimmed))
		}
		host := rest[:colonIdx]
		pathPart := rest[colonIdx+1:]
		if strings.ContainsAny(host, "/@") || strings.HasPrefix(pathPart, "/") {
			return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid git@ remote URL %q", trimmed))
		}
		owner, repo, err := extractOwnerRepoFromPath(pathPart)
		if err != nil {
			return nil, err
		}
		slug := repo
		if owner != "" {
			slug = owner + "/" + repo
		}
		return &cloneSpec{
			Raw:      trimmed,
			Slug:     slug,
			Owner:    owner,
			Repo:     repo,
			CloneURL: trimmed,
		}, nil
	}

	if strings.Contains(trimmed, "://") {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unsupported remote URL scheme %q", trimmed))
	}
	if strings.Contains(trimmed, "\\") || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, ".") || strings.Contains(trimmed, ":") {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid repository slug or URL %q", trimmed))
	}

	owner, repo, ok := parseOwnerRepoSlug(trimmed)
	if !ok {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid repository slug %q: expected owner/repo or remote URL", trimmed))
	}

	base := defaultGitHubCloneBaseURL
	if m != nil && strings.TrimSpace(m.cloneBaseURL) != "" {
		base = strings.TrimRight(strings.TrimSpace(m.cloneBaseURL), "/")
	}
	cloneURL := fmt.Sprintf("%s/%s/%s.git", base, owner, repo)
	return &cloneSpec{
		Raw:            trimmed,
		Slug:           owner + "/" + repo,
		Owner:          owner,
		Repo:           repo,
		CloneURL:       cloneURL,
		ExtraHeaderKey: extraHeaderKeyForURL(cloneURL),
		InputWasSlug:   true,
	}, nil
}

func extractOwnerRepoFromPath(rawPath string) (string, string, error) {
	cleaned := strings.Trim(rawPath, "/")
	if cleaned == "" {
		return "", "", contracts.NewError(contracts.ErrInvalidArgument, "remote URL path is empty")
	}
	segs := strings.Split(cleaned, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("invalid path segment %q in remote URL", seg))
		}
	}
	last := strings.TrimSuffix(segs[len(segs)-1], ".git")
	if last == "" || strings.HasPrefix(last, ".") || !cloneSegmentRe.MatchString(last) {
		return "", "", contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid repository name %q in remote URL", segs[len(segs)-1]))
	}
	if len(segs) == 1 {
		return "", last, nil
	}
	owner := segs[len(segs)-2]
	if owner == "" || strings.HasPrefix(owner, ".") || !cloneSegmentRe.MatchString(owner) {
		return "", "", contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid repository owner %q in remote URL", owner))
	}
	return owner, last, nil
}

func mergeCloneSpecs(refSpec, hintSpec *cloneSpec) *cloneSpec {
	if hintSpec == nil {
		return refSpec
	}
	if refSpec == nil {
		return hintSpec
	}
	merged := *hintSpec
	if refSpec.Owner != "" && refSpec.Repo != "" {
		merged.Owner = refSpec.Owner
		merged.Repo = refSpec.Repo
		merged.Slug = refSpec.Slug
		merged.InputWasSlug = refSpec.InputWasSlug
	}
	return &merged
}

func checkNoTraversal(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	norm := strings.ReplaceAll(trimmed, "\\", "/")
	for _, part := range strings.Split(norm, "/") {
		for _, sub := range strings.Split(part, ":") {
			if sub == ".." {
				return contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("repository reference %q contains parent traversal", raw))
			}
		}
	}
	return nil
}

func matchesExactRemoteURL(existing, target string) bool {
	a := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(existing), "/"), ".git")
	b := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(target), "/"), ".git")
	return a != "" && b != "" && strings.EqualFold(a, b)
}

func matchesSpecOrigin(remoteURL string, spec *cloneSpec) bool {
	if spec == nil {
		return false
	}
	if matchesExactRemoteURL(remoteURL, spec.CloneURL) {
		return true
	}
	if spec.Owner != "" {
		return matchesOriginSlug(remoteURL, spec.Owner, spec.Repo)
	}
	u := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(remoteURL), "/"), ".git")
	lowerU := strings.ToLower(u)
	lowerRepo := strings.ToLower(spec.Repo)
	return strings.HasSuffix(lowerU, "/"+lowerRepo) || strings.HasSuffix(lowerU, ":"+lowerRepo)
}

func extraHeaderKeyForURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return "http." + scheme + "://" + u.Host + "/.extraheader"
}

func buildGitEnv(extraHeaderKey, token string) []string {
	type cfgPair struct {
		key string
		val string
	}

	rawEnv := os.Environ()
	filtered := make([]string, 0, len(rawEnv)+8)
	existingKeys := make(map[int]string)
	existingVals := make(map[int]string)
	existingCount := 0

	for _, entry := range rawEnv {
		eq := strings.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		k := entry[:eq]
		v := entry[eq+1:]
		switch {
		case k == "GIT_TERMINAL_PROMPT":
			continue
		case k == "GIT_CONFIG_COUNT":
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				existingCount = n
			}
			continue
		case strings.HasPrefix(k, "GIT_CONFIG_KEY_"):
			if idx, err := strconv.Atoi(strings.TrimPrefix(k, "GIT_CONFIG_KEY_")); err == nil && idx >= 0 {
				existingKeys[idx] = v
			}
			continue
		case strings.HasPrefix(k, "GIT_CONFIG_VALUE_"):
			if idx, err := strconv.Atoi(strings.TrimPrefix(k, "GIT_CONFIG_VALUE_")); err == nil && idx >= 0 {
				existingVals[idx] = v
			}
			continue
		default:
			filtered = append(filtered, entry)
		}
	}

	var pairs []cfgPair
	for i := 0; i < existingCount; i++ {
		if k, ok := existingKeys[i]; ok {
			pairs = append(pairs, cfgPair{key: k, val: existingVals[i]})
		}
	}
	if strings.TrimSpace(token) != "" && extraHeaderKey != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		pairs = append(pairs, cfgPair{
			key: extraHeaderKey,
			val: "Authorization: Basic " + basic,
		})
	}

	filtered = append(filtered, "GIT_TERMINAL_PROMPT=0")
	if len(pairs) > 0 {
		filtered = append(filtered, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(pairs)))
		for i, p := range pairs {
			filtered = append(filtered,
				fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, p.key),
				fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, p.val),
			)
		}
	}
	return filtered
}

func (m *Manager) lockRepo(repoPath string) func() {
	key := canonicalLockKey(repoPath)
	m.repoLocksMu.Lock()
	if m.repoLocks == nil {
		m.repoLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := m.repoLocks[key]
	if !ok {
		mu = &sync.Mutex{}
		m.repoLocks[key] = mu
	}
	m.repoLocksMu.Unlock()

	mu.Lock()
	return mu.Unlock
}

func canonicalLockKey(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	cur := filepath.Clean(abs)
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func (m *Manager) runGitCmd(ctx context.Context, dir string, env []string, args ...string) (string, string, error) {
	fullArgs := append([]string{"-c", "safe.directory=*"}, args...)
	if m != nil && m.gitCmd != nil {
		return m.gitCmd(ctx, dir, env, fullArgs...)
	}
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = env
	} else {
		cmd.Env = buildGitEnv("", "")
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func (m *Manager) logWarning(format string, args ...any) {
	w := m.warnWriter
	if w == nil {
		w = os.Stderr
	}
	_, _ = fmt.Fprintf(w, format, args...)
}

func redactSecret(text, token string) string {
	out := text
	if trimmed := strings.TrimSpace(token); trimmed != "" {
		out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + trimmed))
		out = strings.ReplaceAll(out, basic, "[REDACTED]")
	}
	return cloneSecretRe.ReplaceAllString(out, "[REDACTED]")
}

func stripURLCredentials(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User == nil {
		return strings.TrimSpace(raw)
	}
	u.User = nil
	return u.String()
}
