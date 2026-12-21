package agentapi

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func TestBaseRefAndRefInspection_ActionSpecsAndErrorCodes(t *testing.T) {
	t.Run("acquire exposes optional base_ref with --base-ref CLI flag", func(t *testing.T) {
		spec, ok := Lookup("acquire")
		if !ok {
			t.Fatal("acquire action not found in catalog")
		}
		var found *ParamSpec
		for i := range spec.Params {
			if spec.Params[i].Name == "base_ref" {
				found = &spec.Params[i]
				break
			}
		}
		if found == nil {
			t.Fatal("acquire action missing base_ref param")
		}
		if found.Required {
			t.Fatal("acquire base_ref param must be optional")
		}
		if found.Type != ParamString {
			t.Fatalf("acquire base_ref type = %q, want %q", found.Type, ParamString)
		}
		if found.PrimaryCLIFlag() != "base-ref" {
			t.Fatalf("acquire base_ref CLI flag = %q, want %q", found.PrimaryCLIFlag(), "base-ref")
		}

		schema := spec.InputSchema()
		props, _ := schema["properties"].(map[string]any)
		if _, exists := props["base_ref"]; !exists {
			t.Fatalf("acquire InputSchema missing base_ref property: %v", props)
		}
		if req, _ := schema["required"].([]string); slices.Contains(req, "base_ref") {
			t.Fatalf("acquire InputSchema must not require base_ref: %v", req)
		}
	})

	t.Run("read-only inspection actions expose optional ref with --ref CLI flag", func(t *testing.T) {
		for _, action := range []string{"read", "glob", "grep", "diff"} {
			spec, ok := Lookup(action)
			if !ok {
				t.Fatalf("%s action not found in catalog", action)
			}
			var found *ParamSpec
			for i := range spec.Params {
				if spec.Params[i].Name == "ref" {
					found = &spec.Params[i]
					break
				}
			}
			if found == nil {
				t.Fatalf("%s action missing ref param", action)
			}
			if found.Required {
				t.Fatalf("%s ref param must be optional", action)
			}
			if found.Type != ParamString {
				t.Fatalf("%s ref type = %q, want %q", action, found.Type, ParamString)
			}
			if found.PrimaryCLIFlag() != "ref" {
				t.Fatalf("%s ref CLI flag = %q, want %q", action, found.PrimaryCLIFlag(), "ref")
			}

			schema := spec.InputSchema()
			props, _ := schema["properties"].(map[string]any)
			if _, exists := props["ref"]; !exists {
				t.Fatalf("%s InputSchema missing ref property: %v", action, props)
			}
			if req, _ := schema["required"].([]string); slices.Contains(req, "ref") {
				t.Fatalf("%s InputSchema must not require ref: %v", action, req)
			}
		}
	})

	t.Run("StableErrorCodes includes ErrRefNotFound", func(t *testing.T) {
		codes := StableErrorCodes()
		if !slices.Contains(codes, contracts.ErrRefNotFound) {
			t.Fatalf("StableErrorCodes() missing %s: %v", contracts.ErrRefNotFound, codes)
		}
	})
}

