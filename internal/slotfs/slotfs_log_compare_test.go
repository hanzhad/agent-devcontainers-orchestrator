package slotfs

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/project"
)

func runGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func initTestRepoWithCommits(t *testing.T, dir string) (sha1, sha2, sha3 string) {
	t.Helper()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")

	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "app.txt")
	runGit(t, dir, "commit", "-m", "chore: initial commit")
	sha1 = runGitOutput(t, dir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("v1\nv2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "app.txt")
	runGit(t, dir, "commit", "-m", "feat: add v2\n\nSecond line of commit body.")
	sha2 = runGitOutput(t, dir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "extra.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "extra.txt")
	runGit(t, dir, "commit", "-m", "feat: add extra file")
	sha3 = runGitOutput(t, dir, "rev-parse", "HEAD")

	return sha1, sha2, sha3
}

func TestRunOpOnRoot_Log(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	sha1, sha2, sha3 := initTestRepoWithCommits(t, root)

	// Without BaseRef: returns full HEAD history in chronological order.
	resp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:     contracts.FSOpLog,
		SlotID: "slot-1",
	}, nil)
	if err != nil {
		t.Fatalf("log without base_ref failed: %v", err)
	}
	if len(resp.Commits) != 3 {
		t.Fatalf("expected 3 commits, got %d: %+v", len(resp.Commits), resp.Commits)
	}
	if resp.Commits[0].SHA != sha1 || resp.Commits[1].SHA != sha2 || resp.Commits[2].SHA != sha3 {
		t.Fatalf("unexpected commit order: %+v", resp.Commits)
	}
	if len(resp.Commits[0].Parents) != 0 {
		t.Fatalf("expected root commit to have 0 parents, got %v", resp.Commits[0].Parents)
	}
	if len(resp.Commits[1].Parents) != 1 || resp.Commits[1].Parents[0] != sha1 {
		t.Fatalf("expected second commit parent %s, got %v", sha1, resp.Commits[1].Parents)
	}
	if len(resp.Commits[2].Parents) != 1 || resp.Commits[2].Parents[0] != sha2 {
		t.Fatalf("expected third commit parent %s, got %v", sha2, resp.Commits[2].Parents)
	}
	if resp.Commits[0].Message != "chore: initial commit" {
		t.Fatalf("unexpected first message: %q", resp.Commits[0].Message)
	}
	if resp.Commits[1].Message != "feat: add v2\n\nSecond line of commit body." {
		t.Fatalf("unexpected multiline message: %q", resp.Commits[1].Message)
	}
	if resp.Commits[2].Message != "feat: add extra file" {
		t.Fatalf("unexpected third message: %q", resp.Commits[2].Message)
	}

	// With BaseRef: returns base_ref..HEAD in chronological order.
	rangeResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpLog,
		SlotID:  "slot-1",
		BaseRef: sha1,
	}, nil)
	if err != nil {
		t.Fatalf("log with base_ref failed: %v", err)
	}
	if len(rangeResp.Commits) != 2 {
		t.Fatalf("expected 2 commits for %s..HEAD, got %d: %+v", sha1, len(rangeResp.Commits), rangeResp.Commits)
	}
	if rangeResp.Commits[0].SHA != sha2 || rangeResp.Commits[1].SHA != sha3 {
		t.Fatalf("unexpected range commit order: %+v", rangeResp.Commits)
	}
}

func TestRunOpOnRoot_CompareAndTruncation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	sha1, _, sha3 := initTestRepoWithCommits(t, root)

	resp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpCompare,
		SlotID:  "slot-1",
		BaseOID: sha1,
		HeadOID: sha3,
	}, nil)
	if err != nil {
		t.Fatalf("compare failed: %v", err)
	}
	if resp.Truncated {
		t.Fatalf("expected Truncated=false for small diff")
	}
	if !strings.Contains(resp.Diff, "+v2") || !strings.Contains(resp.Diff, "+hello world") {
		t.Fatalf("expected unified diff to contain added lines, got:\n%s", resp.Diff)
	}

	// Respect MaxBytes and set Truncated=true.
	const limit int64 = 32
	truncResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:       contracts.FSOpCompare,
		SlotID:   "slot-1",
		BaseOID:  sha1,
		HeadOID:  sha3,
		MaxBytes: limit,
	}, nil)
	if err != nil {
		t.Fatalf("compare with max_bytes failed: %v", err)
	}
	if !truncResp.Truncated {
		t.Fatalf("expected Truncated=true when diff exceeds max_bytes=%d", limit)
	}
	if int64(len(truncResp.Diff)) != limit {
		t.Fatalf("expected truncated diff length %d, got %d", limit, len(truncResp.Diff))
	}
}

