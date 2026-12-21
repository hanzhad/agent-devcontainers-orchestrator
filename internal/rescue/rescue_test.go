package rescue_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/auth"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/rescue"
)

type slotSim struct {
	root string
	home string
}

func newSlotSim(t *testing.T) *slotSim {
	t.Helper()
	return &slotSim{
		root: filepath.Join(t.TempDir(), "workspaces"),
		home: t.TempDir(),
	}
}

func (s *slotSim) run(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (string, string, error) {
	if name == "docker" && len(args) >= 2 && args[0] == "ps" {
		return "ctr-rescue-1\n", "", nil
	}
	if name == "docker" {
		var execEnv []string
		var script string
		for i := 0; i < len(args); i++ {
			if args[i] == "-e" && i+1 < len(args) {
				execEnv = append(execEnv, args[i+1])
				i++
				continue
			}
			if args[i] == "-c" && i+1 < len(args) {
				script = args[i+1]
				break
			}
		}
		rewritten := strings.ReplaceAll(script, "/workspaces", s.root)
		rewritten = strings.ReplaceAll(rewritten, "/tmp/.ado_restore.bundle", filepath.Join(s.home, ".ado_restore.bundle"))
		rewritten = strings.ReplaceAll(rewritten, "/tmp/.ado_restore.patch", filepath.Join(s.home, ".ado_restore.patch"))
		cmd := exec.CommandContext(ctx, "sh", "-c", rewritten)
		cmd.Env = append(os.Environ(), "HOME="+s.home)
		cmd.Env = append(cmd.Env, env...)
		cmd.Env = append(cmd.Env, execEnv...)
		if stdin != nil {
			cmd.Stdin = bytes.NewReader(stdin)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		return outBuf.String(), errBuf.String(), err
	}

	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), env...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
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

func buildTarBytes(t *testing.T, entries []struct {
	hdr  tar.Header
	body string
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if h.Typeflag == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatalf("write tar body: %v", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	return buf.Bytes()
}

func TestArchiveInspectAnnotateRestoreAndRollback(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	sim := newSlotSim(t)

	repoDir := filepath.Join(sim.root, "app")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("v1\n"), 0o644)
	runGit(t, repoDir, "add", "tracked.txt")
	runGit(t, repoDir, "commit", "-m", "base")
	baseSHA := runGit(t, repoDir, "rev-parse", "HEAD")

	// Create unpushed branch commit + unstaged modification + untracked file.
	runGit(t, repoDir, "checkout", "-b", "feat/rescue")
	_ = os.WriteFile(filepath.Join(repoDir, "committed.txt"), []byte("in-bundle\n"), 0o644)
	runGit(t, repoDir, "add", "committed.txt")
	runGit(t, repoDir, "commit", "-m", "wip commit")
	_ = os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("v2-dirty\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "untracked.txt"), []byte("brand-new\n"), 0o644)

	mgr := rescue.New(rescue.Config{
		StateDir: stateDir,
		Runner:   sim.run,
	})

	lease := &contracts.LeaseRecord{
		SlotID:       "slot-abc",
		ProjectKey:   "key12345",
		ProjectLabel: "app",
		MainRepoName: "app",
		Holder:       "chat-1",
		Repos: []contracts.RepoStatus{{
			Name:   "app",
			Path:   "/workspaces/app",
			Mode:   contracts.RepoModeRW,
			Branch: "feat/rescue",
		}},
	}

	meta, err := mgr.ArchiveSlot(ctx, lease)
	if err != nil {
		t.Fatalf("ArchiveSlot failed: %v", err)
	}
	if meta.ArchiveID == "" || meta.BundleSHA256 == "" {
		t.Fatalf("incomplete RescueMetadata: %+v", meta)
	}

	// Inspect & Annotate & List.
	insp, err := mgr.Inspect(ctx, meta.ArchiveID)
	if err != nil {
		t.Fatalf("Inspect failed: %v", err)
	}
	if !strings.Contains(insp.Patch, "v2-dirty") || len(insp.NewFiles) != 1 || insp.NewFiles[0] != "untracked.txt" {
		t.Fatalf("unexpected inspect output: %+v", insp)
	}

	annotated, err := mgr.Annotate(ctx, contracts.RescueAnnotateRequest{
		ArchiveID: meta.ArchiveID,
		Author:    "external-llm",
		Note:      "Needs rebase onto main",
	})
	if err != nil || len(annotated.Annotations) != 1 {
		t.Fatalf("Annotate failed: %v %+v", err, annotated)
	}

	listed, err := mgr.List(ctx, "key12345")
	if err != nil || len(listed) != 1 {
		t.Fatalf("List failed: %v %d", err, len(listed))
	}

	// Restore into a fresh slot containing only the base commit.
	sim2 := newSlotSim(t)
	repo2 := filepath.Join(sim2.root, "app")
	_ = os.MkdirAll(repo2, 0o755)
	runGit(t, repo2, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo2, "tracked.txt"), []byte("v1\n"), 0o644)
	runGit(t, repo2, "add", "tracked.txt")
	runGit(t, repo2, "commit", "-m", "base")

	mgr2 := rescue.New(rescue.Config{StateDir: stateDir, Runner: sim2.run})
	if _, err := mgr2.RestoreArchive(ctx, meta.ArchiveID, "slot-new", ""); err != nil {
		t.Fatalf("RestoreArchive failed: %v", err)
	}

	gotTracked, _ := os.ReadFile(filepath.Join(repo2, "tracked.txt"))
	gotUntracked, _ := os.ReadFile(filepath.Join(repo2, "untracked.txt"))
	gotCommitted, _ := os.ReadFile(filepath.Join(repo2, "committed.txt"))
	if string(gotTracked) != "v2-dirty\n" || string(gotUntracked) != "brand-new\n" || string(gotCommitted) != "in-bundle\n" {
		t.Fatalf("restored files mismatch: tracked=%q untracked=%q committed=%q", gotTracked, gotUntracked, gotCommitted)
	}

	// Atomic rollback test: corrupt changes.patch so git apply fails, verify HEAD rolls back to baseSHA.
	sim3 := newSlotSim(t)
	repo3 := filepath.Join(sim3.root, "app")
	_ = os.MkdirAll(repo3, 0o755)
	runGit(t, repo3, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo3, "tracked.txt"), []byte("v1\n"), 0o644)
	runGit(t, repo3, "add", "tracked.txt")
	runGit(t, repo3, "commit", "-m", "base")
	preRollbackSHA := runGit(t, repo3, "rev-parse", "HEAD")
	_ = baseSHA

	patchPath := filepath.Join(stateDir, "rescue", meta.ArchiveID, "changes.patch")
	_ = os.WriteFile(patchPath, []byte("invalid corrupt patch content\n"), 0o600)

	mgr3 := rescue.New(rescue.Config{StateDir: stateDir, Runner: sim3.run})
	if _, err := mgr3.RestoreArchive(ctx, meta.ArchiveID, "slot-rb", ""); err == nil {
		t.Fatal("expected RestoreArchive to fail on corrupt patch")
	}
	if curSHA := runGit(t, repo3, "rev-parse", "HEAD"); curSHA != preRollbackSHA {
		t.Fatalf("atomic rollback failed: HEAD=%s, want %s", curSHA, preRollbackSHA)
	}
	if _, err := os.Stat(filepath.Join(repo3, "untracked.txt")); !os.IsNotExist(err) {
		t.Fatal("untracked.txt should not exist after rollback")
	}

	// Purge removes archive.
	if err := mgr.Purge(ctx, contracts.RescuePurgeRequest{ArchiveID: meta.ArchiveID}); err != nil {
		t.Fatalf("Purge failed: %v", err)
	}
	listedAfter, _ := mgr.List(ctx, "")
	if len(listedAfter) != 0 {
		t.Fatalf("expected 0 archives after Purge, got %d", len(listedAfter))
	}
}

func TestRestoreArchiveRejectsMaliciousTarEntries(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		hdr  tar.Header
	}{
		{
			name: "dotdot traversal",
			hdr:  tar.Header{Name: "../../etc/passwd", Typeflag: tar.TypeReg},
		},
		{
			name: "absolute path",
			hdr:  tar.Header{Name: "/etc/shadow", Typeflag: tar.TypeReg},
		},
		{
			name: "symlink",
			hdr:  tar.Header{Name: "escape-link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		},
		{
			name: "hardlink",
			hdr:  tar.Header{Name: "hard-link", Typeflag: tar.TypeLink, Linkname: "/etc/passwd"},
		},
		{
			name: "char device",
			hdr:  tar.Header{Name: "devnode", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3},
		},
		{
			name: "block device",
			hdr:  tar.Header{Name: "blknode", Typeflag: tar.TypeBlock, Devmajor: 8, Devminor: 0},
		},
		{
			name: "fifo",
			hdr:  tar.Header{Name: "pipe", Typeflag: tar.TypeFifo},
		},
		{
			name: "git internal hook",
			hdr:  tar.Header{Name: ".git/hooks/post-checkout", Typeflag: tar.TypeReg},
		},
		{
			name: "nested git internal config",
			hdr:  tar.Header{Name: "sub/.git/config", Typeflag: tar.TypeReg},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			archiveID := "20261215T000000-slot1-abcd"
			archiveDir := filepath.Join(stateDir, "rescue", archiveID)
			if err := os.MkdirAll(archiveDir, 0o700); err != nil {
				t.Fatal(err)
			}
			metaJSON := `{"archive_id":"` + archiveID + `","slot_id":"slot1","project_key":"k1","project_label":"app","main_repo_name":"app","created_at":"2026-12-15T00:00:00Z"}`
			_ = os.WriteFile(filepath.Join(archiveDir, "meta.json"), []byte(metaJSON), 0o600)
			tarBytes := buildTarBytes(t, []struct {
				hdr  tar.Header
				body string
			}{{hdr: tc.hdr, body: "evil"}})
			_ = os.WriteFile(filepath.Join(archiveDir, "new-files.tar"), tarBytes, 0o600)

			runnerCalled := false
			mgr := rescue.New(rescue.Config{
				StateDir: stateDir,
				Runner: func(_ context.Context, _ string, _ []string, _ []byte, _ string, _ ...string) (string, string, error) {
					runnerCalled = true
					return "", "", nil
				},
			})

			_, err := mgr.RestoreArchive(ctx, archiveID, "slot1", "")
			if err == nil {
				t.Fatalf("expected error rejecting malicious tar entry %q", tc.name)
			}
			if runnerCalled {
				t.Fatalf("runner must NOT be invoked when tar validation fails for %q", tc.name)
			}
		})
	}
}

type fakeGitOpsDelivered struct {
	calls   int
	lastTok string
	deliver bool
}

func (f *fakeGitOpsDelivered) SetupSlotRepos(context.Context, string, string, []contracts.AdditionalRepoSpec, string) ([]contracts.RepoStatus, error) {
	return nil, nil
}
func (f *fakeGitOpsDelivered) InspectSlotRepos(context.Context, string, []contracts.RepoStatus, string) ([]contracts.RepoStatus, error) {
	return nil, nil
}
func (f *fakeGitOpsDelivered) ResetWarmSlot(context.Context, string, []contracts.RepoStatus) error {
	return nil
}
func (f *fakeGitOpsDelivered) VerifyDelivered(_ context.Context, _ string, repos []contracts.RepoStatus, token string) (bool, []contracts.RepoStatus, error) {
	f.calls++
	f.lastTok = token
	return f.deliver, repos, nil
}

func TestRunSlowCleanSkipsLockedRAMWithoutFallbackOrDelete(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()

	bareDir := filepath.Join(t.TempDir(), "origin.git")
	_ = os.MkdirAll(bareDir, 0o755)
	runGit(t, bareDir, "init", "--bare", "-b", "main")

	projRoot := filepath.Join(t.TempDir(), "app")
	_ = os.MkdirAll(projRoot, 0o755)
	runGit(t, projRoot, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(projRoot, "a.txt"), []byte("hello\n"), 0o644)
	runGit(t, projRoot, "add", "a.txt")
	runGit(t, projRoot, "commit", "-m", "initial")
	runGit(t, projRoot, "remote", "add", "origin", bareDir)
	runGit(t, projRoot, "push", "-u", "origin", "main")
	headSHA := runGit(t, projRoot, "rev-parse", "HEAD")

	authMgr := auth.New(auth.Config{StateDir: stateDir, RuntimeDir: t.TempDir()})
	fakeGit := &fakeGitOpsDelivered{deliver: true}

	archiveID := "20261215T010000-slot1-1111"
	archiveDir := filepath.Join(stateDir, "rescue", archiveID)
	_ = os.MkdirAll(archiveDir, 0o700)
	metaJSON := `{"archive_id":"` + archiveID + `","slot_id":"slot1","project_key":"proj1111","project_label":"app","repo_root":` + `"` + filepath.ToSlash(projRoot) + `"` + `,"main_repo_name":"app","created_at":"` + time.Now().UTC().Format(time.RFC3339) + `","profile":{"version":1,"auth":"token","git_user_name":"Alice","git_user_email":"1+alice@users.noreply.github.com","secret_source":"ram","secret_key":"proj1111","signing_source":"ram","signing_key":"proj1111"},"repos":[{"name":"app","path":"/workspaces/app","mode":"rw","branch":"main","head_sha":"` + headSHA + `","has_remote":true,"remote_url":` + `"` + filepath.ToSlash(bareDir) + `"` + `}]}`
	_ = os.WriteFile(filepath.Join(archiveDir, "meta.json"), []byte(metaJSON), 0o600)

	var seenDockerCalls int
	var seenTokenEnv bool
	mgr := rescue.New(rescue.Config{
		StateDir: stateDir,
		Auth:     authMgr,
		GitOps:   fakeGit,
		Runner: func(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (string, string, error) {
			if name == "docker" {
				seenDockerCalls++
				t.Fatalf("RunSlowClean must NOT invoke docker (unexpected %v)", args)
			}
			for _, kv := range env {
				if strings.HasPrefix(kv, "GIT_CONFIG_VALUE_0=Authorization: Basic ") {
					seenTokenEnv = true
				}
			}
			cmd := exec.CommandContext(ctx, name, args...)
			if dir != "" {
				cmd.Dir = dir
			}
			cmd.Env = append(os.Environ(), env...)
			out, err := cmd.CombinedOutput()
			return string(out), "", err
		},
	})

	// 1. RAM is locked -> must skip without calling gitops/docker and without deleting archive.
	cleaned, err := mgr.RunSlowClean(ctx)
	if err != nil {
		t.Fatalf("RunSlowClean returned error: %v", err)
	}
	if cleaned != 0 || fakeGit.calls != 0 || seenTokenEnv {
		t.Fatalf("expected locked RAM project to be skipped (cleaned=%d calls=%d seenTok=%v)", cleaned, fakeGit.calls, seenTokenEnv)
	}
	if _, err := os.Stat(archiveDir); err != nil {
		t.Fatalf("archive must NOT be deleted when RAM is locked: %v", err)
	}

	// 2. Unlock RAM -> SlowClean verifies delivery on host using project's own token and removes archive without calling docker or slot-scoped gitops.VerifyDelivered.
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "proj1111", "ghp_ProjectOwnedRAMToken777"); err != nil {
		t.Fatalf("UnlockRAM failed: %v", err)
	}
	cleaned, err = mgr.RunSlowClean(ctx)
	if err != nil {
		t.Fatalf("RunSlowClean after unlock failed: %v", err)
	}
	if cleaned != 1 || fakeGit.calls != 0 || !seenTokenEnv || seenDockerCalls != 0 {
		t.Fatalf("expected 1 cleaned on host with project token (no slot gitops/docker), got cleaned=%d gitopsCalls=%d seenTok=%v dockerCalls=%d", cleaned, fakeGit.calls, seenTokenEnv, seenDockerCalls)
	}
	if _, err := os.Stat(archiveDir); !os.IsNotExist(err) {
		t.Fatalf("expected archive directory to be removed after verified delivery")
	}
}

func TestRescueSkipsGatewayContainerWithoutNegatedLabelFilter(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	var execTargets []string

	mgr := rescue.New(rescue.Config{
		StateDir: stateDir,
		Runner: func(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (string, string, error) {
			for _, a := range args {
				if strings.Contains(a, "label!") {
					t.Fatalf("negated label filter %q is unsupported in Docker Engine 29", a)
				}
			}
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				return "gw-rescue\tgateway\nctr-slot-rescue\t\n", "", nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "exec" {
				for i := 1; i < len(args); i++ {
					if args[i] == "sh" && i > 1 {
						execTargets = append(execTargets, args[i-1])
						break
					}
				}
				return "", "", nil
			}
			return "", "", nil
		},
	})

	meta, err := mgr.ArchiveSlot(ctx, &contracts.LeaseRecord{
		SlotID:       "slot-gw-test",
		ProjectKey:   "k1",
		ProjectLabel: "app",
		MainRepoName: "app",
		Repos:        []contracts.RepoStatus{{Name: "app", Path: "/workspaces/app", Mode: contracts.RepoModeRW}},
	})
	if err != nil {
		t.Fatalf("ArchiveSlot failed: %v", err)
	}
	if meta.ArchiveID == "" || len(execTargets) == 0 {
		t.Fatalf("expected archive and exec targets, got meta=%+v targets=%v", meta, execTargets)
	}
	for _, tgt := range execTargets {
		if tgt != "ctr-slot-rescue" {
			t.Fatalf("expected all exec targets to be ctr-slot-rescue (not gateway), got %v", execTargets)
		}
	}
}

func TestRescuePassesSafeDirectory(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	sim := newSlotSim(t)

	repoDir := filepath.Join(sim.root, "app")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("v1\n"), 0o644)
	runGit(t, repoDir, "add", "tracked.txt")
	runGit(t, repoDir, "commit", "-m", "base")
	_ = os.WriteFile(filepath.Join(repoDir, "tracked.txt"), []byte("v2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "new.txt"), []byte("new\n"), 0o644)

	var dockerScripts []string
	mgr := rescue.New(rescue.Config{
		StateDir: stateDir,
		Runner: func(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (string, string, error) {
			if name == "docker" {
				for i := 0; i+1 < len(args); i++ {
					if args[i] == "-c" {
						dockerScripts = append(dockerScripts, args[i+1])
					}
				}
			}
			return sim.run(ctx, dir, env, stdin, name, args...)
		},
	})

	meta, err := mgr.ArchiveSlot(ctx, &contracts.LeaseRecord{
		SlotID:       "slot-safe-1",
		ProjectKey:   "key12345",
		ProjectLabel: "app",
		MainRepoName: "app",
		Repos:        []contracts.RepoStatus{{Name: "app", Path: "/workspaces/app", Mode: contracts.RepoModeRW, Branch: "main"}},
	})
	if err != nil {
		t.Fatalf("ArchiveSlot failed: %v", err)
	}
	if len(dockerScripts) < 5 {
		t.Fatalf("expected captureRepoFromSlot scripts, got %d", len(dockerScripts))
	}
	for _, sc := range dockerScripts {
		if strings.Contains(sc, "git ") && !strings.Contains(sc, "safe.directory=*") {
			t.Fatalf("captureRepoFromSlot git script missing safe.directory=*: %s", sc)
		}
	}

	// Trigger rollback in RestoreArchive and verify rollback git commands pass safe.directory=*.
	dockerScripts = nil
	sim2 := newSlotSim(t)
	repo2 := filepath.Join(sim2.root, "app")
	_ = os.MkdirAll(repo2, 0o755)
	runGit(t, repo2, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(repo2, "tracked.txt"), []byte("v1\n"), 0o644)
	runGit(t, repo2, "add", "tracked.txt")
	runGit(t, repo2, "commit", "-m", "base")
	_ = os.WriteFile(filepath.Join(stateDir, "rescue", meta.ArchiveID, "changes.patch"), []byte("corrupt\n"), 0o600)

	mgr2 := rescue.New(rescue.Config{
		StateDir: stateDir,
		Runner: func(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (string, string, error) {
			if name == "docker" {
				for i := 0; i+1 < len(args); i++ {
					if args[i] == "-c" {
						dockerScripts = append(dockerScripts, args[i+1])
					}
				}
			}
			return sim2.run(ctx, dir, env, stdin, name, args...)
		},
	})
	if _, err := mgr2.RestoreArchive(ctx, meta.ArchiveID, "slot-safe-2", ""); err == nil {
		t.Fatal("expected RestoreArchive to fail on corrupt patch")
	}
	sawRollback := false
	for _, sc := range dockerScripts {
		if strings.Contains(sc, "reset --hard HEAD") {
			sawRollback = true
			for _, ln := range strings.Split(strings.TrimSpace(sc), "\n") {
				if strings.Contains(ln, "git ") && !strings.Contains(ln, "-c 'safe.directory=*'") {
					t.Fatalf("rollback git line missing -c 'safe.directory=*': %s", ln)
				}
			}
		}
	}
	if !sawRollback {
		t.Fatal("expected rollback script to run")
	}

	// Verify RunSlowClean host git remote get-url origin passes -c safe.directory=*.
	bareDir := filepath.Join(t.TempDir(), "origin.git")
	_ = os.MkdirAll(bareDir, 0o755)
	runGit(t, bareDir, "init", "--bare", "-b", "main")
	projRoot := filepath.Join(t.TempDir(), "app")
	_ = os.MkdirAll(projRoot, 0o755)
	runGit(t, projRoot, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(projRoot, "a.txt"), []byte("ok\n"), 0o644)
	runGit(t, projRoot, "add", "a.txt")
	runGit(t, projRoot, "commit", "-m", "init")
	runGit(t, projRoot, "remote", "add", "origin", bareDir)
	runGit(t, projRoot, "push", "-u", "origin", "main")
	headSHA := runGit(t, projRoot, "rev-parse", "HEAD")

	stateDir2 := t.TempDir()
	authMgr := auth.New(auth.Config{StateDir: stateDir2, RuntimeDir: t.TempDir()})
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "proj2222", "ghp_tokSafeDir1234"); err != nil {
		t.Fatal(err)
	}
	archID := "20261215T020000-slot2-2222"
	archDir := filepath.Join(stateDir2, "rescue", archID)
	_ = os.MkdirAll(archDir, 0o700)
	metaJSON := `{"archive_id":"` + archID + `","slot_id":"slot2","project_key":"proj2222","project_label":"app","repo_root":` + `"` + filepath.ToSlash(projRoot) + `"` + `,"main_repo_name":"app","created_at":"` + time.Now().UTC().Format(time.RFC3339) + `","profile":{"version":1,"auth":"token","git_user_name":"Alice","git_user_email":"1+alice@users.noreply.github.com","secret_source":"ram","secret_key":"proj2222","signing_source":"ram","signing_key":"proj2222"},"repos":[{"name":"app","path":"/workspaces/app","mode":"rw","branch":"main","head_sha":"` + headSHA + `","has_remote":true,"remote_url":""}]}`
	_ = os.WriteFile(filepath.Join(archDir, "meta.json"), []byte(metaJSON), 0o600)

	var gitCalls [][]string
	mgr3 := rescue.New(rescue.Config{
		StateDir: stateDir2,
		Auth:     authMgr,
		Runner: func(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (string, string, error) {
			if name == "git" {
				gitCalls = append(gitCalls, append([]string{name}, args...))
			}
			return sim.run(ctx, dir, env, stdin, name, args...)
		},
	})
	cleaned, err := mgr3.RunSlowClean(ctx)
	if err != nil || cleaned != 1 {
		t.Fatalf("RunSlowClean got (%d, %v), want (1, nil)", cleaned, err)
	}
	sawRemoteGetURL := false
	for i, call := range gitCalls {
		joined := strings.Join(call, " ")
		if !strings.Contains(joined, "-c safe.directory=*") {
			t.Fatalf("host git call %d missing -c safe.directory=*: %v", i, call)
		}
		if strings.Contains(joined, "remote get-url origin") {
			sawRemoteGetURL = true
		}
	}
	if !sawRemoteGetURL {
		t.Fatal("expected RunSlowClean to invoke git remote get-url origin")
	}
}

func TestRescueFallbackDockerRunUsesShellEntrypoint(t *testing.T) {
	ctx := context.Background()
	const engineImg = "ghcr.io/hanzhad/agent-devcontainers-orchestrator:latest"

	var runCalls [][]string
	mgr := rescue.New(rescue.Config{
		StateDir:    t.TempDir(),
		EngineImage: engineImg,
		Runner: func(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (string, string, error) {
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				return "", "", nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "run" {
				runCalls = append(runCalls, append([]string(nil), args...))
				return "", "", nil
			}
			return "", "", nil
		},
	})

	_, _ = mgr.ArchiveSlot(ctx, &contracts.LeaseRecord{
		SlotID:       "slot-parked-rescue",
		ProjectKey:   "proj1",
		ProjectLabel: "app",
		MainRepoName: "app",
		Repos: []contracts.RepoStatus{
			{Name: "app", Path: "/workspaces/app", Mode: contracts.RepoModeRW},
		},
	})
	if len(runCalls) == 0 {
		t.Fatal("expected fallback docker run invocation when slot container is stopped")
	}
	args := runCalls[0]
	epIdx := -1
	imgIdx := -1
	for i, arg := range args {
		if arg == "--entrypoint" && epIdx == -1 {
			epIdx = i
		}
		if arg == engineImg && imgIdx == -1 {
			imgIdx = i
		}
	}
	if epIdx == -1 || epIdx+1 >= len(args) || args[epIdx+1] != "/bin/sh" {
		t.Fatalf("expected --entrypoint /bin/sh in docker run args, got %v", args)
	}
	if imgIdx == -1 || epIdx >= imgIdx {
		t.Fatalf("expected --entrypoint /bin/sh before engine image %q, got %v", engineImg, args)
	}
	if imgIdx+2 >= len(args) || args[imgIdx+1] != "-c" {
		t.Fatalf("expected -c <script> immediately after engine image %q, got %v", engineImg, args)
	}
}

func TestArchiveSlotPersistsProfileAndRunSlowCleanFileVsAppRAM(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	}))

	const headSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mergedAt := "2026-12-21T12:00:00Z"
	var apiHits int
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits++
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo-app/installation":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer eyJ") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"id":9001}`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/9001/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_appSlowCleanTok123456","expires_at":"2099-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo-app/pulls":
			if r.Header.Get("Authorization") != "Bearer ghs_appSlowCleanTok123456" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`[{"merged_at":"` + mergedAt + `","head":{"sha":"` + headSHA + `"}}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ghSrv.Close)

	authMgr := auth.New(auth.Config{
		StateDir:         stateDir,
		GitHubAPIBaseURL: ghSrv.URL,
	})
	var gitRuns int
	mgr := rescue.New(rescue.Config{
		StateDir:      stateDir,
		Auth:          authMgr,
		GitHubAPIBase: ghSrv.URL,
		Runner: func(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (string, string, error) {
			if name == "docker" {
				if len(args) > 0 && args[0] == "ps" {
					return "ctr-1\t\n", "", nil
				}
				return "", "", nil
			}
			if name == "git" {
				gitRuns++
				if len(args) > 0 && args[len(args)-1] == "--prune" {
					return "", "simulated fetch miss -> check merged PR API", os.ErrNotExist
				}
			}
			return "", "", nil
		},
	})

	// 1. ArchiveSlot persists non-secret LeaseRecord.Profile in RescueMetadata and meta.json.
	appRAMProf := &contracts.ProjectProfile{
		Version:      1,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		GitUserName:  "demo-app[bot]",
		GitUserEmail: "42+demo-app[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceRAM,
		SecretKey:    "app-ram-key",
	}
	appArchive, err := mgr.ArchiveSlot(ctx, &contracts.LeaseRecord{
		SlotID:       "slot-app",
		ProjectKey:   "aaaa1111",
		ProjectLabel: "demo-app",
		MainRepoName: "demo-app",
		Profile:      appRAMProf,
		Repos: []contracts.RepoStatus{{
			Name:      "demo-app",
			Path:      "/workspaces/demo-app",
			Mode:      contracts.RepoModeRW,
			Branch:    "feat/v3",
			HeadSHA:   headSHA,
			HasRemote: true,
			RemoteURL: "https://github.com/acme/demo-app.git",
		}},
	})
	if err != nil {
		t.Fatalf("ArchiveSlot(app) failed: %v", err)
	}
	if appArchive.Profile == nil || appArchive.Profile.AppID != "123456" || appArchive.Profile.SecretKey != "app-ram-key" {
		t.Fatalf("expected ArchiveSlot to persist Profile, got %+v", appArchive.Profile)
	}
	rawMeta, err := os.ReadFile(filepath.Join(appArchive.ArchiveDir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var diskMeta contracts.RescueMetadata
	if err := json.Unmarshal(rawMeta, &diskMeta); err != nil || diskMeta.Profile == nil || diskMeta.Profile.AppID != "123456" {
		t.Fatalf("expected persisted meta.json to carry Profile, got %+v err=%v", diskMeta.Profile, err)
	}

	// Also seed a file-mode archive and a nil-profile archive; neither may ever be touched or deleted by RunSlowClean.
	fileArchive, err := mgr.ArchiveSlot(ctx, &contracts.LeaseRecord{
		SlotID:       "slot-file",
		ProjectKey:   "bbbb2222",
		ProjectLabel: "file-app",
		MainRepoName: "file-app",
		Profile: &contracts.ProjectProfile{
			Version:      1,
			Auth:         contracts.AuthModeApp,
			AppID:        "654321",
			GitUserName:  "file-app[bot]",
			GitUserEmail: "43+file-app[bot]@users.noreply.github.com",
			SecretSource: contracts.SecretSourceFile,
			SecretFile:   "secrets/app.pem",
		},
		Repos: []contracts.RepoStatus{{
			Name:      "file-app",
			Path:      "/workspaces/file-app",
			Mode:      contracts.RepoModeRW,
			Branch:    "feat/file",
			HeadSHA:   headSHA,
			HasRemote: true,
			RemoteURL: "https://github.com/acme/demo-app.git",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	nilArchive, err := mgr.ArchiveSlot(ctx, &contracts.LeaseRecord{
		SlotID:       "slot-nil",
		ProjectKey:   "cccc3333",
		ProjectLabel: "nil-app",
		MainRepoName: "nil-app",
		Repos: []contracts.RepoStatus{{
			Name:      "nil-app",
			Path:      "/workspaces/nil-app",
			Mode:      contracts.RepoModeRW,
			Branch:    "feat/nil",
			HeadSHA:   headSHA,
			HasRemote: true,
			RemoteURL: "https://github.com/acme/demo-app.git",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. While app-ram-key is locked (even if unrelated keys are unlocked), all 3 archives are skipped with 0 API/git calls.
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "bbbb2222", "unrelated"); err != nil {
		t.Fatal(err)
	}
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "cccc3333", "unrelated"); err != nil {
		t.Fatal(err)
	}
	gitRuns = 0
	apiHits = 0
	cleaned, err := mgr.RunSlowClean(ctx)
	if err != nil || cleaned != 0 || apiHits != 0 || gitRuns != 0 {
		t.Fatalf("expected 0 cleaned/hits when locked/file/nil, got cleaned=%d err=%v apiHits=%d gitRuns=%d", cleaned, err, apiHits, gitRuns)
	}

	// 3. Unlock app-ram-key -> appArchive mints installation token via MintTokenForProfile and is cleaned; file & nil remain untouched.
	if err := authMgr.UnlockRAM(ctx, contracts.SecretKindForge, "app-ram-key", rsaPEM); err != nil {
		t.Fatal(err)
	}
	cleaned, err = mgr.RunSlowClean(ctx)
	if err != nil || cleaned != 1 {
		t.Fatalf("expected 1 cleaned after unlocking app-ram-key, got cleaned=%d err=%v", cleaned, err)
	}
	if _, err := os.Stat(appArchive.ArchiveDir); !os.IsNotExist(err) {
		t.Fatalf("expected appArchive deleted after verified delivery, err=%v", err)
	}
	for _, kept := range []string{fileArchive.ArchiveDir, nilArchive.ArchiveDir} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected non-RAM archive %s preserved on disk, got %v", kept, err)
		}
	}
}
