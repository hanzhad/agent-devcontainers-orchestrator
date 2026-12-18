package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
)

var utf8BOM = []byte{0xef, 0xbb, 0xbf}

type stringListFlag []string

func (s *stringListFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringListFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

func defaultSocket() string {
	if v := strings.TrimSpace(os.Getenv("DEVCONTAINER_ORCHESTRATOR_SOCKET")); v != "" {
		return v
	}
	return operator.DefaultSocketPath
}

func runCLI(ctx context.Context, args []string) (int, error) {
	return runCLIWithClient(ctx, args, nil, os.Stdin, os.Stdout, os.Stderr)
}

func runCLIWithClient(ctx context.Context, args []string, client contracts.EngineClient, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "missing subcommand")
	}
	sub := args[0]
	rest := args[1:]

	getClient := func(socketPath string) contracts.EngineClient {
		if client != nil {
			return client
		}
		return operator.NewIPCClient(socketPath)
	}

	switch sub {
	case "-h", "--help", "help":
		printUsageTo(stdout)
		return 0, nil
	case "auth-unlock":
		return cliAuthUnlock(ctx, rest, getClient, stdin, stdout)
	case "doctor":
		return cliDoctor(ctx, rest, getClient, stdout)
	case "init":
		return cliInit(ctx, rest, getClient, stdout)
	case "project":
		return cliProject(ctx, rest, getClient, stdin, stdout)
	case "set-remote":
		return cliSetRemote(ctx, rest, getClient, stdout)
	case "acquire":
		return cliAcquire(ctx, rest, getClient, stdout)
	case "release":
		return cliRelease(ctx, rest, getClient, stdout)
	case "park":
		return cliPark(ctx, rest, getClient, stdout)
	case "resume":
		return cliResume(ctx, rest, getClient, stdout)
	case "exec":
		return cliExec(ctx, rest, getClient, stdout, stderr)
	case "fs":
		return cliFS(ctx, rest, getClient, stdin, stdout)
	case "lease-check":
		return cliLeaseCheck(ctx, rest, getClient, stdout)
	case "status":
		return cliStatus(ctx, rest, getClient, stdout)
	case "ipc":
		return cliIPC(ctx, rest, stdin, stdout)
	case "operator":
		return cliOperator(ctx, rest, getClient, stdin, stdout, stderr)
	case "rescue":
		return cliRescue(ctx, rest, getClient, stdout)
	default:
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unknown subcommand %q", sub))
	}
}

func cliAuthUnlock(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdin io.Reader, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("auth-unlock")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	key := fsFlags.String("key", "", "named RAM secret key")
	project := fsFlags.String("project", "", "project key, label, or path")
	kindFlag := fsFlags.String("kind", string(contracts.SecretKindForge), "secret kind (forge or signing)")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(
		fsFlags,
		args,
		map[string]bool{"socket": true, "key": true, "project": true, "kind": true},
		stdout,
		"Usage: devcontainer-orchestrator auth-unlock (--key <name> | --project <key|label|path>) [--kind forge|signing] [flags]",
	); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	trimmedKey := strings.TrimSpace(*key)
	trimmedProject := strings.TrimSpace(*project)
	if trimmedKey == "" && trimmedProject == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "--key or --project is required")
	}
	if trimmedKey != "" && trimmedProject != "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "specify either --key or --project, not both")
	}
	kind := contracts.SecretKind(strings.ToLower(strings.TrimSpace(*kindFlag)))
	if kind == "" {
		kind = contracts.SecretKindForge
	}
	if kind != contracts.SecretKindForge && kind != contracts.SecretKindSigning {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid --kind %q (must be forge or signing)", *kindFlag))
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		return 1, contracts.WrapError(contracts.ErrInvalidArgument, "read secret from stdin", err)
	}
	token := strings.TrimRight(string(raw), "\r\n")
	if strings.TrimSpace(token) == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "secret on stdin cannot be empty")
	}
	var resp contracts.AuthUnlockResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodAuthUnlock, contracts.AuthUnlockRequest{
		Key:     trimmedKey,
		Project: trimmedProject,
		Kind:    kind,
		Token:   token,
	}, &resp); err != nil {
		return 1, err
	}
	if *jsonOut {
		return 0, writeJSON(stdout, resp)
	}
	if resp.ProjectLabel != "" {
		_, _ = fmt.Fprintf(stdout, "Unlocked RAM %s secret %s for %s (%s)\n", resp.Kind, resp.Key, resp.ProjectLabel, resp.ProjectKey)
	} else {
		_, _ = fmt.Fprintf(stdout, "Unlocked RAM %s secret %s\n", resp.Kind, resp.Key)
	}
	return 0, nil
}

