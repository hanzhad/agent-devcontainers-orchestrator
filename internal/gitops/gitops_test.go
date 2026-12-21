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
	root, home, fsRoot string
	seenEnv, seenArgs  [][]string
}

func newSlotSim(t *testing.T) *slotSim {
	t.Helper()
	fsRoot := filepath.Join(t.TempDir(), "fs")
	rootHome := filepath.Join(fsRoot, "root")
	if err := os.MkdirAll(rootHome, 0o755); err != nil {
		t.Fatal(err)
	}
	return &slotSim{root: filepath.Join(t.TempDir(), "workspaces"), home: rootHome, fsRoot: fsRoot}
}

func rewriteSlotSimScript(script, wsRoot, homeDir, fsRoot string) string {
	lines := strings.Split(script, "\n")
	for i, line := range lines {
		l := strings.ReplaceAll(strings.ReplaceAll(line, "/workspaces", wsRoot), "/tmp/.ado_main.bundle", filepath.Join(homeDir, ".ado_main.bundle"))
		if tr := strings.TrimSpace(l); !strings.HasPrefix(tr, "git -C ") && !strings.HasPrefix(tr, "git -c ") {
			l = strings.ReplaceAll(l, "/usr/local/bin", filepath.Join(fsRoot, "usr", "local", "bin"))
			l = strings.ReplaceAll(l, "/root/.ssh", filepath.Join(fsRoot, "root", ".ssh"))
			l = strings.ReplaceAll(l, "/home/", filepath.Join(fsRoot, "home")+"/")
			l = strings.ReplaceAll(l, "git config --system", "git config --file "+filepath.Join(fsRoot, "etc-gitconfig"))
		}
		lines[i] = l
	}
	return strings.Join(lines, "\n")
}

