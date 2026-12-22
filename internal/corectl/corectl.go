package corectl

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/clientcfg"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
)

// Action selects a lifecycle operation for the orchestrator core stack.
type Action string

const (
	ActionUp      Action = "up"
	ActionDown    Action = "down"
	ActionRestart Action = "restart"
	ActionUpdate  Action = "update"
	ActionLogs    Action = "logs"
)

// Request defines a docker compose operation targeting the orchestrator stack.
type Request struct {
	Action      Action
	ComposeFile string
	CoreDir     string
	Tail        int
	Follow      bool
}

// CommandSpec describes one external command to execute.
type CommandSpec struct {
	Bin  string
	Args []string
	Dir  string
}

// Runner executes a single CommandSpec.
type Runner func(ctx context.Context, spec CommandSpec) error

// ExecRunner returns a Runner that executes specs with os/exec.
func ExecRunner(stdin io.Reader, stdout, stderr io.Writer) Runner {
	return func(ctx context.Context, spec CommandSpec) error {
		cmd := exec.CommandContext(ctx, spec.Bin, spec.Args...)
		if spec.Dir != "" {
			cmd.Dir = spec.Dir
		}
		cmd.Stdin = stdin
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		return cmd.Run()
	}
}

// BuildCommands validates cfg and req and returns the ordered command list.
func BuildCommands(cfg clientcfg.Config, req Request) ([]CommandSpec, error) {
	if err := validateAction(req.Action); err != nil {
		return nil, err
	}
	if hasControlChar(req.ComposeFile) {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "compose file path contains control characters")
	}
	if hasControlChar(req.CoreDir) {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "core directory path contains control characters")
	}
	if req.Tail < 0 {
		return nil, contracts.NewError(contracts.ErrInvalidArgument, "tail must be >= 0")
	}

	transport := strings.ToLower(strings.TrimSpace(cfg.Transport))
	switch transport {
	case "", string(operator.TransportUnix), string(operator.TransportDocker), string(operator.TransportWSL):
	case string(operator.TransportSSH):
		if err := validateSSHTarget(cfg.SSHTarget); err != nil {
			return nil, err
		}
		for _, opt := range cfg.SSHOpts {
			if hasControlChar(opt) {
				return nil, contracts.NewError(contracts.ErrInvalidArgument, "ssh option contains control characters")
			}
		}
	default:
		return nil, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unsupported transport %q", cfg.Transport))
	}

	composeFile := strings.TrimSpace(req.ComposeFile)
	coreDir := strings.TrimSpace(req.CoreDir)
	base := []string{"compose"}
	if composeFile != "" {
		base = append(base, "-f", composeFile)
	} else if coreDir != "" {
		base = append(base, "-f", strings.TrimRight(coreDir, "/\\")+"/docker-compose.yml")
	}

	var rawCmds [][]string
	switch req.Action {
	case ActionUp:
		rawCmds = [][]string{append(slices.Clone(base), "up", "-d")}
	case ActionDown:
		rawCmds = [][]string{append(slices.Clone(base), "down")}
	case ActionRestart:
		rawCmds = [][]string{append(slices.Clone(base), "restart")}
	case ActionUpdate:
		rawCmds = [][]string{
			append(slices.Clone(base), "pull"),
			append(slices.Clone(base), "up", "-d"),
		}
	case ActionLogs:
		args := append(slices.Clone(base), "logs")
		if req.Tail > 0 {
			args = append(args, "--tail", strconv.Itoa(req.Tail))
		}
		if req.Follow {
			args = append(args, "-f")
		}
		rawCmds = [][]string{args}
	}

	specs := make([]CommandSpec, 0, len(rawCmds))
	for _, composeArgs := range rawCmds {
		specs = append(specs, wrapCommand(transport, cfg, coreDir, composeArgs))
	}
	return specs, nil
}

// Run builds and executes all commands in order, stopping on the first error.
func Run(ctx context.Context, cfg clientcfg.Config, req Request, runner Runner) error {
	if ctx == nil {
		ctx = context.Background()
	}
	specs, err := BuildCommands(cfg, req)
	if err != nil {
		return err
	}
	if runner == nil {
		runner = ExecRunner(nil, io.Discard, io.Discard)
	}
	for _, spec := range specs {
		if err := runner(ctx, spec); err != nil {
			return err
		}
	}
	return nil
}

func wrapCommand(transport string, cfg clientcfg.Config, coreDir string, composeArgs []string) CommandSpec {
	switch transport {
	case string(operator.TransportWSL):
		args := make([]string, 0, 2+len(composeArgs))
		args = append(args, "-e", "docker")
		args = append(args, composeArgs...)
		return CommandSpec{Bin: "wsl.exe", Args: args}
	case string(operator.TransportSSH):
		quoted := make([]string, 0, 1+len(composeArgs))
		quoted = append(quoted, operator.ShellQuote("docker"))
		for _, a := range composeArgs {
			quoted = append(quoted, operator.ShellQuote(a))
		}
		args := make([]string, 0, 3+len(cfg.SSHOpts))
		args = append(args, "-T")
		args = append(args, cfg.SSHOpts...)
		args = append(args, cfg.SSHTarget, strings.Join(quoted, " "))
		return CommandSpec{Bin: "ssh", Args: args}
	default:
		return CommandSpec{Bin: "docker", Args: composeArgs, Dir: coreDir}
	}
}

func validateAction(action Action) error {
	switch action {
	case ActionUp, ActionDown, ActionRestart, ActionUpdate, ActionLogs:
		return nil
	default:
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid core action %q (expected up, down, restart, update, or logs)", action))
	}
}

func validateSSHTarget(target string) error {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "ssh target is required for ssh transport")
	}
	if trimmed != target {
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("ssh target %q must not have leading or trailing whitespace", target))
	}
	if strings.HasPrefix(target, "-") {
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid ssh target %q: must not start with '-'", target))
	}
	for i := 0; i < len(target); i++ {
		if target[i] <= 0x20 || target[i] == 0x7f {
			return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid ssh target %q: whitespace and control characters are not allowed", target))
		}
	}
	return nil
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
