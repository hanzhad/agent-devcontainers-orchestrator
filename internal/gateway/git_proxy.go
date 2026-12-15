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

const defaultGitUpstreamBaseURL = "https://github.com"

var gitTokenSanitizeRe = regexp.MustCompile(`(gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,}|Authorization:\s*Basic\s+[A-Za-z0-9+/=]+)`)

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
	policy       *gitPolicyStore
	upstreamBase *url.URL
	tokenFetcher func(ctx context.Context) (string, error)
	transport    http.RoundTripper
	lookup       func(ctx context.Context, host string) ([]net.IPAddr, error)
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
		baseTransport := &http.Transport{
			DisableCompression:    true,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 60 * time.Second,
		}
		if rawBase == defaultGitUpstreamBaseURL {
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
		tr = baseTransport
	}

	return &gitReverseProxy{
		policy:       policy,
		upstreamBase: parsedBase,
		tokenFetcher: fetcher,
		transport:    tr,
		lookup:       lookup,
	}, nil
}

func (p *gitReverseProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
