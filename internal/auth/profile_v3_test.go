package auth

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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type manualClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newManualClock(t0 time.Time) *manualClock {
	return &manualClock{cur: t0.UTC()}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	c.mu.Unlock()
}

type fakeAppRecord struct {
	ID            int64
	Slug          string
	BotUserID     int64
	PublicKey     *rsa.PublicKey
	Installations map[string]int64 // lower "owner/repo" -> installationID
}

type fakeEmailRecord struct {
	Email    string `json:"email"`
	Verified bool   `json:"verified"`
}

type fakeUserRecord struct {
	ID             int64
	Login          string
	Name           *string
	Email          *string
	Emails         []fakeEmailRecord
	ForbidEmails   bool
	ForbidAuthKeys bool
	SigningKeys    []string
}

type fakeGitHubREST struct {
	mu    sync.Mutex
	clock *manualClock

	apps          map[string]*fakeAppRecord // keyAppID -> app (keyAppID matches JWT signature)
	activeInstIDs map[int64]bool
	usersByPAT    map[string]*fakeUserRecord
	usersByLogin  map[string]*fakeUserRecord

	appCalls         atomic.Int64
	userCalls        atomic.Int64
	instLookupCalls  atomic.Int64
	tokenMintCalls   atomic.Int64
	signingKeysCalls atomic.Int64
	lastUsersAuthHdr atomic.Value
}

func newFakeGitHubREST(clock *manualClock) *fakeGitHubREST {
	return &fakeGitHubREST{
		clock:         clock,
		apps:          make(map[string]*fakeAppRecord),
		activeInstIDs: make(map[int64]bool),
		usersByPAT:    make(map[string]*fakeUserRecord),
		usersByLogin:  make(map[string]*fakeUserRecord),
	}
}

func (f *fakeGitHubREST) Client() *http.Client {
	return &http.Client{Transport: f}
}

func (f *fakeGitHubREST) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	f.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func (f *fakeGitHubREST) registerApp(jwtKeyID string, app *fakeAppRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.apps[jwtKeyID] = app
	for _, instID := range app.Installations {
		f.activeInstIDs[instID] = true
	}
	botLogin := app.Slug + "[bot]"
	f.usersByLogin[strings.ToLower(botLogin)] = &fakeUserRecord{
		ID:    app.BotUserID,
		Login: botLogin,
	}
}

func (f *fakeGitHubREST) registerUser(pat string, u *fakeUserRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pat != "" {
		f.usersByPAT[pat] = u
	}
	f.usersByLogin[strings.ToLower(u.Login)] = u
}

func (f *fakeGitHubREST) verifyAppJWT(authHdr string) (*fakeAppRecord, bool) {
	if !strings.HasPrefix(authHdr, "Bearer ") {
		return nil, false
	}
	tok := strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || !strings.HasPrefix(tok, "eyJ") {
		return nil, false
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, false
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if json.Unmarshal(hdrBytes, &hdr) != nil || hdr.Alg != "RS256" {
		return nil, false
	}
	claimBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	var claims struct {
		IAT int64  `json:"iat"`
		EXP int64  `json:"exp"`
		ISS string `json:"iss"`
	}
	if json.Unmarshal(claimBytes, &claims) != nil || claims.ISS == "" {
		return nil, false
	}
	nowUnix := f.clock.Now().Unix()
	if claims.EXP-claims.IAT > 600 || nowUnix < claims.IAT || nowUnix >= claims.EXP {
		return nil, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, false
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))

	f.mu.Lock()
	defer f.mu.Unlock()
	for _, app := range f.apps {
		if rsa.VerifyPKCS1v15(app.PublicKey, crypto.SHA256, digest[:], sig) == nil {
			return app, true
		}
	}
	return nil, false
}

func isAppJWTHeader(authHdr string) bool {
	if !strings.HasPrefix(authHdr, "Bearer ") {
		return false
	}
	tok := strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
	return strings.HasPrefix(tok, "eyJ") && strings.Count(tok, ".") == 2
}

