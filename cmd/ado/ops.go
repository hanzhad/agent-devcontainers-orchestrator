package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/agentapi"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/clientcfg"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/corectl"
)

func runCore(ctx context.Context, args []string, cfg clientcfg.Config, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if len(args) == 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "core requires action: up|down|restart|update|logs")
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		_, _ = io.WriteString(stdout, "Usage: ado core <up|down|restart|update|logs> [--compose-file <path>] [--core-dir <dir>] [--tail <n>] [--follow]\n")
		return 0, nil
	}
	action := corectl.Action(strings.ToLower(strings.TrimSpace(args[0])))
	fs := flag.NewFlagSet("core", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	composeFile := fs.String("compose-file", strings.TrimSpace(os.Getenv("ADO_COMPOSE_FILE")), "")
	fs.StringVar(composeFile, "f", strings.TrimSpace(os.Getenv("ADO_COMPOSE_FILE")), "")
	coreDir := fs.String("core-dir", strings.TrimSpace(os.Getenv("ADO_CORE_DIR")), "")
	tail := fs.Int("tail", 200, "")
	follow := fs.Bool("follow", false, "")
	if err := fs.Parse(reorderFlags(args[1:], map[string]bool{"compose-file": true, "f": true, "core-dir": true, "tail": true})); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(stdout, "Usage: ado core <up|down|restart|update|logs> [--compose-file <path>] [--core-dir <dir>] [--tail <n>] [--follow]\n")
			return 0, nil
		}
		return 1, contracts.WrapError(contracts.ErrInvalidArgument, "parse core flags", err)
	}
	if fs.NArg() > 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unexpected core arguments: %v", fs.Args()))
	}
	req := corectl.Request{
		Action:      action,
		ComposeFile: *composeFile,
		CoreDir:     *coreDir,
		Tail:        *tail,
		Follow:      *follow,
	}
	if err := corectl.Run(ctx, cfg, req, corectl.ExecRunner(stdin, stdout, stderr)); err != nil {
		return 1, err
	}
	return 0, nil
}

func runAuthUnlock(ctx context.Context, args []string, client contracts.EngineClient, wsRoot string, stdin io.Reader, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("auth-unlock", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	key := fs.String("key", "", "")
	project := fs.String("project", "", "")
	kindFlag := fs.String("kind", string(contracts.SecretKindForge), "")
	jsonOut := fs.Bool("json", false, "")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"key": true, "project": true, "kind": true})); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(stdout, "Usage: ado auth-unlock (--key <name> | --project <ref>) [--kind forge|signing] [--json]\n")
			return 0, nil
		}
		return 1, contracts.WrapError(contracts.ErrInvalidArgument, "parse auth-unlock flags", err)
	}
	if fs.NArg() > 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unexpected auth-unlock arguments: %v", fs.Args()))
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
		pKey, found, err := agentapi.ResolveAuthUnlockKey(trimmedProject, wsRoot, kind)
		if err != nil {
			return 1, err
		}
		if !found {
			return 1, contracts.NewError(contracts.ErrIdentityMissing, "missing .devcontainer/agent-devcontainer/profile.json").
				WithHint("Run 'ado profile_init' to create .devcontainer/agent-devcontainer/profile.json, or pass --key <name>.")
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
	var resp contracts.AuthUnlockResponse
	req := contracts.AuthUnlockRequest{Key: trimmedKey, Project: trimmedProject, Kind: kind, Token: token}
	if err := client.Call(ctx, contracts.MethodAuthUnlock, req, &resp); err != nil {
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

func runQuiesce(ctx context.Context, args []string, client contracts.EngineClient, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("quiesce", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	offFlag := fs.Bool("off", false, "")
	modeFlag := fs.String("mode", "rpc", "")
	waitFlag := fs.Bool("wait", false, "")
	timeoutStr := fs.String("timeout", "", "")
	ttlStr := fs.String("ttl", "", "")
	jsonOut := fs.Bool("json", false, "")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"mode": true, "timeout": true, "ttl": true})); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(stdout, "Usage: ado quiesce [--off] [--mode rpc|slots] [--wait] [--timeout <dur>] [--ttl <dur>] [--json]\n")
			return 0, nil
		}
		return 1, contracts.WrapError(contracts.ErrInvalidArgument, "parse quiesce flags", err)
	}
	if fs.NArg() > 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unexpected quiesce arguments: %v", fs.Args()))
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
	if err := client.Call(ctx, contracts.MethodOperatorQuiesce, req, &resp); err != nil {
		return 1, err
	}
	if *jsonOut {
		return 0, writeJSON(stdout, resp)
	}
	_, _ = fmt.Fprintf(stdout, "quiesced=%v mode=%s in_flight_rpcs=%d active_slots=%d\n", resp.Quiesced, resp.Mode, resp.InFlightRPCs, resp.ActiveSlots)
	return 0, nil
}

func runLeaseCheck(ctx context.Context, args []string, client contracts.EngineClient, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("lease-check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	slotFlag := fs.String("slot", "", "")
	project := fs.String("project", "", "")
	session := fs.String("session", "", "")
	tokenSHA := fs.String("token-sha256", "", "")
	jsonOut := fs.Bool("json", false, "")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"slot": true, "project": true, "session": true, "token-sha256": true})); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(stdout, "Usage: ado lease-check <slot_id> [--project <ref>] [--session <id>] [--token-sha256 <hex>] [--json]\n")
			return 0, nil
		}
		return 1, contracts.WrapError(contracts.ErrInvalidArgument, "parse lease-check flags", err)
	}
	slotID := strings.TrimSpace(*slotFlag)
	if slotID == "" && fs.NArg() > 0 {
		slotID = strings.TrimSpace(fs.Arg(0))
	}
	if slotID == "" {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
	}
	var resp contracts.LeaseCheckResponse
	req := contracts.LeaseCheckRequest{
		SlotID:      slotID,
		Project:     strings.TrimSpace(*project),
		SessionID:   strings.TrimSpace(*session),
		TokenSHA256: strings.TrimSpace(*tokenSHA),
	}
	if err := client.Call(ctx, contracts.MethodLeaseCheck, req, &resp); err != nil {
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

func reorderFlags(args []string, valueFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") && valueFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}

func parseDurationSeconds(raw string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	if d, err := time.ParseDuration(trimmed); err == nil {
		return int64(d / time.Second), nil
	}
	n, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return 0, contracts.WrapError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid duration %q", raw), err)
	}
	return n, nil
}
