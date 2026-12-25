package agentapi

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func findParamSpec(t *testing.T, spec ActionSpec, name string) ParamSpec {
	t.Helper()
	for _, p := range spec.Params {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("action %q missing param %q", spec.Name, name)
	return ParamSpec{}
}

func TestActionSpec_AcquireResumeRenew(t *testing.T) {
	acq, ok := Lookup("acquire")
	if !ok {
		t.Fatal("acquire action not found")
	}
	slotClassParam := findParamSpec(t, acq, "slot_class")
	if slotClassParam.PrimaryCLIFlag() != "slot-class" {
		t.Fatalf("acquire.slot_class CLIFlag = %q, want slot-class", slotClassParam.PrimaryCLIFlag())
	}
	if slotClassParam.Type != ParamString || !reflect.DeepEqual(slotClassParam.Enum, []string{"standard", "ephemeral", "dedicated"}) {
		t.Fatalf("acquire.slot_class spec = %+v", slotClassParam)
	}
	acqTTL := findParamSpec(t, acq, "ttl_sec")
	if acqTTL.PrimaryCLIFlag() != "ttl" || !reflect.DeepEqual(acqTTL.CLIAliases, []string{"ttl-sec"}) || acqTTL.Type != ParamInt || !acqTTL.Duration {
		t.Fatalf("acquire.ttl_sec spec = %+v", acqTTL)
	}

	res, ok := Lookup("resume")
	if !ok {
		t.Fatal("resume action not found")
	}
	resTTL := findParamSpec(t, res, "ttl_sec")
	if resTTL.PrimaryCLIFlag() != "ttl" || !reflect.DeepEqual(resTTL.CLIAliases, []string{"ttl-sec"}) || resTTL.Type != ParamInt || !resTTL.Duration {
		t.Fatalf("resume.ttl_sec spec = %+v", resTTL)
	}

	ren, ok := Lookup("renew")
	if !ok {
		t.Fatal("renew action not found")
	}
	if ren.Access != AccessLifecycle || !ren.SupportsStdinJSON {
		t.Fatalf("renew access=%q SupportsStdinJSON=%v, want Lifecycle/true", ren.Access, ren.SupportsStdinJSON)
	}
	renSlot := findParamSpec(t, ren, "slot_id")
	if !renSlot.Required {
		t.Fatal("renew.slot_id must be required")
	}
	_ = findParamSpec(t, ren, "holder")
	_ = findParamSpec(t, ren, "session_id")
	_ = findParamSpec(t, ren, "root_session_id")
	_ = findParamSpec(t, ren, "takeover")
	renTTL := findParamSpec(t, ren, "ttl_sec")
	if renTTL.PrimaryCLIFlag() != "ttl" || !reflect.DeepEqual(renTTL.CLIAliases, []string{"ttl-sec"}) || renTTL.Type != ParamInt || !renTTL.Duration {
		t.Fatalf("renew.ttl_sec spec = %+v", renTTL)
	}
	schema := ren.InputSchema()
	if schema["additionalProperties"] != false {
		t.Fatalf("renew schema additionalProperties = %v, want false", schema["additionalProperties"])
	}
	if !reflect.DeepEqual(schema["required"], []string{"slot_id"}) {
		t.Fatalf("renew schema required = %#v, want [slot_id]", schema["required"])
	}
}

func TestExecute_AcquireSlotClassAndAllowDedicated(t *testing.T) {
	ctx := context.Background()

	t.Run("dedicated denied when AllowDedicated is false", func(t *testing.T) {
		client := &mockClient{}
		_, err := ExecuteWithOptions(ctx, client, "acquire",
			json.RawMessage(`{"holder":"alice","slot_class":"dedicated","inline_json":"{\"image\":\"alpine\"}"}`),
			ExecOptions{})
		if !contracts.IsCode(err, contracts.ErrHolderForbidden) {
			t.Fatalf("expected ErrHolderForbidden, got %v", err)
		}
		if len(client.calls) != 0 {
			t.Fatalf("expected no daemon calls, got %v", client.calls)
		}
	})

	t.Run("dedicated allowed when AllowDedicated is true", func(t *testing.T) {
		client := &mockClient{
			respByMeth: map[string]any{
				contracts.MethodAcquire: contracts.AcquireResponse{
					SlotID:    "slot-ded-1",
					State:     contracts.SlotStateActive,
					SlotClass: contracts.SlotClassDedicated,
				},
			},
		}
		_, err := ExecuteWithOptions(ctx, client, "acquire",
			json.RawMessage(`{"holder":"alice","slot_class":"dedicated","ttl_sec":3600,"inline_json":"{\"image\":\"alpine\"}"}`),
			ExecOptions{AllowDedicated: true})
		if err != nil {
			t.Fatalf("expected dedicated acquire to succeed, got %v", err)
		}
		gotReq, ok := client.lastReq.(contracts.AcquireRequest)
		if !ok {
			t.Fatalf("expected AcquireRequest, got %T", client.lastReq)
		}
		if gotReq.SlotClass != contracts.SlotClassDedicated || gotReq.TTLSec == nil || *gotReq.TTLSec != 3600 {
			t.Fatalf("unexpected AcquireRequest: %+v", gotReq)
		}
	})

	t.Run("ReadOnly with AllowDedicated still denies acquire", func(t *testing.T) {
		client := &mockClient{}
		_, err := ExecuteWithOptions(ctx, client, "acquire",
			json.RawMessage(`{"holder":"alice","slot_class":"dedicated","inline_json":"{\"image\":\"alpine\"}"}`),
			ExecOptions{ReadOnly: true, AllowDedicated: true})
		if !contracts.IsCode(err, contracts.ErrHolderForbidden) {
			t.Fatalf("expected ErrHolderForbidden under ReadOnly+AllowDedicated, got %v", err)
		}
		if len(client.calls) != 0 {
			t.Fatalf("expected no daemon calls, got %v", client.calls)
		}
	})

	t.Run("v1 standalone inline_json without project preserves empty slot_class", func(t *testing.T) {
		client := &mockClient{
			respByMeth: map[string]any{
				contracts.MethodAcquire: contracts.AcquireResponse{
					SlotID:    "slot-eph-1",
					State:     contracts.SlotStateActive,
					Ephemeral: true,
				},
			},
		}
		_, err := ExecuteWithOptions(ctx, client, "acquire",
			json.RawMessage(`{"holder":"alice","inline_json":"{\"image\":\"alpine\"}"}`),
			ExecOptions{})
		if err != nil {
			t.Fatalf("standalone inline_json acquire failed: %v", err)
		}
		gotReq := client.lastReq.(contracts.AcquireRequest)
		if gotReq.SlotClass != "" {
			t.Fatalf("expected req.SlotClass to remain empty for v1 standalone ephemeral, got %q", gotReq.SlotClass)
		}
	})

	t.Run("invalid slot_class and ttl_sec combinations rejected with ErrInvalidArgument", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			opts ExecOptions
		}{
			{"dedicated_with_ephemeral", `{"holder":"alice","slot_class":"dedicated","ephemeral":true}`, ExecOptions{AllowDedicated: true}},
			{"standard_with_ephemeral", `{"holder":"alice","slot_class":"standard","ephemeral":true}`, ExecOptions{}},
			{"unknown_slot_class", `{"holder":"alice","slot_class":"premium"}`, ExecOptions{AllowDedicated: true}},
			{"negative_ttl_dedicated", `{"holder":"alice","slot_class":"dedicated","ttl_sec":-1,"inline_json":"{\"image\":\"alpine\"}"}`, ExecOptions{AllowDedicated: true}},
			{"ttl_on_standard", `{"holder":"alice","slot_class":"standard","ttl_sec":60,"project":"owner/repo"}`, ExecOptions{AllowDedicated: true}},
			{"ttl_on_standalone_ephemeral", `{"holder":"alice","ttl_sec":60,"inline_json":"{\"image\":\"alpine\"}"}`, ExecOptions{AllowDedicated: true}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				client := &mockClient{}
				_, err := ExecuteWithOptions(ctx, client, "acquire", json.RawMessage(tc.body), tc.opts)
				if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
					t.Fatalf("%s: expected ErrInvalidArgument, got %v", tc.name, err)
				}
				if len(client.calls) != 0 {
					t.Fatalf("%s: expected no daemon calls, got %v", tc.name, client.calls)
				}
			})
		}
	})
}

