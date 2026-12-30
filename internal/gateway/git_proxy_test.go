package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func TestGitReverseProxy_PolicyAuthStrippingAndRedaction(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stateDir := t.TempDir()
	policyPath := filepath.Join(stateDir, "git_policy.json")
	if err := writeGitPolicyFile(policyPath, []GitRepoRule{
		{Owner: "acme", Repo: "app", Mode: contracts.RepoModeRW},
		{Owner: "acme", Repo: "shared-lib", Mode: contracts.RepoModeRO},
	}); err != nil {
		t.Fatalf("writeGitPolicyFile: %v", err)
	}

	var tokenSeq atomic.Int32
	var failBroker atomic.Bool
	const secretLeakToken = "ghp_superSecretTokenValue987654"

	sockPath := filepath.Join(stateDir, "auth", "token.sock")
	broker, err := startTokenBroker(sockPath, "slot-1", func(_ context.Context, slotID string) (string, error) {
		if slotID != "slot-1" {
			return "", fmt.Errorf("unexpected slot %q", slotID)
		}
		if failBroker.Load() {
			return secretLeakToken, fmt.Errorf("broker error with %s", secretLeakToken)
		}
		n := tokenSeq.Add(1)
		return fmt.Sprintf("ghp_freshToken_%02d", n), nil
	})
	if err != nil {
		t.Fatalf("startTokenBroker: %v", err)
	}
	defer broker.Close()

	var mu sync.Mutex
	var lastAuth, lastCookie, lastPath, lastQuery, lastBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastAuth = r.Header.Get("Authorization")
		lastCookie = r.Header.Get("Cookie")
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		lastBody = string(bodyBytes)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "upstream-ok:"+r.Method+":"+r.URL.Path)
	}))
	defer upstream.Close()

	readyCh := make(chan string, 1)
	gitReadyCh := make(chan string, 1)
	go func() {
		_ = RunProxyServer(ctx, ProxyConfig{
			ListenAddr:         "127.0.0.1:0",
			GitListenAddr:      "127.0.0.1:0",
			GitPolicyFile:      policyPath,
			GitTokenSocket:     sockPath,
			GitUpstreamBaseURL: upstream.URL,
			OnReady:            func(addr string) { readyCh <- addr },
			OnGitReady:         func(addr string) { gitReadyCh <- addr },
		})
	}()

	<-readyCh
	gitAddr := <-gitReadyCh
	client := &http.Client{Timeout: 5 * time.Second}

	// 1. Allowed RW repo fetch (git-upload-pack) succeeds with injected Basic auth and strips client Authorization/Cookie.
	req, err := http.NewRequest(http.MethodGet, "http://"+gitAddr+"/github/acme/app.git/info/refs?service=git-upload-pack", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("evil:creds")))
	req.Header.Set("Cookie", "session=spoofed")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("RW fetch failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("RW fetch status = %d, want 200 (body=%s)", resp.StatusCode, string(body))
	}
	wantAuth1 := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghp_freshToken_01"))
	mu.Lock()
	if lastAuth != wantAuth1 {
		t.Fatalf("upstream Authorization = %q, want %q", lastAuth, wantAuth1)
	}
	if lastCookie != "" {
		t.Fatalf("expected Cookie header stripped, got %q", lastCookie)
	}
	if lastPath != "/acme/app.git/info/refs" || lastQuery != "service=git-upload-pack" {
		t.Fatalf("unexpected upstream path=%q query=%q", lastPath, lastQuery)
	}
	mu.Unlock()

	// 2. Allowed RW repo push (git-receive-pack) streams request body and gets rotated fresh token.
	pushPayload := strings.Repeat("PACKDATA", 1024)
	pushReq, err := http.NewRequest(http.MethodPost, "http://"+gitAddr+"/github/acme/app.git/git-receive-pack", bytes.NewBufferString(pushPayload))
	if err != nil {
		t.Fatal(err)
	}
	pushResp, err := client.Do(pushReq)
	if err != nil {
		t.Fatalf("RW push failed: %v", err)
	}
	pushBody, _ := io.ReadAll(pushResp.Body)
	pushResp.Body.Close()
	if pushResp.StatusCode != http.StatusOK {
		t.Fatalf("RW push status = %d, want 200 (body=%s)", pushResp.StatusCode, string(pushBody))
	}
	wantAuth2 := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghp_freshToken_02"))
	mu.Lock()
	if lastAuth != wantAuth2 {
		t.Fatalf("expected rotated token %q, got %q", wantAuth2, lastAuth)
	}
	if lastBody != pushPayload {
		t.Fatalf("streamed push body mismatch: len=%d want=%d", len(lastBody), len(pushPayload))
	}
	mu.Unlock()

	// 3. RO repo allows fetch (info/refs + git-upload-pack) and blocks push (service=git-receive-pack + /git-receive-pack) with 403.
	roFetch, err := client.Get("http://" + gitAddr + "/github/acme/shared-lib.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatalf("RO fetch failed: %v", err)
	}
	roFetch.Body.Close()
	if roFetch.StatusCode != http.StatusOK {
		t.Fatalf("RO fetch status = %d, want 200", roFetch.StatusCode)
	}

	roPushRefs, err := client.Get("http://" + gitAddr + "/github/acme/shared-lib.git/info/refs?service=git-receive-pack")
	if err != nil {
		t.Fatalf("RO push refs request failed: %v", err)
	}
	roPushRefs.Body.Close()
	if roPushRefs.StatusCode != http.StatusForbidden {
		t.Fatalf("RO push info/refs status = %d, want 403", roPushRefs.StatusCode)
	}

	roPushPack, err := client.Post("http://"+gitAddr+"/github/acme/shared-lib.git/git-receive-pack", "application/x-git-receive-pack-request", strings.NewReader("pack"))
	if err != nil {
		t.Fatalf("RO push pack request failed: %v", err)
	}
	roPushPack.Body.Close()
	if roPushPack.StatusCode != http.StatusForbidden {
		t.Fatalf("RO push git-receive-pack status = %d, want 403", roPushPack.StatusCode)
	}

	// 4. Unlisted repo and path traversal return 403.
	for _, badPath := range []string{
		"/github/other/secret.git/info/refs?service=git-upload-pack",
		"/github/acme/../other/app.git/info/refs",
		"/github/acme/app%2f..%2fsecret/info/refs",
		"/other/acme/app.git/info/refs",
	} {
		r, err := client.Get("http://" + gitAddr + badPath)
		if err != nil {
			t.Fatalf("GET %s failed: %v", badPath, err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("GET %s status = %d, want 403", badPath, r.StatusCode)
		}
	}

	// 5. Token redaction: broker error containing token must never leak token or base64 encoding.
	failBroker.Store(true)
	errResp, err := client.Get("http://" + gitAddr + "/github/acme/app.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatalf("broker error request failed: %v", err)
	}
	errBody, _ := io.ReadAll(errResp.Body)
	errResp.Body.Close()
	if errResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on broker failure, got %d", errResp.StatusCode)
	}
	if strings.Contains(string(errBody), secretLeakToken) {
		t.Fatalf("secret token leaked in error response: %s", string(errBody))
	}
	failBroker.Store(false)

	// 6. Dynamic policy reload without SIGHUP: updating git_policy.json immediately allows newly added repo.
	if err := writeGitPolicyFile(policyPath, []GitRepoRule{
		{Owner: "acme", Repo: "app", Mode: contracts.RepoModeRW},
		{Owner: "acme", Repo: "shared-lib", Mode: contracts.RepoModeRO},
		{Owner: "acme", Repo: "newly-added", Mode: contracts.RepoModeRW},
	}); err != nil {
		t.Fatalf("update git_policy.json: %v", err)
	}
	newResp, err := client.Get("http://" + gitAddr + "/github/acme/newly-added.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatalf("newly-added repo request failed: %v", err)
	}
	newResp.Body.Close()
	if newResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after git_policy.json update, got %d", newResp.StatusCode)
	}
}

