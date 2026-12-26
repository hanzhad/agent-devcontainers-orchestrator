package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type recordedCmd struct {
	name string
	args []string
}

type mockDockerRunner struct {
	mu    sync.Mutex
	calls []recordedCmd
	hook  func(name string, args []string) (string, string, error)
}

func (m *mockDockerRunner) Run(_ context.Context, name string, args ...string) (string, string, error) {
	m.mu.Lock()
	m.calls = append(m.calls, recordedCmd{name: name, args: append([]string(nil), args...)})
	hook := m.hook
	m.mu.Unlock()
	if hook != nil {
		return hook(name, args)
	}
	return "", "", nil
}

func TestStartGatewayUpdateAndStop(t *testing.T) {
	stateDir := t.TempDir()
	runner := &mockDockerRunner{
		hook: func(name string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			if strings.HasPrefix(joined, "run -d") {
				return "gw-container-123\n", "", nil
			}
			if strings.HasPrefix(joined, "port gateway-slot-1") {
				return "3000/tcp -> 127.0.0.1:42103\n8080/tcp -> 0.0.0.0:42104\n", "", nil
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

	cid, netName, mappings, err := mgr.StartGateway(
		context.Background(),
		"slot-1",
		[]string{"api.openai.com"},
		[]contracts.PortSpec{{Port: 3000}, {Port: 8080}},
	)
	if err != nil {
		t.Fatalf("StartGateway failed: %v", err)
	}
	if cid != "gw-container-123" || netName != "agent-slot-slot-1" {
		t.Fatalf("unexpected cid=%q net=%q", cid, netName)
	}
	if mappings["3000"] != "127.0.0.1:42103" || mappings["8080"] != "127.0.0.1:42104" {
		t.Fatalf("unexpected port mappings: %+v", mappings)
	}

	runner.mu.Lock()
	calls := append([]recordedCmd(nil), runner.calls...)
	runner.mu.Unlock()
	var sawNetCreate, sawHardenedRun, sawConnect bool
	for _, c := range calls {
		cmd := strings.Join(c.args, " ")
		if strings.Contains(cmd, "network create") && strings.Contains(cmd, "--internal") {
			sawNetCreate = true
		}
		if strings.Contains(cmd, "run -d") && strings.Contains(cmd, "--cap-drop=ALL") && strings.Contains(cmd, "--security-opt=no-new-privileges") && strings.Contains(cmd, "127.0.0.1:0:3000") && strings.Contains(cmd, "--forward-target slot-slot-1") {
			sawHardenedRun = true
		}
		if strings.Contains(cmd, "network connect") && strings.Contains(cmd, "agent-slot-slot-1") {
			sawConnect = true
		}
	}
	if !sawNetCreate || !sawHardenedRun || !sawConnect {
		t.Fatalf("missing expected docker calls: net=%v run=%v connect=%v", sawNetCreate, sawHardenedRun, sawConnect)
	}
	for _, c := range calls {
		cmd := strings.Join(c.args, " ")
		if strings.Contains(cmd, "run -d") && strings.Contains(cmd, "--allow-host") {
			t.Fatalf("StartGateway with StateDir must not pass immutable --allow-host CLI flags: %s", cmd)
		}
	}

	if err := mgr.UpdateAllowedHosts(context.Background(), "slot-1", []string{"example.org"}); err != nil {
		t.Fatalf("UpdateAllowedHosts failed: %v", err)
	}
	rawAL, err := os.ReadFile(filepath.Join(stateDir, "gateway", "slot-1", "allowed_hosts.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawAL), "example.org") {
		t.Fatalf("expected updated allowlist file to contain example.org, got %s", string(rawAL))
	}

	if err := mgr.StopGateway(context.Background(), "slot-1"); err != nil {
		t.Fatalf("StopGateway failed: %v", err)
	}
}

func TestParseDockerInspectPorts(t *testing.T) {
	raw := `{"3000/tcp":[{"HostIp":"127.0.0.1","HostPort":"49152"}],"5432/tcp":[{"HostIp":"127.0.0.1","HostPort":"49153"}]}`
	m, err := ParseDockerInspectPorts(raw, []contracts.PortSpec{{Port: 3000}})
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 1 || m["3000"] != "127.0.0.1:49152" {
		t.Fatalf("unexpected inspect parse: %+v", m)
	}
}

func TestIsBlockedIPRanges(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"127.10.0.5",
		"10.0.0.1",
		"172.16.5.4",
		"192.168.1.10",
		"169.254.169.254",
		"100.64.0.1",
		"0.0.0.0",
		"224.0.0.1",
		"::1",
		"::",
		"fe80::1",
		"fc00::1",
		"fd12:3456:789a::1",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
	}
	for _, s := range blocked {
		ip := net.ParseIP(s)
		if !IsBlockedIP(ip) {
			t.Fatalf("expected IP %s to be blocked", s)
		}
	}

	allowed := []string{
		"93.184.216.34",
		"140.82.121.4",
		"2606:4700:4700::1111",
	}
	for _, s := range allowed {
		ip := net.ParseIP(s)
		if IsBlockedIP(ip) {
			t.Fatalf("expected public IP %s to be allowed", s)
		}
	}
}

func TestProxyAllowlistAndSSRFBlocking(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan string, 1)
	dnsMap := map[string][]net.IPAddr{
		"rebind-meta.allowed.test":  {{IP: net.ParseIP("169.254.169.254")}},
		"rebind-loop.allowed.test":  {{IP: net.ParseIP("127.0.0.1")}},
		"rebind-rfc.allowed.test":   {{IP: net.ParseIP("10.0.0.1")}},
		"rebind-v6.allowed.test":    {{IP: net.ParseIP("::1")}},
		"rebind-mixed.allowed.test": {{IP: net.ParseIP("93.184.216.34")}, {IP: net.ParseIP("192.168.1.5")}},
		"sub.allowed.test":          {{IP: net.ParseIP("93.184.216.34")}},
	}

	go func() {
		_ = RunProxyServer(ctx, ProxyConfig{
			ListenAddr:   "127.0.0.1:0",
			AllowDomains: []string{"allowed.test"},
			LookupIP: func(_ context.Context, host string) ([]net.IPAddr, error) {
				if ips, ok := dnsMap[host]; ok {
					return ips, nil
				}
				return nil, fmt.Errorf("nxdomain: %s", host)
			},
			OnReady: func(addr string) {
				readyCh <- addr
			},
		})
	}()

	proxyAddr := <-readyCh
	proxyURL, err := url.Parse("http://" + proxyAddr)
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   5 * time.Second,
	}

	resp, err := client.Get("http://evil.com/secret")
	if err != nil {
		t.Fatalf("GET evil.com failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed domain, got %d", resp.StatusCode)
	}

	resp, err = client.Get("http://notallowed.test/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for suffix-spoof domain, got %d", resp.StatusCode)
	}

	for _, rawTarget := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://127.0.0.1:8080/",
		"http://10.0.0.1/",
		"http://[::1]:8080/",
	} {
		resp, err := client.Get(rawTarget)
		if err != nil {
			t.Fatalf("GET %s error: %v", rawTarget, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for raw IP %s, got %d", rawTarget, resp.StatusCode)
		}
	}

	for _, rebindHost := range []string{
		"rebind-meta.allowed.test",
		"rebind-loop.allowed.test",
		"rebind-rfc.allowed.test",
		"rebind-v6.allowed.test",
		"rebind-mixed.allowed.test",
	} {
		resp, err := client.Get("http://" + rebindHost + "/")
		if err != nil {
			t.Fatalf("GET %s error: %v", rebindHost, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for DNS rebinding host %s, got %d", rebindHost, resp.StatusCode)
		}

		conn, err := net.Dial("tcp", proxyAddr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(conn, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n\r\n", rebindHost, rebindHost)
		br := bufio.NewReader(conn)
		statusLine, _ := br.ReadString('\n')
		conn.Close()
		if !strings.Contains(statusLine, "403") {
			t.Fatalf("expected 403 for CONNECT %s, got %q", rebindHost, statusLine)
		}
	}
}

func TestProxyAllowlistControlAndForwarder(t *testing.T) {
	store := newAllowlistStore([]string{"*.example.org", "custom.dev"}, "")
	if !store.allows("api.example.org") || !store.allows("example.org") {
		t.Fatal("expected exact and subdomain match for example.org")
	}
	if !store.allows("github.com") || !store.allows("registry.npmjs.org") {
		t.Fatal("expected essential default domains to be allowed")
	}
	if store.allows("badexample.org") {
		t.Fatal("suffix spoofing badexample.org must be denied")
	}

	_, err := dialValidatedIP(context.Background(), net.ParseIP("127.0.0.1"), "80")
	if err == nil || !strings.Contains(err.Error(), "SSRF") {
		t.Fatalf("expected SSRF error from dialValidatedIP Control hook, got %v", err)
	}

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "forwarded-ok")
	}))
	defer backend.Close()

	fwdLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer fwdLn.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveTCPForwarder(ctx, fwdLn, strings.TrimPrefix(backend.URL, "http://"), nil)

	resp, err := http.Get("http://" + fwdLn.Addr().String())
	if err != nil {
		t.Fatalf("forwarded GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "forwarded-ok" {
		t.Fatalf("unexpected forwarded response: %q", string(body))
	}
}

