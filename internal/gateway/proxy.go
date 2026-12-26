package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

var defaultEssentialDomains = []string{
	"github.com",
	"api.github.com",
	"raw.githubusercontent.com",
	"codeload.github.com",
	"objects.githubusercontent.com",
	"ghcr.io",
	"pkg-containers.githubusercontent.com",
	"registry.npmjs.org",
	"nodejs.org",
	"registry.yarnpkg.com",
	"pypi.org",
	"files.pythonhosted.org",
	"proxy.golang.org",
	"sum.golang.org",
	"storage.googleapis.com",
	"crates.io",
	"static.crates.io",
	"index.crates.io",
	"deb.debian.org",
	"security.debian.org",
	"archive.ubuntu.com",
	"security.ubuntu.com",
	"dl-cdn.alpinelinux.org",
}

// DefaultAllowedDomains returns a copy of essential package and Git forge domains.
func DefaultAllowedDomains() []string {
	out := make([]string, len(defaultEssentialDomains))
	copy(out, defaultEssentialDomains)
	return out
}

// ProxyConfig configures the HTTP/HTTPS CONNECT allowlist proxy, GitHub reverse-proxy, and port forwarders.
type ProxyConfig struct {
	ListenAddr         string
	AllowDomains       []string
	ForwardPorts       []contracts.PortSpec
	AllowlistFile      string
	ForwardTargetHost  string
	LookupIP           func(ctx context.Context, host string) ([]net.IPAddr, error)
	OnReady            func(proxyAddr string)
	GitListenAddr         string
	GitPolicyFile         string
	GitTokenSocket        string
	GitUpstreamBaseURL    string
	GitAPIUpstreamBaseURL string
	GitTokenFetcher       func(ctx context.Context) (string, error)
	GitTransport          http.RoundTripper
	OnGitReady            func(gitAddr string)
	ActivityFile          string
	ActivityThrottle      time.Duration
	ActivityByteThreshold int64
	ActivityByteWindow    time.Duration
}

type allowlistStore struct {
	mu      sync.RWMutex
	domains []string
}

func newAllowlistStore(base []string, extraFile string) *allowlistStore {
	s := &allowlistStore{}
	s.reload(base, extraFile)
	return s
}

func (s *allowlistStore) reload(base []string, extraFile string) {
	merged := make([]string, 0, len(defaultEssentialDomains)+len(base))
	merged = append(merged, defaultEssentialDomains...)
	merged = append(merged, base...)

	if extraFile != "" {
		if raw, err := os.ReadFile(extraFile); err == nil {
			var payload allowlistFilePayload
			if json.Unmarshal(raw, &payload) == nil {
				merged = append(merged, payload.AllowedDomains...)
			}
		}
	}

	norm := normalizeDomains(merged)
	s.mu.Lock()
	s.domains = norm
	s.mu.Unlock()
}

func (s *allowlistStore) allows(host string) bool {
	h := normalizeDomainPattern(host)
	if h == "" {
		return false
	}
	s.mu.RLock()
	domains := s.domains
	s.mu.RUnlock()

	for _, allowed := range domains {
		if h == allowed || strings.HasSuffix(h, "."+allowed) {
			return true
		}
	}
	return false
}

func normalizeDomainPattern(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "*.")
	s = strings.TrimPrefix(s, ".")
	s = strings.TrimSuffix(s, ".")
	return s
}

var extraBlockedCIDRs = mustParseCIDRs([]string{
	"100.64.0.0/10",
	"169.254.0.0/16",
	"192.0.0.0/24",
	"fc00::/7",
	"fe80::/10",
})

func mustParseCIDRs(cidrs []string) []*net.IPNet {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, ipNet, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		out = append(out, ipNet)
	}
	return out
}

// IsBlockedIP reports whether ip falls into loopback, RFC1918, link-local,
// IPv6 ULA, CGNAT, unspecified, or multicast ranges.
func IsBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() {
		return true
	}
	for _, cidr := range extraBlockedCIDRs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// RunProxyServer runs the SSRF-safe HTTP/CONNECT proxy and forwardPorts TCP forwarders