func TestGatewayManagerTokenBrokerAndGitPolicyLifecycle(t *testing.T) {
	stateDir := t.TempDir()
	runner := &mockDockerRunner{
		hook: func(name string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			if strings.HasPrefix(joined, "run -d") {
				return "gw-ctr-1\n", "", nil
			}
			return "", "", nil
		},
	}

	mgr := New(Config{
		EngineImage: "devcontainer-orchestrator:test",
		StateDir:    stateDir,
		Runner:      runner,
		GitTokenProvider: func(_ context.Context, slotID string) (string, error) {
			return "ghp_brokered_" + slotID, nil
		},
	})

	if _, _, _, err := mgr.StartGateway(context.Background(), "slot-git", nil, nil); err != nil {
		t.Fatalf("StartGateway: %v", err)
	}

	// Verify docker run args mount /run/gateway:ro and /run/gateway-auth:rw and pass git proxy flags.
	runner.mu.Lock()
	calls := append([]recordedCmd(nil), runner.calls...)
	runner.mu.Unlock()
	sawRun := false
	for _, c := range calls {
		cmd := strings.Join(c.args, " ")
		if strings.Contains(cmd, "run -d") {
			sawRun = true
			for _, want := range []string{
				":/run/gateway:ro",
				":/run/gateway-auth:rw",
				"--git-listen :3129",
				"--git-policy-file /run/gateway/git_policy.json",
				"--git-token-socket /run/gateway-auth/token.sock",
			} {
				if !strings.Contains(cmd, want) {
					t.Fatalf("gateway docker run missing %q: %s", want, cmd)
				}
			}
		}
	}
	if !sawRun {
		t.Fatal("expected docker run call for gateway")
	}

	sockPath := filepath.Join(stateDir, "gateway", "slot-git", "auth", "token.sock")
	tok, err := fetchTokenFromUnixSocket(context.Background(), sockPath)
	if err != nil || tok != "ghp_brokered_slot-git" {
		t.Fatalf("fetchTokenFromUnixSocket = (%q, %v), want ghp_brokered_slot-git", tok, err)
	}

	if err := mgr.UpdateGitRepos(context.Background(), "slot-git", []GitRepoRule{
		{Owner: "acme", Repo: "repo1", Mode: contracts.RepoModeRW},
	}); err != nil {
		t.Fatalf("UpdateGitRepos: %v", err)
	}
	rawPolicy, err := os.ReadFile(filepath.Join(stateDir, "gateway", "slot-git", "git_policy.json"))
	if err != nil || !strings.Contains(string(rawPolicy), `"repo1"`) {
		t.Fatalf("unexpected git_policy.json: err=%v content=%s", err, string(rawPolicy))
	}

	// PauseGateway stops and removes token broker socket.
	if err := mgr.PauseGateway(context.Background(), "slot-git"); err != nil {
		t.Fatalf("PauseGateway: %v", err)
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected token.sock removed on PauseGateway, stat err=%v", err)
	}

	// ResumeGateway restarts token broker socket.
	if _, _, _, _, err := mgr.ResumeGateway(context.Background(), "slot-git", nil, nil); err != nil {
		t.Fatalf("ResumeGateway: %v", err)
	}
	tok, err = fetchTokenFromUnixSocket(context.Background(), sockPath)
	if err != nil || tok != "ghp_brokered_slot-git" {
		t.Fatalf("fetchTokenFromUnixSocket after resume = (%q, %v)", tok, err)
	}

	// StopGateway cleans up token broker and state dir.
	if err := mgr.StopGateway(context.Background(), "slot-git"); err != nil {
		t.Fatalf("StopGateway: %v", err)
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected token.sock removed on StopGateway, stat err=%v", err)
	}

	// Failed StartGateway rollback stops token broker.
	failRunner := &mockDockerRunner{
		hook: func(name string, args []string) (string, string, error) {
			if len(args) > 0 && args[0] == "run" {
				return "", "boom", errors.New("run failed")
			}
			return "", "", nil
		},
	}
	failMgr := New(Config{StateDir: stateDir, Runner: failRunner})
	if _, _, _, err := failMgr.StartGateway(context.Background(), "slot-fail", nil, nil); err == nil {
		t.Fatal("expected StartGateway error")
	}
	failSock := filepath.Join(stateDir, "gateway", "slot-fail", "auth", "token.sock")
	if _, err := os.Stat(failSock); !os.IsNotExist(err) {
		t.Fatalf("expected rollback to remove token.sock, stat err=%v", err)
	}
}

