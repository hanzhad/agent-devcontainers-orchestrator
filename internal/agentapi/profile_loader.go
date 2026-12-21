package agentapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

var (
	profileUTF8BOM       = []byte{0xef, 0xbb, 0xbf}
	githubOriginTargetRe = regexp.MustCompile(`(?i)^(?:ado::)?(?:(?:https?|ssh)://(?:[^@/]+@)?(?:github\.com|[^/]+/github)/|(?:[^@/:]+@)?github\.com[:/])([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?/?$`)
	anyRemoteSlugRe      = regexp.MustCompile(`(?i)(?:[:/])([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+?)(?:\.git)?/?$`)
	hexKey8Re            = regexp.MustCompile(`^[0-9a-f]{8}$`)
	profileGitignoreList = []string{"profile.json", "secrets/", ".env", "*.env", ".env.*", "*.pem", "*.key", "*.token", "*.pat", "*.secret", "id_rsa*", "id_ed25519*", "id_ecdsa*", "container_signing*"}
)

type profileInputFields struct {
	Auth          contracts.AuthMode      `json:"auth,omitempty"`
	AppID         string                  `json:"app_id,omitempty"`
	GitUserName   string                  `json:"git_user_name,omitempty"`
	GitUserEmail  string                  `json:"git_user_email,omitempty"`
	SecretSource  contracts.SecretSource  `json:"secret_source,omitempty"`
	SecretKey     string                  `json:"secret_key,omitempty"`
	SecretFile    string                  `json:"secret_file,omitempty"`
	SigningSource contracts.SigningSource `json:"signing_source,omitempty"`
	SigningKey    string                  `json:"signing_key,omitempty"`
	SigningFile   string                  `json:"signing_file,omitempty"`
}

type projectCloneActionInput struct {
	Repo        string `json:"repo"`
	ProfileJSON string `json:"profile_json,omitempty"`
	profileInputFields
}

type profileInitActionInput struct {
	Project string `json:"project,omitempty"`
	profileInputFields
}

func errInvalidAt(path, field, msg string) error {
	return contracts.NewError(contracts.ErrInvalidArgument, msg).WithLocation(path, 0, field)
}

// LoadClientProfile loads .devcontainer/agent-devcontainer/profile.json and any 0600 file secrets.
func LoadClientProfile(ctx context.Context, client contracts.EngineClient, opts ExecOptions, projectRef, slotTarget string) (*contracts.ProjectProfile, *contracts.EphemeralCredentials, error) {
	proj, slot, hostDir := strings.TrimSpace(projectRef), strings.TrimSpace(slotTarget), ""
	if proj != "" {
		hostDir = ResolveClientProjectDir(proj, opts.WorkspaceRoot)
	}
	if hostDir == "" && slot != "" && client != nil {
		var pool contracts.PoolStatusV1
		if err := client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{}, &pool); err != nil {
			return nil, nil, err
		}
		for _, sl := range pool.Slots {
			if sl.SlotID != slot {
				continue
			}
			if proj == "" && isRepoLessSlot(sl) {
				return nil, nil, nil
			}
			for _, cand := range slotProjectCandidates(sl) {
				if hostDir = ResolveClientProjectDir(cand, opts.WorkspaceRoot); hostDir != "" {
					break
				}
			}
			break
		}
	}
	if hostDir == "" {
		return nil, nil, nil
	}
	return loadWorkspaceProfile(hostDir, true)
}

// ResolveAuthUnlockKey resolves a RAM secret key from local profile.json when present.
func ResolveAuthUnlockKey(projectRef, workspaceRoot string, kind contracts.SecretKind) (string, bool, error) {
	hostDir := ResolveClientProjectDir(projectRef, workspaceRoot)
	if hostDir == "" {
		return "", false, nil
	}
	prof, _, err := loadWorkspaceProfile(hostDir, false)
	if err != nil || prof == nil {
		return "", false, err
	}
	switch {
	case kind == contracts.SecretKindForge && prof.SecretSource == contracts.SecretSourceRAM:
		return prof.SecretKey, true, nil
	case kind == contracts.SecretKindForge:
		return "", true, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("profile.json uses secret_source=%q; auth-unlock requires secret_source=\"ram\"", prof.SecretSource))
	case kind == contracts.SecretKindSigning && prof.Auth == contracts.AuthModeToken && prof.SigningSource == contracts.SigningSourceRAM:
		return prof.SigningKey, true, nil
	case kind == contracts.SecretKindSigning:
		return "", true, contracts.NewError(contracts.ErrInvalidArgument, "auth-unlock --kind signing requires auth=\"token\" with signing_source=\"ram\"")
	default:
		return "", true, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid secret kind %q", kind))
	}
}