func cliDoctor(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("doctor")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	project := fsFlags.String("project", "", "project path, label, or key")
	live := fsFlags.Bool("live", false, "verify remote credentials live")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{"socket": true, "project": true}, stdout, "Usage: devcontainer-orchestrator doctor [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	var resp contracts.DoctorResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodDoctor, contracts.DoctorRequest{
		Project: *project,
		Live:    *live,
	}, &resp); err != nil {
		return 1, err
	}
	if *jsonOut {
		if err := writeJSON(stdout, resp); err != nil {
			return 1, err
		}
		if !resp.OK {
			return 1, nil
		}
		return 0, nil
	}
	for _, c := range resp.Checks {
		_, _ = fmt.Fprintf(stdout, "[%s] %s: %s\n", strings.ToUpper(c.Status), c.Name, c.Message)
		if c.Hint != "" {
			_, _ = fmt.Fprintf(stdout, "      hint: %s\n", c.Hint)
		}
	}
	if !resp.OK {
		return 1, nil
	}
	return 0, nil
}

func cliInit(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("init")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	project := fsFlags.String("project", "", "project path")
	force := fsFlags.Bool("force", false, "overwrite existing templates")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{"socket": true, "project": true}, stdout, "Usage: devcontainer-orchestrator init --project <path> [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	if strings.TrimSpace(*project) == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "--project is required")
	}
	var resp contracts.InitResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodInit, contracts.InitRequest{
		Project: *project,
		Force:   *force,
	}, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
}

func cliProject(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdin io.Reader, stdout io.Writer) (int, error) {
	if len(args) > 0 && isHelpFlag(args[0]) {
		_, _ = fmt.Fprintln(stdout, "Usage: devcontainer-orchestrator project <create|clone|sync> [flags]\n\nSubcommands:\n  create   Create a new project repository in PROJECTS_ROOT\n  clone    Clone or update a repository mirror in PROJECTS_ROOT\n  sync     Import or sync a project repository archive")
		return 0, nil
	}
	if len(args) == 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "project subcommand required (create|clone|sync)")
	}
	action := args[0]
	rest := args[1:]
	switch action {
	case "create":
		fsFlags := newFlagSet("project create")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		holder := fsFlags.String("holder", "", "optional holder")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true, "holder": true}, stdout, "Usage: devcontainer-orchestrator project create <name> [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		if fsFlags.NArg() < 1 {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "project name is required")
		}
		var resp contracts.ProjectCreateResponse
		if err := getClient(*socket).Call(ctx, contracts.MethodProjectCreate, contracts.ProjectCreateRequest{
			Name:   fsFlags.Arg(0),
			Holder: *holder,
		}, &resp); err != nil {
			return 1, err
		}
		return 0, writeResult(stdout, *jsonOut, resp)

	case "clone":
		fsFlags := newFlagSet("project clone")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true}, stdout, "Usage: devcontainer-orchestrator project clone <owner/repo|url> [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		if fsFlags.NArg() < 1 || strings.TrimSpace(fsFlags.Arg(0)) == "" {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "repository slug or URL is required")
		}
		var resp contracts.ProjectCloneResponse
		if err := getClient(*socket).Call(ctx, contracts.MethodProjectClone, contracts.ProjectCloneRequest{
			Repo: fsFlags.Arg(0),
		}, &resp); err != nil {
			return 1, err
		}
		return 0, writeResult(stdout, *jsonOut, resp)

	case "sync":
		fsFlags := newFlagSet("project sync")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		archiveB64 := fsFlags.String("archive-base64", "", "base64 tar.gz archive")
		remoteURL := fsFlags.String("remote", "", "optional origin remote URL")
		stdinJSON := fsFlags.Bool("stdin-json", false, "read ProjectSyncRequest JSON from stdin")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true, "archive-base64": true, "remote": true}, stdout, "Usage: devcontainer-orchestrator project sync [name] [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		var req contracts.ProjectSyncRequest
		if *stdinJSON {
			if err := decodeStdinJSON(stdin, &req, false); err != nil {
				return 1, err
			}
		}
		if req.Name == "" && fsFlags.NArg() > 0 {
			req.Name = fsFlags.Arg(0)
		}
		if *archiveB64 != "" {
			req.ArchiveBase64 = *archiveB64
		}
		if *remoteURL != "" {
			req.RemoteURL = *remoteURL
		}
		if strings.TrimSpace(req.Name) == "" {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "project name is required")
		}
		var resp contracts.ProjectSyncResponse
		if err := getClient(*socket).Call(ctx, contracts.MethodProjectSync, req, &resp); err != nil {
			return 1, err
		}
		return 0, writeResult(stdout, *jsonOut, resp)

	default:
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unknown project subcommand %q", action))
	}
}

