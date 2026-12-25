package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/lease"
)

func TestLoadDaemonRuntimeConfig_ParkedEnvStrictParsing(t *testing.T) {
	cases := []struct {
		name       string
		maxAgeEnv  *string
		maxSlotEnv *string
		wantAge    int64
		wantSlots  int
		wantErr    bool
	}{
		{
			name:      "unset uses defaults",
			wantAge:   259200,
			wantSlots: 16,
		},
		{
			name:       "empty whitespace uses defaults",
			maxAgeEnv:  strPtr("   "),
			maxSlotEnv: strPtr(""),
			wantAge:    259200,
			wantSlots:  16,
		},
		{
			name:       "explicit zero preserved without default override",
			maxAgeEnv:  strPtr("0"),
			maxSlotEnv: strPtr("0"),
			wantAge:    0,
			wantSlots:  0,
		},
		{
			name:       "positive custom values",
			maxAgeEnv:  strPtr("3600"),
			maxSlotEnv: strPtr("4"),
			wantAge:    3600,
			wantSlots:  4,
		},
		{
			name:      "negative STANDARD_PARKED_MAX_AGE_SEC rejected",
			maxAgeEnv: strPtr("-1"),
			wantErr:   true,
		},
		{
			name:       "negative MAX_PARKED_SLOTS rejected",
			maxSlotEnv: strPtr("-5"),
			wantErr:    true,
		},
		{
			name:      "non-integer STANDARD_PARKED_MAX_AGE_SEC rejected",
			maxAgeEnv: strPtr("72h"),
			wantErr:   true,
		},
		{
			name:       "non-integer MAX_PARKED_SLOTS rejected",
			maxSlotEnv: strPtr("16.5"),
			wantErr:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STANDARD_PARKED_MAX_AGE_SEC", "")
			t.Setenv("MAX_PARKED_SLOTS", "")
			if tc.maxAgeEnv != nil {
				t.Setenv("STANDARD_PARKED_MAX_AGE_SEC", *tc.maxAgeEnv)
			}
			if tc.maxSlotEnv != nil {
				t.Setenv("MAX_PARKED_SLOTS", *tc.maxSlotEnv)
			}

			cfg, err := loadDaemonRuntimeConfig()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (cfg=%+v)", cfg)
				}
				if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
					t.Fatalf("expected ERR_INVALID_ARGUMENT, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.StandardParkedMaxAgeSec == nil || *cfg.StandardParkedMaxAgeSec != tc.wantAge {
				t.Fatalf("StandardParkedMaxAgeSec = %v, want %d", cfg.StandardParkedMaxAgeSec, tc.wantAge)
			}
			if cfg.MaxParkedSlots == nil || *cfg.MaxParkedSlots != tc.wantSlots {
				t.Fatalf("MaxParkedSlots = %v, want %d", cfg.MaxParkedSlots, tc.wantSlots)
			}

			h, err := buildDaemonHandlers(daemonRuntimeConfig{
				StateDir:                t.TempDir(),
				ProjectsRoot:            t.TempDir(),
				EngineImage:             "test:local",
				StandardParkedMaxAgeSec: cfg.StandardParkedMaxAgeSec,
				MaxParkedSlots:          cfg.MaxParkedSlots,
			})
			if err != nil {
				t.Fatalf("buildDaemonHandlers failed: %v", err)
			}
			mgr, ok := h.Lease.(*lease.Manager)
			if !ok {
				t.Fatalf("expected *lease.Manager, got %T", h.Lease)
			}
			if mgr.StandardParkedMaxAgeSec() != tc.wantAge {
				t.Fatalf("lease.Manager.StandardParkedMaxAgeSec() = %d, want %d", mgr.StandardParkedMaxAgeSec(), tc.wantAge)
			}
			if mgr.MaxParkedSlots() != tc.wantSlots {
				t.Fatalf("lease.Manager.MaxParkedSlots() = %d, want %d", mgr.MaxParkedSlots(), tc.wantSlots)
			}
		})
	}
}

func TestDaemon_NoDuplicateRunSlowCleanGoroutine(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "daemon.go", nil, 0)
	if err != nil {
		t.Fatalf("parse daemon.go: %v", err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if ok && sel.Sel != nil && sel.Sel.Name == "RunSlowClean" {
			t.Fatalf("daemon.go must not invoke RunSlowClean directly (duplicate goroutine B4)")
		}
		return true
	})
}

func strPtr(s string) *string { return &s }
