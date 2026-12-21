package auth

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

var githubRepoTargetRe = regexp.MustCompile(`(?i)^(?:ado::)?(?:(?:https?|ssh)://(?:[^@/]+@)?(?:github\.com|[^/]+/github)/|(?:[^@/:]+@)?github\.com[:/])?([a-z0-9._-]+)/([a-z0-9._-]+?)(?:\.git)?/?$`)

func errMismatch(msg, hint string) error {
	return contracts.NewError(contracts.ErrIdentityMismatch, msg).WithHint(hint)
}
func (m *Manager) VerifyProfile(ctx context.Context, p *contracts.ProjectProfile, c *contracts.EphemeralCredentials, r []string, b bool) (*contracts.VerifiedIdentity, error) {
	return m.verifyWithSecrets(ctx, p, c, r, b, false)
}

func (m *Manager) InitProfile(ctx context.Context, req contracts.ProfileInitRequest) (*contracts.ProfileInitResponse, error) {
	if (req.GitUserName != "" && strings.TrimSpace(req.GitUserName) == "") || (req.GitUserEmail != "" && strings.TrimSpace(req.GitUserEmail) == "") {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "git_user_name and git_user_email must not be whitespace-only")
	}
	p := contracts.ProjectProfile{Version: contracts.ProfileJSONVersion, Auth: req.Auth, AppID: strings.TrimSpace(req.AppID), GitUserName: strings.TrimSpace(req.GitUserName), GitUserEmail: strings.TrimSpace(req.GitUserEmail), SecretSource: req.SecretSource, SecretKey: strings.TrimSpace(req.SecretKey), SecretFile: strings.TrimSpace(req.SecretFile), SigningSource: req.SigningSource, SigningKey: strings.TrimSpace(req.SigningKey), SigningFile: strings.TrimSpace(req.SigningFile)}
	v, err := m.verifyWithSecrets(ctx, &p, req.Credentials, req.TargetRepos, true, true)
	if err != nil {
		return nil, err
	}
	return &contracts.ProfileInitResponse{Profile: p, VerifiedLogin: v.Login, VerifiedDatabaseID: v.DatabaseID}, nil
}

func (m *Manager) verifyWithSecrets(ctx context.Context, p *contracts.ProjectProfile, creds *contracts.EphemeralCredentials, targetRepos []string, bypassCache, discover bool) (*contracts.VerifiedIdentity, error) {
	if p == nil {
		return nil, contracts.ValidateProjectProfile(nil)
	}
	cp := *p
	if discover {
		cp.GitUserName, cp.GitUserEmail = cmp.Or(p.GitUserName, "auto-discover"), cmp.Or(p.GitUserEmail, "1+auto-discover@users.noreply.github.com")
	}
	if err := contracts.ValidateProjectProfile(&cp); err != nil {
		return nil, err
	}
	seen, repos := make(map[string]bool, len(targetRepos)), make([]string, 0, len(targetRepos))
	for _, item := range targetRepos {
		if strings.TrimSpace(item) != "" {
			owner, repo, lower, err := parseGitHubOwnerRepo(item)
			if err != nil {
				return nil, err
			}
			if !seen[lower] {
				seen[lower], repos = true, append(repos, owner+"/"+repo)
			}
		}
	}
	slices.SortFunc(repos, func(a, b string) int { return cmp.Compare(strings.ToLower(a), strings.ToLower(b)) })
	forge, sign, err := m.resolveProfileSecrets(&cp, creds, true, true)
	if err != nil {
		return nil, err
	}
	defer zeroBytes(forge)
	defer zeroBytes(sign)
	m.cacheMu.RLock()
	e, ok := m.verifiedCache[computeVerifyCacheKey(p, forge, sign, repos)]
	m.cacheMu.RUnlock()
	if !bypassCache && ok && m.now().UTC().Before(e.exp) {
		return &e.val, nil
	}
	verifyFn := func() (*contracts.VerifiedIdentity, error) {
		return m.verifyTokenProfile(ctx, p, forge, sign, discover)
	}
	if p.Auth == contracts.AuthModeApp {
		verifyFn = func() (*contracts.VerifiedIdentity, error) { return m.verifyAppProfile(ctx, p, forge, repos, discover) }
	}
	v, err := verifyFn()
	if err != nil {
		return nil, err
	}
	if err := contracts.ValidateProjectProfile(p); err != nil {
		return nil, err
	}
	m.cacheMu.Lock()
	m.verifiedCache[computeVerifyCacheKey(p, forge, sign, repos)] = ttlEntry[contracts.VerifiedIdentity]{val: *v, exp: m.now().UTC().Add(verifyCacheTTL)}
	m.cacheMu.Unlock()
	return v, nil
}

