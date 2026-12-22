package contracts

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStatusRequestJSON_SlotID(t *testing.T) {
	t.Run("encodes and decodes slot_id", func(t *testing.T) {
		raw, err := json.Marshal(StatusRequest{SlotID: "slot-target"})
		if err != nil {
			t.Fatalf("marshal StatusRequest: %v", err)
		}
		if string(raw) != `{"slot_id":"slot-target"}` {
			t.Fatalf("marshaled JSON = %s, want {\"slot_id\":\"slot-target\"}", string(raw))
		}

		var got StatusRequest
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal StatusRequest: %v", err)
		}
		if got.SlotID != "slot-target" || got.Project != "" {
			t.Fatalf("unmarshaled StatusRequest = %+v, want SlotID=slot-target Project=\"\"", got)
		}
	})

	t.Run("omits empty slot_id", func(t *testing.T) {
		raw, err := json.Marshal(StatusRequest{})
		if err != nil {
			t.Fatalf("marshal empty StatusRequest: %v", err)
		}
		if strings.Contains(string(raw), "slot_id") {
			t.Fatalf("expected empty slot_id to be omitted, got %s", string(raw))
		}
	})

	t.Run("round-trips project and slot_id together", func(t *testing.T) {
		in := StatusRequest{Project: "abcd1234", SlotID: "slot-target"}
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatalf("marshal StatusRequest: %v", err)
		}
		var out StatusRequest
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal StatusRequest: %v", err)
		}
		if out.Project != "abcd1234" || out.SlotID != "slot-target" {
			t.Fatalf("round-trip mismatch: got %+v, want %+v", out, in)
		}
	})
}
