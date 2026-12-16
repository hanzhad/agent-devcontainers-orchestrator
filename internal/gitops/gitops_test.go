package gitops_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/gitops"
)

type slotSim struct {
	root     string
	home     string
	seenEnv  [][]string
	seenArgs [][]string
}

func newSlotSim(t *testing.T) *slotSim {
	t.Helper()
	return &slotSim{
		root: filepath.Join(t.TempDir(), "workspaces"),
		home: t.TempDir(),
	}
}

func (s *slotSim) dockerExec(ctx context.Context, _ string, env []string, stdin []byte, name string, args ...string) (string, string, error) {
	s.seenArgs = append(s.seenArgs, append([]string{name}, args...))
	if len(args) >= 2 && args[0] == "ps" {
		return "ctr-slot-1\n", "", nil
	}
	// Parse docker exec [-i] [-e K=V]... <ctr> sh -c <script>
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
	s.seenEnv = append(s.seenEnv, execEnv)

	rewritten := strings.ReplaceAll(script, "/workspaces", s.root)
	rewritten = strings.ReplaceAll(rewritten, "/tmp/.ado_main.bundle", filepath.Join(s.home, ".ado_main.bundle"))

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

func runHostGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	fullArgs := args
	if len(args) != 0 && args[0] == "commit" {
		fullArgs = append([]string{"-c", "commit.gpgsign=false"}, args...)
	}
	cmd := exec.Command("git", fullArgs...)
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

func setupBareAndClone(t *testing.T) (bareDir, workDir string) {
	t.Helper()
	bareDir = filepath.Join(t.TempDir(), "origin.git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runHostGit(t, bareDir, "init", "--bare", "-b", "main")

	workDir = filepath.Join(t.TempDir(), "my-app")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runHostGit(t, workDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runHostGit(t, workDir, "add", "README.md")
	runHostGit(t, workDir, "commit", "-m", "initial")
	runHostGit(t, workDir, "remote", "add", "origin", bareDir)
	runHostGit(t, workDir, "push", "-u", "origin", "main")
	return bareDir, workDir
}

func TestSetupInspectAndResetWarmSlot(t *testing.T) {
	ctx := context.Background()
	_, hostRepo := setupBareAndClone(t)

	// Add agent.env (0600).
	agentDir := filepath.Join(hostRepo, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(agentDir, "agent.env")
	if err := os.WriteFile(envPath, []byte("GIT_USER_NAME=Agent One\nGIT_USER_EMAIL=agent1@example.com\nFORGE_AUTH=token\nFORGE_SECRET_SOURCE=ram\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(envPath, 0o600)

	// Create a second bare repo to act as an RO sub-repo.
	subBare := filepath.Join(t.TempDir(), "shared-lib.git")
	_ = os.MkdirAll(subBare, 0o755)
	runHostGit(t, subBare, "init", "--bare", "-b", "main")
	subSeed := filepath.Join(t.TempDir(), "seed")
	_ = os.MkdirAll(subSeed, 0o755)
	runHostGit(t, subSeed, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(subSeed, "lib.txt"), []byte("v1\n"), 0o644)
	runHostGit(t, subSeed, "add", "lib.txt")
	runHostGit(t, subSeed, "commit", "-m", "seed")
	runHostGit(t, subSeed, "remote", "add", "origin", subBare)
	runHostGit(t, subSeed, "push", "-u", "origin", "main")

	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})

	secretTok := "ghp_ephemeralCloneTok123"
	repos, err := mgr.SetupSlotRepos(ctx, "slot-1", hostRepo, []contracts.AdditionalRepoSpec{
		{RepoSlug: subBare, Name: "shared-lib", Mode: contracts.RepoModeRO},
	}, secretTok)
	if err != nil {
		t.Fatalf("SetupSlotRepos failed: %v", err)
	}
	if len(repos) != 2 {
		t.Fatalf("expected 2 repos, got %d", len(repos))
	}
	if repos[0].Mode != contracts.RepoModeRW || repos[1].Mode != contracts.RepoModeRO {
		t.Fatalf("unexpected repo modes: %+v", repos)
	}

	// Verify git config in cloned main repo.
	slotMain := filepath.Join(sim.root, "my-app")
	if got := runHostGit(t, slotMain, "config", "user.name"); got != "Agent One" {
		t.Fatalf("user.name = %q, want Agent One", got)
	}
	if got := runHostGit(t, slotMain, "config", "gpg.format"); got != "ssh" {
		t.Fatalf("gpg.format = %q, want ssh", got)
	}
	if got := runHostGit(t, slotMain, "config", "commit.gpgsign"); got != "true" {
		t.Fatalf("commit.gpgsign = %q, want true", got)
	}
	if got := runHostGit(t, filepath.Join(sim.root, "shared-lib"), "config", "remote.origin.pushurl"); got != "no_push" {
		t.Fatalf("expected no_push on ro sub-repo, got %q", got)
	}
	// Restore write bits on shared-lib before TempDir cleanup.
	t.Cleanup(func() {
		_ = exec.Command("chmod", "-R", "u+w", filepath.Join(sim.root, "shared-lib")).Run()
	})

	// Dirty and branch main repo, verify InspectSlotRepos sees it, then ResetWarmSlot cleans it.
	runHostGit(t, slotMain, "checkout", "-b", "feat/wip")
	if err := os.WriteFile(filepath.Join(slotMain, "untracked.txt"), []byte("tmp"), 0o644); err != nil {
		t.Fatal(err)
	}
	inspected, err := mgr.InspectSlotRepos(ctx, "slot-1", repos, "")
	if err != nil {
		t.Fatalf("InspectSlotRepos failed: %v", err)
	}
	if !inspected[0].Dirty || inspected[0].Untracked != 1 || inspected[0].Branch != "feat/wip" {
		t.Fatalf("unexpected dirty inspection: %+v", inspected[0])
	}

	if err := mgr.ResetWarmSlot(ctx, "slot-1", repos); err != nil {
		t.Fatalf("ResetWarmSlot failed: %v", err)
	}
	afterReset, err := mgr.InspectSlotRepos(ctx, "slot-1", repos, "")
	if err != nil {
		t.Fatalf("InspectSlotRepos after reset failed: %v", err)
	}
	if afterReset[0].Dirty || afterReset[0].Untracked != 0 || afterReset[0].Branch != "main" {
		t.Fatalf("expected clean main branch after reset, got %+v", afterReset[0])
	}
}

func TestVerifyDeliveredVariants(t *testing.T) {
	ctx := context.Background()
	bareDir, hostRepo := setupBareAndClone(t)

	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})

	repos, err := mgr.SetupSlotRepos(ctx, "slot-2", hostRepo, nil, "")
	if err != nil {
		t.Fatalf("SetupSlotRepos: %v", err)
	}
	slotMain := filepath.Join(sim.root, "my-app")

	// 1. Clean on main -> delivered.
	ok, _, err := mgr.VerifyDelivered(ctx, "slot-2", repos, "")
	if err != nil || !ok {
		t.Fatalf("expected delivered for clean repo, got (%v, %v)", ok, err)
	}

	// 2. Uncommitted change -> not delivered.
	_ = os.WriteFile(filepath.Join(slotMain, "README.md"), []byte("changed\n"), 0o644)
	ok, _, err = mgr.VerifyDelivered(ctx, "slot-2", repos, "")
	if err != nil || ok {
		t.Fatalf("expected undelivered for dirty repo, got (%v, %v)", ok, err)
	}
	runHostGit(t, slotMain, "checkout", "--", "README.md")

	// 3. Stash present -> not delivered.
	_ = os.WriteFile(filepath.Join(slotMain, "README.md"), []byte("stashed\n"), 0o644)
	runHostGit(t, slotMain, "stash", "push", "-m", "wip")
	ok, _, err = mgr.VerifyDelivered(ctx, "slot-2", repos, "")
	if err != nil || ok {
		t.Fatalf("expected undelivered when stash exists, got (%v, %v)", ok, err)
	}
	runHostGit(t, slotMain, "stash", "drop")

	// 4. Local commit not on origin -> not delivered.
	runHostGit(t, slotMain, "checkout", "-b", "feat/squash")
	_ = os.WriteFile(filepath.Join(slotMain, "feature.txt"), []byte("feat work\n"), 0o644)
	runHostGit(t, slotMain, "add", "feature.txt")
	runHostGit(t, slotMain, "commit", "-m", "feat work")
	featSHA := runHostGit(t, slotMain, "rev-parse", "HEAD")

	ok, _, err = mgr.VerifyDelivered(ctx, "slot-2", repos, "")
	if err != nil || ok {
		t.Fatalf("expected undelivered for unpushed branch, got (%v, %v)", ok, err)
	}

	// 5. Squash & Merge onto origin/main in another clone -> git merge-tree --write-tree detects delivery!
	other := filepath.Join(t.TempDir(), "other")
	runHostGit(t, filepath.Dir(other), "clone", bareDir, other)
	_ = os.WriteFile(filepath.Join(other, "feature.txt"), []byte("feat work\n"), 0o644)
	runHostGit(t, other, "add", "feature.txt")
	runHostGit(t, other, "commit", "-m", "feat: squash merged (#42)")
	runHostGit(t, other, "push", "origin", "main")

	ok, updated, err := mgr.VerifyDelivered(ctx, "slot-2", repos, "")
	if err != nil || !ok || !updated[0].Delivered {
		t.Fatalf("expected Squash & Merge delivered via merge-tree, got ok=%v updated=%+v err=%v", ok, updated, err)
	}

	// 6. Follow-up commit on origin/main changes tree, so test GitHub API merged PR headRefOid fallback!
	_ = os.WriteFile(filepath.Join(other, "extra.txt"), []byte("later\n"), 0o644)
	runHostGit(t, other, "add", "extra.txt")
	runHostGit(t, other, "commit", "-m", "later commit")
	runHostGit(t, other, "push", "origin", "main")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/acme/my-app/pulls" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"merged_at": "2026-12-15T12:00:00Z",
					"head":      map[string]any{"sha": featSHA},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	apiMgr := gitops.New(gitops.Config{
		DockerExec:    sim.dockerExec,
		HTTPClient:    srv.Client(),
		GitHubAPIBase: srv.URL,
	})
	reposAPI := []contracts.RepoStatus{{
		Name:      "my-app",
		Path:      repos[0].Path,
		Mode:      contracts.RepoModeRW,
		HasRemote: true,
		RemoteURL: "https://github.com/acme/my-app.git",
	}}
	ok, _, err = apiMgr.VerifyDelivered(ctx, "slot-2", reposAPI, "ghp_tok1234")
	if err != nil || !ok {
		t.Fatalf("expected Squash & Merge delivered via GitHub API headRefOid, got (%v, %v)", ok, err)
	}
}

func TestVerifyDeliveredPureLocalRepo(t *testing.T) {
	ctx := context.Background()
	localRepo := filepath.Join(t.TempDir(), "local-proj")
	if err := os.MkdirAll(localRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runHostGit(t, localRepo, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(localRepo, "init.txt"), []byte("init\n"), 0o644)
	runHostGit(t, localRepo, "add", "init.txt")
	runHostGit(t, localRepo, "commit", "-m", "initial")

	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})

	repos, err := mgr.SetupSlotRepos(ctx, "slot-local", localRepo, nil, "")
	if err != nil {
		t.Fatalf("SetupSlotRepos local: %v", err)
	}
	// Clean initial commit on main -> delivered=true.
	ok, _, err := mgr.VerifyDelivered(ctx, "slot-local", repos, "")
	if err != nil || !ok {
		t.Fatalf("expected clean initial pure-local repo delivered=true, got (%v, %v)", ok, err)
	}

	// New commit without origin -> delivered=false.
	slotMain := filepath.Join(sim.root, "local-proj")
	_ = os.WriteFile(filepath.Join(slotMain, "work.txt"), []byte("work\n"), 0o644)
	runHostGit(t, slotMain, "add", "work.txt")
	runHostGit(t, slotMain, "commit", "-m", "unpushed local work")

	ok, updated, err := mgr.VerifyDelivered(ctx, "slot-local", repos, "")
	if err != nil || ok || updated[0].Delivered {
		t.Fatalf("expected unpushed pure-local repo delivered=false, got (%v, %+v, %v)", ok, updated, err)
	}
}

func TestDockerPSFiltersOutGatewayInGoWithoutNegatedLabel(t *testing.T) {
	ctx := context.Background()
	var execTargets []string
	var sawRunFallback bool

	mgr := gitops.New(gitops.Config{
		DockerExec: func(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (string, string, error) {
			for _, a := range args {
				if strings.Contains(a, "label!") {
					t.Fatalf("negated label filter %q is unsupported in Docker Engine 29", a)
				}
			}
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				return "gw-slot-1\tgateway\nctr-primary-1\t\n", "", nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "exec" {
				// Find container ID before "sh".
				for i := 1; i < len(args); i++ {
					if args[i] == "sh" && i > 1 {
						execTargets = append(execTargets, args[i-1])
						break
					}
				}
				return "BRANCH:main\nHEAD:abc123\nREMOTE:\nSTASH:0\nAB:0 0\nSTATUS_START\n", "", nil
			}
			return "", "", nil
		},
	})

	out, err := mgr.InspectSlotRepos(ctx, "slot-1", []contracts.RepoStatus{{Name: "app", Path: "/workspaces/app", Mode: contracts.RepoModeRW}}, "")
	if err != nil {
		t.Fatalf("InspectSlotRepos failed: %v", err)
	}
	if len(execTargets) != 1 || execTargets[0] != "ctr-primary-1" {
		t.Fatalf("expected exec target ctr-primary-1 (skipping gateway), got %v", execTargets)
	}
	if out[0].Branch != "main" || out[0].HeadSHA != "abc123" {
		t.Fatalf("unexpected repo status: %+v", out[0])
	}

	// Gateway-only ps output falls back to docker run on workspace volume.
	mgrFallback := gitops.New(gitops.Config{
		DockerExec: func(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (string, string, error) {
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				return "gw-only\tgateway\n", "", nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "run" {
				sawRunFallback = true
				return "BRANCH:main\nHEAD:abc\nREMOTE:\nSTASH:0\nAB:0 0\nSTATUS_START\n", "", nil
			}
			return "", "", nil
		},
	})
	if _, err := mgrFallback.InspectSlotRepos(ctx, "slot-1", []contracts.RepoStatus{{Name: "app", Path: "/workspaces/app", Mode: contracts.RepoModeRW}}, ""); err != nil {
		t.Fatalf("InspectSlotRepos fallback failed: %v", err)
	}
	if !sawRunFallback {
		t.Fatal("expected docker run fallback when only gateway container exists")
	}
}

func TestSetupSlotReposNonRootRemoteUserSigningKeyPath(t *testing.T) {
	ctx := context.Background()
	_, hostRepo := setupBareAndClone(t)

	agentDir := filepath.Join(hostRepo, ".devcontainer", "agent-devcontainer")
	_ = os.MkdirAll(agentDir, 0o755)
	_ = os.WriteFile(filepath.Join(agentDir, "devcontainer.json"), []byte(`{"image":"alpine","remoteUser":"devuser"}`), 0o644)
	envPath := filepath.Join(agentDir, "agent.env")
	_ = os.WriteFile(envPath, []byte("GIT_USER_NAME=Agent\nGIT_USER_EMAIL=agent@example.com\nFORGE_AUTH=token\nFORGE_SECRET_SOURCE=ram\n"), 0o600)
	_ = os.Chmod(envPath, 0o600)

	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})

	if _, err := mgr.SetupSlotRepos(ctx, "slot-nonroot", hostRepo, nil, ""); err != nil {
		t.Fatalf("SetupSlotRepos failed: %v", err)
	}
	slotMain := filepath.Join(sim.root, "my-app")
	gotKey := runHostGit(t, slotMain, "config", "user.signingkey")
	wantKey := "/home/devuser/.s" + "sh/container_signing"
	if gotKey != wantKey {
		t.Fatalf("user.signingkey = %q, want %q", gotKey, wantKey)
	}
}

func TestExecInSlotUsesRootWorkdirAndCloneScriptsCDRootBeforeRm(t *testing.T) {
	ctx := context.Background()
	_, hostRepo := setupBareAndClone(t)

	subBare := filepath.Join(t.TempDir(), "sub-lib.git")
	_ = os.MkdirAll(subBare, 0o755)
	runHostGit(t, subBare, "init", "--bare", "-b", "main")
	subSeed := filepath.Join(t.TempDir(), "sub-seed")
	_ = os.MkdirAll(subSeed, 0o755)
	runHostGit(t, subSeed, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(subSeed, "a.txt"), []byte("ok\n"), 0o644)
	runHostGit(t, subSeed, "add", "a.txt")
	runHostGit(t, subSeed, "commit", "-m", "seed")
	runHostGit(t, subSeed, "remote", "add", "origin", subBare)
	runHostGit(t, subSeed, "push", "-u", "origin", "main")

	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})

	if _, err := mgr.SetupSlotRepos(ctx, "slot-cwd", hostRepo, []contracts.AdditionalRepoSpec{
		{RepoSlug: subBare, Name: "sub-lib", Mode: contracts.RepoModeRO},
	}, ""); err != nil {
		t.Fatalf("SetupSlotRepos failed: %v", err)
	}
	t.Cleanup(func() {
		_ = exec.Command("chmod", "-R", "u+w", filepath.Join(sim.root, "sub-lib")).Run()
	})

	var sawMainClone, sawSubClone bool
	for _, argv := range sim.seenArgs {
		if len(argv) < 2 || argv[0] != "docker" || argv[1] != "exec" {
			continue
		}
		hasWorkdirRoot := false
		var script string
		for i := 2; i < len(argv); i++ {
			if argv[i] == "-w" && i+1 < len(argv) && argv[i+1] == "/" {
				hasWorkdirRoot = true
			}
			if argv[i] == "-c" && i+1 < len(argv) {
				script = argv[i+1]
			}
		}
		if !hasWorkdirRoot {
			t.Fatalf("expected docker exec to include -w /, got %v", argv)
		}
		if strings.Contains(script, "git clone /tmp/.ado_main.bundle") {
			sawMainClone = true
			cdIdx := strings.Index(script, "cd /\n")
			rmIdx := strings.Index(script, "rm -rf ")
			if cdIdx < 0 || rmIdx < 0 || cdIdx > rmIdx {
				t.Fatalf("main clone script must run cd / before rm -rf:\n%s", script)
			}
		}
		if strings.Contains(script, "sub-lib") && strings.Contains(script, "git clone ") {
			sawSubClone = true
			cdIdx := strings.Index(script, "cd /\n")
			rmIdx := strings.Index(script, "rm -rf ")
			if cdIdx < 0 || rmIdx < 0 || cdIdx > rmIdx {
				t.Fatalf("sub repo clone script must run cd / before rm -rf:\n%s", script)
			}
		}
	}
	if !sawMainClone || !sawSubClone {
		t.Fatalf("expected both main and sub repo clone scripts, sawMain=%v sawSub=%v", sawMainClone, sawSubClone)
	}
}

