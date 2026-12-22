package corectl

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/clientcfg"
)

func TestBuildCommandsLocalTransports(t *testing.T) {
	composeFile := "/opt/ado/docker-compose.yml"
	for _, transport := range []string{"docker", "unix", ""} {
		t.Run("transport_"+transport, func(t *testing.T) {
			cfg := clientcfg.Config{Transport: transport}

			t.Run("up", func(t *testing.T) {
				specs, err := BuildCommands(cfg, Request{Action: ActionUp, ComposeFile: composeFile})
				if err != nil {
					t.Fatalf("BuildCommands(up) error: %v", err)
				}
				if len(specs) != 1 {
					t.Fatalf("len(specs) = %d, want 1", len(specs))
				}
				if specs[0].Bin != "docker" {
					t.Fatalf("Bin = %q, want docker", specs[0].Bin)
				}
				for _, want := range []string{"compose", "-f", composeFile, "up", "-d"} {
					if !slices.Contains(specs[0].Args, want) {
						t.Fatalf("Args = %v, missing %q", specs[0].Args, want)
					}
				}
			})

			t.Run("down", func(t *testing.T) {
				specs, err := BuildCommands(cfg, Request{Action: ActionDown, ComposeFile: composeFile})
				if err != nil {
					t.Fatalf("BuildCommands(down) error: %v", err)
				}
				if len(specs) != 1 || specs[0].Bin != "docker" {
					t.Fatalf("unexpected specs: %+v", specs)
				}
				for _, want := range []string{"compose", "-f", composeFile, "down"} {
					if !slices.Contains(specs[0].Args, want) {
						t.Fatalf("Args = %v, missing %q", specs[0].Args, want)
					}
				}
			})

			t.Run("restart", func(t *testing.T) {
				specs, err := BuildCommands(cfg, Request{Action: ActionRestart, ComposeFile: composeFile})
				if err != nil {
					t.Fatalf("BuildCommands(restart) error: %v", err)
				}
				if len(specs) != 1 || specs[0].Bin != "docker" {
					t.Fatalf("unexpected specs: %+v", specs)
				}
				for _, want := range []string{"compose", "-f", composeFile, "restart"} {
					if !slices.Contains(specs[0].Args, want) {
						t.Fatalf("Args = %v, missing %q", specs[0].Args, want)
					}
				}
			})

			t.Run("update", func(t *testing.T) {
				specs, err := BuildCommands(cfg, Request{Action: ActionUpdate, ComposeFile: composeFile})
				if err != nil {
					t.Fatalf("BuildCommands(update) error: %v", err)
				}
				if len(specs) != 2 {
					t.Fatalf("len(specs) = %d, want 2 (pull then up -d): %+v", len(specs), specs)
				}
				if specs[0].Bin != "docker" || !slices.Contains(specs[0].Args, "pull") {
					t.Fatalf("first update spec = %+v, want docker compose pull", specs[0])
				}
				if specs[1].Bin != "docker" || !slices.Contains(specs[1].Args, "up") || !slices.Contains(specs[1].Args, "-d") {
					t.Fatalf("second update spec = %+v, want docker compose up -d", specs[1])
				}
			})

			t.Run("logs_with_tail_and_follow", func(t *testing.T) {
				specs, err := BuildCommands(cfg, Request{
					Action:      ActionLogs,
					ComposeFile: composeFile,
					Tail:        100,
					Follow:      true,
				})
				if err != nil {
					t.Fatalf("BuildCommands(logs) error: %v", err)
				}
				if len(specs) != 1 || specs[0].Bin != "docker" {
					t.Fatalf("unexpected specs: %+v", specs)
				}
				args := specs[0].Args
				if !slices.Contains(args, "logs") {
					t.Fatalf("Args = %v, missing logs", args)
				}
				joined := strings.Join(args, " ")
				if !strings.Contains(joined, "--tail 100") && !strings.Contains(joined, "--tail=100") {
					t.Fatalf("Args = %v, missing tail 100", args)
				}
				logsIdx := slices.Index(args, "logs")
				tailArgs := args[logsIdx+1:]
				if !slices.Contains(tailArgs, "-f") && !slices.Contains(tailArgs, "--follow") {
					t.Fatalf("logs args = %v, missing follow flag", tailArgs)
				}
			})

			t.Run("logs_without_follow", func(t *testing.T) {
				specs, err := BuildCommands(cfg, Request{
					Action:      ActionLogs,
					ComposeFile: composeFile,
					Tail:        50,
					Follow:      false,
				})
				if err != nil {
					t.Fatalf("BuildCommands(logs no follow) error: %v", err)
				}
				if len(specs) != 1 {
					t.Fatalf("len(specs) = %d, want 1", len(specs))
				}
				logsIdx := slices.Index(specs[0].Args, "logs")
				if logsIdx < 0 {
					t.Fatalf("Args = %v, missing logs", specs[0].Args)
				}
				tailArgs := specs[0].Args[logsIdx+1:]
				if slices.Contains(tailArgs, "-f") || slices.Contains(tailArgs, "--follow") {
					t.Fatalf("logs args = %v, unexpected follow flag", tailArgs)
				}
			})
		})
	}
}

