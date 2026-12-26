package gateway

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func readActivityTimestamp(t *testing.T, path string) (time.Time, bool) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return time.Time{}, false
		}
		t.Fatalf("read activity file %s: %v", path, err)
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return time.Time{}, false
	}
	ns, err := strconv.ParseInt(s, 10, 64)
	if err != nil || ns <= 0 {
		t.Fatalf("invalid UnixNano activity timestamp %q in %s", s, path)
	}
	return time.Unix(0, ns).UTC(), true
}

func TestStartGateway_PassesActivityFileFlag(t *testing.T) {
	stateDir := t.TempDir()
	runner := &mockDockerRunner{
		hook: func(name string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			if strings.HasPrefix(joined, "run -d") {
				return "gw-act-1\n", "", nil
			}
			return "", "", nil
		},
	}

	mgr := New(Config{
		EngineImage: "devcontainer-orchestrator:test",
		ExternalNet: "bridge",
		StateDir:    stateDir,
		Runner:      runner,
	})

	if _, _, _, err := mgr.StartGateway(context.Background(), "slot-act", []string{"example.com"}, nil); err != nil {
		t.Fatalf("StartGateway failed: %v", err)
	}

	runner.mu.Lock()
	calls := append([]recordedCmd(nil), runner.calls...)
	runner.mu.Unlock()

	sawActivityFlag := false
	for _, c := range calls {
		cmd := strings.Join(c.args, " ")
		if strings.Contains(cmd, "run -d") && strings.Contains(cmd, "--activity-file /run/gateway-auth/last_activity") {
			sawActivityFlag = true
		}
	}
	if !sawActivityFlag {
		t.Fatalf("expected StartGateway docker run args to include --activity-file /run/gateway-auth/last_activity, calls=%+v", calls)
	}
}

func TestManager_LastGatewayActivity(t *testing.T) {
	stateDir := t.TempDir()
	mgr := New(Config{
		EngineImage: "devcontainer-orchestrator:test",
		StateDir:    stateDir,
		Runner:      &mockDockerRunner{},
	})

	// Missing file -> false.
	if ts, ok := mgr.LastGatewayActivity("slot-missing"); ok || !ts.IsZero() {
		t.Fatalf("expected (zero, false) for missing activity file, got (%v, %v)", ts, ok)
	}

	authDir := filepath.Join(stateDir, "gateway", "slot-1", "auth")
	if err := os.MkdirAll(authDir, 0o700); err != nil {
		t.Fatalf("mkdir authDir: %v", err)
	}
	actPath := filepath.Join(authDir, "last_activity")

	// Empty / invalid / non-positive -> false.
	for _, bad := range []string{"", "   \n", "not-a-number", "0", "-12345"} {
		if err := os.WriteFile(actPath, []byte(bad), 0o600); err != nil {
			t.Fatalf("write bad activity: %v", err)
		}
		if ts, ok := mgr.LastGatewayActivity("slot-1"); ok {
			t.Fatalf("expected ok=false for invalid activity content %q, got (%v, true)", bad, ts)
		}
	}

	// Valid UnixNano -> exact UTC time, true.
	want := time.Date(2026, 12, 26, 18, 5, 10, 123456789, time.UTC)
	if err := os.WriteFile(actPath, []byte(strconv.FormatInt(want.UnixNano(), 10)+"\n"), 0o600); err != nil {
		t.Fatalf("write valid activity: %v", err)
	}
	got, ok := mgr.LastGatewayActivity("slot-1")
	if !ok || !got.Equal(want) {
		t.Fatalf("LastGatewayActivity = (%v, %v), want (%v, true)", got, ok, want)
	}
}

