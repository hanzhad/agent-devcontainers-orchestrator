package lease_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/lease"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/project"
)

type baseRefSpyGitOps struct {
	mu           sync.Mutex
	setupBaseRef string
	resetBaseRef string
	resetCalls   int
	setupErr     error
	inspectRepos []contracts.RepoStatus
	setupRepos   []contracts.RepoStatus
}

func (s *baseRefSpyGitOps) SetupSlotRepos(ctx context.Context, _ string, _ string, _ []contracts.AdditionalRepoSpec, _ string) ([]contracts.RepoStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setupBaseRef = contracts.BaseRefFromContext(ctx)
	if s.setupErr != nil {
		return nil, s.setupErr
	}
	if len(s.setupRepos) > 0 {
		return append([]contracts.RepoStatus(nil), s.setupRepos...), nil
	}
	branch := s.setupBaseRef
	if branch == "" {
		branch = "main"
	}
	return []contracts.RepoStatus{
		{Name: "demo", Path: "/workspaces/demo", Mode: contracts.RepoModeRW, Branch: branch},
	}, nil
}

func (s *baseRefSpyGitOps) InspectSlotRepos(_ context.Context, _ string, repos []contracts.RepoStatus, _ string) ([]contracts.RepoStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.inspectRepos) > 0 {
		return append([]contracts.RepoStatus(nil), s.inspectRepos...), nil
	}
	return repos, nil
}

func (s *baseRefSpyGitOps) ResetWarmSlot(ctx context.Context, _ string, _ []contracts.RepoStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetCalls++
	s.resetBaseRef = contracts.BaseRefFromContext(ctx)
	return nil
}

func (s *baseRefSpyGitOps) VerifyDelivered(_ context.Context, _ string, repos []contracts.RepoStatus, _ string) (bool, []contracts.RepoStatus, error) {
	return true, repos, nil
}

func TestAcquire_BaseRefValidationForwardingAndRefNotFoundCleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("rejects malformed BaseRef with ERR_INVALID_ARGUMENT", func(t *testing.T) {
		stateDir := t.TempDir()
		projRoot := setupTestProject(t, t.TempDir(), stateDir)
		gitSpy := &baseRefSpyGitOps{}
		mgr := lease.New(lease.Dependencies{
			StateDir:     stateDir,
			ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
			Scheduler:    &fakeScheduler{},
			Gateway:      &fakeGateway{},
			Devcontainer: &fakeDevcontainer{},
			GitOps:       gitSpy,
		})

		for _, bad := range []string{"--upload-pack=evil", "../main", "bad ref"} {
			_, err := mgr.Acquire(ctx, contracts.AcquireRequest{
				Project:   projRoot,
				Holder:    "team/chat-1",
				SessionID: "sess-1",
				BaseRef:   bad,
			})
			if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("Acquire(BaseRef=%q): expected %s, got %v", bad, contracts.ErrInvalidArgument, err)
			}
		}
	})

	t.Run("forwards BaseRef via context to GitOps.SetupSlotRepos", func(t *testing.T) {
		stateDir := t.TempDir()
		projRoot := setupTestProject(t, t.TempDir(), stateDir)
		gitSpy := &baseRefSpyGitOps{}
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
			SlotID:    "slot-br-1",
			BaseRef:   "staging/feature-x",
		})
		if err != nil {
			t.Fatalf("Acquire with BaseRef failed: %v", err)
		}
		if acq.SlotID != "slot-br-1" {
			t.Fatalf("SlotID = %q, want slot-br-1", acq.SlotID)
		}
		gitSpy.mu.Lock()
		gotBaseRef := gitSpy.setupBaseRef
		gitSpy.mu.Unlock()
		if gotBaseRef != "staging/feature-x" {
			t.Fatalf("SetupSlotRepos ctx BaseRef = %q, want %q", gotBaseRef, "staging/feature-x")
		}
	})

	t.Run("missing remote ref returns ERR_REF_NOT_FOUND without leaking slot", func(t *testing.T) {
		stateDir := t.TempDir()
		projRoot := setupTestProject(t, t.TempDir(), stateDir)
		gitSpy := &baseRefSpyGitOps{
			setupErr: contracts.NewError(contracts.ErrRefNotFound, "remote branch staging/missing not found"),
		}
		mgr := lease.New(lease.Dependencies{
			StateDir:     stateDir,
			ProjectMgr:   project.NewManager(filepath.Dir(projRoot), stateDir),
			Scheduler:    &fakeScheduler{},
			Gateway:      &fakeGateway{},
			Devcontainer: &fakeDevcontainer{},
			GitOps:       gitSpy,
		})

		_, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Project:   projRoot,
			Holder:    "team/chat-1",
			SessionID: "sess-1",
			SlotID:    "slot-missing-ref",
			BaseRef:   "staging/missing",
		})
		if !contracts.IsCode(err, contracts.ErrRefNotFound) {
			t.Fatalf("Acquire missing ref: expected %s, got %v", contracts.ErrRefNotFound, err)
		}

		chk, err := mgr.LeaseCheck(ctx, contracts.LeaseCheckRequest{SlotID: "slot-missing-ref", SessionID: "sess-1"})
		if err != nil {
			t.Fatalf("LeaseCheck failed: %v", err)
		}
		if chk.Valid {
			t.Fatalf("expected failed Acquire not to leave an active lease, got %+v", chk)
		}
		if _, statErr := os.Stat(filepath.Join(stateDir, "leases", "slot-missing-ref.json")); !os.IsNotExist(statErr) {
			t.Fatalf("expected lease file cleaned up on ERR_REF_NOT_FOUND, stat err=%v", statErr)
		}
	})
}