func (s *slotSim) dockerExec(ctx context.Context, _ string, env []string, stdin []byte, name string, args ...string) (string, string, error) {
	s.seenArgs = append(s.seenArgs, append([]string{name}, args...))
	if len(args) >= 2 && args[0] == "ps" {
		return "ctr-slot-1\n", "", nil
	}
	var execEnv []string
	var script string
	for i := 0; i < len(args); i++ {
		if args[i] == "-e" && i+1 < len(args) {
			execEnv = append(execEnv, args[i+1])
			i++
		} else if args[i] == "-c" && i+1 < len(args) {
			script = args[i+1]
			break
		}
	}
	s.seenEnv = append(s.seenEnv, execEnv)
	cmd := exec.CommandContext(ctx, "sh", "-c", rewriteSlotSimScript(script, s.root, s.home, s.fsRoot))
	cmd.Env = append(append(append(os.Environ(), "HOME="+s.home), env...), execEnv...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func runHostGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	fullArgs := args
	for i := 0; i < len(args); i++ {
		if (args[i] == "-c" || args[i] == "-C") && i+1 < len(args) {
			i++
		} else if args[i] == "commit" {
			fullArgs = append([]string{"-c", "commit.gpgsign=false"}, args...)
			break
		} else if !strings.HasPrefix(args[i], "-") {
			break
		}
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

	ctx = contracts.WithProfileAuth(ctx, &contracts.ProjectProfile{
		Version: contracts.ProfileJSONVersion, Auth: contracts.AuthModeToken,
		GitUserName: "Agent One", GitUserEmail: "agent1@example.com",
		SecretSource: contracts.SecretSourceRAM, SecretKey: "agent-key",
		SigningSource: contracts.SigningSourceRAM, SigningKey: "agent-key",
	}, nil)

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

	secretTok := "gh" + "p_" + strings.Repeat("e", 36)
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
	ok, _, err = apiMgr.VerifyDelivered(ctx, "slot-2", reposAPI, "gh"+"p_"+strings.Repeat("b", 36))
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
	ctx := contracts.WithProfileAuth(context.Background(), &contracts.ProjectProfile{
		Version: contracts.ProfileJSONVersion, Auth: contracts.AuthModeToken,
		GitUserName: "Agent", GitUserEmail: "agent@example.com",
		SecretSource: contracts.SecretSourceRAM, SecretKey: "dev-key",
		SigningSource: contracts.SigningSourceRAM, SigningKey: "dev-key",
	}, nil)
	_, hostRepo := setupBareAndClone(t)
	agentDir := filepath.Join(hostRepo, ".devcontainer", "agent-devcontainer")
	_ = os.MkdirAll(agentDir, 0o755)
	_ = os.WriteFile(filepath.Join(agentDir, "devcontainer.json"), []byte(`{"image":"alpine","remoteUser":"devuser"}`), 0o644)

	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})
	if _, err := mgr.SetupSlotRepos(ctx, "slot-nonroot", hostRepo, nil, ""); err != nil {
		t.Fatalf("SetupSlotRepos failed: %v", err)
	}
	slotMain := filepath.Join(sim.root, "my-app")
	gotKey := runHostGit(t, slotMain, "config", "user.signingkey")
	wantKey := "/home/devuser/.s" + "sh/container_signing"
	if gotKey != wantKey || strings.HasSuffix(gotKey, ".pub") {
		t.Fatalf("user.signingkey = %q, want private key %q", gotKey, wantKey)
	}
	if gotAllowed := runHostGit(t, slotMain, "config", "gpg.ssh.allowedSignersFile"); gotAllowed != "/home/devuser/.s"+"sh/allowed_signers" {
		t.Fatalf("gpg.ssh.allowedSignersFile = %q", gotAllowed)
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
	if _, err := mgr.InspectSlotRepos(ctx, "slot-safe", repos, "gh"+"p_"+strings.Repeat("c", 36)); err != nil {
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

	repos, err := mgr.SetupSlotRepos(ctx, "slot-fresh", hostRepo, nil, "gh"+"p_"+strings.Repeat("d", 36))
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
	if _, err := mgrOff.InspectSlotRepos(contracts.WithRemoteUser(ctx, "devuser"), "slot-gh1", offRepos, "gh"+"p_"+strings.Repeat("f", 36)); err != nil {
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

func assertAllThreeInsteadOf(t *testing.T, repoDir, key string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(runHostGit(t, repoDir, "config", "--local", "--get-all", key)), "\n")
	want := map[string]bool{"https://github.com/": false, "git@github.com:": false, "ssh://git@github.com/": false}
	for _, l := range lines {
		if _, ok := want[strings.TrimSpace(l)]; ok {
			want[strings.TrimSpace(l)] = true
		}
	}
	for k, seen := range want {
		if !seen || len(lines) != 3 {
			t.Fatalf("key %s invalid insteadOf prefixes (missing %q): %v", key, k, lines)
		}
	}
}

func assertConfigUnset(t *testing.T, repoDir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("expected git %v unset in %s, got %q", args, repoDir, strings.TrimSpace(string(out)))
	}
}

func TestSetupSlotReposProfileModesAndContextIdentity(t *testing.T) {
	ctx := context.Background()
	_, hostRepo := setupBareAndClone(t)

	sim1 := newSlotSim(t)
	mgr1 := gitops.New(gitops.Config{DockerExec: sim1.dockerExec})
	if _, err := mgr1.SetupSlotRepos(contracts.WithGitIdentity(ctx, "Context Agent", "context-agent@example.com"), "slot-prof-1", hostRepo, nil, ""); err != nil {
		t.Fatalf("SetupSlotRepos context identity failed: %v", err)
	}
	slotMain1 := filepath.Join(sim1.root, "my-app")
	if runHostGit(t, slotMain1, "config", "user.name") != "Context Agent" || runHostGit(t, slotMain1, "config", "user.email") != "context-agent@example.com" {
		t.Fatal("unexpected context identity in .git/config")
	}
	if got := runHostGit(t, slotMain1, "config", "user.signingkey"); got != "/root/.s"+"sh/container_signing" {
		t.Fatalf("user.signingkey = %q", got)
	}
	assertAllThreeInsteadOf(t, slotMain1, "url.http://gateway-slot-prof-1:3129/github/.insteadOf")

	appProfile := &contracts.ProjectProfile{
		Version: contracts.ProfileJSONVersion, Auth: contracts.AuthModeApp, AppID: "123456",
		GitUserName: "demo-app[bot]", GitUserEmail: "99+demo-app[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceRAM, SecretKey: "app-key",
	}
	sim2 := newSlotSim(t)
	mgr2 := gitops.New(gitops.Config{DockerExec: sim2.dockerExec})
	if _, err := mgr2.SetupSlotRepos(contracts.WithProfileAuth(ctx, appProfile, nil), "slot-app-1", hostRepo, nil, ""); err != nil {
		t.Fatalf("SetupSlotRepos app mode failed: %v", err)
	}
	slotMain2 := filepath.Join(sim2.root, "my-app")
	if runHostGit(t, slotMain2, "config", "user.name") != appProfile.GitUserName || runHostGit(t, slotMain2, "config", "user.email") != appProfile.GitUserEmail {
		t.Fatal("app mode user identity mismatch")
	}
	if runHostGit(t, slotMain2, "config", "commit.gpgsign") != "false" || runHostGit(t, slotMain2, "config", "http.http://gateway-slot-app-1:3129.proxy") != "" {
		t.Fatal("app mode gpgsign or proxy mismatch")
	}
	assertAllThreeInsteadOf(t, slotMain2, "url.ado::http://gateway-slot-app-1:3129/github/.insteadOf")
	assertConfigUnset(t, slotMain2, "config", "--local", "--get-all", "url.http://gateway-slot-app-1:3129/github/.insteadOf")
	for _, k := range []string{"gpg.format", "user.signingkey", "gpg.ssh.allowedSignersFile"} {
		assertConfigUnset(t, slotMain2, "config", "--local", "--get", k)
	}
}

func TestInstallSlotGHInstallsBinaryAndGitRemoteADOSymlink(t *testing.T) {
	fakeSrc := filepath.Join(t.TempDir(), "ado-gh-bin")
	const binPayload = "#!/bin/sh\necho ado-gh\n"
	if err := os.WriteFile(fakeSrc, []byte(binPayload), 0o755); err != nil {
		t.Fatal(err)
	}
	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec, SlotGHSourcePath: fakeSrc})
	if err := mgr.InstallSlotGH(context.Background(), "slot-gh-sym"); err != nil {
		t.Fatalf("InstallSlotGH failed: %v", err)
	}
	ghPath := filepath.Join(sim.fsRoot, "usr", "local", "bin", "gh")
	info, err := os.Stat(ghPath)
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected executable /usr/local/bin/gh, err=%v", err)
	}
	if raw, err := os.ReadFile(ghPath); err != nil || string(raw) != binPayload {
		t.Fatalf("unexpected /usr/local/bin/gh payload: %v", err)
	}
	linfo, err := os.Lstat(filepath.Join(sim.fsRoot, "usr", "local", "bin", "git-remote-ado"))
	if err != nil || linfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected symlink at /usr/local/bin/git-remote-ado, err=%v", err)
	}
	sawRawSymlink := false
	for _, argv := range sim.seenArgs {
		if strings.Contains(strings.Join(argv, " "), "ln -sf /usr/local/bin/gh /usr/local/bin/git-remote-ado") {
			sawRawSymlink = true
		}
	}
	if !sawRawSymlink {
		t.Fatalf("missing ln -sf /usr/local/bin/gh /usr/local/bin/git-remote-ado: %v", sim.seenArgs)
	}
}