func TestBuildCommandsWSLTransport(t *testing.T) {
	cfg := clientcfg.Config{Transport: "wsl"}
	specs, err := BuildCommands(cfg, Request{
		Action:      ActionUp,
		ComposeFile: "/srv/ado/docker-compose.yml",
	})
	if err != nil {
		t.Fatalf("BuildCommands(wsl up) error: %v", err)
	}
	if len(specs) != 1 {
		t.Fatalf("len(specs) = %d, want 1", len(specs))
	}
	if specs[0].Bin != "wsl.exe" {
		t.Fatalf("Bin = %q, want wsl.exe", specs[0].Bin)
	}
	if len(specs[0].Args) < 4 || specs[0].Args[0] != "-e" || specs[0].Args[1] != "docker" || specs[0].Args[2] != "compose" {
		t.Fatalf("unexpected wsl args: %v", specs[0].Args)
	}
	if !slices.Contains(specs[0].Args, "up") || !slices.Contains(specs[0].Args, "-d") {
		t.Fatalf("wsl args = %v, missing up -d", specs[0].Args)
	}
}

func TestBuildCommandsSSHTransport(t *testing.T) {
	cfg := clientcfg.Config{
		Transport: "ssh",
		SSHTarget: "ops@example.com",
		SSHOpts:   []string{"-p", "2222"},
	}
	specs, err := BuildCommands(cfg, Request{
		Action:      ActionRestart,
		ComposeFile: "/srv/ado/docker-compose.yml",
	})
	if err != nil {
		t.Fatalf("BuildCommands(ssh restart) error: %v", err)
	}
	if len(specs) != 1 {
		t.Fatalf("len(specs) = %d, want 1", len(specs))
	}
	if specs[0].Bin != "ssh" {
		t.Fatalf("Bin = %q, want ssh", specs[0].Bin)
	}
	args := specs[0].Args
	if !slices.Contains(args, "-p") || !slices.Contains(args, "2222") || !slices.Contains(args, "ops@example.com") {
		t.Fatalf("ssh args = %v, missing ssh options or target", args)
	}
	remoteCmd := args[len(args)-1]
	if !strings.Contains(remoteCmd, "docker") || !strings.Contains(remoteCmd, "compose") || !strings.Contains(remoteCmd, "restart") {
		t.Fatalf("remote ssh command = %q, want docker compose restart", remoteCmd)
	}
}

func TestBuildCommandsValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  clientcfg.Config
		req  Request
	}{
		{
			name: "empty ssh target",
			cfg:  clientcfg.Config{Transport: "ssh", SSHTarget: ""},
			req:  Request{Action: ActionUp, ComposeFile: "/srv/ado/docker-compose.yml"},
		},
		{
			name: "newline in compose file",
			cfg:  clientcfg.Config{Transport: "docker"},
			req:  Request{Action: ActionUp, ComposeFile: "/srv/ado/docker-compose.yml\nrm -rf /"},
		},
		{
			name: "nul in compose file",
			cfg:  clientcfg.Config{Transport: "docker"},
			req:  Request{Action: ActionUp, ComposeFile: "/srv/ado/docker-compose.yml\x00bad"},
		},
		{
			name: "control char in core dir",
			cfg:  clientcfg.Config{Transport: "docker"},
			req:  Request{Action: ActionUp, CoreDir: "/srv/ado\r\nevil"},
		},
		{
			name: "invalid action",
			cfg:  clientcfg.Config{Transport: "docker"},
			req:  Request{Action: Action("destroy"), ComposeFile: "/srv/ado/docker-compose.yml"},
		},
		{
			name: "empty action",
			cfg:  clientcfg.Config{Transport: "docker"},
			req:  Request{Action: "", ComposeFile: "/srv/ado/docker-compose.yml"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := BuildCommands(tc.cfg, tc.req); err == nil {
				t.Fatalf("BuildCommands(%s) succeeded, want error", tc.name)
			}
		})
	}
}

