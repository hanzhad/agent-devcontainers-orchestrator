package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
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
	"syscall"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/agentapi"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
)

var (
	utf8BOM                   = []byte{0xef, 0xbb, 0xbf}
	hasOwnerTTY               = detectOwnerTTY
	cliIPCRetryInitialBackoff = 100 * time.Millisecond
	cliIPCRetryMaxBackoff     = 500 * time.Millisecond
	cliIPCRetryMaxElapsed     = 10 * time.Second
)

type stringListFlag []string

func (s *stringListFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringListFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

type stringMapFlag map[string]string

func (m *stringMapFlag) String() string {
	if m == nil || len(*m) == 0 {
		return ""
	}
	b, _ := json.Marshal(*m)
	return string(b)
}

func (m *stringMapFlag) Set(val string) error {
	if *m == nil {
		*m = make(map[string]string)
	}
	trimmed := strings.TrimSpace(val)
	if strings.HasPrefix(trimmed, "{") {
		var parsed map[string]string
		if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
			return fmt.Errorf("invalid JSON map: %w", err)
		}
		for k, v := range parsed {
			(*m)[k] = v
		}
		return nil
	}
	idx := strings.IndexByte(val, '=')
	if idx <= 0 {
		return fmt.Errorf("expected KEY=VALUE or JSON object, got %q", val)
	}
	(*m)[val[:idx]] = val[idx+1:]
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
	jsonMode := hasJSONFlag(args)
	code, err := dispatchCLI(ctx, args, client, stdin, stdout, stderr)
	if err != nil && jsonMode && stderr != nil {
		_, _ = io.WriteString(stderr, formatCLIErrorJSON(err))
	}
	if err != nil && code == 0 {
		code = 1
	}
	return code, err
}

func dispatchCLI(ctx context.Context, args []string, client contracts.EngineClient, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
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

	// Unified agent commands (exact snake_case parity with MCP via internal/agentapi).
	if spec, ok := agentapi.Lookup(sub); ok {
		return cliAgentAction(ctx, spec, rest, getClient(defaultSocket()), stdin, stdout, stderr)
	}

	switch sub {
	case "-h", "--help", "help":
		printUsageTo(stdout)
		return 0, nil
	case "profile":
		return cliProfile(ctx, rest, getClient, stdin, stdout, stderr)
	case "auth-unlock":
		return cliAuthUnlock(ctx, rest, getClient, stdin, stdout)
	case "quiesce":
		return cliQuiesce(ctx, rest, getClient, stdout)
	case "operator":
		if !isHelpOnly(rest) && !(len(rest) > 0 && rest[0] == "quiesce") {
			if err := requireOwnerTTY("operator"); err != nil {
				return 1, err
			}
		}
		return cliOperator(ctx, rest, getClient, stdin, stdout, stderr)
	case "rescue_purge", "rescue-purge":
		if !isHelpOnly(rest) {
			if err := requireOwnerTTY(sub); err != nil {
				return 1, err
			}
		}
		return cliRescuePurge(ctx, rest, getClient, stdout)
	case "rescue":
		return cliRescue(ctx, rest, getClient, stdout)
	case "lease-check":
		return cliLeaseCheck(ctx, rest, getClient, stdout)
	case "ipc":
		return cliIPC(ctx, rest, stdin, stdout)
	default:
		if strings.HasPrefix(sub, "operator-") || strings.HasPrefix(sub, "operator_") {
			opSub := strings.TrimPrefix(strings.TrimPrefix(sub, "operator-"), "operator_")
			if !isHelpOnly(rest) && opSub != "quiesce" {
				if err := requireOwnerTTY(sub); err != nil {
					return 1, err
				}
			}
			return cliOperator(ctx, append([]string{opSub}, rest...), getClient, stdin, stdout, stderr)
		}
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unknown subcommand %q", sub))
	}
}

func requireOwnerTTY(cmdName string) error {
	if !hasOwnerTTY() {
		return contracts.NewError(
			contracts.ErrHolderForbidden,
			fmt.Sprintf("command %q requires an interactive owner TTY and is blocked in agent/non-interactive mode", cmdName),
		).WithHint("Run this command directly from an interactive terminal owned by the operator.")
	}
	return nil
}

