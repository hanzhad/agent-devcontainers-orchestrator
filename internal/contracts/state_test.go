package contracts

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCanTransition_EvictingRollbackToParked(t *testing.T) {
	cases := []struct {
		name string
		from SlotState
		to   SlotState
		want bool
	}{
		{name: "evicting to parked allowed", from: SlotStateEvicting, to: SlotStateParked, want: true},
		{name: "evicting to removed allowed", from: SlotStateEvicting, to: SlotStateRemoved, want: true},
		{name: "evicting to active forbidden", from: SlotStateEvicting, to: SlotStateActive, want: false},
		{name: "evicting to releasing forbidden", from: SlotStateEvicting, to: SlotStateReleasing, want: false},
		{name: "evicting to creating forbidden", from: SlotStateEvicting, to: SlotStateCreating, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CanTransition(tc.from, tc.to); got != tc.want {
				t.Fatalf("CanTransition(%q, %q) = %v, want %v", tc.from, tc.to, got, tc.want)
			}
		})
	}
}

func TestLeaseRecord_ParkedAtJSONRoundTripAndOmitEmpty(t *testing.T) {
	rec := LeaseRecord{
		SlotID: "slot-1",
		State:  SlotStateActive,
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal without ParkedAt: %v", err)
	}
	if strings.Contains(string(raw), "parked_at") {
		t.Fatalf("expected parked_at omitted when nil, got %s", string(raw))
	}

	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	rec.State = SlotStateParked
	rec.ParkedAt = &now
	raw2, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal with ParkedAt: %v", err)
	}
	if !strings.Contains(string(raw2), `"parked_at":"2026-12-25T10:00:00Z"`) {
		t.Fatalf("expected parked_at in JSON, got %s", string(raw2))
	}

	var decoded LeaseRecord
	if err := json.Unmarshal(raw2, &decoded); err != nil {
		t.Fatalf("unmarshal with ParkedAt: %v", err)
	}
	if decoded.ParkedAt == nil || !decoded.ParkedAt.Equal(now) {
		t.Fatalf("decoded ParkedAt = %v, want %v", decoded.ParkedAt, now)
	}
}