func TestExecute_ResumeTTLValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("negative ttl_sec rejected", func(t *testing.T) {
		client := &mockClient{}
		_, err := ExecuteWithOptions(ctx, client, "resume", json.RawMessage(`{"slot_id":"slot-1","ttl_sec":-10}`), ExecOptions{})
		if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument, got %v", err)
		}
		if len(client.calls) != 0 {
			t.Fatalf("expected no daemon calls, got %v", client.calls)
		}
	})

	t.Run("non-negative ttl_sec forwarded", func(t *testing.T) {
		client := &mockClient{
			respByMeth: map[string]any{
				contracts.MethodResume: contracts.ResumeResponse{
					AcquireResponse: contracts.AcquireResponse{SlotID: "slot-1", State: contracts.SlotStateActive},
				},
			},
		}
		_, err := ExecuteWithOptions(ctx, client, "resume", json.RawMessage(`{"slot_id":"slot-1","ttl_sec":7200}`), ExecOptions{})
		if err != nil {
			t.Fatalf("resume failed: %v", err)
		}
		gotReq := client.lastReq.(contracts.ResumeRequest)
		if gotReq.TTLSec == nil || *gotReq.TTLSec != 7200 {
			t.Fatalf("unexpected ResumeRequest.TTLSec: %v", gotReq.TTLSec)
		}
	})
}

