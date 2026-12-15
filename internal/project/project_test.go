package project

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

	readmeBytes, err := os.ReadFile(filepath.Join(repo, ".devcontainer", "agent-devcontainer", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"hostRequirements.memory", "pin-vault add", "agent.env", "gh ssh-key add"} {
		if !strings.Contains(string(readmeBytes), want) {
			t.Fatalf("generated README.md missing %q", want)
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
		"src/main.go":    "package main\nfunc main() {}\n",
		".env":           "SECRET=123\n",
		"sub/prod.env":   "DB_PASS=abc\n",
		"certs/key.pem":  "PEM",
		"keys/dev.key":   "KEY",
		".git/config":    "[core]\n",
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
	if err := mkdirAllWithOwner(agentDir, 0o755, uid, gid, false); err != nil {
		t.Fatalf("mkdirAllWithOwner failed: %v", err)
	}
	secretPath := filepath.Join(agentDir, "agent.env")
	if err := os.WriteFile(secretPath, []byte("FORGE_AUTH=token\nFORGE_SECRET_SOURCE=ram\n"), 0o600); err != nil {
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
	// 4. Init on pre-existing 1000:1000 repo with 0600 agent.env preserves 0600 and chowns templates.
	existingRepo := filepath.Join(projectsRoot, "existing-host")
	if err := os.MkdirAll(filepath.Join(existingRepo, ".devcontainer", "agent-devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(existingRepo, ".devcontainer", "agent-devcontainer", "agent.env")
	if err := os.WriteFile(secretPath, []byte("FORGE_AUTH=token\nFORGE_SECRET_SOURCE=ram\n"), 0o600); err != nil {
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
		t.Fatalf("agent.env mode = %#o, want 0600", info.Mode().Perm())
	}
}
