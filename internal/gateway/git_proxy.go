package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	defaultGitUpstreamBaseURL    = "https://github.com"
	defaultGitAPIUpstreamBaseURL = "https://api.github.com"
	prMergeBlockedMessage        = "PR merges are blocked inside slots; use the host merge gate (gate_merge)"
)

var gitTokenSanitizeRe = regexp.MustCompile(`(gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,}|Authorization:\s*(?:Basic|Bearer)\s+[A-Za-z0-9+/=._-]+)`)

type gitPolicyStore struct {
	mu          sync.RWMutex
	filePath    string
	lastModTime time.Time
	lastSize    int64
	rules       map[string]contracts.RepoMode
}

func newGitPolicyStore(filePath string) *gitPolicyStore {
	s := &gitPolicyStore{
		filePath: strings.TrimSpace(filePath),
		rules:    make(map[string]contracts.RepoMode),
	}
	s.reload()
	return s
}

func (s *gitPolicyStore) reload() {
	if s.filePath == "" {
		return
	}
	info, err := os.Stat(s.filePath)
	if err != nil {
		return
	}
	raw, err := os.ReadFile(s.filePath)
	if err != nil {
		return
	}
	var payload gitPolicyFilePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return
	}
	next := make(map[string]contracts.RepoMode, len(payload.Repos))
	for _, r := range normalizeGitRepoRules(payload.Repos) {
		key := strings.ToLower(r.Owner + "/" + r.Repo)
		next[key] = r.Mode
	}
	s.mu.Lock()
	s.rules = next
	s.lastModTime = info.ModTime()
	s.lastSize = info.Size()
	s.mu.Unlock()
}

func (s *gitPolicyStore) maybeReload() {
	if s.filePath == "" {
		return
	}
	info, err := os.Stat(s.filePath)
	if err != nil {
		return
	}
	s.mu.RLock()
	unchanged := info.ModTime().Equal(s.lastModTime) && info.Size() == s.lastSize
	s.mu.RUnlock()
	if !unchanged {
		s.reload()
	}
}

func (s *gitPolicyStore) lookup(owner, repo string) (contracts.RepoMode, bool) {
	s.maybeReload()
	key := strings.ToLower(strings.TrimSpace(owner) + "/" + strings.TrimSuffix(strings.TrimSpace(repo), ".git"))
	s.mu.RLock()
	mode, ok := s.rules[key]
	s.mu.RUnlock()
	return mode, ok
}

type gitReverseProxy struct {
	policy          *gitPolicyStore
	upstreamBase    *url.URL
	apiUpstreamBase *url.URL
	tokenFetcher    func(ctx context.Context) (string, error)
	transport       http.RoundTripper
	apiTransport    http.RoundTripper
	lookup          func(ctx context.Context, host string) ([]net.IPAddr, error)
}

func newGitReverseProxy(cfg ProxyConfig, policy *gitPolicyStore, lookup func(ctx context.Context, host string) ([]net.IPAddr, error)) (*gitReverseProxy, error) {
	rawBase := strings.TrimRight(strings.TrimSpace(cfg.GitUpstreamBaseURL), "/")
	if rawBase == "" {
		rawBase = defaultGitUpstreamBaseURL
	}
	parsedBase, err := url.Parse(rawBase)
	if err != nil || parsedBase.Scheme == "" || parsedBase.Host == "" {
		return nil, contracts.WrapError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid git upstream base URL %q", rawBase), err)
	}

	rawAPIBase := strings.TrimRight(strings.TrimSpace(cfg.GitAPIUpstreamBaseURL), "/")
	if rawAPIBase == "" {
		rawAPIBase = defaultGitAPIUpstreamBaseURL
	}
	parsedAPIBase, err := url.Parse(rawAPIBase)
	if err != nil || parsedAPIBase.Scheme == "" || parsedAPIBase.Host == "" {
		return nil, contracts.WrapError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid git API upstream base URL %q", rawAPIBase), err)
	}

	fetcher := cfg.GitTokenFetcher
	if fetcher == nil {
		sockPath := strings.TrimSpace(cfg.GitTokenSocket)
		fetcher = func(ctx context.Context) (string, error) {
			return fetchTokenFromUnixSocket(ctx, sockPath)
		}
	}

	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}

	tr := cfg.GitTransport
	if tr == nil {
		tr = newGitUpstreamTransport(rawBase == defaultGitUpstreamBaseURL, lookup)
	}
	apiTr := cfg.GitTransport
	if apiTr == nil {
		apiTr = newGitUpstreamTransport(rawAPIBase == defaultGitAPIUpstreamBaseURL, lookup)
	}

	return &gitReverseProxy{
		policy:          policy,
		upstreamBase:    parsedBase,
		apiUpstreamBase: parsedAPIBase,
		tokenFetcher:    fetcher,
		transport:       tr,
		apiTransport:    apiTr,
		lookup:          lookup,
	}, nil
}