// until ctx is cancelled.
func RunProxyServer(ctx context.Context, cfg ProxyConfig) error {
	listenAddr := cfg.ListenAddr
	if listenAddr == "" {
		listenAddr = ":3128"
	}

	lookup := cfg.LookupIP
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}

	store := newAllowlistStore(cfg.AllowDomains, cfg.AllowlistFile)
	var gitPolicy *gitPolicyStore
	gitEnabled := strings.TrimSpace(cfg.GitListenAddr) != "" || strings.TrimSpace(cfg.GitPolicyFile) != "" || strings.TrimSpace(cfg.GitTokenSocket) != "" || cfg.GitTokenFetcher != nil
	if gitEnabled {
		gitPolicy = newGitPolicyStore(cfg.GitPolicyFile)
	}

	if sigs := sighupSignals(); len(sigs) > 0 && (cfg.AllowlistFile != "" || cfg.GitPolicyFile != "") {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, sigs...)
		defer signal.Stop(sigCh)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-sigCh:
					if cfg.AllowlistFile != "" {
						store.reload(cfg.AllowDomains, cfg.AllowlistFile)
					}
					if gitPolicy != nil {
						gitPolicy.reload()
					}
				}
			}
		}()
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("listen proxy on %q", listenAddr), err)
	}
	defer ln.Close()

	if cfg.OnReady != nil {
		cfg.OnReady(ln.Addr().String())
	}

	tracker := newActivityTracker(cfg.ActivityFile, cfg.ActivityThrottle, cfg.ActivityByteWindow, cfg.ActivityByteThreshold)

	p := &egressProxy{
		store:    store,
		lookup:   lookup,
		activity: tracker,
	}

	srv := &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 30 * time.Second,
	}

	errCh := make(chan error, 2+len(cfg.ForwardPorts))
	go func() {
		if sErr := srv.Serve(ln); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			errCh <- sErr
		}
	}()

	var gitSrv *http.Server
	var gitLn net.Listener
	if gitEnabled {
		gitListen := strings.TrimSpace(cfg.GitListenAddr)
		if gitListen == "" {
			gitListen = defaultGitListenAddr
		}
		gitHandler, gErr := newGitReverseProxy(cfg, gitPolicy, lookup, tracker)
		if gErr != nil {
			_ = srv.Close()
			return gErr
		}
		var lErr error
		gitLn, lErr = net.Listen("tcp", gitListen)
		if lErr != nil {
			_ = srv.Close()
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("listen git proxy on %q", gitListen), lErr)
		}
		defer gitLn.Close()
		if cfg.OnGitReady != nil {
			cfg.OnGitReady(gitLn.Addr().String())
		}
		gitSrv = &http.Server{
			Handler:           gitHandler,
			ReadHeaderTimeout: 30 * time.Second,
		}
		go func() {
			if sErr := gitSrv.Serve(gitLn); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
				errCh <- sErr
			}
		}()
	}

	var fwdListeners []net.Listener
	for _, fp := range cfg.ForwardPorts {
		if fp.Port <= 0 || fp.Port > 65535 {
			continue
		}
		targetHost := resolveForwardTargetHost(fp, cfg.ForwardTargetHost)
		fLn, fErr := net.Listen("tcp", fmt.Sprintf(":%d", fp.Port))
		if fErr != nil {
			_ = srv.Close()
			if gitSrv != nil {
				_ = gitSrv.Close()
			}
			for _, l := range fwdListeners {
				_ = l.Close()
			}
			return contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("listen forwardPort %d", fp.Port), fErr)
		}
		fwdListeners = append(fwdListeners, fLn)
		go serveTCPForwarder(ctx, fLn, net.JoinHostPort(targetHost, strconv.Itoa(fp.Port)), tracker)
	}

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = srv.Shutdown(shutCtx)
		if gitSrv != nil {
			_ = gitSrv.Shutdown(shutCtx)
		}
		cancel()
		for _, l := range fwdListeners {
			_ = l.Close()
		}
		return nil
	case sErr := <-errCh:
		_ = srv.Close()
		if gitSrv != nil {
			_ = gitSrv.Close()
		}
		for _, l := range fwdListeners {
			_ = l.Close()
		}
		return sErr
	}
}