func isHelpOnly(args []string) bool {
	return len(args) > 0 && isHelpFlag(args[0])
}

func hasJSONFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--json" || a == "-json" || a == "--json=true" || a == "-json=true" {
			return true
		}
	}
	return false
}

// buildAgentFlagSet constructs a FlagSet directly from agentapi.ActionSpec so CLI
// flags and --help stay in 1:1 parity with MCP schemas.
func buildAgentFlagSet(spec agentapi.ActionSpec) (*flag.FlagSet, map[string]bool, map[string]string, map[string]any, *agentWrapperFlags) {
	fsFlags := newFlagSet(spec.Name)
	valueFlags := map[string]bool{}
	flagToParam := map[string]string{}
	holders := map[string]any{}
	wrappers := &agentWrapperFlags{}

	registerAliases := func(p agentapi.ParamSpec, primary string, bind func(name string)) {
		bind(primary)
		flagToParam[primary] = p.Name
		if p.Type != agentapi.ParamBool {
			valueFlags[primary] = true
		}
		for _, alias := range p.CLIAliases {
			if alias == "" || alias == primary {
				continue
			}
			bind(alias)
			flagToParam[alias] = p.Name
			if p.Type != agentapi.ParamBool {
				valueFlags[alias] = true
			}
		}
	}

	for _, p := range spec.Params {
		primary := p.PrimaryCLIFlag()
		switch p.Type {
		case agentapi.ParamString:
			v := new(string)
			holders[p.Name] = v
			registerAliases(p, primary, func(name string) {
				fsFlags.StringVar(v, name, "", p.Description)
			})
		case agentapi.ParamInt:
			if p.Duration {
				v := new(string)
				holders[p.Name] = v
				registerAliases(p, primary, func(name string) {
					fsFlags.StringVar(v, name, "", p.Description)
				})
			} else {
				v := new(int64)
				holders[p.Name] = v
				registerAliases(p, primary, func(name string) {
					fsFlags.Int64Var(v, name, 0, p.Description)
				})
			}
		case agentapi.ParamBool:
			v := new(bool)
			holders[p.Name] = v
			registerAliases(p, primary, func(name string) {
				fsFlags.BoolVar(v, name, false, p.Description)
			})
		case agentapi.ParamStringSlice:
			v := new(stringListFlag)
			holders[p.Name] = v
			registerAliases(p, primary, func(name string) {
				fsFlags.Var(v, name, p.Description+" (repeatable)")
			})
		case agentapi.ParamStringMap:
			v := new(stringMapFlag)
			holders[p.Name] = v
			registerAliases(p, primary, func(name string) {
				fsFlags.Var(v, name, p.Description+" (KEY=VALUE or JSON)")
			})
		case agentapi.ParamEdits:
			v := new(string)
			holders[p.Name] = v
			registerAliases(p, primary, func(name string) {
				fsFlags.StringVar(v, name, "", p.Description+" (JSON array)")
			})
		}
	}

	wrappers.jsonOut = fsFlags.Bool("json", false, "output JSON")
	if spec.SupportsStdinJSON {
		wrappers.stdinJSON = fsFlags.Bool("stdin-json", false, "read JSON request parameters from stdin")
	}
	if spec.SupportsContentB64 {
		wrappers.contentB64 = fsFlags.String("content-b64", "", "base64-encoded UTF-8 file content")
		valueFlags["content-b64"] = true
	}
	if spec.SupportsPatchB64 {
		wrappers.patchB64 = fsFlags.String("patch-b64", "", "base64-encoded JSON patch ({target,replacement} or {edits:[...]})")
		valueFlags["patch-b64"] = true
	}
	if spec.SupportsStdin {
		wrappers.stdinRaw = fsFlags.Bool("stdin", false, "read raw file bytes from stdin")
	}

	return fsFlags, valueFlags, flagToParam, holders, wrappers
}