func TestProxyHTTPAndConnectAllowlistRoundTrip(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "upstream-ok:"+r.Host)
	}))
	defer upstream.Close()
	upstreamAddr := strings.TrimPrefix(upstream.URL, "http://")

	store := newAllowlistStore([]string{"pkg.example.org"}, "")
	p := &egressProxy{
		store: store,
		lookup: func(_ context.Context, host string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		},
		dialIP: func(ctx context.Context, ip net.IP, port string) (net.Conn, error) {
			if IsBlockedIP(ip) {
				return nil, fmt.Errorf("unexpected blocked IP %s", ip)
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", upstreamAddr)
		},
	}

	proxySrv := httptest.NewServer(p)
	defer proxySrv.Close()
	proxyURL, _ := url.Parse(proxySrv.URL)

	// 1. Plain HTTP proxy request to allowed domain.
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   5 * time.Second,
	}
	resp, err := client.Get("http://sub.pkg.example.org/hello")
	if err != nil {
		t.Fatalf("HTTP proxy GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "upstream-ok:sub.pkg.example.org" {
		t.Fatalf("unexpected HTTP proxy response: status=%d body=%q", resp.StatusCode, string(body))
	}

	// 2. HTTPS CONNECT tunnel to allowed domain.
	conn, err := net.Dial("tcp", strings.TrimPrefix(proxySrv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = fmt.Fprintf(conn, "CONNECT sub.pkg.example.org:443 HTTP/1.1\r\nHost: sub.pkg.example.org:443\r\n\r\n")
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(statusLine, "200 Connection Established") {
		t.Fatalf("expected 200 Connection Established, got %q", statusLine)
	}
	// Consume blank line after 200 header.
	_, _ = br.ReadString('\n')
	_, _ = fmt.Fprintf(conn, "GET /tunnel HTTP/1.1\r\nHost: sub.pkg.example.org\r\nConnection: close\r\n\r\n")
	tunnelResp, _ := io.ReadAll(br)
	if !strings.Contains(string(tunnelResp), "upstream-ok:sub.pkg.example.org") {
		t.Fatalf("unexpected CONNECT tunnel response: %q", string(tunnelResp))
	}
}

func TestProxySIGHUPRevokesAllowlistedDomain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGHUP dynamic reload test requires POSIX signals")
	}

	alPath := filepath.Join(t.TempDir(), "allowed_hosts.json")
	if err := writeAllowlistFile(alPath, []string{"temp-lease.test"}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan string, 1)
	go func() {
		_ = RunProxyServer(ctx, ProxyConfig{
			ListenAddr:    "127.0.0.1:0",
			AllowlistFile: alPath,
			LookupIP: func(_ context.Context, host string) ([]net.IPAddr, error) {
				return nil, fmt.Errorf("nxdomain:%s", host)
			},
			OnReady: func(addr string) {
				readyCh <- addr
			},
		})
	}()

	proxyAddr := <-readyCh
	proxyURL, err := url.Parse("http://" + proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   5 * time.Second,
	}

	// Initially allowed in allowed_hosts.json -> passes allowlist and fails DNS lookup (502).
	resp, err := client.Get("http://temp-lease.test/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 while temp-lease.test is allowlisted, got %d", resp.StatusCode)
	}

	// Revoke domain on warm-slot reuse by updating allowed_hosts.json and sending SIGHUP.
	if err := writeAllowlistFile(alPath, nil); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r2, err := client.Get("http://temp-lease.test/")
		if err != nil {
			t.Fatal(err)
		}
		code := r2.StatusCode
		r2.Body.Close()
		if code == http.StatusForbidden {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("expected temp-lease.test to be revoked (403) after SIGHUP reload")
}