func (f *fakeGitHubREST) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	authHdr := r.Header.Get("Authorization")
	p := r.URL.Path

	// §6.1 Rule 1: real api.github.com rejects App JWTs on /users/* with 401.
	if strings.HasPrefix(p, "/users/") {
		f.lastUsersAuthHdr.Store(authHdr)
		if isAppJWTHeader(authHdr) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"Integration JWT is forbidden on /users/*"}`)
			return
		}
		rest := strings.TrimPrefix(p, "/users/")
		if strings.HasSuffix(rest, "/ssh_signing_keys") {
			f.signingKeysCalls.Add(1)
			login := strings.TrimSuffix(rest, "/ssh_signing_keys")
			f.mu.Lock()
			u := f.usersByLogin[strings.ToLower(login)]
			f.mu.Unlock()
			if u == nil {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"message":"Not Found"}`)
				return
			}
			if authHdr != "" && u.ForbidAuthKeys {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"message":"Resource not accessible by personal access token"}`)
				return
			}
			out := make([]map[string]any, 0, len(u.SigningKeys))
			for i, k := range u.SigningKeys {
				out = append(out, map[string]any{"id": i + 1, "key": k})
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		f.mu.Lock()
		u := f.usersByLogin[strings.ToLower(rest)]
		f.mu.Unlock()
		if u == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": u.ID, "login": u.Login})
		return
	}

	switch {
	case r.Method == http.MethodGet && p == "/app":
		f.appCalls.Add(1)
		app, ok := f.verifyAppJWT(authHdr)
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": app.ID, "slug": app.Slug})

	case r.Method == http.MethodGet && strings.HasPrefix(p, "/repos/") && strings.HasSuffix(p, "/installation"):
		f.instLookupCalls.Add(1)
		app, ok := f.verifyAppJWT(authHdr)
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		}
		slug := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(p, "/repos/"), "/installation"))
		f.mu.Lock()
		instID, exists := app.Installations[slug]
		f.mu.Unlock()
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Not Found"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": instID})

	case r.Method == http.MethodPost && strings.HasPrefix(p, "/app/installations/") && strings.HasSuffix(p, "/access_tokens"):
		if _, ok := f.verifyAppJWT(authHdr); !ok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		}
		var instID int64
		idPart := strings.TrimSuffix(strings.TrimPrefix(p, "/app/installations/"), "/access_tokens")
		_, _ = fmt.Sscanf(idPart, "%d", &instID)
		f.mu.Lock()
		active := f.activeInstIDs[instID]
		f.mu.Unlock()
		if !active {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Installation not found"}`)
			return
		}
		seq := f.tokenMintCalls.Add(1)
		tok := buildDynamicToken("gh"+"s_", int(seq))
		exp := f.clock.Now().Add(1 * time.Hour).Format(time.RFC3339)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "expires_at": exp})

	case r.Method == http.MethodGet && p == "/user":
		f.userCalls.Add(1)
		pat := strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
		f.mu.Lock()
		u := f.usersByPAT[pat]
		f.mu.Unlock()
		if !strings.HasPrefix(authHdr, "Bearer ") || u == nil {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"Bad credentials"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    u.ID,
			"login": u.Login,
			"name":  u.Name,
			"email": u.Email,
		})

	case r.Method == http.MethodGet && p == "/user/emails":
		pat := strings.TrimSpace(strings.TrimPrefix(authHdr, "Bearer "))
		f.mu.Lock()
		u := f.usersByPAT[pat]
		f.mu.Unlock()
		if !strings.HasPrefix(authHdr, "Bearer ") || u == nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if u.ForbidEmails {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"Resource not accessible by integration"}`)
			return
		}
		_ = json.NewEncoder(w).Encode(u.Emails)

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func buildDynamicToken(prefix string, seq int) string {
	suffix := fmt.Sprintf("%06d%s", seq, strings.Repeat("a", 32))
	return prefix + suffix
}

func generateTestRSAPEMs(t *testing.T) (pkcs1PEM string, pkcs8PEM string, pub *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	p1 := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	p8Der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal PKCS8 key: %v", err)
	}
	p8 := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: p8Der})
	return string(p1), string(p8), &key.PublicKey
}

func isAllZero(buf []byte) bool {
	for _, b := range buf {
		if b != 0 {
			return false
		}
	}
	return true
}

func TestFakeGitHubREST_ConformanceContract(t *testing.T) {
	t0 := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	clock := newManualClock(t0)
	fake := newFakeGitHubREST(clock)

	pkcs1PEM, _, pub := generateTestRSAPEMs(t)
	fake.registerApp("123456", &fakeAppRecord{
		ID:            123456,
		Slug:          "demo-bot",
		BotUserID:     98765,
		PublicKey:     pub,
		Installations: map[string]int64{"acme/demo-app": 777},
	})

	rsaKey, err := parseRSAPrivateKey([]byte(pkcs1PEM))
	if err != nil {
		t.Fatalf("parseRSAPrivateKey: %v", err)
	}
	jwtTok, err := signRS256JWT("123456", rsaKey, t0)
	if err != nil {
		t.Fatalf("signRS256JWT: %v", err)
	}

	// §6.1 Rule 1: App JWT on /users/* MUST return 401.
	req, _ := http.NewRequest(http.MethodGet, "https://api.github.test/users/demo-bot%5Bbot%5D", nil)
	req.Header.Set("Authorization", "Bearer "+jwtTok)
	resp, err := fake.Client().Do(req)
	if err != nil {
		t.Fatalf("Do /users with App JWT: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for App JWT on /users/*, got %d", resp.StatusCode)
	}

	// Unauthenticated /users/* succeeds with 200.
	reqNoAuth, _ := http.NewRequest(http.MethodGet, "https://api.github.test/users/demo-bot%5Bbot%5D", nil)
	respOK, err := fake.Client().Do(reqNoAuth)
	if err != nil {
		t.Fatalf("Do unauthenticated /users: %v", err)
	}
	_ = respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for unauthenticated /users/*, got %d", respOK.StatusCode)
	}

	// Expired JWT (> 9m) is rejected with 401 on /app.
	clock.Advance(9*time.Minute + time.Second)
	reqExp, _ := http.NewRequest(http.MethodGet, "https://api.github.test/app", nil)
	reqExp.Header.Set("Authorization", "Bearer "+jwtTok)
	respExp, err := fake.Client().Do(reqExp)
	if err != nil {
		t.Fatalf("Do expired /app: %v", err)
	}
	_ = respExp.Body.Close()
	if respExp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for expired App JWT, got %d", respExp.StatusCode)
	}
}

func TestValidateProfile_V3SchemaAndAutoRejection(t *testing.T) {
	var v3 contracts.AuthProviderV3 = New(Config{StateDir: t.TempDir()})

	if err := v3.ValidateProfile(nil); !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ERR_IDENTITY_MISSING on nil profile, got %v", err)
	}

	rawBOM := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{
		"version": 1,
		"auth": "app",
		"app_id": "123456",
		"git_user_name": "demo-bot[bot]",
		"git_user_email": "98765+demo-bot[bot]@users.noreply.github.com",
		"secret_source": "file",
		"secret_file": "secrets/app.pem"
	}`)...)
	parsed, err := contracts.ParseProjectProfileJSON(rawBOM)
	if err != nil {
		t.Fatalf("ValidateProfileJSON with UTF-8 BOM failed: %v", err)
	}
	if err := v3.ValidateProfile(parsed); err != nil {
		t.Fatalf("ValidateProfile failed: %v", err)
	}

	badAuto := &contracts.ProjectProfile{
		Version:       1,
		Auth:          contracts.AuthModeToken,
		GitUserName:   "Demo User",
		GitUserEmail:  "100+demo@users.noreply.github.com",
		SecretSource:  contracts.SecretSourceRAM,
		SecretKey:     "demo-key",
		SigningSource: contracts.SigningSource("auto"),
	}
	if err := v3.ValidateProfile(badAuto); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT for auto signing_source, got %v", err)
	}

	inlineTok := buildDynamicToken("gh"+"p_", 9)
	badInline := *parsed
	badInline.GitUserName = inlineTok
	if err := v3.ValidateProfile(&badInline); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT for inline token, got %v", err)
	}
}

