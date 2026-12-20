package agentapi

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type mockClient struct {
	lastMethod string
	lastReq    any
	respByMeth map[string]any
	errByMeth  map[string]error
}

func (m *mockClient) Call(_ context.Context, method string, req any, resp any) error {
	m.lastMethod = method
	m.lastReq = req
	if m.errByMeth != nil {
		if err, ok := m.errByMeth[method]; ok {
			return err
		}
	}
	if m.respByMeth != nil {
		if v, ok := m.respByMeth[method]; ok && resp != nil {
			b, err := json.Marshal(v)
			if err != nil {
				return err
			}
			return json.Unmarshal(b, resp)
		}
	}
	return nil
}

func (m *mockClient) CallStream(_ context.Context, method string, req any, _, _ io.Writer) error {
	m.lastMethod = method
	m.lastReq = req
	return nil
}

func TestCatalogContractAndSchemas(t *testing.T) {
	expected := []string{
		"project_clone", "project_create", "project_sync", "set_remote", "init", "doctor",
		"acquire", "resume", "status", "park", "release",
		"read", "glob", "grep", "diff", "get",
		"write", "edit", "put", "exec",
		"rescue_inspect", "rescue_annotate",
	}

	actions := Actions()
	if len(actions) != len(expected) {
		t.Fatalf("expected %d actions, got %d", len(expected), len(actions))
	}

	seen := map[string]bool{}
	for i, spec := range actions {
		if spec.Name != expected[i] {
			t.Fatalf("action[%d]: expected %q, got %q", i, expected[i], spec.Name)
		}
		if seen[spec.Name] {
			t.Fatalf("duplicate action %q", spec.Name)
		}
		seen[spec.Name] = true
		if strings.HasPrefix(spec.Name, "slot_") || strings.HasPrefix(spec.Name, "operator_") || spec.Name == "rescue_purge" || spec.Name == "auth_unlock" {
			t.Fatalf("forbidden action name in agent catalog: %q", spec.Name)
		}
		if spec.Access == AccessOperator {
			t.Fatalf("operator action %q must not be in agent catalog", spec.Name)
		}

		schema := spec.InputSchema()
		if schema["additionalProperties"] != false {
			t.Fatalf("action %q schema must set additionalProperties=false", spec.Name)
		}
		props, _ := schema["properties"].(map[string]any)
		if len(props) != len(spec.Params) {
			t.Fatalf("action %q: schema properties=%d != params=%d", spec.Name, len(props), len(spec.Params))
		}
		for _, p := range spec.Params {
			if p.Name == "lease_token" || p.Name == "old_text" || p.Name == "new_text" || p.Name == "socket" || p.Name == "operator" {
				t.Fatalf("action %q exposes forbidden param %q", spec.Name, p.Name)
			}
			if _, ok := props[p.Name]; !ok {
				t.Fatalf("action %q missing param %q in InputSchema", spec.Name, p.Name)
			}
		}
	}

	roActions := ActionsForMode(true)
	for _, a := range roActions {
		if a.Access != AccessRead {
			t.Fatalf("ActionsForMode(true) returned non-Read action %q (%s)", a.Name, a.Access)
		}
	}
	if len(roActions) != 8 {
		t.Fatalf("expected 8 read-only actions, got %d", len(roActions))
	}
}

func TestExecute_RedactsLeaseToken(t *testing.T) {
	client := &mockClient{
		respByMeth: map[string]any{
			contracts.MethodAcquire: contracts.AcquireResponse{
				SlotID:     "slot-1",
				LeaseToken: "secret-lease-token-should-never-leak",
				Holder:     "alice",
				State:      contracts.SlotStateActive,
			},
			contracts.MethodResume: contracts.ResumeResponse{
				AcquireResponse: contracts.AcquireResponse{
					SlotID:     "slot-1",
					LeaseToken: "secret-resume-token-should-never-leak",
					Holder:     "alice",
					State:      contracts.SlotStateActive,
				},
			},
		},
	}

	out, err := Execute(context.Background(), client, "acquire", json.RawMessage(`{"holder":"alice","session_id":"sess-1","root_session_id":"root-1"}`))
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "lease_token") || strings.Contains(string(raw), "secret-lease-token") {
		t.Fatalf("acquire leaked lease_token: %s", raw)
	}

	out, err = Execute(context.Background(), client, "resume", json.RawMessage(`{"slot_id":"slot-1","session_id":"sess-2","takeover":true}`))
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	raw, _ = json.Marshal(out)
	if strings.Contains(string(raw), "lease_token") || strings.Contains(string(raw), "secret-resume-token") {
		t.Fatalf("resume leaked lease_token: %s", raw)
	}
}