func TestGitReverseProxy_GitHubAPIProxyPolicyAndRedaction(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stateDir := t.TempDir()
	policyPath := filepath.Join(stateDir, "git_policy.json")
	if err := writeGitPolicyFile(policyPath, []GitRepoRule{
		{Owner: "acme", Repo: "app", Mode: contracts.RepoModeRW},
		{Owner: "acme", Repo: "shared-lib", Mode: contracts.RepoModeRO},
	}); err != nil {
		t.Fatalf("writeGitPolicyFile: %v", err)
	}

	var failBroker atomic.Bool
	const secretLeakToken = "ghp_apiSecretTokenLeak987654321"
	const activeToken = "ghp_apiActiveToken1234567890"

	sockPath := filepath.Join(stateDir, "auth", "token.sock")
	broker, err := startTokenBroker(sockPath, "slot-api", func(_ context.Context, _ string) (string, error) {
		if failBroker.Load() {
			return secretLeakToken, fmt.Errorf("broker failed with Authorization: Bearer %s", secretLeakToken)
		}
		return activeToken, nil
	})
	if err != nil {
		t.Fatalf("startTokenBroker: %v", err)
	}
	defer broker.Close()

	var mu sync.Mutex
	var lastMethod, lastPath, lastAuth, lastCookie, lastAccept, lastAPIVer, lastBody string
	apiUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastAuth = r.Header.Get("Authorization")
		lastCookie = r.Header.Get("Cookie")
		lastAccept = r.Header.Get("Accept")
		lastAPIVer = r.Header.Get("X-GitHub-Api-Version")
		lastBody = string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"number":42,"html_url":"https://github.com/acme/app/pull/42"}`)
	}))
	defer apiUpstream.Close()

	readyCh := make(chan string, 1)
	gitReadyCh := make(chan string, 1)
	go func() {
		_ = RunProxyServer(ctx, ProxyConfig{
			ListenAddr:            "127.0.0.1:0",
			GitListenAddr:         "127.0.0.1:0",
			GitPolicyFile:         policyPath,
			GitTokenSocket:        sockPath,
			GitAPIUpstreamBaseURL: apiUpstream.URL,
			OnReady:               func(addr string) { readyCh <- addr },
			OnGitReady:            func(addr string) { gitReadyCh <- addr },
		})
	}()

	<-readyCh
	gitAddr := <-gitReadyCh
	client := &http.Client{Timeout: 5 * time.Second}

	// 1. Allowed RW repo POST /api/repos/acme/app/pulls succeeds with injected Bearer token and strips client auth/cookie.
	prReq, err := http.NewRequest(http.MethodPost, "http://"+gitAddr+"/api/repos/acme/app/pulls", strings.NewReader(`{"title":"feat: test","head":"feat","base":"main"}`))
	if err != nil {
		t.Fatal(err)
	}
	prReq.Header.Set("Authorization", "Bearer evil_spoofed_token")
	prReq.Header.Set("Cookie", "session=spoofed")
	prResp, err := client.Do(prReq)
	if err != nil {
		t.Fatalf("POST pulls failed: %v", err)
	}
	prRespBody, _ := io.ReadAll(prResp.Body)
	prResp.Body.Close()
	if prResp.StatusCode != http.StatusCreated {
		t.Fatalf("POST pulls status = %d, want 201 (body=%s)", prResp.StatusCode, string(prRespBody))
	}
	mu.Lock()
	if lastMethod != http.MethodPost || lastPath != "/repos/acme/app/pulls" {
		t.Fatalf("unexpected upstream call: %s %s", lastMethod, lastPath)
	}
	if lastAuth != "Bearer "+activeToken {
		t.Fatalf("upstream Authorization = %q, want Bearer %s", lastAuth, activeToken)
	}
	if lastCookie != "" {
		t.Fatalf("expected Cookie stripped, got %q", lastCookie)
	}
	if lastAccept != "application/vnd.github+json" || lastAPIVer != "2022-11-28" {
		t.Fatalf("unexpected GitHub headers: Accept=%q X-GitHub-Api-Version=%q", lastAccept, lastAPIVer)
	}
	if !strings.Contains(lastBody, `"feat: test"`) {
		t.Fatalf("unexpected upstream body: %s", lastBody)
	}
	mu.Unlock()

	// 2. RO repo allows GET and blocks POST with 403.
	roGet, err := client.Get("http://" + gitAddr + "/api/repos/acme/shared-lib/pulls")
	if err != nil {
		t.Fatalf("RO GET pulls failed: %v", err)
	}
	roGet.Body.Close()
	if roGet.StatusCode != http.StatusCreated {
		t.Fatalf("RO GET pulls status = %d, want 201 from mock upstream", roGet.StatusCode)
	}

	roPost, err := client.Post("http://"+gitAddr+"/api/repos/acme/shared-lib/pulls", "application/json", strings.NewReader(`{"title":"nope"}`))
	if err != nil {
		t.Fatalf("RO POST pulls failed: %v", err)
	}
	roPost.Body.Close()
	if roPost.StatusCode != http.StatusForbidden {
		t.Fatalf("RO POST pulls status = %d, want 403", roPost.StatusCode)
	}

	// 3. Allowed GET /api/user and /api/rate_limit succeed; POST /api/user blocked.
	for _, okPath := range []string{
		"/api/user",
		"/api/rate_limit",
		"/api/repos/acme/app",
		"/api/repos/acme/app/actions/runs",
		"/api/repos/acme/app/actions/jobs/123/logs",
		"/api/repos/acme/app/actions/artifacts/456/zip",
	} {
		resp, err := client.Get("http://" + gitAddr + okPath)
		if err != nil {
			t.Fatalf("GET %s failed: %v", okPath, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("GET %s status = %d, want 201 from mock upstream", okPath, resp.StatusCode)
		}
	}

	// 4. Unlisted repo, PR merge endpoints, GraphQL, unlisted paths, and traversal return 403.
	blockedCases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/repos/other/secret/pulls"},
		{http.MethodPut, "/api/repos/acme/app/pulls/1/merge"},
		{http.MethodPut, "/api/repos/acme/app/pulls/1/auto-merge"},
		{http.MethodPost, "/api/graphql"},
		{http.MethodGet, "/api/user/keys"},
		{http.MethodPost, "/api/user"},
		{http.MethodGet, "/api/orgs/acme"},
		{http.MethodDelete, "/api/repos/acme/app"},
		{http.MethodGet, "/api/repos/acme/app/actions/secrets"},
		{http.MethodPost, "/api/repos/acme/app/actions/jobs/123/rerun"},
		{http.MethodDelete, "/api/repos/acme/app/actions/artifacts/456"},
		{http.MethodGet, "/api/repos/acme/../other/pulls"},
		{http.MethodGet, "/api/repos/acme/app%2f..%2fsecret/pulls"},
	}
	for _, tc := range blockedCases {
		req, err := http.NewRequest(tc.method, "http://"+gitAddr+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s status = %d, want 403", tc.method, tc.path, resp.StatusCode)
		}
	}

	// 5. Token redaction on broker error.
	failBroker.Store(true)
	errResp, err := client.Get("http://" + gitAddr + "/api/repos/acme/app/pulls")
	if err != nil {
		t.Fatalf("broker error request failed: %v", err)
	}
	errBody, _ := io.ReadAll(errResp.Body)
	errResp.Body.Close()
	if errResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on broker failure, got %d", errResp.StatusCode)
	}
	if strings.Contains(string(errBody), secretLeakToken) {
		t.Fatalf("secret token leaked in API error response: %s", string(errBody))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type recordedUpstreamCall struct {
	method string
	path   string
	query  string
	auth   string
	body   []byte
}

func newInProcessGitProxyHarness(
	t *testing.T,
	policyPath string,
	tokenFetcher func(ctx context.Context) (string, error),
	sockPath string,
	statusFor func(r *http.Request) (int, string),
) (*gitReverseProxy, *[]recordedUpstreamCall, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var calls []recordedUpstreamCall

	tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var bodyBytes []byte
		if r.Body != nil {
			var err error
			bodyBytes, err = io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			_ = r.Body.Close()
		}
		mu.Lock()
		calls = append(calls, recordedUpstreamCall{
			method: r.Method,
			path:   r.URL.Path,
			query:  r.URL.RawQuery,
			auth:   r.Header.Get("Authorization"),
			body:   bodyBytes,
		})
		mu.Unlock()

		code := http.StatusOK
		respBody := `{"ok":true}`
		if statusFor != nil {
			code, respBody = statusFor(r)
		}
		hdr := make(http.Header)
		hdr.Set("Content-Type", "application/json")
		return &http.Response{
			StatusCode: code,
			Header:     hdr,
			Body:       io.NopCloser(strings.NewReader(respBody)),
			Request:    r,
		}, nil
	})

	policy := newGitPolicyStore(policyPath)
	proxy, err := newGitReverseProxy(ProxyConfig{
		GitPolicyFile:         policyPath,
		GitTokenSocket:        sockPath,
		GitTokenFetcher:       tokenFetcher,
		GitUpstreamBaseURL:    "https://git.upstream.test",
		GitAPIUpstreamBaseURL: "https://api.upstream.test",
		GitTransport:          tr,
	}, policy, func(_ context.Context, _ string) ([]net.IPAddr, error) {
		return nil, errors.New("unexpected live DNS lookup")
	}, nil)
	if err != nil {
		t.Fatalf("newGitReverseProxy: %v", err)
	}
	return proxy, &calls, &mu
}

func makeCommitJSONOfExactSize(t *testing.T, totalBytes int) []byte {
	t.Helper()
	const prefix = `{"tree":"4b825dc642cb6eb9a060e54bf8d69288fbee4904","parents":[],"message":"`
	const suffix = `"}`
	fillLen := totalBytes - len(prefix) - len(suffix)
	if fillLen < 0 {
		t.Fatalf("totalBytes %d is smaller than envelope", totalBytes)
	}
	var buf bytes.Buffer
	buf.Grow(totalBytes)
	buf.WriteString(prefix)
	buf.Write(bytes.Repeat([]byte("a"), fillLen))
	buf.WriteString(suffix)
	if buf.Len() != totalBytes {
		t.Fatalf("payload length = %d, want %d", buf.Len(), totalBytes)
	}
	return buf.Bytes()
}