func cliSetRemote(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("set-remote")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	project := fsFlags.String("project", "", "project path, label, or key")
	remote := fsFlags.String("remote", "", "origin remote URL")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{"socket": true, "project": true, "remote": true}, stdout, "Usage: devcontainer-orchestrator set-remote --project <path|label|key> --remote <url> [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	if strings.TrimSpace(*project) == "" || strings.TrimSpace(*remote) == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "--project and --remote are required")
	}
	var resp contracts.SetRemoteResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodSetRemote, contracts.SetRemoteRequest{
		Project:   *project,
		RemoteURL: *remote,
	}, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
}

func cliAcquire(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("acquire")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	project := fsFlags.String("project", "", "project path, label, or key")
	holder := fsFlags.String("holder", "", "holder identifier")
	session := fsFlags.String("session", "", "optional session identifier")
	slotID := fsFlags.String("slot", "", "optional specific slot ID")
	ephemeral := fsFlags.Bool("ephemeral", false, "use 15m idle limit and skip rescue archive")
	wait := fsFlags.Bool("wait", false, "wait for quota/capacity")
	timeoutStr := fsFlags.String("timeout", "", "wait timeout duration")
	freshDB := fsFlags.Bool("fresh-db", false, "recreate dataVolumes")
	refresh := fsFlags.Bool("refresh", false, "rebuild with --build-no-cache")
	inlineJSON := fsFlags.String("inline-json", "", "raw devcontainer.json string")
	configSource := fsFlags.String("config-source", "", "devcontainer config source (auto|local|remote)")
	remoteHint := fsFlags.String("remote-hint", "", "optional remote URL or owner/repo hint")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	var allowHosts stringListFlag
	fsFlags.Var(&allowHosts, "allow-host", "extra allowed domain (repeatable)")

	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{
		"socket": true, "project": true, "holder": true, "session": true,
		"slot": true, "timeout": true, "allow-host": true, "inline-json": true,
		"config-source": true, "remote-hint": true,
	}, stdout, "Usage: devcontainer-orchestrator acquire --holder <id> [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	if strings.TrimSpace(*holder) == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "--holder is required")
	}
	normConfigSource := contracts.ConfigSourceMode(strings.ToLower(strings.TrimSpace(*configSource)))
	switch normConfigSource {
	case "", contracts.ConfigSourceAuto, contracts.ConfigSourceLocal, contracts.ConfigSourceRemote:
	default:
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid --config-source %q (must be auto, local, or remote)", *configSource))
	}
	timeoutSec, err := parseDurationSeconds(*timeoutStr)
	if err != nil {
		return 1, err
	}

	var resp contracts.AcquireResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodAcquire, contracts.AcquireRequest{
		Project:           *project,
		Holder:            *holder,
		SessionID:         *session,
		SlotID:            *slotID,
		Ephemeral:         *ephemeral,
		Wait:              *wait,
		TimeoutSec:        timeoutSec,
		FreshDB:           *freshDB,
		Refresh:           *refresh,
		AllowHosts:        allowHosts,
		InlineJSON:        *inlineJSON,
		ConfigSource:      normConfigSource,
		ProjectRemoteHint: strings.TrimSpace(*remoteHint),
	}, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
}

func cliRelease(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("release")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	holder := fsFlags.String("holder", "", "holder identifier")
	discard := fsFlags.Bool("discard", false, "discard dirty or undelivered changes")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{"socket": true, "holder": true}, stdout, "Usage: devcontainer-orchestrator release <slot_id> --holder <id> [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	if fsFlags.NArg() < 1 || strings.TrimSpace(*holder) == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "usage: devcontainer-orchestrator release <slot_id> --holder <id> [--discard]")
	}
	var resp contracts.ReleaseResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodRelease, contracts.ReleaseRequest{
		SlotID:  fsFlags.Arg(0),
		Holder:  *holder,
		Discard: *discard,
	}, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
}

func cliPark(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("park")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	holder := fsFlags.String("holder", "", "holder identifier")
	reason := fsFlags.String("reason", "", "optional park reason")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{"socket": true, "holder": true, "reason": true}, stdout, "Usage: devcontainer-orchestrator park <slot_id> --holder <id> [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	if fsFlags.NArg() < 1 || strings.TrimSpace(*holder) == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "usage: devcontainer-orchestrator park <slot_id> --holder <id> [--reason <text>]")
	}
	var resp contracts.ParkResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodPark, contracts.ParkRequest{
		SlotID: fsFlags.Arg(0),
		Holder: *holder,
		Reason: *reason,
	}, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
}

