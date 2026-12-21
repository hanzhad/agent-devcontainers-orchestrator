package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	defaultGitListenAddr = ":3129"
	gitPolicyFileName    = "git_policy.json"
	tokenSocketFileName  = "token.sock"
)

var (
	tokenRetryInitialBackoff = 200 * time.Millisecond
	tokenRetryMaxBackoff     = 1 * time.Second
	tokenRetryMaxElapsed     = 10 * time.Second
)

// GitRepoRule defines one repository allowed through a slot's GitHub reverse-proxy.
type GitRepoRule struct {
	Owner string             `json:"owner"`
	Repo  string             `json:"repo"`
	Mode  contracts.RepoMode `json:"mode"`
}

// GitTokenProvider mints a fresh forge token for a specific slot on demand.
type GitTokenProvider func(ctx context.Context, slotID string) (string, error)

// GitRepoTokenProvider mints a forge token scoped to targetRepo, or the primary slot repository when targetRepo is empty.
type GitRepoTokenProvider func(ctx context.Context, slotID, targetRepo string) (string, error)

type gitPolicyFilePayload struct {
	AuthMode contracts.AuthMode `json:"auth_mode,omitempty"`
	Repos    []GitRepoRule      `json:"repos"`
}

type tokenBrokerResponse struct {
	Token string `json:"token,omitempty"`
	Error string `json:"error,omitempty"`
}

type tokenBroker struct {
	sockPath string
	ln       net.Listener
	srv      *http.Server
	closeMu  sync.Mutex
	closed   bool
}

func newTokenBrokerClient(sockPath string) *tokenBroker {
	return &tokenBroker{sockPath: strings.TrimSpace(sockPath)}
}

// TokenForRepo queries GET http://unix/token?repo=<ownerRepo> over the local Unix socket without caching.
func (b *tokenBroker) TokenForRepo(ctx context.Context, ownerRepo string) (string, error) {
	if b == nil {
		return "", contracts.NewError(contracts.ErrAuthFailed, "git token socket is not configured")
	}
	return fetchTokenFromUnixSocketForRepo(ctx, b.sockPath, ownerRepo)
}

func startTokenBroker(sockPath, slotID string, provider func(ctx context.Context, slotID string) (string, error)) (*tokenBroker, error) {
	var repoProvider GitRepoTokenProvider
	if provider != nil {
		repoProvider = func(ctx context.Context, sID, _ string) (string, error) {
			return provider(ctx, sID)
		}
	}
	return startRepoTokenBroker(sockPath, slotID, repoProvider)
}

func startRepoTokenBroker(sockPath, slotID string, provider GitRepoTokenProvider) (*tokenBroker, error) {
	if strings.TrimSpace(sockPath) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "token broker socket path is required")
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, "create token broker auth dir", err)
	}
	_ = os.Remove(sockPath)

	listenAddr, closeDir, err := shortUnixSocketPath(sockPath)
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("prepare token broker socket %q", sockPath), err)
	}
	ln, err := net.Listen("unix", listenAddr)
	closeDir()
	if err != nil {
		return nil, contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("listen token broker socket %q", sockPath), err)
	}
	if uln, ok := ln.(*net.UnixListener); ok {
		uln.SetUnlinkOnClose(false)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, contracts.WrapError(contracts.ErrInternal, "chmod token broker socket 0600", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(tokenBrokerResponse{Error: "method not allowed"})
			return
		}
		if provider == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(tokenBrokerResponse{Error: "token provider not configured"})
			return
		}
		targetRepo := normalizeTargetRepo(r.URL.Query().Get("repo"))
		tok, err := provider(r.Context(), slotID, targetRepo)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(tokenBrokerResponse{Error: redactSecret(err.Error(), tok)})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(tokenBrokerResponse{Token: tok})
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	b := &tokenBroker{
		sockPath: sockPath,
		ln:       ln,
		srv:      srv,
	}

	go func() {
		if sErr := srv.Serve(ln); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) && !errors.Is(sErr, net.ErrClosed) {
			return
		}
	}()

	return b, nil
}

func (b *tokenBroker) Close() {
	if b == nil {
		return
	}
	b.closeMu.Lock()
	if b.closed {
		b.closeMu.Unlock()
		return
	}
	b.closed = true
	b.closeMu.Unlock()

	shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = b.srv.Shutdown(shutCtx)
	cancel()
	_ = b.ln.Close()
	_ = os.Remove(b.sockPath)
}

func fetchTokenFromUnixSocket(ctx context.Context, sockPath string) (string, error) {
	return fetchTokenFromUnixSocketForRepo(ctx, sockPath, "")
}