func TestExecute_RejectsLegacyEditAndForbiddenFields(t *testing.T) {
	client := &mockClient{}
	ctx := context.Background()

	// Reject old_text / new_text
	_, err := Execute(ctx, client, "edit", json.RawMessage(`{"slot_id":"s1","path":"a.go","expected_sha256":"abc","old_text":"x","new_text":"y"}`))
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for old_text/new_text, got %v", err)
	}

	// Accept single target/replacement
	_, err = Execute(ctx, client, "edit", json.RawMessage(`{"slot_id":"s1","session_id":"sess1","path":"a.go","expected_sha256":"abc","target":"x","replacement":"y"}`))
	if err != nil {
		t.Fatalf("single edit failed: %v", err)
	}
	fsReq, ok := client.lastReq.(contracts.SlotFSRequest)
	if !ok || fsReq.SlotID != "s1" || fsReq.EditTarget != "x" || fsReq.Replacement != "y" || fsReq.SessionID != "sess1" {
		t.Fatalf("unexpected SlotFSRequest: %+v", client.lastReq)
	}

	// Accept batch edits
	_, err = Execute(ctx, client, "edit", json.RawMessage(`{"slot_id":"s1","session_id":"sess1","path":"a.go","expected_sha256":"abc","edits":[{"target":"a","replacement":"b"},{"target":"c","replacement":"d"}]}`))
	if err != nil {
		t.Fatalf("batch edit failed: %v", err)
	}
	fsReq = client.lastReq.(contracts.SlotFSRequest)
	if len(fsReq.Edits) != 2 || fsReq.Edits[0].Target != "a" || fsReq.Edits[1].Replacement != "d" {
		t.Fatalf("unexpected batch edits: %+v", fsReq.Edits)
	}

	// Reject lease_token on exec
	_, err = Execute(ctx, client, "exec", json.RawMessage(`{"slot_id":"s1","lease_token":"tok","command":["echo","hi"]}`))
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for lease_token on exec, got %v", err)
	}

	// Reject operator=true on exec/write/release
	for _, tc := range []struct {
		action string
		body   string
	}{
		{"exec", `{"slot_id":"s1","command":["ls"],"operator":true}`},
		{"write", `{"slot_id":"s1","path":"a.txt","content":"hi","operator":true}`},
		{"release", `{"slot_id":"s1","operator":true}`},
	} {
		_, err := Execute(ctx, client, tc.action, json.RawMessage(tc.body))
		if !contracts.IsCode(err, contracts.ErrHolderForbidden) {
			t.Fatalf("%s with operator=true: expected ErrHolderForbidden, got %v", tc.action, err)
		}
	}
}

