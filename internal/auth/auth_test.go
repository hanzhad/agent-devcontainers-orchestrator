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

func TestValidateIdentityAndPermissions(t *testing.T) {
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
	writeAgentEnv(t, looseProj, "GIT_USER_NAME=Alice\nGIT_USER_EMAIL=alice@example.com\nFORGE_AUTH=ram\n", 0o644)
	_, _, _, err = mgr.ValidateIdentity(ctx, looseProj)
	if !contracts.IsCode(err, contracts.ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed for 0644 agent.env, got %v", err)
	}

	// Empty GIT_USER_EMAIL -> ErrIdentityMissing (zero global defaults).
	missingEmailProj := t.TempDir()
	writeAgentEnv(t, missingEmailProj, "GIT_USER_NAME=Alice\nGIT_USER_EMAIL=\nFORGE_AUTH=ram\n", 0o600)
	_, _, _, err = mgr.ValidateIdentity(ctx, missingEmailProj)
	if !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ErrIdentityMissing for blank email, got %v", err)
	}

	// Valid 0600 agent.env.
	validProj := t.TempDir()
	writeAgentEnv(t, validProj, "GIT_USER_NAME=\"Alice Dev\"\nGIT_USER_EMAIL=alice@example.com\nFORGE_AUTH=ram\n", 0o600)
	name, email, mode, err := mgr.ValidateIdentity(ctx, validProj)
	if err != nil {
		t.Fatalf("ValidateIdentity failed: %v", err)
	}
	if name != "Alice Dev" || email != "alice@example.com" || mode != contracts.AuthModeRAM {
		t.Fatalf("unexpected identity: %q %q %q", name, email, mode)
	}
}

func TestRAMUnlockAndTokenMint(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	runtimeDir := t.TempDir()
	mgr := auth.New(auth.Config{StateDir: stateDir, RuntimeDir: runtimeDir})

	proj := t.TempDir()
	writeAgentEnv(t, proj, "GIT_USER_NAME=Bob\nGIT_USER_EMAIL=bob@example.com\nFORGE_AUTH=ram\n", 0o600)

	// Locked RAM fails with ErrAuthLocked.
	if mgr.IsRAMUnlocked("abc12345") {
		t.Fatal("expected locked RAM initially")
	}
	_, err := mgr.MintGitToken(ctx, proj, "abc12345")
	if !contracts.IsCode(err, contracts.ErrAuthLocked) {
		t.Fatalf("expected ErrAuthLocked, got %v", err)
	}

	// Unlock writes 0600 tmpfs and stores in memory.
	secret := "ghp_ramSecretTokenValue123456"
	if err := mgr.UnlockRAM(ctx, "abc12345", secret); err != nil {
		t.Fatalf("UnlockRAM failed: %v", err)
	}
	if !mgr.IsRAMUnlocked("abc12345") {
		t.Fatal("expected RAM unlocked")
	}
	tok, err := mgr.MintGitToken(ctx, proj, "abc12345")
	if err != nil || tok != secret {
		t.Fatalf("MintGitToken ram got (%q, %v), want %q", tok, err, secret)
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
	if !mgr2.IsRAMUnlocked("abc12345") {
		t.Fatal("expected new manager to load 0600 tmpfs token")
	}
}

func TestTokenModeAndAppJWTExchange(t *testing.T) {
	ctx := context.Background()

	// Token mode.
	tokenProj := t.TempDir()
	writeAgentEnv(t, tokenProj, "GIT_USER_NAME=Tok\nGIT_USER_EMAIL=tok@example.com\nFORGE_AUTH=token\nGH_TOKEN=ghp_StaticProjectToken999\n", 0o600)
	mgr := auth.New(auth.Config{StateDir: t.TempDir()})
	tok, err := mgr.MintGitToken(ctx, tokenProj, "k1")
	if err != nil || tok != "ghp_StaticProjectToken999" {
		t.Fatalf("token mode MintGitToken = (%q, %v)", tok, err)
	}

	// App mode: generate RSA private key.
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	})

	appProj := t.TempDir()
	keyPath := filepath.Join(appProj, ".devcontainer", "agent-devcontainer", "app.pem")
	writeAgentEnv(t, appProj, "GIT_USER_NAME=AppBot\nGIT_USER_EMAIL=app@example.com\nFORGE_AUTH=app\nFORGE_APP_ID=12345\nFORGE_APP_INSTALLATION_ID=67890\nFORGE_APP_REPOS=org/repo-a,repo-b\nFORGE_APP_KEY_FILE=app.pem\n", 0o600)
	if err := os.WriteFile(keyPath, pemBytes, 0o644); err != nil {
		t.Fatalf("write app.pem: %v", err)
	}
	_ = os.Chmod(keyPath, 0o644)

	// Reject 0644 key file.
	if _, err := mgr.MintGitToken(ctx, appProj, "appk"); !contracts.IsCode(err, contracts.ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed for 0644 pem, got %v", err)
	}

	// Fix to 0600 and verify JWT + installation exchange against mock GitHub API.
	if err := os.Chmod(keyPath, 0o600); err != nil {
		t.Fatalf("chmod app.pem: %v", err)
	}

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

	appMgr := auth.New(auth.Config{
		StateDir:      t.TempDir(),
		HTTPClient:    srv.Client(),
		GitHubAPIBase: srv.URL,
	})
	instTok, err := appMgr.MintGitToken(ctx, appProj, "appk")
	if err != nil || instTok != "ghs_installTokenSecret12345" {
		t.Fatalf("app mode MintGitToken = (%q, %v)", instTok, err)
	}

	chk, err := appMgr.DoctorLive(ctx, appProj, "appk")
	if err != nil || chk == nil || chk.Status != "pass" {
		t.Fatalf("DoctorLive app mode = (%+v, %v)", chk, err)
	}
}

