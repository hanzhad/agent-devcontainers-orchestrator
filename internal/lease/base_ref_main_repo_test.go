package lease_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/lease"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/project"
)

func TestAcquire_BaseRefDirtyConflictScopedToMainRepo(t *testing.T) {
	ctx := context.Background()

	setupRepos := []contracts.RepoStatus{
		{Name: "demo", Path: "/workspaces/demo", Mode: contracts.RepoModeRW, Branch: "staging/feature-x"},
		{Name: "side-rw", Path: "/workspaces/side-rw", Mode: contracts.RepoModeRW, Branch: "main"},
	}
	inspectRepos := []contracts.RepoStatus{
		{Name: "demo", Path: "/workspaces/demo", Mode: contracts.RepoModeRW, Branch: "staging/feature-x", Dirty: false},
		{Name: "side-rw", Path: "/workspaces/side-rw", Mode: contracts.RepoModeRW, Branch: "main", Dirty: true, Untracked: 1},
	}

	t.Run("parked slot with clean main repo on base_ref and dirty secondary repo does not return ERR_DIRTY_WORKSPACE", func(t *testing.T) {
		stateDir := t.TempDir()
		projRoot := setupTestProject(t, t.TempDir(), stateDir)
		gitSpy := &baseRefSpyGitOps{setupRepos: setupRepos}
		mgr := lease.New(lease.Dependencies{
			StateDir:     stateDir,
			ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
			Scheduler:    &fakeScheduler{},
			Gateway:      &fakeGateway{},
			Devcontainer: &fakeDevcontainer{},
			GitOps:       gitSpy,
		})

		acq, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Project:   projRoot,
			Holder:    "team/chat-1",
			SessionID: "sess-1",
			SlotID:    "slot-sec-dirty-parked",
			BaseRef:   "staging/feature-x",
		})
		if err != nil {
			t.Fatalf("initial Acquire failed: %v", err)
		}
		if _, err := mgr.Park(ctx, contracts.ParkRequest{
			SlotID:    acq.SlotID,
			Holder:    "team/chat-1",
			SessionID: "sess-1",
		}); err != nil {
			t.Fatalf("Park failed: %v", err)
		}

		gitSpy.mu.Lock()
		gitSpy.inspectRepos = inspectRepos
		gitSpy.mu.Unlock()

		_, err = mgr.Acquire(ctx, contracts.AcquireRequest{
			Project:   projRoot,
			Holder:    "team/chat-1",
			SessionID: "sess-1",
			SlotID:    "slot-sec-dirty-parked",
			BaseRef:   "staging/feature-x",
		})
		if contracts.IsCode(err, contracts.ErrDirtyWorkspace) {
			t.Fatalf("expected secondary dirty repo not to trigger %s, got %v", contracts.ErrDirtyWorkspace, err)
		}
		if !contracts.IsCode(err, contracts.ErrSlotBusy) {
			t.Fatalf("expected %s for non-reusable explicit parked slot, got %v", contracts.ErrSlotBusy, err)
		}
		gitSpy.mu.Lock()
		resetCalls := gitSpy.resetCalls
		gitSpy.mu.Unlock()
		if resetCalls != 0 {
			t.Fatalf("expected ResetWarmSlot not to run on dirty secondary repo, got %d calls", resetCalls)
		}
	})

	t.Run("active slot with clean main repo on base_ref and dirty secondary repo does not return ERR_DIRTY_WORKSPACE", func(t *testing.T) {
		stateDir := t.TempDir()
		projRoot := setupTestProject(t, t.TempDir(), stateDir)
		gitSpy := &baseRefSpyGitOps{setupRepos: setupRepos}
		mgr := lease.New(lease.Dependencies{
			StateDir:     stateDir,
			ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
			Scheduler:    &fakeScheduler{},
			Gateway:      &fakeGateway{},
			Devcontainer: &fakeDevcontainer{},
			GitOps:       gitSpy,
		})

		if _, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Project:   projRoot,
			Holder:    "team/chat-1",
			SessionID: "sess-1",
			SlotID:    "slot-sec-dirty-active",
			BaseRef:   "staging/feature-x",
		}); err != nil {
			t.Fatalf("initial Acquire failed: %v", err)
		}

		gitSpy.mu.Lock()
		gitSpy.inspectRepos = inspectRepos
		gitSpy.mu.Unlock()

		_, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Project:   projRoot,
			Holder:    "team/chat-1",
			SessionID: "sess-1",
			SlotID:    "slot-sec-dirty-active",
			BaseRef:   "staging/feature-x",
		})
		if contracts.IsCode(err, contracts.ErrDirtyWorkspace) {
			t.Fatalf("expected secondary dirty repo not to trigger %s, got %v", contracts.ErrDirtyWorkspace, err)
		}
		if !contracts.IsCode(err, contracts.ErrSlotBusy) {
			t.Fatalf("expected %s for active explicit slot, got %v", contracts.ErrSlotBusy, err)
		}
	})
}
