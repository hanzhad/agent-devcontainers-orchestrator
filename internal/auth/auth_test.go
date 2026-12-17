package auth_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/auth"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func writeAgentEnv(t *testing.T, root, content string, mode os.FileMode) string {
	t.Helper()
	dir := filepath.Join(root, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir agent-devcontainer: %v", err)
	}
	p := filepath.Join(dir, "agent.env")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatalf("write agent.env: %v", err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatalf("chmod agent.env: %v", err)
	}
	return p
}

func TestValidateIdentityLegacyRejectionAndKeyValidation(t *testing.T) {
	ctx := context.Background()
	mgr := auth.New(auth.Config{StateDir: t.TempDir()})

	// Missing agent.env -> ErrIdentityMissing.
	emptyProj := t.TempDir()
	_, _, _, err := mgr.ValidateIdentity(ctx, emptyProj)
	if !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ErrIdentityMissing for missing agent.env, got %v", err)
	}

	// Looser permissions 0644 -> rejected.
	looseProj := t.TempDir()
	writeAgentEnv(t, looseProj, "GIT_USER_NAME=Alice\nGIT_USER_EMAIL=alice@example.com\nFORGE_AUTH=token\n", 0o644)
	_, _, _, err = mgr.ValidateIdentity(ctx, looseProj)
	if !contracts.IsCode(err, contracts.ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed for 0644 agent.env, got %v", err)
	}

	// Empty GIT_USER_EMAIL -> ErrIdentityMissing (zero global defaults).
	missingEmailProj := t.TempDir()
	writeAgentEnv(t, missingEmailProj, "GIT_USER_NAME=Alice\nGIT_USER_EMAIL=\nFORGE_AUTH=token\n", 0o600)
	_, _, _, err = mgr.ValidateIdentity(ctx, missingEmailProj)
	if !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ErrIdentityMissing for blank email, got %v", err)
	}

	// Legacy FORGE_AUTH=ram -> rejected with clear migration hint.
	legacyProj := t.TempDir()
	writeAgentEnv(t, legacyProj, "GIT_USER_NAME=Alice\nGIT_USER_EMAIL=alice@example.com\nFORGE_AUTH=ram\n", 0o600)
	_, _, _, err = mgr.ValidateIdentity(ctx, legacyProj)
	ee, ok := contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrAuthFailed {
		t.Fatalf("expected ErrAuthFailed for legacy FORGE_AUTH=ram, got %v", err)
	}
	if !strings.Contains(ee.Hint, "Use FORGE_AUTH=token with FORGE_SECRET_SOURCE=ram (default)") {
		t.Fatalf("expected legacy migration hint, got %q", ee.Hint)
	}

	// Path traversal in FORGE_SECRET_KEY / GIT_SIGNING_KEY -> rejected.
	for _, badLine := range []string{
		"FORGE_SECRET_KEY=../escape",
		"FORGE_SECRET_KEY=foo/bar",
		"GIT_SIGNING_KEY=..",
		"GIT_SIGNING_KEY=a/b",
	} {
		badProj := t.TempDir()
		writeAgentEnv(t, badProj, "GIT_USER_NAME=Alice\nGIT_USER_EMAIL=alice@example.com\nFORGE_AUTH=token\n"+badLine+"\n", 0o600)
		if _, err := mgr.ResolveAuthConfig(ctx, badProj, "proj1234"); !contracts.IsCode(err, contracts.ErrAuthFailed) {
			t.Fatalf("expected ErrAuthFailed for %s, got %v", badLine, err)
		}
	}

	// Valid 0600 agent.env defaults FORGE_SECRET_SOURCE=ram and GIT_SIGNING_SOURCE=auto.
	validProj := t.TempDir()
	writeAgentEnv(t, validProj, "GIT_USER_NAME=\"Alice Dev\"\nGIT_USER_EMAIL=alice@example.com\nFORGE_AUTH=token\n", 0o600)
	name, email, mode, err := mgr.ValidateIdentity(ctx, validProj)
	if err != nil {
		t.Fatalf("ValidateIdentity failed: %v", err)
	}
	if name != "Alice Dev" || email != "alice@example.com" || mode != contracts.AuthModeToken {
		t.Fatalf("unexpected identity: %q %q %q", name, email, mode)
	}
	cfg, err := mgr.ResolveAuthConfig(ctx, validProj, "proj1234")
	if err != nil {
		t.Fatalf("ResolveAuthConfig failed: %v", err)
	}
	if cfg.SecretSource != contracts.SecretSourceRAM || cfg.SecretKey != "proj1234" || cfg.SigningSource != contracts.SigningSourceAuto || cfg.SigningKey != "" {
		t.Fatalf("unexpected resolved config: %+v", cfg)
	}
}

