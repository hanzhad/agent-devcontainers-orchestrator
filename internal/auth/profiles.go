package auth

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

var (
	profileSecretTokenRe = regexp.MustCompile(`(?i)(gh[pousr]_[A-Za-z0-9_]+|github_pat_[A-Za-z0-9_]+)`)
	scpRemoteRe          = regexp.MustCompile(`^([A-Za-z0-9._-]+@)?([A-Za-z0-9.-]+):(.+)$`)
)

// ProfilesPath returns the canonical path to STATE_DIR/profiles.json.
func ProfilesPath(stateDir string) string {
	return filepath.Join(stateDir, "profiles.json")
}

// loadProfiles reads and strictly validates STATE_DIR/profiles.json.
// If profiles.json does not exist (or stateDir is empty), it returns an empty slice without error.
func (m *Manager) loadProfiles() ([]contracts.IdentityProfile, string, error) {
	stateDir := strings.TrimSpace(m.stateDir)
	if stateDir == "" {
		return nil, "", nil
	}
	pPath := ProfilesPath(stateDir)
	info, err := os.Stat(pPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, pPath, nil
		}
		return nil, pPath, contracts.WrapError(contracts.ErrAuthFailed, "stat profiles.json", err).WithLocation(pPath, 0, "")
	}
	if !info.Mode().IsRegular() {
		return nil, pPath, contracts.NewError(contracts.ErrAuthFailed, "profiles.json must be a regular file").WithLocation(pPath, 0, "")
	}

	raw, err := os.ReadFile(pPath)
	if err != nil {
		return nil, pPath, contracts.WrapError(contracts.ErrAuthFailed, "read profiles.json", err).WithLocation(pPath, 0, "")
	}

	if err := validateRawProfilesJSON(raw, pPath); err != nil {
		return nil, pPath, err
	}

	var parsed contracts.IdentityProfilesFile
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, pPath, contracts.WrapError(contracts.ErrAuthFailed, "parse profiles.json", err).WithLocation(pPath, 0, "")
	}
	if parsed.Version != 1 {
		return nil, pPath, contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("unsupported profiles.json version %d (expected 1)", parsed.Version),
		).WithLocation(pPath, 0, "version").
			WithHint("Set \"version\": 1 in STATE_DIR/profiles.json.")
	}

	for i, prof := range parsed.Profiles {
		if err := validateIdentityProfile(prof, i, pPath); err != nil {
			return nil, pPath, err
		}
	}

	return parsed.Profiles, pPath, nil
}

func validateRawProfilesJSON(raw []byte, pPath string) error {
	rawText := string(raw)
	if strings.Contains(strings.ToUpper(rawText), "-----BEGIN ") {
		return contracts.NewError(
			contracts.ErrAuthFailed,
			"profiles.json must not contain PEM private keys or headers",
		).WithLocation(pPath, 0, "").
			WithHint("Store private keys in RAM via 'devcontainer-orchestrator auth-unlock' instead of profiles.json.")
	}
	if profileSecretTokenRe.MatchString(rawText) || tokenPatternRe.MatchString(rawText) {
		return contracts.NewError(
			contracts.ErrAuthFailed,
			"profiles.json must not contain plaintext forge tokens",
		).WithLocation(pPath, 0, "").
			WithHint("Store forge tokens in RAM via 'devcontainer-orchestrator auth-unlock' instead of profiles.json.")
	}

	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return contracts.WrapError(contracts.ErrAuthFailed, "parse profiles.json", err).WithLocation(pPath, 0, "")
	}
	if err := scanJSONForForbiddenFields(doc, pPath); err != nil {
		return err
	}
	return nil
}