func resolveForwardTargetHost(fp contracts.PortSpec, defaultHost string) string {
	if s, ok := fp.Raw.(string); ok {
		if idx := strings.IndexByte(s, ':'); idx > 0 {
			host := strings.TrimSpace(s[:idx])
			if host != "" {
				return host
			}
		}
	}
	if strings.TrimSpace(fp.Label) != "" {
		return strings.TrimSpace(fp.Label)
	}
	if strings.TrimSpace(defaultHost) != "" {
		return strings.TrimSpace(defaultHost)
	}
	return "localhost"
}

func serveTCPForwarder(ctx context.Context, ln net.Listener, targetAddr string, activity *activityTracker) {
	for {
		clientConn, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			dialer := &net.Dialer{Timeout: 10 * time.Second}
			upstream, err := dialer.DialContext(ctx, "tcp", targetAddr)
			if err != nil {
				return
			}
			defer upstream.Close()
			activity.RecordRequest()
			proxyBiDirectional(c, upstream, activity)
		}(clientConn)
	}
}

type egressProxy struct {
	store    *allowlistStore
	lookup   func(ctx context.Context, host string) ([]net.IPAddr, error)
	dialIP   func(ctx context.Context, ip net.IP, port string) (net.Conn, error)
	activity *activityTracker
}

func (p *egressProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleHTTP(w, r)
}

func (p *egressProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	target := r.Host
	if target == "" && r.URL != nil {
		target = r.URL.Host
	}
	conn, err := p.dialValidated(r.Context(), target, "443")
	if err != nil {
		writeProxyError(w, err)
		return
	}
	defer conn.Close()

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	defer clientConn.Close()

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	p.activity.RecordRequest()
	proxyBiDirectional(clientConn, conn, p.activity)
}

func (p *egressProxy) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL == nil || !r.URL.IsAbs() {
		http.Error(w, "absolute proxy URL required", http.StatusBadRequest)
		return
	}
	defaultPort := "80"
	if strings.EqualFold(r.URL.Scheme, "https") {
		defaultPort = "443"
	}
	target := r.URL.Host
	if target == "" {
		target = r.Host
	}

	resolvedIP, port, err := p.validateAndResolve(r.Context(), target, defaultPort)
	if err != nil {
		writeProxyError(w, err)
		return
	}
	p.activity.RecordRequest()

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	stripHopByHopHeaders(outReq.Header)

	dialFn := p.dialIP
	if dialFn == nil {
		dialFn = dialValidatedIP
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialFn(ctx, resolvedIP, port)
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()

	resp, err := tr.RoundTrip(outReq)
	if err != nil {
		writeProxyError(w, err)
		return
	}
	defer resp.Body.Close()

	stripHopByHopHeaders(resp.Header)
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (p *egressProxy) dialValidated(ctx context.Context, target, defaultPort string) (net.Conn, error) {
	ip, port, err := p.validateAndResolve(ctx, target, defaultPort)
	if err != nil {
		return nil, err
	}
	if p.dialIP != nil {
		return p.dialIP(ctx, ip, port)
	}
	return dialValidatedIP(ctx, ip, port)
}

func (p *egressProxy) validateAndResolve(ctx context.Context, target, defaultPort string) (net.IP, string, error) {
	host, port, err := splitHostPortWithDefault(target, defaultPort)
	if err != nil {
		return nil, "", contracts.NewError(contracts.ErrInvalidArgument, err.Error())
	}

	cleanHost := strings.TrimSpace(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if cleanHost == "" {
		return nil, "", contracts.NewError(contracts.ErrSSRFBlocked, "empty target host")
	}

	if net.ParseIP(cleanHost) != nil || looksLikeNumericIP(cleanHost) {
		return nil, "", contracts.NewError(contracts.ErrSSRFBlocked, fmt.Sprintf("raw IP literal %q is forbidden", cleanHost))
	}

	if !p.store.allows(cleanHost) {
		return nil, "", contracts.NewError(contracts.ErrEgressDenied, fmt.Sprintf("domain %q is not in egress allowlist", cleanHost))
	}

	addrs, err := p.lookup(ctx, cleanHost)
	if err != nil || len(addrs) == 0 {
		return nil, "", contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("resolve %q", cleanHost), err)
	}

	for _, addr := range addrs {
		if IsBlockedIP(addr.IP) {
			return nil, "", contracts.NewError(contracts.ErrSSRFBlocked, fmt.Sprintf("resolved IP %s for %q is in a blocked range", addr.IP.String(), cleanHost))
		}
	}

	return addrs[0].IP, port, nil
}

func dialValidatedIP(ctx context.Context, ip net.IP, port string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout: 15 * time.Second,
		Control: func(network, address string, _ syscall.RawConn) error {
			h, _, err := net.SplitHostPort(address)
			if err != nil {
				return contracts.NewError(contracts.ErrSSRFBlocked, "invalid socket target address")
			}
			parsed := net.ParseIP(strings.Trim(h, "[]"))
			if IsBlockedIP(parsed) {
				return contracts.NewError(contracts.ErrSSRFBlocked, fmt.Sprintf("socket connect blocked for IP %s", h))
			}
			return nil
		},
	}
	return dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
}