func newGitUpstreamTransport(ssrfGuard bool, lookup func(ctx context.Context, host string) ([]net.IPAddr, error)) *http.Transport {
	baseTransport := &http.Transport{
		DisableCompression:    true,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	if ssrfGuard {
		baseTransport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := splitHostPortWithDefault(addr, "443")
			if err != nil {
				return nil, err
			}
			addrs, err := lookup(ctx, host)
			if err != nil || len(addrs) == 0 {
				return nil, fmt.Errorf("resolve %q: %w", host, err)
			}
			for _, a := range addrs {
				if IsBlockedIP(a.IP) {
					return nil, contracts.NewError(contracts.ErrSSRFBlocked, fmt.Sprintf("resolved IP %s for %q is blocked", a.IP.String(), host))
				}
			}
			return dialValidatedIP(ctx, addrs[0].IP, port)
		}
	}
	return baseTransport
}

func (p *gitReverseProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
		p.serveGitHubAPI(w, r)
		return
	}
	owner, repo, rest, ok := parseGitHubProxyPath(r.URL.Path, r.URL.RawPath)
	if !ok {
		http.Error(w, "invalid git proxy path", http.StatusForbidden)
		return
	}

	mode, allowed := p.policy.lookup(owner, repo)
	if !allowed {
		http.Error(w, fmt.Sprintf("repository %s/%s is not allowed for this slot", owner, strings.TrimSuffix(repo, ".git")), http.StatusForbidden)
		return
	}

	if isGitPushRequest(rest, r.URL.Query()) && mode != contracts.RepoModeRW {
		http.Error(w, fmt.Sprintf("push to read-only repository %s/%s is forbidden", owner, strings.TrimSuffix(repo, ".git")), http.StatusForbidden)
		return
	}

	token, err := p.tokenFetcher(r.Context())
	if err != nil {
		http.Error(w, "git authentication failed: "+redactSecret(err.Error(), token), http.StatusBadGateway)
		return
	}

	upstreamURL := *p.upstreamBase
	upstreamPath := "/" + owner + "/" + repo
	if rest != "" {
		upstreamPath += "/" + rest
	}
	upstreamURL.Path = strings.TrimRight(p.upstreamBase.Path, "/") + upstreamPath
	upstreamURL.RawPath = ""
	upstreamURL.RawQuery = r.URL.RawQuery

	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL.String(), r.Body)
	if err != nil {
		http.Error(w, "build upstream git request failed", http.StatusBadGateway)
		return
	}
	outReq.ContentLength = r.ContentLength

	copyHeaders(outReq.Header, r.Header)
	stripHopByHopHeaders(outReq.Header)
	// Always strip any client-supplied credentials before injecting the brokered token.
	outReq.Header.Del("Authorization")
	outReq.Header.Del("Cookie")
	if token != "" {
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		outReq.Header.Set("Authorization", "Basic "+basic)
	}

	client := &http.Client{
		Transport: p.transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Do(outReq)
	if err != nil {
		http.Error(w, "upstream git request failed: "+redactSecret(err.Error(), token), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	stripHopByHopHeaders(resp.Header)
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func parseGitHubProxyPath(decodedPath, rawPath string) (owner, repo, rest string, ok bool) {
	if rawPath != "" {
		lo := strings.ToLower(rawPath)
		if strings.Contains(lo, "%2f") || strings.Contains(lo, "%5c") || strings.Contains(rawPath, "..") {
			return "", "", "", false
		}
	}
	if strings.ContainsRune(decodedPath, 0) || strings.Contains(decodedPath, "\\") {
		return "", "", "", false
	}
	if !strings.HasPrefix(decodedPath, "/github/") {
		return "", "", "", false
	}
	trimmed := strings.TrimPrefix(decodedPath, "/github/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 2 {
		return "", "", "", false
	}
	for _, seg := range parts {
		if seg == ".." || seg == "." {
			return "", "", "", false
		}
	}
	owner = strings.TrimSpace(parts[0])
	repo = strings.TrimSpace(parts[1])
	if owner == "" || repo == "" || strings.TrimSuffix(repo, ".git") == "" {
		return "", "", "", false
	}
	if len(parts) > 2 {
		rest = strings.Join(parts[2:], "/")
	}
	return owner, repo, rest, true
}

func isGitPushRequest(rest string, query url.Values) bool {
	if strings.EqualFold(strings.TrimSpace(query.Get("service")), "git-receive-pack") {
		return true
	}
	cleanRest := strings.Trim(strings.ToLower(rest), "/")
	if cleanRest == "git-receive-pack" || strings.HasSuffix(cleanRest, "/git-receive-pack") || strings.Contains(cleanRest, "/git-receive-pack/") {
		return true
	}
	return false
}

func copyHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func redactSecret(text, token string) string {
	out := text
	if len(token) >= 4 {
		out = strings.ReplaceAll(out, token, "[REDACTED]")
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		out = strings.ReplaceAll(out, basic, "[REDACTED]")
	}
	return gitTokenSanitizeRe.ReplaceAllString(out, "[REDACTED]")
}

type githubAPIRoute struct {
	isRepoScoped bool
	owner        string
	repo         string
	upstreamPath string
	readOnlyOnly bool
	mergeBlocked bool
}

func (p *gitReverseProxy) serveGitHubAPI(w http.ResponseWriter, r *http.Request) {
	route, ok := parseGitHubAPIPath(r.URL.Path, r.URL.RawPath)
	if !ok {
		if route.mergeBlocked {
			writeAPIErrorJSON(w, http.StatusForbidden, prMergeBlockedMessage)
			return
		}
		writeAPIErrorJSON(w, http.StatusForbidden, "GitHub API path is not allowed for this slot")
		return
	}

	isReadMethod := r.Method == http.MethodGet || r.Method == http.MethodHead
	if route.readOnlyOnly && !isReadMethod {
		writeAPIErrorJSON(w, http.StatusForbidden, fmt.Sprintf("HTTP method %s is not allowed for this GitHub API endpoint", r.Method))
		return
	}

	if route.isRepoScoped {
		mode, allowed := p.policy.lookup(route.owner, route.repo)
		if !allowed {
			writeAPIErrorJSON(w, http.StatusForbidden, fmt.Sprintf("repository %s/%s is not allowed for this slot", route.owner, route.repo))
			return
		}
		if !isReadMethod && mode != contracts.RepoModeRW {
			writeAPIErrorJSON(w, http.StatusForbidden, fmt.Sprintf("write API request to read-only repository %s/%s is forbidden", route.owner, route.repo))
			return
		}
	}

	token, err := p.tokenFetcher(r.Context())
	if err != nil {
		writeAPIErrorJSON(w, http.StatusBadGateway, "github API authentication failed: "+redactSecret(err.Error(), token))
		return
	}

	upstreamURL := *p.apiUpstreamBase
	upstreamURL.Path = strings.TrimRight(p.apiUpstreamBase.Path, "/") + route.upstreamPath
	upstreamURL.RawPath = ""
	upstreamURL.RawQuery = r.URL.RawQuery

	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, upstreamURL.String(), r.Body)
	if err != nil {
		writeAPIErrorJSON(w, http.StatusBadGateway, "build upstream github API request failed")
		return
	}
	outReq.ContentLength = r.ContentLength

	copyHeaders(outReq.Header, r.Header)
	stripHopByHopHeaders(outReq.Header)
	outReq.Header.Del("Authorization")
	outReq.Header.Del("Cookie")
	if token != "" {
		outReq.Header.Set("Authorization", "Bearer "+token)
	}
	if accept := strings.TrimSpace(outReq.Header.Get("Accept")); accept == "" || accept == "*/*" {
		outReq.Header.Set("Accept", "application/vnd.github+json")
	}
	if strings.TrimSpace(outReq.Header.Get("X-GitHub-Api-Version")) == "" {
		outReq.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	if strings.TrimSpace(outReq.Header.Get("User-Agent")) == "" {
		outReq.Header.Set("User-Agent", "ado-gateway")
	}

	client := &http.Client{
		Transport: p.apiTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	resp, err := client.Do(outReq)
	if err != nil {
		writeAPIErrorJSON(w, http.StatusBadGateway, "upstream github API request failed: "+redactSecret(err.Error(), token))
		return
	}
	defer resp.Body.Close()

	stripHopByHopHeaders(resp.Header)
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func parseGitHubAPIPath(decodedPath, rawPath string) (githubAPIRoute, bool) {
	if rawPath != "" {
		lo := strings.ToLower(rawPath)
		if strings.Contains(lo, "%2f") || strings.Contains(lo, "%5c") || strings.Contains(lo, "%2e") || strings.Contains(rawPath, "..") {
			return githubAPIRoute{}, false
		}
	}
	if strings.ContainsRune(decodedPath, 0) || strings.Contains(decodedPath, "\\") {
		return githubAPIRoute{}, false
	}
	if !strings.HasPrefix(decodedPath, "/api/") {
		return githubAPIRoute{}, false
	}

	trimmed := strings.TrimSuffix(strings.TrimPrefix(decodedPath, "/api/"), "/")
	if trimmed == "" {
		return githubAPIRoute{}, false
	}
	parts := strings.Split(trimmed, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return githubAPIRoute{}, false
		}
	}

	if len(parts) == 1 && (parts[0] == "user" || parts[0] == "rate_limit") {
		return githubAPIRoute{
			isRepoScoped: false,
			upstreamPath: "/" + parts[0],
			readOnlyOnly: true,
		}, true
	}

	if len(parts) < 3 || parts[0] != "repos" {
		return githubAPIRoute{}, false
	}

	owner := strings.TrimSpace(parts[1])
	repo := strings.TrimSpace(parts[2])
	if owner == "" || repo == "" {
		return githubAPIRoute{}, false
	}

	rest := parts[3:]
	if len(rest) == 0 {
		return githubAPIRoute{
			isRepoScoped: true,
			owner:        owner,
			repo:         repo,
			upstreamPath: "/repos/" + owner + "/" + repo,
			readOnlyOnly: true,
		}, true
	}

	switch rest[0] {
	case "pulls":
		if len(rest) >= 3 && (strings.EqualFold(rest[2], "merge") || strings.EqualFold(rest[2], "auto-merge")) {
			return githubAPIRoute{mergeBlocked: true}, false
		}
	case "issues", "commits", "branches", "check-runs", "statuses", "labels", "milestones", "releases", "compare":
		// allowed repo sub-resources
	case "actions":
		if len(rest) < 2 || rest[1] != "runs" {
			return githubAPIRoute{}, false
		}
	default:
		return githubAPIRoute{}, false
	}

	return githubAPIRoute{
		isRepoScoped: true,
		owner:        owner,
		repo:         repo,
		upstreamPath: "/repos/" + strings.Join(parts[1:], "/"),
	}, true
}

func writeAPIErrorJSON(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
}
