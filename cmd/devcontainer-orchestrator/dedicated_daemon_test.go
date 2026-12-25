package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/lease"
)

func TestDispatchIPC_MethodRenewAndQuiesceGate(t *testing.T) {
	ctx := context.Background()
	leaseFake := &fakeLeaseMgr{}
	h := &DaemonHandlers{Lease: leaseFake}

	ttl := int64(7200)
	payload, err := json.Marshal(contracts.RenewRequest{
		SlotID:    "slot-ded-1",
		Holder:    "owner",
		SessionID: "sess-1",
		TTLSec:    &ttl,
	})
	if err != nil {
		t.Fatalf("marshal RenewRequest: %v", err)
	}

	// Normal dispatch -> calls h.Lease.Renew.
	res, err := dispatchIPC(ctx, ctx, h, contracts.IPCRequest{
		Method:  contracts.MethodRenew,
		Payload: payload,
	})
	if err != nil {
		t.Fatalf("dispatchIPC MethodRenew failed: %v", err)
	}
	renewResp, ok := res.(*contracts.RenewResponse)
	if !ok || renewResp.SlotID != "slot-ded-1" {
		t.Fatalf("unexpected RenewResponse: %#v", res)
	}
	if leaseFake.lastRenew.SlotID != "slot-ded-1" || leaseFake.lastRenew.TTLSec == nil || *leaseFake.lastRenew.TTLSec != 7200 {
		t.Fatalf("expected fakeLeaseMgr to record RenewRequest, got %+v", leaseFake.lastRenew)
	}

	// quiesceModeSlots -> MethodRenew is ALLOWED.
	h.quiesce.enable(quiesceModeSlots, 30*time.Second)
	if _, err := dispatchIPC(ctx, ctx, h, contracts.IPCRequest{
		Method:  contracts.MethodRenew,
		Payload: payload,
	}); err != nil {
		t.Fatalf("expected MethodRenew to be allowed in quiesceModeSlots, got %v", err)
	}
	h.quiesce.disable()

	// quiesceModeRPC -> MethodRenew is BLOCKED with ErrRestarting.
	h.quiesce.enable(quiesceModeRPC, 30*time.Second)
	if _, err := dispatchIPC(ctx, ctx, h, contracts.IPCRequest{
		Method:  contracts.MethodRenew,
		Payload: payload,
	}); !contracts.IsCode(err, contracts.ErrRestarting) {
		t.Fatalf("expected MethodRenew to be blocked with ErrRestarting in quiesceModeRPC, got %v", err)
	}
	h.quiesce.disable()
}

func TestBuildDaemonHandlers_WiresDedicatedConfigToLeaseManager(t *testing.T) {
	maxActive := 3
	maxTotal := 6
	defTTL := int64(43200)
	maxTTL := int64(172800)
	maxRAM := int64(4 << 30)
	h, err := buildDaemonHandlers(daemonRuntimeConfig{
		StateDir:               t.TempDir(),
		ProjectsRoot:           t.TempDir(),
		PoolRAMLimitBytes:      8 << 30,
		PoolCPULimit:           4,
		DedicatedMaxActive:     &maxActive,
		DedicatedMaxTotal:      &maxTotal,
		DedicatedMaxRAMBytes:   &maxRAM,
		DedicatedDefaultTTLSec: &defTTL,
		DedicatedMaxTTLSec:     &maxTTL,
	})
	if err != nil {
		t.Fatalf("buildDaemonHandlers: %v", err)
	}
	lm, ok := h.Lease.(*lease.Manager)
	if !ok {
		t.Fatalf("expected *lease.Manager, got %T", h.Lease)
	}
	if lm.DedicatedMaxActive() != 3 || lm.DedicatedMaxTotal() != 6 || lm.DedicatedDefaultTTLSec() != 43200 || lm.DedicatedMaxTTLSec() != 172800 {
		t.Fatalf("unexpected lease manager dedicated config: active=%d total=%d defTTL=%d maxTTL=%d",
			lm.DedicatedMaxActive(), lm.DedicatedMaxTotal(), lm.DedicatedDefaultTTLSec(), lm.DedicatedMaxTTLSec())
	}
}