func TestExecuteWithOptions_BaseRefAndRefValidationAndForwarding(t *testing.T) {
	ctx := context.Background()
	opts := ExecOptions{WorkspaceRoot: t.TempDir()}

	t.Run("acquire forwards valid base_ref", func(t *testing.T) {
		client := &mockClient{}
		_, err := ExecuteWithOptions(ctx, client, "acquire",
			json.RawMessage(`{"holder":"alice","project":"owner/repo","base_ref":"staging/feature-x","config_source":"remote"}`),
			opts,
		)
		if err != nil {
			t.Fatalf("acquire with base_ref failed: %v", err)
		}
		req, ok := client.lastReq.(contracts.AcquireRequest)
		if !ok {
			t.Fatalf("expected AcquireRequest, got %T", client.lastReq)
		}
		if req.BaseRef != "staging/feature-x" {
			t.Fatalf("AcquireRequest.BaseRef = %q, want %q", req.BaseRef, "staging/feature-x")
		}
	})

	t.Run("acquire rejects malformed base_ref without IPC call", func(t *testing.T) {
		for _, bad := range []string{"-foo", "--upload-pack=evil", "../main", "a..b", "bad ref"} {
			client := &mockClient{}
			body, _ := json.Marshal(map[string]any{
				"holder":        "alice",
				"project":       "owner/repo",
				"base_ref":      bad,
				"config_source": "remote",
			})
			_, err := ExecuteWithOptions(ctx, client, "acquire", body, opts)
			if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("acquire base_ref=%q: expected %s, got %v", bad, contracts.ErrInvalidArgument, err)
			}
			if len(client.calls) != 0 {
				t.Fatalf("acquire base_ref=%q: expected 0 IPC calls, got %v", bad, client.calls)
			}
		}
	})

	t.Run("acquire preserves backward compatibility when base_ref is omitted", func(t *testing.T) {
		client := &mockClient{}
		_, err := ExecuteWithOptions(ctx, client, "acquire",
			json.RawMessage(`{"holder":"alice","project":"owner/repo","config_source":"remote"}`),
			opts,
		)
		if err != nil {
			t.Fatalf("acquire without base_ref failed: %v", err)
		}
		req := client.lastReq.(contracts.AcquireRequest)
		if req.BaseRef != "" {
			t.Fatalf("expected empty BaseRef when omitted, got %q", req.BaseRef)
		}
	})

	inspectionCases := []struct {
		action string
		base   map[string]any
	}{
		{action: "read", base: map[string]any{"project": "owner/repo", "path": "README.md"}},
		{action: "glob", base: map[string]any{"project": "owner/repo", "pattern": "**/*.go"}},
		{action: "grep", base: map[string]any{"project": "owner/repo", "pattern": "hello"}},
		{action: "diff", base: map[string]any{"project": "owner/repo"}},
	}

	for _, tc := range inspectionCases {
		t.Run(tc.action+" forwards ref on @main", func(t *testing.T) {
			client := &mockClient{}
			args := map[string]any{"slot_id": "@main", "ref": "staging/feature-x"}
			for k, v := range tc.base {
				args[k] = v
			}
			body, _ := json.Marshal(args)
			_, err := ExecuteWithOptions(ctx, client, tc.action, body, opts)
			if err != nil {
				t.Fatalf("%s on @main with ref failed: %v", tc.action, err)
			}
			req, ok := client.lastReq.(contracts.SlotFSRequest)
			if !ok {
				t.Fatalf("expected SlotFSRequest, got %T", client.lastReq)
			}
			if req.Ref != "staging/feature-x" {
				t.Fatalf("%s SlotFSRequest.Ref = %q, want %q", tc.action, req.Ref, "staging/feature-x")
			}
		})

		t.Run(tc.action+" rejects malformed ref without IPC call", func(t *testing.T) {
			client := &mockClient{}
			args := map[string]any{"slot_id": "@main", "ref": "--upload-pack=evil"}
			for k, v := range tc.base {
				args[k] = v
			}
			body, _ := json.Marshal(args)
			_, err := ExecuteWithOptions(ctx, client, tc.action, body, opts)
			if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("%s malformed ref: expected %s, got %v", tc.action, contracts.ErrInvalidArgument, err)
			}
			if len(client.calls) != 0 {
				t.Fatalf("%s malformed ref: expected 0 IPC calls, got %v", tc.action, client.calls)
			}
		})

		t.Run(tc.action+" rejects ref when slot_id is not @main", func(t *testing.T) {
			client := &mockClient{}
			args := map[string]any{"slot_id": "slot-1", "ref": "staging/feature-x"}
			for k, v := range tc.base {
				args[k] = v
			}
			body, _ := json.Marshal(args)
			_, err := ExecuteWithOptions(ctx, client, tc.action, body, opts)
			if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("%s non-@main ref: expected %s, got %v", tc.action, contracts.ErrInvalidArgument, err)
			}
			if len(client.calls) != 0 {
				t.Fatalf("%s non-@main ref: expected 0 IPC calls, got %v", tc.action, client.calls)
			}
		})

		t.Run(tc.action+" preserves backward compatibility when ref is omitted", func(t *testing.T) {
			client := &mockClient{}
			args := map[string]any{"slot_id": "@main"}
			for k, v := range tc.base {
				args[k] = v
			}
			body, _ := json.Marshal(args)
			_, err := ExecuteWithOptions(ctx, client, tc.action, body, opts)
			if err != nil {
				t.Fatalf("%s without ref failed: %v", tc.action, err)
			}
			req := client.lastReq.(contracts.SlotFSRequest)
			if req.Ref != "" {
				t.Fatalf("%s expected empty Ref when omitted, got %q", tc.action, req.Ref)
			}
		})
	}
}
