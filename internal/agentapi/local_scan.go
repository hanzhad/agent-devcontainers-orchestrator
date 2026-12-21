package agentapi

import (
	"bufio"
	"bytes"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/config"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

var (
	localOwnerRepoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	localBareRepoRe  = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	localWinDriveRe  = regexp.MustCompile(`^[A-Za-z]:(/|\\|$)`)
)

// PrepareAcquireRequest validates any caller-supplied devcontainer_files and, when
// inline_json == "", config_source != "remote", and len(devcontainer_files) == 0,
// resolves the host project directory to auto-scan .devcontainer/ and extract a
// sanitized ProjectRemoteHint from .git/config.
func PrepareAcquireRequest(req contracts.AcquireRequest, workspaceRoot string) (contracts.AcquireRequest, error) {
	if len(req.DevcontainerFiles) > 0 {
		sanitized, err := config.ValidateAndSanitizeDevcontainerFiles(req.DevcontainerFiles)
		if err != nil {
			return req, err
		}
		req.DevcontainerFiles = sanitized
		return req, nil
	}

	configSource := strings.ToLower(strings.TrimSpace(string(req.ConfigSource)))
	if strings.TrimSpace(req.InlineJSON) != "" || configSource == string(contracts.ConfigSourceRemote) {
		return req, nil
	}

	hostDir := resolveHostProjectDir(req.Project, workspaceRoot)
	if hostDir == "" {
		return req, nil
	}

	if strings.TrimSpace(req.ProjectRemoteHint) == "" {
		if hint := extractSanitizedOriginHint(hostDir); hint != "" {
			req.ProjectRemoteHint = hint
		}
	}

	files, err := scanLocalDevcontainerDir(hostDir)
	if err != nil {
		return req, err
	}
	if len(files) > 0 {
		req.DevcontainerFiles = files
	}
	return req, nil
}

// ResolveClientProjectDir resolves a client project directory from a local path,
// owner/repo slug, remote URL, or bare project label under workspaceRoot.
func ResolveClientProjectDir(projectRef string, workspaceRoot string) string {
	if dir := resolveHostProjectDir(projectRef, workspaceRoot); dir != "" {
		return dir
	}
	if slug, ok := extractOwnerRepoSlug(projectRef); ok {
		return resolveHostProjectDir(slug, workspaceRoot)
	}
	return ""
}

func resolveHostProjectDir(projectRef string, workspaceRoot string) string {
	trimmed := strings.TrimSpace(projectRef)
	if trimmed == "" {
		return ""
	}

	// 1. Direct existing directory on the host.
	if info, err := os.Stat(trimmed); err == nil && info.IsDir() {
		return filepath.Clean(trimmed)
	}

	// Reject paths/URLs/traversal from workspace-root fallback.
	if strings.Contains(trimmed, "..") || strings.Contains(trimmed, "://") || strings.Contains(trimmed, "\\") {
		return ""
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, ".") || localWinDriveRe.MatchString(trimmed) {
		return ""
	}

	wsRoot := strings.TrimSpace(workspaceRoot)
	if wsRoot == "" {
		if wd, err := os.Getwd(); err == nil {
			wsRoot = wd
		}
	}
	if wsRoot == "" || !isExistingDir(wsRoot) {
		return ""
	}
	wsRoot = filepath.Clean(wsRoot)

	// 2. owner/repo slug -> check <wsRoot>/<owner>/<repo>, <wsRoot>/<repo>, and <wsRoot>.
	if owner, repo, ok := parseLocalOwnerRepo(trimmed); ok {
		candidates := []string{
			filepath.Join(wsRoot, owner, repo),
			filepath.Join(wsRoot, repo),
			wsRoot,
		}
		for i, cand := range candidates {
			if !isExistingDir(cand) {
				continue
			}
			origin := readLocalOriginURL(cand)
			if origin != "" {
				if matchesLocalOriginSlug(origin, owner, repo) {
					return cand
				}
				continue
			}
			// Without .git/config origin, accept <wsRoot>/<owner>/<repo> and <wsRoot>/<repo>,
			// or <wsRoot> itself when its directory name equals <repo>.
			if i < 2 || strings.EqualFold(filepath.Base(cand), repo) {
				return cand
			}
		}
		return ""
	}

	// 3. Bare project name/label -> check <wsRoot>/<repo> and <wsRoot>.
	if localBareRepoRe.MatchString(trimmed) {
		candidates := []string{
			filepath.Join(wsRoot, trimmed),
			wsRoot,
		}
		for i, cand := range candidates {
			if !isExistingDir(cand) {
				continue
			}
			origin := readLocalOriginURL(cand)
			if origin != "" {
				if matchesLocalOriginRepo(origin, trimmed) {
					return cand
				}
				continue
			}
			if i == 0 || strings.EqualFold(filepath.Base(cand), trimmed) {
				return cand
			}
		}
	}

	return ""
}

func scanLocalDevcontainerDir(hostDir string) (map[string]string, error) {
	dcDir := filepath.Join(hostDir, ".devcontainer")
	info, err := os.Lstat(dcDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrConfigValidation, "stat local .devcontainer directory", err).
			WithLocation(dcDir, 0, "")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, contracts.NewError(contracts.ErrPathEscape, "local .devcontainer must not be a symlink").
			WithLocation(dcDir, 0, "")
	}
	if !info.IsDir() {
		return nil, contracts.NewError(contracts.ErrConfigValidation, "local .devcontainer must be a directory").
			WithLocation(dcDir, 0, "")
	}

	rawFiles := make(map[string]string)
	seenLower := make(map[string]string)
	totalBytes := 0

	walkErr := filepath.WalkDir(dcDir, func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if p == dcDir {
			return nil
		}

		linfo, lerr := os.Lstat(p)
		if lerr != nil {
			return lerr
		}
		rel, rerr := filepath.Rel(dcDir, p)
		if rerr != nil {
			return rerr
		}
		slashRel := strings.ReplaceAll(rel, "\\", "/")

		if linfo.Mode()&os.ModeSymlink != 0 {
			return contracts.NewError(
				contracts.ErrPathEscape,
				fmt.Sprintf("symlink %q inside local .devcontainer is forbidden", slashRel),
			).WithLocation(p, 0, "")
		}
		if linfo.IsDir() {
			if strings.EqualFold(linfo.Name(), ".git") || strings.TrimRight(strings.ToLower(linfo.Name()), ".") == "secrets" {
				return filepath.SkipDir
			}
			return nil
		}
		if !linfo.Mode().IsRegular() {
			return contracts.NewError(
				contracts.ErrPathEscape,
				fmt.Sprintf("non-regular file %q inside local .devcontainer is forbidden", slashRel),
			).WithLocation(p, 0, "")
		}

		cleaned := path.Clean(slashRel)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
			return contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("unsafe local .devcontainer path %q", slashRel)).
				WithLocation(p, 0, "")
		}
		for _, seg := range strings.Split(cleaned, "/") {
			if seg == ".." || strings.EqualFold(seg, ".git") {
				if strings.EqualFold(seg, ".git") {
					return nil
				}
				return contracts.NewError(contracts.ErrPathEscape, fmt.Sprintf("unsafe local .devcontainer path %q", slashRel)).
					WithLocation(p, 0, "")
			}
		}

		if config.IsForbiddenDevcontainerSecretPath(cleaned) {
			return nil
		}

		lower := strings.ToLower(cleaned)
		if prev, exists := seenLower[lower]; exists {
			return contracts.NewError(
				contracts.ErrInvalidArgument,
				fmt.Sprintf("duplicate or case-colliding devcontainer file path %q (conflicts with %q)", cleaned, prev),
			).WithLocation(p, 0, "")
		}

		data, err := os.ReadFile(p)
		if err != nil {
			return contracts.WrapError(contracts.ErrConfigValidation, fmt.Sprintf("read local .devcontainer file %q", cleaned), err).
				WithLocation(p, 0, "")
		}

		if len(rawFiles)+1 > config.MaxDevcontainerFiles {
			return contracts.NewError(
				contracts.ErrInvalidArgument,
				fmt.Sprintf("local .devcontainer contains more than %d files", config.MaxDevcontainerFiles),
			).WithHint(fmt.Sprintf("Keep .devcontainer/ at or below %d files.", config.MaxDevcontainerFiles))
		}
		totalBytes += len(cleaned) + len(data)
		if totalBytes > config.MaxDevcontainerTotalBytes {
			return contracts.NewError(
				contracts.ErrInvalidArgument,
				fmt.Sprintf("local .devcontainer payload exceeds %d byte limit", config.MaxDevcontainerTotalBytes),
			).WithHint("Reduce .devcontainer/ file sizes so keys + contents stay at or below 1 MiB.")
		}

		seenLower[lower] = cleaned
		rawFiles[cleaned] = string(data)
		return nil
	})
	if walkErr != nil {
		if _, ok := contracts.AsEngineError(walkErr); ok {
			return nil, walkErr
		}
		return nil, contracts.WrapError(contracts.ErrConfigValidation, "scan local .devcontainer directory", walkErr).
			WithLocation(dcDir, 0, "")
	}

	if len(rawFiles) == 0 {
		return nil, nil
	}
	return config.ValidateAndSanitizeDevcontainerFiles(rawFiles)
}

