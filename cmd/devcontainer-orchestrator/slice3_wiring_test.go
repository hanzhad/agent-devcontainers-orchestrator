package main

import (
	"context"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func TestLoadDaemonRuntimeConfig_DedicatedEnvStrictParsing(t *testing.T) {
	cases := []struct {
		name           string
		env            map[string]string
		wantMaxActive  int
		wantMaxTotal   int
		wantMaxRAM     int64
		wantDefaultTTL int64
		wantMaxTTL     int64
		wantErr        bool
	}{
		{
			name:           "unset uses defaults",
			wantMaxActive:  2,
			wantMaxTotal:   4,
			wantMaxRAM:     0,
			wantDefaultTTL: 86400,
			wantMaxTTL:     259200,
		},
		{
			name: "explicit zero disables limits and auto-park when MAX_TTL=0",
			env: map[string]string{
				"DEDICATED_MAX_ACTIVE":      "0",
				"DEDICATED_MAX_TOTAL":       "0",
				"DEDICATED_MAX_RAM_BYTES":   "0",
				"DEDICATED_DEFAULT_TTL_SEC": "0",
				"DEDICATED_MAX_TTL_SEC":     "0",
			},
			wantMaxActive:  0,
			wantMaxTotal:   0,
			wantMaxRAM:     0,
			wantDefaultTTL: 0,
			wantMaxTTL:     0,
		},
		{
			name: "custom positive values",
			env: map[string]string{
				"DEDICATED_MAX_ACTIVE":      "3",
				"DEDICATED_MAX_TOTAL":       "6",
				"DEDICATED_MAX_RAM_BYTES":   "4294967296",
				"DEDICATED_DEFAULT_TTL_SEC": "3600",
				"DEDICATED_MAX_TTL_SEC":     "7200",
			},
			wantMaxActive:  3,
			wantMaxTotal:   6,
			wantMaxRAM:     4294967296,
			wantDefaultTTL: 3600,
			wantMaxTTL:     7200,
		},
		{
			name: "MAX_TTL>0 with DEFAULT_TTL==0 rejected",
			env: map[string]string{
				"DEDICATED_DEFAULT_TTL_SEC": "0",
				"DEDICATED_MAX_TTL_SEC":     "259200",
			},
			wantErr: true,
		},
		{
			name: "DEFAULT_TTL>MAX_TTL rejected via ValidateDedicatedTTL",
			env: map[string]string{
				"DEDICATED_DEFAULT_TTL_SEC": "300000",
				"DEDICATED_MAX_TTL_SEC":     "259200",
			},
			wantErr: true,
		},
		{
			name:    "negative DEDICATED_MAX_ACTIVE rejected",
			env:     map[string]string{"DEDICATED_MAX_ACTIVE": "-1"},
			wantErr: true,
		},
		{
			name:    "negative DEDICATED_MAX_TOTAL rejected",
			env:     map[string]string{"DEDICATED_MAX_TOTAL": "-1"},
			wantErr: true,
		},
		{
			name:    "negative DEDICATED_MAX_RAM_BYTES rejected",
			env:     map[string]string{"DEDICATED_MAX_RAM_BYTES": "-1"},
			wantErr: true,
		},
		{
			name:    "negative DEDICATED_DEFAULT_TTL_SEC rejected",
			env:     map[string]string{"DEDICATED_DEFAULT_TTL_SEC": "-1"},
			wantErr: true,
		},
		{
			name:    "negative DEDICATED_MAX_TTL_SEC rejected",
			env:     map[string]string{"DEDICATED_MAX_TTL_SEC": "-1"},
			wantErr: true,
		},
		{
			name:    "non-integer DEDICATED_MAX_RAM_BYTES rejected",
			env:     map[string]string{"DEDICATED_MAX_RAM_BYTES": "4G"},
			wantErr: true,
		},
	}

	keys := []string{
		"DEDICATED_MAX_ACTIVE",
		"DEDICATED_MAX_TOTAL",
		"DEDICATED_MAX_RAM_BYTES",
		"DEDICATED_DEFAULT_TTL_SEC",
		"DEDICATED_MAX_TTL_SEC",
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range keys {
				t.Setenv(k, "")
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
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
			if cfg.DedicatedMaxActive == nil || *cfg.DedicatedMaxActive != tc.wantMaxActive {
				t.Fatalf("DedicatedMaxActive = %v, want %d", cfg.DedicatedMaxActive, tc.wantMaxActive)
			}
			if cfg.DedicatedMaxTotal == nil || *cfg.DedicatedMaxTotal != tc.wantMaxTotal {
				t.Fatalf("DedicatedMaxTotal = %v, want %d", cfg.DedicatedMaxTotal, tc.wantMaxTotal)
			}
			if cfg.DedicatedMaxRAMBytes == nil || *cfg.DedicatedMaxRAMBytes != tc.wantMaxRAM {
				t.Fatalf("DedicatedMaxRAMBytes = %v, want %d", cfg.DedicatedMaxRAMBytes, tc.wantMaxRAM)
			}
			if cfg.DedicatedDefaultTTLSec == nil || *cfg.DedicatedDefaultTTLSec != tc.wantDefaultTTL {
				t.Fatalf("DedicatedDefaultTTLSec = %v, want %d", cfg.DedicatedDefaultTTLSec, tc.wantDefaultTTL)
			}
			if cfg.DedicatedMaxTTLSec == nil || *cfg.DedicatedMaxTTLSec != tc.wantMaxTTL {
				t.Fatalf("DedicatedMaxTTLSec = %v, want %d", cfg.DedicatedMaxTTLSec, tc.wantMaxTTL)
			}

			h, err := buildDaemonHandlers(daemonRuntimeConfig{
				StateDir:                t.TempDir(),
				ProjectsRoot:            t.TempDir(),
				EngineImage:             "test:local",
				PoolRAMLimitBytes:       10 << 30,
				StandardParkedMaxAgeSec: cfg.StandardParkedMaxAgeSec,
				MaxParkedSlots:          cfg.MaxParkedSlots,
				DedicatedMaxActive:      cfg.DedicatedMaxActive,
				DedicatedMaxTotal:       cfg.DedicatedMaxTotal,
				DedicatedMaxRAMBytes:    cfg.DedicatedMaxRAMBytes,
				DedicatedDefaultTTLSec:  cfg.DedicatedDefaultTTLSec,
				DedicatedMaxTTLSec:      cfg.DedicatedMaxTTLSec,
			})
			if err != nil {
				t.Fatalf("buildDaemonHandlers: %v", err)
			}
			status, err := h.Operator.PoolStatus(context.Background(), "")
			if err != nil {
				t.Fatalf("Operator.PoolStatus: %v", err)
			}
			if status.Dedicated == nil {
				t.Fatal("expected Dedicated telemetry from wired operator")
			}
			if status.Dedicated.MaxActive != tc.wantMaxActive || status.Dedicated.MaxTotal != tc.wantMaxTotal ||
				status.Dedicated.DefaultTTLSec != tc.wantDefaultTTL || status.Dedicated.MaxTTLSec != tc.wantMaxTTL {
				t.Fatalf("wired Dedicated telemetry mismatch: %+v", status.Dedicated)
			}
			wantRAM := tc.wantMaxRAM
			if wantRAM == 0 {
				wantRAM = (10 << 30) / 2
			}
			if h.RAM.DedicatedMaxRAMBytes() != wantRAM {
				t.Fatalf("wired RAM.DedicatedMaxRAMBytes() = %d, want %d", h.RAM.DedicatedMaxRAMBytes(), wantRAM)
			}
		})
	}
}