func TestRunExecutesCommandsInOrderAndStopsOnError(t *testing.T) {
	cfg := clientcfg.Config{Transport: "docker"}
	req := Request{Action: ActionUpdate, ComposeFile: "/opt/ado/docker-compose.yml"}

	t.Run("runs all update commands in sequence", func(t *testing.T) {
		var ran []CommandSpec
		err := Run(context.Background(), cfg, req, func(_ context.Context, spec CommandSpec) error {
			ran = append(ran, spec)
			return nil
		})
		if err != nil {
			t.Fatalf("Run(update) error: %v", err)
		}
		if len(ran) != 2 {
			t.Fatalf("len(ran) = %d, want 2", len(ran))
		}
		if !slices.Contains(ran[0].Args, "pull") {
			t.Fatalf("first executed command = %+v, want pull", ran[0])
		}
		if !slices.Contains(ran[1].Args, "up") {
			t.Fatalf("second executed command = %+v, want up", ran[1])
		}
	})

	t.Run("stops on first runner error", func(t *testing.T) {
		wantErr := errors.New("pull failed")
		calls := 0
		err := Run(context.Background(), cfg, req, func(_ context.Context, _ CommandSpec) error {
			calls++
			return wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("Run error = %v, want %v", err, wantErr)
		}
		if calls != 1 {
			t.Fatalf("runner calls = %d, want 1", calls)
		}
	})

	t.Run("does not invoke runner on validation failure", func(t *testing.T) {
		called := false
		err := Run(context.Background(), clientcfg.Config{Transport: "ssh"}, req, func(_ context.Context, _ CommandSpec) error {
			called = true
			return nil
		})
		if err == nil {
			t.Fatal("Run with empty ssh target succeeded, want error")
		}
		if called {
			t.Fatal("runner was invoked despite validation error")
		}
	})
}

func TestBuildCommandsRelativeCoreDirNoDuplication(t *testing.T) {
	cfg := clientcfg.Config{Transport: "docker"}

	t.Run("empty compose file with relative core dir", func(t *testing.T) {
		specs, err := BuildCommands(cfg, Request{Action: ActionUp, CoreDir: "deploy"})
		if err != nil {
			t.Fatalf("BuildCommands error: %v", err)
		}
		if len(specs) != 1 {
			t.Fatalf("len(specs) = %d, want 1", len(specs))
		}
		fIdx := slices.Index(specs[0].Args, "-f")
		if fIdx < 0 || fIdx+1 >= len(specs[0].Args) {
			t.Fatalf("Args = %v, missing -f compose file", specs[0].Args)
		}
		effective := filepath.ToSlash(filepath.Join(specs[0].Dir, specs[0].Args[fIdx+1]))
		if effective != "deploy/docker-compose.yml" {
			t.Fatalf("effective compose path = %q (Dir=%q, -f=%q), want %q", effective, specs[0].Dir, specs[0].Args[fIdx+1], "deploy/docker-compose.yml")
		}
	})

	t.Run("relative compose file with relative core dir", func(t *testing.T) {
		specs, err := BuildCommands(cfg, Request{Action: ActionUp, CoreDir: "deploy", ComposeFile: "deploy/docker-compose.yml"})
		if err != nil {
			t.Fatalf("BuildCommands error: %v", err)
		}
		if len(specs) != 1 {
			t.Fatalf("len(specs) = %d, want 1", len(specs))
		}
		fIdx := slices.Index(specs[0].Args, "-f")
		if fIdx < 0 || fIdx+1 >= len(specs[0].Args) {
			t.Fatalf("Args = %v, missing -f compose file", specs[0].Args)
		}
		effective := filepath.ToSlash(filepath.Join(specs[0].Dir, specs[0].Args[fIdx+1]))
		if effective != "deploy/docker-compose.yml" {
			t.Fatalf("effective compose path = %q (Dir=%q, -f=%q), want %q", effective, specs[0].Dir, specs[0].Args[fIdx+1], "deploy/docker-compose.yml")
		}
	})
}