func (m *Manager) verifyAppProfile(ctx context.Context, p *contracts.ProjectProfile, forge []byte, repos []string, discover bool) (*contracts.VerifiedIdentity, error) {
	rsaKey, _ := parseRSAPrivateKey(forge)
	jwtTok, err := signRS256JWT(p.AppID, rsaKey, m.now().UTC())
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrAuthFailed, "sign GitHub App JWT", err)
	}
	var res, bot ghJSON
	if _, err := m.ghCall(ctx, http.MethodGet, m.githubAPIBase+"/app", jwtTok, "", &res, "GitHub rejected App JWT on GET /app", "Verify app_id and the GitHub App private key match the registered GitHub App.", string(forge), jwtTok); err != nil {
		return nil, err
	}
	slug := strings.TrimSpace(res.Slug)
	if strconv.FormatInt(res.ID, 10) != p.AppID || slug == "" {
		return nil, errMismatch(fmt.Sprintf("GitHub App key belongs to app_id %d (slug %q), expected app_id %s", res.ID, slug, p.AppID), fmt.Sprintf("Set app_id=%q or supply the private key for app_id %s.", strconv.FormatInt(res.ID, 10), p.AppID))
	}
	minted, userBearer := make(map[int64]bool, len(repos)), ""
	for _, r := range repos {
		tokBytes, _, err := m.exchangeAppRepoToken(ctx, p.AppID, slug, jwtTok, nil, r, false, false, minted)
		if err != nil {
			return nil, err
		}
		userBearer = cmp.Or(userBearer, string(tokBytes))
		zeroBytes(tokBytes)
	}
	botLogin := slug + "[bot]"
	if _, err := m.ghCall(ctx, http.MethodGet, m.githubAPIBase+"/users/"+url.PathEscape(botLogin), userBearer, "", &bot, fmt.Sprintf("GitHub bot lookup for %q failed", botLogin), fmt.Sprintf("Verify GitHub App %q exists and bot account %q is active.", slug, botLogin), jwtTok, userBearer); err != nil {
		return nil, err
	}
	if bot.ID <= 0 {
		return nil, contracts.NewError(contracts.ErrAuthFailed, fmt.Sprintf("invalid GitHub bot user payload for %q", botLogin))
	}
	expName, expEmail := botLogin, fmt.Sprintf("%d+%s@users.noreply.github.com", bot.ID, botLogin)
	if discover {
		p.GitUserName, p.GitUserEmail = cmp.Or(p.GitUserName, expName), cmp.Or(p.GitUserEmail, expEmail)
	}
	if p.GitUserName != expName || p.GitUserEmail != expEmail {
		return nil, errMismatch(fmt.Sprintf("profile Git identity (%q <%s>) does not match GitHub App %q", p.GitUserName, p.GitUserEmail, botLogin), fmt.Sprintf("Update .devcontainer/agent-devcontainer/profile.json: expected git_user_name=%q and git_user_email=%q.", expName, expEmail))
	}
	return &contracts.VerifiedIdentity{Login: botLogin, DatabaseID: bot.ID, GitName: expName, GitEmail: expEmail}, nil
}

func sshPubPrefix(raw string) string {
	f := append(strings.Fields(raw), "", "")
	return strings.TrimSpace(f[0] + " " + f[1])
}

