package rescue

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func TestArchiveSlot_RejectsDedicatedSlot(t *testing.T) {
	stateDir := t.TempDir()
	mgr := New(Config{StateDir: stateDir})

	meta, err := mgr.ArchiveSlot(context.Background(), &contracts.LeaseRecord{
		SlotID:    "slot-ded-1",
		SlotClass: contracts.SlotClassDedicated,
		Repos: []contracts.RepoStatus{{
			Name: "repo",
			Path: "/workspaces/repo",
			Mode: contracts.RepoModeRW,
		}},
	})
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument archiving dedicated slot, got meta=%+v err=%v", meta, err)
	}
	entries, readErr := os.ReadDir(filepath.Join(stateDir, "rescue"))
	if readErr == nil && len(entries) != 0 {
		t.Fatalf("expected no rescue directories created for rejected dedicated slot, got %d", len(entries))
	}
}