func TestExecute_RenewValidationAndOwnership(t *testing.T) {
	ctx := context.Background()
	exp := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	newClient := func() *mockClient {
		return &mockClient{
			respByMeth: map[string]any{
				contracts.MethodStatus: contracts.PoolStatusV1{
					Version: contracts.OperatorAPIVersion,
					Slots: []contracts.SlotTelemetryV1{
						{SlotID: "slot-a", Holder: "team-a/alice", State: contracts.SlotStateActive},
						{SlotID: "slot-b", Holder: "team-b/bob", State: contracts.SlotStateActive},
					},
				},
				contracts.MethodRenew: contracts.RenewResponse{
					SlotID:    "slot-a",
					State:     contracts.SlotStateActive,
					SlotClass: contracts.SlotClassDedicated,
					ExpiresAt: &exp,
				},
			},
		}
	}

	t.Run("rejects operator=true", func(t *testing.T) {
		client := newClient()
		_, err := ExecuteWithOptions(ctx, client, "renew", json.RawMessage(`{"slot_id":"slot-a","operator":true}`), ExecOptions{})
		if !contracts.IsCode(err, contracts.ErrHolderForbidden) {
			t.Fatalf("expected ErrHolderForbidden, got %v", err)
		}
		if len(client.calls) != 0 {
			t.Fatalf("expected no daemon calls, got %v", client.calls)
		}
	})

	t.Run("requires non-empty slot_id", func(t *testing.T) {
		client := newClient()
		_, err := ExecuteWithOptions(ctx, client, "renew", json.RawMessage(`{"slot_id":"   "}`), ExecOptions{})
		if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument, got %v", err)
		}
		if len(client.calls) != 0 {
			t.Fatalf("expected no daemon calls, got %v", client.calls)
		}
	})

	t.Run("rejects negative ttl_sec", func(t *testing.T) {
		client := newClient()
		_, err := ExecuteWithOptions(ctx, client, "renew", json.RawMessage(`{"slot_id":"slot-a","ttl_sec":-1}`), ExecOptions{})
		if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument, got %v", err)
		}
		if len(client.calls) != 0 {
			t.Fatalf("expected no daemon calls, got %v", client.calls)
		}
	})

	t.Run("ReadOnly blocks renew", func(t *testing.T) {
		client := newClient()
		_, err := ExecuteWithOptions(ctx, client, "renew", json.RawMessage(`{"slot_id":"slot-a"}`), ExecOptions{ReadOnly: true})
		if !contracts.IsCode(err, contracts.ErrHolderForbidden) {
			t.Fatalf("expected ErrHolderForbidden in ReadOnly mode, got %v", err)
		}
		if len(client.calls) != 0 {
			t.Fatalf("expected no daemon calls, got %v", client.calls)
		}
	})

	t.Run("HolderPrefix blocks foreign slot without takeover", func(t *testing.T) {
		client := newClient()
		_, err := ExecuteWithOptions(ctx, client, "renew", json.RawMessage(`{"slot_id":"slot-b"}`), ExecOptions{HolderPrefix: "team-a"})
		if !contracts.IsCode(err, contracts.ErrHolderForbidden) {
			t.Fatalf("expected ErrHolderForbidden for foreign slot, got %v", err)
		}
		if client.lastMethod == contracts.MethodRenew {
			t.Fatal("MethodRenew must not be called for foreign slot")
		}
	})

	t.Run("HolderPrefix allows own slot and populates owner holder", func(t *testing.T) {
		client := newClient()
		out, err := ExecuteWithOptions(ctx, client, "renew", json.RawMessage(`{"slot_id":"slot-a","ttl_sec":3600}`), ExecOptions{HolderPrefix: "team-a"})
		if err != nil {
			t.Fatalf("renew own slot failed: %v", err)
		}
		if client.lastMethod != contracts.MethodRenew {
			t.Fatalf("lastMethod = %q, want %q", client.lastMethod, contracts.MethodRenew)
		}
		gotReq := client.lastReq.(contracts.RenewRequest)
		if gotReq.Holder != "team-a/alice" || gotReq.TTLSec == nil || *gotReq.TTLSec != 3600 {
			t.Fatalf("unexpected RenewRequest: %+v", gotReq)
		}
		resp, ok := out.(contracts.RenewResponse)
		if !ok || resp.SlotID != "slot-a" || resp.ExpiresAt == nil {
			t.Fatalf("unexpected RenewResponse: %#v", out)
		}
	})

	t.Run("HolderPrefix with takeover skips ownership check and prefixes holder", func(t *testing.T) {
		client := newClient()
		_, err := ExecuteWithOptions(ctx, client, "renew", json.RawMessage(`{"slot_id":"slot-b","holder":"carol","takeover":true}`), ExecOptions{HolderPrefix: "team-a"})
		if err != nil {
			t.Fatalf("renew takeover failed: %v", err)
		}
		if client.lastMethod != contracts.MethodRenew {
			t.Fatalf("lastMethod = %q, want %q", client.lastMethod, contracts.MethodRenew)
		}
		gotReq := client.lastReq.(contracts.RenewRequest)
		if gotReq.Holder != "team-a/carol" || !gotReq.Takeover {
			t.Fatalf("unexpected RenewRequest: %+v", gotReq)
		}
	})
}