type agentWrapperFlags struct {
	jsonOut    *bool
	stdinJSON  *bool
	contentB64 *string
	patchB64   *string
	stdinRaw   *bool
}

func agentUsageLine(spec agentapi.ActionSpec) string {
	if spec.SupportsCommandPos {
		return fmt.Sprintf("Usage: devcontainer-orchestrator %s [flags] -- <cmd...>", spec.Name)
	}
	return fmt.Sprintf("Usage: devcontainer-orchestrator %s [flags]", spec.Name)
}

func cliAgentAction(ctx context.Context, spec agentapi.ActionSpec, args []string, client contracts.EngineClient, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	var head, cmdArgs []string
	if spec.SupportsCommandPos {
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
	} else {
		head = args
	}

	fsFlags, valueFlags, flagToParam, holders, wrappers := buildAgentFlagSet(spec)
	usageLine := agentUsageLine(spec)
	if helped, err := parseFlexibleFlags(fsFlags, head, valueFlags, stdout, usageLine); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}

	if spec.SupportsCommandPos && len(cmdArgs) == 0 && fsFlags.NArg() > 0 {
		cmdArgs = fsFlags.Args()
	} else if !spec.SupportsCommandPos && fsFlags.NArg() > 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unexpected positional arguments for %s: %v (use explicit flags such as --slot)", spec.Name, fsFlags.Args()))
	}

	setParams := map[string]bool{}
	setWrapper := map[string]bool{}
	fsFlags.Visit(func(f *flag.Flag) {
		if paramName, ok := flagToParam[f.Name]; ok {
			setParams[paramName] = true
		} else {
			setWrapper[f.Name] = true
		}
	})

	payload := map[string]any{}

	// 1. Optional --stdin-json base payload.
	if wrappers.stdinJSON != nil && *wrappers.stdinJSON {
		if wrappers.stdinRaw != nil && *wrappers.stdinRaw {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "--stdin and --stdin-json are mutually exclusive")
		}
		if err := decodeStdinJSON(stdin, &payload, false); err != nil {
			return 1, err
		}
		if payload == nil {
			payload = map[string]any{}
		}
	}

	// 2. Overlay explicitly passed ActionSpec flags.
	for _, p := range spec.Params {
		if !setParams[p.Name] {
			continue
		}
		switch p.Type {
		case agentapi.ParamString:
			payload[p.Name] = *holders[p.Name].(*string)
		case agentapi.ParamInt:
			if p.Duration {
				secs, err := parseDurationSeconds(*holders[p.Name].(*string))
				if err != nil {
					return 1, err
				}
				payload[p.Name] = secs
			} else {
				payload[p.Name] = *holders[p.Name].(*int64)
			}
		case agentapi.ParamBool:
			payload[p.Name] = *holders[p.Name].(*bool)
		case agentapi.ParamStringSlice:
			list := *holders[p.Name].(*stringListFlag)
			payload[p.Name] = []string(list)
		case agentapi.ParamStringMap:
			m := *holders[p.Name].(*stringMapFlag)
			payload[p.Name] = map[string]string(m)
		case agentapi.ParamEdits:
			rawEdits := strings.TrimSpace(*holders[p.Name].(*string))
			var edits []contracts.SlotFSEdit
			dec := json.NewDecoder(strings.NewReader(rawEdits))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&edits); err != nil {
				return 1, contracts.WrapError(contracts.ErrInvalidArgument, fmt.Sprintf("decode --edits JSON: %v", err), err)
			}
			payload[p.Name] = edits
		}
	}

	// 3. Apply CLI content-transfer wrappers.
	if wrappers.contentB64 != nil && setWrapper["content-b64"] {
		if setParams["content"] || (wrappers.stdinRaw != nil && *wrappers.stdinRaw) {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "--content, --content-b64, and --stdin are mutually exclusive")
		}
		decoded, err := decodeBase64Flexible(*wrappers.contentB64)
		if err != nil {
			return 1, contracts.WrapError(contracts.ErrInvalidArgument, "decode --content-b64", err)
		}
		payload["content"] = string(decoded)
	}

	if wrappers.patchB64 != nil && setWrapper["patch-b64"] {
		decoded, err := decodeBase64Flexible(*wrappers.patchB64)
		if err != nil {
			return 1, contracts.WrapError(contracts.ErrInvalidArgument, "decode --patch-b64", err)
		}
		var patch struct {
			Target      string                 `json:"target,omitempty"`
			Replacement string                 `json:"replacement,omitempty"`
			Edits       []contracts.SlotFSEdit `json:"edits,omitempty"`
		}
		dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(decoded, utf8BOM)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&patch); err != nil {
			return 1, contracts.WrapError(contracts.ErrInvalidArgument, fmt.Sprintf("decode --patch-b64 JSON: %v", err), err)
		}
		if len(patch.Edits) == 0 && patch.Target == "" {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "--patch-b64 must specify {target, replacement} or {edits: [...]}")
		}
		if len(patch.Edits) > 0 {
			payload["edits"] = patch.Edits
		} else {
			payload["target"] = patch.Target
			payload["replacement"] = patch.Replacement
		}
	}

	if wrappers.stdinRaw != nil && *wrappers.stdinRaw {
		if spec.Name == "write" && setParams["content"] {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "--content and --stdin are mutually exclusive")
		}
		if spec.Name == "put" && setParams["data_base64"] {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "--data-b64 and --stdin are mutually exclusive")
		}
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return 1, contracts.WrapError(contracts.ErrInvalidArgument, "read --stdin", err)
		}
		if spec.Name == "put" {
			payload["data_base64"] = base64.StdEncoding.EncodeToString(raw)
		} else {
			payload["content"] = string(raw)
		}
	}

	if spec.SupportsCommandPos && len(cmdArgs) > 0 {
		payload["command"] = cmdArgs
	}

	rawJSON, err := json.Marshal(payload)
	if err != nil {
		return 1, contracts.WrapError(contracts.ErrInternal, "marshal action request", err)
	}

	res, err := agentapi.Execute(ctx, client, spec.Name, rawJSON)
	if err != nil {
		return 1, err
	}

	jsonOut := wrappers.jsonOut != nil && *wrappers.jsonOut
	switch r := res.(type) {
	case contracts.DoctorResponse:
		if jsonOut {
			if err := writeJSON(stdout, r); err != nil {
				return 1, err
			}
		} else {
			for _, c := range r.Checks {
				_, _ = fmt.Fprintf(stdout, "[%s] %s: %s\n", strings.ToUpper(c.Status), c.Name, c.Message)
				if c.Hint != "" {
					_, _ = fmt.Fprintf(stdout, "      hint: %s\n", c.Hint)
				}
			}
		}
		if !r.OK {
			return 1, nil
		}
		return 0, nil

	case contracts.ExecResponse:
		if jsonOut {
			if err := writeJSON(stdout, r); err != nil {
				return 1, err
			}
			return r.ExitCode, nil
		}
		if r.Stdout != "" {
			_, _ = io.WriteString(stdout, r.Stdout)
		}
		if r.Stderr != "" {
			_, _ = io.WriteString(stderr, r.Stderr)
		}
		return r.ExitCode, nil

	default:
		return 0, writeResult(stdout, jsonOut, res)
	}
}