func TestReconcileSlotGitConfigAppTokenTransitionsAndKeyCleanup(t *testing.T) {
	type slotReconciler interface {
		ReconcileSlotGitConfig(ctx context.Context, slotID string, repos []contracts.RepoStatus, profile *contracts.ProjectProfile, remoteUser string) error
	}
	ctx := context.Background()
	_, hostRepo := setupBareAndClone(t)
	subBare := filepath.Join(t.TempDir(), "sub.git")
	_ = os.MkdirAll(subBare, 0o755)
	runHostGit(t, subBare, "init", "--bare", "-b", "main")
	subSeed := filepath.Join(t.TempDir(), "sub-seed")
	_ = os.MkdirAll(subSeed, 0o755)
	runHostGit(t, subSeed, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(subSeed, "s.txt"), []byte("s\n"), 0o644)
	runHostGit(t, subSeed, "add", "s.txt")
	runHostGit(t, subSeed, "commit", "-m", "sub")
	runHostGit(t, subSeed, "remote", "add", "origin", subBare)
	runHostGit(t, subSeed, "push", "-u", "origin", "main")

	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})
	reconciler, ok := any(mgr).(slotReconciler)
	if !ok {
		t.Fatal("expected *gitops.Manager to implement ReconcileSlotGitConfig")
	}
	appProf := &contracts.ProjectProfile{
		Version: contracts.ProfileJSONVersion, Auth: contracts.AuthModeApp, AppID: "777",
		GitUserName: "acme-bot[bot]", GitUserEmail: "77+acme-bot[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceRAM, SecretKey: "app-k",
	}
	tokProf := &contracts.ProjectProfile{
		Version: contracts.ProfileJSONVersion, Auth: contracts.AuthModeToken,
		GitUserName: "Dev Human", GitUserEmail: "88+devhuman@users.noreply.github.com",
		SecretSource: contracts.SecretSourceRAM, SecretKey: "tok-k",
		SigningSource: contracts.SigningSourceRAM, SigningKey: "sign-k",
	}
	repos, err := mgr.SetupSlotRepos(contracts.WithProfileAuth(ctx, appProf, nil), "slot-rec", hostRepo, []contracts.AdditionalRepoSpec{
		{RepoSlug: subBare, Name: "sub-repo", Mode: contracts.RepoModeRO},
	}, "")
	if err != nil {
		t.Fatalf("SetupSlotRepos: %v", err)
	}
	t.Cleanup(func() { _ = exec.Command("chmod", "-R", "u+w", filepath.Join(sim.root, "sub-repo")).Run() })
	mainDir, subDir := filepath.Join(sim.root, "my-app"), filepath.Join(sim.root, "sub-repo")

	for _, tc := range []struct{ user, wantKey, wantAllowed string }{
		{"root", "/root/.s" + "sh/container_signing", "/root/.s" + "sh/allowed_signers"},
		{"devuser", "/home/devuser/.s" + "sh/container_signing", "/home/devuser/.s" + "sh/allowed_signers"},
	} {
		if err := reconciler.ReconcileSlotGitConfig(ctx, "slot-rec", repos, tokProf, tc.user); err != nil {
			t.Fatalf("ReconcileSlotGitConfig token (%s): %v", tc.user, err)
		}
		for _, d := range []string{mainDir, subDir} {
			if runHostGit(t, d, "config", "user.name") != tokProf.GitUserName || runHostGit(t, d, "config", "user.email") != tokProf.GitUserEmail {
				t.Fatalf("%s identity mismatch", d)
			}
			if runHostGit(t, d, "config", "gpg.format") != "ssh" || runHostGit(t, d, "config", "commit.gpgsign") != "true" {
				t.Fatalf("%s ssh signing disabled", d)
			}
			if got := runHostGit(t, d, "config", "user.signingkey"); got != tc.wantKey || strings.HasSuffix(got, ".pub") {
				t.Fatalf("%s user.signingkey = %q, want private key %q", d, got, tc.wantKey)
			}
			if got := runHostGit(t, d, "config", "gpg.ssh.allowedSignersFile"); got != tc.wantAllowed {
				t.Fatalf("%s allowedSignersFile = %q, want %q", d, got, tc.wantAllowed)
			}
			if runHostGit(t, d, "config", "http.http://gateway-slot-rec:3129.proxy") != "" {
				t.Fatalf("%s proxy not empty", d)
			}
			assertAllThreeInsteadOf(t, d, "url.http://gateway-slot-rec:3129/github/.insteadOf")
			assertConfigUnset(t, d, "config", "--local", "--get-all", "url.ado::http://gateway-slot-rec:3129/github/.insteadOf")
		}
	}

	rootSSH, devSSH := filepath.Join(sim.fsRoot, "root", ".ssh"), filepath.Join(sim.fsRoot, "home", "devuser", ".ssh")
	for _, dir := range []string{rootSSH, devSSH} {
		_ = os.MkdirAll(dir, 0o700)
		for _, name := range []string{"container_signing", "container_signing.pub", "allowed_signers"} {
			_ = os.WriteFile(filepath.Join(dir, name), []byte("secret"), 0o600)
		}
	}
	runHostGit(t, mainDir, "config", "--file", filepath.Join(sim.home, ".gitconfig"), "user.signingkey", "/root/.s"+"sh/container_signing")
	runHostGit(t, mainDir, "config", "--file", filepath.Join(sim.fsRoot, "home", "devuser", ".gitconfig"), "gpg.ssh.allowedSignersFile", "/home/devuser/.s"+"sh/allowed_signers")
	runHostGit(t, mainDir, "config", "--file", filepath.Join(sim.fsRoot, "etc-gitconfig"), "gpg.ssh.allowedSignersFile", "/home/devuser/.s"+"sh/allowed_signers")

	if err := reconciler.ReconcileSlotGitConfig(ctx, "slot-rec", repos, appProf, "devuser"); err != nil {
		t.Fatalf("ReconcileSlotGitConfig app: %v", err)
	}
	for _, dir := range []string{rootSSH, devSSH} {
		for _, name := range []string{"container_signing", "container_signing.pub", "allowed_signers"} {
			if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
				t.Fatalf("expected %s/%s deleted on app mode transition, err=%v", dir, name, err)
			}
		}
	}
	assertConfigUnset(t, mainDir, "config", "--file", filepath.Join(sim.home, ".gitconfig"), "--get", "user.signingkey")
	assertConfigUnset(t, mainDir, "config", "--file", filepath.Join(sim.fsRoot, "home", "devuser", ".gitconfig"), "--get", "gpg.ssh.allowedSignersFile")
	assertConfigUnset(t, mainDir, "config", "--file", filepath.Join(sim.fsRoot, "etc-gitconfig"), "--get", "gpg.ssh.allowedSignersFile")
	for _, d := range []string{mainDir, subDir} {
		if runHostGit(t, d, "config", "commit.gpgsign") != "false" {
			t.Fatalf("%s commit.gpgsign != false", d)
		}
		assertAllThreeInsteadOf(t, d, "url.ado::http://gateway-slot-rec:3129/github/.insteadOf")
		assertConfigUnset(t, d, "config", "--local", "--get-all", "url.http://gateway-slot-rec:3129/github/.insteadOf")
		for _, k := range []string{"gpg.format", "user.signingkey", "gpg.ssh.allowedSignersFile"} {
			assertConfigUnset(t, d, "config", "--local", "--get", k)
		}
	}
}