func TestAcquire_ConflictingBaseRefOnDirtyActiveOrParkedSlotReturnsErrDirtyWorkspace(t *testing.T) {
	ctx := context.Background()

	t.Run("dirty parked slot with conflicting BaseRef fails with ERR_DIRTY_WORKSPACE without discarding work", func(t *testing.T) {
		stateDir := t.TempDir()
		projRoot := setupTestProject(t, t.TempDir(), stateDir)
		gitSpy := &baseRefSpyGitOps{
			setupRepos: []contracts.RepoStatus{
				{Name: "demo", Path: "/workspaces/demo", Mode: contracts.RepoModeRW, Branch: "main"},
			},
		}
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
			SlotID:    "slot-dirty-parked",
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

		// Simulate uncommitted work in the parked slot.
		gitSpy.mu.Lock()
		gitSpy.inspectRepos = []contracts.RepoStatus{
			{Name: "demo", Path: "/workspaces/demo", Mode: contracts.RepoModeRW, Branch: "main", Dirty: true, Untracked: 1},
		}
		gitSpy.mu.Unlock()

		_, err = mgr.Acquire(ctx, contracts.AcquireRequest{
			Project:   projRoot,
			Holder:    "team/chat-1",
			SessionID: "sess-1",
			SlotID:    "slot-dirty-parked",
			BaseRef:   "staging/feature-x",
		})
		if !contracts.IsCode(err, contracts.ErrDirtyWorkspace) {
			t.Fatalf("Acquire dirty parked slot with conflicting BaseRef: expected %s, got %v", contracts.ErrDirtyWorkspace, err)
		}
		gitSpy.mu.Lock()
		resetCalls := gitSpy.resetCalls
		gitSpy.mu.Unlock()
		if resetCalls != 0 {
			t.Fatalf("expected ResetWarmSlot not to discard dirty work, got %d calls", resetCalls)
		}
	})

	t.Run("dirty active slot with conflicting BaseRef fails with ERR_DIRTY_WORKSPACE without discarding work", func(t *testing.T) {
		stateDir := t.TempDir()
		projRoot := setupTestProject(t, t.TempDir(), stateDir)
		gitSpy := &baseRefSpyGitOps{
			setupRepos: []contracts.RepoStatus{
				{Name: "demo", Path: "/workspaces/demo", Mode: contracts.RepoModeRW, Branch: "main"},
			},
		}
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
			SlotID:    "slot-dirty-active",
		}); err != nil {
			t.Fatalf("initial Acquire failed: %v", err)
		}

		// Simulate uncommitted work in the active slot.
		gitSpy.mu.Lock()
		gitSpy.inspectRepos = []contracts.RepoStatus{
			{Name: "demo", Path: "/workspaces/demo", Mode: contracts.RepoModeRW, Branch: "main", Dirty: true},
		}
		gitSpy.mu.Unlock()

		_, err := mgr.Acquire(ctx, contracts.AcquireRequest{
			Project:   projRoot,
			Holder:    "team/chat-1",
			SessionID: "sess-1",
			SlotID:    "slot-dirty-active",
			BaseRef:   "staging/feature-x",
		})
		if !contracts.IsCode(err, contracts.ErrDirtyWorkspace) {
			t.Fatalf("Acquire dirty active slot with conflicting BaseRef: expected %s, got %v", contracts.ErrDirtyWorkspace, err)
		}
		gitSpy.mu.Lock()
		resetCalls := gitSpy.resetCalls
		gitSpy.mu.Unlock()
		if resetCalls != 0 {
			t.Fatalf("expected ResetWarmSlot not to discard dirty work, got %d calls", resetCalls)
		}
	})
}