func scanJSONForForbiddenFields(v any, pPath string) error {
	switch node := v.(type) {
	case map[string]any:
		for k, val := range node {
			if strings.EqualFold(strings.TrimSpace(k), "gh_token") {
				return contracts.NewError(
					contracts.ErrAuthFailed,
					"profiles.json must not contain gh_token fields",
				).WithLocation(pPath, 0, "gh_token").
					WithHint("Remove gh_token from profiles.json and use forge_secret_source=ram with auth-unlock.")
			}
			if err := scanJSONForForbiddenFields(val, pPath); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range node {
			if err := scanJSONForForbiddenFields(item, pPath); err != nil {
				return err
			}
		}
	case string:
		if strings.Contains(strings.ToUpper(node), "-----BEGIN ") {
			return contracts.NewError(
				contracts.ErrAuthFailed,
				"profiles.json must not contain PEM private keys or headers",
			).WithLocation(pPath, 0, "")
		}
		if profileSecretTokenRe.MatchString(node) || tokenPatternRe.MatchString(node) {
			return contracts.NewError(
				contracts.ErrAuthFailed,
				"profiles.json must not contain plaintext forge tokens",
			).WithLocation(pPath, 0, "")
		}
	}
	return nil
}

func validateIdentityProfile(prof contracts.IdentityProfile, idx int, pPath string) error {
	pat := strings.TrimSpace(prof.Pattern)
	if pat == "" {
		return contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("profile[%d] is missing required pattern", idx),
		).WithLocation(pPath, 0, "pattern")
	}
	for _, cand := range expandProfilePatterns(pat) {
		if _, err := path.Match(cand, "github.com/owner/repo"); err != nil {
			return contracts.WrapError(
				contracts.ErrAuthFailed,
				fmt.Sprintf("profile[%d] has invalid pattern %q", idx, prof.Pattern),
				err,
			).WithLocation(pPath, 0, "pattern")
		}
	}

	if prof.ForgeAuth != "" {
		rawAuth := strings.ToLower(strings.TrimSpace(string(prof.ForgeAuth)))
		switch rawAuth {
		case string(contracts.AuthModeToken), string(contracts.AuthModeApp):
		case "ram":
			return contracts.NewError(
				contracts.ErrAuthFailed,
				fmt.Sprintf("profile[%d] legacy forge_auth=ram is no longer supported", idx),
			).WithLocation(pPath, 0, "forge_auth").
				WithHint("Use FORGE_AUTH=token with FORGE_SECRET_SOURCE=ram (default).")
		default:
			return contracts.NewError(
				contracts.ErrAuthFailed,
				fmt.Sprintf("profile[%d] has invalid forge_auth %q", idx, prof.ForgeAuth),
			).WithLocation(pPath, 0, "forge_auth")
		}
	}

	if prof.ForgeSecretSource != "" {
		rawSrc := strings.ToLower(strings.TrimSpace(string(prof.ForgeSecretSource)))
		if rawSrc != string(contracts.SecretSourceRAM) && rawSrc != string(contracts.SecretSourceFile) {
			return contracts.NewError(
				contracts.ErrAuthFailed,
				fmt.Sprintf("profile[%d] has invalid forge_secret_source %q", idx, prof.ForgeSecretSource),
			).WithLocation(pPath, 0, "forge_secret_source")
		}
	}

	if key := strings.TrimSpace(prof.ForgeSecretKey); key != "" {
		if strings.Contains(key, "..") || strings.ContainsAny(key, "/\\") || !isValidSecretKey(key) {
			return contracts.NewError(
				contracts.ErrAuthFailed,
				fmt.Sprintf("profile[%d] has invalid forge_secret_key %q", idx, prof.ForgeSecretKey),
			).WithLocation(pPath, 0, "forge_secret_key").
				WithHint("forge_secret_key must match ^[a-zA-Z0-9._-]+$ without path traversal.")
		}
	}

	if prof.GitSigningSource != "" {
		rawSign := strings.ToLower(strings.TrimSpace(string(prof.GitSigningSource)))
		if rawSign != string(contracts.SigningSourceRAM) &&
			rawSign != string(contracts.SigningSourceFile) &&
			rawSign != string(contracts.SigningSourceAuto) {
			return contracts.NewError(
				contracts.ErrAuthFailed,
				fmt.Sprintf("profile[%d] has invalid git_signing_source %q", idx, prof.GitSigningSource),
			).WithLocation(pPath, 0, "git_signing_source")
		}
	}

	if key := strings.TrimSpace(prof.GitSigningKey); key != "" {
		if strings.Contains(key, "..") || strings.ContainsAny(key, "/\\") || !isValidSecretKey(key) {
			return contracts.NewError(
				contracts.ErrAuthFailed,
				fmt.Sprintf("profile[%d] has invalid git_signing_key %q", idx, prof.GitSigningKey),
			).WithLocation(pPath, 0, "git_signing_key").
				WithHint("git_signing_key must match ^[a-zA-Z0-9._-]+$ without path traversal.")
		}
	}

	return nil
}