func cliResume(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("resume")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	project := fsFlags.String("project", "", "project path, label, or key")
	holder := fsFlags.String("holder", "", "holder identifier")
	session := fsFlags.String("session", "", "optional session identifier")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	var allowHosts stringListFlag
	fsFlags.Var(&allowHosts, "allow-host", "extra allowed domain (repeatable)")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{
		"socket": true, "project": true, "holder": true, "session": true, "allow-host": true,
	}, stdout, "Usage: devcontainer-orchestrator resume <target> --holder <id> [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	if fsFlags.NArg() < 1 || strings.TrimSpace(*holder) == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "usage: devcontainer-orchestrator resume <target> [--project <path>] --holder <id>")
	}
	var resp contracts.ResumeResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodResume, contracts.ResumeRequest{
		Target:     fsFlags.Arg(0),
		Project:    *project,
		Holder:     *holder,
		SessionID:  *session,
		AllowHosts: allowHosts,
	}, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
}
func cliExec(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout, stderr io.Writer) (int, error) {
	var head, cmdArgs []string
	splitIdx := -1
	for i, a := range args {
		if a == "--" {
			splitIdx = i
			break
		}
	}
	if splitIdx >= 0 {
		head = args[:splitIdx]
		cmdArgs = args[splitIdx+1:]
	} else {
		head = args
	}

	fsFlags := newFlagSet("exec")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	leaseToken := fsFlags.String("lease-token", "", "one-time lease token")
	cwd := fsFlags.String("cwd", "", "relative working directory inside /workspaces")
	timeoutStr := fsFlags.String("timeout", "", "command timeout duration")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, head, map[string]bool{
		"socket": true, "lease-token": true, "cwd": true, "timeout": true,
	}, stdout, "Usage: devcontainer-orchestrator exec <slot_id> --lease-token <tok> [flags] -- <cmd...>"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	if fsFlags.NArg() < 1 || strings.TrimSpace(*leaseToken) == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "usage: devcontainer-orchestrator exec <slot_id> --lease-token <tok> -- <cmd...>")
	}
	slotID := fsFlags.Arg(0)
	if len(cmdArgs) == 0 && fsFlags.NArg() > 1 {
		cmdArgs = fsFlags.Args()[1:]
	}
	if len(cmdArgs) == 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "command after -- is required")
	}
	timeoutSec, err := parseDurationSeconds(*timeoutStr)
	if err != nil {
		return 1, err
	}

	var resp contracts.ExecResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodExec, contracts.ExecRequest{
		SlotID:     slotID,
		LeaseToken: *leaseToken,
		Cwd:        *cwd,
		Command:    cmdArgs,
		TimeoutSec: timeoutSec,
	}, &resp); err != nil {
		return 1, err
	}
	if *jsonOut {
		if err := writeJSON(stdout, resp); err != nil {
			return 1, err
		}
		return resp.ExitCode, nil
	}
	if resp.Stdout != "" {
		_, _ = io.WriteString(stdout, resp.Stdout)
	}
	if resp.Stderr != "" {
		_, _ = io.WriteString(stderr, resp.Stderr)
	}
	return resp.ExitCode, nil
}

func cliFS(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdin io.Reader, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("fs")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	project := fsFlags.String("project", "", "project path, label, or key (required for @main)")
	stdinJSON := fsFlags.Bool("stdin-json", false, "read SlotFSRequest parameters from stdin JSON")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	fsUsage := "Usage: devcontainer-orchestrator fs <read|grep|glob|diff|log|compare|write|edit|put|get> <slot_id|@main> [flags]"

	if (len(args) > 0 && isHelpFlag(args[0])) || (len(args) >= 2 && isHelpFlag(args[1])) {
		printFlagUsage(stdout, fsUsage, fsFlags)
		return 0, nil
	}
	if len(args) < 2 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "usage: devcontainer-orchestrator fs <read|grep|glob|diff|log|compare|write|edit|put|get> <slot_id|@main> [--project <path>] --stdin-json")
	}
	op := contracts.FSOperation(args[0])
	target := args[1]
	rest := args[2:]

	if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true, "project": true}, stdout, fsUsage); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}

	var req contracts.SlotFSRequest
	if *stdinJSON {
		if err := decodeStdinJSON(stdin, &req, true); err != nil {
			return 1, err
		}
	}
	req.Op = op
	if req.Target == "" {
		req.Target = target
	}
	if *project != "" {
		req.Project = *project
	}

	var resp contracts.SlotFSResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodFS, req, &resp); err != nil {
		return 1, err
	}
	_ = jsonOut
	return 0, writeJSON(stdout, resp)
}