func TestVerifyAndInitProfile_AppModeBVAMatrix(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	clock := newManualClock(t0)
	fake := newFakeGitHubREST(clock)

	pkcs1PEM, pkcs8PEM, pub1 := generateTestRSAPEMs(t)
	otherPEM, _, pubOther := generateTestRSAPEMs(t)

	fake.registerApp("123456", &fakeAppRecord{
		ID:        123456,
		Slug:      "demo-bot",
		BotUserID: 98765,
		PublicKey: pub1,
		Installations: map[string]int64{
			"acme/demo-app":    501,
			"acme/sidecar-lib": 501,
			"other/extra-repo": 502,
		},
	})
	fake.registerApp("999999", &fakeAppRecord{
		ID:            999999,
		Slug:          "wrong-bot",
		BotUserID:     11111,
		PublicKey:     pubOther,
		Installations: map[string]int64{"acme/demo-app": 601},
	})

	mgr := New(Config{
		StateDir:         t.TempDir(),
		HTTPClient:       fake.Client(),
		GitHubAPIBaseURL: "https://api.github.test",
		Now:              clock.Now,
	})

	// 1. InitProfile without TargetRepos omits Authorization on /users/{slug}[bot] and discovers bot identity.
	initResp, err := mgr.InitProfile(ctx, contracts.ProfileInitRequest{
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		SecretSource: contracts.SecretSourceFile,
		SecretFile:   "secrets/app.pem",
		Credentials:  &contracts.EphemeralCredentials{ForgeSecret: pkcs1PEM},
	})
	if err != nil {
		t.Fatalf("InitProfile (app, zero repos) failed: %v", err)
	}
	if initResp.Profile.GitUserName != "demo-bot[bot]" || initResp.Profile.GitUserEmail != "98765+demo-bot[bot]@users.noreply.github.com" {
		t.Fatalf("unexpected discovered bot profile: %+v", initResp.Profile)
	}
	if gotHdr, _ := fake.lastUsersAuthHdr.Load().(string); gotHdr != "" {
		t.Fatalf("expected empty Authorization header on /users/* when TargetRepos is empty, got %q", gotHdr)
	}

	// 2. PKCS#8 key + multi-repo verification deduplicates shared installationID 501 and checks all repos.
	beforeMints := fake.tokenMintCalls.Load()
	verified, err := mgr.VerifyProfile(
		ctx,
		&initResp.Profile,
		&contracts.EphemeralCredentials{ForgeSecret: pkcs8PEM},
		[]string{"acme/demo-app", "https://github.com/Acme/Sidecar-Lib.git", "git@github.com:other/extra-repo.git"},
		true,
	)
	if err != nil {
		t.Fatalf("VerifyProfile (PKCS#8, 3 repos across 2 installations) failed: %v", err)
	}
	if verified.Login != "demo-bot[bot]" || verified.DatabaseID != 98765 {
		t.Fatalf("unexpected VerifiedIdentity: %+v", verified)
	}
	if delta := fake.tokenMintCalls.Load() - beforeMints; delta != 2 {
		t.Fatalf("expected 2 token mints for 2 unique installation IDs (501, 502), got %d", delta)
	}
	if gotHdr, _ := fake.lastUsersAuthHdr.Load().(string); !strings.HasPrefix(gotHdr, "Bearer ghs_") {
		t.Fatalf("expected installation token Authorization on /users/* when TargetRepos non-empty, got %q", gotHdr)
	}

	// 3. Secondary repository missing installation -> ERR_IDENTITY_MISMATCH naming the secondary repo.
	_, err = mgr.VerifyProfile(
		ctx,
		&initResp.Profile,
		&contracts.EphemeralCredentials{ForgeSecret: pkcs1PEM},
		[]string{"acme/demo-app", "acme/missing-sidecar"},
		true,
	)
	ee, ok := contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrIdentityMismatch || !strings.Contains(ee.Message, "acme/missing-sidecar") {
		t.Fatalf("expected ERR_IDENTITY_MISMATCH naming acme/missing-sidecar, got %v", err)
	}

	// 4. Key belongs to app_id 999999 while profile specifies 123456 -> ERR_IDENTITY_MISMATCH.
	_, err = mgr.VerifyProfile(
		ctx,
		&initResp.Profile,
		&contracts.EphemeralCredentials{ForgeSecret: otherPEM},
		[]string{"acme/demo-app"},
		true,
	)
	if !contracts.IsCode(err, contracts.ErrIdentityMismatch) {
		t.Fatalf("expected ERR_IDENTITY_MISMATCH for mismatched app_id key, got %v", err)
	}

	// 5. Wrong git_user_name or git_user_email -> ERR_IDENTITY_MISMATCH with exact expected hint.
	wrongEmail := initResp.Profile
	wrongEmail.GitUserEmail = "111+wrong@users.noreply.github.com"
	_, err = mgr.VerifyProfile(ctx, &wrongEmail, &contracts.EphemeralCredentials{ForgeSecret: pkcs1PEM}, nil, true)
	ee, ok = contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrIdentityMismatch {
		t.Fatalf("expected ERR_IDENTITY_MISMATCH for wrong bot email, got %v", err)
	}
	wantHint := `Update .devcontainer/agent-devcontainer/profile.json: expected git_user_name="demo-bot[bot]" and git_user_email="98765+demo-bot[bot]@users.noreply.github.com".`
	if ee.Hint != wantHint {
		t.Fatalf("unexpected mismatch hint:\ngot:  %s\nwant: %s", ee.Hint, wantHint)
	}

	// 6. Malformed RSA PEM -> ERR_INVALID_ARGUMENT with secret redacted.
	badSecret := buildDynamicToken("gh"+"p_", 77)
	_, err = mgr.VerifyProfile(ctx, &initResp.Profile, &contracts.EphemeralCredentials{ForgeSecret: "not-a-pem-" + badSecret}, nil, true)
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT for malformed PEM, got %v", err)
	}
	if strings.Contains(err.Error(), badSecret) {
		t.Fatalf("error leaked raw secret material: %v", err)
	}
}

func TestVerifyAndInitProfile_TokenModeBVAMatrix(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	clock := newManualClock(t0)
	fake := newFakeGitHubREST(clock)

	privPEM, pubLine, err := generateEd25519Keypair("bot-signing")
	if err != nil {
		t.Fatalf("generateEd25519Keypair: %v", err)
	}
	_, otherPubLine, err := generateEd25519Keypair("other-signing")
	if err != nil {
		t.Fatalf("generateEd25519Keypair other: %v", err)
	}
	normPub := sshPubPrefix(pubLine)

	patNullName := buildDynamicToken("gh"+"p_", 1)
	fake.registerUser(patNullName, &fakeUserRecord{
		ID:             424242,
		Login:          "null-name-agent",
		Name:           nil, // "name": null on GitHub /user
		Email:          nil,
		ForbidEmails:   true,
		ForbidAuthKeys: true, // restricted fine-grained PAT returns 403 on authenticated /ssh_signing_keys
		SigningKeys:    []string{pubLine},
	})

	displayName := "  Alice Agent  "
	patNamed := buildDynamicToken("gh"+"p_", 2)
	fake.registerUser(patNamed, &fakeUserRecord{
		ID:    515151,
		Login: "alice-agent",
		Name:  &displayName,
		Emails: []fakeEmailRecord{
			{Email: "alice.verified@acme.test", Verified: true},
			{Email: "alice.unverified@acme.test", Verified: false},
		},
		SigningKeys: []string{pubLine},
	})

	patMissingKey := buildDynamicToken("gh"+"p_", 3)
	fake.registerUser(patMissingKey, &fakeUserRecord{
		ID:          616161,
		Login:       "no-key-agent",
		SigningKeys: []string{otherPubLine},
	})

	mgr := New(Config{
		StateDir:         t.TempDir(),
		HTTPClient:       fake.Client(),
		GitHubAPIBaseURL: "https://api.github.test",
		Now:              clock.Now,
	})

	// 1. "name": null falls back to Login, and 403 on authenticated /ssh_signing_keys retries unauthenticated.
	beforeKeyCalls := fake.signingKeysCalls.Load()
	initNull, err := mgr.InitProfile(ctx, contracts.ProfileInitRequest{
		Auth:          contracts.AuthModeToken,
		SecretSource:  contracts.SecretSourceFile,
		SecretFile:    "secrets/pat.token",
		SigningSource: contracts.SigningSourceFile,
		SigningFile:   "secrets/id_ed25519",
		Credentials: &contracts.EphemeralCredentials{
			ForgeSecret:       patNullName,
			SigningPrivateKey: string(privPEM),
		},
	})
	if err != nil {
		t.Fatalf("InitProfile (token, null name, 403 auth keys) failed: %v", err)
	}
	if initNull.Profile.GitUserName != "null-name-agent" {
		t.Fatalf("expected fallback to login 'null-name-agent', got %q", initNull.Profile.GitUserName)
	}
	if initNull.Profile.GitUserEmail != "424242+null-name-agent@users.noreply.github.com" {
		t.Fatalf("unexpected noreply email: %q", initNull.Profile.GitUserEmail)
	}
	if delta := fake.signingKeysCalls.Load() - beforeKeyCalls; delta != 2 {
		t.Fatalf("expected 2 /ssh_signing_keys calls (403 auth + 200 unauth retry), got %d", delta)
	}

	// 2. Trimmed display name + verified secondary email via GET /user/emails passes; unverified email fails.
	initNamed, err := mgr.InitProfile(ctx, contracts.ProfileInitRequest{
		Auth:          contracts.AuthModeToken,
		GitUserEmail:  "alice.verified@acme.test",
		SecretSource:  contracts.SecretSourceFile,
		SecretFile:    "secrets/pat.token",
		SigningSource: contracts.SigningSourceFile,
		SigningFile:   "secrets/id_ed25519",
		Credentials: &contracts.EphemeralCredentials{
			ForgeSecret:       patNamed,
			SigningPrivateKey: string(privPEM),
		},
	})
	if err != nil {
		t.Fatalf("InitProfile with verified /user/emails address failed: %v", err)
	}
	if initNamed.Profile.GitUserName != "Alice Agent" {
		t.Fatalf("expected trimmed name 'Alice Agent', got %q", initNamed.Profile.GitUserName)
	}

	unverifiedProf := initNamed.Profile
	unverifiedProf.GitUserEmail = "alice.unverified@acme.test"
	_, err = mgr.VerifyProfile(ctx, &unverifiedProf, &contracts.EphemeralCredentials{
		ForgeSecret:       patNamed,
		SigningPrivateKey: string(privPEM),
	}, nil, true)
	ee, ok := contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrIdentityMismatch {
		t.Fatalf("expected ERR_IDENTITY_MISMATCH for unverified email, got %v", err)
	}
	wantEmailHint := `Update .devcontainer/agent-devcontainer/profile.json: expected git_user_email="515151+alice-agent@users.noreply.github.com" (or a verified email on @alice-agent).`
	if ee.Hint != wantEmailHint {
		t.Fatalf("unexpected email mismatch hint:\ngot:  %s\nwant: %s", ee.Hint, wantEmailHint)
	}

	// 3. Unregistered SSH signing key -> ERR_IDENTITY_MISMATCH with exact registration hint.
	missingKeyProf := contracts.ProjectProfile{
		Version:       1,
		Auth:          contracts.AuthModeToken,
		GitUserName:   "No Key Agent",
		GitUserEmail:  "616161+no-key-agent@users.noreply.github.com",
		SecretSource:  contracts.SecretSourceFile,
		SecretFile:    "secrets/pat.token",
		SigningSource: contracts.SigningSourceFile,
		SigningFile:   "secrets/id_ed25519",
	}
	_, err = mgr.VerifyProfile(ctx, &missingKeyProf, &contracts.EphemeralCredentials{
		ForgeSecret:       patMissingKey,
		SigningPrivateKey: string(privPEM),
	}, nil, true)
	ee, ok = contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrIdentityMismatch {
		t.Fatalf("expected ERR_IDENTITY_MISMATCH for unregistered SSH key, got %v", err)
	}
	wantKeyHint := fmt.Sprintf("Register public signing key '%s' under GitHub Settings -> SSH and GPG keys.", normPub)
	if ee.Hint != wantKeyHint {
		t.Fatalf("unexpected signing key hint:\ngot:  %s\nwant: %s", ee.Hint, wantKeyHint)
	}

	// 4. Invalid PAT -> ERR_IDENTITY_MISMATCH with PAT redacted.
	badPAT := buildDynamicToken("gh"+"p_", 99)
	_, err = mgr.VerifyProfile(ctx, &missingKeyProf, &contracts.EphemeralCredentials{
		ForgeSecret:       badPAT,
		SigningPrivateKey: string(privPEM),
	}, nil, true)
	if !contracts.IsCode(err, contracts.ErrIdentityMismatch) {
		t.Fatalf("expected ERR_IDENTITY_MISMATCH for invalid PAT, got %v", err)
	}
	if strings.Contains(err.Error(), badPAT) {
		t.Fatalf("error leaked PAT: %v", err)
	}
}

