package project

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func TestResolveIdentityCollisionAndConcurrency(t *testing.T) {
	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	mgr := NewManager(projectsRoot, stateDir)

	repoA := filepath.Join(projectsRoot, "client-a", "api")
	repoB := filepath.Join(projectsRoot, "client-b", "api")
	if err := os.MkdirAll(repoA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(repoB, 0o755); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var idA, idB *contracts.ProjectIdentity
	var errA, errB error

	wg.Add(2)
	go func() {
		defer wg.Done()
		idA, errA = mgr.ResolveIdentity(context.Background(), repoA)
	}()
	go func() {
		defer wg.Done()
		idB, errB = mgr.ResolveIdentity(context.Background(), repoB)
	}()
	wg.Wait()

	if errA != nil || errB != nil {
		t.Fatalf("ResolveIdentity errors: %v, %v", errA, errB)
	}
	if len(idA.ProjectKey) != 8 || len(idB.ProjectKey) != 8 || idA.ProjectKey == idB.ProjectKey {
		t.Fatalf("expected distinct 8-hex keys, got %q and %q", idA.ProjectKey, idB.ProjectKey)
	}
	if idA.ProjectLabel == idB.ProjectLabel {
		t.Fatalf("expected distinct sticky labels, both got %q", idA.ProjectLabel)
	}

	// Re-resolving repoA and repoB returns identical sticky labels.
	idA2, err := mgr.ResolveIdentity(context.Background(), repoA)
	if err != nil {
		t.Fatal(err)
	}
	if idA2.ProjectLabel != idA.ProjectLabel {
		t.Fatalf("label not sticky: %q vs %q", idA2.ProjectLabel, idA.ProjectLabel)
	}
}

func TestInitGeneratesTemplatesAndRespectsBaseConfig(t *testing.T) {
	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	repo := filepath.Join(projectsRoot, "svc")
	if err := os.MkdirAll(filepath.Join(repo, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".devcontainer", "devcontainer.json"), []byte(`{"image":"node:24"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(projectsRoot, stateDir)
	resp, err := mgr.Init(context.Background(), contracts.InitRequest{Project: repo})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}
	if len(resp.CreatedFiles) != 4 {
		t.Fatalf("expected 4 created files, got %v", resp.CreatedFiles)
	}

	dcBytes, err := os.ReadFile(filepath.Join(repo, ".devcontainer", "agent-devcontainer", "devcontainer.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(dcBytes), `"image"`) {
		t.Fatalf("expected overlay devcontainer.json without overriding image, got:\n%s", string(dcBytes))
	}

	gitignoreBytes, err := os.ReadFile(filepath.Join(repo, ".devcontainer", "agent-devcontainer", ".gitignore"))
	if err != nil {
		t.Fatal(err)
	}
	gitignoreText := string(gitignoreBytes)
	starIdx := strings.Index(gitignoreText, "\n*\n")
	if starIdx < 0 {
		t.Fatalf("generated .gitignore missing standalone '*' rule:\n%s", gitignoreText)
	}
	afterStar := gitignoreText[starIdx+3:]
	for _, pattern := range []string{
		"profile.json",
		"secrets/",
		".env",
		"*.env",
		".env.*",
		"*.pem",
		"*.key",
		"*.token",
		"*.pat",
		"*.secret",
		"id_rsa*",
		"id_ed25519*",
		"id_ecdsa*",
		"container_signing*",
	} {
		if !strings.Contains(afterStar, pattern+"\n") {
			t.Fatalf("generated .gitignore missing post-'*' secret rule %q:\n%s", pattern, gitignoreText)
		}
	}

	readmeBytes, err := os.ReadFile(filepath.Join(repo, ".devcontainer", "agent-devcontainer", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	readmeText := string(readmeBytes)
	for _, want := range []string{
		"hostRequirements.memory",
		"profile.json",
		"profile init --auth app",
		"profile init --auth token",
		"auth-unlock --key",
		"gh ssh-key add",
	} {
		if !strings.Contains(readmeText, want) {
			t.Fatalf("generated README.md missing %q:\n%s", want, readmeText)
		}
	}
	agentsBytes, err := os.ReadFile(filepath.Join(repo, ".devcontainer", "agent-devcontainer", "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	combinedTemplates := gitignoreText + "\n" + readmeText + "\n" + string(agentsBytes)
	for _, banned := range []string{
		"pin" + "-vault",
		"profiles" + ".json",
		"agent" + ".env",
		"SigningSource" + "Auto",
		"FORGE" + "_",
		"GIT_SIGNING" + "_",
	} {
		if strings.Contains(combinedTemplates, banned) {
			t.Fatalf("generated templates contain banned legacy token %q", banned)
		}
	}
}

func TestProjectCreateAndSetRemote(t *testing.T) {
	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	mgr := NewManager(projectsRoot, stateDir)

	res, err := mgr.Create(context.Background(), contracts.ProjectCreateRequest{Name: "fresh-app"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if res.Branch != "main" {
		t.Fatalf("expected branch main, got %q", res.Branch)
	}

	// Verify initial commit exists and branch is main.
	cmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	cmd.Dir = res.RepoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse failed: %v (%s)", err, string(out))
	}
	if strings.TrimSpace(string(out)) != "main" {
		t.Fatalf("expected HEAD on main, got %q", string(out))
	}

	// SetRemote adds and updates origin.
	sr, err := mgr.SetRemote(context.Background(), contracts.SetRemoteRequest{
		Project:   res.RepoRoot,
		RemoteURL: "https://github.com/example/fresh-app.git",
	})
	if err != nil {
		t.Fatalf("SetRemote add failed: %v", err)
	}
	if sr.RemoteURL != "https://github.com/example/fresh-app.git" {
		t.Fatalf("unexpected remote url: %q", sr.RemoteURL)
	}
	_, err = mgr.SetRemote(context.Background(), contracts.SetRemoteRequest{
		Project:   res.RepoRoot,
		RemoteURL: "git@github.com:example/fresh-app.git",
	})
	if err != nil {
		t.Fatalf("SetRemote update failed: %v", err)
	}

	// Invalid remote rejected.
	if _, err := mgr.SetRemote(context.Background(), contracts.SetRemoteRequest{
		Project:   res.RepoRoot,
		RemoteURL: "file:///etc/passwd",
	}); err == nil {
		t.Fatal("expected error for file:// remote_url")
	}
}

func TestProjectSyncStripsSecretsAndRejectsTraversal(t *testing.T) {
	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	mgr := NewManager(projectsRoot, stateDir)

	// Build tar.gz archive with safe files + secrets.
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	entries := map[string]string{
		"src/main.go":   "package main\nfunc main() {}\n",
		".env":          "SECRET=123\n",
		"sub/prod.env":  "DB_PASS=abc\n",
		"certs/key.pem": "PEM",
		"keys/dev.key":  "KEY",
		".git/config":   "[core]\n",
	}
	for name, body := range entries {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gw.Close()

	resp, err := mgr.Sync(context.Background(), contracts.ProjectSyncRequest{
		Name:          "synced-app",
		ArchiveBase64: base64.StdEncoding.EncodeToString(buf.Bytes()),
		RemoteURL:     "https://github.com/example/synced-app.git",
	})
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if !resp.InitialCommit {
		t.Fatal("expected initial commit to be created")
	}
	if len(resp.StrippedFiles) != 5 {
		t.Fatalf("expected 5 stripped secret/.git entries, got %v", resp.StrippedFiles)
	}
	if _, err := os.Stat(filepath.Join(resp.RepoRoot, "src", "main.go")); err != nil {
		t.Fatalf("expected src/main.go written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(resp.RepoRoot, ".env")); !os.IsNotExist(err) {
		t.Fatal("expected .env to be stripped")
	}

	// Reject path traversal in Files map.
	_, err = mgr.Sync(context.Background(), contracts.ProjectSyncRequest{
		Name: "evil-sync",
		Files: map[string]string{
			"../escape.txt": "nope",
		},
	})
	if !contracts.IsCode(err, contracts.ErrPathEscape) {
		t.Fatalf("expected ERR_PATH_ESCAPE, got %v", err)
	}
}

func TestProjectSync_ScopedProfileAndSecretStripping(t *testing.T) {
	mgr := NewManager(t.TempDir(), t.TempDir())
	files := map[string]string{
		"src/profile.json":                                   `{"app":"kept"}`,
		"pkg/id_generator.go":                                "package pkg\n",
		"pkg/container_runner.go":                            "package pkg\n",
		"pkg/container_signing.go":                           "package pkg\n",
		"pkg/id_rsa_helper.go":                               "package pkg\n",
		"secrets/public_fixture.txt":                         "fixture\n",
		".devcontainer/devcontainer.json":                    `{"image":"alpine:3.20"}`,
		".devcontainer/agent-devcontainer/devcontainer.json": `{"image":"alpine:3.20"}`,
		".devcontainer/profile.json":                         `{"version":1}`,
		".devcontainer/agent-devcontainer/profile.json":      `{"version":1}`,
		".devcontainer/agent-devcontainer/secrets/app.pem":   "SECRET_PEM",
		".devcontainer/agent-devcontainer/secrets/raw.txt":   "SECRET_RAW",
		".devcontainer/certs/server.pem":                     "DEV_PEM",
		".devcontainer/.env":                                 "DEV_ENV=1\n",
		".devcontainer/keys/id_rsa":                          "DEV_RSA",
		".DEVCONTAINER/agent-devcontainer/secrets/upper.txt": "SECRET_UPPER",
		".env.local":             "LOCAL_ENV=1\n",
		"config/api.token":       "tok",
		"config/user.pat":        "pat",
		"config/db.secret":       "sec",
		"keys/id_ed25519":        "priv",
		"keys/id_ed25519.pub":    "pub",
		"keys/id_rsa":            "rsa",
		"keys/id_ecdsa":          "ecdsa",
		"keys/container_signing": "cs",
		"nested/.git/HEAD":       "ref: refs/heads/main\n",
	}

	var archBuf bytes.Buffer
	gw := gzip.NewWriter(&archBuf)
	tw := tar.NewWriter(gw)
	for name, body := range map[string]string{
		"cmd/profile.json": `{"cli":"kept"}`,
		".devcontainer/agent-devcontainer/profile.json": `{"version":1}`,
		".devcontainer/secrets/arch.txt":                "SECRET_ARCH",
		"keys/arch.token":                               "ARCH_TOK",
	} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gw.Close()

	resp, err := mgr.Sync(context.Background(), contracts.ProjectSyncRequest{
		Name:          "scoped-sync",
		Files:         files,
		ArchiveBase64: base64.StdEncoding.EncodeToString(archBuf.Bytes()),
	})
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}

	for _, kept := range []string{
		"src/profile.json",
		"cmd/profile.json",
		"pkg/id_generator.go",
		"pkg/container_runner.go",
		"pkg/container_signing.go",
		"pkg/id_rsa_helper.go",
		"keys/id_ed25519.pub",
		"secrets/public_fixture.txt",
		".devcontainer/devcontainer.json",
		".devcontainer/agent-devcontainer/devcontainer.json",
	} {
		if _, err := os.Stat(filepath.Join(resp.RepoRoot, filepath.FromSlash(kept))); err != nil {
			t.Fatalf("expected non-secret path %q to be preserved: %v", kept, err)
		}
	}

	if got, err := os.ReadFile(filepath.Join(resp.RepoRoot, ".devcontainer", "agent-devcontainer", "profile.json")); !os.IsNotExist(err) {
		t.Fatalf("expected .devcontainer/agent-devcontainer/profile.json stripped, got %q err=%v", string(got), err)
	}
	for _, blocked := range []string{
		".devcontainer/profile.json",
		".devcontainer/agent-devcontainer/secrets/app.pem",
		".devcontainer/agent-devcontainer/secrets/raw.txt",
		".devcontainer/secrets/arch.txt",
		".devcontainer/certs/server.pem",
		".devcontainer/.env",
		".devcontainer/keys/id_rsa",
		".env.local",
		"config/api.token",
		"config/user.pat",
		"config/db.secret",
		"keys/id_ed25519",
		"keys/id_rsa",
		"keys/id_ecdsa",
		"keys/container_signing",
		"keys/arch.token",
	} {
		if _, err := os.Stat(filepath.Join(resp.RepoRoot, filepath.FromSlash(blocked))); !os.IsNotExist(err) {
			t.Fatalf("expected secret path %q stripped from repo root, err=%v", blocked, err)
		}
	}
}
func TestResolveIdentityOwnerRepoAndClientPaths(t *testing.T) {
	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	mgr := NewManager(projectsRoot, stateDir)
	ctx := context.Background()

	// Repo 1: PROJECTS_ROOT/foo with origin https://github.com/acme/foo-service.git
	fooRepo, err := mgr.Create(ctx, contracts.ProjectCreateRequest{Name: "foo"})
	if err != nil {
		t.Fatalf("Create foo: %v", err)
	}
	if _, err := mgr.SetRemote(ctx, contracts.SetRemoteRequest{
		Project:   fooRepo.RepoRoot,
		RemoteURL: "https://github.com/acme/foo-service.git",
	}); err != nil {
		t.Fatalf("SetRemote foo: %v", err)
	}

	// Repo 2: nested PROJECTS_ROOT/ws/repo with SSH origin git@github.com:org-x/nested-repo.git
	wsRepo := filepath.Join(projectsRoot, "ws", "repo")
	if err := os.MkdirAll(filepath.Join(wsRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRepo, ".git", "config"), []byte("[remote \"origin\"]\n\turl = git@github.com:org-x/nested-repo.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Repo 3: PROJECTS_ROOT/owner-dir/direct-repo (direct owner/repo directory)
	directRepo := filepath.Join(projectsRoot, "owner-dir", "direct-repo")
	if err := os.MkdirAll(directRepo, 0o755); err != nil {
		t.Fatal(err)
	}

	// Repo 4: PROJECTS_ROOT/local-only (no origin remote)
	localOnly, err := mgr.Create(ctx, contracts.ProjectCreateRequest{Name: "local-only"})
	if err != nil {
		t.Fatalf("Create local-only: %v", err)
	}

	// 1. owner/repo matching origin remote (case-insensitive, with and without .git)
	for _, ref := range []string{"acme/foo-service", "ACME/FOO-SERVICE", "acme/foo-service.git"} {
		id, err := mgr.ResolveIdentity(ctx, ref)
		if err != nil {
			t.Fatalf("ResolveIdentity(%q): %v", ref, err)
		}
		if id.CanonicalRoot != fooRepo.RepoRoot {
			t.Fatalf("ResolveIdentity(%q) = %q, want %q", ref, id.CanonicalRoot, fooRepo.RepoRoot)
		}
	}

	// 2. Nested 2-level repo matched via SSH origin remote
	idNested, err := mgr.LookupByKeyOrLabel(ctx, "org-x/nested-repo")
	if err != nil {
		t.Fatalf("LookupByKeyOrLabel(org-x/nested-repo): %v", err)
	}
	if idNested.ProjectKey == "" || !strings.HasSuffix(filepath.ToSlash(idNested.CanonicalRoot), "/ws/repo") {
		t.Fatalf("unexpected nested resolution: %+v", idNested)
	}

	// 3. Direct PROJECTS_ROOT/<owner>/<repo>
	idDirect, err := mgr.ResolveIdentity(ctx, "owner-dir/direct-repo")
	if err != nil {
		t.Fatalf("ResolveIdentity(owner-dir/direct-repo): %v", err)
	}
	if !strings.HasSuffix(filepath.ToSlash(idDirect.CanonicalRoot), "/owner-dir/direct-repo") {
		t.Fatalf("unexpected direct resolution: %+v", idDirect)
	}

	// 4. Fallback PROJECTS_ROOT/<repo> when origin is unset vs conflicting origin rejection
	idLocal, err := mgr.ResolveIdentity(ctx, "any-owner/local-only")
	if err != nil {
		t.Fatalf("ResolveIdentity(any-owner/local-only): %v", err)
	}
	if idLocal.CanonicalRoot != localOnly.RepoRoot {
		t.Fatalf("expected %q, got %q", localOnly.RepoRoot, idLocal.CanonicalRoot)
	}
	// Conflicting origin: PROJECTS_ROOT/foo has origin acme/foo-service, NOT other/foo.
	if _, err := mgr.ResolveIdentity(ctx, "other/foo"); !contracts.IsCode(err, contracts.ErrProjectNotFound) {
		t.Fatalf("expected ERR_PROJECT_NOT_FOUND for conflicting owner/repo, got %v", err)
	}

	// 5. Client paths mapped to PROJECTS_ROOT
	clientCases := []struct {
		input    string
		wantRoot string
	}{
		{`C:\Users\alice\IdeaProjects\ws\repo`, idNested.CanonicalRoot},
		{`C:/Users/alice/Projects/foo`, fooRepo.RepoRoot},
		{`\\wsl.localhost\Ubuntu\home\user\Projects\foo`, fooRepo.RepoRoot},
		{`/Users/alice/Projects/foo`, fooRepo.RepoRoot},
		{`/opt/projects/ws/repo`, idNested.CanonicalRoot},
		{`C:\Users\alice\CustomDir\local-only`, localOnly.RepoRoot},
	}
	for _, tc := range clientCases {
		id, err := mgr.ResolveIdentity(ctx, tc.input)
		if err != nil {
			t.Fatalf("ResolveIdentity(%q) failed: %v", tc.input, err)
		}
		if id.CanonicalRoot != tc.wantRoot {
			t.Fatalf("ResolveIdentity(%q) = %q, want %q", tc.input, id.CanonicalRoot, tc.wantRoot)
		}
	}

	// 6. Traversal rejection
	for _, bad := range []string{"../escape", `C:\Users\alice\Projects\..\escape`, "acme/../foo"} {
		_, err := mgr.ResolveIdentity(ctx, bad)
		if !contracts.IsCode(err, contracts.ErrPathEscape) {
			t.Fatalf("expected ERR_PATH_ESCAPE for %q, got %v", bad, err)
		}
	}
}

func TestRunGitPassesSafeDirectory(t *testing.T) {
	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	var recorded [][]string

	mgr := NewManager(projectsRoot, stateDir)
	mgr.gitExec = func(ctx context.Context, dir string, args ...string) error {
		copyArgs := append([]string(nil), args...)
		recorded = append(recorded, copyArgs)
		return runGit(ctx, dir, args...)
	}

	ctx := context.Background()
	created, err := mgr.Create(ctx, contracts.ProjectCreateRequest{Name: "safe-create"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if _, err := mgr.SetRemote(ctx, contracts.SetRemoteRequest{
		Project:   created.RepoRoot,
		RemoteURL: "https://github.com/example/safe-create.git",
	}); err != nil {
		t.Fatalf("SetRemote failed: %v", err)
	}
	if _, err := mgr.Sync(ctx, contracts.ProjectSyncRequest{
		Name:  "safe-sync",
		Files: map[string]string{"README.md": "hi\n"},
	}); err != nil {
		t.Fatalf("Sync failed: %v", err)
	}

	if len(recorded) == 0 {
		t.Fatal("expected recorded git commands")
	}
	for i, args := range recorded {
		if len(args) < 2 || args[0] != "-c" || args[1] != "safe.directory=*" {
			t.Fatalf("git call %d missing leading -c safe.directory=*: %v", i, args)
		}
	}
}

func TestHostOwnershipHelpersAndPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		if isRootProcess() {
			t.Fatal("expected isRootProcess=false on windows")
		}
		if _, _, ok := ownerUIDGID(t.TempDir()); ok {
			t.Fatal("expected ownerUIDGID ok=false on windows")
		}
		return
	}

	dir := t.TempDir()
	uid, gid, ok := ownerUIDGID(dir)
	if !ok {
		t.Fatalf("expected ownerUIDGID to succeed on %s", runtime.GOOS)
	}

	agentDir := filepath.Join(dir, ".devcontainer", "agent-devcontainer")
	secretsDir := filepath.Join(agentDir, "secrets")
	if err := mkdirAllWithOwner(secretsDir, 0o755, uid, gid, false); err != nil {
		t.Fatalf("mkdirAllWithOwner failed: %v", err)
	}
	secretPath := filepath.Join(secretsDir, "github-app.pem")
	if err := os.WriteFile(secretPath, []byte("TEST_PRIVATE_KEY_PLACEHOLDER\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secretPath, 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(agentDir, "secret-link")
	if err := os.Symlink(secretPath, linkPath); err != nil {
		t.Fatal(err)
	}

	chownPathRecursive(dir, uid, gid)

	info, err := os.Lstat(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions preserved, got %#o", info.Mode().Perm())
	}
	linkInfo, err := os.Lstat(linkPath)
	if err != nil {
		t.Fatal(err)
	}
	if linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatal("expected symlink to remain a symlink")
	}
}

func TestRootWritesMatchHostUIDGID(t *testing.T) {
	if runtime.GOOS == "windows" || !isRootProcess() {
		t.Skip("requires Unix euid=0 to test real Lchown ownership transfer")
	}

	const wantUID = 1000
	const wantGID = 1000

	projectsRoot := t.TempDir()
	if err := os.Lchown(projectsRoot, wantUID, wantGID); err != nil {
		t.Skipf("cannot lchown temp dir to %d:%d: %v", wantUID, wantGID, err)
	}
	stateDir := t.TempDir()
	mgr := NewManager(projectsRoot, stateDir)
	ctx := context.Background()

	// 1. Create under 1000:1000 PROJECTS_ROOT.
	created, err := mgr.Create(ctx, contracts.ProjectCreateRequest{Name: "host-owned"})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	// 2. SetRemote updates .git/config and keeps 1000:1000 ownership.
	if _, err := mgr.SetRemote(ctx, contracts.SetRemoteRequest{
		Project:   created.RepoRoot,
		RemoteURL: "https://github.com/example/host-owned.git",
	}); err != nil {
		t.Fatalf("SetRemote failed: %v", err)
	}
	// 3. Sync writes files, .devcontainer, and .git with 1000:1000 ownership.
	synced, err := mgr.Sync(ctx, contracts.ProjectSyncRequest{
		Name:  "synced-host-owned",
		Files: map[string]string{"src/app.go": "package main\n"},
	})
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	// 4. Init on pre-existing 1000:1000 repo with 0600 secret file preserves 0600 and chowns templates.
	existingRepo := filepath.Join(projectsRoot, "existing-host")
	if err := os.MkdirAll(filepath.Join(existingRepo, ".devcontainer", "agent-devcontainer", "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(existingRepo, ".devcontainer", "agent-devcontainer", "secrets", "github-app.pem")
	if err := os.WriteFile(secretPath, []byte("TEST_PRIVATE_KEY_PLACEHOLDER\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	chownPathRecursive(existingRepo, wantUID, wantGID)
	initResp, err := mgr.Init(ctx, contracts.InitRequest{Project: existingRepo})
	if err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	checkOwned := func(p string) {
		t.Helper()
		u, g, ok := ownerUIDGID(p)
		if !ok || u != wantUID || g != wantGID {
			t.Fatalf("path %s owned by %d:%d (ok=%v), want %d:%d", p, u, g, ok, wantUID, wantGID)
		}
	}

	checkOwned(created.RepoRoot)
	checkOwned(filepath.Join(created.RepoRoot, ".devcontainer"))
	checkOwned(filepath.Join(created.RepoRoot, ".devcontainer", "agent-devcontainer", "devcontainer.json"))
	checkOwned(filepath.Join(created.RepoRoot, ".git", "config"))
	checkOwned(filepath.Join(created.RepoRoot, ".git", "HEAD"))
	checkOwned(filepath.Join(synced.RepoRoot, "src"))
	checkOwned(filepath.Join(synced.RepoRoot, "src", "app.go"))
	checkOwned(filepath.Join(synced.RepoRoot, ".git", "HEAD"))
	for _, f := range initResp.CreatedFiles {
		checkOwned(f)
	}
	info, err := os.Lstat(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secret file mode = %#o, want 0600", info.Mode().Perm())
	}
}

func runTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "safe.directory=*"}, args...)
	if len(args) > 0 && args[0] == "commit" {
		full = append([]string{"-c", "safe.directory=*", "-c", "commit.gpgsign=false"}, args...)
	}
	cmd := exec.Command("git", full...)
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

func findGitHTTPBackend(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skipf("git --exec-path unavailable: %v", err)
	}
	backend := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
	if runtime.GOOS == "windows" {
		backend += ".exe"
	}
	if _, err := os.Stat(backend); err != nil {
		t.Skipf("git-http-backend not found at %s: %v", backend, err)
	}
	return backend
}

func startTestGitHTTPServer(t *testing.T, reposRoot string, expectedToken string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	backend := findGitHTTPBackend(t)
	var hits atomic.Int32
	var expectedAuth string
	if expectedToken != "" {
		expectedAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+expectedToken))
	}

	handler := &cgi.Handler{
		Path: backend,
		Env: []string{
			"GIT_PROJECT_ROOT=" + reposRoot,
			"GIT_HTTP_EXPORT_ALL=1",
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if expectedAuth != "" && r.Header.Get("Authorization") != expectedAuth {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func createBareRepoWithSeed(t *testing.T, reposRoot, owner, repo string) (bareDir, workDir string) {
	t.Helper()
	bareDir = filepath.Join(reposRoot, owner, repo+".git")
	if err := os.MkdirAll(bareDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bareDir, "init", "--bare", "-b", "main")
	runTestGit(t, bareDir, "config", "http.receivepack", "true")

	workDir = filepath.Join(t.TempDir(), repo+"-seed")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, workDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(workDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, workDir, "add", "README.md")
	runTestGit(t, workDir, "commit", "-m", "initial commit")
	runTestGit(t, workDir, "remote", "add", "origin", bareDir)
	runTestGit(t, workDir, "push", "-u", "origin", "main")
	return bareDir, workDir
}

func TestNormalizeCloneSpecValidationAndNormalization(t *testing.T) {
	mgr := NewManager(t.TempDir(), t.TempDir())

	validCases := []struct {
		in        string
		wantURL   string
		wantOwner string
		wantRepo  string
		wantKey   string
	}{
		{
			in:        "hanzhad/my-app",
			wantURL:   "https://github.com/hanzhad/my-app.git",
			wantOwner: "hanzhad",
			wantRepo:  "my-app",
			wantKey:   "http.https://github.com/.extraheader",
		},
		{
			in:        "hanzhad/my-app.git",
			wantURL:   "https://github.com/hanzhad/my-app.git",
			wantOwner: "hanzhad",
			wantRepo:  "my-app",
			wantKey:   "http.https://github.com/.extraheader",
		},
		{
			in:        "https://github.com/orgA/svc.git",
			wantURL:   "https://github.com/orgA/svc.git",
			wantOwner: "orgA",
			wantRepo:  "svc",
			wantKey:   "http.https://github.com/.extraheader",
		},
		{
			in:        "http://127.0.0.1:8080/orgA/svc.git",
			wantURL:   "http://127.0.0.1:8080/orgA/svc.git",
			wantOwner: "orgA",
			wantRepo:  "svc",
			wantKey:   "http.http://127.0.0.1:8080/.extraheader",
		},
		{
			in:        "ssh://git@github.com/orgA/svc.git",
			wantURL:   "ssh://git@github.com/orgA/svc.git",
			wantOwner: "orgA",
			wantRepo:  "svc",
			wantKey:   "",
		},
		{
			in:        "git@github.com:orgA/svc.git",
			wantURL:   "git@github.com:orgA/svc.git",
			wantOwner: "orgA",
			wantRepo:  "svc",
			wantKey:   "",
		},
	}

	for _, tc := range validCases {
		spec, err := mgr.normalizeCloneSpec(tc.in)
		if err != nil {
			t.Fatalf("normalizeCloneSpec(%q) unexpected error: %v", tc.in, err)
		}
		if spec.CloneURL != tc.wantURL || spec.Owner != tc.wantOwner || spec.Repo != tc.wantRepo || spec.ExtraHeaderKey != tc.wantKey {
			t.Fatalf("normalizeCloneSpec(%q) = %+v, want url=%q owner=%q repo=%q key=%q",
				tc.in, spec, tc.wantURL, tc.wantOwner, tc.wantRepo, tc.wantKey)
		}
	}

	invalidCases := []string{
		"",
		"   ",
		"owner/repo name",
		"https://github.com/owner/repo name.git",
		"file:///etc/passwd",
		"FILE:///tmp/repo.git",
		"../escape",
		"owner/../repo",
		"https://github.com/owner/../repo.git",
		"git@github.com:../repo.git",
		"https://ghp_secret123456@github.com/owner/repo.git",
		"ftp://example.com/owner/repo.git",
		"/local/abs/path",
	}
	for _, bad := range invalidCases {
		if _, err := mgr.normalizeCloneSpec(bad); err == nil {
			t.Fatalf("normalizeCloneSpec(%q) expected error, got nil", bad)
		}
	}
}

func validTestTokenProfile(secretSource contracts.SecretSource, keyOrFile string) *contracts.ProjectProfile {
	p := &contracts.ProjectProfile{
		Version:       1,
		Auth:          contracts.AuthModeToken,
		GitUserName:   "Demo Agent",
		GitUserEmail:  "101+demo-agent@users.noreply.github.com",
		SecretSource:  secretSource,
		SigningSource: contracts.SigningSourceRAM,
		SigningKey:    "demo-sign",
	}
	if secretSource == contracts.SecretSourceRAM {
		p.SecretKey = keyOrFile
	} else {
		p.SecretFile = keyOrFile
	}
	return p
}

func TestCloneAndEnsureRepoHTTPAuthRAMLockedAndNoTokenPersistence(t *testing.T) {
	ctx := context.Background()
	remoteRoot := t.TempDir()
	_, seedWork := createBareRepoWithSeed(t, remoteRoot, "orgA", "private-app")
	initialSHA := runTestGit(t, seedWork, "rev-parse", "HEAD")

	const secretTok = "ghp_ramSecretToken987654"
	srv, hits := startTestGitHTTPServer(t, remoteRoot, secretTok)

	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	mgr := NewManager(projectsRoot, stateDir)
	mgr.cloneBaseURL = srv.URL

	// 0. Nil profile on Clone, uncloned EnsureRepo, and uncloned Init fails fast with ERR_IDENTITY_MISSING before HTTP/git.
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"clone_nil_profile", func() error {
			_, err := mgr.Clone(ctx, contracts.ProjectCloneRequest{Repo: "orgA/private-app"})
			return err
		}},
		{"ensure_uncloned_nil_profile", func() error {
			_, err := mgr.EnsureRepo(ctx, "orgA/private-app", "")
			return err
		}},
		{"init_uncloned_nil_profile", func() error {
			_, err := mgr.Init(ctx, contracts.InitRequest{Project: "orgA/private-app"})
			return err
		}},
	} {
		if err := tc.run(); !contracts.IsCode(err, contracts.ErrIdentityMissing) {
			t.Fatalf("%s: expected ERR_IDENTITY_MISSING, got %v", tc.name, err)
		}
		if hits.Load() != 0 {
			t.Fatalf("%s: expected 0 HTTP hits on ERR_IDENTITY_MISSING fail-fast, got %d", tc.name, hits.Load())
		}
		if fileExists(filepath.Join(projectsRoot, "orgA", "private-app")) {
			t.Fatalf("%s: expected no mirror directory created on fail-fast", tc.name)
		}
	}

	// Invalid profile schema fails fast with ERR_INVALID_ARGUMENT before HTTP/git.
	badProf := &contracts.ProjectProfile{Version: 2, Auth: contracts.AuthModeToken}
	if _, err := mgr.Clone(ctx, contracts.ProjectCloneRequest{Repo: "orgA/private-app", Profile: badProf}); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT on invalid profile, got %v", err)
	}
	if _, err := mgr.Init(ctx, contracts.InitRequest{Project: "orgA/private-app", Profile: badProf}); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT on invalid Init profile, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP hits on invalid profile fail-fast, got %d", hits.Load())
	}

	locked := true
	mgr.SetTokenResolver(func(rCtx context.Context, _ string) (string, string, bool, error) {
		prof, creds := contracts.ProfileAuthFromContext(rCtx)
		if prof == nil {
			return "", "", false, nil
		}
		if prof.SecretSource == contracts.SecretSourceFile {
			if creds == nil || strings.TrimSpace(creds.ForgeSecret) == "" {
				return "", "", false, contracts.NewError(contracts.ErrIdentityMissing, "missing file credential")
			}
			return strings.TrimSpace(creds.ForgeSecret), "", false, nil
		}
		if locked {
			return "", prof.SecretKey, true, nil
		}
		return secretTok, prof.SecretKey, false, nil
	})

	ramProf := validTestTokenProfile(contracts.SecretSourceRAM, "orgA-agent")

	// 1. Locked RAM key fails fast with ERR_RAM_LOCKED and zero HTTP probes.
	_, err := mgr.Clone(ctx, contracts.ProjectCloneRequest{Repo: "orgA/private-app", Profile: ramProf})
	if !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED when RAM locked, got %v", err)
	}
	ee, _ := contracts.AsEngineError(err)
	if ee.Key != "orgA-agent" || !strings.Contains(ee.Hint, "auth-unlock --key orgA-agent") {
		t.Fatalf("unexpected ERR_RAM_LOCKED metadata: %+v", ee)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP hits on locked fail-fast, got %d", hits.Load())
	}

	// 2. Unlocked RAM profile clones into PROJECTS_ROOT/orgA/private-app via GIT_CONFIG_COUNT.
	locked = false
	resp, err := mgr.Clone(ctx, contracts.ProjectCloneRequest{Repo: "orgA/private-app", Profile: ramProf})
	if err != nil {
		t.Fatalf("Clone failed: %v", err)
	}
	if !resp.Cloned {
		t.Fatal("expected Cloned=true on fresh clone")
	}
	wantRoot := filepath.Join(projectsRoot, "orgA", "private-app")
	if canonWant, err := canonicalizePath(wantRoot); err == nil {
		wantRoot = canonWant
	}
	if resp.RepoRoot != wantRoot {
		t.Fatalf("RepoRoot = %q, want %q", resp.RepoRoot, wantRoot)
	}
	if resp.Branch != "main" {
		t.Fatalf("Branch = %q, want main", resp.Branch)
	}
	if !fileExists(filepath.Join(resp.RepoRoot, ".git", "ado-mirror")) {
		t.Fatal("expected .git/ado-mirror marker on cloned mirror")
	}

	// Token must never be persisted to .git/config.
	cfgBytes, err := os.ReadFile(filepath.Join(resp.RepoRoot, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	cfgText := string(cfgBytes)
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + secretTok))
	for _, forbidden := range []string{secretTok, basic, "extraheader", "Authorization", "x-access-token"} {
		if strings.Contains(cfgText, forbidden) {
			t.Fatalf(".git/config leaked %q:\n%s", forbidden, cfgText)
		}
	}
	if gotSHA := runTestGit(t, resp.RepoRoot, "rev-parse", "HEAD"); gotSHA != initialSHA {
		t.Fatalf("cloned HEAD = %s, want %s", gotSHA, initialSHA)
	}

	// 3. Upstream commit -> second Clone with file-mode EphemeralCredentials updates mirror and zeroes Credentials.
	if err := os.WriteFile(filepath.Join(seedWork, "next.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, seedWork, "add", "next.txt")
	runTestGit(t, seedWork, "commit", "-m", "second commit")
	runTestGit(t, seedWork, "push", "origin", "main")
	secondSHA := runTestGit(t, seedWork, "rev-parse", "HEAD")

	fileProf := validTestTokenProfile(contracts.SecretSourceFile, "secrets/forge.pat")
	ephCreds := &contracts.EphemeralCredentials{ForgeSecret: secretTok}
	resp2, err := mgr.Clone(ctx, contracts.ProjectCloneRequest{
		Repo:        "orgA/private-app",
		Profile:     fileProf,
		Credentials: ephCreds,
	})
	if err != nil {
		t.Fatalf("second Clone failed: %v", err)
	}
	if resp2.Cloned {
		t.Fatal("expected Cloned=false on existing matching mirror")
	}
	if ephCreds.ForgeSecret != "" {
		t.Fatalf("expected EphemeralCredentials zero-cleared after Clone, got %q", ephCreds.ForgeSecret)
	}
	if gotSHA := runTestGit(t, resp2.RepoRoot, "rev-parse", "HEAD"); gotSHA != secondSHA {
		t.Fatalf("updated HEAD = %s, want %s", gotSHA, secondSHA)
	}

	// Existing mirror Clone without profile still rejects with ERR_IDENTITY_MISSING.
	if _, err := mgr.Clone(ctx, contracts.ProjectCloneRequest{Repo: "orgA/private-app"}); !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ERR_IDENTITY_MISSING on strict refresh Clone without profile, got %v", err)
	}

	// 4. Token redaction on clone error (wrong token triggers 404 from test server).
	wrongCreds := &contracts.EphemeralCredentials{ForgeSecret: "ghp_wrongSecretValue999"}
	_, err = mgr.Clone(ctx, contracts.ProjectCloneRequest{
		Repo:        "orgA/missing-repo",
		Profile:     fileProf,
		Credentials: wrongCreds,
	})
	if err == nil {
		t.Fatal("expected error cloning missing-repo")
	}
	if strings.Contains(err.Error(), "ghp_wrongSecretValue999") {
		t.Fatalf("error leaked secret token: %v", err)
	}
}

func TestCloneConcurrencyPerRepoLock(t *testing.T) {
	const tok = "ghp_concurrentToken12345"
	prof := validTestTokenProfile(contracts.SecretSourceRAM, "team-key")
	ctx := contracts.WithProfileAuth(context.Background(), prof, nil)
	remoteRoot := t.TempDir()
	createBareRepoWithSeed(t, remoteRoot, "team", "concurrent-app")
	srv, _ := startTestGitHTTPServer(t, remoteRoot, tok)

	mgr := NewManager(t.TempDir(), t.TempDir())
	mgr.cloneBaseURL = srv.URL
	mgr.SetTokenResolver(func(rCtx context.Context, _ string) (string, string, bool, error) {
		if p, _ := contracts.ProfileAuthFromContext(rCtx); p != nil {
			return tok, p.SecretKey, false, nil
		}
		return "", "", false, nil
	})

	const workers = 6
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	clonedCount := atomic.Int32{}

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				res, err := mgr.Clone(ctx, contracts.ProjectCloneRequest{Repo: "team/concurrent-app", Profile: prof})
				if err != nil {
					errs <- err
					return
				}
				if res.Cloned {
					clonedCount.Add(1)
				}
			} else {
				if _, err := mgr.EnsureRepo(ctx, "team/concurrent-app", ""); err != nil {
					errs <- err
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent Clone/EnsureRepo failed: %v", err)
	}
	if clonedCount.Load() > 1 {
		t.Fatalf("expected at most 1 fresh clone across concurrent callers, got %d", clonedCount.Load())
	}
}

func TestEnsureRepoEmptyRemoteOriginFirstDirtyCheckoutOfflineAndInit(t *testing.T) {
	const tok = "ghp_ensureRepoToken77777"
	prof := validTestTokenProfile(contracts.SecretSourceRAM, "orgA-key")
	authCtx := contracts.WithProfileAuth(context.Background(), prof, nil)
	remoteRoot := t.TempDir()

	// Empty / unborn bare repo.
	emptyBare := filepath.Join(remoteRoot, "orgA", "empty-repo.git")
	if err := os.MkdirAll(emptyBare, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, emptyBare, "init", "--bare", "-b", "main")
	runTestGit(t, emptyBare, "config", "http.receivepack", "true")

	// Populated bare repo for orgA/app.
	_, seedA := createBareRepoWithSeed(t, remoteRoot, "orgA", "app")
	srv, _ := startTestGitHTTPServer(t, remoteRoot, tok)

	projectsRoot := t.TempDir()
	stateDir := t.TempDir()
	var warnBuf bytes.Buffer
	mgr := NewManager(projectsRoot, stateDir)
	mgr.cloneBaseURL = srv.URL
	mgr.warnWriter = &warnBuf
	mgr.SetTokenResolver(func(rCtx context.Context, _ string) (string, string, bool, error) {
		if p, _ := contracts.ProfileAuthFromContext(rCtx); p != nil {
			if p.SecretSource == contracts.SecretSourceFile {
				_, c := contracts.ProfileAuthFromContext(rCtx)
				if c != nil && c.ForgeSecret != "" {
					return c.ForgeSecret, "", false, nil
				}
			}
			return tok, p.SecretKey, false, nil
		}
		return "", "", false, nil
	})

	// 1. Empty/unborn remote repo clones and updates cleanly without failing on missing HEAD.
	emptyRes, err := mgr.Clone(authCtx, contracts.ProjectCloneRequest{Repo: "orgA/empty-repo", Profile: prof})
	if err != nil {
		t.Fatalf("Clone empty repo failed: %v", err)
	}
	if !emptyRes.Cloned {
		t.Fatal("expected Cloned=true for empty repo")
	}
	if _, err := mgr.EnsureRepo(authCtx, "orgA/empty-repo", ""); err != nil {
		t.Fatalf("EnsureRepo on empty repo failed: %v", err)
	}
	emptySeed := filepath.Join(t.TempDir(), "empty-seed")
	if err := os.MkdirAll(emptySeed, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, emptySeed, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(emptySeed, "init.txt"), []byte("first\n"), 0o644)
	runTestGit(t, emptySeed, "add", "init.txt")
	runTestGit(t, emptySeed, "commit", "-m", "first commit")
	runTestGit(t, emptySeed, "remote", "add", "origin", emptyBare)
	runTestGit(t, emptySeed, "push", "-u", "origin", "main")
	firstEmptySHA := runTestGit(t, emptySeed, "rev-parse", "HEAD")

	emptyID, err := mgr.EnsureRepo(authCtx, "orgA/empty-repo", "")
	if err != nil {
		t.Fatalf("EnsureRepo after initial commit on empty repo failed: %v", err)
	}
	if got := runTestGit(t, emptyID.CanonicalRoot, "rev-parse", "HEAD"); got != firstEmptySHA {
		t.Fatalf("empty repo mirror HEAD = %s, want %s", got, firstEmptySHA)
	}

	// 2. Origin-first resolution: PROJECTS_ROOT/app belongs to orgB/app -> EnsureRepo("orgA/app") must NOT collide.
	orgBApp := filepath.Join(projectsRoot, "app")
	if err := os.MkdirAll(orgBApp, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, orgBApp, "init", "-b", "main")
	_ = os.WriteFile(filepath.Join(orgBApp, "b.txt"), []byte("orgB\n"), 0o644)
	runTestGit(t, orgBApp, "add", "b.txt")
	runTestGit(t, orgBApp, "commit", "-m", "orgB init")
	runTestGit(t, orgBApp, "remote", "add", "origin", "https://github.com/orgB/app.git")

	idA, err := mgr.EnsureRepo(authCtx, "orgA/app", "")
	if err != nil {
		t.Fatalf("EnsureRepo(orgA/app) failed: %v", err)
	}
	wantA, _ := canonicalizePath(filepath.Join(projectsRoot, "orgA", "app"))
	if idA.CanonicalRoot != wantA {
		t.Fatalf("EnsureRepo(orgA/app) = %q, want %q (must not collide with orgB/app)", idA.CanonicalRoot, wantA)
	}

	idHint, err := mgr.EnsureRepo(authCtx, `C:\Users\alice\Projects\app`, fmt.Sprintf("%s/orgA/app.git", srv.URL))
	if err != nil {
		t.Fatalf("EnsureRepo(clientPath, remoteHint) failed: %v", err)
	}
	if idHint.CanonicalRoot != wantA {
		t.Fatalf("EnsureRepo(clientPath, remoteHint) = %q, want %q", idHint.CanonicalRoot, wantA)
	}

	// 3. Dirty user bind-mount checkout: fetch refs without overwriting uncommitted local edits.
	_, seedDirty := createBareRepoWithSeed(t, remoteRoot, "orgC", "dirty-bind")
	bindRepo := filepath.Join(projectsRoot, "orgC-bind")
	bindEnv := buildGitEnv(extraHeaderKeyForURL(srv.URL), tok)
	if _, stderr, cErr := mgr.runGitCmd(context.Background(), projectsRoot, bindEnv, "clone", fmt.Sprintf("%s/orgC/dirty-bind.git", srv.URL), bindRepo); cErr != nil {
		t.Fatalf("clone dirty-bind failed: %v (%s)", cErr, stderr)
	}
	_ = os.WriteFile(filepath.Join(bindRepo, "README.md"), []byte("uncommitted local edit\n"), 0o644)

	_ = os.WriteFile(filepath.Join(seedDirty, "upstream.txt"), []byte("new\n"), 0o644)
	runTestGit(t, seedDirty, "add", "upstream.txt")
	runTestGit(t, seedDirty, "commit", "-m", "upstream commit")
	runTestGit(t, seedDirty, "push", "origin", "main")
	upstreamSHA := runTestGit(t, seedDirty, "rev-parse", "HEAD")

	if _, err := mgr.EnsureRepo(authCtx, bindRepo, ""); err != nil {
		t.Fatalf("EnsureRepo on dirty bind checkout failed: %v", err)
	}
	gotReadme, _ := os.ReadFile(filepath.Join(bindRepo, "README.md"))
	if string(gotReadme) != "uncommitted local edit\n" {
		t.Fatalf("dirty local edit was overwritten: %q", string(gotReadme))
	}
	if gotRemoteSHA := runTestGit(t, bindRepo, "rev-parse", "origin/main"); gotRemoteSHA != upstreamSHA {
		t.Fatalf("expected origin/main fetched to %s, got %s", upstreamSHA, gotRemoteSHA)
	}

	// 4. Offline existing repo without locked RAM key logs warning to stderr and continues with cached HEAD.
	warnBuf.Reset()
	if _, err := mgr.EnsureRepo(authCtx, orgBApp, ""); err != nil {
		t.Fatalf("EnsureRepo on offline existing repo should continue with cached HEAD, got %v", err)
	}
	if !strings.Contains(warnBuf.String(), "warning:") {
		t.Fatalf("expected warning logged on offline fetch failure, got %q", warnBuf.String())
	}

	// 5. Manager.Init with uncloned owner/repo slug requires req.Profile, auto-clones with WithProfileAuth, and zeroes Credentials.
	_, _ = seedA, srv
	createBareRepoWithSeed(t, remoteRoot, "orgA", "init-me")
	if _, err := mgr.Init(context.Background(), contracts.InitRequest{Project: "orgA/init-me"}); !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ERR_IDENTITY_MISSING on uncloned Init without Profile, got %v", err)
	}
	initCreds := &contracts.EphemeralCredentials{ForgeSecret: tok}
	initResp, err := mgr.Init(context.Background(), contracts.InitRequest{
		Project:     "orgA/init-me",
		Profile:     validTestTokenProfile(contracts.SecretSourceFile, "secrets/init.pat"),
		Credentials: initCreds,
	})
	if err != nil {
		t.Fatalf("Init(owner/repo) with Profile failed: %v", err)
	}
	if initCreds.ForgeSecret != "" {
		t.Fatalf("expected Init to zero-clear EphemeralCredentials, got %q", initCreds.ForgeSecret)
	}
	if len(initResp.CreatedFiles) != 4 {
		t.Fatalf("expected 4 created template files after auto-clone Init, got %v", initResp.CreatedFiles)
	}
	if !fileExists(filepath.Join(initResp.RepoRoot, ".git", "ado-mirror")) {
		t.Fatal("expected Init(owner/repo) to auto-clone mirror first")
	}
}
