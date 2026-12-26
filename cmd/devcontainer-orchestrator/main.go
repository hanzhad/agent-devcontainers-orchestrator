package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/agentapi"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/cache"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/gateway"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/slotfs"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	args := os.Args[1:]
	// Support container ENTRYPOINT ["/usr/local/bin/devcontainer-orchestrator"] when callers pass "devcontainer-orchestrator <subcmd> ...".
	if len(args) > 0 && args[0] == "devcontainer-orchestrator" {
		args = args[1:]
	}
	if len(args) == 0 {
		printUsage()
		os.Exit(1)
	}

	var exitCode int
	var err error
	var handledJSONErr bool

	switch args[0] {
	case "daemon":
		err = runDaemon(ctx, args[1:])
	case "gateway":
		err = runGatewayCmd(ctx, args[1:])
	case "slotfs-helper":
		err = slotfs.RunHelper(ctx, args[1:])
	case "cache-prune-helper":
		err = runCachePruneHelper(args[1:])
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		exitCode, err = runCLI(ctx, args)
		handledJSONErr = hasJSONFlag(args)
	}

	if err != nil {
		if !handledJSONErr {
			fmt.Fprintf(os.Stderr, "%s\n", formatCLIError(err))
		}
		if exitCode == 0 {
			exitCode = 1
		}
	}
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

func runGatewayCmd(ctx context.Context, args []string) error {
	fsFlags := flag.NewFlagSet("gateway", flag.ContinueOnError)
	fsFlags.SetOutput(io.Discard)
	slotID := fsFlags.String("slot", "", "slot identifier")
	listenAddr := fsFlags.String("listen", ":3128", "proxy listen address")
	allowlistFile := fsFlags.String("allowlist-file", "", "path to allowed_hosts.json")
	forwardTarget := fsFlags.String("forward-target", "", "default target host for forwarded ports")
	gitListenAddr := fsFlags.String("git-listen", "", "internal GitHub reverse-proxy listen address (e.g. :3129)")
	gitPolicyFile := fsFlags.String("git-policy-file", "", "path to git_policy.json")
	gitTokenSocket := fsFlags.String("git-token-socket", "", "path to per-slot token broker Unix socket")
	activityFile := fsFlags.String("activity-file", "", "path to gateway last_activity timestamp file")

	var allowHosts stringListFlag
	var forwardPorts stringListFlag
	fsFlags.Var(&allowHosts, "allow-host", "allowed egress domain (repeatable)")
	fsFlags.Var(&forwardPorts, "forward-port", "container port to forward (repeatable)")

	if err := fsFlags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printFlagUsage(os.Stdout, "Usage: devcontainer-orchestrator gateway [flags]", fsFlags)
			return nil
		}
		return contracts.WrapError(contracts.ErrInvalidArgument, "parse gateway flags", err)
	}
	_ = *slotID

	var ports []contracts.PortSpec
	for _, rawPort := range forwardPorts {
		p, err := strconv.Atoi(strings.TrimSpace(rawPort))
		if err != nil || p <= 0 || p > 65535 {
			return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid --forward-port %q", rawPort))
		}
		ports = append(ports, contracts.PortSpec{Port: p, Raw: p})
	}

	return gateway.RunProxyServer(ctx, gateway.ProxyConfig{
		ListenAddr:        *listenAddr,
		AllowDomains:      allowHosts,
		ForwardPorts:      ports,
		AllowlistFile:     *allowlistFile,
		ForwardTargetHost: *forwardTarget,
		GitListenAddr:     *gitListenAddr,
		GitPolicyFile:     *gitPolicyFile,
		GitTokenSocket:    *gitTokenSocket,
		ActivityFile:      *activityFile,
	})
}

func runCachePruneHelper(args []string) error {
	fsFlags := flag.NewFlagSet("cache-prune-helper", flag.ContinueOnError)
	fsFlags.SetOutput(io.Discard)
	dir := fsFlags.String("dir", "/cache", "cache directory to prune")
	limitBytes := fsFlags.Int64("limit-bytes", 0, "maximum retained bytes")
	if err := fsFlags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printFlagUsage(os.Stdout, "Usage: devcontainer-orchestrator cache-prune-helper [flags]", fsFlags)
			return nil
		}
		return contracts.WrapError(contracts.ErrInvalidArgument, "parse cache-prune-helper flags", err)
	}
	reclaimed, remaining, err := cache.PruneDirectoryStats(*dir, *limitBytes, time.Now())
	if err != nil {
		return err
	}
	out, err := json.Marshal(struct {
		ReclaimedBytes int64 `json:"reclaimed_bytes"`
		RemainingBytes int64 `json:"remaining_bytes"`
	}{
		ReclaimedBytes: reclaimed,
		RemainingBytes: remaining,
	})
	if err != nil {
		return err
	}
	_, err = os.Stdout.Write(append(out, '\n'))
	return err
}

func printUsage() {
	printUsageTo(os.Stderr)
}

func printUsageTo(w io.Writer) {
	fmt.Fprintln(w, `Usage: devcontainer-orchestrator <command> [flags]

Daemon & Helpers:
  daemon               Run PID 1 orchestrator daemon on /run/devcontainer-orchestrator/orchestrator.sock
  gateway              Run per-slot SSRF-safe HTTP/CONNECT proxy sidecar
  slotfs-helper        Run isolated helper-container file operations
  cache-prune-helper   Run isolated helper-container LRU cache pruner

Agent Commands (stateless, unified with MCP):`)
	for _, spec := range agentapi.Actions() {
		fmt.Fprintf(w, "  %-20s %s\n", spec.Name, spec.Description)
	}
	fmt.Fprintln(w, `
Operator & Utility Commands (TTY-guarded where privileged):
  auth-unlock          Read RAM forge or signing secret from stdin for a key or project (stdin pipe supported)
  quiesce              Toggle in-memory daemon quiesce gate for zero-downtime restarts (non-TTY supported)
  operator             Operator controls (pool, status, fs, acquire, resume, park, release, exec, lease-check, logs, pause, quiesce, quota, cache, rescue; requires owner TTY except quiesce)
  rescue               Inspect, annotate, list, or purge rescue archives (purge requires owner TTY)
  lease-check          Verify active session lease ownership
  ipc                  Bridge one JSON IPC request/response between stdio and Unix socket`)
}