func TestGitOpsPassesSafeDirectory(t *testing.T) {
	ctx := context.Background()
	_, hostRepo := setupBareAndClone(t)
	sim := newSlotSim(t)

	var gitCalls [][]string
	mgr := gitops.New(gitops.Config{
		DockerExec: sim.dockerExec,
		GitExec: func(ctx context.Context, dir string, env []string, stdin []byte, name string, args ...string) (string, string, error) {
			gitCalls = append(gitCalls, append([]string{name}, args...))
			cmd := exec.CommandContext(ctx, name, args...)
			if dir != "" {
				cmd.Dir = dir
			}
			cmd.Env = append(os.Environ(), env...)
			var outBuf, errBuf bytes.Buffer
			cmd.Stdout = &outBuf
			cmd.Stderr = &errBuf
			err := cmd.Run()
			return outBuf.String(), errBuf.String(), err
		},
	})

	repos, err := mgr.SetupSlotRepos(ctx, "slot-safe", hostRepo, nil, "")
	if err != nil {
		t.Fatalf("SetupSlotRepos failed: %v", err)
	}
	if len(gitCalls) < 4 {
		t.Fatalf("expected at least 4 host git calls, got %d", len(gitCalls))
	}
	for i, call := range gitCalls {
		joined := strings.Join(call, " ")
		if !strings.Contains(joined, "-c safe.directory=*") {
			t.Fatalf("host git call %d missing -c safe.directory=*: %v", i, call)
		}
	}

	sim.seenArgs = nil
	if _, err := mgr.InspectSlotRepos(ctx, "slot-safe", repos, "ghp_tok123456"); err != nil {
		t.Fatalf("InspectSlotRepos failed: %v", err)
	}
	sawFetchSafeDir := false
	for _, argv := range sim.seenArgs {
		for i := 0; i+1 < len(argv); i++ {
			if argv[i] == "-c" && strings.Contains(argv[i+1], "fetch origin --prune") {
				if !strings.Contains(argv[i+1], "-c 'safe.directory=*'") {
					t.Fatalf("InspectSlotRepos fetch script missing -c 'safe.directory=*': %s", argv[i+1])
				}
				sawFetchSafeDir = true
			}
		}
	}
	if !sawFetchSafeDir {
		t.Fatal("expected InspectSlotRepos to run fetch origin --prune with safe.directory=*")
	}
}