func decodeBase64Flexible(s string) ([]byte, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return []byte{}, nil
	}
	if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(trimmed)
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
	if trimmedProject != "" {
		pKey, found, err := agentapi.ResolveAuthUnlockKey(trimmedProject, "", kind)
		if err != nil {
			return 1, err
		}
		if !found {
			return 1, contracts.NewError(contracts.ErrIdentityMissing, "missing .devcontainer/agent-devcontainer/profile.json").
				WithHint("Run 'devcontainer-orchestrator profile init' to create .devcontainer/agent-devcontainer/profile.json, or pass --key <name>.")
		}
		trimmedKey = pKey
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		return 1, contracts.WrapError(contracts.ErrInvalidArgument, "read secret from stdin", err)
	}
	token := strings.TrimRight(string(raw), "\r\n")
	if strings.TrimSpace(token) == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "secret on stdin cannot be empty")
	}
	c, uReq := getClient(*socket), contracts.AuthUnlockRequest{Key: trimmedKey, Project: trimmedProject, Kind: kind, Token: token}
	var resp contracts.AuthUnlockResponse
	err = c.Call(ctx, contracts.MethodAuthUnlock, uReq, &resp)
	if err != nil {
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

	conn, err := dialCLIIPCWithRetry(ctx, sockPath)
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

func dialCLIIPCWithRetry(ctx context.Context, sockPath string) (net.Conn, error) {
	initial := cliIPCRetryInitialBackoff
	if initial <= 0 {
		initial = 100 * time.Millisecond
	}
	maxBackoff := cliIPCRetryMaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = 500 * time.Millisecond
	}
	if maxBackoff < initial {
		maxBackoff = initial
	}
	maxElapsed := cliIPCRetryMaxElapsed
	if maxElapsed <= 0 {
		maxElapsed = 10 * time.Second
	}

	var dialer net.Dialer
	start := time.Now()
	backoff := initial

	for {
		conn, err := dialer.DialContext(ctx, "unix", sockPath)
		if err == nil {
			return conn, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !isCLIIPCRetryableDialError(err) {
			return nil, err
		}
		remaining := maxElapsed - time.Since(start)
		if remaining <= 0 {
			return nil, err
		}
		delay := backoff
		if delay > remaining {
			delay = remaining
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff *= 2
		if backoff <= 0 || backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func isCLIIPCRetryableDialError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED)
}

func cliQuiesce(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("quiesce")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	offFlag := fsFlags.Bool("off", false, "disable quiesce mode")
	modeFlag := fsFlags.String("mode", "rpc", "quiesce mode (rpc or slots)")
	waitFlag := fsFlags.Bool("wait", false, "wait for in-flight RPCs or active slots to drain")
	timeoutStr := fsFlags.String("timeout", "", "drain wait timeout duration (e.g. 30s)")
	ttlStr := fsFlags.String("ttl", "", "quiesce auto-expiry TTL duration (default 120s)")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{
		"socket": true, "mode": true, "timeout": true, "ttl": true,
	}, stdout, "Usage: devcontainer-orchestrator quiesce [--off] [--mode rpc|slots] [--wait] [--timeout <dur>] [--ttl <dur>] [--json]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	mode := strings.ToLower(strings.TrimSpace(*modeFlag))
	if mode == "" {
		mode = "rpc"
	}
	if mode != "rpc" && mode != "slots" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid --mode %q (must be rpc or slots)", *modeFlag))
	}
	timeoutSec, err := parseDurationSeconds(*timeoutStr)
	if err != nil {
		return 1, err
	}
	if timeoutSec < 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "--timeout must be >= 0")
	}
	ttlSec, err := parseDurationSeconds(*ttlStr)
	if err != nil {
		return 1, err
	}
	if ttlSec < 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "--ttl must be >= 0")
	}
	req := contracts.OperatorQuiesceRequest{
		Enabled:    !*offFlag,
		Mode:       mode,
		Wait:       *waitFlag,
		TimeoutSec: timeoutSec,
		TTLSec:     ttlSec,
	}
	if *offFlag {
		req.Mode = ""
		req.Wait = false
		req.TimeoutSec = 0
		req.TTLSec = 0
	}
	var resp contracts.QuiesceStatusV1
	if err := getClient(*socket).Call(ctx, contracts.MethodOperatorQuiesce, req, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
}