func TestTokenModeRAMDefaultAndNamedKey(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	runtimeDir := t.TempDir()
	mgr := auth.New(auth.Config{StateDir: stateDir, RuntimeDir: runtimeDir})

	// 1. Default key (<projectKey>) with FORGE_AUTH=token (FORGE_SECRET_SOURCE defaults to ram).
	projDefault := t.TempDir()
	writeAgentEnv(t, projDefault, "GIT_USER_NAME=Bob\nGIT_USER_EMAIL=bob@example.com\nFORGE_AUTH=token\n", 0o600)

	if mgr.IsRAMUnlocked(contracts.SecretKindForge, "abc12345") {
		t.Fatal("expected locked RAM initially")
	}
	_, err := mgr.MintGitToken(ctx, projDefault, "abc12345")
	ee, ok := contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrAuthLocked || !strings.Contains(ee.Hint, "auth-unlock --key abc12345") {
		t.Fatalf("expected ErrAuthLocked with --key hint, got %v (hint=%q)", err, func() string {
			if ee != nil {
				return ee.Hint
			}
			return ""
		}())
	}

	secret := "ghp_ramSecretTokenValue123456"
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "abc12345", secret); err != nil {
		t.Fatalf("UnlockRAM failed: %v", err)
	}
	if !mgr.IsRAMUnlocked(contracts.SecretKindForge, "abc12345") {
		t.Fatal("expected RAM unlocked")
	}
	tok, err := mgr.MintGitToken(ctx, projDefault, "abc12345")
	if err != nil || tok != secret {
		t.Fatalf("MintGitToken default key got (%q, %v), want %q", tok, err, secret)
	}

	// Check 0600 file in runtimeDir and recovery by new manager.
	tmpFile := filepath.Join(runtimeDir, "ram-tokens", "abc12345")
	info, err := os.Stat(tmpFile)
	if err != nil {
		t.Fatalf("stat ram token file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 tmpfs token file, got %#o", info.Mode().Perm())
	}

	mgr2 := auth.New(auth.Config{StateDir: stateDir, RuntimeDir: runtimeDir})
	if !mgr2.IsRAMUnlocked(contracts.SecretKindForge, "abc12345") {
		t.Fatal("expected new manager to load 0600 tmpfs token")
	}

	// 2. Named key via FORGE_SECRET_KEY.
	projNamed := t.TempDir()
	writeAgentEnv(t, projNamed, "GIT_USER_NAME=Bob\nGIT_USER_EMAIL=bob@example.com\nFORGE_AUTH=token\nFORGE_SECRET_SOURCE=ram\nFORGE_SECRET_KEY=shared-org-pat\n", 0o600)

	_, err = mgr.MintGitToken(ctx, projNamed, "otherproj")
	ee, ok = contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrAuthLocked || !strings.Contains(ee.Hint, "auth-unlock --key shared-org-pat") {
		t.Fatalf("expected ErrAuthLocked naming shared-org-pat, got %v", err)
	}
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "shared-org-pat", "ghp_SharedNamedPat999"); err != nil {
		t.Fatalf("UnlockRAM named key failed: %v", err)
	}
	tok, err = mgr.MintGitToken(ctx, projNamed, "otherproj")
	if err != nil || tok != "ghp_SharedNamedPat999" {
		t.Fatalf("MintGitToken named key got (%q, %v)", tok, err)
	}

	// 3. File source with GH_TOKEN.
	projFile := t.TempDir()
	writeAgentEnv(t, projFile, "GIT_USER_NAME=Tok\nGIT_USER_EMAIL=tok@example.com\nFORGE_AUTH=token\nFORGE_SECRET_SOURCE=file\nGH_TOKEN=ghp_StaticProjectToken999\n", 0o600)
	tok, err = mgr.MintGitToken(ctx, projFile, "k1")
	if err != nil || tok != "ghp_StaticProjectToken999" {
		t.Fatalf("token file mode MintGitToken = (%q, %v)", tok, err)
	}
}