func TestVerifyProfile_ManualClock15mTTLBVAAndCacheInvalidation(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	clock := newManualClock(t0)
	fake := newFakeGitHubREST(clock)

	priv1, pub1, err := generateEd25519Keypair("k1")
	if err != nil {
		t.Fatalf("generateEd25519Keypair k1: %v", err)
	}
	priv2, pub2, err := generateEd25519Keypair("k2")
	if err != nil {
		t.Fatalf("generateEd25519Keypair k2: %v", err)
	}
	pat1 := buildDynamicToken("gh"+"p_", 10)
	pat2 := buildDynamicToken("gh"+"p_", 11)
	u := &fakeUserRecord{
		ID:          7001,
		Login:       "cache-bot",
		SigningKeys: []string{pub1, pub2},
	}
	fake.registerUser(pat1, u)
	fake.registerUser(pat2, u)

	mgr := New(Config{
		StateDir:         t.TempDir(),
		HTTPClient:       fake.Client(),
		GitHubAPIBaseURL: "https://api.github.test",
		Now:              clock.Now,
	})

	prof := &contracts.ProjectProfile{
		Version:       1,
		Auth:          contracts.AuthModeToken,
		GitUserName:   "Cache Bot",
		GitUserEmail:  "7001+cache-bot@users.noreply.github.com",
		SecretSource:  contracts.SecretSourceFile,
		SecretFile:    "secrets/pat.token",
		SigningSource: contracts.SigningSourceFile,
		SigningFile:   "secrets/id_ed25519",
	}
	creds1 := &contracts.EphemeralCredentials{ForgeSecret: pat1, SigningPrivateKey: string(priv1)}
	reposA := []string{"acme/repo-b", "acme/repo-a"}

	// t0: initial miss -> live call #1.
	if _, err := mgr.VerifyProfile(ctx, prof, creds1, reposA, false); err != nil {
		t.Fatalf("initial VerifyProfile failed: %v", err)
	}
	if got := fake.userCalls.Load(); got != 1 {
		t.Fatalf("expected 1 /user call at t0, got %d", got)
	}

	// t0 + 14m59s with reordered/URL-formatted targetRepos -> cache HIT (still 1 call).
	clock.Advance(14*time.Minute + 59*time.Second)
	if _, err := mgr.VerifyProfile(ctx, prof, creds1, []string{"https://github.com/ACME/Repo-A.git", "git@github.com:acme/repo-b.git"}, false); err != nil {
		t.Fatalf("VerifyProfile at 14m59s failed: %v", err)
	}
	if got := fake.userCalls.Load(); got != 1 {
		t.Fatalf("expected cache hit at 14m59s (1 /user call), got %d", got)
	}

	// t0 + 15m01s (advance +2s) -> cache MISS (2 calls).
	clock.Advance(2 * time.Second)
	if _, err := mgr.VerifyProfile(ctx, prof, creds1, reposA, false); err != nil {
		t.Fatalf("VerifyProfile at 15m01s failed: %v", err)
	}
	if got := fake.userCalls.Load(); got != 2 {
		t.Fatalf("expected cache miss at 15m01s (2 /user calls), got %d", got)
	}

	// bypassCache=true inside fresh 15m window -> forced live (3 calls).
	clock.Advance(1 * time.Second)
	if _, err := mgr.VerifyProfile(ctx, prof, creds1, reposA, true); err != nil {
		t.Fatalf("VerifyProfile bypassCache=true failed: %v", err)
	}
	if got := fake.userCalls.Load(); got != 3 {
		t.Fatalf("expected forced live call with bypassCache=true (3 /user calls), got %d", got)
	}

	// Invalidation across every cacheKey input dimension: profile field, forgeSecret, signingKey, targetRepos.
	profRenamed := *prof
	profRenamed.GitUserName = "Cache Bot v2"
	if _, err := mgr.VerifyProfile(ctx, &profRenamed, creds1, reposA, false); err != nil {
		t.Fatalf("VerifyProfile profile mutation: %v", err)
	}
	if _, err := mgr.VerifyProfile(ctx, prof, &contracts.EphemeralCredentials{ForgeSecret: pat2, SigningPrivateKey: string(priv1)}, reposA, false); err != nil {
		t.Fatalf("VerifyProfile forgeSecret rotation: %v", err)
	}
	if _, err := mgr.VerifyProfile(ctx, prof, &contracts.EphemeralCredentials{ForgeSecret: pat1, SigningPrivateKey: string(priv2)}, reposA, false); err != nil {
		t.Fatalf("VerifyProfile signingKey rotation: %v", err)
	}
	if _, err := mgr.VerifyProfile(ctx, prof, creds1, []string{"acme/repo-a", "acme/repo-b", "acme/repo-c"}, false); err != nil {
		t.Fatalf("VerifyProfile targetRepos addition: %v", err)
	}
	if got := fake.userCalls.Load(); got != 7 {
		t.Fatalf("expected 4 distinct cache misses across 4 dimensions (total 7), got %d", got)
	}
}