func cliOperator(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(args) > 0 && isHelpFlag(args[0]) {
		_, _ = fmt.Fprintln(stdout, "Usage: devcontainer-orchestrator operator <subcommand> [flags]\n\nSubcommands:\n  pool|status|fs|acquire|resume|park|release|exec|lease-check|logs|pause|quiesce|quota|cache|rescue")
		return 0, nil
	}
	if len(args) == 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "operator subcommand required (pool|status|fs|acquire|resume|park|release|exec|lease-check|logs|pause|quiesce|quota|cache|rescue)")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "quiesce":
		return cliQuiesce(ctx, rest, getClient, stdout)
	case "status":
		return opStatus(ctx, rest, getClient, stdout)
	case "fs":
		return opFS(ctx, rest, getClient, stdin, stdout)
	case "acquire":
		return opAcquire(ctx, rest, getClient, stdout)
	case "resume":
		return opResume(ctx, rest, getClient, stdout)
	case "park":
		return opPark(ctx, rest, getClient, stdout)
	case "release":
		return opRelease(ctx, rest, getClient, stdout)
	case "exec":
		return opExec(ctx, rest, getClient, stdout, stderr)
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

func cliProfile(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(args) > 0 && isHelpFlag(args[0]) {
		_, _ = fmt.Fprintln(stdout, "Usage: devcontainer-orchestrator profile init [flags]\n\nSubcommands:\n  init       Verify GitHub identity and write .devcontainer/agent-devcontainer/profile.json")
		return 0, nil
	}
	if len(args) == 0 || args[0] != "init" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "profile subcommand 'init' is required")
	}
	spec, _ := agentapi.Lookup("profile_init")
	return cliAgentAction(ctx, spec, args[1:], getClient(defaultSocket()), stdin, stdout, stderr)
}