func extractSanitizedOriginHint(hostDir string) string {
	raw := readLocalOriginURL(hostDir)
	if raw == "" {
		return ""
	}
	return sanitizeOriginRemoteURL(raw)
}

func sanitizeOriginRemoteURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n\x00") || strings.Contains(trimmed, "..") {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "ssh://") {
		u, err := url.Parse(trimmed)
		if err != nil || strings.TrimSpace(u.Hostname()) == "" {
			return ""
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme == "http" || scheme == "https" {
			u.User = nil
		} else if u.User != nil {
			if _, hasPass := u.User.Password(); hasPass {
				u.User = url.User(u.User.Username())
			}
		}
		return u.String()
	}
	if strings.HasPrefix(lower, "git@") {
		return trimmed
	}
	return ""
}

func readLocalOriginURL(repoRoot string) string {
	cfgPath := resolveLocalGitConfigPath(repoRoot)
	if cfgPath == "" {
		return ""
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return ""
	}
	return parseLocalGitOriginURL(raw)
}

func resolveLocalGitConfigPath(repoRoot string) string {
	gitPath := filepath.Join(repoRoot, ".git")
	info, err := os.Stat(gitPath)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		return filepath.Join(gitPath, "config")
	}
	raw, err := os.ReadFile(gitPath)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(raw))
	if len(line) < 7 || !strings.EqualFold(line[:7], "gitdir:") {
		return ""
	}
	gitDir := strings.TrimSpace(line[7:])
	if gitDir == "" {
		return ""
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoRoot, gitDir)
	}
	if commonRaw, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		commonDir := strings.TrimSpace(string(commonRaw))
		if commonDir != "" {
			if !filepath.IsAbs(commonDir) {
				commonDir = filepath.Join(gitDir, commonDir)
			}
			cfg := filepath.Join(commonDir, "config")
			if _, err := os.Stat(cfg); err == nil {
				return cfg
			}
		}
	}
	return filepath.Join(gitDir, "config")
}

