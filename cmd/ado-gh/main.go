package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const versionOutput = "gh version ado-gh (gateway-proxied)"

// CLI encapsulates I/O, environment, and HTTP transport for ado-gh.
type CLI struct {
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
	WorkDir    string
	Getenv     func(string) string
	GitRunner  func(args ...string) (string, error)
	HTTPClient *http.Client
}

func isGitRemoteADOInvocation(arg0 string) bool {
	s := strings.ToLower(strings.TrimSpace(arg0))
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	return s == "git-remote-ado" || s == "git-remote-ado.exe"
}

func (c *CLI) getenv(k string) string {
	if c.Getenv != nil {
		return c.Getenv(k)
	}
	return os.Getenv(k)
}

func gatewayAwareProxy(req *http.Request) (*url.URL, error) {
	host := strings.ToLower(req.URL.Hostname())
	if host == "localhost" || host == "127.0.0.1" || host == "::1" || strings.HasPrefix(host, "gateway-") {
		return nil, nil
	}
	return http.ProxyFromEnvironment(req)
}

func (c *CLI) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	// Bypass HTTP_PROXY/HTTPS_PROXY only for the internal gateway listener so external
	// 302 redirects (e.g. GitHub Actions log/artifact downloads) still traverse the proxy.
	c.HTTPClient = &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			Proxy: gatewayAwareProxy,
		},
	}
	return c.HTTPClient
}

func (c *CLI) run(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(c.Stderr, "usage: gh <auth|pr|api|version> [args]")
		return 1
	}
	switch args[0] {
	case "--version", "-v", "version":
		fmt.Fprintln(c.Stdout, versionOutput)
		return 0
	case "--help", "-h", "help":
		fmt.Fprintln(c.Stdout, "ado-gh: zero-secret gateway-proxied GitHub CLI\nCommands: auth status, pr create|view|list|edit|comment|ready|close|merge, api, version")
		return 0
	case "auth":
		return c.runAuth(args[1:])
	case "pr":
		return c.runPR(args[1:])
	case "api":
		return c.runAPI(args[1:])
	default:
		fmt.Fprintf(c.Stderr, "unknown command: gh %s\n", args[0])
		return 1
	}
}

func main() {
	cli := &CLI{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}
	if len(os.Args) > 0 && isGitRemoteADOInvocation(os.Args[0]) {
		os.Exit(cli.runGitRemoteADO(os.Args[1:]))
	}
	os.Exit(cli.run(os.Args[1:]))
}
