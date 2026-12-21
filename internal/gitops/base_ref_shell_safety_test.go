package gitops_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/gitops"
)

func TestResetWarmSlot_BaseRefShellSafety(t *testing.T) {
	_, mirrorDir, _, _ := setupRepoWithStagingBranch(t)
	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})

	repos, err := mgr.SetupSlotRepos(context.Background(), "slot-shell-safe", mirrorDir, nil, "")
	if err != nil {
		t.Fatalf("SetupSlotRepos failed: %v", err)
	}

	t.Run("command substitution in base_ref does not execute and returns ERR_REF_NOT_FOUND", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "pwned")
		injRef := "feat/$(touch${IFS}" + marker + ")"
		ctx := contracts.WithBaseRef(context.Background(), injRef)

		err := mgr.ResetWarmSlot(ctx, "slot-shell-safe", repos)
		if !contracts.IsCode(err, contracts.ErrRefNotFound) {
			t.Fatalf("ResetWarmSlot(%q): expected %s, got %v", injRef, contracts.ErrRefNotFound, err)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatalf("shell command executed: marker file %s exists (stat err=%v)", marker, statErr)
		}
	})

	t.Run("double quote in base_ref fails cleanly with ERR_REF_NOT_FOUND", func(t *testing.T) {
		quoteRef := `feat/a"b`
		ctx := contracts.WithBaseRef(context.Background(), quoteRef)

		err := mgr.ResetWarmSlot(ctx, "slot-shell-safe", repos)
		if !contracts.IsCode(err, contracts.ErrRefNotFound) {
			t.Fatalf("ResetWarmSlot(%q): expected %s, got %v", quoteRef, contracts.ErrRefNotFound, err)
		}
	})
}