func TestRAMVault_ErrRAMLockedExactAndLockRAM(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	clock := newManualClock(t0)
	fake := newFakeGitHubREST(clock)

	privPEM, pubLine, err := generateEd25519Keypair("ram-key")
	if err != nil {
		t.Fatalf("generateEd25519Keypair: %v", err)
	}
	pat := buildDynamicToken("gh"+"p_", 21)
	fake.registerUser(pat, &fakeUserRecord{
		ID:          8080,
		Login:       "ram-agent",
		SigningKeys: []string{pubLine},
	})

	runtimeDir := t.TempDir()
	mgr := New(Config{
		StateDir:         t.TempDir(),
		RuntimeDir:       runtimeDir,
		HTTPClient:       fake.Client(),
		GitHubAPIBaseURL: "https://api.github.test",
		Now:              clock.Now,
	})

	prof := &contracts.ProjectProfile{
		Version:       1,
		Auth:          contracts.AuthModeToken,
		GitUserName:   "RAM Agent",
		GitUserEmail:  "8080+ram-agent@users.noreply.github.com",
		SecretSource:  contracts.SecretSourceRAM,
		SecretKey:     "forge-ram-key",
		SigningSource: contracts.SigningSourceRAM,
		SigningKey:    "sig-ram-key",
	}

	// 1. Locked forge RAM key MUST return ERR_RAM_LOCKED (never ERR_IDENTITY_MISSING) across all entrypoints.
	assertForgeLocked := func(label string, err error) {
		t.Helper()
		ee, ok := contracts.AsEngineError(err)
		if !ok || ee.Code != contracts.ErrRAMLocked || ee.Key != "forge-ram-key" {
			t.Fatalf("%s: expected ERR_RAM_LOCKED for forge-ram-key, got %v", label, err)
		}
		if ee.Hint != "Run 'devcontainer-orchestrator auth-unlock --key forge-ram-key'." {
			t.Fatalf("%s: unexpected hint %q", label, ee.Hint)
		}
	}
	_, err = mgr.VerifyProfile(ctx, prof, nil, nil, false)
	assertForgeLocked("VerifyProfile", err)
	_, err = mgr.InitProfile(ctx, contracts.ProfileInitRequest{
		Auth:          contracts.AuthModeToken,
		SecretSource:  contracts.SecretSourceRAM,
		SecretKey:     "forge-ram-key",
		SigningSource: contracts.SigningSourceRAM,
		SigningKey:    "sig-ram-key",
	})
	assertForgeLocked("InitProfile", err)
	assertForgeLocked("BindSlotCredentials", mgr.BindSlotCredentials(ctx, "slot-1", "acme/demo-app", prof, nil))
	_, _, err = mgr.MintTokenForProfile(ctx, prof, nil, "acme/demo-app")
	assertForgeLocked("MintTokenForProfile", err)
	_, _, err = mgr.MintSlotGitToken(ctx, "slot-unseen", "acme/demo-app", prof)
	assertForgeLocked("MintSlotGitToken(post-restart)", err)

	// 2. Unlock forge key only -> locked signing key returns ERR_RAM_LOCKED with --kind signing hint.
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "forge-ram-key", pat); err != nil {
		t.Fatalf("UnlockRAM forge: %v", err)
	}
	_, err = mgr.VerifyProfile(ctx, prof, nil, nil, false)
	ee, ok := contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrRAMLocked || ee.Key != "sig-ram-key" {
		t.Fatalf("expected ERR_RAM_LOCKED for sig-ram-key, got %v", err)
	}
	if ee.Hint != "Run 'devcontainer-orchestrator auth-unlock --key sig-ram-key --kind signing'." {
		t.Fatalf("unexpected signing lock hint: %q", ee.Hint)
	}

	// 3. Unlock signing key -> VerifyProfile succeeds and caches; LockRAM invalidates access immediately.
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindSigning, "sig-ram-key", string(privPEM)); err != nil {
		t.Fatalf("UnlockRAM signing: %v", err)
	}
	if _, err := mgr.VerifyProfile(ctx, prof, nil, nil, false); err != nil {
		t.Fatalf("VerifyProfile after unlock failed: %v", err)
	}
	if err := mgr.LockRAM(ctx, "forge-ram-key"); err != nil {
		t.Fatalf("LockRAM: %v", err)
	}
	if mgr.IsRAMUnlocked(contracts.SecretKindForge, "forge-ram-key") {
		t.Fatalf("expected IsRAMUnlocked=false after LockRAM")
	}
	if _, statErr := os.Stat(filepath.Join(runtimeDir, "ram-tokens", "forge-ram-key")); !os.IsNotExist(statErr) {
		t.Fatalf("expected tmpfs secret file removed on LockRAM, statErr=%v", statErr)
	}
	_, err = mgr.VerifyProfile(ctx, prof, nil, nil, false)
	assertForgeLocked("VerifyProfile after LockRAM", err)

	if err := mgr.LockRAM(ctx, "../bad"); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT for invalid LockRAM key, got %v", err)
	}
}