func TestStartGatewayDooDBindMountAndInstanceLabel(t *testing.T) {
	stateDir := t.TempDir()
	normStateDir := filepath.ToSlash(stateDir)
	mountsJSON := fmt.Sprintf(`[{"Type":"bind","Source":"/Users/alice/ado-state","Destination":%q}]`, normStateDir)

	runner := &mockDockerRunner{
		hook: func(name string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "inspect --format {{json .Mounts}}"):
				return mountsJSON + "\n", "", nil
			case strings.HasPrefix(joined, "run -d"):
				return "gw-dood-1\n", "", nil
			default:
				return "", "", nil
			}
		},
	}

	mgr := New(Config{
		EngineImage: "devcontainer-orchestrator:test",
		ExternalNet: "bridge",
		StateDir:    stateDir,
		InstanceID:  "inst-mac-1",
		Runner:      runner,
	})

	if _, _, _, err := mgr.StartGateway(context.Background(), "slot-dood", []string{"example.com"}, nil); err != nil {
		t.Fatalf("StartGateway failed: %v", err)
	}

	runner.mu.Lock()
	calls := append([]recordedCmd(nil), runner.calls...)
	runner.mu.Unlock()

	var sawNetLabel, sawHostBindMount, sawAllowlistFlag, sawRunLabel bool
	for _, c := range calls {
		cmd := strings.Join(c.args, " ")
		if strings.HasPrefix(cmd, "network create") && strings.Contains(cmd, "--label ado.instance=inst-mac-1") {
			sawNetLabel = true
		}
		if strings.HasPrefix(cmd, "run -d") {
			if strings.Contains(cmd, "-v /Users/alice/ado-state/gateway/slot-dood:/run/gateway:ro") {
				sawHostBindMount = true
			}
			if strings.Contains(cmd, "--allowlist-file /run/gateway/allowed_hosts.json") {
				sawAllowlistFlag = true
			}
			if strings.Contains(cmd, "--label ado.instance=inst-mac-1") {
				sawRunLabel = true
			}
		}
	}
	if !sawNetLabel || !sawHostBindMount || !sawAllowlistFlag || !sawRunLabel {
		t.Fatalf("expected DooD host mount and instance labels: netLabel=%v hostBind=%v allowlist=%v runLabel=%v calls=%+v",
			sawNetLabel, sawHostBindMount, sawAllowlistFlag, sawRunLabel, calls)
	}
}