func TestGitReverseProxy_AppModeReceivePackAndPolicyReload(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "git_policy.json")
	rules := []GitRepoRule{
		{Owner: "acme", Repo: "demo-app", Mode: contracts.RepoModeRW},
		{Owner: "acme", Repo: "shared-lib", Mode: contracts.RepoModeRO},
	}
	if err := writeGitPolicyFileWithMode(policyPath, contracts.AuthModeApp, rules); err != nil {
		t.Fatalf("writeGitPolicyFileWithMode(app): %v", err)
	}

	proxy, calls, mu := newInProcessGitProxyHarness(
		t,
		policyPath,
		func(_ context.Context) (string, error) { return "ghs_appInstallToken01", nil },
		"",
		nil,
	)

	dispatch := func(method, target, body string) int {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, target, rdr)
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		return rec.Code
	}

	// Tick 1: app mode allows smart-HTTP fetch and blocks all git-receive-pack push variants with 403.
	if got := dispatch(http.MethodGet, "http://gateway.local/github/acme/demo-app.git/info/refs?service=git-upload-pack", ""); got != http.StatusOK {
		t.Fatalf("app mode fetch info/refs status = %d, want 200", got)
	}
	if got := dispatch(http.MethodPost, "http://gateway.local/github/acme/demo-app.git/git-upload-pack", "want-pack"); got != http.StatusOK {
		t.Fatalf("app mode git-upload-pack status = %d, want 200", got)
	}
	mu.Lock()
	afterFetchCount := len(*calls)
	mu.Unlock()
	if afterFetchCount != 2 {
		t.Fatalf("upstream call count after fetch = %d, want 2", afterFetchCount)
	}

	blockedAppPushes := []struct {
		name   string
		method string
		target string
		body   string
	}{
		{"info/refs service=git-receive-pack", http.MethodGet, "http://gateway.local/github/acme/demo-app.git/info/refs?service=git-receive-pack", ""},
		{"uppercase query key and value", http.MethodGet, "http://gateway.local/github/acme/demo-app.git/info/refs?SERVICE=GIT-RECEIVE-PACK", ""},
		{"duplicate service query smuggling", http.MethodGet, "http://gateway.local/github/acme/demo-app.git/info/refs?service=git-upload-pack&service=git-receive-pack", ""},
		{"POST /git-receive-pack", http.MethodPost, "http://gateway.local/github/acme/demo-app.git/git-receive-pack", "packdata"},
		{"POST /git-receive-pack/ trailing slash", http.MethodPost, "http://gateway.local/github/acme/demo-app.git/git-receive-pack/", "packdata"},
	}
	for _, tc := range blockedAppPushes {
		if got := dispatch(tc.method, tc.target, tc.body); got != http.StatusForbidden {
			t.Fatalf("%s: status = %d, want 403", tc.name, got)
		}
		mu.Lock()
		gotCount := len(*calls)
		mu.Unlock()
		if gotCount != afterFetchCount {
			t.Fatalf("%s: upstream call count changed to %d on blocked push, want %d", tc.name, gotCount, afterFetchCount)
		}
	}

	// Tick 2: reload policy to token mode; RW push succeeds while RO push stays 403.
	if err := writeGitPolicyFileWithMode(policyPath, contracts.AuthModeToken, rules); err != nil {
		t.Fatalf("writeGitPolicyFileWithMode(token): %v", err)
	}
	if got := dispatch(http.MethodGet, "http://gateway.local/github/acme/demo-app.git/info/refs?service=git-receive-pack", ""); got != http.StatusOK {
		t.Fatalf("token mode RW push info/refs status = %d, want 200", got)
	}
	if got := dispatch(http.MethodPost, "http://gateway.local/github/acme/demo-app.git/git-receive-pack", "packdata"); got != http.StatusOK {
		t.Fatalf("token mode RW git-receive-pack status = %d, want 200", got)
	}
	if got := dispatch(http.MethodPost, "http://gateway.local/github/acme/shared-lib.git/git-receive-pack", "packdata"); got != http.StatusForbidden {
		t.Fatalf("token mode RO git-receive-pack status = %d, want 403", got)
	}

	// Tick 3: reload policy back to app mode; RW git-receive-pack returns 403 immediately.
	if err := writeGitPolicyFileWithMode(policyPath, contracts.AuthModeApp, rules); err != nil {
		t.Fatalf("writeGitPolicyFileWithMode(app reload): %v", err)
	}
	if got := dispatch(http.MethodPost, "http://gateway.local/github/acme/demo-app.git/git-receive-pack", "packdata"); got != http.StatusForbidden {
		t.Fatalf("reloaded app mode RW git-receive-pack status = %d, want 403", got)
	}
}

