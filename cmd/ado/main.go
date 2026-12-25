package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/agentapi"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/clientcfg"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/mcpserver"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/selfupdate"
)

var (
	version = "dev"
	utf8BOM = []byte{0xef, 0xbb, 0xbf}
)

type boolFuncFlag func(string) error

func (f boolFuncFlag) String() string     { return "false" }
func (f boolFuncFlag) Set(s string) error { return f(s) }
func (f boolFuncFlag) IsBoolFlag() bool   { return true }

func main() {
	if exe, err := os.Executable(); err == nil {
		_ = selfupdate.CleanupStaleBackups(exe)
	}
	code, err := runADO(context.Background(), os.Args[1:], nil, os.Stdin, os.Stdout, os.Stderr)
	if err != nil && !slices.Contains(os.Args[1:], "--json") {
		_, _ = fmt.Fprintf(os.Stderr, "ado: %v\n", err)
	}
	os.Exit(code)
}

func runADO(ctx context.Context, args []string, client contracts.EngineClient, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	code, err := dispatchADO(ctx, args, client, stdin, stdout, stderr)
	if err != nil {
		if (slices.Contains(args, "--json") || slices.Contains(args, "-json")) && stderr != nil {
			b, _ := json.Marshal(map[string]any{"error": err.Error()})
			_, _ = io.WriteString(stderr, string(b)+"\n")
		}
		return max(code, 1), err
	}
	return code, nil
}

func bindClientFlags(fs *flag.FlagSet, cfgFlag *string, ov *clientcfg.Overrides) {
	fs.StringVar(cfgFlag, "config", *cfgFlag, "")
	fs.StringVar(&ov.Transport, "transport", ov.Transport, "")
	fs.StringVar(&ov.Container, "container", ov.Container, "")
	fs.StringVar(&ov.SSHTarget, "ssh-target", ov.SSHTarget, "")
	fs.Func("ssh-opt", "", func(v string) error { ov.SSHOpts = append(ov.SSHOpts, v); return nil })
	fs.StringVar(&ov.SocketPath, "socket", ov.SocketPath, "")
	fs.StringVar(&ov.RemoteSocket, "remote-socket", ov.RemoteSocket, "")
	fs.StringVar(&ov.WorkspaceRoot, "workspace-root", ov.WorkspaceRoot, "")
}

func resolveClientConfig(cfgFlag string, ov clientcfg.Overrides) (string, clientcfg.Config, error) {
	homeDir, _ := os.UserHomeDir()
	cfgPath := strings.TrimSpace(cfgFlag)
	explicit := cfgPath != ""
	if !explicit {
		cfgPath = clientcfg.DefaultPath(runtime.GOOS, os.Getenv, homeDir)
	}
	fileCfg, err := clientcfg.Load(cfgPath, explicit)
	if err != nil {
		return "", clientcfg.Config{}, contracts.WrapError(contracts.ErrInvalidArgument, "load client config", err)
	}
	cwd, _ := os.Getwd()
	return cfgPath, clientcfg.Resolve(fileCfg, ov, os.Getenv, cwd), nil
}