func isRepoLessSlot(sl contracts.SlotTelemetryV1) bool {
	if len(sl.Repos) > 0 || strings.TrimSpace(sl.RepoRoot) != "" {
		return false
	}
	lbl := strings.TrimSpace(sl.ProjectLabel)
	return lbl == "" || (sl.ProjectKey != "" && (lbl == "inline-"+sl.ProjectKey || lbl == "local-"+sl.ProjectKey)) ||
		(strings.HasPrefix(lbl, "inline-") && hexKey8Re.MatchString(strings.TrimPrefix(lbl, "inline-"))) ||
		(strings.HasPrefix(lbl, "local-") && hexKey8Re.MatchString(strings.TrimPrefix(lbl, "local-")))
}

func slotProjectCandidates(sl contracts.SlotTelemetryV1) (out []string) {
	if len(sl.Repos) > 0 {
		if slug, ok := extractOwnerRepoSlug(sl.Repos[0].RemoteURL); ok {
			out = append(out, slug)
		}
		out = append(out, sl.Repos[0].Name)
	}
	lbl := strings.TrimSpace(sl.ProjectLabel)
	if sl.ProjectKey != "" && strings.HasSuffix(lbl, "_"+sl.ProjectKey) {
		out = append(out, strings.TrimSuffix(lbl, "_"+sl.ProjectKey))
	}
	return append(out, lbl, filepath.Base(strings.TrimSpace(sl.RepoRoot)))
}

func extractOwnerRepoSlug(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if owner, repo, ok := parseLocalOwnerRepo(s); ok {
		return owner + "/" + repo, true
	}
	if m := githubOriginTargetRe.FindStringSubmatch(s); len(m) == 3 {
		return m[1] + "/" + m[2], true
	}
	if strings.Contains(s, "://") || strings.Contains(s, "@") {
		if m := anyRemoteSlugRe.FindStringSubmatch(s); len(m) == 3 && m[1] != "." && m[1] != ".." && m[2] != "." && m[2] != ".." {
			return m[1] + "/" + m[2], true
		}
	}
	return "", false
}

func parseRegularProfileFile(profilePath string, allowMissing bool) (*contracts.ProjectProfile, error) {
	info, err := os.Lstat(profilePath)
	if os.IsNotExist(err) && allowMissing {
		return nil, nil
	} else if os.IsNotExist(err) {
		return nil, contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("profile.json %q was not found", profilePath))
	} else if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errInvalidAt(profilePath, "", "profile.json must be a regular file, not a symlink")
	}
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInvalidArgument, "read profile.json", err).WithLocation(profilePath, 0, "")
	}
	return contracts.ParseProjectProfileJSON(raw)
}

func loadWorkspaceProfile(hostDir string, loadSecrets bool) (*contracts.ProjectProfile, *contracts.EphemeralCredentials, error) {
	dcDir, agentDir := filepath.Join(hostDir, ".devcontainer"), filepath.Join(hostDir, ".devcontainer", "agent-devcontainer")
	if dcInfo, err := os.Lstat(dcDir); os.IsNotExist(err) {
		return nil, nil, nil
	} else if err != nil || !dcInfo.IsDir() {
		if err == nil && dcInfo.Mode()&os.ModeSymlink != 0 {
			if _, aErr := os.Lstat(agentDir); os.IsNotExist(aErr) {
				return nil, nil, nil
			}
		}
		return nil, nil, errInvalidAt(dcDir, "", ".devcontainer must be a real directory")
	}
	if agInfo, err := os.Lstat(agentDir); os.IsNotExist(err) {
		return nil, nil, nil
	} else if err != nil || agInfo.Mode()&os.ModeSymlink != 0 || !agInfo.IsDir() {
		return nil, nil, errInvalidAt(agentDir, "", ".devcontainer/agent-devcontainer must be a real directory")
	}
	prof, err := parseRegularProfileFile(filepath.Join(agentDir, "profile.json"), true)
	if err != nil || prof == nil || !loadSecrets {
		return prof, nil, err
	}
	creds, err := loadProfileCredentials(prof, agentDir, "")
	return prof, creds, err
}

