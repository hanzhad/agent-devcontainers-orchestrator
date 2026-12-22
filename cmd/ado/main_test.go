package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/clientcfg"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type fakeClient struct {
	lastMethod string
	lastReq    any
	respFn     func(method string, req any, resp any) error
}

func (f *fakeClient) Call(_ context.Context, method string, req any, resp any) error {
	f.lastMethod = method
	f.lastReq = req
	if f.respFn != nil {
		return f.respFn(method, req, resp)
	}
	return nil
}

func (f *fakeClient) CallStream(_ context.Context, method string, req any, _ io.Writer, _ io.Writer) error {
	f.lastMethod = method
	f.lastReq = req
	return nil
}

func TestADOConfigShowUsesConfigFileAndFlags(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "client.json")
	if err := clientcfg.Save(cfgPath, clientcfg.Config{
		Version:       1,
		Transport:     "wsl",
		Container:     "orch-wsl",
		WorkspaceRoot: "/mnt/c/work",
	}); err != nil {
		t.Fatalf("Save client.json: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code, err := runADO(context.Background(), []string{
		"--config", cfgPath,
		"--container", "orch-override",
		"config", "show", "--json",
	}, nil, strings.NewReader(""), &stdout, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("runADO config show failed: code=%d err=%v stderr=%s", code, err, stderr.String())
	}

	var got clientcfg.Config
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal config show output %q: %v", stdout.String(), err)
	}
	if got.Transport != "wsl" || got.Container != "orch-override" || got.WorkspaceRoot != "/mnt/c/work" {
		t.Fatalf("unexpected resolved config: %+v", got)
	}
}

func TestADOAgentActionLoadsWorkspaceRootProfile(t *testing.T) {
	wsRoot := t.TempDir()
	profileDir := filepath.Join(wsRoot, "sample-repo", ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	profileJSON := `{"version":1,"auth":"token","git_user_name":"CLI Agent","git_user_email":"cli@example.com","secret_source":"ram","secret_key":"cli-agent","signing_source":"ram","signing_key":"cli-agent"}`
	if err := os.WriteFile(filepath.Join(profileDir, "profile.json"), []byte(profileJSON), 0o600); err != nil {
		t.Fatalf("write profile.json: %v", err)
	}

	var gotProfile *contracts.ProjectProfile
	fc := &fakeClient{
		respFn: func(method string, req any, resp any) error {
			if method == contracts.MethodStatus {
				if sr, ok := req.(contracts.StatusRequest); ok {
					gotProfile = sr.Profile
				}
				if out, ok := resp.(*contracts.PoolStatusV1); ok {
					out.Slots = nil
				}
			}
			return nil
		},
	}

	var stdout, stderr bytes.Buffer
	code, err := runADO(context.Background(), []string{
		"--workspace-root", wsRoot,
		"status", "--project", "owner/sample-repo", "--json",
	}, fc, strings.NewReader(""), &stdout, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("runADO status failed: code=%d err=%v stderr=%s", code, err, stderr.String())
	}
	if fc.lastMethod != contracts.MethodStatus {
		t.Fatalf("lastMethod = %q, want %q", fc.lastMethod, contracts.MethodStatus)
	}
	if gotProfile == nil || gotProfile.SecretKey != "cli-agent" {
		t.Fatalf("expected profile secret_key=cli-agent, got %+v", gotProfile)
	}
}

func TestADOMCPSubcommandServesJSONRPC(t *testing.T) {
	fc := &fakeClient{}
	input := `{"jsonrpc":"2.0","id":7,"method":"ping","params":{}}` + "\n"
	var stdout, stderr bytes.Buffer
	code, err := runADO(context.Background(), []string{"mcp", "--ro"}, fc, strings.NewReader(input), &stdout, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("runADO mcp failed: code=%d err=%v stderr=%s", code, err, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"id":7`) {
		t.Fatalf("expected JSON-RPC ping response with id 7, got %q", stdout.String())
	}
}

func TestADOMCPSubcommandAcceptsTransportAndWorkspaceFlagsAfterMCP(t *testing.T) {
	wsRoot := t.TempDir()
	profileDir := filepath.Join(wsRoot, "sample-repo", ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	profileJSON := `{"version":1,"auth":"token","git_user_name":"MCP Agent","git_user_email":"mcp@example.com","secret_source":"ram","secret_key":"mcp-agent","signing_source":"ram","signing_key":"mcp-agent"}`
	if err := os.WriteFile(filepath.Join(profileDir, "profile.json"), []byte(profileJSON), 0o600); err != nil {
		t.Fatalf("write profile.json: %v", err)
	}

	cases := []struct {
		name string
		args []string
	}{
		{
			name: "workspace_root_and_ro",
			args: []string{"mcp", "--workspace-root", wsRoot, "--ro"},
		},
		{
			name: "socket_transport_and_workspace_root",
			args: []string{
				"mcp",
				"--socket", filepath.Join(wsRoot, "custom.sock"),
				"--transport", "unix",
				"--workspace-root", wsRoot,
			},
		},
	}

	input := `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"status","arguments":{"project":"owner/sample-repo"}}}` + "\n"

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotProfile *contracts.ProjectProfile
			fc := &fakeClient{
				respFn: func(method string, req any, resp any) error {
					if method == contracts.MethodStatus {
						if sr, ok := req.(contracts.StatusRequest); ok {
							gotProfile = sr.Profile
						}
						if out, ok := resp.(*contracts.PoolStatusV1); ok {
							out.Slots = nil
						}
					}
					return nil
				},
			}

			var stdout, stderr bytes.Buffer
			code, err := runADO(context.Background(), tc.args, fc, strings.NewReader(input), &stdout, &stderr)
			if err != nil || code != 0 {
				t.Fatalf("runADO %v failed: code=%d err=%v stderr=%s", tc.args, code, err, stderr.String())
			}
			if fc.lastMethod != contracts.MethodStatus {
				t.Fatalf("lastMethod = %q, want %q", fc.lastMethod, contracts.MethodStatus)
			}
			if gotProfile == nil || gotProfile.SecretKey != "mcp-agent" || gotProfile.GitUserEmail != "mcp@example.com" {
				t.Fatalf("expected profile from overridden workspace root, got %+v", gotProfile)
			}
			if !strings.Contains(stdout.String(), `"id":11`) || strings.Contains(stdout.String(), `"isError":true`) {
				t.Fatalf("unexpected JSON-RPC status response: %q", stdout.String())
			}
		})
	}
}