func dispatchADO(ctx context.Context, args []string, client contracts.EngineClient, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("ado", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var cfgFlag string
	var ov clientcfg.Overrides
	bindClientFlags(fs, &cfgFlag, &ov)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(stdout, "Usage: ado [global flags] <config|core|auth-unlock|quiesce|lease-check|version|upgrade|mcp|action> [args]\n")
			return 0, nil
		}
		return 1, contracts.WrapError(contracts.ErrInvalidArgument, "parse global flags", err)
	}
	rest := fs.Args()
	if len(rest) == 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "missing subcommand")
	}
	sub, subArgs := rest[0], rest[1:]
	if sub == "version" {
		return runVersion(subArgs, stdout)
	}
	if sub == "mcp" {
		mfs := flag.NewFlagSet("mcp", flag.ContinueOnError)
		mfs.SetOutput(io.Discard)
		bindClientFlags(mfs, &cfgFlag, &ov)
		ro, rw, hp, allowDedicated := mfs.Bool("ro", false, ""), mfs.Bool("rw", true, ""), mfs.String("holder-prefix", "", ""), mfs.Bool("allow-dedicated", false, "")
		if err := mfs.Parse(subArgs); err != nil {
			return 1, contracts.WrapError(contracts.ErrInvalidArgument, "parse mcp flags", err)
		}
		_, resolved, err := resolveClientConfig(cfgFlag, ov)
		if err != nil {
			return 1, err
		}
		if client == nil {
			if client, err = clientcfg.BuildClient(resolved); err != nil {
				return 1, err
			}
		}
		return 0, mcpserver.New(mcpserver.Options{
			ReadOnly: *ro || !*rw, AllowDedicated: *allowDedicated, HolderPrefix: *hp, WorkspaceRoot: resolved.WorkspaceRoot, ServerName: "ado", ServerVersion: version,
		}, client).ServeStdio(ctx, stdin, stdout)
	}
	cfgPath, resolved, err := resolveClientConfig(cfgFlag, ov)
	if err != nil {
		return 1, err
	}
	if sub == "config" {
		if len(subArgs) == 0 || (subArgs[0] != "path" && subArgs[0] != "show") {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "config requires show or path")
		}
		if subArgs[0] == "path" {
			_, _ = fmt.Fprintln(stdout, cfgPath)
			return 0, nil
		}
		if slices.Contains(subArgs[1:], "--json") || slices.Contains(subArgs[1:], "-json") {
			return 0, writeJSON(stdout, resolved)
		}
		_, _ = fmt.Fprintf(stdout, "config_path=%s\ntransport=%s\ncontainer=%s\nsocket_path=%s\nremote_socket=%s\nssh_target=%s\nworkspace_root=%s\n",
			cfgPath, resolved.Transport, resolved.Container, resolved.SocketPath, resolved.RemoteSocket, resolved.SSHTarget, resolved.WorkspaceRoot)
		return 0, nil
	}
	if sub == "core" {
		return runCore(ctx, subArgs, resolved, stdin, stdout, stderr)
	}
	if sub == "upgrade" {
		return runUpgrade(ctx, subArgs, resolved, stdin, stdout, stderr)
	}
	if client == nil {
		if client, err = clientcfg.BuildClient(resolved); err != nil {
			return 1, err
		}
	}
	switch sub {
	case "auth-unlock":
		return runAuthUnlock(ctx, subArgs, client, resolved.WorkspaceRoot, stdin, stdout)
	case "quiesce":
		return runQuiesce(ctx, subArgs, client, stdout)
	case "lease-check":
		return runLeaseCheck(ctx, subArgs, client, stdout)
	}
	spec, ok := agentapi.Lookup(sub)
	if !ok {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unknown subcommand %q", sub))
	}
	return runAgentAction(ctx, spec, subArgs, client, resolved.WorkspaceRoot, stdin, stdout, stderr)
}