func TestStartGatewayDooDVolumeMountTranslation(t *testing.T) {
	stateDir := t.TempDir()
	normStateDir := filepath.ToSlash(stateDir)
	mountsJSON := fmt.Sprintf(`[{"Type":"volume","Name":"ado_state_vol","Destination":%q}]`, normStateDir)

	runner := &mockDockerRunner{
		hook: func(name string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "inspect --format {{json .Mounts}}"):
				return mountsJSON + "\n", "", nil
			case strings.HasPrefix(joined, "run -d"):
				return "gw-vol-1\n", "", nil
			default:
				return "", "", nil
			}
		},
	}

	mgr := New(Config{
		EngineImage: "devcontainer-orchestrator:test",
		StateDir:    stateDir,
		Runner:      runner,
	})

	if _, _, _, err := mgr.StartGateway(context.Background(), "slot-vol", []string{"example.com"}, nil); err != nil {
		t.Fatalf("StartGateway failed: %v", err)
	}

	runner.mu.Lock()
	calls := append([]recordedCmd(nil), runner.calls...)
	runner.mu.Unlock()

	var sawVolMount, sawVolAllowlist bool
	for _, c := range calls {
		cmd := strings.Join(c.args, " ")
		if strings.HasPrefix(cmd, "run -d") {
			if strings.Contains(cmd, "-v ado_state_vol:/run/gateway:ro") {
				sawVolMount = true
			}
			if strings.Contains(cmd, "--allowlist-file /run/gateway/gateway/slot-vol/allowed_hosts.json") {
				sawVolAllowlist = true
			}
		}
	}
	if !sawVolMount || !sawVolAllowlist {
		t.Fatalf("expected named volume mount and relative allowlist path: volMount=%v volAllowlist=%v calls=%+v",
			sawVolMount, sawVolAllowlist, calls)
	}
}

