package contracts

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCacheTelemetryV1OrphanGCJSON(t *testing.T) {
	const raw = `{
		"volumes_bytes": 100,
		"volumes_limit_bytes": 1000,
		"buildkit_bytes": 200,
		"buildkit_limit_bytes": 2000,
		"orphan_images_pruned_last": 3,
		"orphan_volumes_pruned_last": 2,
		"orphan_images_pruned_total": 17,
		"orphan_volumes_pruned_total": 9,
		"last_orphan_gc_at": "2026-12-23T12:00:00Z",
		"last_orphan_gc_error": "docker daemon busy"
	}`

	var tel CacheTelemetryV1
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&tel); err != nil {
		t.Fatalf("CacheTelemetryV1 strict decode failed: %v", err)
	}

	b, err := json.Marshal(tel)
	if err != nil {
		t.Fatalf("CacheTelemetryV1 marshal failed: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal marshaled CacheTelemetryV1 failed: %v", err)
	}

	wantNums := map[string]float64{
		"orphan_images_pruned_last":   3,
		"orphan_volumes_pruned_last":  2,
		"orphan_images_pruned_total":  17,
		"orphan_volumes_pruned_total": 9,
	}
	for k, want := range wantNums {
		v, ok := got[k].(float64)
		if !ok || v != want {
			t.Fatalf("CacheTelemetryV1[%q] = %#v, want %v", k, got[k], want)
		}
	}

	tsStr, ok := got["last_orphan_gc_at"].(string)
	if !ok {
		t.Fatalf("CacheTelemetryV1[last_orphan_gc_at] = %#v, want RFC3339 string", got["last_orphan_gc_at"])
	}
	gotTS, err := time.Parse(time.RFC3339Nano, tsStr)
	if err != nil {
		t.Fatalf("invalid last_orphan_gc_at timestamp %q: %v", tsStr, err)
	}
	wantTS := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	if !gotTS.Equal(wantTS) {
		t.Fatalf("last_orphan_gc_at = %v, want %v", gotTS, wantTS)
	}

	if errStr, ok := got["last_orphan_gc_error"].(string); !ok || errStr != "docker daemon busy" {
		t.Fatalf("CacheTelemetryV1[last_orphan_gc_error] = %#v, want %q", got["last_orphan_gc_error"], "docker daemon busy")
	}

	// Zero-value struct must omit all 6 additive omitempty fields.
	zeroBytes, err := json.Marshal(CacheTelemetryV1{})
	if err != nil {
		t.Fatalf("marshal zero CacheTelemetryV1 failed: %v", err)
	}
	var zeroMap map[string]any
	if err := json.Unmarshal(zeroBytes, &zeroMap); err != nil {
		t.Fatalf("unmarshal zero CacheTelemetryV1 failed: %v", err)
	}
	for _, k := range []string{
		"orphan_images_pruned_last",
		"orphan_volumes_pruned_last",
		"orphan_images_pruned_total",
		"orphan_volumes_pruned_total",
		"last_orphan_gc_at",
		"last_orphan_gc_error",
	} {
		if _, exists := zeroMap[k]; exists {
			t.Fatalf("zero CacheTelemetryV1 unexpectedly included %q: %s", k, string(zeroBytes))
		}
	}
}

func TestCachePruneResponseV1OrphanGCJSON(t *testing.T) {
	const raw = `{
		"version": "v1",
		"triggered": true,
		"completed": true,
		"reclaimed_bytes": 4096,
		"orphan_images_removed": 4,
		"orphan_volumes_removed": 5
	}`

	var resp CachePruneResponseV1
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&resp); err != nil {
		t.Fatalf("CachePruneResponseV1 strict decode failed: %v", err)
	}

	b, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("CachePruneResponseV1 marshal failed: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal marshaled CachePruneResponseV1 failed: %v", err)
	}

	for k, want := range map[string]float64{
		"orphan_images_removed":  4,
		"orphan_volumes_removed": 5,
	} {
		v, ok := got[k].(float64)
		if !ok || v != want {
			t.Fatalf("CachePruneResponseV1[%q] = %#v, want %v", k, got[k], want)
		}
	}

	// Zero-value struct must omit both additive omitempty fields.
	zeroBytes, err := json.Marshal(CachePruneResponseV1{})
	if err != nil {
		t.Fatalf("marshal zero CachePruneResponseV1 failed: %v", err)
	}
	var zeroMap map[string]any
	if err := json.Unmarshal(zeroBytes, &zeroMap); err != nil {
		t.Fatalf("unmarshal zero CachePruneResponseV1 failed: %v", err)
	}
	for _, k := range []string{"orphan_images_removed", "orphan_volumes_removed"} {
		if _, exists := zeroMap[k]; exists {
			t.Fatalf("zero CachePruneResponseV1 unexpectedly included %q: %s", k, string(zeroBytes))
		}
	}
}