func TestRunOpOnRoot_LogAndCompare_InvalidArgs(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	sha1, _, sha3 := initTestRepoWithCommits(t, root)

	invalidRefs := []struct {
		name string
		val  string
	}{
		{"leading dash", "-flag"},
		{"double dash", "--all"},
		{"space", "main branch"},
		{"tab", "main\tref"},
		{"newline", "main\nref"},
		{"nul", "main\x00ref"},
		{"control char", "main\x07ref"},
	}

	for _, tc := range invalidRefs {
		t.Run("log_base_ref_"+tc.name, func(t *testing.T) {
			_, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
				Op:      contracts.FSOpLog,
				SlotID:  "slot-1",
				BaseRef: tc.val,
			}, nil)
			if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("expected ERR_INVALID_ARGUMENT for base_ref=%q, got %v", tc.val, err)
			}
		})

		t.Run("compare_base_oid_"+tc.name, func(t *testing.T) {
			_, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
				Op:      contracts.FSOpCompare,
				SlotID:  "slot-1",
				BaseOID: tc.val,
				HeadOID: sha3,
			}, nil)
			if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("expected ERR_INVALID_ARGUMENT for base_oid=%q, got %v", tc.val, err)
			}
		})

		t.Run("compare_head_oid_"+tc.name, func(t *testing.T) {
			_, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
				Op:      contracts.FSOpCompare,
				SlotID:  "slot-1",
				BaseOID: sha1,
				HeadOID: tc.val,
			}, nil)
			if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("expected ERR_INVALID_ARGUMENT for head_oid=%q, got %v", tc.val, err)
			}
		})
	}

	// Empty BaseOID / HeadOID must fail with ErrInvalidArgument.
	for _, tc := range []struct {
		name    string
		baseOID string
		headOID string
	}{
		{"empty base_oid", "", sha3},
		{"empty head_oid", sha1, ""},
		{"both empty", "", ""},
	} {
		t.Run("compare_"+tc.name, func(t *testing.T) {
			_, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
				Op:      contracts.FSOpCompare,
				SlotID:  "slot-1",
				BaseOID: tc.baseOID,
				HeadOID: tc.headOID,
			}, nil)
			if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("expected ERR_INVALID_ARGUMENT for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestRunOpOnRoot_LogAndCompare_AllowedOnMainAndSubdir(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	sub := filepath.Join(root, "repo-sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	sha1, _, sha3 := initTestRepoWithCommits(t, sub)

	logResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:     contracts.FSOpLog,
		SlotID: "@main",
		Subdir: "repo-sub",
	}, nil)
	if err != nil {
		t.Fatalf("@main log failed: %v", err)
	}
	if len(logResp.Commits) != 3 {
		t.Fatalf("expected 3 commits on @main, got %d", len(logResp.Commits))
	}

	cmpResp, err := RunOpOnRoot(ctx, root, contracts.SlotFSRequest{
		Op:      contracts.FSOpCompare,
		SlotID:  "@main",
		Subdir:  "repo-sub",
		BaseOID: sha1,
		HeadOID: sha3,
	}, nil)
	if err != nil {
		t.Fatalf("@main compare failed: %v", err)
	}
	if !strings.Contains(cmpResp.Diff, "+hello world") {
		t.Fatalf("expected diff on @main, got:\n%s", cmpResp.Diff)
	}
}

func TestManagerExecute_LogAndCompare_ReadOnlyMainActiveAndParked(t *testing.T) {
	ctx := context.Background()
	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	projDir := filepath.Join(projectsRoot, "demo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sha1, _, sha3 := initTestRepoWithCommits(t, projDir)

	pm := project.NewManager(projectsRoot, stateDir)
	runner := &fakeRunner{workDir: projDir}
	leases := map[string]*contracts.LeaseRecord{
		"slot-active": {
			SlotID:          "slot-active",
			State:           contracts.SlotStateActive,
			WorkspaceVolume: "vol-slot-active",
		},
		"slot-parked": {
			SlotID:          "slot-parked",
			State:           contracts.SlotStateParked,
			WorkspaceVolume: "vol-slot-parked",
		},
	}

	mgr := New(Config{
		EngineImage:     "devcontainer-orchestrator:test",
		DockerBin:       "docker",
		ProjectsRoot:    projectsRoot,
		ProjectResolver: pm,
		Runner:          runner,
		LeaseLookup: func(slotID string) (*contracts.LeaseRecord, bool) {
			l, ok := leases[slotID]
			return l, ok
		},
	})

	if isMutatingOp(contracts.FSOpLog) || isMutatingOp(contracts.FSOpCompare) {
		t.Fatal("log and compare must not be mutating ops")
	}

	targets := []struct {
		name    string
		target  string
		project string
	}{
		{"main", "@main", projDir},
		{"active", "slot-active", ""},
		{"parked", "slot-parked", ""},
	}

	for _, tc := range targets {
		t.Run("log_"+tc.name, func(t *testing.T) {
			resp, err := mgr.Execute(ctx, contracts.SlotFSRequest{
				Op:      contracts.FSOpLog,
				SlotID:  tc.target,
				Project: tc.project,
			})
			if err != nil {
				t.Fatalf("log on %s failed: %v", tc.target, err)
			}
			if len(resp.Commits) != 3 {
				t.Fatalf("expected 3 commits on %s, got %d", tc.target, len(resp.Commits))
			}
			joined := strings.Join(runner.lastArgs, " ")
			if !strings.Contains(joined, "--network none") || !strings.Contains(joined, ":/workspaces:ro") {
				t.Fatalf("expected --network none and :ro mount for log on %s, got: %s", tc.target, joined)
			}
		})

		t.Run("compare_"+tc.name, func(t *testing.T) {
			resp, err := mgr.Execute(ctx, contracts.SlotFSRequest{
				Op:      contracts.FSOpCompare,
				SlotID:  tc.target,
				Project: tc.project,
				BaseOID: sha1,
				HeadOID: sha3,
			})
			if err != nil {
				t.Fatalf("compare on %s failed: %v", tc.target, err)
			}
			if !strings.Contains(resp.Diff, "+v2") {
				t.Fatalf("expected diff on %s, got:\n%s", tc.target, resp.Diff)
			}
			joined := strings.Join(runner.lastArgs, " ")
			if !strings.Contains(joined, "--network none") || !strings.Contains(joined, ":/workspaces:ro") {
				t.Fatalf("expected --network none and :ro mount for compare on %s, got: %s", tc.target, joined)
			}
		})
	}
}
