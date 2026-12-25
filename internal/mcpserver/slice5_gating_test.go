package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func TestServerOptions_AllowDedicatedForwarding(t *testing.T) {
	acquireInput := `{"jsonrpc":"2.0","id":31,"method":"tools/call","params":{"name":"acquire","arguments":{"holder":"agent-1","slot_class":"dedicated","inline_json":"{\"image\":\"alpine\"}"}}}` + "\n"

	t.Run("default AllowDedicated false denies dedicated acquire", func(t *testing.T) {
		client := &fakeEngineClient{}
		srv := New(Options{}, client)
		var out bytes.Buffer
		if err := srv.ServeStdio(context.Background(), strings.NewReader(acquireInput), &out); err != nil {
			t.Fatalf("ServeStdio failed: %v", err)
		}
		if client.lastMethod != "" {
			t.Fatalf("expected daemon not to be called, got %q", client.lastMethod)
		}
		if !strings.Contains(out.String(), `"isError":true`) || !strings.Contains(out.String(), string(contracts.ErrHolderForbidden)) {
			t.Fatalf("expected ERR_HOLDER_FORBIDDEN, got %s", out.String())
		}
	})

	t.Run("AllowDedicated true forwards option and allows dedicated acquire", func(t *testing.T) {
		client := &fakeEngineClient{
			respFn: func(method string, _ any, resp any) error {
				if method == contracts.MethodAcquire {
					if out, ok := resp.(*contracts.AcquireResponse); ok {
						out.SlotID = "slot-ded-mcp"
						out.State = contracts.SlotStateActive
						out.SlotClass = contracts.SlotClassDedicated
					}
				}
				return nil
			},
		}
		srv := New(Options{AllowDedicated: true}, client)
		var out bytes.Buffer
		if err := srv.ServeStdio(context.Background(), strings.NewReader(acquireInput), &out); err != nil {
			t.Fatalf("ServeStdio failed: %v", err)
		}
		if client.lastMethod != contracts.MethodAcquire {
			t.Fatalf("lastMethod = %q, want %q", client.lastMethod, contracts.MethodAcquire)
		}
		if strings.Contains(out.String(), `"isError":true`) || !strings.Contains(out.String(), "slot-ded-mcp") {
			t.Fatalf("expected success with slot-ded-mcp, got %s", out.String())
		}
	})

	t.Run("ReadOnly true with AllowDedicated true still denies dedicated acquire", func(t *testing.T) {
		client := &fakeEngineClient{}
		srv := New(Options{ReadOnly: true, AllowDedicated: true}, client)
		var out bytes.Buffer
		if err := srv.ServeStdio(context.Background(), strings.NewReader(acquireInput), &out); err != nil {
			t.Fatalf("ServeStdio failed: %v", err)
		}
		if client.lastMethod != "" {
			t.Fatalf("expected daemon not to be called under ReadOnly+AllowDedicated, got %q", client.lastMethod)
		}
		if !strings.Contains(out.String(), `"isError":true`) || !strings.Contains(out.String(), string(contracts.ErrHolderForbidden)) {
			t.Fatalf("expected ERR_HOLDER_FORBIDDEN under ReadOnly+AllowDedicated, got %s", out.String())
		}
	})
}

func TestMCPInstructions_DocumentDedicatedAndRenewWithoutSkillNames(t *testing.T) {
	srv := New(Options{}, &fakeEngineClient{})
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n"
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}
	var resp struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &resp); err != nil {
		t.Fatalf("unmarshal initialize response: %v", err)
	}
	instr := resp.Result.Instructions
	if !strings.Contains(instr, `slot_class="dedicated"`) {
		t.Fatalf("instructions missing slot_class=\"dedicated\": %s", instr)
	}
	if !strings.Contains(instr, "renew") {
		t.Fatalf("instructions missing renew: %s", instr)
	}
	lower := strings.ToLower(instr)
	for _, banned := range []string{"_handoff", "rc-harness", "teamwork", "agy"} {
		if strings.Contains(lower, banned) {
			t.Fatalf("instructions must not contain skill name %q: %s", banned, instr)
		}
	}
}