func runAgentAction(ctx context.Context, spec agentapi.ActionSpec, args []string, client contracts.EngineClient, wsRoot string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	head, cmdArgs := args, []string(nil)
	if spec.SupportsCommandPos {
		if idx := slices.Index(args, "--"); idx >= 0 {
			head, cmdArgs = args[:idx], args[idx+1:]
		}
	}
	fs := flag.NewFlagSet(spec.Name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	flagVals := map[string]any{}
	for _, p := range spec.Params {
		param := p
		for _, n := range append([]string{p.PrimaryCLIFlag()}, p.CLIAliases...) {
			if param.Type == agentapi.ParamBool {
				fs.Var(boolFuncFlag(func(s string) error { b, err := strconv.ParseBool(s); flagVals[param.Name] = b; return err }), n, "")
			} else {
				fs.Func(n, "", func(v string) error { return applyParamFlag(flagVals, param, v) })
			}
		}
	}
	jsonOut, stdinRaw, stdinJSON := fs.Bool("json", false, ""), fs.Bool("stdin", false, ""), fs.Bool("stdin-json", false, "")
	fs.Func("content-b64", "", func(v string) error {
		dec, err := decodeB64(v)
		if err == nil && spec.SupportsContentB64 {
			flagVals["content"] = string(dec)
		}
		return err
	})
	fs.Func("patch-b64", "", func(v string) error {
		dec, err := decodeB64(v)
		if err != nil || !spec.SupportsPatchB64 {
			return err
		}
		return json.Unmarshal(bytes.TrimPrefix(dec, utf8BOM), &flagVals)
	})
	if err := fs.Parse(head); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprintf(stdout, "Usage: ado %s [flags]\n", spec.Name)
			return 0, nil
		}
		return 1, contracts.WrapError(contracts.ErrInvalidArgument, "parse action flags", err)
	}
	if spec.SupportsCommandPos && len(cmdArgs) == 0 {
		cmdArgs = fs.Args()
	} else if !spec.SupportsCommandPos && fs.NArg() > 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unexpected positional args: %v", fs.Args()))
	}
	payload := map[string]any{}
	if spec.SupportsStdinJSON && *stdinJSON {
		if raw, err := io.ReadAll(stdin); err != nil || json.Unmarshal(bytes.TrimPrefix(raw, utf8BOM), &payload) != nil {
			return 1, contracts.NewError(contracts.ErrInvalidArgument, "invalid --stdin-json input")
		}
	}
	for k, v := range flagVals {
		payload[k] = v
	}
	if spec.SupportsStdin && *stdinRaw {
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
		return 1, contracts.WrapError(contracts.ErrInternal, "marshal payload", err)
	}
	res, err := agentapi.ExecuteWithOptions(ctx, client, spec.Name, rawJSON, agentapi.ExecOptions{WorkspaceRoot: wsRoot})
	if err != nil {
		return 1, err
	}
	if r, ok := res.(contracts.ExecResponse); ok {
		if *jsonOut {
			return r.ExitCode, writeJSON(stdout, r)
		}
		_, _ = io.WriteString(stdout, r.Stdout)
		_, _ = io.WriteString(stderr, r.Stderr)
		return r.ExitCode, nil
	}
	if r, ok := res.(contracts.DoctorResponse); ok {
		if err := writeJSON(stdout, r); err != nil || !r.OK {
			return 1, err
		}
		return 0, nil
	}
	return 0, writeJSON(stdout, res)
}

func applyParamFlag(dst map[string]any, p agentapi.ParamSpec, v string) error {
	switch p.Type {
	case agentapi.ParamString:
		dst[p.Name] = v
	case agentapi.ParamInt:
		if p.Duration {
			if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil {
				dst[p.Name] = int64(d / time.Second)
				return nil
			}
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		dst[p.Name] = n
		return err
	case agentapi.ParamStringSlice:
		cur, _ := dst[p.Name].([]string)
		dst[p.Name] = append(cur, v)
	case agentapi.ParamStringMap:
		m, _ := dst[p.Name].(map[string]string)
		if m == nil {
			m = map[string]string{}
		}
		dst[p.Name] = m
		if s := strings.TrimSpace(v); strings.HasPrefix(s, "{") {
			return json.Unmarshal([]byte(s), &m)
		}
		k, val, ok := strings.Cut(v, "=")
		if !ok || k == "" {
			return fmt.Errorf("expected KEY=VALUE or JSON, got %q", v)
		}
		m[k] = val
	case agentapi.ParamEdits:
		var edits []contracts.SlotFSEdit
		dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(v)))
		dec.DisallowUnknownFields()
		err := dec.Decode(&edits)
		dst[p.Name] = edits
		return err
	}
	return nil
}

func writeJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err == nil {
		_, err = w.Write(append(b, '\n'))
	}
	return err
}

func decodeB64(s string) ([]byte, error) {
	if s = strings.TrimSpace(s); s == "" {
		return []byte{}, nil
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}