func fetchTokenFromUnixSocketForRepo(ctx context.Context, sockPath, ownerRepo string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(sockPath) == "" {
		return "", contracts.NewError(contracts.ErrAuthFailed, "git token socket is not configured")
	}

	initial := tokenRetryInitialBackoff
	if initial <= 0 {
		initial = 200 * time.Millisecond
	}
	maxBackoff := tokenRetryMaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = 1 * time.Second
	}
	if maxBackoff < initial {
		maxBackoff = initial
	}
	maxElapsed := tokenRetryMaxElapsed
	if maxElapsed <= 0 {
		maxElapsed = 10 * time.Second
	}

	start := time.Now()
	backoff := initial

	for {
		tok, err, retryable := fetchTokenFromUnixSocketOnce(ctx, sockPath, ownerRepo)
		if err == nil {
			return tok, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if !retryable {
			return "", err
		}
		remaining := maxElapsed - time.Since(start)
		if remaining <= 0 {
			return "", err
		}
		delay := backoff
		if delay > remaining {
			delay = remaining
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff <= 0 || backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func isRetryableTokenDialError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED)
}

func fetchTokenFromUnixSocketOnce(ctx context.Context, sockPath, ownerRepo string) (string, error, bool) {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		DialContext: func(dctx context.Context, _, _ string) (net.Conn, error) {
			dialAddr, closeDir, err := shortUnixSocketPath(sockPath)
			if err != nil {
				return nil, err
			}
			defer closeDir()
			return dialer.DialContext(dctx, "unix", dialAddr)
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   10 * time.Second,
	}
	reqURL := "http://unix/token?repo=" + url.QueryEscape(normalizeTargetRepo(ownerRepo))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return "", err, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("request slot git token: %w", err), isRetryableTokenDialError(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", fmt.Errorf("read slot git token response: %w", err), false
	}
	var payload tokenBrokerResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("decode slot git token response (status %d)", resp.StatusCode), false
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(payload.Error)
		if msg == "" {
			msg = fmt.Sprintf("token broker returned status %d", resp.StatusCode)
		}
		return "", fmt.Errorf("%s", msg), false
	}
	return strings.TrimSpace(payload.Token), nil, false
}

// shortUnixSocketPath avoids the 108-byte Linux sun_path limit for deeply nested
// StateDir paths (such as test TempDirs) by resolving through /proc/self/fd/<dirfd>/<base>.
func shortUnixSocketPath(sockPath string) (addr string, cleanup func(), err error) {
	noop := func() {}
	if runtime.GOOS != "linux" || len(sockPath) < 100 {
		return sockPath, noop, nil
	}
	dir := filepath.Dir(sockPath)
	base := filepath.Base(sockPath)
	f, err := os.Open(dir)
	if err != nil {
		return "", noop, err
	}
	return fmt.Sprintf("/proc/self/fd/%d/%s", f.Fd(), base), func() { _ = f.Close() }, nil
}

func normalizeTargetRepo(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "/") {
		s = strings.TrimSuffix(s, ".git")
	}
	return s
}

func normalizeGitAuthMode(mode contracts.AuthMode) contracts.AuthMode {
	switch contracts.AuthMode(strings.ToLower(strings.TrimSpace(string(mode)))) {
	case contracts.AuthModeApp:
		return contracts.AuthModeApp
	case contracts.AuthModeToken:
		return contracts.AuthModeToken
	default:
		return ""
	}
}

func writeGitPolicyFile(path string, repos []GitRepoRule) error {
	return writeGitPolicyFileWithMode(path, "", repos)
}

func writeGitPolicyFileWithMode(path string, authMode contracts.AuthMode, repos []GitRepoRule) error {
	payload := gitPolicyFilePayload{
		AuthMode: normalizeGitAuthMode(authMode),
		Repos:    normalizeGitRepoRules(repos),
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func normalizeGitRepoRules(repos []GitRepoRule) []GitRepoRule {
	byKey := make(map[string]GitRepoRule, len(repos))
	for _, r := range repos {
		owner := strings.TrimSpace(r.Owner)
		repo := strings.TrimSuffix(strings.TrimSpace(r.Repo), ".git")
		if owner == "" || repo == "" {
			continue
		}
		mode := r.Mode
		if mode != contracts.RepoModeRW {
			mode = contracts.RepoModeRO
		}
		key := strings.ToLower(owner + "/" + repo)
		if existing, ok := byKey[key]; ok {
			if existing.Mode == contracts.RepoModeRW || mode == contracts.RepoModeRW {
				existing.Mode = contracts.RepoModeRW
			}
			byKey[key] = existing
			continue
		}
		byKey[key] = GitRepoRule{
			Owner: owner,
			Repo:  repo,
			Mode:  mode,
		}
	}
	out := make([]GitRepoRule, 0, len(byKey))
	for _, r := range byKey {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		li := strings.ToLower(out[i].Owner + "/" + out[i].Repo)
		lj := strings.ToLower(out[j].Owner + "/" + out[j].Repo)
		return li < lj
	})
	return out
}