func cliLeaseCheck(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("lease-check")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	project := fsFlags.String("project", "", "project path, label, or key")
	session := fsFlags.String("session", "", "session ID")
	tokenSHA := fsFlags.String("token-sha256", "", "sha256 hex digest of lease_token")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{
		"socket": true, "project": true, "session": true, "token-sha256": true,
	}, stdout, "Usage: devcontainer-orchestrator lease-check <slot_id> [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	if fsFlags.NArg() < 1 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
	}
	var resp contracts.LeaseCheckResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodLeaseCheck, contracts.LeaseCheckRequest{
		SlotID:      fsFlags.Arg(0),
		Project:     *project,
		SessionID:   *session,
		TokenSHA256: *tokenSHA,
	}, &resp); err != nil {
		return 1, err
	}
	if *jsonOut {
		if err := writeJSON(stdout, resp); err != nil {
			return 1, err
		}
	} else {
		_, _ = fmt.Fprintf(stdout, "valid=%v slot=%s state=%s holder=%s\n", resp.Valid, resp.SlotID, resp.State, resp.Holder)
	}
	if !resp.Valid {
		return 1, nil
	}
	return 0, nil
}

func cliStatus(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("status")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	project := fsFlags.String("project", "", "project path, label, or key filter")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{"socket": true, "project": true}, stdout, "Usage: devcontainer-orchestrator status [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	var resp contracts.PoolStatusV1
	if err := getClient(*socket).Call(ctx, contracts.MethodStatus, contracts.StatusRequest{
		Project: *project,
	}, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
}

func cliIPC(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("ipc")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{"socket": true}, stdout, "Usage: devcontainer-orchestrator ipc [--socket <path>]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}

	sockPath := strings.TrimSpace(*socket)
	if sockPath == "" {
		sockPath = defaultSocket()
	}

	type lineResult struct {
		line []byte
		err  error
	}
	stdinReader := bufio.NewReader(stdin)
	lineCh := make(chan lineResult, 1)
	go func() {
		line, err := stdinReader.ReadBytes('\n')
		lineCh <- lineResult{line: line, err: err}
	}()

	var res lineResult
	select {
	case <-ctx.Done():
		writeIPCError(stdout, "", contracts.WrapError(contracts.ErrCallerCancelled, "IPC bridge cancelled", ctx.Err()))
		return 1, nil
	case res = <-lineCh:
	}

	trimmed := bytes.TrimSpace(bytes.TrimPrefix(res.line, utf8BOM))
	if len(trimmed) == 0 {
		if res.err != nil && !errors.Is(res.err, io.EOF) {
			writeIPCError(stdout, "", contracts.WrapError(contracts.ErrInvalidArgument, "read IPC request from stdin", res.err))
		} else {
			writeIPCError(stdout, "", contracts.NewError(contracts.ErrInvalidArgument, "empty IPC request on stdin"))
		}
		return 1, nil
	}
	if res.err != nil && !errors.Is(res.err, io.EOF) {
		writeIPCError(stdout, "", contracts.WrapError(contracts.ErrInvalidArgument, "read IPC request from stdin", res.err))
		return 1, nil
	}

	var req contracts.IPCRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		writeIPCError(stdout, "", contracts.WrapError(contracts.ErrInvalidArgument, "decode IPC request", err))
		return 1, nil
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", sockPath)
	if err != nil {
		var ee *contracts.EngineError
		if ctx.Err() != nil {
			ee = contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled while connecting to daemon", ctx.Err())
		} else {
			ee = contracts.WrapError(contracts.ErrInternal, fmt.Sprintf("connect to devcontainer-orchestrator daemon at %s", sockPath), err).
				WithHint("Ensure devcontainer-orchestrator daemon is running and " + sockPath + " is accessible.")
		}
		writeIPCError(stdout, req.RequestID, ee)
		return 1, nil
	}
	defer conn.Close()

	done := make(chan struct{})
	var lifelineClosed atomic.Bool

	// Caller Lifeline: close Unix socket immediately on signal/context cancel or stdin EOF.
	go func() {
		select {
		case <-ctx.Done():
			lifelineClosed.Store(true)
			_ = conn.Close()
		case <-done:
		}
	}()

	wireReq := append([]byte(nil), trimmed...)
	wireReq = append(wireReq, '\n')
	if _, err := conn.Write(wireReq); err != nil {
		close(done)
		if ctx.Err() != nil {
			writeIPCError(stdout, req.RequestID, contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled while writing IPC request", ctx.Err()))
		} else if lifelineClosed.Load() {
			writeIPCError(stdout, req.RequestID, contracts.NewError(contracts.ErrCallerCancelled, "caller disconnected (stdin EOF)"))
		} else {
			writeIPCError(stdout, req.RequestID, contracts.WrapError(contracts.ErrInternal, "write IPC request to daemon", err))
		}
		return 1, nil
	}

	if errors.Is(res.err, io.EOF) {
		lifelineClosed.Store(true)
		_ = conn.Close()
	} else {
		go func() {
			var buf [1]byte
			for {
				_, rErr := stdinReader.Read(buf[:])
				if rErr != nil {
					select {
					case <-done:
					default:
						lifelineClosed.Store(true)
						_ = conn.Close()
					}
					return
				}
			}
		}()
	}

	connReader := bufio.NewReader(conn)
	respLine, err := connReader.ReadBytes('\n')
	close(done)
	if err != nil && (len(bytes.TrimSpace(respLine)) == 0 || !errors.Is(err, io.EOF)) {
		if ctx.Err() != nil {
			writeIPCError(stdout, req.RequestID, contracts.WrapError(contracts.ErrCallerCancelled, "request cancelled while awaiting IPC response", ctx.Err()))
		} else if lifelineClosed.Load() {
			writeIPCError(stdout, req.RequestID, contracts.NewError(contracts.ErrCallerCancelled, "caller disconnected (stdin EOF)"))
		} else {
			writeIPCError(stdout, req.RequestID, contracts.WrapError(contracts.ErrInternal, "read IPC response from daemon", err))
		}
		return 1, nil
	}

	trimmedResp := bytes.TrimSpace(respLine)
	var ipcResp contracts.IPCResponse
	if err := json.Unmarshal(trimmedResp, &ipcResp); err != nil {
		writeIPCError(stdout, req.RequestID, contracts.WrapError(contracts.ErrInternal, "decode IPC response from daemon", err))
		return 1, nil
	}
	_, _ = stdout.Write(append(trimmedResp, '\n'))
	if !ipcResp.OK {
		return 1, nil
	}
	return 0, nil
}

func cliOperator(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(args) > 0 && isHelpFlag(args[0]) {
		_, _ = fmt.Fprintln(stdout, "Usage: devcontainer-orchestrator operator <subcommand> [flags]\n\nSubcommands:\n  pool|status|fs|acquire|resume|park|release|exec|lease-check|logs|pause|quota|cache|rescue")
		return 0, nil
	}
	if len(args) == 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "operator subcommand required (pool|status|fs|acquire|resume|park|release|exec|lease-check|logs|pause|quota|cache|rescue)")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "status":
		return cliStatus(ctx, rest, getClient, stdout)
	case "fs":
		return cliFS(ctx, rest, getClient, stdin, stdout)
	case "acquire":
		return cliAcquire(ctx, rest, getClient, stdout)
	case "resume":
		return cliResume(ctx, rest, getClient, stdout)
	case "park":
		return cliPark(ctx, rest, getClient, stdout)
	case "release":
		return cliRelease(ctx, rest, getClient, stdout)
	case "exec":
		return cliExec(ctx, rest, getClient, stdout, stderr)
	case "lease-check":
		return cliLeaseCheck(ctx, rest, getClient, stdout)
	case "pool":
		fsFlags := newFlagSet("operator pool")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		project := fsFlags.String("project", "", "project filter")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true, "project": true}, stdout, "Usage: devcontainer-orchestrator operator pool [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		var resp contracts.PoolStatusV1
		if err := getClient(*socket).Call(ctx, contracts.MethodOperatorPool, contracts.StatusRequest{Project: *project}, &resp); err != nil {
			return 1, err
		}
		return 0, writeResult(stdout, *jsonOut, resp)

	case "logs":
		fsFlags := newFlagSet("operator logs")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		service := fsFlags.String("service", "", "optional service name")
		tail := fsFlags.Int("tail", 200, "trailing log lines")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true, "service": true, "tail": true}, stdout, "Usage: devcontainer-orchestrator operator logs <slot_id> [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		if fsFlags.NArg() < 1 {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
		}
		var resp contracts.LogsResponseV1
		if err := getClient(*socket).Call(ctx, contracts.MethodOperatorLogs, contracts.OperatorLogsRequest{
			SlotID:  fsFlags.Arg(0),
			Service: *service,
			Tail:    *tail,
		}, &resp); err != nil {
			return 1, err
		}
		if *jsonOut {
			return 0, writeJSON(stdout, resp)
		}
		_, _ = io.WriteString(stdout, resp.Logs)
		return 0, nil

	case "pause":
		fsFlags := newFlagSet("operator pause")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		onFlag := fsFlags.Bool("on", false, "pause acquires")
		offFlag := fsFlags.Bool("off", false, "resume acquires")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true}, stdout, "Usage: devcontainer-orchestrator operator pause <true|false|--on|--off> [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		paused := *onFlag
		if !*onFlag && !*offFlag {
			if fsFlags.NArg() < 1 {
				return 1, contracts.NewError(contracts.ErrInvalidArgument, "specify true|false or --on|--off")
			}
			v, err := strconv.ParseBool(fsFlags.Arg(0))
			if err != nil {
				return 1, contracts.WrapError(contracts.ErrInvalidArgument, "invalid pause boolean", err)
			}
			paused = v
		}
		var resp contracts.PoolStatusV1
		if err := getClient(*socket).Call(ctx, contracts.MethodOperatorPause, contracts.OperatorPauseRequest{Paused: paused}, &resp); err != nil {
			return 1, err
		}
		return 0, writeResult(stdout, *jsonOut, resp)

	case "quota":
		if len(rest) > 0 && (rest[0] == "get" || rest[0] == "set") {
			mode := rest[0]
			rest = rest[1:]
			if mode == "get" {
				fsFlags := newFlagSet("operator quota get")
				socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
				jsonOut := fsFlags.Bool("json", false, "output JSON")
				if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true}, stdout, "Usage: devcontainer-orchestrator operator quota get [flags]"); err != nil {
					return 1, err
				} else if helped {
					return 0, nil
				}
				var resp contracts.QuotaResponseV1
				if err := getClient(*socket).Call(ctx, contracts.MethodOperatorQuotaGet, contracts.OperatorQuotaRequest{}, &resp); err != nil {
					return 1, err
				}
				return 0, writeResult(stdout, *jsonOut, resp)
			}
		}
		fsFlags := newFlagSet("operator quota")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		holder := fsFlags.String("holder", "", "holder prefix")
		maxSlots := fsFlags.Int("max", -1, "max slots (0 pauses subtree)")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true, "holder": true, "max": true}, stdout, "Usage: devcontainer-orchestrator operator quota [get|set] [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		if *holder == "" {
			var resp contracts.QuotaResponseV1
			if err := getClient(*socket).Call(ctx, contracts.MethodOperatorQuotaGet, contracts.OperatorQuotaRequest{}, &resp); err != nil {
				return 1, err
			}
			return 0, writeResult(stdout, *jsonOut, resp)
		}
		if *maxSlots < 0 {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "--max >= 0 is required when setting quota")
		}
		var resp contracts.QuotaResponseV1
		if err := getClient(*socket).Call(ctx, contracts.MethodOperatorQuotaSet, contracts.OperatorQuotaRequest{
			HolderPrefix: *holder,
			MaxSlots:     maxSlots,
		}, &resp); err != nil {
			return 1, err
		}
		return 0, writeResult(stdout, *jsonOut, resp)

	case "cache":
		if len(rest) > 0 && isHelpFlag(rest[0]) {
			_, _ = fmt.Fprintln(stdout, "Usage: devcontainer-orchestrator operator cache prune [--wait] [--json]")
			return 0, nil
		}
		if len(rest) == 0 || rest[0] != "prune" {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "usage: devcontainer-orchestrator operator cache prune [--wait] [--json]")
		}
		fsFlags := newFlagSet("operator cache prune")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		wait := fsFlags.Bool("wait", false, "wait for prune completion")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest[1:], map[string]bool{"socket": true}, stdout, "Usage: devcontainer-orchestrator operator cache prune [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		var resp contracts.CachePruneResponseV1
		if err := getClient(*socket).Call(ctx, contracts.MethodOperatorCachePrune, contracts.OperatorCachePruneRequest{Wait: *wait}, &resp); err != nil {
			return 1, err
		}
		return 0, writeResult(stdout, *jsonOut, resp)

	case "rescue":
		return cliRescue(ctx, rest, getClient, stdout)

	default:
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unknown operator subcommand %q", sub))
	}
}