func opStatus(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("operator status")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	project := fsFlags.String("project", "", "project path, label, or key filter")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{"socket": true, "project": true}, stdout, "Usage: devcontainer-orchestrator operator status [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	c := getClient(*socket)
	prof, _, err := agentapi.LoadClientProfile(ctx, c, agentapi.ExecOptions{}, *project, "")
	if err != nil {
		return 1, err
	}
	var resp contracts.PoolStatusV1
	if err := c.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{Project: *project, Profile: prof}, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
}

func opAcquire(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("operator acquire")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	project := fsFlags.String("project", "", "project path, label, or key")
	holder := fsFlags.String("holder", "", "holder identifier")
	session := fsFlags.String("session", "", "optional session identifier")
	rootSession := fsFlags.String("root-session", "", "optional root session identifier")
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
		"socket": true, "project": true, "holder": true, "session": true, "root-session": true,
		"slot": true, "timeout": true, "allow-host": true, "inline-json": true,
		"config-source": true, "remote-hint": true,
	}, stdout, "Usage: devcontainer-orchestrator operator acquire --holder <id> [flags]"); err != nil {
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
	c := getClient(*socket)
	prof, creds, err := agentapi.LoadClientProfile(ctx, c, agentapi.ExecOptions{}, *project, "")
	if err != nil {
		return 1, err
	}
	var resp contracts.AcquireResponse
	if err := c.Call(ctx, contracts.MethodAcquire, contracts.AcquireRequest{
		Project:           *project,
		Holder:            *holder,
		SessionID:         *session,
		RootSessionID:     *rootSession,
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
		Profile:           prof,
		Credentials:       creds,
	}, &resp); err != nil {
		return 1, err
	}
	resp.LeaseToken = ""
	return 0, writeResult(stdout, *jsonOut, resp)
}

func opRelease(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("operator release")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	slotFlag := fsFlags.String("slot", "", "slot identifier")
	holder := fsFlags.String("holder", "", "holder identifier")
	discard := fsFlags.Bool("discard", false, "discard dirty or undelivered changes")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{"socket": true, "slot": true, "holder": true}, stdout, "Usage: devcontainer-orchestrator operator release <slot_id> [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	slotID := strings.TrimSpace(*slotFlag)
	if slotID == "" && fsFlags.NArg() > 0 {
		slotID = fsFlags.Arg(0)
	}
	if slotID == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
	}
	var resp contracts.ReleaseResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodRelease, contracts.ReleaseRequest{
		SlotID:   slotID,
		Holder:   *holder,
		Discard:  *discard,
		Operator: true,
	}, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
}