func TestPauseAndResumeGateway(t *testing.T) {
	stateDir := t.TempDir()
	startFails := false
	runner := &mockDockerRunner{
		hook: func(name string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			switch {
			case strings.HasPrefix(joined, "start gateway-slot-p"):
				if startFails {
					return "", "Error response from daemon: No such container: gateway-slot-p", fmt.Errorf("exit status 1")
				}
				return "gateway-slot-p\n", "", nil
			case strings.HasPrefix(joined, "inspect --format {{.Id}} gateway-slot-p"):
				return "gw-existing-id\n", "", nil
			case strings.HasPrefix(joined, "run -d"):
				return "gw-recreated-id\n", "", nil
			case strings.HasPrefix(joined, "port gateway-slot-p"):
				return "3000/tcp -> 127.0.0.1:43000\n", "", nil
			default:
				return "", "", nil
			}
		},
	}

	mgr := New(Config{
		EngineImage: "devcontainer-orchestrator:test",
		StateDir:    stateDir,
		Runner:      runner,
	})

	if err := mgr.PauseGateway(context.Background(), "slot-p"); err != nil {
		t.Fatalf("PauseGateway failed: %v", err)
	}
	cid, _, mappings, recreated, err := mgr.ResumeGateway(context.Background(), "slot-p", []string{"example.com"}, []contracts.PortSpec{{Port: 3000}})
	if err != nil {
		t.Fatalf("ResumeGateway (existing) failed: %v", err)
	}
	if recreated || cid != "gw-existing-id" || mappings["3000"] != "127.0.0.1:43000" {
		t.Fatalf("unexpected existing resume result: cid=%q recreated=%v mappings=%+v", cid, recreated, mappings)
	}

	// Simulate vanished gateway container -> ResumeGateway recreates it.
	startFails = true
	cid2, _, _, recreated2, err := mgr.ResumeGateway(context.Background(), "slot-p", []string{"example.com"}, []contracts.PortSpec{{Port: 3000}})
	if err != nil {
		t.Fatalf("ResumeGateway (vanished) failed: %v", err)
	}
	if !recreated2 || cid2 != "gw-recreated-id" {
		t.Fatalf("expected recreated gateway, got cid=%q recreated=%v", cid2, recreated2)
	}
}

