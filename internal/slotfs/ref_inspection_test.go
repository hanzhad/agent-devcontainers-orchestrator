package slotfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/project"
)

func runRefTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func setupMainAndStagingMirror(t *testing.T, projectsRoot string) (mirrorDir, mainSHA string, stagingReadme string) {
	t.Helper()
	bareDir := filepath.Join(t.TempDir(), "origin.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runRefTestGit(t, bareDir, "init", "--bare", "-b", "main")

	mirrorDir = filepath.Join(projectsRoot, "demo")
	if err := os.MkdirAll(mirrorDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runRefTestGit(t, mirrorDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(mirrorDir, "README.md"), []byte("main-line1\nmain-line2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runRefTestGit(t, mirrorDir, "add", "README.md")
	runRefTestGit(t, mirrorDir, "-c", "commit.gpgsign=false", "commit", "-m", "main initial")
	runRefTestGit(t, mirrorDir, "remote", "add", "origin", bareDir)
	runRefTestGit(t, mirrorDir, "push", "-u", "origin", "main")
	mainSHA = runRefTestGit(t, mirrorDir, "rev-parse", "HEAD")

	// Create and push staging/feature-x from a separate clone so mirror stays on main.
	pusherDir := filepath.Join(t.TempDir(), "pusher")
	runRefTestGit(t, filepath.Dir(pusherDir), "clone", bareDir, pusherDir)
	runRefTestGit(t, pusherDir, "checkout", "-b", "staging/feature-x")
	stagingReadme = "stage-line1\nstage-line2\nstage-line3\n"
	if err := os.WriteFile(filepath.Join(pusherDir, "README.md"), []byte(stagingReadme), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pusherDir, "staging"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pusherDir, "staging", "only.go"), []byte("package staging\n\nfunc Marker() string { return \"stage-token\" }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runRefTestGit(t, pusherDir, "add", "README.md", "staging/only.go")
	runRefTestGit(t, pusherDir, "-c", "commit.gpgsign=false", "commit", "-m", "staging feature")
	runRefTestGit(t, pusherDir, "push", "-u", "origin", "staging/feature-x")

	runRefTestGit(t, mirrorDir, "fetch", "origin")
	return mirrorDir, mainSHA, stagingReadme
}

func TestRunOpOnRoot_RefInspectionReadGlobGrepDiff(t *testing.T) {
	ctx := context.Background()
	projectsRoot := t.TempDir()
	mirrorDir, mainSHA, stagingReadme := setupMainAndStagingMirror(t, projectsRoot)
	wantHashBytes := sha256.Sum256([]byte(stagingReadme))
	wantSHA256 := hex.EncodeToString(wantHashBytes[:])

	t.Run("read full file and line slice with exact full-file sha256", func(t *testing.T) {
		fullResp, err := RunOpOnRoot(ctx, mirrorDir, contracts.SlotFSRequest{
			Op:     contracts.FSOpRead,
			SlotID: "@main",
			Path:   "README.md",
			Ref:    "staging/feature-x",
		}, nil)
		if err != nil {
			t.Fatalf("read with ref failed: %v", err)
		}
		if fullResp.Content != stagingReadme {
			t.Fatalf("content = %q, want %q", fullResp.Content, stagingReadme)
		}
		if fullResp.SHA256 != wantSHA256 {
			t.Fatalf("sha256 = %q, want %q", fullResp.SHA256, wantSHA256)
		}

		sliceResp, err := RunOpOnRoot(ctx, mirrorDir, contracts.SlotFSRequest{
			Op:        contracts.FSOpRead,
			SlotID:    "@main",
			Path:      "README.md",
			Ref:       "staging/feature-x",
			StartLine: 2,
			EndLine:   3,
		}, nil)
		if err != nil {
			t.Fatalf("sliced read with ref failed: %v", err)
		}
		if sliceResp.Content != "stage-line2\nstage-line3" {
			t.Fatalf("sliced content = %q, want %q", sliceResp.Content, "stage-line2\nstage-line3")
		}
		if sliceResp.SHA256 != wantSHA256 {
			t.Fatalf("sliced sha256 = %q, want full-file sha256 %q", sliceResp.SHA256, wantSHA256)
		}
	})

	t.Run("glob finds branch-only files", func(t *testing.T) {
		resp, err := RunOpOnRoot(ctx, mirrorDir, contracts.SlotFSRequest{
			Op:      contracts.FSOpGlob,
			SlotID:  "@main",
			Pattern: "**/*.go",
			Ref:     "staging/feature-x",
		}, nil)
		if err != nil {
			t.Fatalf("glob with ref failed: %v", err)
		}
		if len(resp.Matches) != 1 || resp.Matches[0] != "staging/only.go" {
			t.Fatalf("glob matches = %v, want [staging/only.go]", resp.Matches)
		}
	})

	t.Run("grep searches branch contents", func(t *testing.T) {
		resp, err := RunOpOnRoot(ctx, mirrorDir, contracts.SlotFSRequest{
			Op:      contracts.FSOpGrep,
			SlotID:  "@main",
			Pattern: "stage-token",
			Ref:     "staging/feature-x",
		}, nil)
		if err != nil {
			t.Fatalf("grep with ref failed: %v", err)
		}
		if len(resp.Matches) != 1 || !strings.Contains(resp.Matches[0], "staging/only.go:3:") {
			t.Fatalf("grep matches = %v, want match in staging/only.go:3", resp.Matches)
		}
	})

	t.Run("diff inspects branch changes", func(t *testing.T) {
		resp, err := RunOpOnRoot(ctx, mirrorDir, contracts.SlotFSRequest{
			Op:     contracts.FSOpDiff,
			SlotID: "@main",
			Ref:    "staging/feature-x",
		}, nil)
		if err != nil {
			t.Fatalf("diff with ref failed: %v", err)
		}
		if !strings.Contains(resp.Diff, "stage-line1") || !strings.Contains(resp.Diff, "staging/only.go") {
			t.Fatalf("diff with ref missing expected staging changes:\n%s", resp.Diff)
		}
	})

	t.Run("omitted ref preserves backward-compatible @main behavior", func(t *testing.T) {
		resp, err := RunOpOnRoot(ctx, mirrorDir, contracts.SlotFSRequest{
			Op:     contracts.FSOpRead,
			SlotID: "@main",
			Path:   "README.md",
		}, nil)
		if err != nil {
			t.Fatalf("@main read without ref failed: %v", err)
		}
		if resp.Content != "main-line1\nmain-line2\n" {
			t.Fatalf("@main content = %q, want main content", resp.Content)
		}
	})

	t.Run("error cases: missing ref, malformed ref, non-@main slot with ref", func(t *testing.T) {
		_, err := RunOpOnRoot(ctx, mirrorDir, contracts.SlotFSRequest{
			Op:     contracts.FSOpRead,
			SlotID: "@main",
			Path:   "README.md",
			Ref:    "staging/does-not-exist",
		}, nil)
		if !contracts.IsCode(err, contracts.ErrRefNotFound) {
			t.Fatalf("missing ref: expected %s, got %v", contracts.ErrRefNotFound, err)
		}

		for _, bad := range []string{"--upload-pack=evil", "../main", "bad ref"} {
			_, err := RunOpOnRoot(ctx, mirrorDir, contracts.SlotFSRequest{
				Op:     contracts.FSOpRead,
				SlotID: "@main",
				Path:   "README.md",
				Ref:    bad,
			}, nil)
			if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("malformed ref %q: expected %s, got %v", bad, contracts.ErrInvalidArgument, err)
			}
		}

		_, err = RunOpOnRoot(ctx, mirrorDir, contracts.SlotFSRequest{
			Op:     contracts.FSOpRead,
			SlotID: "slot-active",
			Path:   "README.md",
			Ref:    "staging/feature-x",
		}, nil)
		if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("non-@main slot with ref: expected %s, got %v", contracts.ErrInvalidArgument, err)
		}
	})

	// Mirror HEAD branch and commit must never be mutated by ref inspection.
	if branch := runRefTestGit(t, mirrorDir, "symbolic-ref", "--short", "HEAD"); branch != "main" {
		t.Fatalf("mirror HEAD branch mutated to %q, want main", branch)
	}
	if head := runRefTestGit(t, mirrorDir, "rev-parse", "HEAD"); head != mainSHA {
		t.Fatalf("mirror HEAD mutated to %s, want %s", head, mainSHA)
	}
}

func TestManagerExecute_RefInspectionPreservesNetworkNoneAndROMount(t *testing.T) {
	ctx := context.Background()
	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	mirrorDir, mainSHA, stagingReadme := setupMainAndStagingMirror(t, projectsRoot)

	pm := project.NewManager(projectsRoot, stateDir)
	runner := &fakeRunner{workDir: mirrorDir}
	mgr := New(Config{
		EngineImage:     "devcontainer-orchestrator:test",
		DockerBin:       "docker",
		ProjectsRoot:    projectsRoot,
		ProjectResolver: pm,
		Runner:          runner,
		LeaseLookup: func(slotID string) (*contracts.LeaseRecord, bool) {
			if slotID == "slot-active" {
				return &contracts.LeaseRecord{
					SlotID:          "slot-active",
					State:           contracts.SlotStateActive,
					WorkspaceVolume: "vol-slot-active",
				}, true
			}
			return nil, false
		},
	})

	resp, err := mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:      contracts.FSOpRead,
		SlotID:  "@main",
		Project: mirrorDir,
		Path:    "README.md",
		Ref:     "staging/feature-x",
	})
	if err != nil {
		t.Fatalf("Manager.Execute with ref failed: %v", err)
	}
	if resp.Content != stagingReadme {
		t.Fatalf("Manager.Execute content = %q, want %q", resp.Content, stagingReadme)
	}
	joinedArgs := strings.Join(runner.lastArgs, " ")
	if !strings.Contains(joinedArgs, "--network none") || !strings.Contains(joinedArgs, ":/workspaces:ro") {
		t.Fatalf("expected --network none and :ro mount in docker args, got: %s", joinedArgs)
	}

	// Non-@main slot with Ref must be rejected with ERR_INVALID_ARGUMENT.
	_, err = mgr.Execute(ctx, contracts.SlotFSRequest{
		Op:     contracts.FSOpRead,
		SlotID: "slot-active",
		Path:   "README.md",
		Ref:    "staging/feature-x",
	})
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("Manager.Execute non-@main with ref: expected %s, got %v", contracts.ErrInvalidArgument, err)
	}

	if branch := runRefTestGit(t, mirrorDir, "symbolic-ref", "--short", "HEAD"); branch != "main" {
		t.Fatalf("mirror branch mutated to %q, want main", branch)
	}
	if head := runRefTestGit(t, mirrorDir, "rev-parse", "HEAD"); head != mainSHA {
		t.Fatalf("mirror HEAD mutated to %s, want %s", head, mainSHA)
	}
}
