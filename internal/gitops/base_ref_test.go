package gitops_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/gitops"
)

func setupRepoWithStagingBranch(t *testing.T) (bareDir, mirrorDir, mainSHA, stagingSHA string) {
	t.Helper()
	bareDir, mirrorDir = setupBareAndClone(t)
	mainSHA = runHostGit(t, mirrorDir, "rev-parse", "HEAD")

	// Push staging/feature-x from a separate clone so the host mirror stays on main.
	pusherDir := filepath.Join(t.TempDir(), "pusher")
	runHostGit(t, filepath.Dir(pusherDir), "clone", bareDir, pusherDir)
	runHostGit(t, pusherDir, "checkout", "-b", "staging/feature-x")
	if err := os.WriteFile(filepath.Join(pusherDir, "README.md"), []byte("staging-branch-content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pusherDir, "staging.txt"), []byte("from staging\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runHostGit(t, pusherDir, "add", "README.md", "staging.txt")
	runHostGit(t, pusherDir, "commit", "-m", "staging commit")
	runHostGit(t, pusherDir, "push", "-u", "origin", "staging/feature-x")
	stagingSHA = runHostGit(t, pusherDir, "rev-parse", "HEAD")

	// Ensure mirror has fetched origin refs while keeping its local HEAD on main.
	runHostGit(t, mirrorDir, "fetch", "origin")
	return bareDir, mirrorDir, mainSHA, stagingSHA
}

func TestSetupAndResetWarmSlot_WithNonDefaultBaseRef(t *testing.T) {
	_, mirrorDir, mainSHA, stagingSHA := setupRepoWithStagingBranch(t)

	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})

	baseCtx := contracts.WithBaseRef(context.Background(), "staging/feature-x")
	repos, err := mgr.SetupSlotRepos(baseCtx, "slot-base-1", mirrorDir, nil, "")
	if err != nil {
		t.Fatalf("SetupSlotRepos with base_ref failed: %v", err)
	}
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(repos))
	}

	slotMain := filepath.Join(sim.root, "my-app")
	gotSHA := runHostGit(t, slotMain, "rev-parse", "HEAD")
	if gotSHA != stagingSHA {
		t.Fatalf("slot HEAD = %s, want staging SHA %s (main=%s)", gotSHA, stagingSHA, mainSHA)
	}
	gotContent, err := os.ReadFile(filepath.Join(slotMain, "README.md"))
	if err != nil {
		t.Fatalf("read slot README.md: %v", err)
	}
	if string(gotContent) != "staging-branch-content\n" {
		t.Fatalf("slot README.md = %q, want staging content", string(gotContent))
	}

	// Host mirror must remain untouched on main at mainSHA.
	if mirrorBranch := runHostGit(t, mirrorDir, "symbolic-ref", "--short", "HEAD"); mirrorBranch != "main" {
		t.Fatalf("mirror branch mutated to %q, want main", mirrorBranch)
	}
	if mirrorHead := runHostGit(t, mirrorDir, "rev-parse", "HEAD"); mirrorHead != mainSHA {
		t.Fatalf("mirror HEAD mutated to %s, want %s", mirrorHead, mainSHA)
	}

	// Dirty the slot on a temporary branch, then ResetWarmSlot with base_ref must reset to origin/staging/feature-x.
	runHostGit(t, slotMain, "checkout", "-b", "feat/temp-wip")
	if err := os.WriteFile(filepath.Join(slotMain, "README.md"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotMain, "untracked.tmp"), []byte("tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := mgr.ResetWarmSlot(baseCtx, "slot-base-1", repos); err != nil {
		t.Fatalf("ResetWarmSlot with base_ref failed: %v", err)
	}
	afterSHA := runHostGit(t, slotMain, "rev-parse", "HEAD")
	if afterSHA != stagingSHA {
		t.Fatalf("slot HEAD after ResetWarmSlot = %s, want staging SHA %s", afterSHA, stagingSHA)
	}
	afterContent, err := os.ReadFile(filepath.Join(slotMain, "README.md"))
	if err != nil {
		t.Fatalf("read README.md after reset: %v", err)
	}
	if string(afterContent) != "staging-branch-content\n" {
		t.Fatalf("README.md after reset = %q, want staging content", string(afterContent))
	}
	if _, err := os.Stat(filepath.Join(slotMain, "untracked.tmp")); !os.IsNotExist(err) {
		t.Fatalf("expected untracked.tmp removed after ResetWarmSlot, stat err=%v", err)
	}
	if mirrorHead := runHostGit(t, mirrorDir, "rev-parse", "HEAD"); mirrorHead != mainSHA {
		t.Fatalf("mirror HEAD mutated after ResetWarmSlot: %s, want %s", mirrorHead, mainSHA)
	}
}

func TestSetupAndResetWarmSlot_BaseRefErrors(t *testing.T) {
	_, mirrorDir, _, _ := setupRepoWithStagingBranch(t)

	t.Run("missing remote ref returns ERR_REF_NOT_FOUND without falling back to main", func(t *testing.T) {
		sim := newSlotSim(t)
		mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})

		missingCtx := contracts.WithBaseRef(context.Background(), "staging/does-not-exist")
		repos, err := mgr.SetupSlotRepos(missingCtx, "slot-missing-ref", mirrorDir, nil, "")
		if !contracts.IsCode(err, contracts.ErrRefNotFound) {
			t.Fatalf("SetupSlotRepos missing ref: expected %s, got repos=%+v err=%v", contracts.ErrRefNotFound, repos, err)
		}
	})

	t.Run("malformed base_ref returns ERR_INVALID_ARGUMENT", func(t *testing.T) {
		sim := newSlotSim(t)
		mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})

		for _, bad := range []string{"--upload-pack=evil", "../main", "bad ref"} {
			badCtx := contracts.WithBaseRef(context.Background(), bad)
			if _, err := mgr.SetupSlotRepos(badCtx, "slot-bad-ref", mirrorDir, nil, ""); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("SetupSlotRepos(%q): expected %s, got %v", bad, contracts.ErrInvalidArgument, err)
			}
			if err := mgr.ResetWarmSlot(badCtx, "slot-bad-ref", []contracts.RepoStatus{{Name: "my-app", Path: "/workspaces/my-app", Mode: contracts.RepoModeRW}}); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("ResetWarmSlot(%q): expected %s, got %v", bad, contracts.ErrInvalidArgument, err)
			}
		}
	})
}