func cliRescue(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	if len(args) > 0 && isHelpFlag(args[0]) {
		_, _ = fmt.Fprintln(stdout, "Usage: devcontainer-orchestrator rescue <list|inspect|annotate|purge> [flags]\n\nSubcommands:\n  list       List rescue archives\n  inspect    Inspect a rescue archive\n  annotate   Attach an annotation to a rescue archive\n  purge      Purge a rescue archive")
		return 0, nil
	}
	if len(args) == 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "rescue subcommand required (list|inspect|annotate|purge)")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		fsFlags := newFlagSet("rescue list")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		project := fsFlags.String("project", "", "optional project filter")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true, "project": true}, stdout, "Usage: devcontainer-orchestrator rescue list [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		var resp []contracts.RescueMetadata
		if err := getClient(*socket).Call(ctx, contracts.MethodRescueList, contracts.RescueListRequest{Project: *project}, &resp); err != nil {
			return 1, err
		}
		return 0, writeResult(stdout, *jsonOut, resp)

	case "inspect":
		fsFlags := newFlagSet("rescue inspect")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true}, stdout, "Usage: devcontainer-orchestrator rescue inspect <archive_id> [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		if fsFlags.NArg() < 1 {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "archive_id is required")
		}
		var resp contracts.RescueInspectResponse
		if err := getClient(*socket).Call(ctx, contracts.MethodRescueInspect, contracts.RescueInspectRequest{ArchiveID: fsFlags.Arg(0)}, &resp); err != nil {
			return 1, err
		}
		return 0, writeResult(stdout, *jsonOut, resp)

	case "annotate":
		fsFlags := newFlagSet("rescue annotate")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		note := fsFlags.String("note", "", "annotation text")
		author := fsFlags.String("author", "", "annotation author")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true, "note": true, "author": true}, stdout, "Usage: devcontainer-orchestrator rescue annotate <archive_id> --note <text> [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		if fsFlags.NArg() < 1 || strings.TrimSpace(*note) == "" {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "usage: devcontainer-orchestrator rescue annotate <archive_id> --note <text>")
		}
		var resp contracts.RescueMetadata
		if err := getClient(*socket).Call(ctx, contracts.MethodRescueAnnotate, contracts.RescueAnnotateRequest{
			ArchiveID: fsFlags.Arg(0),
			Author:    *author,
			Note:      *note,
		}, &resp); err != nil {
			return 1, err
		}
		return 0, writeResult(stdout, *jsonOut, resp)

	case "purge":
		fsFlags := newFlagSet("rescue purge")
		socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
		force := fsFlags.Bool("force", false, "force purge")
		jsonOut := fsFlags.Bool("json", false, "output JSON")
		if helped, err := parseFlexibleFlags(fsFlags, rest, map[string]bool{"socket": true}, stdout, "Usage: devcontainer-orchestrator rescue purge <archive_id> [flags]"); err != nil {
			return 1, err
		} else if helped {
			return 0, nil
		}
		if fsFlags.NArg() < 1 {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "archive_id is required")
		}
		var resp map[string]any
		if err := getClient(*socket).Call(ctx, contracts.MethodRescuePurge, contracts.RescuePurgeRequest{
			ArchiveID: fsFlags.Arg(0),
			Force:     *force,
		}, &resp); err != nil {
			return 1, err
		}
		return 0, writeResult(stdout, *jsonOut, resp)

	default:
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unknown rescue subcommand %q", sub))
	}
}