func TestAppModeFileAndRAMPEM(t *testing.T) {
	ctx := context.Background()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/67890/access_tokens":
			authHdr := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			parts := strings.Split(authHdr, ".")
			if len(parts) != 3 {
				t.Fatalf("invalid JWT parts: %q", authHdr)
			}
			sig, err := base64.RawURLEncoding.DecodeString(parts[2])
			if err != nil {
				t.Fatalf("decode jwt sig: %v", err)
			}
			digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
			if err := rsa.VerifyPKCS1v15(&rsaKey.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
				t.Fatalf("invalid JWT RS256 signature: %v", err)
			}
			var body struct {
				Repositories []string `json:"repositories"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.Repositories) != 2 || body.Repositories[0] != "repo-a" || body.Repositories[1] != "repo-b" {
				t.Fatalf("unexpected repositories filter: %v", body.Repositories)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_installTokenSecret12345"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":12345}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1. FORGE_AUTH=app + FORGE_SECRET_SOURCE=file.
	appFileProj := t.TempDir()
	keyPath := filepath.Join(appFileProj, ".devcontainer", "agent-devcontainer", "app.pem")
	writeAgentEnv(t, appFileProj, "GIT_USER_NAME=AppBot\nGIT_USER_EMAIL=app@example.com\nFORGE_AUTH=app\nFORGE_SECRET_SOURCE=file\nFORGE_APP_ID=12345\nFORGE_APP_INSTALLATION_ID=67890\nFORGE_APP_REPOS=org/repo-a,repo-b\nFORGE_APP_KEY_FILE=app.pem\n", 0o600)
	if err := os.WriteFile(keyPath, pemBytes, 0o644); err != nil {
		t.Fatalf("write app.pem: %v", err)
	}
	_ = os.Chmod(keyPath, 0o644)

	appMgr := auth.New(auth.Config{
		StateDir:      t.TempDir(),
		RuntimeDir:    t.TempDir(),
		HTTPClient:    srv.Client(),
		GitHubAPIBase: srv.URL,
	})
	if _, err := appMgr.MintGitToken(ctx, appFileProj, "appk"); !contracts.IsCode(err, contracts.ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed for 0644 pem, got %v", err)
	}
	if err := os.Chmod(keyPath, 0o600); err != nil {
		t.Fatalf("chmod app.pem: %v", err)
	}
	instTok, err := appMgr.MintGitToken(ctx, appFileProj, "appk")
	if err != nil || instTok != "ghs_installTokenSecret12345" {
		t.Fatalf("app file mode MintGitToken = (%q, %v)", instTok, err)
	}
	chk, err := appMgr.DoctorLive(ctx, appFileProj, "appk")
	if err != nil || chk == nil || chk.Status != "pass" {
		t.Fatalf("DoctorLive app file mode = (%+v, %v)", chk, err)
	}

	// 2. FORGE_AUTH=app + FORGE_SECRET_SOURCE=ram (zero .pem on disk).
	appRAMProj := t.TempDir()
	writeAgentEnv(t, appRAMProj, "GIT_USER_NAME=AppBot\nGIT_USER_EMAIL=app@example.com\nFORGE_AUTH=app\nFORGE_SECRET_SOURCE=ram\nFORGE_SECRET_KEY=my-gh-app\nFORGE_APP_ID=12345\nFORGE_APP_INSTALLATION_ID=67890\nFORGE_APP_REPOS=org/repo-a,repo-b\n", 0o600)

	_, err = appMgr.MintGitToken(ctx, appRAMProj, "projram")
	ee, ok := contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrAuthLocked || !strings.Contains(ee.Hint, "auth-unlock --key my-gh-app") {
		t.Fatalf("expected ErrAuthLocked for locked RAM app key, got %v", err)
	}

	if err := appMgr.UnlockRAM(ctx, contracts.SecretKindForge, "my-gh-app", string(pemBytes)); err != nil {
		t.Fatalf("UnlockRAM app PEM failed: %v", err)
	}
	instTok, err = appMgr.MintGitToken(ctx, appRAMProj, "projram")
	if err != nil || instTok != "ghs_installTokenSecret12345" {
		t.Fatalf("app RAM mode MintGitToken = (%q, %v)", instTok, err)
	}
	chk, err = appMgr.DoctorLive(ctx, appRAMProj, "projram")
	if err != nil || chk == nil || chk.Status != "pass" {
		t.Fatalf("DoctorLive app RAM mode = (%+v, %v)", chk, err)
	}
}

func TestProvisionSigningKeyModesAndAllowedSigners(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	runtimeDir := t.TempDir()

	type dockerCall struct {
		args  []string
		stdin string
	}
	var calls []dockerCall
	mgr := auth.New(auth.Config{
		StateDir:   stateDir,
		RuntimeDir: runtimeDir,
		DockerExec: func(_ context.Context, stdin []byte, name string, args ...string) (string, string, error) {
			calls = append(calls, dockerCall{
				args:  append([]string{name}, args...),
				stdin: string(stdin),
			})
			return "", "", nil
		},
	})

	// 1. GIT_SIGNING_SOURCE=auto (default).
	autoProj := t.TempDir()
	writeAgentEnv(t, autoProj, "GIT_USER_NAME=Dev\nGIT_USER_EMAIL=dev@example.com\nFORGE_AUTH=token\n", 0o600)
	pub1, err := mgr.ProvisionSigningKey(ctx, autoProj, "proj1234", "container-abc", "devuser")
	if err != nil {
		t.Fatalf("ProvisionSigningKey auto failed: %v", err)
	}
	if !strings.HasPrefix(pub1, "ssh-ed25519 ") {
		t.Fatalf("expected ssh-ed25519 pubkey, got %q", pub1)
	}
	privPath := filepath.Join(stateDir, "signing", "proj1234", "container_signing")
	info, err := os.Stat(privPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 private signing key, err=%v mode=%#o", err, info.Mode().Perm())
	}
	if len(calls) != 3 {
		t.Fatalf("expected 3 docker exec -i calls (priv, pub, allowed_signers), got %d", len(calls))
	}
	if !strings.Contains(calls[0].stdin, "BEGIN OPENSSH PRIVATE KEY") {
		t.Fatalf("expected private key streamed via stdin, got %q", calls[0].stdin)
	}
	joined0 := strings.Join(calls[0].args, " ")
	if !strings.Contains(joined0, "/home/devuser/.ssh/container_signing") || !strings.Contains(joined0, "chown -R devuser /home/devuser/.ssh") {
		t.Fatalf("unexpected private key docker exec args: %v", calls[0].args)
	}
	joined2 := strings.Join(calls[2].args, " ")
	if !strings.Contains(joined2, "allowed_signers") || !strings.Contains(joined2, "git config --system gpg.ssh.allowedSignersFile /home/devuser/.ssh/allowed_signers") {
		t.Fatalf("expected allowed_signers + git config --system, got %v", calls[2].args)
	}
	if !strings.HasPrefix(calls[2].stdin, "dev@example.com "+pub1) {
		t.Fatalf("expected allowed_signers entry for dev@example.com, got %q", calls[2].stdin)
	}

	// Second auto call reuses the exact same key.
	pub2, err := mgr.ProvisionSigningKey(ctx, autoProj, "proj1234", "container-xyz", "devuser")
	if err != nil || pub2 != pub1 {
		t.Fatalf("expected reused key %q, got (%q, %v)", pub1, pub2, err)
	}

	// Read generated OpenSSH private key to test ram and file modes.
	generatedPriv, err := os.ReadFile(privPath)
	if err != nil {
		t.Fatalf("read generated signing key: %v", err)
	}

	// 2. GIT_SIGNING_SOURCE=ram (inferred from GIT_SIGNING_KEY).
	ramProj := t.TempDir()
	writeAgentEnv(t, ramProj, "GIT_USER_NAME=RamDev\nGIT_USER_EMAIL=ram@example.com\nFORGE_AUTH=token\nGIT_SIGNING_KEY=team-sign-key\n", 0o600)
	_, err = mgr.ProvisionSigningKey(ctx, ramProj, "projram1", "container-ram", "vscode")
	ee, ok := contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrAuthLocked || !strings.Contains(ee.Hint, "auth-unlock --key team-sign-key --kind signing") {
		t.Fatalf("expected ErrAuthLocked with --kind signing hint, got %v", err)
	}

	if err := mgr.UnlockRAM(ctx, contracts.SecretKindSigning, "team-sign-key", string(generatedPriv)); err != nil {
		t.Fatalf("UnlockRAM signing failed: %v", err)
	}
	if !mgr.IsRAMUnlocked(contracts.SecretKindSigning, "team-sign-key") {
		t.Fatal("expected signing key unlocked")
	}
	signTmpFile := filepath.Join(runtimeDir, "ram-signing", "team-sign-key")
	if st, err := os.Stat(signTmpFile); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 ram-signing file, err=%v", err)
	}

	calls = nil
	pubRAM, err := mgr.ProvisionSigningKey(ctx, ramProj, "projram1", "container-ram", "vscode")
	if err != nil {
		t.Fatalf("ProvisionSigningKey ram failed: %v", err)
	}
	if !strings.HasPrefix(pubRAM, "ssh-ed25519 ") {
		t.Fatalf("expected derived ssh-ed25519 pubkey, got %q", pubRAM)
	}
	// Derived public key blob matches the original key (ignoring comment).
	if strings.Fields(pubRAM)[1] != strings.Fields(pub1)[1] {
		t.Fatalf("derived pubkey blob mismatch: got %q want %q", pubRAM, pub1)
	}
	if len(calls) != 3 || !strings.HasPrefix(calls[2].stdin, "ram@example.com "+pubRAM) {
		t.Fatalf("unexpected ram signing docker calls: %+v", calls)
	}

	// 3. GIT_SIGNING_SOURCE=file (inferred from GIT_SIGNING_KEY_FILE) with 0600 enforcement.
	fileProj := t.TempDir()
	writeAgentEnv(t, fileProj, "GIT_USER_NAME=FileDev\nGIT_USER_EMAIL=file@example.com\nFORGE_AUTH=token\nGIT_SIGNING_KEY_FILE=signing_ed25519\n", 0o600)
	fileKeyPath := filepath.Join(fileProj, ".devcontainer", "agent-devcontainer", "signing_ed25519")
	if err := os.WriteFile(fileKeyPath, generatedPriv, 0o644); err != nil {
		t.Fatalf("write file signing key: %v", err)
	}
	_ = os.Chmod(fileKeyPath, 0o644)

	if _, err := mgr.ProvisionSigningKey(ctx, fileProj, "projfile", "container-file", "root"); !contracts.IsCode(err, contracts.ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed for 0644 GIT_SIGNING_KEY_FILE, got %v", err)
	}
	if err := os.Chmod(fileKeyPath, 0o600); err != nil {
		t.Fatalf("chmod signing key: %v", err)
	}

	calls = nil
	pubFile, err := mgr.ProvisionSigningKey(ctx, fileProj, "projfile", "container-file", "root")
	if err != nil {
		t.Fatalf("ProvisionSigningKey file failed: %v", err)
	}
	if strings.Fields(pubFile)[1] != strings.Fields(pub1)[1] {
		t.Fatalf("file derived pubkey mismatch: got %q want %q", pubFile, pub1)
	}
	if len(calls) != 3 || !strings.Contains(strings.Join(calls[2].args, " "), "/root/.ssh/allowed_signers") {
		t.Fatalf("expected root allowed_signers config, got %+v", calls)
	}
}

func TestDoctorLiveRedaction(t *testing.T) {
	ctx := context.Background()
	secretTok := "ghp_VerySensitiveSecretToken987654"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("bad token: " + secretTok))
	}))
	defer srv.Close()

	badProj := t.TempDir()
	writeAgentEnv(t, badProj, "GIT_USER_NAME=Bob\nGIT_USER_EMAIL=bob@example.com\nFORGE_AUTH=token\nFORGE_SECRET_SOURCE=file\nGH_TOKEN="+secretTok+"\n", 0o600)
	docMgr := auth.New(auth.Config{
		StateDir:      t.TempDir(),
		HTTPClient:    srv.Client(),
		GitHubAPIBase: srv.URL,
	})
	chk, err := docMgr.DoctorLive(ctx, badProj, "p1")
	if err == nil || chk == nil || chk.Status != "fail" {
		t.Fatalf("expected DoctorLive failure, got (%+v, %v)", chk, err)
	}
	if strings.Contains(chk.Message, secretTok) || strings.Contains(err.Error(), secretTok) {
		t.Fatalf("token leaked in DoctorLive output: check=%q err=%q", chk.Message, err.Error())
	}
	if !strings.Contains(chk.Message, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] placeholder in message: %q", chk.Message)
	}
}

func writeProfilesJSON(t *testing.T, stateDir string, content string) string {
	t.Helper()
	p := filepath.Join(stateDir, "profiles.json")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write profiles.json: %v", err)
	}
	return p
}

func writeGitOriginConfig(t *testing.T, projectRoot, originURL string) {
	t.Helper()
	gitDir := filepath.Join(projectRoot, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	cfg := "[core]\n\trepositoryformatversion = 0\n[remote \"origin\"]\n\turl = " + originURL + "\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n"
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(cfg), 0o644); err != nil {
		t.Fatalf("write .git/config: %v", err)
	}
}

func TestProfilesJSONMatchingAndSpecificity(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()

	writeProfilesJSON(t, stateDir, `{
  "version": 1,
  "profiles": [
    {
      "pattern": "hanzhad/*",
      "git_user_name": "First Wildcard",
      "git_user_email": "first@example.com",
      "forge_auth": "token",
      "forge_secret_source": "ram",
      "forge_secret_key": "key-first"
    },
    {
      "pattern": "github.com/hanzhad/*",
      "git_user_name": "Second Wildcard",
      "git_user_email": "second@example.com",
      "forge_auth": "token",
      "forge_secret_source": "ram",
      "forge_secret_key": "key-second"
    },
    {
      "pattern": "github.com/hanzhad/app-*",
      "git_user_name": "Prefix Wildcard",
      "git_user_email": "prefix@example.com",
      "forge_auth": "token",
      "forge_secret_source": "ram",
      "forge_secret_key": "key-prefix"
    },
    {
      "pattern": "github.com/hanzhad/app-exact",
      "git_user_name": "Exact Match",
      "git_user_email": "exact@example.com",
      "forge_auth": "token",
      "forge_secret_source": "ram",
      "forge_secret_key": "key-exact"
    },
    {
      "pattern": "gitlab.example.com/team/*",
      "git_user_name": "GitLab Team",
      "git_user_email": "gitlab@example.com",
      "forge_auth": "token",
      "forge_secret_source": "ram",
      "forge_secret_key": "key-gitlab"
    }
  ]
}`)

	mgr := auth.New(auth.Config{StateDir: stateDir})

	cases := []struct {
		name      string
		remote    string
		wantName  string
		wantEmail string
		wantKey   string
	}{
		{
			name:      "shorthand wildcard first rule wins tie over github.com/hanzhad/*",
			remote:    "hanzhad/other-repo",
			wantName:  "First Wildcard",
			wantEmail: "first@example.com",
			wantKey:   "key-first",
		},
		{
			name:      "HTTPS URL case-insensitive matches shorthand",
			remote:    "https://GitHub.com/Hanzhad/Other-Repo.git",
			wantName:  "First Wildcard",
			wantEmail: "first@example.com",
			wantKey:   "key-first",
		},
		{
			name:      "longest non-wildcard prefix beats shorter wildcard",
			remote:    "git@github.com:hanzhad/app-service.git",
			wantName:  "Prefix Wildcard",
			wantEmail: "prefix@example.com",
			wantKey:   "key-prefix",
		},
		{
			name:      "exact match beats prefix wildcard",
			remote:    "ssh://git@github.com/hanzhad/app-exact.git",
			wantName:  "Exact Match",
			wantEmail: "exact@example.com",
			wantKey:   "key-exact",
		},
		{
			name:      "custom host SSH SCP remote",
			remote:    "git@gitlab.example.com:team/infra.git",
			wantName:  "GitLab Team",
			wantEmail: "gitlab@example.com",
			wantKey:   "key-gitlab",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := mgr.ResolveAuthForRemote(ctx, tc.remote, "proj9999")
			if err != nil {
				t.Fatalf("ResolveAuthForRemote(%q) failed: %v", tc.remote, err)
			}
			if cfg.GitUserName != tc.wantName || cfg.GitUserEmail != tc.wantEmail || cfg.SecretKey != tc.wantKey {
				t.Fatalf("ResolveAuthForRemote(%q) = %+v, want name=%q email=%q key=%q", tc.remote, cfg, tc.wantName, tc.wantEmail, tc.wantKey)
			}
		})
	}

	// Unmatched remote -> ErrIdentityMissing mentioning both profiles.json and agent.env.
	_, err := mgr.ResolveAuthForRemote(ctx, "https://github.com/unknown/repo.git", "proj0000")
	ee, ok := contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrIdentityMissing {
		t.Fatalf("expected ErrIdentityMissing for unmatched remote, got %v", err)
	}
	if !strings.Contains(ee.Message, "profiles.json") || !strings.Contains(ee.Hint, "agent.env") {
		t.Fatalf("expected message and hint mentioning profiles.json and agent.env, got msg=%q hint=%q", ee.Message, ee.Hint)
	}

	// Missing profiles.json & missing agent.env -> ErrIdentityMissing mentioning both.
	mgrNoProfiles := auth.New(auth.Config{StateDir: t.TempDir()})
	_, _, _, err = mgrNoProfiles.ValidateIdentity(ctx, t.TempDir())
	ee, ok = contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrIdentityMissing {
		t.Fatalf("expected ErrIdentityMissing, got %v", err)
	}
	if !strings.Contains(ee.Message, "profiles.json") || !strings.Contains(ee.Message, "agent.env") {
		t.Fatalf("expected ErrIdentityMissing mentioning profiles.json and agent.env, got %q", ee.Message)
	}
}

func TestProfilesJSONSecretAndTraversalRejection(t *testing.T) {
	ctx := context.Background()

	badPayloads := []struct {
		name         string
		json         string
		forbidInErr  string
	}{
		{
			name: "ghp token",
			json: `{"version":1,"profiles":[{"pattern":"hanzhad/*","git_user_name":"A","git_user_email":"a@b.c","forge_auth":"token","forge_secret_key":"ghp_SecretLeakToken12345"}]}`,
			forbidInErr: "ghp_SecretLeakToken12345",
		},
		{
			name: "github_pat token",
			json: `{"version":1,"profiles":[{"pattern":"hanzhad/*","git_user_name":"github_pat_Leak123456","git_user_email":"a@b.c","forge_auth":"token"}]}`,
			forbidInErr: "github_pat_Leak123456",
		},
		{
			name: "ghs token",
			json: `{"version":1,"profiles":[{"pattern":"hanzhad/*","git_user_name":"A","git_user_email":"a@b.c","forge_auth":"token","forge_secret_key":"ghs_Secret999"}]}`,
			forbidInErr: "ghs_Secret999",
		},
		{
			name: "PEM header",
			json: `{"version":1,"profiles":[{"pattern":"hanzhad/*","git_user_name":"-----BEGIN RSA PRIVATE KEY-----","git_user_email":"a@b.c","forge_auth":"app"}]}`,
		},
		{
			name: "embedded gh_token field",
			json: `{"version":1,"profiles":[{"pattern":"hanzhad/*","git_user_name":"A","git_user_email":"a@b.c","forge_auth":"token","gh_token":"custom_value"}]}`,
		},
		{
			name: "forge_secret_key dotdot traversal",
			json: `{"version":1,"profiles":[{"pattern":"hanzhad/*","git_user_name":"A","git_user_email":"a@b.c","forge_auth":"token","forge_secret_key":"../escape"}]}`,
		},
		{
			name: "forge_secret_key backslash traversal",
			json: `{"version":1,"profiles":[{"pattern":"hanzhad/*","git_user_name":"A","git_user_email":"a@b.c","forge_auth":"token","forge_secret_key":"foo\\bar"}]}`,
		},
		{
			name: "git_signing_key slash traversal",
			json: `{"version":1,"profiles":[{"pattern":"hanzhad/*","git_user_name":"A","git_user_email":"a@b.c","forge_auth":"token","git_signing_key":"a/b"}]}`,
		},
		{
			name: "unsupported version",
			json: `{"version":2,"profiles":[]}`,
		},
	}

	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			writeProfilesJSON(t, stateDir, tc.json)
			mgr := auth.New(auth.Config{StateDir: stateDir})

			proj := t.TempDir()
			writeGitOriginConfig(t, proj, "https://github.com/hanzhad/demo.git")

			_, err := mgr.ResolveAuthConfig(ctx, proj, "proj1234")
			if !contracts.IsCode(err, contracts.ErrAuthFailed) {
				t.Fatalf("ResolveAuthConfig expected ErrAuthFailed, got %v", err)
			}
			if tc.forbidInErr != "" && strings.Contains(err.Error(), tc.forbidInErr) {
				t.Fatalf("error leaked secret %q: %v", tc.forbidInErr, err)
			}

			_, _, _, tokErr := mgr.ResolveForgeTokenForRemote(ctx, "hanzhad/demo")
			if !contracts.IsCode(tokErr, contracts.ErrAuthFailed) {
				t.Fatalf("ResolveForgeTokenForRemote expected ErrAuthFailed, got %v", tokErr)
			}
		})
	}
}

func TestProfileOnlyRepoAcrossAllAuthMethodsAndRemoteProvider(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	runtimeDir := t.TempDir()

	expectedTok := "ghp_ProfileOnlySecretToken12345"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/user" && r.Header.Get("Authorization") == "Bearer "+expectedTok {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"login":"agent-bot"}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	writeProfilesJSON(t, stateDir, `{
  "version": 1,
  "profiles": [
    {
      "pattern": "github.com/hanzhad/*",
      "git_user_name": "Profile Agent",
      "git_user_email": "agent@hanzhad.dev",
      "forge_auth": "token",
      "forge_secret_source": "ram",
      "forge_secret_key": "hanzhad-agent",
      "git_signing_source": "ram",
      "git_signing_key": "hanzhad-sign"
    }
  ]
}`)

	var dockerCalls [][]string
	var dockerStdins []string
	mgr := auth.New(auth.Config{
		StateDir:      stateDir,
		RuntimeDir:    runtimeDir,
		HTTPClient:    srv.Client(),
		GitHubAPIBase: srv.URL,
		DockerExec: func(_ context.Context, stdin []byte, name string, args ...string) (string, string, error) {
			dockerCalls = append(dockerCalls, append([]string{name}, args...))
			dockerStdins = append(dockerStdins, string(stdin))
			return "", "", nil
		},
	})

	// Profile-only repo: has .git/config origin, NO agent.env.
	proj := t.TempDir()
	writeGitOriginConfig(t, proj, "git@github.com:hanzhad/new-service.git")

	// 1. ValidateIdentity
	name, email, mode, err := mgr.ValidateIdentity(ctx, proj)
	if err != nil {
		t.Fatalf("ValidateIdentity profile-only failed: %v", err)
	}
	if name != "Profile Agent" || email != "agent@hanzhad.dev" || mode != contracts.AuthModeToken {
		t.Fatalf("unexpected ValidateIdentity: (%q, %q, %q)", name, email, mode)
	}

	// 2. ResolveAuthConfig
	cfg, err := mgr.ResolveAuthConfig(ctx, proj, "proj1111")
	if err != nil {
		t.Fatalf("ResolveAuthConfig profile-only failed: %v", err)
	}
	if cfg.SecretSource != contracts.SecretSourceRAM || cfg.SecretKey != "hanzhad-agent" ||
		cfg.SigningSource != contracts.SigningSourceRAM || cfg.SigningKey != "hanzhad-sign" {
		t.Fatalf("unexpected ResolveAuthConfig: %+v", cfg)
	}

	// 3. Locked RAM -> ErrAuthLocked in MintGitToken & MintGitTokenForRemote, ramLocked=true in ResolveForgeTokenForRemote.
	_, err = mgr.MintGitToken(ctx, proj, "proj1111")
	ee, ok := contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrAuthLocked || !strings.Contains(ee.Hint, "auth-unlock --key hanzhad-agent") {
		t.Fatalf("expected ErrAuthLocked with auth-unlock hint, got %v", err)
	}
	_, err = mgr.MintGitTokenForRemote(ctx, "hanzhad/new-service", "proj1111")
	if !contracts.IsCode(err, contracts.ErrAuthLocked) {
		t.Fatalf("MintGitTokenForRemote expected ErrAuthLocked, got %v", err)
	}
	tok, ramKey, locked, err := mgr.ResolveForgeTokenForRemote(ctx, "hanzhad/new-service")
	if err != nil || !locked || ramKey != "hanzhad-agent" || tok != "" {
		t.Fatalf("ResolveForgeTokenForRemote locked = (%q, %q, %v, %v)", tok, ramKey, locked, err)
	}

	// Unmatched public repo -> empty token, ramLocked=false, err=nil.
	tok, ramKey, locked, err = mgr.ResolveForgeTokenForRemote(ctx, "public-org/open-repo")
	if err != nil || locked || ramKey != "" || tok != "" {
		t.Fatalf("ResolveForgeTokenForRemote unmatched = (%q, %q, %v, %v)", tok, ramKey, locked, err)
	}

	// 4. Unlock forge key -> MintGitToken, MintGitTokenForRemote, ResolveForgeTokenForRemote, DoctorLive all succeed.
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "hanzhad-agent", expectedTok); err != nil {
		t.Fatalf("UnlockRAM forge failed: %v", err)
	}
	tok, err = mgr.MintGitToken(ctx, proj, "proj1111")
	if err != nil || tok != expectedTok {
		t.Fatalf("MintGitToken = (%q, %v)", tok, err)
	}
	tok2, err := mgr.MintGitTokenForRemote(ctx, "https://github.com/hanzhad/new-service.git", "")
	if err != nil || tok2 != expectedTok {
		t.Fatalf("MintGitTokenForRemote = (%q, %v)", tok2, err)
	}
	tok3, ramKey, locked, err := mgr.ResolveForgeTokenForRemote(ctx, "hanzhad/new-service")
	if err != nil || locked || ramKey != "hanzhad-agent" || tok3 != expectedTok {
		t.Fatalf("ResolveForgeTokenForRemote unlocked = (%q, %q, %v, %v)", tok3, ramKey, locked, err)
	}
	chk, err := mgr.DoctorLive(ctx, proj, "proj1111")
	if err != nil || chk == nil || chk.Status != "pass" {
		t.Fatalf("DoctorLive profile-only = (%+v, %v)", chk, err)
	}

	// 5. ProvisionSigningKey on profile-only repo (locked then unlocked).
	_, err = mgr.ProvisionSigningKey(ctx, proj, "proj1111", "ctr-1", "devuser")
	ee, ok = contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrAuthLocked || !strings.Contains(ee.Hint, "auth-unlock --key hanzhad-sign --kind signing") {
		t.Fatalf("ProvisionSigningKey expected ErrAuthLocked, got %v", err)
	}

	// Generate a valid OpenSSH ed25519 private key via auto mode on a temporary project to unlock signing.
	autoDir := t.TempDir()
	writeAgentEnv(t, autoDir, "GIT_USER_NAME=Gen\nGIT_USER_EMAIL=gen@example.com\nFORGE_AUTH=token\n", 0o600)
	if _, err := mgr.ProvisionSigningKey(ctx, autoDir, "genkey", "", ""); err != nil {
		t.Fatalf("generate test signing key: %v", err)
	}
	privBytes, err := os.ReadFile(filepath.Join(stateDir, "signing", "genkey", "container_signing"))
	if err != nil {
		t.Fatalf("read generated signing key: %v", err)
	}
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindSigning, "hanzhad-sign", string(privBytes)); err != nil {
		t.Fatalf("UnlockRAM signing failed: %v", err)
	}

	dockerCalls = nil
	dockerStdins = nil
	pub, err := mgr.ProvisionSigningKey(ctx, proj, "proj1111", "ctr-1", "devuser")
	if err != nil || !strings.HasPrefix(pub, "ssh-ed25519 ") {
		t.Fatalf("ProvisionSigningKey profile-only = (%q, %v)", pub, err)
	}
	if len(dockerCalls) != 3 || !strings.HasPrefix(dockerStdins[2], "agent@hanzhad.dev "+pub) {
		t.Fatalf("expected allowed_signers for profile email agent@hanzhad.dev, got calls=%d stdin=%q", len(dockerCalls), dockerStdins)
	}
}

func TestAgentEnvPerFieldOverrideOverProfileAnd0600Enforcement(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()

	writeProfilesJSON(t, stateDir, `{
  "version": 1,
  "profiles": [
    {
      "pattern": "github.com/hanzhad/*",
      "git_user_name": "Profile Agent",
      "git_user_email": "profile@hanzhad.dev",
      "forge_auth": "token",
      "forge_secret_source": "ram",
      "forge_secret_key": "profile-forge-key",
      "git_signing_source": "ram",
      "git_signing_key": "profile-sign-key"
    }
  ]
}`)

	mgr := auth.New(auth.Config{StateDir: stateDir})

	// 1. Loose 0644 agent.env must still be rejected even when profile matches.
	looseProj := t.TempDir()
	writeGitOriginConfig(t, looseProj, "https://github.com/hanzhad/app.git")
	writeAgentEnv(t, looseProj, "GIT_USER_NAME=Override\n", 0o644)
	if _, err := mgr.ResolveAuthConfig(ctx, looseProj, "p1"); !contracts.IsCode(err, contracts.ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed for 0644 agent.env even with matching profile, got %v", err)
	}

	// 2. Valid 0600 partial agent.env overrides only non-empty keys; blank GIT_USER_EMAIL keeps profile email.
	overrideProj := t.TempDir()
	writeGitOriginConfig(t, overrideProj, "https://github.com/hanzhad/app.git")
	writeAgentEnv(t, overrideProj, "GIT_USER_NAME=Override Name\nGIT_USER_EMAIL=\nFORGE_SECRET_KEY=override-forge-key\nGIT_SIGNING_SOURCE=auto\n", 0o600)

	name, email, mode, err := mgr.ValidateIdentity(ctx, overrideProj)
	if err != nil {
		t.Fatalf("ValidateIdentity override failed: %v", err)
	}
	if name != "Override Name" || email != "profile@hanzhad.dev" || mode != contracts.AuthModeToken {
		t.Fatalf("unexpected merged identity: (%q, %q, %q)", name, email, mode)
	}

	cfg, err := mgr.ResolveAuthConfig(ctx, overrideProj, "proj7777")
	if err != nil {
		t.Fatalf("ResolveAuthConfig override failed: %v", err)
	}
	if cfg.GitUserName != "Override Name" ||
		cfg.GitUserEmail != "profile@hanzhad.dev" ||
		cfg.SecretSource != contracts.SecretSourceRAM ||
		cfg.SecretKey != "override-forge-key" ||
		cfg.SigningSource != contracts.SigningSourceAuto ||
		cfg.SigningKey != "" {
		t.Fatalf("unexpected merged ProjectAuthConfig: %+v", cfg)
	}

	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "override-forge-key", "ghp_OverrideSecret12345"); err != nil {
		t.Fatalf("UnlockRAM override key failed: %v", err)
	}
	tok, err := mgr.MintGitToken(ctx, overrideProj, "proj7777")
	if err != nil || tok != "ghp_OverrideSecret12345" {
		t.Fatalf("MintGitToken override = (%q, %v)", tok, err)
	}
}

func TestProfileOnlyAppModeAndDoctorLive(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/54321/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"ghs_profileAppToken999"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":98765}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	writeProfilesJSON(t, stateDir, `{
  "version": 1,
  "profiles": [
    {
      "pattern": "hanzhad/*",
      "git_user_name": "App Profile Bot",
      "git_user_email": "appbot@hanzhad.dev",
      "forge_auth": "app",
      "forge_secret_source": "ram",
      "forge_secret_key": "app-profile-pem",
      "forge_app_id": "98765",
      "forge_app_installation_id": "54321",
      "forge_app_repos": "hanzhad/app-repo"
    }
  ]
}`)

	mgr := auth.New(auth.Config{
		StateDir:      stateDir,
		HTTPClient:    srv.Client(),
		GitHubAPIBase: srv.URL,
	})

	proj := t.TempDir()
	writeGitOriginConfig(t, proj, "https://github.com/hanzhad/app-repo.git")

	// Locked RAM app PEM -> ResolveForgeTokenForRemote reports ramLocked=true.
	_, ramKey, locked, err := mgr.ResolveForgeTokenForRemote(ctx, "hanzhad/app-repo")
	if err != nil || !locked || ramKey != "app-profile-pem" {
		t.Fatalf("expected ramLocked=true for locked app PEM, got key=%q locked=%v err=%v", ramKey, locked, err)
	}

	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "app-profile-pem", string(pemBytes)); err != nil {
		t.Fatalf("UnlockRAM app PEM failed: %v", err)
	}

	tok, err := mgr.MintGitToken(ctx, proj, "projapp")
	if err != nil || tok != "ghs_profileAppToken999" {
		t.Fatalf("MintGitToken profile app = (%q, %v)", tok, err)
	}
	tokRemote, err := mgr.MintGitTokenForRemote(ctx, "hanzhad/app-repo", "")
	if err != nil || tokRemote != "ghs_profileAppToken999" {
		t.Fatalf("MintGitTokenForRemote profile app = (%q, %v)", tokRemote, err)
	}
	chk, err := mgr.DoctorLive(ctx, proj, "projapp")
	if err != nil || chk == nil || chk.Status != "pass" {
		t.Fatalf("DoctorLive profile app = (%+v, %v)", chk, err)
	}
}

func TestResolveForgeTokenForRepoOverridesAndEmptyProfileSecretKey(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()

	writeProfilesJSON(t, stateDir, `{
  "version": 1,
  "profiles": [
    {
      "pattern": "github.com/locked-org/*",
      "git_user_name": "Org Bot",
      "git_user_email": "org@example.com",
      "forge_auth": "token",
      "forge_secret_source": "ram",
      "forge_secret_key": "org-locked"
    },
    {
      "pattern": "github.com/nokey-org/*",
      "git_user_name": "NoKey Bot",
      "git_user_email": "nokey@example.com",
      "forge_auth": "token",
      "forge_secret_source": "ram"
    }
  ]
}`)

	mgr := auth.New(auth.Config{StateDir: stateDir})

	// 1. Per-repo agent.env FORGE_SECRET_KEY overrides locked org profile key.
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "repo-unlocked", "ghp_RepoUnlockedSecret999"); err != nil {
		t.Fatalf("UnlockRAM repo-unlocked failed: %v", err)
	}
	overrideRepo := t.TempDir()
	writeGitOriginConfig(t, overrideRepo, "https://github.com/locked-org/service.git")
	writeAgentEnv(t, overrideRepo, "FORGE_SECRET_KEY=repo-unlocked\n", 0o600)

	tok, ramKey, locked, err := mgr.ResolveForgeTokenForRepo(ctx, overrideRepo, "locked-org/service")
	if err != nil || locked || ramKey != "repo-unlocked" || tok != "ghp_RepoUnlockedSecret999" {
		t.Fatalf("ResolveForgeTokenForRepo override = (%q, %q, %v, %v)", tok, ramKey, locked, err)
	}

	// 2. Empty repoRoot delegates to ResolveForgeTokenForRemote (hits locked org profile).
	tok, ramKey, locked, err = mgr.ResolveForgeTokenForRepo(ctx, "", "locked-org/service")
	if err != nil || !locked || ramKey != "org-locked" || tok != "" {
		t.Fatalf("ResolveForgeTokenForRepo empty repoRoot = (%q, %q, %v, %v)", tok, ramKey, locked, err)
	}

	// 3. No matching profile and no agent.env -> returns "", "", false, nil.
	unmatchedRepo := t.TempDir()
	tok, ramKey, locked, err = mgr.ResolveForgeTokenForRepo(ctx, unmatchedRepo, "other-org/public-repo")
	if err != nil || locked || ramKey != "" || tok != "" {
		t.Fatalf("ResolveForgeTokenForRepo unmatched = (%q, %q, %v, %v)", tok, ramKey, locked, err)
	}

	// 4. Invalid agent.env (0644 permissions or legacy FORGE_AUTH=ram) -> returns ErrAuthFailed.
	badPermRepo := t.TempDir()
	writeGitOriginConfig(t, badPermRepo, "https://github.com/locked-org/badperm.git")
	writeAgentEnv(t, badPermRepo, "FORGE_SECRET_KEY=repo-unlocked\n", 0o644)
	if _, _, _, err := mgr.ResolveForgeTokenForRepo(ctx, badPermRepo, "locked-org/badperm"); !contracts.IsCode(err, contracts.ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed for 0644 agent.env, got %v", err)
	}

	badModeRepo := t.TempDir()
	writeAgentEnv(t, badModeRepo, "GIT_USER_NAME=A\nGIT_USER_EMAIL=a@b.c\nFORGE_AUTH=ram\n", 0o600)
	if _, _, _, err := mgr.ResolveForgeTokenForRepo(ctx, badModeRepo, ""); !contracts.IsCode(err, contracts.ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed for invalid FORGE_AUTH=ram, got %v", err)
	}

	// 5. Profile with empty forge_secret_key does not fail with ERR_INVALID_ARGUMENT.
	tok, ramKey, locked, err = mgr.ResolveForgeTokenForRemote(ctx, "nokey-org/demo")
	if err != nil || !locked || ramKey == "" || tok != "" {
		t.Fatalf("ResolveForgeTokenForRemote empty forge_secret_key = (%q, %q, %v, %v)", tok, ramKey, locked, err)
	}
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, ramKey, "ghp_DerivedKeySecret777"); err != nil {
		t.Fatalf("UnlockRAM derived key %q failed: %v", ramKey, err)
	}
	tok, gotKey, locked, err := mgr.ResolveForgeTokenForRemote(ctx, "nokey-org/demo")
	if err != nil || locked || gotKey != ramKey || tok != "ghp_DerivedKeySecret777" {
		t.Fatalf("ResolveForgeTokenForRemote derived key unlocked = (%q, %q, %v, %v)", tok, gotKey, locked, err)
	}

	noKeyRepo := t.TempDir()
	writeGitOriginConfig(t, noKeyRepo, "https://github.com/nokey-org/demo.git")
	tok, repoRamKey, locked, err := mgr.ResolveForgeTokenForRepo(ctx, noKeyRepo, "nokey-org/demo")
	if err != nil || !locked || repoRamKey == "" || tok != "" {
		t.Fatalf("ResolveForgeTokenForRepo empty forge_secret_key = (%q, %q, %v, %v)", tok, repoRamKey, locked, err)
	}
}

func TestRequireTmpfsRejectsDiskAndAcceptsTmpfs(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()

	// 1. Non-tmpfs runtimeDir is rejected: secret stays in process RAM only, zero files written to disk.
	diskDir := t.TempDir()
	mgrDisk := auth.New(auth.Config{
		StateDir:     stateDir,
		RuntimeDir:   diskDir,
		RequireTmpfs: true,
		TmpfsChecker: func(string) error { return os.ErrInvalid },
	})
	if err := mgrDisk.UnlockRAM(ctx, contracts.SecretKindForge, "disk-key", "ghp_InMemoryOnly123"); err != nil {
		t.Fatalf("UnlockRAM failed: %v", err)
	}
	if !mgrDisk.IsRAMUnlocked(contracts.SecretKindForge, "disk-key") {
		t.Fatal("expected secret available in process memory")
	}
	if _, err := os.Stat(filepath.Join(diskDir, "ram-tokens", "disk-key")); !os.IsNotExist(err) {
		t.Fatalf("expected no secret file written to non-tmpfs dir, err=%v", err)
	}

	// 2. Verified tmpfs runtimeDir persists across manager restarts.
	tmpfsDir := t.TempDir()
	okChecker := func(string) error { return nil }
	mgr1 := auth.New(auth.Config{
		StateDir:     stateDir,
		RuntimeDir:   tmpfsDir,
		RequireTmpfs: true,
		TmpfsChecker: okChecker,
	})
	if err := mgr1.UnlockRAM(ctx, contracts.SecretKindForge, "persist-key", "ghp_TmpfsPersisted456"); err != nil {
		t.Fatalf("UnlockRAM tmpfs failed: %v", err)
	}
	mgr2 := auth.New(auth.Config{
		StateDir:     stateDir,
		RuntimeDir:   tmpfsDir,
		RequireTmpfs: true,
		TmpfsChecker: okChecker,
	})
	if !mgr2.IsRAMUnlocked(contracts.SecretKindForge, "persist-key") {
		t.Fatal("expected new manager to reload secret from verified tmpfs runtimeDir")
	}
}
