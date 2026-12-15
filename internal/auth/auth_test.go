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
