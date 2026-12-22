package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/clientcfg"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/corectl"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/selfupdate"
)

var coreUpdateRunner = func(ctx context.Context, cfg clientcfg.Config, req corectl.Request, stdin io.Reader, stdout, stderr io.Writer) error {
	return corectl.Run(ctx, cfg, req, corectl.ExecRunner(stdin, stdout, stderr))
}

func runVersion(args []string, stdout io.Writer) (int, error) {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(stdout, "Usage: ado version [--json]\n")
			return 0, nil
		}
		return 1, contracts.WrapError(contracts.ErrInvalidArgument, "parse version flags", err)
	}
	if fs.NArg() > 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unexpected version arguments: %v", fs.Args()))
	}
	if *jsonOut {
		return 0, writeJSON(stdout, map[string]string{"version": version})
	}
	_, _ = fmt.Fprintln(stdout, version)
	return 0, nil
}

func runUpgrade(ctx context.Context, args []string, cfg clientcfg.Config, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	targetVer := fs.String("version", "", "")
	repo := fs.String("repo", selfupdate.DefaultRepo, "")
	downloadBaseURL := fs.String("download-base-url", "", "")
	targetPath := fs.String("target", "", "")
	withCore := fs.Bool("core", false, "")
	composeFile := fs.String("compose-file", strings.TrimSpace(os.Getenv("ADO_COMPOSE_FILE")), "")
	fs.StringVar(composeFile, "f", strings.TrimSpace(os.Getenv("ADO_COMPOSE_FILE")), "")
	coreDir := fs.String("core-dir", strings.TrimSpace(os.Getenv("ADO_CORE_DIR")), "")
	jsonOut := fs.Bool("json", false, "")
	valueFlags := map[string]bool{
		"version":           true,
		"repo":              true,
		"download-base-url": true,
		"target":            true,
		"compose-file":      true,
		"f":                 true,
		"core-dir":          true,
	}
	if err := fs.Parse(reorderFlags(args, valueFlags)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, _ = io.WriteString(stdout, "Usage: ado upgrade [--version <tag>] [--repo <owner/repo>] [--download-base-url <url>] [--target <path>] [--core] [--compose-file <path>] [--core-dir <dir>] [--json]\n")
			return 0, nil
		}
		return 1, contracts.WrapError(contracts.ErrInvalidArgument, "parse upgrade flags", err)
	}
	if fs.NArg() > 0 {
		return 1, contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unexpected upgrade arguments: %v", fs.Args()))
	}

	res, err := selfupdate.Run(ctx, selfupdate.Options{
		Version:         *targetVer,
		Repo:            *repo,
		DownloadBaseURL: *downloadBaseURL,
		TargetPath:      *targetPath,
	})
	if err != nil {
		return 1, err
	}

	if *withCore {
		coreOut := stdout
		if *jsonOut {
			coreOut = stderr
		}
		req := corectl.Request{
			Action:      corectl.ActionUpdate,
			ComposeFile: *composeFile,
			CoreDir:     *coreDir,
		}
		if err := coreUpdateRunner(ctx, cfg, req, stdin, coreOut, stderr); err != nil {
			return 1, err
		}
	}

	if *jsonOut {
		return 0, writeJSON(stdout, res)
	}
	_, _ = fmt.Fprintf(stdout, "Upgraded ado to %s (%s) at %s (sha256=%s)\n", res.Version, res.Asset, res.TargetPath, res.SHA256)
	if res.ReplacedInUse {
		_, _ = io.WriteString(stdout, "Note: previous binary is in use and will be removed on the next ado invocation.\n")
	}
	return 0, nil
}