// NormalizeRemoteTarget normalizes remote URLs (https, http, ssh, git@host:owner/repo.git)
// and owner/repo slugs into lowercase "<host>/<owner>/<repo>" (defaulting host to "github.com").
func NormalizeRemoteTarget(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return "", false
	}
	if strings.Contains(s, "\\") || strings.Contains(s, "..") {
		return "", false
	}

	// Scheme-based URL: https://..., http://..., ssh://...
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", false
		}
		scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
		if scheme != "http" && scheme != "https" && scheme != "ssh" {
			return "", false
		}
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		repoPath := trimGitPath(u.Path)
		if host == "" || repoPath == "" {
			return "", false
		}
		return host + "/" + repoPath, true
	}

	// Reject Windows drive paths like C:/...
	if len(s) >= 2 && s[1] == ':' {
		return "", false
	}

	// SCP-style SSH remote: git@github.com:owner/repo.git
	if m := scpRemoteRe.FindStringSubmatch(s); len(m) == 4 {
		host := strings.ToLower(strings.TrimSpace(m[2]))
		repoPath := trimGitPath(m[3])
		if host == "" || repoPath == "" {
			return "", false
		}
		return host + "/" + repoPath, true
	}

	// Slug form: owner/repo or host/owner/repo
	if strings.Contains(s, ":") || strings.HasPrefix(s, "/") {
		return "", false
	}
	cleaned := trimGitPath(s)
	if cleaned == "" {
		return "", false
	}
	parts := strings.Split(cleaned, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	if len(parts) == 2 {
		return "github.com/" + cleaned, true
	}
	if len(parts) >= 3 {
		return cleaned, true
	}
	return "", false
}

func trimGitPath(p string) string {
	cleaned := strings.Trim(strings.TrimSpace(p), "/")
	cleaned = strings.ToLower(cleaned)
	if strings.HasSuffix(cleaned, ".git") {
		cleaned = strings.TrimSuffix(cleaned, ".git")
		cleaned = strings.Trim(cleaned, "/")
	}
	return cleaned
}

func expandProfilePatterns(pattern string) []string {
	pat := strings.ToLower(strings.TrimSpace(pattern))
	pat = strings.Trim(pat, "/")
	if strings.HasSuffix(pat, ".git") {
		pat = strings.TrimSuffix(pat, ".git")
		pat = strings.Trim(pat, "/")
	}
	if pat == "" {
		return nil
	}
	out := []string{pat}
	if !strings.Contains(pat, "://") && !strings.Contains(pat, ":") && strings.Count(pat, "/") == 1 {
		parts := strings.SplitN(pat, "/", 2)
		if parts[0] != "" && !strings.Contains(parts[0], ".") && parts[0] != "localhost" {
			out = append(out, "github.com/"+pat)
		}
	}
	return out
}

func nonWildcardPrefixLen(pattern string) int {
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*', '?', '[':
			return i
		}
	}
	return len(pattern)
}

