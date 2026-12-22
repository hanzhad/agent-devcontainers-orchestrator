package clientcfg

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
)

func TestDefaultPath(t *testing.T) {
	t.Run("explicit ADO_CONFIG wins", func(t *testing.T) {
		got := DefaultPath("linux", func(k string) string {
			if k == "ADO_CONFIG" {
				return "/custom/ado.json"
			}
			return ""
		}, "/home/alice")
		if got != "/custom/ado.json" {
			t.Fatalf("got %q, want %q", got, "/custom/ado.json")
		}
	})

	t.Run("windows uses APPDATA", func(t *testing.T) {
		got := DefaultPath("windows", func(k string) string {
			if k == "APPDATA" {
				return `C:\Users\alice\AppData\Roaming`
			}
			return ""
		}, `C:\Users\alice`)
		want := filepath.Join(`C:\Users\alice\AppData\Roaming`, "ado", "client.json")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("unix uses XDG_CONFIG_HOME when set", func(t *testing.T) {
		got := DefaultPath("linux", func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return "/xdg"
			}
			return ""
		}, "/home/alice")
		want := filepath.Join("/xdg", "ado", "client.json")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("unix falls back to home .config", func(t *testing.T) {
		got := DefaultPath("darwin", func(string) string { return "" }, "/Users/alice")
		want := filepath.Join("/Users/alice", ".config", "ado", "client.json")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestLoadAndSaveRoundTrip(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "nested", "client.json")

	// Missing default path returns zero config without error.
	cfg, err := Load(path, false)
	if err != nil {
		t.Fatalf("Load missing non-explicit failed: %v", err)
	}
	if cfg.Transport != "" {
		t.Fatalf("expected empty transport, got %q", cfg.Transport)
	}

	// Missing explicit path returns error.
	if _, err := Load(path, true); err == nil {
		t.Fatal("expected error for missing explicit config path")
	}

	want := Config{
		Version:       CurrentVersion,
		Transport:     "wsl",
		Container:     "orch-custom",
		WorkspaceRoot: "/work/repos",
		RemoteSocket:  "/run/custom.sock",
	}
	if err := Save(path, want); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	got, err := Load(path, true)
	if err != nil {
		t.Fatalf("Load saved config failed: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round-trip mismatch:\n got: %+v\nwant: %+v", got, want)
	}

	// Unknown fields are rejected.
	badPath := filepath.Join(tmp, "bad.json")
	if err := os.WriteFile(badPath, []byte(`{"version":1,"unknown_key":true}`), 0o600); err != nil {
		t.Fatalf("write bad.json: %v", err)
	}
	if _, err := Load(badPath, true); err == nil {
		t.Fatal("expected error for unknown JSON field")
	}
}

func TestResolvePrecedence(t *testing.T) {
	fileCfg := Config{
		Version:       1,
		Transport:     "docker",
		Container:     "from-file",
		SSHTarget:     "file@host",
		SSHOpts:       []string{"-p", "2200"},
		SocketPath:    "/file.sock",
		RemoteSocket:  "/file-remote.sock",
		WorkspaceRoot: "/file/ws",
	}
	env := map[string]string{
		"ADO_TRANSPORT":      "ssh",
		"ADO_CONTAINER":      "from-env",
		"ADO_SSH_TARGET":     "env@host",
		"ADO_SOCKET":         "/env.sock",
		"ADO_REMOTE_SOCKET":  "/env-remote.sock",
		"ADO_WORKSPACE_ROOT": "/env/ws",
	}
	getenv := func(k string) string { return env[k] }

	// Env overrides fileCfg.
	resolvedEnv := Resolve(fileCfg, Overrides{}, getenv, "/cwd")
	if resolvedEnv.Transport != "ssh" || resolvedEnv.Container != "from-env" || resolvedEnv.SSHTarget != "env@host" {
		t.Fatalf("env did not override file config: %+v", resolvedEnv)
	}
	if resolvedEnv.WorkspaceRoot != "/env/ws" || resolvedEnv.RemoteSocket != "/env-remote.sock" {
		t.Fatalf("env workspace/remote socket mismatch: %+v", resolvedEnv)
	}
	if !reflect.DeepEqual(resolvedEnv.SSHOpts, []string{"-p", "2200"}) {
		t.Fatalf("expected file SSHOpts preserved, got %v", resolvedEnv.SSHOpts)
	}

	// CLI overrides env and fileCfg.
	overrides := Overrides{
		Transport:     "wsl",
		Container:     "from-cli",
		WorkspaceRoot: "/cli/ws",
		SSHOpts:       []string{"-i", "/id"},
	}
	resolvedCLI := Resolve(fileCfg, overrides, getenv, "/cwd")
	if resolvedCLI.Transport != "wsl" || resolvedCLI.Container != "from-cli" || resolvedCLI.WorkspaceRoot != "/cli/ws" {
		t.Fatalf("CLI overrides did not win: %+v", resolvedCLI)
	}
	if !reflect.DeepEqual(resolvedCLI.SSHOpts, []string{"-i", "/id"}) {
		t.Fatalf("CLI SSHOpts did not win: %v", resolvedCLI.SSHOpts)
	}

	// Defaults when file, env, and CLI are empty.
	resolvedDefault := Resolve(Config{}, Overrides{}, func(string) string { return "" }, "/cwd")
	if resolvedDefault.Transport != string(operator.TransportUnix) {
		t.Fatalf("default transport = %q, want unix", resolvedDefault.Transport)
	}
	if resolvedDefault.Container != "devcontainer-orchestrator" {
		t.Fatalf("default container = %q", resolvedDefault.Container)
	}
	if resolvedDefault.SocketPath != operator.DefaultSocketPath {
		t.Fatalf("default socket = %q, want %q", resolvedDefault.SocketPath, operator.DefaultSocketPath)
	}
	if resolvedDefault.WorkspaceRoot != "/cwd" {
		t.Fatalf("default workspace root = %q, want /cwd", resolvedDefault.WorkspaceRoot)
	}
}

func TestBuildClient(t *testing.T) {
	c, err := BuildClient(Config{Transport: "unix", SocketPath: "/tmp/test.sock"})
	if err != nil {
		t.Fatalf("BuildClient unix failed: %v", err)
	}
	if _, ok := c.(*operator.IPCClient); !ok {
		t.Fatalf("expected *operator.IPCClient for unix transport, got %T", c)
	}

	c, err = BuildClient(Config{Transport: "wsl", Container: "devcontainer-orchestrator"})
	if err != nil {
		t.Fatalf("BuildClient wsl failed: %v", err)
	}
	proxy, ok := c.(*operator.StdioProxyClient)
	if !ok {
		t.Fatalf("expected *operator.StdioProxyClient for wsl transport, got %T", c)
	}
	bin, args, err := proxy.BuildArgs()
	if err != nil {
		t.Fatalf("BuildArgs failed: %v", err)
	}
	if bin != "wsl.exe" || len(args) < 4 || args[0] != "-e" || args[1] != "docker" {
		t.Fatalf("unexpected wsl bridge command: %s %v", bin, args)
	}

	if _, err := BuildClient(Config{Transport: "ssh", Container: "devcontainer-orchestrator"}); err == nil {
		t.Fatal("expected error for ssh transport without ssh_target")
	}
}
