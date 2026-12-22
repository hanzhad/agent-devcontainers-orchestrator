package clientcfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
)

const (
	CurrentVersion   = 1
	DefaultContainer = "devcontainer-orchestrator"
)

type Config struct {
	Version       int      `json:"version"`
	Transport     string   `json:"transport,omitempty"`
	Container     string   `json:"container,omitempty"`
	SSHTarget     string   `json:"ssh_target,omitempty"`
	SSHOpts       []string `json:"ssh_opts,omitempty"`
	SocketPath    string   `json:"socket_path,omitempty"`
	RemoteSocket  string   `json:"remote_socket,omitempty"`
	WorkspaceRoot string   `json:"workspace_root,omitempty"`
}

type Overrides struct {
	Transport, Container, SSHTarget, SocketPath, RemoteSocket, WorkspaceRoot string
	SSHOpts                                                                  []string
}

func envVal(getenv func(string) string, k string) string {
	if getenv == nil {
		return ""
	}
	return strings.TrimSpace(getenv(k))
}

func DefaultPath(goos string, getenv func(string) string, homeDir string) string {
	if p := envVal(getenv, "ADO_CONFIG"); p != "" {
		return p
	}
	base, parts := homeDir, []string{".config", "ado", "client.json"}
	if strings.EqualFold(goos, "windows") {
		if appData := envVal(getenv, "APPDATA"); appData != "" {
			base, parts = appData, []string{"ado", "client.json"}
		} else {
			parts = []string{"AppData", "Roaming", "ado", "client.json"}
		}
	} else if xdg := envVal(getenv, "XDG_CONFIG_HOME"); xdg != "" {
		base, parts = xdg, []string{"ado", "client.json"}
	}
	return filepath.Join(append([]string{base}, parts...)...)
}

func Load(path string, explicit bool) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !explicit {
			return Config{}, nil
		}
		return Config{}, fmt.Errorf("read client config %q: %w", path, err)
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode client config %q: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return Config{}, fmt.Errorf("decode client config %q: trailing data", path)
	}
	return cfg, nil
}

func Save(path string, cfg Config) error {
	if cfg.Version == 0 {
		cfg.Version = CurrentVersion
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}

func Resolve(fileCfg Config, ov Overrides, getenv func(string) string, cwd string) Config {
	out := fileCfg
	out.SSHOpts = append([]string(nil), fileCfg.SSHOpts...)
	if out.Version == 0 {
		out.Version = CurrentVersion
	}
	pick := func(dst *string, envK, cli, def string) {
		for _, v := range []string{envVal(getenv, envK), strings.TrimSpace(cli)} {
			if v != "" {
				*dst = v
			}
		}
		if strings.TrimSpace(*dst) == "" {
			*dst = def
		}
	}
	pick(&out.Transport, "ADO_TRANSPORT", ov.Transport, string(operator.TransportUnix))
	pick(&out.Container, "ADO_CONTAINER", ov.Container, DefaultContainer)
	pick(&out.SSHTarget, "ADO_SSH_TARGET", ov.SSHTarget, "")
	pick(&out.SocketPath, "ADO_SOCKET", ov.SocketPath, operator.DefaultSocketPath)
	pick(&out.RemoteSocket, "ADO_REMOTE_SOCKET", ov.RemoteSocket, "")
	pick(&out.WorkspaceRoot, "ADO_WORKSPACE_ROOT", ov.WorkspaceRoot, strings.TrimSpace(cwd))
	if len(ov.SSHOpts) > 0 {
		out.SSHOpts = append([]string(nil), ov.SSHOpts...)
	}
	return out
}

func BuildClient(cfg Config) (contracts.EngineClient, error) {
	transport := operator.TransportMode(strings.ToLower(strings.TrimSpace(cfg.Transport)))
	if transport == "" || transport == operator.TransportUnix {
		return operator.NewIPCClient(cfg.SocketPath), nil
	}
	sock, container := strings.TrimSpace(cfg.RemoteSocket), strings.TrimSpace(cfg.Container)
	if sock == "" {
		sock = strings.TrimSpace(cfg.SocketPath)
	}
	if container == "" {
		container = DefaultContainer
	}
	return operator.NewStdioProxyClient(operator.StdioProxyConfig{
		Transport: transport, SocketPath: sock, Container: container,
		SSHTarget: cfg.SSHTarget, SSHOpts: append([]string(nil), cfg.SSHOpts...),
	})
}