func TestLockRAM_EvictsAndZeroWipesBoundSlotCredentials(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	clock := newManualClock(t0)
	fake := newFakeGitHubREST(clock)

	pkcs1PEM, _, pub := generateTestRSAPEMs(t)
	fake.registerApp("123456", &fakeAppRecord{
		ID:            123456,
		Slug:          "demo-bot",
		BotUserID:     98765,
		PublicKey:     pub,
		Installations: map[string]int64{"acme/demo-app": 401},
	})
	privSSH, _, err := generateEd25519Keypair("lock-ram-ssh")
	if err != nil {
		t.Fatalf("generateEd25519Keypair: %v", err)
	}

	mgr := New(Config{
		StateDir:         t.TempDir(),
		RuntimeDir:       t.TempDir(),
		HTTPClient:       fake.Client(),
		GitHubAPIBaseURL: "https://api.github.test",
		Now:              clock.Now,
		DockerExec: func(_ context.Context, _ []byte, _ string, _ ...string) (string, string, error) {
			return "", "", nil
		},
	})

	patK := buildDynamicToken("gh"+"p_", 41)
	patOther := buildDynamicToken("gh"+"p_", 42)
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "k", patK); err != nil {
		t.Fatalf("UnlockRAM forge k: %v", err)
	}
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindSigning, "k", string(privSSH)); err != nil {
		t.Fatalf("UnlockRAM signing k: %v", err)
	}
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "other-k", patOther); err != nil {
		t.Fatalf("UnlockRAM forge other-k: %v", err)
	}
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindSigning, "other-k", string(privSSH)); err != nil {
		t.Fatalf("UnlockRAM signing other-k: %v", err)
	}
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "app-k", pkcs1PEM); err != nil {
		t.Fatalf("UnlockRAM forge app-k: %v", err)
	}

	ramTokProf := &contracts.ProjectProfile{
		Version:       1,
		Auth:          contracts.AuthModeToken,
		GitUserName:   "LockRAM Agent",
		GitUserEmail:  "900+lockram@users.noreply.github.com",
		SecretSource:  contracts.SecretSourceRAM,
		SecretKey:     "k",
		SigningSource: contracts.SigningSourceRAM,
		SigningKey:    "k",
	}
	otherTokProf := &contracts.ProjectProfile{
		Version:       1,
		Auth:          contracts.AuthModeToken,
		GitUserName:   "Other Agent",
		GitUserEmail:  "901+other@users.noreply.github.com",
		SecretSource:  contracts.SecretSourceRAM,
		SecretKey:     "other-k",
		SigningSource: contracts.SigningSourceRAM,
		SigningKey:    "other-k",
	}
	ramAppProf := &contracts.ProjectProfile{
		Version:      1,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		GitUserName:  "demo-bot[bot]",
		GitUserEmail: "98765+demo-bot[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceRAM,
		SecretKey:    "app-k",
	}

	if err := mgr.BindSlotCredentials(ctx, "slot-lock-tok", "acme/demo-app", ramTokProf, nil); err != nil {
		t.Fatalf("BindSlotCredentials slot-lock-tok: %v", err)
	}
	if err := mgr.BindSlotCredentials(ctx, "slot-other-tok", "acme/demo-app", otherTokProf, nil); err != nil {
		t.Fatalf("BindSlotCredentials slot-other-tok: %v", err)
	}
	if err := mgr.BindSlotCredentials(ctx, "slot-lock-app", "acme/demo-app", ramAppProf, nil); err != nil {
		t.Fatalf("BindSlotCredentials slot-lock-app: %v", err)
	}
	if _, _, err := mgr.MintSlotGitToken(ctx, "slot-lock-app", "acme/demo-app", ramAppProf); err != nil {
		t.Fatalf("MintSlotGitToken slot-lock-app before LockRAM: %v", err)
	}

	mgr.slotMu.RLock()
	tokForgeAlias := mgr.slotBindings["slot-lock-tok"].forgeSecret
	tokSignAlias := mgr.slotBindings["slot-lock-tok"].signingKey
	otherForgeAlias := mgr.slotBindings["slot-other-tok"].forgeSecret
	appForgeAlias := mgr.slotBindings["slot-lock-app"].forgeSecret
	appMintedAlias := mgr.slotBindings["slot-lock-app"].mintedTokens["acme/demo-app"].val
	mgr.slotMu.RUnlock()

	if isAllZero(tokForgeAlias) || isAllZero(tokSignAlias) || isAllZero(appForgeAlias) || isAllZero(appMintedAlias) {
		t.Fatalf("expected bound secret slices to be non-zero before LockRAM")
	}

	// LockRAM("k") must zero-wipe and evict slot-lock-tok while preserving slot-other-tok and slot-lock-app.
	if err := mgr.LockRAM(ctx, "k"); err != nil {
		t.Fatalf("LockRAM(k): %v", err)
	}
	if !isAllZero(tokForgeAlias) || !isAllZero(tokSignAlias) {
		t.Fatalf("expected slot-lock-tok forgeSecret and signingKey zero-wiped by LockRAM(k)")
	}
	mgr.slotMu.RLock()
	_, tokStillBound := mgr.slotBindings["slot-lock-tok"]
	mgr.slotMu.RUnlock()
	if tokStillBound {
		t.Fatalf("expected slot-lock-tok evicted from slotBindings on LockRAM(k)")
	}
	if _, _, err := mgr.MintSlotGitToken(ctx, "slot-lock-tok", "acme/demo-app", ramTokProf); !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED from MintSlotGitToken(ramTokProf) after LockRAM(k), got %v", err)
	}
	if _, _, err := mgr.MintSlotGitToken(ctx, "slot-lock-tok", "acme/demo-app", nil); !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED from MintSlotGitToken(nil) after LockRAM(k), got %v", err)
	}
	if _, err := mgr.ProvisionSlotSigningKey(ctx, "slot-lock-tok", "ctr-1", "devuser"); !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED from ProvisionSlotSigningKey after LockRAM(k), got %v", err)
	}
	if isAllZero(otherForgeAlias) {
		t.Fatalf("expected unrelated slot-other-tok forgeSecret untouched by LockRAM(k)")
	}
	if gotOther, _, err := mgr.MintSlotGitToken(ctx, "slot-other-tok", "acme/demo-app", otherTokProf); err != nil || gotOther != patOther {
		t.Fatalf("expected slot-other-tok MintSlotGitToken to remain intact, got %q err=%v", gotOther, err)
	}

	// LockRAM("app-k") must zero-wipe both appForgeAlias and cached mintedTokens installation token bytes.
	if err := mgr.LockRAM(ctx, "app-k"); err != nil {
		t.Fatalf("LockRAM(app-k): %v", err)
	}
	if !isAllZero(appForgeAlias) || !isAllZero(appMintedAlias) {
		t.Fatalf("expected slot-lock-app forgeSecret and mintedTokens zero-wiped by LockRAM(app-k)")
	}
	if _, _, err := mgr.MintSlotGitToken(ctx, "slot-lock-app", "acme/demo-app", ramAppProf); !contracts.IsCode(err, contracts.ErrRAMLocked) {
		t.Fatalf("expected ERR_RAM_LOCKED from MintSlotGitToken(ramAppProf) after LockRAM(app-k), got %v", err)
	}
}