func collectAllJSONKeys(v any, out map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			out[k] = true
			collectAllJSONKeys(val, out)
		}
	case []any:
		for _, elem := range x {
			collectAllJSONKeys(elem, out)
		}
	}
}

func TestExecute_StatusAgentAllowlistNoOperatorLeak(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	parkedAt := now.Add(-1 * time.Hour)
	expiresAt := now.Add(24 * time.Hour)

	client := &mockClient{
		respByMeth: map[string]any{
			contracts.MethodStatus: contracts.PoolStatusV1{
				Version:                 contracts.OperatorAPIVersion,
				Paused:                  false,
				StandardParkedMaxAgeSec: 259200,
				MaxParkedSlots:          16,
				Dedicated: &contracts.DedicatedTelemetryV1{
					ActiveCount:      1,
					TotalCount:       2,
					MaxActive:        2,
					MaxTotal:         4,
					ReservedRAMBytes: 4 << 30,
					MaxRAMBytes:      8 << 30,
					DefaultTTLSec:    86400,
					MaxTTLSec:        259200,
				},
				RAM: contracts.RAMTelemetryV1{
					PoolLimitBytes:         16 << 30,
					PoolUsedBytes:          4 << 30,
					DedicatedReservedBytes: 4 << 30,
					DedicatedMaxRAMBytes:   8 << 30,
				},
				ExecQueueDepth: 3,
				HolderQuotas:   map[string]int{"team-a": 2},
				Slots: []contracts.SlotTelemetryV1{
					{
						SlotID:         "slot-ded-1",
						ProjectKey:     "9dd4c1c3",
						ProjectLabel:   "ado",
						State:          contracts.SlotStateActive,
						Holder:         "host-user",
						SlotClass:      contracts.SlotClassDedicated,
						CreatedAt:      now,
						LastActivityAt: now,
						ParkedAt:       &parkedAt,
						ExpiresAt:      &expiresAt,
					},
				},
			},
		},
	}

	out, err := ExecuteWithOptions(context.Background(), client, "status", json.RawMessage(`{}`), ExecOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal AgentStatusResponse: %v", err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal AgentStatusResponse: %v", err)
	}
	keys := map[string]bool{}
	collectAllJSONKeys(decoded, keys)

	forbidden := []string{
		"dedicated",
		"dedicated_reserved_bytes",
		"dedicated_max_ram_bytes",
		"slot_class",
		"expires_at",
		"parked_at",
		"standard_parked_max_age_sec",
		"max_parked_slots",
		"holder_quotas",
		"exec_queue_depth",
	}
	for _, k := range forbidden {
		if keys[k] || strings.Contains(string(raw), `"`+k+`"`) {
			t.Fatalf("AgentStatusResponse leaked forbidden operator key %q: %s", k, raw)
		}
	}
}