func (m *Manager) verifyTokenProfile(ctx context.Context, p *contracts.ProjectProfile, forge, sign []byte, discover bool) (*contracts.VerifiedIdentity, error) {
	pat := string(forge)
	pubRaw, _ := deriveSSHPublicKey(sign)
	normPub := sshPubPrefix(pubRaw)
	var u ghJSON
	if _, err := m.ghCall(ctx, http.MethodGet, m.githubAPIBase+"/user", pat, "", &u, "GitHub rejected token on GET /user", "Supply a valid GitHub personal access token matching profile.json.", pat); err != nil {
		return nil, err
	}
	login := strings.TrimSpace(u.Login)
	if u.ID <= 0 || login == "" {
		return nil, contracts.NewError(contracts.ErrAuthFailed, "GitHub GET /user returned incomplete account metadata")
	}
	noreply, pubEm := fmt.Sprintf("%d+%s@users.noreply.github.com", u.ID, login), strings.TrimSpace(u.Email)
	if discover {
		p.GitUserName, p.GitUserEmail = cmp.Or(p.GitUserName, strings.TrimSpace(u.Name), login), cmp.Or(p.GitUserEmail, noreply)
	}
	allowed := map[string]bool{strings.ToLower(noreply): true, strings.ToLower(pubEm): pubEm != ""}
	targetEmail := strings.ToLower(strings.TrimSpace(p.GitUserEmail))
	var list, keys []ghJSON
	if !allowed[targetEmail] {
		_, _ = m.ghCall(ctx, http.MethodGet, m.githubAPIBase+"/user/emails", pat, "", &list, "", "", pat)
		for _, e := range list {
			em := strings.ToLower(strings.TrimSpace(e.Email))
			allowed[em] = allowed[em] || (e.Verified && em != "")
		}
	}
	if !allowed[targetEmail] {
		return nil, errMismatch(fmt.Sprintf("git_user_email %q is not a verified email for GitHub account @%s", p.GitUserEmail, login), fmt.Sprintf("Update .devcontainer/agent-devcontainer/profile.json: expected git_user_email=%q (or a verified email on @%s).", noreply, login))
	}
	keyHint := fmt.Sprintf("Register public signing key '%s' under GitHub Settings -> SSH and GPG keys.", normPub)
	if _, err := m.ghCall(ctx, http.MethodGet, m.githubAPIBase+"/users/"+url.PathEscape(login)+"/ssh_signing_keys?per_page=100", pat, "", &keys, "GitHub SSH signing key lookup failed", keyHint, pat); err != nil {
		return nil, err
	}
	for _, entry := range keys {
		if sshPubPrefix(entry.Key) == normPub {
			return &contracts.VerifiedIdentity{Login: login, DatabaseID: u.ID, GitName: p.GitUserName, GitEmail: p.GitUserEmail}, nil
		}
	}
	return nil, errMismatch(fmt.Sprintf("SSH signing key is not registered on GitHub account @%s", login), keyHint)
}

func (m *Manager) exchangeAppRepoToken(ctx context.Context, appID, appSlug, jwtTok string, forge []byte, repoSlug string, useCache, scopeRepo bool, minted map[int64]bool) ([]byte, time.Time, error) {
	owner, repo, lower, err := parseGitHubOwnerRepo(repoSlug)
	if err != nil {
		return nil, time.Time{}, err
	}
	if jwtTok == "" {
		if rsaKey, kErr := parseRSAPrivateKey(forge); kErr != nil {
			return nil, time.Time{}, contracts.NewError(contracts.ErrInvalidArgument, "invalid GitHub App RSA private key: "+RedactSecrets(kErr.Error(), string(forge)))
		} else if jwtTok, err = signRS256JWT(appID, rsaKey, m.now().UTC()); err != nil {
			return nil, time.Time{}, contracts.WrapError(contracts.ErrAuthFailed, "sign GitHub App JWT", err)
		}
	}
	key, label := appID+"\x00"+lower, cmp.Or(appSlug, appID)
	m.cacheMu.RLock()
	e, cached := m.installCache[key]
	m.cacheMu.RUnlock()
	for attempt := 0; attempt < 2; attempt++ {
		instID := e.val
		var res ghJSON
		if !useCache || attempt > 0 || !cached || !m.now().UTC().Before(e.exp) {
			cached = false
			if _, err = m.ghCall(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/%s/installation", m.githubAPIBase, url.PathEscape(owner), url.PathEscape(repo)), jwtTok, "", &res, fmt.Sprintf("GitHub App %q is not installed on repository %s/%s", label, owner, repo), fmt.Sprintf("Install GitHub App %q on %s/%s in GitHub App settings.", label, owner, repo), jwtTok); err != nil {
				return nil, time.Time{}, err
			} else if res.ID <= 0 {
				return nil, time.Time{}, contracts.NewError(contracts.ErrAuthFailed, fmt.Sprintf("invalid installation response for %s/%s", owner, repo))
			}
			instID = res.ID
			m.cacheMu.Lock()
			m.installCache[key] = ttlEntry[int64]{val: instID, exp: m.now().UTC().Add(verifyCacheTTL)}
			m.cacheMu.Unlock()
		}
		if minted[instID] {
			return nil, time.Time{}, nil
		}
		reqBody, res := map[bool]string{true: fmt.Sprintf(`{"repositories":[%q]}`, repo)}[scopeRepo], ghJSON{}
		if _, err = m.ghCall(ctx, http.MethodPost, fmt.Sprintf("%s/app/installations/%d/access_tokens", m.githubAPIBase, instID), jwtTok, reqBody, &res, fmt.Sprintf("GitHub installation %d token mint failed", instID), "Verify the GitHub App installation is active and has repository permissions.", jwtTok); err != nil {
			if cached && contracts.IsCode(err, contracts.ErrIdentityMismatch) {
				continue
			}
			return nil, time.Time{}, err
		}
		if strings.TrimSpace(res.Token) == "" {
			return nil, time.Time{}, contracts.NewError(contracts.ErrAuthFailed, "GitHub installation token response missing token")
		}
		minted[instID] = true
		exp, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(res.ExpiresAt))
		if exp.IsZero() {
			exp = m.now().UTC().Add(1 * time.Hour)
		}
		return []byte(strings.TrimSpace(res.Token)), exp.UTC(), nil
	}
	return nil, time.Time{}, err
}