// matchIdentityProfile matches remoteOrSlug case-insensitively against profiles using path.Match
// and picks the most specific match (exact > longest non-wildcard prefix > first matching rule).
func matchIdentityProfile(profiles []contracts.IdentityProfile, remoteOrSlug string) (contracts.IdentityProfile, bool) {
	target, ok := NormalizeRemoteTarget(remoteOrSlug)
	if !ok {
		return contracts.IdentityProfile{}, false
	}

	bestIdx := -1
	bestExact := false
	bestPrefixLen := -1

	for i, prof := range profiles {
		for _, cand := range expandProfilePatterns(prof.Pattern) {
			matched := false
			isExact := false
			prefixLen := nonWildcardPrefixLen(cand)

			if cand == "*" {
				matched = true
				prefixLen = 0
			} else if m, err := path.Match(cand, target); err == nil && m {
				matched = true
				isExact = !strings.ContainsAny(cand, "*?[") && cand == target
			}
			if !matched {
				continue
			}

			better := false
			switch {
			case bestIdx == -1:
				better = true
			case isExact && !bestExact:
				better = true
			case isExact == bestExact && prefixLen > bestPrefixLen:
				better = true
			}
			if better {
				bestIdx = i
				bestExact = isExact
				bestPrefixLen = prefixLen
			}
		}
	}

	if bestIdx < 0 {
		return contracts.IdentityProfile{}, false
	}
	return profiles[bestIdx], true
}

func applyProfileToEnvMap(dst map[string]string, p contracts.IdentityProfile) {
	setIfNonEmpty := func(k, v string) {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			dst[k] = trimmed
		}
	}
	setIfNonEmpty("GIT_USER_NAME", p.GitUserName)
	setIfNonEmpty("GIT_USER_EMAIL", p.GitUserEmail)
	setIfNonEmpty("FORGE_AUTH", string(p.ForgeAuth))
	setIfNonEmpty("FORGE_SECRET_SOURCE", string(p.ForgeSecretSource))
	setIfNonEmpty("FORGE_SECRET_KEY", p.ForgeSecretKey)
	setIfNonEmpty("FORGE_APP_ID", p.ForgeAppID)
	setIfNonEmpty("FORGE_APP_INSTALLATION_ID", p.ForgeAppInstallationID)
	setIfNonEmpty("FORGE_APP_KEY_FILE", p.ForgeAppKeyFile)
	setIfNonEmpty("FORGE_APP_REPOS", p.ForgeAppRepos)
	setIfNonEmpty("GIT_SIGNING_SOURCE", string(p.GitSigningSource))
	setIfNonEmpty("GIT_SIGNING_KEY", p.GitSigningKey)
	setIfNonEmpty("GIT_SIGNING_KEY_FILE", p.GitSigningKeyFile)
}

func readGitOriginURL(projectRoot string) string {
	root := strings.TrimSpace(projectRoot)
	if root == "" {
		return ""
	}
	configPath := resolveGitConfigPath(root)
	if configPath == "" {
		return ""
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}
	return parseGitOriginURL(raw)
}

func resolveGitConfigPath(projectRoot string) string {
	gitPath := filepath.Join(projectRoot, ".git")
	info, err := os.Stat(gitPath)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		return filepath.Join(gitPath, "config")
	}
	// Handle .git file (worktree/submodule) pointing via "gitdir: <path>".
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
		gitDir = filepath.Join(projectRoot, gitDir)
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

func parseGitOriginURL(raw []byte) string {
	scanner := bufio.NewScanner(strings.NewReader(string(raw)))
	inOrigin := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section := strings.TrimSpace(line[1 : len(line)-1])
			inOrigin = isGitRemoteOriginSection(section)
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

func isGitRemoteOriginSection(section string) bool {
	// Git config section format: remote "origin"
	fields := strings.Fields(section)
	if len(fields) != 2 {
		return false
	}
	if !strings.EqualFold(fields[0], "remote") {
		return false
	}
	sub := fields[1]
	if len(sub) >= 2 && ((sub[0] == '"' && sub[len(sub)-1] == '"') || (sub[0] == '\'' && sub[len(sub)-1] == '\'')) {
		sub = sub[1 : len(sub)-1]
	}
	return sub == "origin"
}