func TestProvisionSigningKeyAndDoctorRedaction(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()

	type dockerCall struct {
		args  []string
		stdin string
	}
	var calls []dockerCall
	mgr := auth.New(auth.Config{
		StateDir: stateDir,
		DockerExec: func(_ context.Context, stdin []byte, name string, args ...string) (string, string, error) {
			calls = append(calls, dockerCall{
				args:  append([]string{name}, args...),
				stdin: string(stdin),
			})
			return "", "", nil
		},
	})

	pub1, err := mgr.ProvisionSigningKey(ctx, "proj1234", "container-abc", "devuser")
	if err != nil {
		t.Fatalf("ProvisionSigningKey failed: %v", err)
	}
	if !strings.HasPrefix(pub1, "ssh-ed25519 ") {
		t.Fatalf("expected ssh-ed25519 pubkey, got %q", pub1)
	}
	privPath := filepath.Join(stateDir, "signing", "proj1234", "container_signing")
	info, err := os.Stat(privPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 private signing key, err=%v mode=%#o", err, info.Mode().Perm())
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 docker exec -i calls, got %d", len(calls))
	}
	if !strings.Contains(calls[0].stdin, "BEGIN OPENSSH PRIVATE KEY") {
		t.Fatalf("expected private key streamed via stdin, got %q", calls[0].stdin)
	}
	joined0 := strings.Join(calls[0].args, " ")
	if !strings.Contains(joined0, "/home/devuser/.ssh/container_signing") {
		t.Fatalf("expected target path in remoteUser home, got %v", calls[0].args)
	}
	if !strings.Contains(joined0, "chown -R devuser /home/devuser/.ssh") {
		t.Fatalf("expected chown for non-root remoteUser, got %v", calls[0].args)
	}

	// Second call reuses the exact same key.
	pub2, err := mgr.ProvisionSigningKey(ctx, "proj1234", "container-xyz", "devuser")
	if err != nil || pub2 != pub1 {
		t.Fatalf("expected reused key %q, got (%q, %v)", pub1, pub2, err)
	}

	// DoctorLive redacts leaked tokens in error responses.
	secretTok := "ghp_VerySensitiveSecretToken987654"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("bad token: " + secretTok))
	}))
	defer srv.Close()

	badProj := t.TempDir()
	writeAgentEnv(t, badProj, "GIT_USER_NAME=Bob\nGIT_USER_EMAIL=bob@example.com\nFORGE_AUTH=token\nGH_TOKEN="+secretTok+"\n", 0o600)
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