func TestGitReverseProxy_GitDataAPIRepoModesAndMergeBlocks(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "git_policy.json")
	if err := writeGitPolicyFileWithMode(policyPath, contracts.AuthModeApp, []GitRepoRule{
		{Owner: "acme", Repo: "demo-app", Mode: contracts.RepoModeRW},
		{Owner: "acme", Repo: "shared-lib", Mode: contracts.RepoModeRO},
	}); err != nil {
		t.Fatalf("writeGitPolicyFileWithMode: %v", err)
	}

	proxy, calls, mu := newInProcessGitProxyHarness(
		t,
		policyPath,
		func(_ context.Context) (string, error) { return "ghs_gitDataToken", nil },
		"",
		func(r *http.Request) (int, string) {
			switch r.Method {
			case http.MethodPost:
				return http.StatusCreated, `{"sha":"deadbeef"}`
			case http.MethodDelete:
				return http.StatusNoContent, ""
			default:
				return http.StatusOK, `{"object":{"sha":"deadbeef"}}`
			}
		},
	)

	cases := []struct {
		name         string
		method       string
		target       string
		body         string
		wantStatus   int
		wantUpstream string
		wantBodySub  string
	}{
		{"RW POST git/blobs", http.MethodPost, "http://gw/api/repos/acme/demo-app/git/blobs", `{"content":"aGVsbG8=","encoding":"base64"}`, http.StatusCreated, "/repos/acme/demo-app/git/blobs", ""},
		{"RO POST git/blobs blocked", http.MethodPost, "http://gw/api/repos/acme/shared-lib/git/blobs", `{"content":"x"}`, http.StatusForbidden, "", ""},
		{"RO GET git/blobs/{sha}", http.MethodGet, "http://gw/api/repos/acme/shared-lib/git/blobs/abc123", "", http.StatusOK, "/repos/acme/shared-lib/git/blobs/abc123", ""},
		{"RW POST git/blobs/{sha} blocked", http.MethodPost, "http://gw/api/repos/acme/demo-app/git/blobs/abc123", `{}`, http.StatusForbidden, "", ""},
		{"RW POST git/trees", http.MethodPost, "http://gw/api/repos/acme/demo-app/git/trees", `{"tree":[]}`, http.StatusCreated, "/repos/acme/demo-app/git/trees", ""},
		{"RO POST git/trees blocked", http.MethodPost, "http://gw/api/repos/acme/shared-lib/git/trees", `{"tree":[]}`, http.StatusForbidden, "", ""},
		{"RO GET git/trees/{sha}", http.MethodGet, "http://gw/api/repos/acme/shared-lib/git/trees/abc123", "", http.StatusOK, "/repos/acme/shared-lib/git/trees/abc123", ""},
		{"RO GET git/commits/{sha}", http.MethodGet, "http://gw/api/repos/acme/shared-lib/git/commits/abc123", "", http.StatusOK, "/repos/acme/shared-lib/git/commits/abc123", ""},
		{"RW POST git/commits/{sha} subpath blocked", http.MethodPost, "http://gw/api/repos/acme/demo-app/git/commits/abc123", `{"author":{}}`, http.StatusForbidden, "", ""},
		{"RW GET slashed git/ref/heads/feat/auth-v3", http.MethodGet, "http://gw/api/repos/acme/demo-app/git/ref/heads/feat/auth-v3", "", http.StatusOK, "/repos/acme/demo-app/git/ref/heads/feat/auth-v3", ""},
		{"RO HEAD slashed git/ref/heads/release/v1.0.0", http.MethodHead, "http://gw/api/repos/acme/shared-lib/git/ref/heads/release/v1.0.0", "", http.StatusOK, "/repos/acme/shared-lib/git/ref/heads/release/v1.0.0", ""},
		{"RW POST singular git/ref blocked", http.MethodPost, "http://gw/api/repos/acme/demo-app/git/ref/heads/main", `{}`, http.StatusForbidden, "", ""},
		{"RW GET %2F encoded branch ref blocked", http.MethodGet, "http://gw/api/repos/acme/demo-app/git/ref/heads/feat%2Fauth-v3", "", http.StatusForbidden, "", ""},
		{"RW POST git/refs", http.MethodPost, "http://gw/api/repos/acme/demo-app/git/refs", `{"ref":"refs/heads/feat/auth-v3","sha":"deadbeef"}`, http.StatusCreated, "/repos/acme/demo-app/git/refs", ""},
		{"RO POST git/refs blocked", http.MethodPost, "http://gw/api/repos/acme/shared-lib/git/refs", `{"ref":"refs/heads/main","sha":"deadbeef"}`, http.StatusForbidden, "", ""},
		{"RW PATCH slashed git/refs/heads/feat/auth-v3", http.MethodPatch, "http://gw/api/repos/acme/demo-app/git/refs/heads/feat/auth-v3", `{"sha":"deadbeef","force":false}`, http.StatusOK, "/repos/acme/demo-app/git/refs/heads/feat/auth-v3", ""},
		{"RO PATCH git/refs blocked", http.MethodPatch, "http://gw/api/repos/acme/shared-lib/git/refs/heads/feat/auth-v3", `{"sha":"deadbeef"}`, http.StatusForbidden, "", ""},
		{"RW DELETE slashed git/refs/heads/feat/auth-v3", http.MethodDelete, "http://gw/api/repos/acme/demo-app/git/refs/heads/feat/auth-v3", "", http.StatusNoContent, "/repos/acme/demo-app/git/refs/heads/feat/auth-v3", ""},
		{"RO DELETE git/refs blocked", http.MethodDelete, "http://gw/api/repos/acme/shared-lib/git/refs/heads/feat/auth-v3", "", http.StatusForbidden, "", ""},
		{"bare /git blocked", http.MethodGet, "http://gw/api/repos/acme/demo-app/git", "", http.StatusForbidden, "", ""},
		{"unlisted /git/tags blocked", http.MethodPost, "http://gw/api/repos/acme/demo-app/git/tags", `{}`, http.StatusForbidden, "", ""},
		{"PR merge blocked", http.MethodPut, "http://gw/api/repos/acme/demo-app/pulls/12/merge", `{}`, http.StatusForbidden, "", "PR merges are blocked"},
		{"repo /merges blocked", http.MethodPost, "http://gw/api/repos/acme/demo-app/merges", `{"base":"main","head":"feat"}`, http.StatusForbidden, "", "PR merges are blocked"},
	}

	for _, tc := range cases {
		mu.Lock()
		beforeCount := len(*calls)
		mu.Unlock()

		var bodyReader io.Reader
		if tc.body != "" {
			bodyReader = strings.NewReader(tc.body)
		}
		req := httptest.NewRequest(tc.method, tc.target, bodyReader)
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)

		if rec.Code != tc.wantStatus {
			t.Fatalf("%s: status = %d, want %d (body=%s)", tc.name, rec.Code, tc.wantStatus, rec.Body.String())
		}
		if tc.wantBodySub != "" && !strings.Contains(rec.Body.String(), tc.wantBodySub) {
			t.Fatalf("%s: response body %q missing %q", tc.name, rec.Body.String(), tc.wantBodySub)
		}
		mu.Lock()
		afterCount := len(*calls)
		var last recordedUpstreamCall
		if afterCount > 0 {
			last = (*calls)[afterCount-1]
		}
		mu.Unlock()

		if tc.wantUpstream == "" {
			if afterCount != beforeCount {
				t.Fatalf("%s: upstream called unexpectedly (%s %s)", tc.name, last.method, last.path)
			}
		} else {
			if afterCount != beforeCount+1 {
				t.Fatalf("%s: upstream call count = %d, want %d", tc.name, afterCount, beforeCount+1)
			}
			if last.path != tc.wantUpstream || last.method != tc.method {
				t.Fatalf("%s: upstream = %s %s, want %s %s", tc.name, last.method, last.path, tc.method, tc.wantUpstream)
			}
		}
	}
}