func TestSetupSlotReposFreshnessSyncAndDivergedAndOffline(t *testing.T) {
	ctx := context.Background()
	bareDir, hostRepo := setupBareAndClone(t)
	hostInitialSHA := runHostGit(t, hostRepo, "rev-parse", "HEAD")

	// Advance origin/main via a separate clone so hostRepo is strictly behind origin/main.
	other := filepath.Join(t.TempDir(), "other")
	runHostGit(t, filepath.Dir(other), "clone", bareDir, other)
	if err := os.WriteFile(filepath.Join(other, "upstream.txt"), []byte("newer\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runHostGit(t, other, "add", "upstream.txt")
	runHostGit(t, other, "commit", "-m", "upstream advance")
	runHostGit(t, other, "push", "origin", "main")
	originNewSHA := runHostGit(t, other, "rev-parse", "HEAD")

	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})

	repos, err := mgr.SetupSlotRepos(ctx, "slot-fresh", hostRepo, nil, "ghp_syncToken1234")
	if err != nil {
		t.Fatalf("SetupSlotRepos failed: %v", err)
	}
	slotMain := filepath.Join(sim.root, "my-app")
	slotSHA := runHostGit(t, slotMain, "rev-parse", "HEAD")
	if slotSHA != originNewSHA {
		t.Fatalf("expected slot HEAD fast-forwarded to origin/main %s, got %s", originNewSHA, slotSHA)
	}
	if repos[0].HeadSHA != originNewSHA {
		t.Fatalf("expected RepoStatus.HeadSHA %s, got %s", originNewSHA, repos[0].HeadSHA)
	}
	// Host checkout must remain untouched!
	if gotHost := runHostGit(t, hostRepo, "rev-parse", "HEAD"); gotHost != hostInitialSHA {
		t.Fatalf("host checkout must not be modified: got %s want %s", gotHost, hostInitialSHA)
	}

	// Diverged host checkout (local commit ahead of origin/main): must not fail and must preserve local commit.
	if err := os.WriteFile(filepath.Join(hostRepo, "local.txt"), []byte("diverged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runHostGit(t, hostRepo, "add", "local.txt")
	runHostGit(t, hostRepo, "commit", "-m", "local diverged commit")
	divergedSHA := runHostGit(t, hostRepo, "rev-parse", "HEAD")

	simDiv := newSlotSim(t)
	mgrDiv := gitops.New(gitops.Config{DockerExec: simDiv.dockerExec})
	divRepos, err := mgrDiv.SetupSlotRepos(ctx, "slot-div", hostRepo, nil, "")
	if err != nil {
		t.Fatalf("SetupSlotRepos on diverged repo failed: %v", err)
	}
	if divRepos[0].HeadSHA != divergedSHA {
		t.Fatalf("expected diverged slot HEAD %s preserved, got %s", divergedSHA, divRepos[0].HeadSHA)
	}

	// Offline/unreachable origin: must succeed gracefully with bundled commit and configure GitHub gateway proxy.
	offlineHost := filepath.Join(t.TempDir(), "offline-app")
	if err := os.MkdirAll(offlineHost, 0o755); err != nil {
		t.Fatal(err)
	}
	runHostGit(t, offlineHost, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(offlineHost, "a.txt"), []byte("v1\n"), 0o644)
	runHostGit(t, offlineHost, "add", "a.txt")
	runHostGit(t, offlineHost, "commit", "-m", "init")
	runHostGit(t, offlineHost, "remote", "add", "origin", "https://github.com/acme/offline-app.git")
	offlineSHA := runHostGit(t, offlineHost, "rev-parse", "HEAD")

	simOff := newSlotSim(t)
	mgrOff := gitops.New(gitops.Config{DockerExec: simOff.dockerExec})
	offRepos, err := mgrOff.SetupSlotRepos(contracts.WithRemoteUser(ctx, "devuser"), "slot-gh1", offlineHost, nil, "")
	if err != nil {
		t.Fatalf("SetupSlotRepos offline GitHub repo failed: %v", err)
	}
	if offRepos[0].HeadSHA != offlineSHA {
		t.Fatalf("expected offline slot HEAD %s, got %s", offlineSHA, offRepos[0].HeadSHA)
	}
	slotOff := filepath.Join(simOff.root, "offline-app")
	if offRepos[0].RemoteURL != "https://github.com/acme/offline-app.git" {
		t.Fatalf("RepoStatus.RemoteURL = %q, want canonical https://github.com/acme/offline-app.git", offRepos[0].RemoteURL)
	}
	if got := runHostGit(t, slotOff, "config", "--get", "remote.origin.url"); got != "https://github.com/acme/offline-app.git" {
		t.Fatalf("config remote.origin.url = %q, want canonical https://github.com/acme/offline-app.git", got)
	}
	if got := runHostGit(t, slotOff, "remote", "get-url", "origin"); got != "http://gateway-slot-gh1:3129/github/acme/offline-app.git" {
		t.Fatalf("rewritten remote get-url origin = %q, want http://gateway-slot-gh1:3129/github/acme/offline-app.git", got)
	}
	if got := runHostGit(t, slotOff, "config", "url.http://gateway-slot-gh1:3129/github/.insteadOf"); got != "https://github.com/" {
		t.Fatalf("insteadOf = %q, want https://github.com/", got)
	}
	if got := runHostGit(t, slotOff, "config", "http.http://gateway-slot-gh1:3129.proxy"); got != "" {
		t.Fatalf("gateway proxy override = %q, want empty", got)
	}
	if got := runHostGit(t, slotOff, "config", "user.signingkey"); got != "/home/devuser/.ssh/container_signing" {
		t.Fatalf("user.signingkey = %q, want /home/devuser/.ssh/container_signing", got)
	}

	// Verify InspectSlotRepos preserves .git ownership for context remoteUser.
	simOff.seenArgs = nil
	if _, err := mgrOff.InspectSlotRepos(contracts.WithRemoteUser(ctx, "devuser"), "slot-gh1", offRepos, "ghp_tok123456"); err != nil {
		t.Fatalf("InspectSlotRepos failed: %v", err)
	}
	sawChown := false
	for _, argv := range simOff.seenArgs {
		for i := 0; i+1 < len(argv); i++ {
			if argv[i] == "-c" && strings.Contains(argv[i+1], "fetch origin --prune") && strings.Contains(argv[i+1], "chown -R 'devuser' '/workspaces/offline-app/.git'") {
				sawChown = true
			}
		}
	}
	if !sawChown {
		t.Fatal("expected InspectSlotRepos fetch script to re-chown .git to remoteUser")
	}
}

func TestExecInSlotFallbackUsesShellEntrypoint(t *testing.T) {
	ctx := context.Background()
	const engineImg = "ghcr.io/hanzhad/agent-devcontainers-orchestrator:latest"

	var runArgs []string
	mgr := gitops.New(gitops.Config{
		EngineImage: engineImg,
		DockerExec: func(_ context.Context, _ string, _ []string, _ []byte, name string, args ...string) (string, string, error) {
			if name == "docker" && len(args) > 0 && args[0] == "ps" {
				// Simulate stopped/parked slot container (no running non-gateway container).
				return "", "", nil
			}
			if name == "docker" && len(args) > 0 && args[0] == "run" {
				runArgs = append([]string(nil), args...)
				return "BRANCH:main\nHEAD:abc123\nREMOTE:\nSTASH:0\nAB:0 0\nSTATUS_START\n", "", nil
			}
			return "", "", nil
		},
	})

	repos, err := mgr.InspectSlotRepos(ctx, "slot-parked", []contracts.RepoStatus{
		{Name: "app", Path: "/workspaces/app", Mode: contracts.RepoModeRW},
	}, "")
	if err != nil {
		t.Fatalf("InspectSlotRepos on parked slot failed: %v", err)
	}
	if len(repos) != 1 || repos[0].Branch != "main" {
		t.Fatalf("unexpected inspected repos: %+v", repos)
	}
	if len(runArgs) == 0 {
		t.Fatal("expected fallback docker run invocation when slot container is stopped")
	}

	epIdx := -1
	imgIdx := -1
	for i, arg := range runArgs {
		if arg == "--entrypoint" && epIdx == -1 {
			epIdx = i
		}
		if arg == engineImg && imgIdx == -1 {
			imgIdx = i
		}
	}
	if epIdx == -1 || epIdx+1 >= len(runArgs) || runArgs[epIdx+1] != "/bin/sh" {
		t.Fatalf("expected --entrypoint /bin/sh in docker run args, got %v", runArgs)
	}
	if imgIdx == -1 || epIdx >= imgIdx {
		t.Fatalf("expected --entrypoint /bin/sh before engine image %q, got %v", engineImg, runArgs)
	}
	if imgIdx+2 >= len(runArgs) || runArgs[imgIdx+1] != "-c" {
		t.Fatalf("expected -c <script> immediately after engine image %q (without extra sh arg), got %v", engineImg, runArgs)
	}
}

func TestSetupSlotReposContextIdentityAndPartialAgentEnvMerge(t *testing.T) {
	ctx := context.Background()

	// 1. Profile-only repo (no agent.env): GitIdentityFromContext populates user.name and user.email.
	_, hostRepo := setupBareAndClone(t)
	sim1 := newSlotSim(t)
	mgr1 := gitops.New(gitops.Config{DockerExec: sim1.dockerExec})

	ctxProfile := contracts.WithGitIdentity(ctx, "Profile Agent", "profile-agent@example.com")
	if _, err := mgr1.SetupSlotRepos(ctxProfile, "slot-prof-1", hostRepo, nil, ""); err != nil {
		t.Fatalf("SetupSlotRepos profile-only failed: %v", err)
	}
	slotMain1 := filepath.Join(sim1.root, "my-app")
	if got := runHostGit(t, slotMain1, "config", "user.name"); got != "Profile Agent" {
		t.Fatalf("profile-only user.name = %q, want Profile Agent", got)
	}
	if got := runHostGit(t, slotMain1, "config", "user.email"); got != "profile-agent@example.com" {
		t.Fatalf("profile-only user.email = %q, want profile-agent@example.com", got)
	}

	// 2. Partial agent.env override (GIT_USER_NAME only) preserves context email.
	agentDir := filepath.Join(hostRepo, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(agentDir, "agent.env")
	if err := os.WriteFile(envPath, []byte("GIT_USER_NAME=Override Name\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(envPath, 0o600)

	sim2 := newSlotSim(t)
	mgr2 := gitops.New(gitops.Config{DockerExec: sim2.dockerExec})
	if _, err := mgr2.SetupSlotRepos(ctxProfile, "slot-prof-2", hostRepo, nil, ""); err != nil {
		t.Fatalf("SetupSlotRepos partial name override failed: %v", err)
	}
	slotMain2 := filepath.Join(sim2.root, "my-app")
	if got := runHostGit(t, slotMain2, "config", "user.name"); got != "Override Name" {
		t.Fatalf("partial override user.name = %q, want Override Name", got)
	}
	if got := runHostGit(t, slotMain2, "config", "user.email"); got != "profile-agent@example.com" {
		t.Fatalf("partial override user.email = %q, want profile-agent@example.com", got)
	}

	// 3. Partial agent.env override (GIT_USER_EMAIL only) preserves context name.
	if err := os.WriteFile(envPath, []byte("GIT_USER_EMAIL=override@example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(envPath, 0o600)

	sim3 := newSlotSim(t)
	mgr3 := gitops.New(gitops.Config{DockerExec: sim3.dockerExec})
	if _, err := mgr3.SetupSlotRepos(ctxProfile, "slot-prof-3", hostRepo, nil, ""); err != nil {
		t.Fatalf("SetupSlotRepos partial email override failed: %v", err)
	}
	slotMain3 := filepath.Join(sim3.root, "my-app")
	if got := runHostGit(t, slotMain3, "config", "user.name"); got != "Profile Agent" {
		t.Fatalf("partial email override user.name = %q, want Profile Agent", got)
	}
	if got := runHostGit(t, slotMain3, "config", "user.email"); got != "override@example.com" {
		t.Fatalf("partial email override user.email = %q, want override@example.com", got)
	}

	// 4. agent.env lines with leading "export " prefix are parsed cleanly.
	if err := os.WriteFile(envPath, []byte("export GIT_USER_NAME=\"Exported Agent\"\n  export   GIT_USER_EMAIL='exported@example.com'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(envPath, 0o600)

	sim4 := newSlotSim(t)
	mgr4 := gitops.New(gitops.Config{DockerExec: sim4.dockerExec})
	if _, err := mgr4.SetupSlotRepos(ctxProfile, "slot-prof-4", hostRepo, nil, ""); err != nil {
		t.Fatalf("SetupSlotRepos export-prefixed agent.env failed: %v", err)
	}
	slotMain4 := filepath.Join(sim4.root, "my-app")
	if got := runHostGit(t, slotMain4, "config", "user.name"); got != "Exported Agent" {
		t.Fatalf("export-prefixed user.name = %q, want Exported Agent", got)
	}
	if got := runHostGit(t, slotMain4, "config", "user.email"); got != "exported@example.com" {
		t.Fatalf("export-prefixed user.email = %q, want exported@example.com", got)
	}
}