func TestCheckUnpushedAuthorDriftMatrix(t *testing.T) {
	type driftChecker interface {
		CheckUnpushedAuthorDrift(ctx context.Context, slotID string, repos []contracts.RepoStatus, expectedEmail string) error
	}
	ctx := context.Background()
	_, hostRepo := setupBareAndClone(t)
	sim := newSlotSim(t)
	mgr := gitops.New(gitops.Config{DockerExec: sim.dockerExec})
	checker, ok := any(mgr).(driftChecker)
	if !ok {
		t.Fatal("expected *gitops.Manager to implement CheckUnpushedAuthorDrift")
	}
	repos, err := mgr.SetupSlotRepos(ctx, "slot-drift", hostRepo, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	slotMain := filepath.Join(sim.root, "my-app")
	if err := checker.CheckUnpushedAuthorDrift(ctx, "slot-drift", repos, "new-agent@example.com"); err != nil {
		t.Fatalf("expected zero drift on pushed commit, got %v", err)
	}

	runHostGit(t, slotMain, "checkout", "-b", "feat/side-no-upstream")
	_ = os.WriteFile(filepath.Join(slotMain, "side.txt"), []byte("side\n"), 0o644)
	runHostGit(t, slotMain, "add", "side.txt")
	runHostGit(t, slotMain, "commit", "--author=Old <old@example.com>", "-m", "side work")
	runHostGit(t, slotMain, "checkout", "main")

	driftErr := checker.CheckUnpushedAuthorDrift(ctx, "slot-drift", repos, "new-agent@example.com")
	if !contracts.IsCode(driftErr, contracts.ErrIdentityDrift) {
		t.Fatalf("expected ERR_IDENTITY_DRIFT for unpushed side branch, got %v", driftErr)
	}
	if ee, ok := contracts.AsEngineError(driftErr); !ok || !strings.Contains(ee.Hint, "push or discard unpushed commits authored by old@example.com") {
		t.Fatalf("missing old@example.com hint on ERR_IDENTITY_DRIFT: %+v", driftErr)
	}
	if err := checker.CheckUnpushedAuthorDrift(ctx, "slot-drift", repos, "old@example.com"); err != nil {
		t.Fatalf("expected matching author email to pass, got %v", err)
	}
	roRepos := []contracts.RepoStatus{{Name: repos[0].Name, Path: repos[0].Path, Mode: contracts.RepoModeRO, HasRemote: true}}
	if err := checker.CheckUnpushedAuthorDrift(ctx, "slot-drift", roRepos, "new-agent@example.com"); err != nil {
		t.Fatalf("expected RO repo to skip drift check, got %v", err)
	}

	localHost := filepath.Join(t.TempDir(), "pure-local")
	_ = os.MkdirAll(localHost, 0o755)
	runHostGit(t, localHost, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(localHost, "init.txt"), []byte("init\n"), 0o644)
	runHostGit(t, localHost, "add", "init.txt")
	runHostGit(t, localHost, "commit", "-m", "root")
	simLocal := newSlotSim(t)
	mgrLocal := gitops.New(gitops.Config{DockerExec: simLocal.dockerExec})
	localRepos, err := mgrLocal.SetupSlotRepos(ctx, "slot-local-drift", localHost, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := any(mgrLocal).(driftChecker).CheckUnpushedAuthorDrift(ctx, "slot-local-drift", localRepos, "different@example.com"); err != nil {
		t.Fatalf("expected initial root commit in pure-local repo not to drift, got %v", err)
	}
	slotLocal := filepath.Join(simLocal.root, "pure-local")
	_ = os.WriteFile(filepath.Join(slotLocal, "next.txt"), []byte("next\n"), 0o644)
	runHostGit(t, slotLocal, "config", "--local", "user.signingkey", "/nonexistent/container_signing")
	runHostGit(t, slotLocal, "add", "next.txt")
	runHostGit(t, slotLocal, "-c", "commit.gpgsign=false", "commit", "--author=OldLocal <old-local@example.com>", "-m", "local unpushed")
	if err := any(mgrLocal).(driftChecker).CheckUnpushedAuthorDrift(ctx, "slot-local-drift", localRepos, "different@example.com"); !contracts.IsCode(err, contracts.ErrIdentityDrift) {
		t.Fatalf("expected ERR_IDENTITY_DRIFT on post-root local commit, got %v", err)
	}
}