func TestGitReverseProxy_AppModeCommitPayloadScannerAndSizeBVA(t *testing.T) {
	const oneMiB = 1048576

	policyPath := filepath.Join(t.TempDir(), "git_policy.json")
	rules := []GitRepoRule{
		{Owner: "acme", Repo: "demo-app", Mode: contracts.RepoModeRW},
	}
	if err := writeGitPolicyFileWithMode(policyPath, contracts.AuthModeApp, rules); err != nil {
		t.Fatalf("writeGitPolicyFileWithMode: %v", err)
	}

	proxy, calls, mu := newInProcessGitProxyHarness(
		t,
		policyPath,
		func(_ context.Context) (string, error) { return "ghs_commitGuardToken", nil },
		"",
		func(_ *http.Request) (int, string) {
			return http.StatusCreated, `{"sha":"signed-commit-sha"}`
		},
	)

	payloadMinusOne := makeCommitJSONOfExactSize(t, oneMiB-1)
	payloadExactLimit := makeCommitJSONOfExactSize(t, oneMiB)
	payloadOverLimit := makeCommitJSONOfExactSize(t, oneMiB+1)

	cases := []struct {
		name       string
		path       string
		payload    []byte
		wantStatus int
		forwarded  bool
	}{
		{
			name:       "minimal valid commit without author/committer/signature",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"message":"feat: initial","tree":"4b825dc","parents":[]}`),
			wantStatus: http.StatusCreated,
			forwarded:  true,
		},
		{
			name:       "depth-1 string value equal to author is allowed",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"message":"author","tree":"4b825dc","parents":[]}`),
			wantStatus: http.StatusCreated,
			forwarded:  true,
		},
		{
			name:       "depth-1 message mentioning committer and signature is allowed",
			path:       "/api/repos/acme/demo-app/git/commits/",
			payload:    []byte(`{"message":"fix committer signature docs","tree":"4b825dc","parents":["p1"]}`),
			wantStatus: http.StatusCreated,
			forwarded:  true,
		},
		{
			name:       "nested depth-2 author key inside non-forbidden field is allowed",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"message":"ok","tree":"4b825dc","parents":[],"extra":{"author":"nested"}}`),
			wantStatus: http.StatusCreated,
			forwarded:  true,
		},
		{
			name:       "BVA L-1 (1048575 bytes) accepted and forwarded intact",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    payloadMinusOne,
			wantStatus: http.StatusCreated,
			forwarded:  true,
		},
		{
			name:       "BVA exact L (1048576 bytes) on /git/commits accepted",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    payloadExactLimit,
			wantStatus: http.StatusCreated,
			forwarded:  true,
		},
		{
			name:       "BVA exact L (1048576 bytes) on trailing-slash /git/commits/ accepted",
			path:       "/api/repos/acme/demo-app/git/commits/",
			payload:    payloadExactLimit,
			wantStatus: http.StatusCreated,
			forwarded:  true,
		},
		{
			name:       "BVA L+1 (1048577 bytes) on /git/commits rejected with 413",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    payloadOverLimit,
			wantStatus: http.StatusRequestEntityTooLarge,
			forwarded:  false,
		},
		{
			name:       "BVA L+1 (1048577 bytes) on trailing-slash /git/commits/ rejected with 413",
			path:       "/api/repos/acme/demo-app/git/commits/",
			payload:    payloadOverLimit,
			wantStatus: http.StatusRequestEntityTooLarge,
			forwarded:  false,
		},
		{
			name:       "lowercase author blocked with 403",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"author":{"name":"Spoof","email":"spoof@example.com"},"message":"ok","tree":"t"}`),
			wantStatus: http.StatusForbidden,
			forwarded:  false,
		},
		{
			name:       "mixed-case Author blocked with 403",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"Author":{},"message":"ok"}`),
			wantStatus: http.StatusForbidden,
			forwarded:  false,
		},
		{
			name:       "trailing-slash /git/commits/ with Author blocked with 403",
			path:       "/api/repos/acme/demo-app/git/commits/",
			payload:    []byte(`{"Author":{},"message":"ok"}`),
			wantStatus: http.StatusForbidden,
			forwarded:  false,
		},
		{
			name:       "duplicate Author masked by trailing null author blocked with 403",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"Author":{"name":"Evil"},"author":null,"message":"ok"}`),
			wantStatus: http.StatusForbidden,
			forwarded:  false,
		},
		{
			name:       "duplicate null author followed by uppercase AUTHOR blocked with 403",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"author":null,"AUTHOR":{"name":"Evil"},"message":"ok"}`),
			wantStatus: http.StatusForbidden,
			forwarded:  false,
		},
		{
			name:       "unicode-escaped author key blocked with 403",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"\u0061uthor":{"name":"Evil"},"message":"ok"}`),
			wantStatus: http.StatusForbidden,
			forwarded:  false,
		},
		{
			name:       "committer key blocked with 403",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"Committer":{"name":"Evil"},"message":"ok"}`),
			wantStatus: http.StatusForbidden,
			forwarded:  false,
		},
		{
			name:       "signature key blocked with 403",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"SIGNATURE":"-----BEGIN PGP SIGNATURE-----","message":"ok"}`),
			wantStatus: http.StatusForbidden,
			forwarded:  false,
		},
		{
			name:       "empty body rejected with 400",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(``),
			wantStatus: http.StatusBadRequest,
			forwarded:  false,
		},
		{
			name:       "UTF-8 BOM prefix rejected with 400",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"message":"ok"}`)...),
			wantStatus: http.StatusBadRequest,
			forwarded:  false,
		},
		{
			name:       "JSON array rejected with 400",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`[{"message":"ok"}]`),
			wantStatus: http.StatusBadRequest,
			forwarded:  false,
		},
		{
			name:       "trailing JSON object smuggling rejected with 400",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"message":"ok"}{"author":{"name":"Evil"}}`),
			wantStatus: http.StatusBadRequest,
			forwarded:  false,
		},
		{
			name:       "unterminated JSON object rejected with 400",
			path:       "/api/repos/acme/demo-app/git/commits",
			payload:    []byte(`{"message":"ok"`),
			wantStatus: http.StatusBadRequest,
			forwarded:  false,
		},
	}

	for _, tc := range cases {
		mu.Lock()
		before := len(*calls)
		mu.Unlock()

		req := httptest.NewRequest(http.MethodPost, "http://gw"+tc.path, bytes.NewReader(tc.payload))
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)

		if rec.Code != tc.wantStatus {
			t.Fatalf("%s: status = %d, want %d (body=%s)", tc.name, rec.Code, tc.wantStatus, rec.Body.String())
		}

		mu.Lock()
		after := len(*calls)
		var last recordedUpstreamCall
		if after > 0 {
			last = (*calls)[after-1]
		}
		mu.Unlock()

		if !tc.forwarded {
			if after != before {
				t.Fatalf("%s: upstream must not receive rejected request (count %d -> %d)", tc.name, before, after)
			}
			continue
		}
		if after != before+1 {
			t.Fatalf("%s: upstream call count = %d, want %d", tc.name, after, before+1)
		}
		if last.path != "/repos/acme/demo-app/git/commits" {
			t.Fatalf("%s: upstream path = %q, want /repos/acme/demo-app/git/commits", tc.name, last.path)
		}
		if !bytes.Equal(last.body, tc.payload) {
			t.Fatalf("%s: forwarded body len = %d, want exact %d bytes", tc.name, len(last.body), len(tc.payload))
		}
	}

	// Token mode permits explicit author fields on POST /git/commits.
	if err := writeGitPolicyFileWithMode(policyPath, contracts.AuthModeToken, rules); err != nil {
		t.Fatalf("writeGitPolicyFileWithMode(token): %v", err)
	}
	tokenReq := httptest.NewRequest(http.MethodPost, "http://gw/api/repos/acme/demo-app/git/commits", strings.NewReader(`{"Author":{"name":"Agent"},"message":"token-ok"}`))
	tokenRec := httptest.NewRecorder()
	proxy.ServeHTTP(tokenRec, tokenReq)
	if tokenRec.Code != http.StatusCreated {
		t.Fatalf("token mode POST /git/commits with Author status = %d, want 201", tokenRec.Code)
	}
}