func TestExecuteWithOptions_ReadOnlyAndHolderPrefix(t *testing.T) {
	client := &mockClient{
		respByMeth: map[string]any{
			contracts.MethodStatus: contracts.PoolStatusV1{
				Version:        contracts.OperatorAPIVersion,
				ExecQueueDepth: 5,
				HolderQuotas:   map[string]int{"team-a": 2},
				Slots: []contracts.SlotTelemetryV1{
					{SlotID: "slot-a", Holder: "team-a/w1", State: contracts.SlotStateActive},
					{SlotID: "slot-b", Holder: "team-b/w2", State: contracts.SlotStateActive},
				},
			},
		},
	}

	// ReadOnly blocks mutate
	_, err := ExecuteWithOptions(context.Background(), client, "write", json.RawMessage(`{"slot_id":"slot-a","path":"f","content":"x"}`), ExecOptions{ReadOnly: true})
	if !contracts.IsCode(err, contracts.ErrHolderForbidden) {
		t.Fatalf("expected ErrHolderForbidden in ReadOnly mode, got %v", err)
	}

	// Status strips operator telemetry
	stOut, err := ExecuteWithOptions(context.Background(), client, "status", json.RawMessage(`{}`), ExecOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	raw, _ := json.Marshal(stOut)
	if strings.Contains(string(raw), "holder_quotas") || strings.Contains(string(raw), "exec_queue_depth") {
		t.Fatalf("status leaked operator telemetry: %s", raw)
	}

	// HolderPrefix blocks mutating another holder's slot
	_, err = ExecuteWithOptions(context.Background(), client, "exec", json.RawMessage(`{"slot_id":"slot-b","command":["pwd"]}`), ExecOptions{HolderPrefix: "team-a"})
	if !contracts.IsCode(err, contracts.ErrHolderForbidden) {
		t.Fatalf("expected ErrHolderForbidden for foreign holder slot, got %v", err)
	}

	// HolderPrefix allows own slot
	_, err = ExecuteWithOptions(context.Background(), client, "exec", json.RawMessage(`{"slot_id":"slot-a","command":["pwd"]}`), ExecOptions{HolderPrefix: "team-a"})
	if err != nil {
		t.Fatalf("expected own slot exec to succeed, got %v", err)
	}
}

func TestStableErrorCodes(t *testing.T) {
	codes := StableErrorCodes()
	want := map[contracts.ErrorCode]bool{
		contracts.ErrDevcontainerMissing: true,
		contracts.ErrRAMLocked:           true,
		contracts.ErrForeignSession:      true,
		contracts.ErrSlotBusy:            true,
		contracts.ErrCASMismatch:         true,
		contracts.ErrHolderForbidden:     true,
		contracts.ErrInvalidArgument:     true,
	}
	for _, c := range codes {
		delete(want, c)
	}
	if len(want) > 0 {
		t.Fatalf("missing required stable error codes: %v", want)
	}
}

func TestExecute_StatusOptionalSlotIDFilter(t *testing.T) {
	t.Run("schema exposes optional slot_id", func(t *testing.T) {
		spec, ok := Lookup("status")
		if !ok {
			t.Fatal("status action not found in catalog")
		}
		schema := spec.InputSchema()
		props, _ := schema["properties"].(map[string]any)
		if _, hasSlotID := props["slot_id"]; !hasSlotID {
			t.Fatalf("status action schema missing optional slot_id property: %v", props)
		}
		if reqFields, _ := schema["required"].([]string); len(reqFields) > 0 {
			for _, f := range reqFields {
				if f == "slot_id" {
					t.Fatal("status slot_id parameter must be optional")
				}
			}
		}
	})

	client := &mockClient{
		respByMeth: map[string]any{
			contracts.MethodStatus: contracts.PoolStatusV1{
				Version: contracts.OperatorAPIVersion,
				Slots: []contracts.SlotTelemetryV1{
					{SlotID: "slot-a", Holder: "team-a/alice", State: contracts.SlotStateActive},
					{SlotID: "slot-b", Holder: "team-b/bob", State: contracts.SlotStateParked},
				},
			},
		},
	}

	t.Run("filters to matching slot_id", func(t *testing.T) {
		out, err := Execute(context.Background(), client, "status", json.RawMessage(`{"slot_id":"slot-b"}`))
		if err != nil {
			t.Fatalf("status with slot_id failed: %v", err)
		}
		st, ok := out.(AgentStatusResponse)
		if !ok {
			t.Fatalf("expected AgentStatusResponse, got %T", out)
		}
		if len(st.Slots) != 1 || st.Slots[0].SlotID != "slot-b" {
			t.Fatalf("expected only slot-b, got %+v", st.Slots)
		}
	})

	t.Run("non-matching slot_id returns empty slots", func(t *testing.T) {
		out, err := Execute(context.Background(), client, "status", json.RawMessage(`{"slot_id":"slot-missing"}`))
		if err != nil {
			t.Fatalf("status with missing slot_id failed: %v", err)
		}
		st, ok := out.(AgentStatusResponse)
		if !ok {
			t.Fatalf("expected AgentStatusResponse, got %T", out)
		}
		if len(st.Slots) != 0 {
			t.Fatalf("expected 0 slots for non-matching slot_id, got %+v", st.Slots)
		}
	})

	t.Run("omitted slot_id returns all slots", func(t *testing.T) {
		out, err := Execute(context.Background(), client, "status", json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("status without slot_id failed: %v", err)
		}
		st, ok := out.(AgentStatusResponse)
		if !ok {
			t.Fatalf("expected AgentStatusResponse, got %T", out)
		}
		if len(st.Slots) != 2 {
			t.Fatalf("expected 2 slots when slot_id omitted, got %+v", st.Slots)
		}
	})
}
