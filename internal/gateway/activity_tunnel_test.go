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
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestActivityTracker_ByteWindowIgnoresKeepalives(t *testing.T) {
	actPath := filepath.Join(t.TempDir(), "last_activity")
	tracker := newActivityTracker(actPath, 50*time.Millisecond, 500*time.Millisecond, 4096)

	// Small periodic keepalives below threshold must not write activity.
	for i := 0; i < 4; i++ {
		tracker.RecordBytes(512)
	}
	if ts, ok := readActivityTimestamp(t, actPath); ok {
		t.Fatalf("expected no activity timestamp below byte threshold, got %v", ts)
	}

	// Pushing the window over the threshold records activity.
	tracker.RecordBytes(2048)
	ts1, ok := readActivityTimestamp(t, actPath)
	if !ok {
		t.Fatalf("expected activity timestamp after reaching byte threshold")
	}

	// Wait for both byte window and throttle to expire, then verify a fresh burst advances timestamp.
	time.Sleep(550 * time.Millisecond)
	tracker.RecordBytes(512)
	ts2, ok := readActivityTimestamp(t, actPath)
	if !ok || !ts2.Equal(ts1) {
		t.Fatalf("expected small burst after window reset to keep %v, got %v (ok=%v)", ts1, ts2, ok)
	}

	tracker.RecordBytes(4096)
	ts3, ok := readActivityTimestamp(t, actPath)
	if !ok || !ts3.After(ts1) {
		t.Fatalf("expected full burst after throttle to advance past %v, got %v (ok=%v)", ts1, ts3, ok)
	}
}

func TestEgressProxy_AllowedHTTPAndConnectRecordActivity(t *testing.T) {
	dir := t.TempDir()
	actPath := filepath.Join(dir, "last_activity")
	tracker := newActivityTracker(actPath, 100*time.Millisecond, 10*time.Second, 4096)

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, backendPort, err := net.SplitHostPort(backendURL.Host)
	if err != nil {
		t.Fatal(err)
	}

	proxy := &egressProxy{
		store: newAllowlistStore([]string{"allowed.test"}, ""),
		lookup: func(_ context.Context, host string) ([]net.IPAddr, error) {
			if host == "allowed.test" {
				return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
			}
			return nil, fmt.Errorf("nxdomain: %s", host)
		},
		dialIP: func(ctx context.Context, _ net.IP, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", backendPort))
		},
		activity: tracker,
	}
	proxySrv := httptest.NewServer(proxy)
	defer proxySrv.Close()
	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   5 * time.Second,
	}
	resp, err := client.Get("http://allowed.test/")
	if err != nil {
		t.Fatalf("allowed HTTP GET failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	ts1, ok := readActivityTimestamp(t, actPath)
	if !ok {
		t.Fatalf("expected activity timestamp after allowed HTTP request")
	}

	// Wait for throttle, then verify CONNECT tunnel records activity.
	time.Sleep(120 * time.Millisecond)
	conn, err := net.Dial("tcp", proxyURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = fmt.Fprintf(conn, "CONNECT allowed.test:443 HTTP/1.1\r\nHost: allowed.test:443\r\n\r\n")
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	if !strings.Contains(line, "200") {
		t.Fatalf("expected 200 for allowed CONNECT, got %q", line)
	}
	// Drain rest of headers and close cleanly.
	conn.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ts2, ok := readActivityTimestamp(t, actPath); ok && ts2.After(ts1) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	ts2, ok := readActivityTimestamp(t, actPath)
	t.Fatalf("expected CONNECT tunnel to advance activity timestamp past %v, got %v (ok=%v)", ts1, ts2, ok)
}