func TestMintSlotGitToken_AppExpiry5mRefreshAndPrimaryRepoDefault(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	clock := newManualClock(t0)
	fake := newFakeGitHubREST(clock)

	pkcs1PEM, _, pub := generateTestRSAPEMs(t)
	appRec := &fakeAppRecord{
		ID:        123456,
		Slug:      "demo-bot",
		BotUserID: 98765,
		PublicKey: pub,
		Installations: map[string]int64{
			"acme/demo-app":    901,
			"acme/sidecar-lib": 902,
		},
	}
	fake.registerApp("123456", appRec)

	mgr := New(Config{
		StateDir:         t.TempDir(),
		HTTPClient:       fake.Client(),
		GitHubAPIBaseURL: "https://api.github.test",
		Now:              clock.Now,
	})

	prof := &contracts.ProjectProfile{
		Version:      1,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		GitUserName:  "demo-bot[bot]",
		GitUserEmail: "98765+demo-bot[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceFile,
		SecretFile:   "secrets/app.pem",
	}
	if err := mgr.BindSlotCredentials(ctx, "slot-app-1", "https://github.com/acme/demo-app.git", prof, &contracts.EphemeralCredentials{ForgeSecret: pkcs1PEM}); err != nil {
		t.Fatalf("BindSlotCredentials: %v", err)
	}

	// 1. Initial mint at t0 (expires at t0 + 1h).
	tok1, exp1, err := mgr.MintSlotGitToken(ctx, "slot-app-1", "acme/demo-app", prof)
	if err != nil {
		t.Fatalf("MintSlotGitToken initial: %v", err)
	}
	if !exp1.Equal(t0.Add(1 * time.Hour)) {
		t.Fatalf("expected expiresAt=%v, got %v", t0.Add(1*time.Hour), exp1)
	}
	mgr.slotMu.RLock()
	tok1Backing := mgr.slotBindings["slot-app-1"].mintedTokens["acme/demo-app"].val
	mgr.slotMu.RUnlock()
	if isAllZero(tok1Backing) {
		t.Fatalf("expected active token buffer to be non-zero")
	}

	// 2. At t0 + 54m59s (within expiresAt - 5m window): cached token reused for explicit and empty targetRepo (GET /api/user).
	clock.Advance(54*time.Minute + 59*time.Second)
	tokReuse, _, err := mgr.MintSlotGitToken(ctx, "slot-app-1", "acme/demo-app", prof)
	if err != nil || tokReuse != tok1 {
		t.Fatalf("expected cached token reuse at 54m59s, got tok=%q err=%v", tokReuse, err)
	}
	tokEmptyRepo, _, err := mgr.MintSlotGitToken(ctx, "slot-app-1", "", prof)
	if err != nil || tokEmptyRepo != tok1 {
		t.Fatalf("expected empty targetRepo to default to primaryRepo and reuse token, got tok=%q err=%v", tokEmptyRepo, err)
	}
	if got := fake.tokenMintCalls.Load(); got != 1 {
		t.Fatalf("expected 1 installation token mint before 55m, got %d", got)
	}

	// 3. Secondary repo mints a separate repo-scoped token.
	tokSidecar, _, err := mgr.MintSlotGitToken(ctx, "slot-app-1", "acme/sidecar-lib", prof)
	if err != nil || tokSidecar == tok1 {
		t.Fatalf("expected distinct token for secondary repo, got tok=%q err=%v", tokSidecar, err)
	}

	// 4. At t0 + 55m00s (advance +1s -> exact expiresAt - 5m boundary): refreshes token AND zero-wipes tok1Backing!
	clock.Advance(1 * time.Second)
	tok2, exp2, err := mgr.MintSlotGitToken(ctx, "slot-app-1", "acme/demo-app", prof)
	if err != nil {
		t.Fatalf("MintSlotGitToken at 55m00s failed: %v", err)
	}
	if tok2 == tok1 || !exp2.Equal(clock.Now().Add(1*time.Hour)) {
		t.Fatalf("expected fresh 1h token at 55m00s, got tok2=%q exp2=%v", tok2, exp2)
	}
	if !isAllZero(tok1Backing) {
		t.Fatalf("expected expired installation token bytes to be zero-wiped on refresh")
	}

	// 5. Stale cached installationID (901 removed, reinstalled as 999) recovers cleanly on next refresh.
	fake.mu.Lock()
	delete(fake.activeInstIDs, 901)
	fake.activeInstIDs[999] = true
	appRec.Installations["acme/demo-app"] = 999
	fake.mu.Unlock()
	clock.Advance(56 * time.Minute)
	tok3, _, err := mgr.MintSlotGitToken(ctx, "slot-app-1", "acme/demo-app", prof)
	if err != nil || tok3 == tok2 {
		t.Fatalf("expected installationID re-resolution on 404, got tok3=%q err=%v", tok3, err)
	}
}

