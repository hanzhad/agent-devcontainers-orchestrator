package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func TestADOMCP_AllowDedicatedFlag(t *testing.T) {
	acquireCall := `{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"acquire","arguments":{"holder":"host-user","slot_class":"dedicated","ttl_sec":3600,"inline_json":"{\"image\":\"alpine\"}"}}}` + "\n"

	t.Run("default false rejects dedicated with ERR_HOLDER_FORBIDDEN", func(t *testing.T) {
		fc := &fakeClient{}
		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{"mcp"}, fc, strings.NewReader(acquireCall), &stdout, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("runADO mcp failed: code=%d err=%v stderr=%s", code, err, stderr.String())
		}
		if fc.lastMethod != "" {
			t.Fatalf("expected daemon not to be called when --allow-dedicated is false, got %q", fc.lastMethod)
		}
		if !strings.Contains(stdout.String(), `"isError":true`) || !strings.Contains(stdout.String(), string(contracts.ErrHolderForbidden)) {
			t.Fatalf("expected ERR_HOLDER_FORBIDDEN error response, got %s", stdout.String())
		}
	})

	t.Run("allow-dedicated true permits dedicated acquire", func(t *testing.T) {
		var gotReq contracts.AcquireRequest
		fc := &fakeClient{
			respFn: func(method string, req any, resp any) error {
				if method == contracts.MethodAcquire {
					gotReq = req.(contracts.AcquireRequest)
					if out, ok := resp.(*contracts.AcquireResponse); ok {
						out.SlotID = "slot-ded-1"
						out.State = contracts.SlotStateActive
						out.SlotClass = contracts.SlotClassDedicated
					}
				}
				return nil
			},
		}
		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{"mcp", "--allow-dedicated"}, fc, strings.NewReader(acquireCall), &stdout, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("runADO mcp --allow-dedicated failed: code=%d err=%v stderr=%s", code, err, stderr.String())
		}
		if fc.lastMethod != contracts.MethodAcquire {
			t.Fatalf("lastMethod = %q, want %q", fc.lastMethod, contracts.MethodAcquire)
		}
		if gotReq.SlotClass != contracts.SlotClassDedicated {
			t.Fatalf("gotReq.SlotClass = %q, want %q", gotReq.SlotClass, contracts.SlotClassDedicated)
		}
		if gotReq.TTLSec == nil || *gotReq.TTLSec != 3600 {
			t.Fatalf("gotReq.TTLSec = %v, want 3600", gotReq.TTLSec)
		}
		if strings.Contains(stdout.String(), `"isError":true`) || !strings.Contains(stdout.String(), "slot-ded-1") {
			t.Fatalf("unexpected MCP response: %s", stdout.String())
		}
	})

	t.Run("ro with allow-dedicated still denies acquire", func(t *testing.T) {
		fc := &fakeClient{}
		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{"mcp", "--ro", "--allow-dedicated"}, fc, strings.NewReader(acquireCall), &stdout, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("runADO mcp --ro --allow-dedicated failed: code=%d err=%v stderr=%s", code, err, stderr.String())
		}
		if fc.lastMethod != "" {
			t.Fatalf("expected daemon not to be called under --ro --allow-dedicated, got %q", fc.lastMethod)
		}
		if !strings.Contains(stdout.String(), `"isError":true`) || !strings.Contains(stdout.String(), string(contracts.ErrHolderForbidden)) {
			t.Fatalf("expected ERR_HOLDER_FORBIDDEN under --ro --allow-dedicated, got %s", stdout.String())
		}
	})
}

func TestADOActionCLI_NoAllowDedicatedFlagAndDedicatedDenied(t *testing.T) {
	t.Run("ado acquire rejects --allow-dedicated flag", func(t *testing.T) {
		fc := &fakeClient{}
		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{
			"acquire", "--allow-dedicated", "--holder", "cli-user", "--slot-class", "dedicated", "--inline-json", `{"image":"alpine"}`,
		}, fc, strings.NewReader(""), &stdout, &stderr)
		if code == 0 || !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for unknown --allow-dedicated on ado acquire, got code=%d err=%v", code, err)
		}
		if fc.lastMethod != "" {
			t.Fatalf("expected daemon not to be called, got %q", fc.lastMethod)
		}
	})

	t.Run("ado acquire --slot-class dedicated is denied with ERR_HOLDER_FORBIDDEN", func(t *testing.T) {
		fc := &fakeClient{}
		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{
			"acquire", "--holder", "cli-user", "--slot-class", "dedicated", "--inline-json", `{"image":"alpine"}`,
		}, fc, strings.NewReader(""), &stdout, &stderr)
		if code == 0 || !contracts.IsCode(err, contracts.ErrHolderForbidden) {
			t.Fatalf("expected ErrHolderForbidden on ado acquire --slot-class dedicated, got code=%d err=%v", code, err)
		}
		if fc.lastMethod != "" {
			t.Fatalf("expected daemon not to be called, got %q", fc.lastMethod)
		}
	})

	t.Run("ado renew parses duration ttl flag and calls MethodRenew", func(t *testing.T) {
		var gotReq contracts.RenewRequest
		fc := &fakeClient{
			respFn: func(method string, req any, resp any) error {
				if method == contracts.MethodRenew {
					gotReq = req.(contracts.RenewRequest)
					if out, ok := resp.(*contracts.RenewResponse); ok {
						out.SlotID = gotReq.SlotID
						out.State = contracts.SlotStateActive
						out.SlotClass = contracts.SlotClassDedicated
					}
				}
				return nil
			},
		}
		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{
			"renew", "--slot", "slot-ded-9", "--holder", "cli-user", "--ttl", "2h",
		}, fc, strings.NewReader(""), &stdout, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("runADO renew failed: code=%d err=%v stderr=%s", code, err, stderr.String())
		}
		if fc.lastMethod != contracts.MethodRenew {
			t.Fatalf("lastMethod = %q, want %q", fc.lastMethod, contracts.MethodRenew)
		}
		if gotReq.SlotID != "slot-ded-9" || gotReq.Holder != "cli-user" || gotReq.TTLSec == nil || *gotReq.TTLSec != 7200 {
			t.Fatalf("unexpected RenewRequest: %+v", gotReq)
		}
		var out contracts.RenewResponse
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal renew stdout %q: %v", stdout.String(), err)
		}
		if out.SlotID != "slot-ded-9" {
			t.Fatalf("unexpected RenewResponse: %+v", out)
		}
	})
}