func opPark(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("operator park")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	slotFlag := fsFlags.String("slot", "", "slot identifier")
	holder := fsFlags.String("holder", "", "holder identifier")
	reason := fsFlags.String("reason", "", "optional park reason")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{"socket": true, "slot": true, "holder": true, "reason": true}, stdout, "Usage: devcontainer-orchestrator operator park <slot_id> [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	slotID := strings.TrimSpace(*slotFlag)
	if slotID == "" && fsFlags.NArg() > 0 {
		slotID = fsFlags.Arg(0)
	}
	if slotID == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
	}
	var resp contracts.ParkResponse
	if err := getClient(*socket).Call(ctx, contracts.MethodPark, contracts.ParkRequest{
		SlotID:   slotID,
		Holder:   *holder,
		Reason:   *reason,
		Operator: true,
	}, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
}

func opResume(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("operator resume")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	slotFlag := fsFlags.String("slot", "", "slot identifier")
	project := fsFlags.String("project", "", "project path, label, or key")
	holder := fsFlags.String("holder", "", "holder identifier")
	session := fsFlags.String("session", "", "optional session identifier")
	rootSession := fsFlags.String("root-session", "", "optional root session identifier")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	var allowHosts stringListFlag
	fsFlags.Var(&allowHosts, "allow-host", "extra allowed domain (repeatable)")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{
		"socket": true, "slot": true, "project": true, "holder": true, "session": true, "root-session": true, "allow-host": true,
	}, stdout, "Usage: devcontainer-orchestrator operator resume <target> [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	target := ""
	if fsFlags.NArg() > 0 {
		target = fsFlags.Arg(0)
	}
	if target == "" && strings.TrimSpace(*slotFlag) == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "target or --slot is required")
	}
	c := getClient(*socket)
	slotTarget := strings.TrimSpace(*slotFlag)
	if slotTarget == "" {
		slotTarget = target
	}
	prof, creds, err := agentapi.LoadClientProfile(ctx, c, agentapi.ExecOptions{}, *project, slotTarget)
	if err != nil {
		return 1, err
	}
	var resp contracts.ResumeResponse
	if err := c.Call(ctx, contracts.MethodResume, contracts.ResumeRequest{
		Target:        target,
		SlotID:        strings.TrimSpace(*slotFlag),
		Project:       *project,
		Holder:        *holder,
		SessionID:     *session,
		RootSessionID: *rootSession,
		AllowHosts:    allowHosts,
		Operator:      true,
		Profile:       prof,
		Credentials:   creds,
	}, &resp); err != nil {
		return 1, err
	}
	resp.LeaseToken = ""
	return 0, writeResult(stdout, *jsonOut, resp)
}

func opExec(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout, stderr io.Writer) (int, error) {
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

	fsFlags := newFlagSet("operator exec")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	slotFlag := fsFlags.String("slot", "", "slot identifier")
	cwd := fsFlags.String("cwd", "", "relative working directory inside /workspaces")
	timeoutStr := fsFlags.String("timeout", "", "command timeout duration")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, head, map[string]bool{
		"socket": true, "slot": true, "cwd": true, "timeout": true,
	}, stdout, "Usage: devcontainer-orchestrator operator exec <slot_id> [flags] -- <cmd...>"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	slotID := strings.TrimSpace(*slotFlag)
	posStart := 0
	if slotID == "" && fsFlags.NArg() > 0 {
		slotID = fsFlags.Arg(0)
		posStart = 1
	}
	if slotID == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
	}
	if len(cmdArgs) == 0 && fsFlags.NArg() > posStart {
		cmdArgs = fsFlags.Args()[posStart:]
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
		Cwd:        *cwd,
		Command:    cmdArgs,
		TimeoutSec: timeoutSec,
		Operator:   true,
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

func opFS(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdin io.Reader, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("operator fs")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	project := fsFlags.String("project", "", "project path, label, or key (required for @main)")
	stdinJSON := fsFlags.Bool("stdin-json", false, "read SlotFSRequest parameters from stdin JSON")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	fsUsage := "Usage: devcontainer-orchestrator operator fs <read|grep|glob|diff|log|compare|write|edit|put|get> <slot_id|@main> [flags]"

	if (len(args) > 0 && isHelpFlag(args[0])) || (len(args) >= 2 && isHelpFlag(args[1])) {
		printFlagUsage(stdout, fsUsage, fsFlags)
		return 0, nil
	}
	if len(args) < 2 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "usage: devcontainer-orchestrator operator fs <op> <slot_id|@main> [--project <path>] --stdin-json")
	}
	op := contracts.FSOperation(args[0])
	slotID := args[1]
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
	if req.SlotID == "" {
		req.SlotID = slotID
	}
	if *project != "" {
		req.Project = *project
	}
	req.Operator = true
	c := getClient(*socket)
	if strings.TrimSpace(req.SlotID) == "@main" {
		var err error
		if req.Profile, req.Credentials, err = agentapi.LoadClientProfile(ctx, c, agentapi.ExecOptions{}, req.Project, ""); err != nil {
			return 1, err
		}
	}

	var resp contracts.SlotFSResponse
	if err := c.Call(ctx, contracts.MethodFS, req, &resp); err != nil {
		return 1, err
	}
	_ = jsonOut
	return 0, writeJSON(stdout, resp)
}