func TestTokenBrokerAndGitProxy_StatelessPerRepoTokenRouting(t *testing.T) {
	stateDir := t.TempDir()
	policyPath := filepath.Join(stateDir, "git_policy.json")
	if err := writeGitPolicyFileWithMode(policyPath, contracts.AuthModeApp, []GitRepoRule{
		{Owner: "acme", Repo: "demo-app", Mode: contracts.RepoModeRW},
		{Owner: "acme", Repo: "secondary-lib", Mode: contracts.RepoModeRO},
	}); err != nil {
		t.Fatalf("writeGitPolicyFileWithMode: %v", err)
	}

	var brokerMu sync.Mutex
	var requestedRepos []string
	var mintCounter int
	sockPath := filepath.Join(stateDir, "auth", "token.sock")
	broker, err := startRepoTokenBroker(sockPath, "slot-repo-tok", func(_ context.Context, slotID, targetRepo string) (string, error) {
		if slotID != "slot-repo-tok" {
			return "", fmt.Errorf("unexpected slotID %q", slotID)
		}
		brokerMu.Lock()
		mintCounter++
		n := mintCounter
		requestedRepos = append(requestedRepos, targetRepo)
		brokerMu.Unlock()

		repoSlug := targetRepo
		if repoSlug == "" {
			repoSlug = "acme/demo-app"
		}
		return fmt.Sprintf("ghs_%s_%d", strings.ReplaceAll(repoSlug, "/", "_"), n), nil
	})
	if err != nil {
		t.Fatalf("startRepoTokenBroker: %v", err)
	}
	defer broker.Close()

	// 1. Direct TokenForRepo calls query /token?repo= over the Unix socket on each call without caching.
	clientBroker := newTokenBrokerClient(sockPath)
	tok1, err := clientBroker.TokenForRepo(context.Background(), "acme/demo-app")
	if err != nil || tok1 != "ghs_acme_demo-app_1" {
		t.Fatalf("TokenForRepo(acme/demo-app) #1 = (%q, %v), want ghs_acme_demo-app_1", tok1, err)
	}
	tok2, err := clientBroker.TokenForRepo(context.Background(), "acme/demo-app")
	if err != nil || tok2 != "ghs_acme_demo-app_2" {
		t.Fatalf("TokenForRepo(acme/demo-app) #2 = (%q, %v), want uncached ghs_acme_demo-app_2", tok2, err)
	}
	tok3, err := clientBroker.TokenForRepo(context.Background(), "")
	if err != nil || tok3 != "ghs_acme_demo-app_3" {
		t.Fatalf("TokenForRepo(\"\") = (%q, %v), want primary default ghs_acme_demo-app_3", tok3, err)
	}

	// 2. End-to-end gitReverseProxy seam forwards repo slug for git and /api/repos/*, and empty repo for GET /api/user.
	proxy, calls, mu := newInProcessGitProxyHarness(
		t,
		policyPath,
		nil,
		sockPath,
		func(r *http.Request) (int, string) {
			if r.URL.Path == "/user" {
				// Real api.github.com returns 403 Resource not accessible by integration for App tokens on /user.
				return http.StatusForbidden, `{"message":"Resource not accessible by integration"}`
			}
			return http.StatusOK, `{"ok":true}`
		},
	)

	// Smart-HTTP fetch on secondary RO repo requests token scoped to acme/secondary-lib (stripping .git).
	gitReq := httptest.NewRequest(http.MethodGet, "http://gw/github/acme/secondary-lib.git/info/refs?service=git-upload-pack", nil)
	gitRec := httptest.NewRecorder()
	proxy.ServeHTTP(gitRec, gitReq)
	if gitRec.Code != http.StatusOK {
		t.Fatalf("secondary RO fetch status = %d, want 200 (body=%s)", gitRec.Code, gitRec.Body.String())
	}
	wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghs_acme_secondary-lib_4"))
	mu.Lock()
	lastGit := (*calls)[len(*calls)-1]
	mu.Unlock()
	if lastGit.auth != wantBasic {
		t.Fatalf("secondary git Authorization = %q, want %q", lastGit.auth, wantBasic)
	}

	// Repo-scoped REST request passes acme/demo-app to /token?repo=.
	apiRepoReq := httptest.NewRequest(http.MethodGet, "http://gw/api/repos/acme/demo-app/git/ref/heads/main", nil)
	apiRepoRec := httptest.NewRecorder()
	proxy.ServeHTTP(apiRepoRec, apiRepoReq)
	if apiRepoRec.Code != http.StatusOK {
		t.Fatalf("GET git/ref status = %d, want 200", apiRepoRec.Code)
	}
	mu.Lock()
	lastRepoAPI := (*calls)[len(*calls)-1]
	mu.Unlock()
	if lastRepoAPI.auth != "Bearer ghs_acme_demo-app_5" {
		t.Fatalf("repo API Authorization = %q, want Bearer ghs_acme_demo-app_5", lastRepoAPI.auth)
	}

	// Non-repo GET /api/user passes empty repo="", receives primary repo token, and forwards upstream 403 cleanly (never 502).
	userReq := httptest.NewRequest(http.MethodGet, "http://gw/api/user", nil)
	userRec := httptest.NewRecorder()
	proxy.ServeHTTP(userRec, userReq)
	if userRec.Code != http.StatusForbidden {
		t.Fatalf("GET /api/user status = %d, want upstream 403 (not 502); body=%s", userRec.Code, userRec.Body.String())
	}
	mu.Lock()
	lastUserAPI := (*calls)[len(*calls)-1]
	mu.Unlock()
	if lastUserAPI.path != "/user" || lastUserAPI.auth != "Bearer ghs_acme_demo-app_6" {
		t.Fatalf("GET /api/user upstream = (%s, %q), want (/user, Bearer ghs_acme_demo-app_6)", lastUserAPI.path, lastUserAPI.auth)
	}

	brokerMu.Lock()
	gotRepos := append([]string(nil), requestedRepos...)
	brokerMu.Unlock()
	wantRepos := []string{"acme/demo-app", "acme/demo-app", "", "acme/secondary-lib", "acme/demo-app", ""}
	if len(gotRepos) != len(wantRepos) {
		t.Fatalf("broker requestedRepos = %#v, want %#v", gotRepos, wantRepos)
	}
	for i := range wantRepos {
		if gotRepos[i] != wantRepos[i] {
			t.Fatalf("broker requestedRepos[%d] = %q, want %q (all=%#v)", i, gotRepos[i], wantRepos[i], gotRepos)
		}
	}
}
