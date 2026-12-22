package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func TestADOAuthUnlockWithKeyReadsStdin(t *testing.T) {
	var gotReq contracts.AuthUnlockRequest
	fc := &fakeClient{
		respFn: func(method string, req any, resp any) error {
			if method == contracts.MethodAuthUnlock {
				r, ok := req.(contracts.AuthUnlockRequest)
				if !ok {
					t.Fatalf("unexpected request type %T", req)
				}
				gotReq = r
				if out, ok := resp.(*contracts.AuthUnlockResponse); ok {
					out.Key = r.Key
					out.Kind = r.Kind
				}
			}
			return nil
		},
	}

	var stdout, stderr bytes.Buffer
	code, err := runADO(context.Background(), []string{
		"auth-unlock", "--key", "forge-ram-key", "--json",
	}, fc, strings.NewReader("ghp_example_token_123\n"), &stdout, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("runADO auth-unlock failed: code=%d err=%v stderr=%s", code, err, stderr.String())
	}
	if fc.lastMethod != contracts.MethodAuthUnlock {
		t.Fatalf("lastMethod = %q, want %q", fc.lastMethod, contracts.MethodAuthUnlock)
	}
	if gotReq.Key != "forge-ram-key" || gotReq.Kind != contracts.SecretKindForge || gotReq.Token != "ghp_example_token_123" {
		t.Fatalf("unexpected AuthUnlockRequest: %+v", gotReq)
	}

	var gotResp contracts.AuthUnlockResponse
	if err := json.Unmarshal(stdout.Bytes(), &gotResp); err != nil {
		t.Fatalf("unmarshal stdout %q: %v", stdout.String(), err)
	}
	if gotResp.Key != "forge-ram-key" || gotResp.Kind != contracts.SecretKindForge {
		t.Fatalf("unexpected AuthUnlockResponse: %+v", gotResp)
	}
}

func TestADOAuthUnlockWithProjectResolvesWorkspaceRootProfile(t *testing.T) {
	wsRoot := t.TempDir()
	profileDir := filepath.Join(wsRoot, "demo-repo", ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(profileDir, 0o755); err != nil {
		t.Fatalf("mkdir profile dir: %v", err)
	}
	profileJSON := `{"version":1,"auth":"token","secret_source":"ram","secret_key":"proj-ram-key","signing_source":"ram","signing_key":"proj-sign-key","git_user_name":"ADO Agent","git_user_email":"ado@example.com"}`
	if err := os.WriteFile(filepath.Join(profileDir, "profile.json"), []byte(profileJSON), 0o600); err != nil {
		t.Fatalf("write profile.json: %v", err)
	}

	var gotReq contracts.AuthUnlockRequest
	fc := &fakeClient{
		respFn: func(method string, req any, resp any) error {
			if method == contracts.MethodAuthUnlock {
				r, ok := req.(contracts.AuthUnlockRequest)
				if !ok {
					t.Fatalf("unexpected request type %T", req)
				}
				gotReq = r
				if out, ok := resp.(*contracts.AuthUnlockResponse); ok {
					out.Key = r.Key
					out.Kind = r.Kind
				}
			}
			return nil
		},
	}

	var stdout, stderr bytes.Buffer
	code, err := runADO(context.Background(), []string{
		"--workspace-root", wsRoot,
		"auth-unlock", "--project", "owner/demo-repo", "--json",
	}, fc, strings.NewReader("ghp_project_secret\n"), &stdout, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("runADO auth-unlock --project failed: code=%d err=%v stderr=%s", code, err, stderr.String())
	}
	if fc.lastMethod != contracts.MethodAuthUnlock {
		t.Fatalf("lastMethod = %q, want %q", fc.lastMethod, contracts.MethodAuthUnlock)
	}
	if gotReq.Key != "proj-ram-key" || gotReq.Token != "ghp_project_secret" {
		t.Fatalf("unexpected AuthUnlockRequest: %+v", gotReq)
	}
}

func TestADOAuthUnlockRejectsEmptyStdin(t *testing.T) {
	fc := &fakeClient{}
	var stdout, stderr bytes.Buffer
	code, err := runADO(context.Background(), []string{
		"auth-unlock", "--key", "forge-ram-key",
	}, fc, strings.NewReader("   \n"), &stdout, &stderr)
	if err == nil || code == 0 {
		t.Fatalf("expected error for empty stdin, got code=%d err=%v", code, err)
	}
	if strings.Contains(err.Error(), "unknown subcommand") {
		t.Fatalf("expected auth-unlock to be recognized and reject empty stdin, got %v", err)
	}
	if fc.lastMethod != "" {
		t.Fatalf("expected no RPC call on empty stdin, got method %q", fc.lastMethod)
	}
}

func TestADOQuiesceFlags(t *testing.T) {
	t.Run("enable with mode wait timeout and ttl", func(t *testing.T) {
		var gotReq contracts.OperatorQuiesceRequest
		fc := &fakeClient{
			respFn: func(method string, req any, resp any) error {
				if method == contracts.MethodOperatorQuiesce {
					r, ok := req.(contracts.OperatorQuiesceRequest)
					if !ok {
						t.Fatalf("unexpected request type %T", req)
					}
					gotReq = r
					if out, ok := resp.(*contracts.QuiesceStatusV1); ok {
						out.Quiesced = r.Enabled
						out.Mode = r.Mode
					}
				}
				return nil
			},
		}

		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{
			"quiesce", "--mode", "slots", "--wait", "--timeout", "45s", "--ttl", "180s", "--json",
		}, fc, strings.NewReader(""), &stdout, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("runADO quiesce failed: code=%d err=%v stderr=%s", code, err, stderr.String())
		}
		if fc.lastMethod != contracts.MethodOperatorQuiesce {
			t.Fatalf("lastMethod = %q, want %q", fc.lastMethod, contracts.MethodOperatorQuiesce)
		}
		if !gotReq.Enabled || gotReq.Mode != "slots" || !gotReq.Wait || gotReq.TimeoutSec != 45 || gotReq.TTLSec != 180 {
			t.Fatalf("unexpected OperatorQuiesceRequest: %+v", gotReq)
		}
	})

	t.Run("disable with --off", func(t *testing.T) {
		var gotReq contracts.OperatorQuiesceRequest
		fc := &fakeClient{
			respFn: func(method string, req any, resp any) error {
				if method == contracts.MethodOperatorQuiesce {
					r, ok := req.(contracts.OperatorQuiesceRequest)
					if !ok {
						t.Fatalf("unexpected request type %T", req)
					}
					gotReq = r
					if out, ok := resp.(*contracts.QuiesceStatusV1); ok {
						out.Quiesced = false
					}
				}
				return nil
			},
		}

		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{
			"quiesce", "--off", "--json",
		}, fc, strings.NewReader(""), &stdout, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("runADO quiesce --off failed: code=%d err=%v stderr=%s", code, err, stderr.String())
		}
		if fc.lastMethod != contracts.MethodOperatorQuiesce {
			t.Fatalf("lastMethod = %q, want %q", fc.lastMethod, contracts.MethodOperatorQuiesce)
		}
		if gotReq.Enabled {
			t.Fatalf("expected Enabled=false on --off, got %+v", gotReq)
		}
	})
}