func loadProfileCredentials(prof *contracts.ProjectProfile, primary, fallback string) (*contracts.EphemeralCredentials, error) {
	if prof == nil {
		return nil, nil
	}
	var creds contracts.EphemeralCredentials
	var err error
	if prof.SecretSource == contracts.SecretSourceFile {
		if creds.ForgeSecret, err = readSecureSecret(primary, fallback, prof.SecretFile, "secret_file"); err != nil {
			return nil, err
		}
	}
	if prof.Auth == contracts.AuthModeToken && prof.SigningSource == contracts.SigningSourceFile {
		if creds.SigningPrivateKey, err = readSecureSecret(primary, fallback, prof.SigningFile, "signing_file"); err != nil {
			return nil, err
		}
	}
	if creds.ForgeSecret == "" && creds.SigningPrivateKey == "" {
		return nil, nil
	}
	return &creds, nil
}

func readSecureSecret(primary, fallback, relPath, field string) (string, error) {
	cleanRel, err := contracts.ValidateProfileSecretRelPath(relPath, field)
	if err != nil {
		return "", err
	}
	var lastErr error = contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("%s %q was not found", field, relPath))
	for _, baseDir := range []string{strings.TrimSpace(primary), strings.TrimSpace(fallback)} {
		if baseDir == "" {
			continue
		}
		segs, cur, missing := strings.Split(cleanRel, "/"), baseDir, false
		for i, seg := range segs {
			cur = filepath.Join(cur, seg)
			info, lerr := os.Lstat(cur)
			switch {
			case os.IsNotExist(lerr):
				lastErr, missing = contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("%s %q was not found", field, cur)).WithLocation(cur, 0, field), true
			case lerr != nil || info.Mode()&os.ModeSymlink != 0:
				return "", errInvalidAt(cur, field, fmt.Sprintf("%s %q must not be a symlink", field, cur))
			case i < len(segs)-1 && !info.IsDir():
				return "", errInvalidAt(cur, field, fmt.Sprintf("%s parent %q must be a directory", field, cur))
			case i == len(segs)-1 && !info.Mode().IsRegular():
				return "", errInvalidAt(cur, field, fmt.Sprintf("%s %q must be a regular file", field, cur))
			case i == len(segs)-1 && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0:
				return "", contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("%s %q has insecure permissions %04o (expected 0600)", field, cur, info.Mode().Perm())).WithLocation(cur, 0, field).WithHint(fmt.Sprintf("Run 'chmod 600 %s'.", cur))
			}
			if missing {
				break
			}
		}
		if missing {
			continue
		}
		raw, rerr := os.ReadFile(cur)
		if rerr != nil {
			return "", contracts.WrapError(contracts.ErrInvalidArgument, fmt.Sprintf("read %s %q", field, cur), rerr).WithLocation(cur, 0, field)
		}
		if trimmed := strings.TrimSpace(strings.ReplaceAll(string(bytes.TrimPrefix(raw, profileUTF8BOM)), "\r\n", "\n")); trimmed != "" {
			return trimmed, nil
		}
		return "", errInvalidAt(cur, field, fmt.Sprintf("%s %q is empty", field, cur))
	}
	return "", lastErr
}

func (f profileInputFields) hasAny() bool {
	return strings.TrimSpace(string(f.Auth)+f.AppID+f.GitUserName+f.GitUserEmail+string(f.SecretSource)+f.SecretKey+f.SecretFile+string(f.SigningSource)+f.SigningKey+f.SigningFile) != ""
}

func (f profileInputFields) overlayOnto(base *contracts.ProjectProfile) contracts.ProjectProfile {
	p := contracts.ProjectProfile{Version: contracts.ProfileJSONVersion}
	if base != nil && strings.TrimSpace(string(f.Auth)) == "" {
		p = *base
	}
	p.Auth = contracts.AuthMode(cmp.Or(strings.TrimSpace(string(f.Auth)), string(p.Auth)))
	p.AppID, p.GitUserName, p.GitUserEmail = cmp.Or(strings.TrimSpace(f.AppID), p.AppID), cmp.Or(strings.TrimSpace(f.GitUserName), p.GitUserName), cmp.Or(strings.TrimSpace(f.GitUserEmail), p.GitUserEmail)
	if v := contracts.SecretSource(strings.TrimSpace(string(f.SecretSource))); v != "" {
		p.SecretSource, p.SecretKey, p.SecretFile = v, "", ""
	}
	if v := contracts.SigningSource(strings.TrimSpace(string(f.SigningSource))); v != "" {
		p.SigningSource, p.SigningKey, p.SigningFile = v, "", ""
	}
	p.SecretKey, p.SecretFile = cmp.Or(strings.TrimSpace(f.SecretKey), p.SecretKey), cmp.Or(strings.TrimSpace(f.SecretFile), p.SecretFile)
	p.SigningKey, p.SigningFile = cmp.Or(strings.TrimSpace(f.SigningKey), p.SigningKey), cmp.Or(strings.TrimSpace(f.SigningFile), p.SigningFile)
	return p
}