func (m *Manager) ghCall(ctx context.Context, method, reqURL, bearer, reqBody string, out any, mismatchMsg, mismatchHint string, redact ...string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, reqURL, strings.NewReader(reqBody))
	if err != nil {
		return 0, contracts.NewError(contracts.ErrAuthFailed, RedactSecrets(err.Error(), redact...))
	}
	for k, v := range map[string]string{"Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28", "Authorization": map[bool]string{true: "Bearer " + bearer}[bearer != ""], "Content-Type": map[bool]string{true: "application/json"}[reqBody != ""]} {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return 0, contracts.NewError(contracts.ErrAuthFailed, RedactSecrets("GitHub API request failed: "+err.Error(), redact...)).WithHint("Verify network connectivity to the GitHub API.")
	}
	rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	_ = resp.Body.Close()
	st := resp.StatusCode
	switch {
	case readErr != nil:
		return 0, contracts.NewError(contracts.ErrAuthFailed, RedactSecrets(readErr.Error(), redact...))
	case st == http.StatusForbidden && bearer != "" && strings.Contains(reqURL, "/ssh_signing_keys"):
		return m.ghCall(ctx, method, reqURL, "", reqBody, out, mismatchMsg, mismatchHint, redact...)
	case mismatchMsg != "" && (st == 401 || st == 403 || st == 404 || st == 422):
		return st, errMismatch(fmt.Sprintf("%s (HTTP %d)", mismatchMsg, st), mismatchHint)
	case mismatchMsg != "" && (st < 200 || st >= 300):
		return st, contracts.NewError(contracts.ErrAuthFailed, fmt.Sprintf("GitHub %s %s returned HTTP %d", method, RedactSecrets(reqURL, redact...), st))
	case out != nil && st >= 200 && st < 300 && json.Unmarshal(rawBody, out) != nil:
		return st, contracts.NewError(contracts.ErrAuthFailed, "decode GitHub API response")
	default:
		return st, nil
	}
}

func computeVerifyCacheKey(p *contracts.ProjectProfile, forge, sign []byte, repos []string) string {
	canon, _ := json.Marshal(p)
	fSum, sSum := sha256.Sum256(forge), sha256.Sum256(sign)
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%s", canon, fSum[:], sSum[:], strings.ToLower(strings.Join(repos, ",")))))
}
func parseGitHubOwnerRepo(raw string) (string, string, string, error) {
	m := githubRepoTargetRe.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) != 3 || strings.EqualFold(m[1], "github.com") || m[1] == "." || m[1] == ".." || m[2] == "." || m[2] == ".." {
		return "", "", "", contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid repository slug %q (expected owner/repo)", raw))
	}
	return m[1], m[2], strings.ToLower(m[1] + "/" + m[2]), nil
}