func TestADOLeaseCheckExitCodes(t *testing.T) {
	t.Run("returns exit 0 when valid", func(t *testing.T) {
		var gotReq contracts.LeaseCheckRequest
		fc := &fakeClient{
			respFn: func(method string, req any, resp any) error {
				if method == contracts.MethodLeaseCheck {
					r, ok := req.(contracts.LeaseCheckRequest)
					if !ok {
						t.Fatalf("unexpected request type %T", req)
					}
					gotReq = r
					if out, ok := resp.(*contracts.LeaseCheckResponse); ok {
						out.Valid = true
						out.SlotID = r.SlotID
						out.State = contracts.SlotStateActive
						out.Holder = "agent-1"
					}
				}
				return nil
			},
		}

		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{
			"lease-check", "slot-abc123", "--session", "sess-1", "--json",
		}, fc, strings.NewReader(""), &stdout, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("runADO lease-check valid failed: code=%d err=%v stderr=%s", code, err, stderr.String())
		}
		if fc.lastMethod != contracts.MethodLeaseCheck {
			t.Fatalf("lastMethod = %q, want %q", fc.lastMethod, contracts.MethodLeaseCheck)
		}
		if gotReq.SlotID != "slot-abc123" || gotReq.SessionID != "sess-1" {
			t.Fatalf("unexpected LeaseCheckRequest: %+v", gotReq)
		}
	})

	t.Run("returns exit 1 when invalid", func(t *testing.T) {
		fc := &fakeClient{
			respFn: func(method string, req any, resp any) error {
				if method == contracts.MethodLeaseCheck {
					if out, ok := resp.(*contracts.LeaseCheckResponse); ok {
						out.Valid = false
						out.SlotID = "slot-expired"
						out.Reason = "lease expired"
					}
				}
				return nil
			},
		}

		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{
			"lease-check", "slot-expired", "--json",
		}, fc, strings.NewReader(""), &stdout, &stderr)
		if err != nil {
			t.Fatalf("expected nil err for invalid lease status, got %v", err)
		}
		if code != 1 {
			t.Fatalf("code = %d, want 1 when Valid == false", code)
		}
		var gotResp contracts.LeaseCheckResponse
		if err := json.Unmarshal(stdout.Bytes(), &gotResp); err != nil {
			t.Fatalf("unmarshal stdout %q: %v", stdout.String(), err)
		}
		if gotResp.Valid || gotResp.SlotID != "slot-expired" {
			t.Fatalf("unexpected LeaseCheckResponse: %+v", gotResp)
		}
	})
}

func TestADOCoreRejectsUnknownAction(t *testing.T) {
	fc := &fakeClient{}
	var stdout, stderr bytes.Buffer
	code, err := runADO(context.Background(), []string{"core", "bogus"}, fc, strings.NewReader(""), &stdout, &stderr)
	if err == nil || code == 0 {
		t.Fatalf("expected error for unknown core action, got code=%d err=%v", code, err)
	}
	if strings.Contains(err.Error(), "unknown subcommand") {
		t.Fatalf("expected core subcommand to be recognized and reject bogus action, got %v", err)
	}
}