func resolveProjectCloneProfile(ctx context.Context, client contracts.EngineClient, opts ExecOptions, in projectCloneActionInput) (*contracts.ProjectProfile, *contracts.EphemeralCredentials, error) {
	wd, _ := os.Getwd()
	wsRoot, secretBase := cmp.Or(strings.TrimSpace(opts.WorkspaceRoot), wd), ""
	var baseProf *contracts.ProjectProfile
	if pJSON := strings.TrimSpace(in.ProfileJSON); pJSON != "" {
		if !filepath.IsAbs(pJSON) && wsRoot != "" {
			pJSON = filepath.Join(wsRoot, pJSON)
		}
		var err error
		if baseProf, err = parseRegularProfileFile(pJSON, false); err != nil {
			return nil, nil, err
		}
		secretBase = filepath.Dir(pJSON)
	}
	if in.hasAny() {
		p := in.overlayOnto(baseProf)
		if err := contracts.ValidateProjectProfile(&p); err != nil {
			return nil, nil, err
		}
		agentBase := filepath.Join(wsRoot, ".devcontainer", "agent-devcontainer")
		creds, err := loadProfileCredentials(&p, cmp.Or(secretBase, agentBase), wsRoot)
		return &p, creds, err
	}
	if baseProf != nil {
		creds, err := loadProfileCredentials(baseProf, secretBase, wsRoot)
		return baseProf, creds, err
	}
	return LoadClientProfile(ctx, client, opts, in.Repo, "")
}

func executeProfileInit(ctx context.Context, client contracts.EngineClient, opts ExecOptions, rawJSON json.RawMessage) (contracts.ProfileInitResponse, error) {
	var in profileInitActionInput
	if err := decodeStrictJSON(rawJSON, &in); err != nil {
		return contracts.ProfileInitResponse{}, err
	}
	if (in.GitUserName != "" && strings.TrimSpace(in.GitUserName) == "") || (in.GitUserEmail != "" && strings.TrimSpace(in.GitUserEmail) == "") {
		return contracts.ProfileInitResponse{}, contracts.NewError(contracts.ErrInvalidArgument, "git_user_name and git_user_email must not be whitespace-only")
	}
	wsDir, err := resolveProfileInitWorkspace(in.Project, opts.WorkspaceRoot)
	if err != nil {
		return contracts.ProfileInitResponse{}, err
	}
	checkProf := in.overlayOnto(nil)
	checkProf.GitUserName, checkProf.GitUserEmail = cmp.Or(checkProf.GitUserName, "auto-discover"), cmp.Or(checkProf.GitUserEmail, "1+auto-discover@users.noreply.github.com")
	if err := contracts.ValidateProjectProfile(&checkProf); err != nil {
		return contracts.ProfileInitResponse{}, err
	}
	agentDir := filepath.Join(wsDir, ".devcontainer", "agent-devcontainer")
	creds, err := loadProfileCredentials(&checkProf, agentDir, "")
	if err != nil {
		return contracts.ProfileInitResponse{}, err
	}
	var targetRepos []string
	if m := githubOriginTargetRe.FindStringSubmatch(strings.TrimSpace(readLocalOriginURL(wsDir))); len(m) == 3 {
		targetRepos = []string{m[1] + "/" + m[2]}
	}
	ipcReq := contracts.ProfileInitRequest{Project: wsDir, Auth: checkProf.Auth, AppID: checkProf.AppID, SecretSource: checkProf.SecretSource, SecretKey: checkProf.SecretKey, SecretFile: checkProf.SecretFile, SigningSource: checkProf.SigningSource, SigningKey: checkProf.SigningKey, SigningFile: checkProf.SigningFile, GitUserName: strings.TrimSpace(in.GitUserName), GitUserEmail: strings.TrimSpace(in.GitUserEmail), Credentials: creds, TargetRepos: targetRepos}
	var resp contracts.ProfileInitResponse
	if err := client.Call(ctx, contracts.MethodProfileInit, ipcReq, &resp); err != nil {
		return contracts.ProfileInitResponse{}, err
	}
	if err := contracts.ValidateProjectProfile(&resp.Profile); err != nil {
		return contracts.ProfileInitResponse{}, err
	}
	for _, dir := range []string{filepath.Join(wsDir, ".devcontainer"), agentDir} {
		if info, err := os.Lstat(dir); os.IsNotExist(err) {
			if mkErr := os.Mkdir(dir, 0o755); mkErr != nil {
				return contracts.ProfileInitResponse{}, contracts.WrapError(contracts.ErrInternal, "create .devcontainer/agent-devcontainer", mkErr)
			}
		} else if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return contracts.ProfileInitResponse{}, errInvalidAt(dir, "", fmt.Sprintf("%q must be a real directory", dir))
		}
	}
	profilePath := filepath.Join(agentDir, "profile.json")
	if info, err := os.Lstat(profilePath); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular()) {
		return contracts.ProfileInitResponse{}, errInvalidAt(profilePath, "", "profile.json must be a regular file, not a symlink")
	}
	formatted, err := json.MarshalIndent(resp.Profile, "", "  ")
	if err != nil {
		return contracts.ProfileInitResponse{}, contracts.WrapError(contracts.ErrInternal, "marshal profile.json", err)
	}
	if err := os.WriteFile(profilePath, append(formatted, '\n'), 0o644); err != nil {
		return contracts.ProfileInitResponse{}, contracts.WrapError(contracts.ErrInternal, "write profile.json", err)
	}
	giPath, updated, err := ensureProfileGitignore(agentDir)
	resp.ProfilePath, resp.GitignorePath, resp.GitignoreUpdated = profilePath, giPath, updated
	return resp, err
}