func parseLocalGitOriginURL(raw []byte) string {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	inOrigin := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.TrimSpace(line[1 : len(line)-1])
			inOrigin = isLocalGitRemoteOriginSection(section)
			continue
		}
		if !inOrigin {
			continue
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		if !strings.EqualFold(key, "url") {
			continue
		}
		val := strings.TrimSpace(line[idx+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if val != "" {
			return val
		}
	}
	return ""
}

func isLocalGitRemoteOriginSection(section string) bool {
	fields := strings.Fields(section)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "remote") {
		return false
	}
	sub := fields[1]
	if len(sub) >= 2 && ((sub[0] == '"' && sub[len(sub)-1] == '"') || (sub[0] == '\'' && sub[len(sub)-1] == '\'')) {
		sub = sub[1 : len(sub)-1]
	}
	return sub == "origin"
}

func parseLocalOwnerRepo(ref string) (owner, repo string, ok bool) {
	trimmed := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(ref), "/"), ".git")
	if !localOwnerRepoRe.MatchString(trimmed) {
		return "", "", false
	}
	parts := strings.SplitN(trimmed, "/", 2)
	if parts[0] == "" || parts[1] == "" || strings.HasPrefix(parts[0], ".") || strings.HasPrefix(parts[1], ".") {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func matchesLocalOriginSlug(remoteURL, owner, repo string) bool {
	u := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(remoteURL), "/"), ".git")
	if u == "" {
		return false
	}
	target := strings.ToLower(owner + "/" + repo)
	lowerU := strings.ToLower(u)
	return strings.HasSuffix(lowerU, "/"+target) || strings.HasSuffix(lowerU, ":"+target)
}

func matchesLocalOriginRepo(remoteURL, repo string) bool {
	u := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(remoteURL), "/"), ".git")
	if u == "" {
		return false
	}
	target := strings.ToLower(repo)
	lowerU := strings.ToLower(u)
	return strings.HasSuffix(lowerU, "/"+target) || strings.HasSuffix(lowerU, ":"+target)
}

func isExistingDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