func TestRunProxyServer_ActivityFileGitAndBlockedRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := t.TempDir()
	actPath := filepath.Join(dir, "last_activity")
	policyPath := filepath.Join(dir, "git_policy.json")
	if err := writeGitPolicyFile(policyPath, []GitRepoRule{
		{Owner: "acme", Repo: "app", Mode: contracts.RepoModeRW},
		{Owner: "acme", Repo: "ro-lib", Mode: contracts.RepoModeRO},
	}); err != nil {
		t.Fatalf("writeGitPolicyFile: %v", err)
	}

	gitUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "git-ok")
	}))
	defer gitUpstream.Close()

	apiUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer apiUpstream.Close()

	readyCh := make(chan string, 1)
	gitReadyCh := make(chan string, 1)
	go func() {
		_ = RunProxyServer(ctx, ProxyConfig{
			ListenAddr:            "127.0.0.1:0",
			AllowDomains:          []string{"allowed.test"},
			ActivityFile:          actPath,
			ActivityThrottle:      200 * time.Millisecond,
			ActivityByteThreshold: 4096,
			ActivityByteWindow:    10 * time.Second,
			LookupIP: func(_ context.Context, host string) ([]net.IPAddr, error) {
				if host == "rebind.allowed.test" {
					return []net.IPAddr{{IP: net.ParseIP("169.254.169.254")}}, nil
				}
				return nil, fmt.Errorf("nxdomain: %s", host)
			},
			GitListenAddr:         "127.0.0.1:0",
			GitPolicyFile:         policyPath,
			GitUpstreamBaseURL:    gitUpstream.URL,
			GitAPIUpstreamBaseURL: apiUpstream.URL,
			GitTokenFetcher: func(_ context.Context) (string, error) {
				return "ghp_test_token_123456", nil
			},
			OnReady:    func(addr string) { readyCh <- addr },
			OnGitReady: func(addr string) { gitReadyCh <- addr },
		})
	}()

	proxyAddr := <-readyCh
	gitAddr := <-gitReadyCh

	proxyURL, err := url.Parse("http://" + proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	proxyClient := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   5 * time.Second,
	}
	gitClient := &http.Client{Timeout: 5 * time.Second}

	// 1. Blocked HTTP requests (disallowed domain, raw IP, DNS rebind) must NOT create ActivityFile.
	for _, target := range []string{
		"http://evil.example/",
		"http://127.0.0.1:8080/",
		"http://169.254.169.254/latest/meta-data/",
		"http://rebind.allowed.test/",
	} {
		resp, err := proxyClient.Get(target)
		if err != nil {
			t.Fatalf("GET %s error: %v", target, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for %s, got %d", target, resp.StatusCode)
		}
	}

	// 2. Blocked CONNECT tunnel must NOT create ActivityFile.
	for _, host := range []string{"evil.example:443", "rebind.allowed.test:443"} {
		conn, err := net.Dial("tcp", proxyAddr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", host, host)
		line, _ := bufio.NewReader(conn).ReadString('\n')
		conn.Close()
		if !strings.Contains(line, "403") {
			t.Fatalf("expected 403 for CONNECT %s, got %q", host, line)
		}
	}

	// 3. Blocked Git requests (unlisted repo, RO push, PR merge) must NOT create ActivityFile.
	for _, reqSpec := range []struct {
		method string
		url    string
	}{
		{http.MethodGet, "http://" + gitAddr + "/github/other/secret.git/info/refs?service=git-upload-pack"},
		{http.MethodPost, "http://" + gitAddr + "/github/acme/ro-lib.git/git-receive-pack"},
		{http.MethodPut, "http://" + gitAddr + "/api/repos/acme/app/pulls/1/merge"},
	} {
		req, err := http.NewRequest(reqSpec.method, reqSpec.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := gitClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", reqSpec.method, reqSpec.url, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for %s %s, got %d", reqSpec.method, reqSpec.url, resp.StatusCode)
		}
	}

	if ts, ok := readActivityTimestamp(t, actPath); ok {
		t.Fatalf("expected no activity timestamp after only blocked/denied/SSRF requests, got %v", ts)
	}

	// 4. Allowed Git fetch records UnixNano timestamp in ActivityFile.
	beforeFirst := time.Now().UTC()
	resp, err := gitClient.Get("http://" + gitAddr + "/github/acme/app.git/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatalf("allowed git fetch failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for allowed git fetch, got %d", resp.StatusCode)
	}

	ts1, ok := readActivityTimestamp(t, actPath)
	if !ok {
		t.Fatalf("expected activity file to be written after allowed git fetch")
	}
	if ts1.Before(beforeFirst.Add(-50 * time.Millisecond)) {
		t.Fatalf("activity timestamp %v is before request start %v", ts1, beforeFirst)
	}

	// 5. Immediate second allowed request within ActivityThrottle window does NOT rewrite timestamp.
	resp2, err := gitClient.Get("http://" + gitAddr + "/api/repos/acme/app/pulls")
	if err != nil {
		t.Fatalf("throttled git api request failed: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for allowed git api request, got %d", resp2.StatusCode)
	}
	ts2, ok := readActivityTimestamp(t, actPath)
	if !ok || !ts2.Equal(ts1) {
		t.Fatalf("expected throttled request to keep timestamp %v, got %v (ok=%v)", ts1, ts2, ok)
	}

	// 6. After ActivityThrottle elapses, allowed Git API request updates timestamp.
	time.Sleep(220 * time.Millisecond)
	resp3, err := gitClient.Get("http://" + gitAddr + "/api/repos/acme/app/pulls")
	if err != nil {
		t.Fatalf("post-throttle git api request failed: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for post-throttle git api request, got %d", resp3.StatusCode)
	}
	ts3, ok := readActivityTimestamp(t, actPath)
	if !ok || !ts3.After(ts1) {
		t.Fatalf("expected post-throttle request to advance timestamp past %v, got %v (ok=%v)", ts1, ts3, ok)
	}
}