func cliRescue(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	if len(args) > 0 && isHelpFlag(args[0]) {
		_, _ = fmt.Fprintln(stdout, "Usage: devcontainer-orchestrator rescue <list|inspect|annotate|purge> [flags]\n\nSubcommands:\n  list       List rescue archives\n  inspect    Inspect a rescue archive\n  annotate   Attach an annotation to a rescue archive\n  purge      Purge a rescue archive (requires owner TTY)")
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
		if !isHelpOnly(rest) {
			if err := requireOwnerTTY("rescue purge"); err != nil {
				return 1, err
			}
		}
		return cliRescuePurge(ctx, rest, getClient, stdout)

	default:
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unknown rescue subcommand %q", sub))
	}
}

func cliRescuePurge(ctx context.Context, args []string, getClient func(string) contracts.EngineClient, stdout io.Writer) (int, error) {
	fsFlags := newFlagSet("rescue purge")
	socket := fsFlags.String("socket", defaultSocket(), "daemon socket path")
	archiveFlag := fsFlags.String("archive-id", "", "rescue archive ID")
	force := fsFlags.Bool("force", false, "force purge")
	jsonOut := fsFlags.Bool("json", false, "output JSON")
	if helped, err := parseFlexibleFlags(fsFlags, args, map[string]bool{"socket": true, "archive-id": true}, stdout, "Usage: devcontainer-orchestrator rescue purge <archive_id> [flags]"); err != nil {
		return 1, err
	} else if helped {
		return 0, nil
	}
	archiveID := strings.TrimSpace(*archiveFlag)
	if archiveID == "" && fsFlags.NArg() > 0 {
		archiveID = fsFlags.Arg(0)
	}
	if archiveID == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "archive_id is required")
	}
	var resp map[string]any
	if err := getClient(*socket).Call(ctx, contracts.MethodRescuePurge, contracts.RescuePurgeRequest{
		ArchiveID: archiveID,
		Force:     *force,
	}, &resp); err != nil {
		return 1, err
	}
	return 0, writeResult(stdout, *jsonOut, resp)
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

type cliErrorJSON struct {
	Code      contracts.ErrorCode `json:"code"`
	Message   string              `json:"message"`
	Hint      string              `json:"hint"`
	Retryable bool                `json:"retryable"`
}

func formatCLIErrorJSON(err error) string {
	payload := cliErrorJSON{
		Code:    contracts.ErrInternal,
		Message: err.Error(),
	}
	if ee, ok := contracts.AsEngineError(err); ok {
		payload.Code = ee.Code
		payload.Message = ee.Message
		payload.Hint = ee.Hint
		if payload.Hint == "" {
			payload.Hint = contracts.DefaultHint(ee.Code)
		}
		payload.Retryable = ee.Retryable
	}
	b, _ := json.Marshal(payload)
	return string(b) + "\n"
}
