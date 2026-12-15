package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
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