func TestSlotCredentials_ZeroWipePostRestartAndProvisionSigningKey(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	clock := newManualClock(t0)
	fake := newFakeGitHubREST(clock)

	pkcs1PEM, _, pub := generateTestRSAPEMs(t)
	fake.registerApp("123456", &fakeAppRecord{
		ID:            123456,
		Slug:          "demo-bot",
		BotUserID:     98765,
		PublicKey:     pub,
		Installations: map[string]int64{"acme/demo-app": 301},
	})
	privSSH, pubSSH, err := generateEd25519Keypair("slot-ssh")
	if err != nil {
		t.Fatalf("generateEd25519Keypair: %v", err)
	}
	normPubSSH := sshPubPrefix(pubSSH)

	var execCalls []string
	stateDir := t.TempDir()
	runtimeDir := t.TempDir()
	mgr := New(Config{
		StateDir:         stateDir,
		RuntimeDir:       runtimeDir,
		HTTPClient:       fake.Client(),
		GitHubAPIBaseURL: "https://api.github.test",
		Now:              clock.Now,
		DockerExec: func(_ context.Context, _ []byte, name string, args ...string) (string, string, error) {
			execCalls = append(execCalls, name+" "+strings.Join(args, " "))
			return "", "", nil
		},
	})

	tokenProf := &contracts.ProjectProfile{
		Version:       1,
		Auth:          contracts.AuthModeToken,
		GitUserName:   "Slot Agent",
		GitUserEmail:  "900+slot@users.noreply.github.com",
		SecretSource:  contracts.SecretSourceFile,
		SecretFile:    "secrets/pat.token",
		SigningSource: contracts.SigningSourceFile,
		SigningFile:   "secrets/id_ed25519",
	}
	appProf := &contracts.ProjectProfile{
		Version:      1,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		GitUserName:  "demo-bot[bot]",
		GitUserEmail: "98765+demo-bot[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceFile,
		SecretFile:   "secrets/app.pem",
	}

	// Missing file credentials -> ERR_IDENTITY_MISSING.
	if err := mgr.BindSlotCredentials(ctx, "slot-tok", "acme/demo-app", tokenProf, nil); !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ERR_IDENTITY_MISSING when file creds omitted, got %v", err)
	}

	pat1 := buildDynamicToken("gh"+"p_", 31)
	pat2 := buildDynamicToken("gh"+"p_", 32)
	if err := mgr.BindSlotCredentials(ctx, "slot-tok", "acme/demo-app", tokenProf, &contracts.EphemeralCredentials{
		ForgeSecret:       pat1,
		SigningPrivateKey: string(privSSH),
	}); err != nil {
		t.Fatalf("BindSlotCredentials slot-tok: %v", err)
	}

	// ProvisionSlotSigningKey streams SSH key for root and non-root users, and rejects app mode.
	gotPub, err := mgr.ProvisionSlotSigningKey(ctx, "slot-tok", "ctr-1", "devuser")
	if err != nil {
		t.Fatalf("ProvisionSlotSigningKey: %v", err)
	}
	if gotFields := sshPubPrefix(gotPub); gotFields != normPubSSH {
		t.Fatalf("unexpected provisioned public key: got %q want %q", gotFields, normPubSSH)
	}
	if len(execCalls) != 3 || !strings.Contains(execCalls[0], "/home/devuser/.ssh/container_signing") {
		t.Fatalf("unexpected dockerExec calls: %v", execCalls)
	}

	if err := mgr.BindSlotCredentials(ctx, "slot-app", "acme/demo-app", appProf, &contracts.EphemeralCredentials{ForgeSecret: pkcs1PEM}); err != nil {
		t.Fatalf("BindSlotCredentials slot-app: %v", err)
	}
	if _, err := mgr.ProvisionSlotSigningKey(ctx, "slot-app", "ctr-2", "root"); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ERR_INVALID_ARGUMENT provisioning SSH key in app mode, got %v", err)
	}
	if _, _, err := mgr.MintSlotGitToken(ctx, "slot-app", "acme/demo-app", appProf); err != nil {
		t.Fatalf("MintSlotGitToken slot-app: %v", err)
	}

	// Capture backing buffers on slot-tok, rebind slot-tok (verifying old buffers zeroed), then ClearSlotCredentials & ClearAllSlotCredentials.
	mgr.slotMu.RLock()
	firstForgeBuf := mgr.slotBindings["slot-tok"].forgeSecret
	firstSignBuf := mgr.slotBindings["slot-tok"].signingKey
	mgr.slotMu.RUnlock()

	if err := mgr.BindSlotCredentials(ctx, "slot-tok", "acme/demo-app", tokenProf, &contracts.EphemeralCredentials{
		ForgeSecret:       pat2,
		SigningPrivateKey: string(privSSH),
	}); err != nil {
		t.Fatalf("re-BindSlotCredentials slot-tok: %v", err)
	}
	if !isAllZero(firstForgeBuf) || !isAllZero(firstSignBuf) {
		t.Fatalf("expected previous slot-tok buffers zero-wiped on re-bind")
	}

	mgr.slotMu.RLock()
	tokForgeBuf := mgr.slotBindings["slot-tok"].forgeSecret
	tokSignBuf := mgr.slotBindings["slot-tok"].signingKey
	appForgeBuf := mgr.slotBindings["slot-app"].forgeSecret
	appMintedBuf := mgr.slotBindings["slot-app"].mintedTokens["acme/demo-app"].val
	mgr.slotMu.RUnlock()

	mgr.ClearSlotCredentials("slot-tok")
	if !isAllZero(tokForgeBuf) || !isAllZero(tokSignBuf) {
		t.Fatalf("expected slot-tok forgeSecret and signingKey zero-wiped on ClearSlotCredentials")
	}
	if isAllZero(appForgeBuf) || isAllZero(appMintedBuf) {
		t.Fatalf("expected slot-app buffers untouched when clearing slot-tok")
	}

	mgr.ClearAllSlotCredentials()
	if !isAllZero(appForgeBuf) || !isAllZero(appMintedBuf) {
		t.Fatalf("expected slot-app forgeSecret and mintedTokens zero-wiped on ClearAllSlotCredentials")
	}

	// StateDir holds zero persisted files.
	entries, err := os.ReadDir(stateDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected empty StateDir, got entries=%v err=%v", entries, err)
	}

	// Post-daemon-restart semantics on fresh Manager sharing RuntimeDir.
	patRAM := buildDynamicToken("gh"+"p_", 33)
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "restart-key", patRAM); err != nil {
		t.Fatalf("UnlockRAM restart-key: %v", err)
	}
	restartedMgr := New(Config{
		StateDir:         stateDir,
		RuntimeDir:       runtimeDir,
		HTTPClient:       fake.Client(),
		GitHubAPIBaseURL: "https://api.github.test",
		Now:              clock.Now,
	})

	_, _, err = restartedMgr.MintSlotGitToken(ctx, "slot-file-surviving", "acme/demo-app", tokenProf)
	ee, ok := contracts.AsEngineError(err)
	if !ok || ee.Code != contracts.ErrIdentityMissing || ee.Hint != postRestartFileCredsHint {
		t.Fatalf("expected post-restart ERR_IDENTITY_MISSING with exact hint for file mode, got %v", err)
	}

	mixedRAMProf := &contracts.ProjectProfile{
		Version:       1,
		Auth:          contracts.AuthModeToken,
		GitUserName:   "Mixed Agent",
		GitUserEmail:  "900+slot@users.noreply.github.com",
		SecretSource:  contracts.SecretSourceRAM,
		SecretKey:     "restart-key",
		SigningSource: contracts.SigningSourceFile,
		SigningFile:   "secrets/id_ed25519",
	}
	gotTok, _, err := restartedMgr.MintSlotGitToken(ctx, "slot-ram-surviving", "acme/demo-app", mixedRAMProf)
	if err != nil || gotTok != patRAM {
		t.Fatalf("expected post-restart RAM reload to succeed, got tok=%q err=%v", gotTok, err)
	}
	// MintTokenForProfile for Slow clean (mixed RAM forge + file signing with creds == nil) also succeeds.
	slowTok, _, err := restartedMgr.MintTokenForProfile(ctx, mixedRAMProf, nil, "acme/demo-app")
	if err != nil || slowTok != patRAM {
		t.Fatalf("expected MintTokenForProfile for mixed RAM forge to succeed without signing file creds, got %q err=%v", slowTok, err)
	}
	appOnceTok, _, err := restartedMgr.MintTokenForProfile(ctx, appProf, &contracts.EphemeralCredentials{ForgeSecret: pkcs1PEM}, "acme/demo-app")
	if err != nil || !strings.HasPrefix(appOnceTok, "ghs_") {
		t.Fatalf("expected MintTokenForProfile (app) to mint ghs_ token, got %q err=%v", appOnceTok, err)
	}

	// Concurrent post-restart MintSlotGitToken race regression (token and app modes):
	// Every concurrent caller on an unbound post-restart slot must receive the exact non-zero token.
	for round := 0; round < 24; round++ {
		slotID := fmt.Sprintf("slot-post-restart-tok-%d", round)
		start := make(chan struct{})
		errs := make(chan error, 16)
		var rwg sync.WaitGroup
		for g := 0; g < 16; g++ {
			rwg.Add(1)
			go func() {
				defer rwg.Done()
				<-start
				tok, _, mintErr := restartedMgr.MintSlotGitToken(ctx, slotID, "acme/demo-app", mixedRAMProf)
				if mintErr != nil {
					errs <- fmt.Errorf("unexpected error: %w", mintErr)
					return
				}
				if tok != patRAM || strings.ContainsRune(tok, '\x00') {
					errs <- fmt.Errorf("corrupted/zeroed token %q (want %q)", tok, patRAM)
				}
			}()
		}
		close(start)
		rwg.Wait()
		close(errs)
		for e := range errs {
			t.Fatalf("post-restart concurrent token MintSlotGitToken round %d: %v", round, e)
		}
	}

	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "restart-app-key", pkcs1PEM); err != nil {
		t.Fatalf("UnlockRAM restart-app-key: %v", err)
	}
	appRAMProf := &contracts.ProjectProfile{
		Version:      1,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		GitUserName:  "demo-bot[bot]",
		GitUserEmail: "98765+demo-bot[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceRAM,
		SecretKey:    "restart-app-key",
	}
	for round := 0; round < 12; round++ {
		slotID := fmt.Sprintf("slot-post-restart-app-%d", round)
		start := make(chan struct{})
		errs := make(chan error, 8)
		var rwg sync.WaitGroup
		for g := 0; g < 8; g++ {
			rwg.Add(1)
			go func() {
				defer rwg.Done()
				<-start
				tok, exp, mintErr := restartedMgr.MintSlotGitToken(ctx, slotID, "acme/demo-app", appRAMProf)
				if mintErr != nil {
					errs <- fmt.Errorf("unexpected error: %w", mintErr)
					return
				}
				if !strings.HasPrefix(tok, "ghs_") || strings.ContainsRune(tok, '\x00') || !exp.Equal(t0.Add(1*time.Hour)) {
					errs <- fmt.Errorf("unexpected app token %q exp=%v", tok, exp)
				}
			}()
		}
		close(start)
		rwg.Wait()
		close(errs)
		for e := range errs {
			t.Fatalf("post-restart concurrent app MintSlotGitToken round %d: %v", round, e)
		}
	}

	// Concurrent -race stress across Bind, Mint, and Clear.
	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sID := fmt.Sprintf("slot-race-%d", idx%3)
			_ = restartedMgr.BindSlotCredentials(ctx, sID, "acme/demo-app", appProf, &contracts.EphemeralCredentials{ForgeSecret: pkcs1PEM})
			_, _, _ = restartedMgr.MintSlotGitToken(ctx, sID, "acme/demo-app", appProf)
			if idx%2 == 0 {
				restartedMgr.ClearSlotCredentials(sID)
			}
		}(g)
	}
	wg.Wait()
	restartedMgr.ClearAllSlotCredentials()
	restartedMgr.slotMu.RLock()
	remaining := len(restartedMgr.slotBindings)
	restartedMgr.slotMu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected 0 remaining slotBindings after ClearAllSlotCredentials, got %d", remaining)
	}
}