func resolveProfileInitWorkspace(projectArg, workspaceRoot string) (string, error) {
	wd, _ := os.Getwd()
	wsRoot, trimmed := cmp.Or(strings.TrimSpace(workspaceRoot), wd), strings.TrimSpace(projectArg)
	switch {
	case (trimmed == "" || trimmed == ".") && wsRoot != "" && isExistingDir(wsRoot):
		return filepath.Clean(wsRoot), nil
	case trimmed != "" && trimmed != "." && !filepath.IsAbs(trimmed) && wsRoot != "" && isExistingDir(filepath.Join(wsRoot, trimmed)):
		return filepath.Clean(filepath.Join(wsRoot, trimmed)), nil
	case trimmed != "" && trimmed != "." && isExistingDir(trimmed):
		return filepath.Clean(trimmed), nil
	}
	if resolved := ResolveClientProjectDir(trimmed, wsRoot); resolved != "" {
		return resolved, nil
	}
	return "", contracts.NewError(contracts.ErrProjectNotFound, fmt.Sprintf("client workspace directory %q does not exist", trimmed))
}

func ensureProfileGitignore(agentDir string) (string, bool, error) {
	giPath, existing := filepath.Join(agentDir, ".gitignore"), ""
	if info, err := os.Lstat(giPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", false, errInvalidAt(giPath, "", ".gitignore must be a regular file, not a symlink")
		}
		raw, rErr := os.ReadFile(giPath)
		if rErr != nil {
			return "", false, contracts.WrapError(contracts.ErrInternal, "read .gitignore", rErr)
		}
		existing = strings.ReplaceAll(string(raw), "\r\n", "\n")
	} else if !os.IsNotExist(err) {
		return "", false, contracts.WrapError(contracts.ErrInvalidArgument, "stat .gitignore", err)
	}
	lines, missing := strings.Split(existing, "\n"), []string(nil)
	for _, rule := range profileGitignoreList {
		if !slices.ContainsFunc(lines, func(l string) bool { return strings.TrimSpace(l) == rule }) {
			missing = append(missing, rule)
		}
	}
	if len(missing) == 0 && existing != "" {
		return giPath, false, nil
	}
	head := "# Keep local identity profiles and secret files untracked:\n"
	if existing != "" {
		head = strings.TrimRight(existing, "\n") + "\n"
	}
	if err := os.WriteFile(giPath, []byte(head+strings.Join(missing, "\n")+"\n"), 0o644); err != nil {
		return "", false, contracts.WrapError(contracts.ErrInternal, "write .gitignore", err)
	}
	return giPath, true, nil
}