func splitHostPortWithDefault(target, defaultPort string) (string, string, error) {
	s := strings.TrimSpace(target)
	if s == "" {
		return "", "", fmt.Errorf("empty target")
	}
	if strings.HasPrefix(s, "[") {
		if strings.HasSuffix(s, "]") {
			return s, defaultPort, nil
		}
		h, p, err := net.SplitHostPort(s)
		if err != nil {
			return "", "", err
		}
		if err := validatePort(p); err != nil {
			return "", "", err
		}
		return h, p, nil
	}
	if strings.Contains(s, ":") {
		if net.ParseIP(s) != nil {
			return s, defaultPort, nil
		}
		h, p, err := net.SplitHostPort(s)
		if err != nil {
			return "", "", err
		}
		if err := validatePort(p); err != nil {
			return "", "", err
		}
		return h, p, nil
	}
	return s, defaultPort, nil
}

func validatePort(p string) error {
	n, err := strconv.Atoi(p)
	if err != nil || n <= 0 || n > 65535 {
		return fmt.Errorf("invalid port %q", p)
	}
	return nil
}

func looksLikeNumericIP(host string) bool {
	if _, err := strconv.ParseUint(host, 0, 64); err == nil {
		return true
	}
	parts := strings.Split(host, ".")
	if len(parts) > 1 && len(parts) <= 4 {
		allNum := true
		for _, part := range parts {
			if _, err := strconv.ParseUint(part, 0, 64); err != nil {
				allNum = false
				break
			}
		}
		if allNum {
			return true
		}
	}
	return false
}

func writeProxyError(w http.ResponseWriter, err error) {
	if contracts.IsCode(err, contracts.ErrSSRFBlocked) || contracts.IsCode(err, contracts.ErrEgressDenied) {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if contracts.IsCode(err, contracts.ErrInvalidArgument) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Error(w, err.Error(), http.StatusBadGateway)
}

func stripHopByHopHeaders(h http.Header) {
	for _, key := range []string{
		"Connection",
		"Proxy-Connection",
		"Keep-Alive",
		"Proxy-Authenticate",
		"Proxy-Authorization",
		"TE",
		"Trailers",
		"Transfer-Encoding",
		"Upgrade",
	} {
		h.Del(key)
	}
}

func proxyBiDirectional(a, b net.Conn, activity *activityTracker) {
	var wg sync.WaitGroup
	wg.Add(2)
	copyOne := func(dst, src net.Conn) {
		defer wg.Done()
		var w io.Writer = dst
		if activity != nil {
			w = &activityWriter{dst: dst, tracker: activity}
		}
		_, _ = io.Copy(w, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}
	go copyOne(a, b)
	go copyOne(b, a)
	wg.Wait()
}