func isHelpFlag(arg string) bool {
	return arg == "-h" || arg == "--help" || arg == "-help"
}

func printFlagUsage(out io.Writer, usageLine string, fsFlags *flag.FlagSet) {
	if out == nil {
		return
	}
	if usageLine != "" {
		_, _ = fmt.Fprintln(out, usageLine)
	}
	if fsFlags != nil {
		hasFlags := false
		fsFlags.VisitAll(func(*flag.Flag) { hasFlags = true })
		if hasFlags {
			_, _ = fmt.Fprintln(out, "\nFlags:")
			fsFlags.SetOutput(out)
			fsFlags.PrintDefaults()
			fsFlags.SetOutput(io.Discard)
		}
	}
}

func decodeStdinJSON(r io.Reader, dst any, allowEmpty bool) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return contracts.WrapError(contracts.ErrInvalidArgument, fmt.Sprintf("read --stdin-json: %v", err), err)
	}
	raw = bytes.TrimPrefix(raw, utf8BOM)
	if len(bytes.TrimSpace(raw)) == 0 {
		if allowEmpty {
			return nil
		}
		return contracts.WrapError(contracts.ErrInvalidArgument, "decode --stdin-json: unexpected end of JSON input", io.EOF)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return contracts.WrapError(contracts.ErrInvalidArgument, fmt.Sprintf("decode --stdin-json: %v", err), err)
	}
	return nil
}

