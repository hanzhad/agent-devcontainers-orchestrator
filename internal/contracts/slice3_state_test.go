package contracts

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func i64Ptr(v int64) *int64 { return &v }

func TestValidSlotClass(t *testing.T) {
	cases := []struct {
		class SlotClass
		want  bool
	}{
		{SlotClassStandard, true},
		{SlotClassEphemeral, true},
		{SlotClassDedicated, true},
		{"", false},
		{"custom", false},
	}
	for _, tc := range cases {
		if got := ValidSlotClass(tc.class); got != tc.want {
			t.Errorf("ValidSlotClass(%q) = %v, want %v", tc.class, got, tc.want)
		}
	}
}

func TestResolveAcquireSlotClass(t *testing.T) {
	cases := []struct {
		name       string
		raw        SlotClass
		ephemeral  bool
		hasProject bool
		want       SlotClass
		wantErr    bool
	}{
		{"empty with project defaults to standard", "", false, true, SlotClassStandard, false},
		{"empty without project defaults to ephemeral", "", false, false, SlotClassEphemeral, false},
		{"empty with ephemeral=true defaults to ephemeral", "", true, true, SlotClassEphemeral, false},
		{"explicit standard with project", SlotClassStandard, false, true, SlotClassStandard, false},
		{"explicit standard without project", SlotClassStandard, false, false, SlotClassStandard, false},
		{"explicit standard with ephemeral=true rejected", SlotClassStandard, true, true, "", true},
		{"explicit dedicated with project", SlotClassDedicated, false, true, SlotClassDedicated, false},
		{"explicit dedicated without project allowed", SlotClassDedicated, false, false, SlotClassDedicated, false},
		{"explicit dedicated with ephemeral=true rejected", SlotClassDedicated, true, true, "", true},
		{"explicit ephemeral with ephemeral=true", SlotClassEphemeral, true, true, SlotClassEphemeral, false},
		{"explicit ephemeral with ephemeral=false", SlotClassEphemeral, false, true, SlotClassEphemeral, false},
		{"unknown class rejected", SlotClass("vm"), false, true, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveAcquireSlotClass(tc.raw, tc.ephemeral, tc.hasProject)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				if !IsCode(err, ErrInvalidArgument) {
					t.Fatalf("expected ERR_INVALID_ARGUMENT, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestValidateDedicatedTTL(t *testing.T) {
	cases := []struct {
		name        string
		ttl         *int64
		defaultTTL  int64
		maxTTL      int64
		wantEff     int64
		wantDisable bool
		wantErr     bool
	}{
		{"nil uses default", nil, 86400, 259200, 86400, false, false},
		{"nil with both zero disables auto-park", nil, 0, 0, 0, true, false},
		{"nil rejected when max>0 and default==0", nil, 0, 259200, 0, false, true},
		{"negative ttl rejected", i64Ptr(-1), 86400, 259200, 0, false, true},
		{"zero ttl rejected when max>0", i64Ptr(0), 86400, 259200, 0, false, true},
		{"zero ttl allowed when max==0", i64Ptr(0), 0, 0, 0, true, false},
		{"zero ttl allowed when max==0 and default>0", i64Ptr(0), 86400, 0, 0, true, false},
		{"positive ttl within max", i64Ptr(3600), 86400, 259200, 3600, false, false},
		{"positive ttl equal to max", i64Ptr(259200), 86400, 259200, 259200, false, false},
		{"positive ttl exceeds max rejected", i64Ptr(259201), 86400, 259200, 0, false, true},
		{"positive ttl allowed when max==0 (unlimited)", i64Ptr(999999), 0, 0, 999999, false, false},
		{"negative default rejected", nil, -1, 0, 0, false, true},
		{"negative max rejected", nil, 86400, -1, 0, false, true},
		{"default exceeding max rejected", nil, 300000, 259200, 0, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eff, disable, err := ValidateDedicatedTTL(tc.ttl, tc.defaultTTL, tc.maxTTL)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got eff=%d disable=%v", eff, disable)
				}
				if !IsCode(err, ErrInvalidArgument) {
					t.Fatalf("expected ERR_INVALID_ARGUMENT, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if eff != tc.wantEff || disable != tc.wantDisable {
				t.Fatalf("got (eff=%d, disable=%v), want (%d, %v)", eff, disable, tc.wantEff, tc.wantDisable)
			}
		})
	}
}

func TestIsDedicatedStatePredicates(t *testing.T) {
	states := []struct {
		state      SlotState
		wantActive bool
		wantTotal  bool
	}{
		{SlotStateCreating, true, true},
		{SlotStateActive, true, true},
		{SlotStateParked, false, true},
		{SlotStateReleasing, true, true},
		{SlotStateEvicting, false, false},
		{SlotStateFailed, false, false},
		{SlotStateRemoved, false, false},
	}
	for _, tc := range states {
		if got := IsDedicatedActiveState(tc.state); got != tc.wantActive {
			t.Errorf("IsDedicatedActiveState(%q) = %v, want %v", tc.state, got, tc.wantActive)
		}
		if got := IsDedicatedTotalState(tc.state); got != tc.wantTotal {
			t.Errorf("IsDedicatedTotalState(%q) = %v, want %v", tc.state, got, tc.wantTotal)
		}
	}
}

func TestCanTransitionForClass(t *testing.T) {
	if CanTransitionForClass(SlotClassDedicated, SlotStateActive, SlotStateEvicting) {
		t.Fatal("dedicated slot must never transition active -> evicting")
	}
	if CanTransitionForClass(SlotClassDedicated, SlotStateParked, SlotStateEvicting) {
		t.Fatal("dedicated slot must never transition parked -> evicting")
	}
	if !CanTransitionForClass(SlotClassDedicated, SlotStateActive, SlotStateParked) {
		t.Fatal("dedicated slot must allow active -> parked")
	}
	if !CanTransitionForClass(SlotClassDedicated, SlotStateParked, SlotStateActive) {
		t.Fatal("dedicated slot must allow parked -> active")
	}
	if !CanTransitionForClass(SlotClassDedicated, SlotStateActive, SlotStateReleasing) {
		t.Fatal("dedicated slot must allow active -> releasing")
	}
	if !CanTransitionForClass(SlotClassStandard, SlotStateActive, SlotStateEvicting) {
		t.Fatal("standard slot must preserve active -> evicting")
	}
	if !CanTransitionForClass(SlotClassEphemeral, SlotStateParked, SlotStateEvicting) {
		t.Fatal("ephemeral slot must preserve parked -> evicting")
	}
	if CanTransitionForClass(SlotClass("unknown"), SlotStateActive, SlotStateEvicting) {
		t.Fatal("unknown non-empty slot class must fail-closed and never transition active -> evicting")
	}
	if CanTransitionForClass(SlotClass("unknown"), SlotStateParked, SlotStateEvicting) {
		t.Fatal("unknown non-empty slot class must fail-closed and never transition parked -> evicting")
	}
}

func TestLeaseRecord_EffectiveClassAndJSONFields(t *testing.T) {
	cases := []struct {
		name          string
		rec           LeaseRecord
		wantClass     SlotClass
		wantDedicated bool
		wantEphemeral bool
	}{
		{"empty standard", LeaseRecord{}, SlotClassStandard, false, false},
		{"empty ephemeral", LeaseRecord{Ephemeral: true}, SlotClassEphemeral, false, true},
		{"explicit standard", LeaseRecord{SlotClass: SlotClassStandard}, SlotClassStandard, false, false},
		{"explicit ephemeral", LeaseRecord{SlotClass: SlotClassEphemeral}, SlotClassEphemeral, false, true},
		{"explicit dedicated", LeaseRecord{SlotClass: SlotClassDedicated}, SlotClassDedicated, true, false},
		{"unknown non-empty fails closed", LeaseRecord{SlotClass: SlotClass("future"), Ephemeral: true}, SlotClass("future"), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rec.EffectiveClass(); got != tc.wantClass {
				t.Fatalf("EffectiveClass() = %q, want %q", got, tc.wantClass)
			}
			if got := tc.rec.IsDedicated(); got != tc.wantDedicated {
				t.Fatalf("IsDedicated() = %v, want %v", got, tc.wantDedicated)
			}
			if got := tc.rec.IsEphemeral(); got != tc.wantEphemeral {
				t.Fatalf("IsEphemeral() = %v, want %v", got, tc.wantEphemeral)
			}
		})
	}

	// JSON omitempty check
	bare := LeaseRecord{SlotID: "slot-1", State: SlotStateActive}
	raw, err := json.Marshal(bare)
	if err != nil {
		t.Fatalf("marshal bare: %v", err)
	}
	if strings.Contains(string(raw), "slot_class") || strings.Contains(string(raw), "expires_at") {
		t.Fatalf("expected slot_class and expires_at omitted, got %s", string(raw))
	}

	exp := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	full := LeaseRecord{SlotID: "slot-ded", State: SlotStateActive, SlotClass: SlotClassDedicated, ExpiresAt: &exp}
	raw2, err := json.Marshal(full)
	if err != nil {
		t.Fatalf("marshal full: %v", err)
	}
	if !strings.Contains(string(raw2), `"slot_class":"dedicated"`) || !strings.Contains(string(raw2), `"expires_at":"2026-12-26T12:00:00Z"`) {
		t.Fatalf("expected slot_class and expires_at in JSON, got %s", string(raw2))
	}
	var decoded LeaseRecord
	if err := json.Unmarshal(raw2, &decoded); err != nil {
		t.Fatalf("unmarshal full: %v", err)
	}
	if decoded.SlotClass != SlotClassDedicated || decoded.ExpiresAt == nil || !decoded.ExpiresAt.Equal(exp) {
		t.Fatalf("decoded mismatch: %+v", decoded)
	}
}