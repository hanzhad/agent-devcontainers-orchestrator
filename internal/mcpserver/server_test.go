package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type fakeEngineClient struct {
	lastMethod string
	lastReq    any
	respFn     func(method string, req any, resp any) error
}

func (f *fakeEngineClient) Call(_ context.Context, method string, req any, resp any) error {
	f.lastMethod = method
	f.lastReq = req
	if f.respFn != nil {
		return f.respFn(method, req, resp)
	}
	return nil
}

func (f *fakeEngineClient) CallStream(_ context.Context, method string, req any, _ io.Writer, _ io.Writer) error {
	f.lastMethod = method
	f.lastReq = req
	return nil
}

func TestServeStdioInitializeAndToolsList(t *testing.T) {
	srv := New(Options{ReadOnly: true, ServerName: "ado", ServerVersion: "1.2.3"}, &fakeEngineClient{})
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSON-RPC responses, got %d: %s", len(lines), out.String())
	}

	var initFound, listFound bool
	for _, line := range lines {
		var resp struct {
			ID     int            `json:"id"`
			Result map[string]any `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			t.Fatalf("unmarshal response %q: %v", line, err)
		}
		if resp.ID == 1 {
			initFound = true
			info, _ := resp.Result["serverInfo"].(map[string]any)
			if info["name"] != "ado" || info["version"] != "1.2.3" {
				t.Fatalf("unexpected serverInfo: %v", info)
			}
		}
		if resp.ID == 2 {
			listFound = true
			tools, _ := resp.Result["tools"].([]any)
			if len(tools) == 0 {
				t.Fatal("expected non-empty read-only tools list")
			}
			for _, raw := range tools {
				tm := raw.(map[string]any)
				if tm["name"] == "acquire" || tm["name"] == "write" {
					t.Fatalf("mutating tool %q exposed in read-only mode", tm["name"])
				}
			}
		}
	}
	if !initFound || !listFound {
		t.Fatalf("missing expected responses: init=%v list=%v", initFound, listFound)
	}
}

func TestServeStdioPassesWorkspaceRootProfile(t *testing.T) {
	wsRoot := t.TempDir()
	profileDir := filepath.Join(wsRoot, "demo-repo", ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatalf("mkdir profile dir: %v", err)
	}
	profileJSON := `{"version":1,"auth":"token","git_user_name":"Test Agent","git_user_email":"test@example.com","secret_source":"ram","secret_key":"test-agent","signing_source":"ram","signing_key":"test-agent"}`
	if err := os.WriteFile(filepath.Join(profileDir, "profile.json"), []byte(profileJSON), 0o600); err != nil {
		t.Fatalf("write profile.json: %v", err)
	}

	var capturedProfile *contracts.ProjectProfile
	client := &fakeEngineClient{
		respFn: func(method string, req any, resp any) error {
			if method == contracts.MethodStatus {
				if sr, ok := req.(contracts.StatusRequest); ok {
					capturedProfile = sr.Profile
				}
				if out, ok := resp.(*contracts.PoolStatusV1); ok {
					out.Slots = nil
				}
			}
			return nil
		},
	}

	srv := New(Options{WorkspaceRoot: wsRoot}, client)
	input := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"status","arguments":{"project":"owner/demo-repo"}}}` + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}
	if client.lastMethod != contracts.MethodStatus {
		t.Fatalf("lastMethod = %q, want %q", client.lastMethod, contracts.MethodStatus)
	}
	if capturedProfile == nil || capturedProfile.SecretKey != "test-agent" {
		t.Fatalf("expected WorkspaceRoot profile secret_key=test-agent, got %+v", capturedProfile)
	}
}