func TestPauseAndResumeGateway_ReleasesAndRecreatesNetwork(t *testing.T) {
	stateDir := t.TempDir()
	netExists := true
	var calls []string

	runner := &mockDockerRunner{
		hook: func(name string, args []string) (string, string, error) {
			joined := strings.Join(args, " ")
			calls = append(calls, joined)
			switch {
			case strings.HasPrefix(joined, "ps -a --filter network=agent-slot-slot-net"):
				return "dev-cid-123 dev-container\ngw-cid-456 gateway-slot-net\n", "", nil
			case strings.HasPrefix(joined, "network rm agent-slot-slot-net"):
				netExists = false
				return "agent-slot-slot-net\n", "", nil
			case strings.HasPrefix(joined, "network inspect agent-slot-slot-net"):
				if !netExists {
					return "", "Error: No such network: agent-slot-slot-net", fmt.Errorf("exit status 1")
				}
				return "[]\n", "", nil
			case strings.HasPrefix(joined, "network create"):
				netExists = true
				return "new-net-id\n", "", nil
			case strings.HasPrefix(joined, "start gateway-slot-net"):
				return "gateway-slot-net\n", "", nil
			case strings.HasPrefix(joined, "inspect --format {{.Id}} gateway-slot-net"):
				return "gw-cid-456\n", "", nil
			case strings.HasPrefix(joined, "port gateway-slot-net"):
				return "8080/tcp -> 127.0.0.1:48080\n", "", nil
			default:
				return "", "", nil
			}
		},
	}

	mgr := New(Config{
		EngineImage: "devcontainer-orchestrator:test",
		StateDir:    stateDir,
		Runner:      runner,
	})

	if err := mgr.PauseGateway(context.Background(), "slot-net"); err != nil {
		t.Fatalf("PauseGateway failed: %v", err)
	}
	if netExists {
		t.Fatal("expected PauseGateway to remove agent-slot-slot-net")
	}

	parkedFile := filepath.Join(stateDir, "gateway", "slot-net", parkedContainersFileName)
	raw, err := os.ReadFile(parkedFile)
	if err != nil {
		t.Fatalf("expected parked_containers.json to be written: %v", err)
	}
	if !strings.Contains(string(raw), "dev-cid-123") || strings.Contains(string(raw), "gw-cid-456") {
		t.Fatalf("unexpected parked_containers.json contents: %s", string(raw))
	}

	cid, netName, mappings, recreated, err := mgr.ResumeGateway(context.Background(), "slot-net", []string{"example.com"}, []contracts.PortSpec{{Port: 8080}})
	if err != nil {
		t.Fatalf("ResumeGateway failed: %v", err)
	}
	if recreated || cid != "gw-cid-456" || netName != "agent-slot-slot-net" || mappings["8080"] != "127.0.0.1:48080" {
		t.Fatalf("unexpected resume result: cid=%q net=%q recreated=%v mappings=%+v", cid, netName, recreated, mappings)
	}
	if !netExists {
		t.Fatal("expected ResumeGateway to recreate agent-slot-slot-net")
	}
	if _, err := os.Stat(parkedFile); !os.IsNotExist(err) {
		t.Fatalf("expected parked_containers.json to be removed after resume, stat err=%v", err)
	}

	var sawDisconnectDev, sawCreateNet, sawConnectGW, sawConnectDev bool
	for _, c := range calls {
		if c == "network disconnect -f agent-slot-slot-net dev-cid-123" {
			sawDisconnectDev = true
		}
		if strings.HasPrefix(c, "network create --driver bridge --internal") && strings.HasSuffix(c, "agent-slot-slot-net") {
			sawCreateNet = true
		}
		if c == "network connect --alias gateway-slot-net agent-slot-slot-net gateway-slot-net" {
			sawConnectGW = true
		}
		if c == "network connect agent-slot-slot-net dev-cid-123" {
			sawConnectDev = true
		}
	}
	if !sawDisconnectDev || !sawCreateNet || !sawConnectGW || !sawConnectDev {
		t.Fatalf("missing expected docker network calls: disconnectDev=%v createNet=%v connectGW=%v connectDev=%v calls=%+v",
			sawDisconnectDev, sawCreateNet, sawConnectGW, sawConnectDev, calls)
	}
}
func TestGatewayManager_UpdateGitPolicyAndRepoTokenProvider(t *testing.T) {
	stateDir := t.TempDir()
	runner := &mockDockerRunner{}

	mgr := New(Config{
		EngineImage: "devcontainer-orchestrator:test",
		StateDir:    stateDir,
		Runner:      runner,
		GitRepoTokenProvider: func(_ context.Context, slotID, targetRepo string) (string, error) {
			return fmt.Sprintf("ghs_cfg_%s_%s", slotID, targetRepo), nil
		},
	})

	sockPath, err := mgr.EnsureTokenBroker("slot-v3")
	if err != nil {
		t.Fatalf("EnsureTokenBroker: %v", err)
	}
	defer mgr.StopTokenBroker("slot-v3")

	client := newTokenBrokerClient(sockPath)
	tok, err := client.TokenForRepo(context.Background(), "acme/demo-app")
	if err != nil || tok != "ghs_cfg_slot-v3_acme/demo-app" {
		t.Fatalf("TokenForRepo(config provider) = (%q, %v), want ghs_cfg_slot-v3_acme/demo-app", tok, err)
	}

	mgr.SetGitRepoTokenProvider(func(_ context.Context, slotID, targetRepo string) (string, error) {
		if targetRepo == "" {
			return "ghs_override_primary_" + slotID, nil
		}
		return fmt.Sprintf("ghs_override_%s_%s", slotID, targetRepo), nil
	})

	tokOverride, err := client.TokenForRepo(context.Background(), "acme/secondary")
	if err != nil || tokOverride != "ghs_override_slot-v3_acme/secondary" {
		t.Fatalf("TokenForRepo(override provider) = (%q, %v), want ghs_override_slot-v3_acme/secondary", tokOverride, err)
	}
	tokEmpty, err := client.TokenForRepo(context.Background(), "")
	if err != nil || tokEmpty != "ghs_override_primary_slot-v3" {
		t.Fatalf("TokenForRepo(empty repo) = (%q, %v), want ghs_override_primary_slot-v3", tokEmpty, err)
	}

	if err := mgr.UpdateGitPolicy(context.Background(), "slot-v3", contracts.AuthModeApp, []GitRepoRule{
		{Owner: "acme", Repo: "demo-app.git", Mode: contracts.RepoModeRW},
		{Owner: "acme", Repo: "secondary", Mode: contracts.RepoModeRO},
	}); err != nil {
		t.Fatalf("UpdateGitPolicy: %v", err)
	}

	policyFile := filepath.Join(stateDir, "gateway", "slot-v3", gitPolicyFileName)
	rawPolicy, err := os.ReadFile(policyFile)
	if err != nil {
		t.Fatalf("read git_policy.json: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(rawPolicy))
	dec.DisallowUnknownFields()
	var parsed gitPolicyFilePayload
	if err := dec.Decode(&parsed); err != nil {
		t.Fatalf("strict decode git_policy.json failed: %v (raw=%s)", err, string(rawPolicy))
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		t.Fatalf("unexpected trailing data in git_policy.json: %v", err)
	}
	if parsed.AuthMode != contracts.AuthModeApp {
		t.Fatalf("git_policy.json auth_mode = %q, want %q", parsed.AuthMode, contracts.AuthModeApp)
	}
	if len(parsed.Repos) != 2 || parsed.Repos[0].Repo != "demo-app" || parsed.Repos[0].Mode != contracts.RepoModeRW || parsed.Repos[1].Repo != "secondary" || parsed.Repos[1].Mode != contracts.RepoModeRO {
		t.Fatalf("unexpected git_policy.json repos: %+v", parsed.Repos)
	}

	runner.mu.Lock()
	calls := append([]recordedCmd(nil), runner.calls...)
	runner.mu.Unlock()
	sawHUP := false
	for _, c := range calls {
		if strings.Join(c.args, " ") == "kill -s HUP gateway-slot-v3" {
			sawHUP = true
		}
	}
	if !sawHUP {
		t.Fatalf("expected UpdateGitPolicy to signal SIGHUP to gateway-slot-v3, calls=%+v", calls)
	}
}