func newFlagSet(name string) *flag.FlagSet {
	fsFlags := flag.NewFlagSet(name, flag.ContinueOnError)
	fsFlags.SetOutput(io.Discard)
	return fsFlags
}

// parseFlexibleFlags reorders flags before positional arguments so callers can mix flag/positional ordering.
func parseFlexibleFlags(fsFlags *flag.FlagSet, args []string, valueFlags map[string]bool, out io.Writer, usageLine string) (bool, error) {
	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flagArgs = append(flagArgs, a)
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && valueFlags[name] && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
		} else {
			posArgs = append(posArgs, a)
		}
	}
	reordered := append(flagArgs, posArgs...)
	if err := fsFlags.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printFlagUsage(out, usageLine, fsFlags)
			return true, nil
		}
		return false, contracts.WrapError(contracts.ErrInvalidArgument, err.Error(), err)
	}
	return false, nil
}

func parseDurationSeconds(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
		return secs, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, contracts.WrapError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid duration %q", raw), err)
	}
	return int64(d.Seconds()), nil
}

func writeResult(w io.Writer, _ bool, v any) error {
	return writeJSON(w, v)
}

func writeJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func formatCLIError(err error) string {
	if ee, ok := contracts.AsEngineError(err); ok {
		if ee.Hint != "" {
			return fmt.Sprintf("%s\nHint: %s", ee.Error(), ee.Hint)
		}
		return ee.Error()
	}
	return err.Error()
}