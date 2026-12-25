package agentapi

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type mockClient struct {
	calls      []string
	lastMethod string
	lastReq    any
	respByMeth map[string]any
	errByMeth  map[string]error
	callFn     func(method string, req any, resp any) error
}

func (m *mockClient) Call(_ context.Context, method string, req any, resp any) error {
	m.calls = append(m.calls, method)
	m.lastMethod = method
	m.lastReq = req
	if m.callFn != nil {
		return m.callFn(method, req, resp)
	}
	if m.errByMeth != nil {
		if err, ok := m.errByMeth[method]; ok {
			return err
		}
	}
	if m.respByMeth != nil {
		if v, ok := m.respByMeth[method]; ok && resp != nil {
			b, err := json.Marshal(v)
			if err != nil {
				return err
			}
			return json.Unmarshal(b, resp)
		}
	}
	return nil
}

func (m *mockClient) CallStream(_ context.Context, method string, req any, _, _ io.Writer) error {
	m.lastMethod = method
	m.lastReq = req
	return nil
}

func TestCatalogContractAndSchemas(t *testing.T) {
	expected := []string{
		"project_clone", "project_create", "project_sync", "set_remote", "init", "profile_init", "doctor",
		"acquire", "resume", "renew", "status", "park", "release",
		"read", "glob", "grep", "diff", "get",
		"write", "edit", "put", "exec",
		"rescue_inspect", "rescue_annotate",
	}
	if len(expected) != 24 {
		t.Fatalf("expected literal 24 actions, got %d", len(expected))
	}

	actions := Actions()
	if len(actions) != len(expected) {
		t.Fatalf("expected %d actions, got %d", len(expected), len(actions))
	}

	seen := map[string]bool{}
	for i, spec := range actions {
		if spec.Name != expected[i] {
			t.Fatalf("action[%d]: expected %q, got %q", i, expected[i], spec.Name)
		}
		if seen[spec.Name] {
			t.Fatalf("duplicate action %q", spec.Name)
		}
		seen[spec.Name] = true
		if strings.HasPrefix(spec.Name, "slot_") || strings.HasPrefix(spec.Name, "operator_") || spec.Name == "rescue_purge" || spec.Name == "auth_unlock" {
			t.Fatalf("forbidden action name in agent catalog: %q", spec.Name)
		}
		if spec.Access == AccessOperator {
			t.Fatalf("operator action %q must not be in agent catalog", spec.Name)
		}

		schema := spec.InputSchema()
		if schema["additionalProperties"] != false {
			t.Fatalf("action %q schema must set additionalProperties=false", spec.Name)
		}
		props, _ := schema["properties"].(map[string]any)
		if len(props) != len(spec.Params) {
			t.Fatalf("action %q: schema properties=%d != params=%d", spec.Name, len(props), len(spec.Params))
		}
		for _, p := range spec.Params {
			if p.Name == "lease_token" || p.Name == "old_text" || p.Name == "new_text" || p.Name == "socket" || p.Name == "operator" {
				t.Fatalf("action %q exposes forbidden param %q", spec.Name, p.Name)
			}
			if _, ok := props[p.Name]; !ok {
				t.Fatalf("action %q missing param %q in InputSchema", spec.Name, p.Name)
			}
		}
	}

	roActions := ActionsForMode(true)
	for _, a := range roActions {
		if a.Access != AccessRead {
			t.Fatalf("ActionsForMode(true) returned non-Read action %q (%s)", a.Name, a.Access)
		}
	}
	if len(roActions) != 8 {
		t.Fatalf("expected 8 read-only actions, got %d", len(roActions))
	}

	// Verify profile_init uses --auth (never --mode) and enforces exact enum/required schema.
	piSpec, ok := Lookup("profile_init")
	if !ok || piSpec.Access != AccessLifecycle {
		t.Fatalf("expected profile_init with AccessLifecycle, got ok=%v access=%q", ok, piSpec.Access)
	}
	piSchema := piSpec.InputSchema()
	piProps := piSchema["properties"].(map[string]any)
	if _, hasMode := piProps["mode"]; hasMode {
		t.Fatal("profile_init must use 'auth', never 'mode'")
	}
	for _, wantParam := range []string{
		"project", "auth", "app_id", "secret_source", "secret_key", "secret_file",
		"signing_source", "signing_key", "signing_file", "git_user_name", "git_user_email",
	} {
		if _, exists := piProps[wantParam]; !exists {
			t.Fatalf("profile_init schema missing %q", wantParam)
		}
	}
	authProp := piProps["auth"].(map[string]any)
	if !reflect.DeepEqual(authProp["enum"], []string{"app", "token"}) {
		t.Fatalf("profile_init.auth enum = %#v, want [app token]", authProp["enum"])
	}
	if !reflect.DeepEqual(piSchema["required"], []string{"auth", "secret_source"}) {
		t.Fatalf("profile_init required = %#v, want [auth secret_source]", piSchema["required"])
	}

	// Verify project_clone exposes all 11 cold-start profile parameters.
	pcSpec, ok := Lookup("project_clone")
	if !ok {
		t.Fatal("project_clone missing from catalog")
	}
	pcProps := pcSpec.InputSchema()["properties"].(map[string]any)
	for _, wantParam := range []string{
		"repo", "profile_json", "auth", "app_id", "git_user_name", "git_user_email",
		"secret_source", "secret_key", "secret_file", "signing_source", "signing_key", "signing_file",
	} {
		if _, exists := pcProps[wantParam]; !exists {
			t.Fatalf("project_clone schema missing %q", wantParam)
		}
	}
}

func TestExecute_RedactsLeaseToken(t *testing.T) {
	client := &mockClient{
		respByMeth: map[string]any{
			contracts.MethodAcquire: contracts.AcquireResponse{
				SlotID:     "slot-1",
				LeaseToken: "secret-lease-token-should-never-leak",
				Holder:     "alice",
				State:      contracts.SlotStateActive,
			},
			contracts.MethodResume: contracts.ResumeResponse{
				AcquireResponse: contracts.AcquireResponse{
					SlotID:     "slot-1",
					LeaseToken: "secret-resume-token-should-never-leak",
					Holder:     "alice",
					State:      contracts.SlotStateActive,
				},
			},
		},
	}

	out, err := Execute(context.Background(), client, "acquire", json.RawMessage(`{"holder":"alice","session_id":"sess-1","root_session_id":"root-1"}`))
	if err != nil {
		t.Fatalf("acquire failed: %v", err)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "lease_token") || strings.Contains(string(raw), "secret-lease-token") {
		t.Fatalf("acquire leaked lease_token: %s", raw)
	}

	out, err = Execute(context.Background(), client, "resume", json.RawMessage(`{"slot_id":"slot-1","session_id":"sess-2","takeover":true}`))
	if err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	raw, _ = json.Marshal(out)
	if strings.Contains(string(raw), "lease_token") || strings.Contains(string(raw), "secret-resume-token") {
		t.Fatalf("resume leaked lease_token: %s", raw)
	}
}

func TestExecute_RejectsLegacyEditAndForbiddenFields(t *testing.T) {
	client := &mockClient{}
	ctx := context.Background()

	// Reject old_text / new_text
	_, err := Execute(ctx, client, "edit", json.RawMessage(`{"slot_id":"s1","path":"a.go","expected_sha256":"abc","old_text":"x","new_text":"y"}`))
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for old_text/new_text, got %v", err)
	}

	// Accept single target/replacement
	_, err = Execute(ctx, client, "edit", json.RawMessage(`{"slot_id":"s1","session_id":"sess1","path":"a.go","expected_sha256":"abc","target":"x","replacement":"y"}`))
	if err != nil {
		t.Fatalf("single edit failed: %v", err)
	}
	fsReq, ok := client.lastReq.(contracts.SlotFSRequest)
	if !ok || fsReq.SlotID != "s1" || fsReq.EditTarget != "x" || fsReq.Replacement != "y" || fsReq.SessionID != "sess1" {
		t.Fatalf("unexpected SlotFSRequest: %+v", client.lastReq)
	}

	// Accept batch edits
	_, err = Execute(ctx, client, "edit", json.RawMessage(`{"slot_id":"s1","session_id":"sess1","path":"a.go","expected_sha256":"abc","edits":[{"target":"a","replacement":"b"},{"target":"c","replacement":"d"}]}`))
	if err != nil {
		t.Fatalf("batch edit failed: %v", err)
	}
	fsReq = client.lastReq.(contracts.SlotFSRequest)
	if len(fsReq.Edits) != 2 || fsReq.Edits[0].Target != "a" || fsReq.Edits[1].Replacement != "d" {
		t.Fatalf("unexpected batch edits: %+v", fsReq.Edits)
	}

	// Reject lease_token on exec
	_, err = Execute(ctx, client, "exec", json.RawMessage(`{"slot_id":"s1","lease_token":"tok","command":["echo","hi"]}`))
	if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for lease_token on exec, got %v", err)
	}

	// Reject operator=true on exec/write/release
	for _, tc := range []struct {
		action string
		body   string
	}{
		{"exec", `{"slot_id":"s1","command":["ls"],"operator":true}`},
		{"write", `{"slot_id":"s1","path":"a.txt","content":"hi","operator":true}`},
		{"release", `{"slot_id":"s1","operator":true}`},
	} {
		_, err := Execute(ctx, client, tc.action, json.RawMessage(tc.body))
		if !contracts.IsCode(err, contracts.ErrHolderForbidden) {
			t.Fatalf("%s with operator=true: expected ErrHolderForbidden, got %v", tc.action, err)
		}
	}
}

func TestExecuteWithOptions_ReadOnlyAndHolderPrefix(t *testing.T) {
	client := &mockClient{
		respByMeth: map[string]any{
			contracts.MethodStatus: contracts.PoolStatusV1{
				Version:        contracts.OperatorAPIVersion,
				ExecQueueDepth: 5,
				HolderQuotas:   map[string]int{"team-a": 2},
				Slots: []contracts.SlotTelemetryV1{
					{SlotID: "slot-a", Holder: "team-a/w1", State: contracts.SlotStateActive},
					{SlotID: "slot-b", Holder: "team-b/w2", State: contracts.SlotStateActive},
				},
			},
		},
	}

	// ReadOnly blocks mutate
	_, err := ExecuteWithOptions(context.Background(), client, "write", json.RawMessage(`{"slot_id":"slot-a","path":"f","content":"x"}`), ExecOptions{ReadOnly: true})
	if !contracts.IsCode(err, contracts.ErrHolderForbidden) {
		t.Fatalf("expected ErrHolderForbidden in ReadOnly mode, got %v", err)
	}

	// Status strips operator telemetry
	stOut, err := ExecuteWithOptions(context.Background(), client, "status", json.RawMessage(`{}`), ExecOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	raw, _ := json.Marshal(stOut)
	if strings.Contains(string(raw), "holder_quotas") || strings.Contains(string(raw), "exec_queue_depth") {
		t.Fatalf("status leaked operator telemetry: %s", raw)
	}

	// HolderPrefix blocks mutating another holder's slot
	_, err = ExecuteWithOptions(context.Background(), client, "exec", json.RawMessage(`{"slot_id":"slot-b","command":["pwd"]}`), ExecOptions{HolderPrefix: "team-a"})
	if !contracts.IsCode(err, contracts.ErrHolderForbidden) {
		t.Fatalf("expected ErrHolderForbidden for foreign holder slot, got %v", err)
	}

	// HolderPrefix allows own slot
	_, err = ExecuteWithOptions(context.Background(), client, "exec", json.RawMessage(`{"slot_id":"slot-a","command":["pwd"]}`), ExecOptions{HolderPrefix: "team-a"})
	if err != nil {
		t.Fatalf("expected own slot exec to succeed, got %v", err)
	}
}

func TestStableErrorCodes(t *testing.T) {
	codes := StableErrorCodes()
	want := map[contracts.ErrorCode]bool{
		contracts.ErrDevcontainerMissing: true,
		contracts.ErrRAMLocked:           true,
		contracts.ErrIdentityMissing:     true,
		contracts.ErrIdentityMismatch:    true,
		contracts.ErrIdentityDrift:       true,
		contracts.ErrForeignSession:      true,
		contracts.ErrSlotBusy:            true,
		contracts.ErrCASMismatch:         true,
		contracts.ErrHolderForbidden:     true,
		contracts.ErrInvalidArgument:     true,
	}
	for _, c := range codes {
		delete(want, c)
	}
	if len(want) > 0 {
		t.Fatalf("missing required stable error codes: %v", want)
	}
}

func TestExecute_StatusOptionalSlotIDFilter(t *testing.T) {
	t.Run("schema exposes optional slot_id", func(t *testing.T) {
		spec, ok := Lookup("status")
		if !ok {
			t.Fatal("status action not found in catalog")
		}
		schema := spec.InputSchema()
		props, _ := schema["properties"].(map[string]any)
		if _, hasSlotID := props["slot_id"]; !hasSlotID {
			t.Fatalf("status action schema missing optional slot_id property: %v", props)
		}
		if reqFields, _ := schema["required"].([]string); len(reqFields) > 0 {
			for _, f := range reqFields {
				if f == "slot_id" {
					t.Fatal("status slot_id parameter must be optional")
				}
			}
		}
	})

	client := &mockClient{
		respByMeth: map[string]any{
			contracts.MethodStatus: contracts.PoolStatusV1{
				Version: contracts.OperatorAPIVersion,
				Slots: []contracts.SlotTelemetryV1{
					{SlotID: "slot-a", Holder: "team-a/alice", State: contracts.SlotStateActive},
					{SlotID: "slot-b", Holder: "team-b/bob", State: contracts.SlotStateParked},
				},
			},
		},
	}

	t.Run("filters to matching slot_id", func(t *testing.T) {
		out, err := Execute(context.Background(), client, "status", json.RawMessage(`{"slot_id":"slot-b"}`))
		if err != nil {
			t.Fatalf("status with slot_id failed: %v", err)
		}
		st, ok := out.(AgentStatusResponse)
		if !ok {
			t.Fatalf("expected AgentStatusResponse, got %T", out)
		}
		if len(st.Slots) != 1 || st.Slots[0].SlotID != "slot-b" {
			t.Fatalf("expected only slot-b, got %+v", st.Slots)
		}
	})

	t.Run("non-matching slot_id returns empty slots", func(t *testing.T) {
		out, err := Execute(context.Background(), client, "status", json.RawMessage(`{"slot_id":"slot-missing"}`))
		if err != nil {
			t.Fatalf("status with missing slot_id failed: %v", err)
		}
		st, ok := out.(AgentStatusResponse)
		if !ok {
			t.Fatalf("expected AgentStatusResponse, got %T", out)
		}
		if len(st.Slots) != 0 {
			t.Fatalf("expected 0 slots for non-matching slot_id, got %+v", st.Slots)
		}
	})

	t.Run("omitted slot_id returns all slots", func(t *testing.T) {
		out, err := Execute(context.Background(), client, "status", json.RawMessage(`{}`))
		if err != nil {
			t.Fatalf("status without slot_id failed: %v", err)
		}
		st, ok := out.(AgentStatusResponse)
		if !ok {
			t.Fatalf("expected AgentStatusResponse, got %T", out)
		}
		if len(st.Slots) != 2 {
			t.Fatalf("expected 2 slots when slot_id omitted, got %+v", st.Slots)
		}
	})
}

func TestProfileInit_ExecuteAppTokenAndGitignoreIdempotency(t *testing.T) {
	wsDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	originTok := "ghp_" + strings.Repeat("x", 36)
	gitCfg := "[remote \"origin\"]\n\turl = https://x-access-token:" + originTok + "@github.com/acme/demo-app.git\n"
	if err := os.WriteFile(filepath.Join(wsDir, ".git", "config"), []byte(gitCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	secretsDir := filepath.Join(wsDir, ".devcontainer", "agent-devcontainer", "secrets")
	if err := os.MkdirAll(secretsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pemMaterial := "FAKE-RSA-KEY-MATERIAL\r\nLINE-2\r\n"
	if err := os.WriteFile(filepath.Join(secretsDir, "app.pem"), []byte(pemMaterial), 0o600); err != nil {
		t.Fatal(err)
	}
	signMaterial := "FAKE-OPENSSH-SIGNING-KEY\n"
	if err := os.WriteFile(filepath.Join(secretsDir, "id_ed25519"), []byte(signMaterial), 0o600); err != nil {
		t.Fatal(err)
	}

	var captured contracts.ProfileInitRequest
	client := &mockClient{
		callFn: func(method string, req any, resp any) error {
			if method != contracts.MethodProfileInit {
				t.Fatalf("unexpected method %q", method)
			}
			captured = req.(contracts.ProfileInitRequest)
			out := resp.(*contracts.ProfileInitResponse)
			if captured.Auth == contracts.AuthModeApp {
				out.Profile = contracts.ProjectProfile{
					Version:      1,
					Auth:         contracts.AuthModeApp,
					AppID:        captured.AppID,
					GitUserName:  "demo-agent[bot]",
					GitUserEmail: "777+demo-agent[bot]@users.noreply.github.com",
					SecretSource: captured.SecretSource,
					SecretFile:   captured.SecretFile,
				}
				out.VerifiedLogin = "demo-agent[bot]"
				out.VerifiedDatabaseID = 777
			} else {
				out.Profile = contracts.ProjectProfile{
					Version:       1,
					Auth:          contracts.AuthModeToken,
					GitUserName:   "Demo Bot",
					GitUserEmail:  "888+demo-bot@users.noreply.github.com",
					SecretSource:  captured.SecretSource,
					SecretKey:     captured.SecretKey,
					SigningSource: captured.SigningSource,
					SigningFile:   captured.SigningFile,
				}
				out.VerifiedLogin = "demo-bot"
				out.VerifiedDatabaseID = 888
			}
			return nil
		},
	}

	// 1. App mode with file secret populates TargetRepos from origin, reads 0600 file, writes profile.json & .gitignore.
	resAny, err := ExecuteWithOptions(context.Background(), client, "profile_init",
		json.RawMessage(`{"auth":"app","app_id":"123456","secret_source":"file","secret_file":"secrets/app.pem"}`),
		ExecOptions{WorkspaceRoot: wsDir},
	)
	if err != nil {
		t.Fatalf("profile_init app failed: %v", err)
	}
	res := resAny.(contracts.ProfileInitResponse)
	if !reflect.DeepEqual(captured.TargetRepos, []string{"acme/demo-app"}) {
		t.Fatalf("TargetRepos = %v, want [acme/demo-app]", captured.TargetRepos)
	}
	if captured.Credentials == nil || captured.Credentials.ForgeSecret != "FAKE-RSA-KEY-MATERIAL\nLINE-2" {
		t.Fatalf("unexpected ForgeSecret credentials: %+v", captured.Credentials)
	}
	if !res.GitignoreUpdated || res.VerifiedLogin != "demo-agent[bot]" || res.VerifiedDatabaseID != 777 {
		t.Fatalf("unexpected ProfileInitResponse: %+v", res)
	}
	rawProf, err := os.ReadFile(filepath.Join(wsDir, ".devcontainer", "agent-devcontainer", "profile.json"))
	if err != nil {
		t.Fatalf("read written profile.json: %v", err)
	}
	parsedProf, err := contracts.ParseProjectProfileJSON(rawProf)
	if err != nil || parsedProf.AppID != "123456" || parsedProf.GitUserName != "demo-agent[bot]" {
		t.Fatalf("invalid written profile.json: prof=%+v err=%v", parsedProf, err)
	}
	rawGI, err := os.ReadFile(filepath.Join(wsDir, ".devcontainer", "agent-devcontainer", ".gitignore"))
	if err != nil {
		t.Fatalf("read written .gitignore: %v", err)
	}
	for _, pat := range []string{
		"profile.json", "secrets/", ".env", "*.env", ".env.*",
		"*.pem", "*.key", "*.token", "*.pat", "*.secret",
		"id_rsa*", "id_ed25519*", "id_ecdsa*", "container_signing*",
	} {
		if !strings.Contains(string(rawGI), pat) {
			t.Fatalf(".gitignore missing required pattern %q:\n%s", pat, string(rawGI))
		}
	}

	// 2. Second run in token mode preserves existing .gitignore without duplicate lines (GitignoreUpdated=false).
	resAny2, err := ExecuteWithOptions(context.Background(), client, "profile_init",
		json.RawMessage(`{"auth":"token","secret_source":"ram","secret_key":"demo-pat","signing_source":"file","signing_file":"secrets/id_ed25519"}`),
		ExecOptions{WorkspaceRoot: wsDir},
	)
	if err != nil {
		t.Fatalf("profile_init token failed: %v", err)
	}
	res2 := resAny2.(contracts.ProfileInitResponse)
	if res2.GitignoreUpdated {
		t.Fatalf("expected GitignoreUpdated=false on second run, got true")
	}
	if captured.Credentials == nil || captured.Credentials.SigningPrivateKey != "FAKE-OPENSSH-SIGNING-KEY" {
		t.Fatalf("unexpected SigningPrivateKey credentials: %+v", captured.Credentials)
	}

	// 3. Failure atomicity: daemon error leaves existing profile.json untouched.
	failClient := &mockClient{
		errByMeth: map[string]error{
			contracts.MethodProfileInit: contracts.NewError(contracts.ErrIdentityMismatch, "app not installed"),
		},
	}
	_, err = ExecuteWithOptions(context.Background(), failClient, "profile_init",
		json.RawMessage(`{"auth":"app","app_id":"999","secret_source":"ram","secret_key":"bad-app"}`),
		ExecOptions{WorkspaceRoot: wsDir},
	)
	if !contracts.IsCode(err, contracts.ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch, got %v", err)
	}
	afterFailRaw, _ := os.ReadFile(filepath.Join(wsDir, ".devcontainer", "agent-devcontainer", "profile.json"))
	afterFailProf, err := contracts.ParseProjectProfileJSON(afterFailRaw)
	if err != nil || afterFailProf.Auth != contracts.AuthModeToken {
		t.Fatalf("profile.json corrupted on failed profile_init: %+v err=%v", afterFailProf, err)
	}
}

func TestLoadClientProfile_PermissionsSymlinksAndBOMMatrix(t *testing.T) {
	ctx := context.Background()

	newRepoWithProfile := func(t *testing.T, rawProfile string) (string, string) {
		t.Helper()
		repoDir := t.TempDir()
		agentDir := filepath.Join(repoDir, ".devcontainer", "agent-devcontainer")
		if err := os.MkdirAll(filepath.Join(agentDir, "secrets"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, ".devcontainer", "devcontainer.json"), []byte(`{"image":"ubuntu:24.04"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if rawProfile != "" {
			if err := os.WriteFile(filepath.Join(agentDir, "profile.json"), []byte(rawProfile), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return repoDir, agentDir
	}

	validFileProfile := "\xef\xbb\xbf" + strings.ReplaceAll(`{
  "version": 1,
  "auth": "token",
  "git_user_name": "Demo Bot",
  "git_user_email": "1+demo@users.noreply.github.com",
  "secret_source": "file",
  "secret_file": "secrets/pat.token",
  "signing_source": "file",
  "signing_file": "secrets/id_ed25519"
}`, "\n", "\r\n")

	// 1. UTF-8 BOM + CRLF profile.json + 0600 (L) and 0400 (L-1) secret files succeed.
	for _, perm := range []os.FileMode{0o400, 0o600} {
		repoDir, agentDir := newRepoWithProfile(t, validFileProfile)
		tokVal := "tok-" + strings.Repeat("z", 20)
		if err := os.WriteFile(filepath.Join(agentDir, "secrets", "pat.token"), []byte("\xef\xbb\xbf"+tokVal+"\r\n"), perm); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "secrets", "id_ed25519"), []byte("SSH-PRIV-LINE1\r\nSSH-PRIV-LINE2\r\n"), perm); err != nil {
			t.Fatal(err)
		}
		client := &mockClient{}
		body, _ := json.Marshal(map[string]any{"project": repoDir, "holder": "alice"})
		if _, err := ExecuteWithOptions(ctx, client, "acquire", body, ExecOptions{WorkspaceRoot: repoDir}); err != nil {
			t.Fatalf("perm %04o expected acquire success, got %v", perm, err)
		}
		acqReq := client.lastReq.(contracts.AcquireRequest)
		if acqReq.Profile == nil || acqReq.Profile.Auth != contracts.AuthModeToken {
			t.Fatalf("perm %04o missing AcquireRequest.Profile: %+v", perm, acqReq.Profile)
		}
		if acqReq.Credentials == nil || acqReq.Credentials.ForgeSecret != tokVal || acqReq.Credentials.SigningPrivateKey != "SSH-PRIV-LINE1\nSSH-PRIV-LINE2" {
			t.Fatalf("perm %04o unexpected AcquireRequest.Credentials: %+v", perm, acqReq.Credentials)
		}
		for k := range acqReq.DevcontainerFiles {
			if strings.Contains(k, "profile.json") || strings.Contains(k, "secrets") || strings.HasSuffix(k, ".token") {
				t.Fatalf("secret file %q leaked into DevcontainerFiles", k)
			}
		}
	}

	// 2. Missing secret_file fails fast on client with ERR_IDENTITY_MISSING (0 IPC calls).
	repoMissing, _ := newRepoWithProfile(t, validFileProfile)
	clientMissing := &mockClient{}
	bodyMissing, _ := json.Marshal(map[string]any{"project": repoMissing, "holder": "alice"})
	_, err := ExecuteWithOptions(ctx, clientMissing, "acquire", bodyMissing, ExecOptions{WorkspaceRoot: repoMissing})
	if !contracts.IsCode(err, contracts.ErrIdentityMissing) || len(clientMissing.calls) != 0 {
		t.Fatalf("expected ErrIdentityMissing with 0 IPC calls, got err=%v calls=%v", err, clientMissing.calls)
	}

	// 3. POSIX 0601 (L+1), 0640, and 0644 permissions + Lstat symlink attacks.
	if runtime.GOOS != "windows" {
		for _, badPerm := range []os.FileMode{0o601, 0o640, 0o644} {
			repoDir, agentDir := newRepoWithProfile(t, validFileProfile)
			if err := os.WriteFile(filepath.Join(agentDir, "secrets", "pat.token"), []byte("secret"), 0o600); err != nil {
				t.Fatal(err)
			}
			_ = os.Chmod(filepath.Join(agentDir, "secrets", "pat.token"), badPerm)
			if err := os.WriteFile(filepath.Join(agentDir, "secrets", "id_ed25519"), []byte("sign"), 0o600); err != nil {
				t.Fatal(err)
			}
			c := &mockClient{}
			body, _ := json.Marshal(map[string]any{"project": repoDir, "holder": "alice"})
			_, pErr := ExecuteWithOptions(ctx, c, "acquire", body, ExecOptions{WorkspaceRoot: repoDir})
			ee, ok := contracts.AsEngineError(pErr)
			if !ok || ee.Code != contracts.ErrInvalidArgument || !strings.Contains(ee.Hint, "chmod 600") || len(c.calls) != 0 {
				t.Fatalf("perm %04o expected ErrInvalidArgument with chmod 600 hint and 0 IPC calls, got err=%v calls=%v", badPerm, pErr, c.calls)
			}
		}

		outsideDir := t.TempDir()
		outsideSecret := filepath.Join(outsideDir, "outside.pem")
		if err := os.WriteFile(outsideSecret, []byte("OUTSIDE"), 0o600); err != nil {
			t.Fatal(err)
		}

		appFileProfile := `{"version":1,"auth":"app","app_id":"123","git_user_name":"b[bot]","git_user_email":"1+b[bot]@users.noreply.github.com","secret_source":"file","secret_file":"secrets/app.pem"}`

		// 3a. Symlink secret file pointing to valid 0600 target -> ERR_INVALID_ARGUMENT.
		repoSymFile, agentSymFile := newRepoWithProfile(t, appFileProfile)
		if err := os.Symlink(outsideSecret, filepath.Join(agentSymFile, "secrets", "app.pem")); err != nil {
			t.Fatal(err)
		}
		c := &mockClient{}
		body, _ := json.Marshal(map[string]any{"project": repoSymFile, "holder": "alice"})
		if _, sErr := ExecuteWithOptions(ctx, c, "acquire", body, ExecOptions{WorkspaceRoot: repoSymFile}); !contracts.IsCode(sErr, contracts.ErrInvalidArgument) || len(c.calls) != 0 {
			t.Fatalf("symlink secret file: expected ErrInvalidArgument with 0 IPC calls, got err=%v calls=%v", sErr, c.calls)
		}

		// 3b. Dangling/broken symlink secret file -> MUST return ERR_INVALID_ARGUMENT (proving Lstat, not Stat!).
		repoDangling, agentDangling := newRepoWithProfile(t, appFileProfile)
		if err := os.Symlink(filepath.Join(outsideDir, "nonexistent.pem"), filepath.Join(agentDangling, "secrets", "app.pem")); err != nil {
			t.Fatal(err)
		}
		c = &mockClient{}
		body, _ = json.Marshal(map[string]any{"project": repoDangling, "holder": "alice"})
		if _, sErr := ExecuteWithOptions(ctx, c, "acquire", body, ExecOptions{WorkspaceRoot: repoDangling}); !contracts.IsCode(sErr, contracts.ErrInvalidArgument) || len(c.calls) != 0 {
			t.Fatalf("dangling symlink secret file: expected ErrInvalidArgument (Lstat), got err=%v calls=%v", sErr, c.calls)
		}

		// 3c. Symlink intermediate secrets/ directory -> ERR_INVALID_ARGUMENT via config_source=remote.
		repoSymDir, agentSymDir := newRepoWithProfile(t, appFileProfile)
		_ = os.RemoveAll(filepath.Join(agentSymDir, "secrets"))
		if err := os.Symlink(outsideDir, filepath.Join(agentSymDir, "secrets")); err != nil {
			t.Fatal(err)
		}
		c = &mockClient{}
		body, _ = json.Marshal(map[string]any{"project": repoSymDir, "holder": "alice", "config_source": "remote"})
		if _, sErr := ExecuteWithOptions(ctx, c, "acquire", body, ExecOptions{WorkspaceRoot: repoSymDir}); !contracts.IsCode(sErr, contracts.ErrInvalidArgument) || len(c.calls) != 0 {
			t.Fatalf("symlink secrets dir: expected ErrInvalidArgument, got err=%v calls=%v", sErr, c.calls)
		}

		// 3d. Symlink profile.json -> ERR_INVALID_ARGUMENT via config_source=remote.
		repoSymProf, agentSymProf := newRepoWithProfile(t, "")
		outsideProf := filepath.Join(outsideDir, "profile.json")
		if err := os.WriteFile(outsideProf, []byte(`{"version":1,"auth":"app","app_id":"123","git_user_name":"b[bot]","git_user_email":"1+b[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideProf, filepath.Join(agentSymProf, "profile.json")); err != nil {
			t.Fatal(err)
		}
		c = &mockClient{}
		body, _ = json.Marshal(map[string]any{"project": repoSymProf, "holder": "alice", "config_source": "remote"})
		if _, sErr := ExecuteWithOptions(ctx, c, "acquire", body, ExecOptions{WorkspaceRoot: repoSymProf}); !contracts.IsCode(sErr, contracts.ErrInvalidArgument) || len(c.calls) != 0 {
			t.Fatalf("symlink profile.json: expected ErrInvalidArgument, got err=%v calls=%v", sErr, c.calls)
		}
	}

	// 4. doctor attaches ProfileLoadError instead of aborting IPC; status, init, and @main read forward Profile.
	repoBadJSON, _ := newRepoWithProfile(t, `{"version":1,"unknown_field":true}`)
	docClient := &mockClient{}
	docBody, _ := json.Marshal(map[string]any{"project": repoBadJSON, "live": true})
	if _, err := ExecuteWithOptions(ctx, docClient, "doctor", docBody, ExecOptions{WorkspaceRoot: repoBadJSON}); err != nil {
		t.Fatalf("doctor with malformed profile.json should forward ProfileLoadError, got err=%v", err)
	}
	docReq := docClient.lastReq.(contracts.DoctorRequest)
	if docReq.ProfileLoadError == nil || docReq.ProfileLoadError.Code != contracts.ErrInvalidArgument || !docReq.Live {
		t.Fatalf("expected DoctorRequest.ProfileLoadError with ErrInvalidArgument, got %+v", docReq)
	}

	ramProfile := `{"version":1,"auth":"app","app_id":"321","git_user_name":"demo[bot]","git_user_email":"9+demo[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"demo-app"}`
	repoRAM, _ := newRepoWithProfile(t, ramProfile)
	propClient := &mockClient{}

	stBody, _ := json.Marshal(map[string]any{"project": repoRAM})
	if _, err := ExecuteWithOptions(ctx, propClient, "status", stBody, ExecOptions{WorkspaceRoot: repoRAM}); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if stReq := propClient.lastReq.(contracts.StatusRequest); stReq.Profile == nil || stReq.Profile.AppID != "321" {
		t.Fatalf("status did not forward Profile: %+v", stReq)
	}

	initBody, _ := json.Marshal(map[string]any{"project": repoRAM})
	if _, err := ExecuteWithOptions(ctx, propClient, "init", initBody, ExecOptions{WorkspaceRoot: repoRAM}); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if initReq := propClient.lastReq.(contracts.InitRequest); initReq.Profile == nil || initReq.Profile.AppID != "321" {
		t.Fatalf("init did not forward Profile: %+v", initReq)
	}

	readMainBody, _ := json.Marshal(map[string]any{"slot_id": "@main", "project": repoRAM, "path": "README.md"})
	if _, err := ExecuteWithOptions(ctx, propClient, "read", readMainBody, ExecOptions{WorkspaceRoot: repoRAM}); err != nil {
		t.Fatalf("@main read failed: %v", err)
	}
	if fsReq := propClient.lastReq.(contracts.SlotFSRequest); fsReq.Profile == nil || fsReq.Profile.AppID != "321" {
		t.Fatalf("@main read did not forward Profile: %+v", fsReq)
	}

	readSlotBody, _ := json.Marshal(map[string]any{"slot_id": "slot-1", "project": repoRAM, "path": "README.md"})
	if _, err := ExecuteWithOptions(ctx, propClient, "read", readSlotBody, ExecOptions{WorkspaceRoot: repoRAM}); err != nil {
		t.Fatalf("slot-1 read failed: %v", err)
	}
	if fsReq := propClient.lastReq.(contracts.SlotFSRequest); fsReq.Profile != nil || fsReq.Credentials != nil {
		t.Fatalf("non-@main slotfs read must NOT forward Profile/Credentials: %+v", fsReq)
	}
}

func TestResume_WorkspaceRootResolutionWithoutFallback(t *testing.T) {
	ctx := context.Background()
	wsRoot := t.TempDir()

	// Repo 1 at <wsRoot>/acme/demo-app with file secret.
	repo1 := filepath.Join(wsRoot, "acme", "demo-app")
	agent1 := filepath.Join(repo1, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(filepath.Join(agent1, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	prof1 := `{"version":1,"auth":"app","app_id":"555","git_user_name":"acme[bot]","git_user_email":"5+acme[bot]@users.noreply.github.com","secret_source":"file","secret_file":"secrets/app.pem"}`
	if err := os.WriteFile(filepath.Join(agent1, "profile.json"), []byte(prof1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agent1, "secrets", "app.pem"), []byte("ACME-PEM-KEY"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Repo 2 at <wsRoot>/sticky-svc matched via sticky label stripping (sticky-svc_deadbeef -> sticky-svc).
	repo2 := filepath.Join(wsRoot, "sticky-svc")
	agent2 := filepath.Join(repo2, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(agent2, 0o755); err != nil {
		t.Fatal(err)
	}
	prof2 := `{"version":1,"auth":"app","app_id":"666","git_user_name":"sticky[bot]","git_user_email":"6+sticky[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"sticky-key"}`
	if err := os.WriteFile(filepath.Join(agent2, "profile.json"), []byte(prof2), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &mockClient{
		respByMeth: map[string]any{
			contracts.MethodStatus: contracts.PoolStatusV1{
				Version: contracts.OperatorAPIVersion,
				Slots: []contracts.SlotTelemetryV1{
					{
						SlotID:       "slot-repo1",
						ProjectKey:   "9dd4c1c3",
						ProjectLabel: "demo-app_9dd4c1c3",
						RepoRoot:     "/projects/acme/demo-app",
						State:        contracts.SlotStateParked,
						Repos:        []contracts.RepoStatus{{Name: "demo-app", RemoteURL: "https://github.com/acme/demo-app.git"}},
					},
					{
						SlotID:       "slot-sticky",
						ProjectKey:   "deadbeef",
						ProjectLabel: "sticky-svc_deadbeef",
						RepoRoot:     "/projects/sticky-svc",
						State:        contracts.SlotStateParked,
					},
					{
						SlotID:       "slot-unconfigured",
						ProjectKey:   "cafebabe",
						ProjectLabel: "missing-local_cafebabe",
						RepoRoot:     "/projects/acme/missing-local",
						State:        contracts.SlotStateParked,
						Repos:        []contracts.RepoStatus{{Name: "missing-local", RemoteURL: "git@github.com:acme/missing-local.git"}},
					},
					{
						SlotID:       "slot-inline",
						ProjectKey:   "12345678",
						ProjectLabel: "inline-12345678",
						State:        contracts.SlotStateParked,
					},
				},
				Projects: []contracts.ProjectTelemetryV1{
					{
						ProjectKey:   "cafebabe",
						ProjectLabel: "missing-local_cafebabe",
						AuthMode:     contracts.AuthModeApp,
						SecretSource: contracts.SecretSourceRAM,
						SecretKey:    "stale-daemon-key",
					},
				},
			},
		},
	}

	// 1. resume --slot without --project resolves <wsRoot>/acme/demo-app via MethodStatus.
	if _, err := ExecuteWithOptions(ctx, client, "resume", json.RawMessage(`{"slot_id":"slot-repo1","session_id":"s1"}`), ExecOptions{WorkspaceRoot: wsRoot}); err != nil {
		t.Fatalf("resume slot-repo1 failed: %v", err)
	}
	rReq := client.lastReq.(contracts.ResumeRequest)
	if rReq.Profile == nil || rReq.Profile.AppID != "555" || rReq.Credentials == nil || rReq.Credentials.ForgeSecret != "ACME-PEM-KEY" {
		t.Fatalf("expected resolved profile+creds on slot-repo1 resume, got %+v", rReq)
	}

	// 2. resume resolves <wsRoot>/sticky-svc when ProjectLabel carries _<projectKey> suffix.
	if _, err := ExecuteWithOptions(ctx, client, "resume", json.RawMessage(`{"slot_id":"slot-sticky","session_id":"s1"}`), ExecOptions{WorkspaceRoot: wsRoot}); err != nil {
		t.Fatalf("resume slot-sticky failed: %v", err)
	}
	rReq = client.lastReq.(contracts.ResumeRequest)
	if rReq.Profile == nil || rReq.Profile.AppID != "666" {
		t.Fatalf("expected sticky-svc profile on slot-sticky resume, got %+v", rReq)
	}

	// 3. Missing local profile.json leaves ResumeRequest.Profile == nil (NEVER falls back to daemon/LeaseRecord profile).
	if _, err := ExecuteWithOptions(ctx, client, "resume", json.RawMessage(`{"slot_id":"slot-unconfigured","session_id":"s1"}`), ExecOptions{WorkspaceRoot: wsRoot}); err != nil {
		t.Fatalf("resume slot-unconfigured client dispatch failed: %v", err)
	}
	rReq = client.lastReq.(contracts.ResumeRequest)
	if rReq.Profile != nil || rReq.Credentials != nil {
		t.Fatalf("resume must NOT synthesize or fall back to stale profile when local profile.json is missing, got %+v", rReq)
	}

	// 4. Repo-less inline_json slot is exempted even when WorkspaceRoot itself contains a malformed profile.json.
	badWS := t.TempDir()
	if err := os.MkdirAll(filepath.Join(badWS, ".devcontainer", "agent-devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badWS, ".devcontainer", "agent-devcontainer", "profile.json"), []byte(`{bad-json`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExecuteWithOptions(ctx, client, "resume", json.RawMessage(`{"slot_id":"slot-inline","session_id":"s1"}`), ExecOptions{WorkspaceRoot: badWS}); err != nil {
		t.Fatalf("repo-less inline_json slot resume must skip WorkspaceRoot profile.json, got %v", err)
	}
	rReq = client.lastReq.(contracts.ResumeRequest)
	if rReq.Profile != nil || rReq.Credentials != nil {
		t.Fatalf("repo-less inline_json slot must send nil Profile/Credentials, got %+v", rReq)
	}

	// 5. WorkspaceRoot itself matched via .git/config origin remote regardless of folder name.
	customCheckout := filepath.Join(t.TempDir(), "arbitrary-folder-name")
	if err := os.MkdirAll(filepath.Join(customCheckout, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customCheckout, ".git", "config"), []byte("[remote \"origin\"]\n\turl = git@github.com:acme/demo-app.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(customCheckout, ".devcontainer", "agent-devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	profOrigin := `{"version":1,"auth":"app","app_id":"777","git_user_name":"origin[bot]","git_user_email":"7+origin[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"origin-key"}`
	if err := os.WriteFile(filepath.Join(customCheckout, ".devcontainer", "agent-devcontainer", "profile.json"), []byte(profOrigin), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExecuteWithOptions(ctx, client, "resume", json.RawMessage(`{"slot_id":"slot-repo1","session_id":"s1"}`), ExecOptions{WorkspaceRoot: customCheckout}); err != nil {
		t.Fatalf("resume origin-matched WorkspaceRoot failed: %v", err)
	}
	rReq = client.lastReq.(contracts.ResumeRequest)
	if rReq.Profile == nil || rReq.Profile.AppID != "777" {
		t.Fatalf("expected origin-matched WorkspaceRoot profile (app_id=777), got %+v", rReq.Profile)
	}
}

func TestProjectClone_ColdStartPrecedence(t *testing.T) {
	ctx := context.Background()
	wsRoot := t.TempDir()

	// Tier 3 fixture: local <wsRoot>/acme/demo-app/.devcontainer/agent-devcontainer/profile.json (app_id=111).
	localAgentDir := filepath.Join(wsRoot, "acme", "demo-app", ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(localAgentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localAgentDir, "profile.json"), []byte(`{"version":1,"auth":"app","app_id":"111","git_user_name":"local[bot]","git_user_email":"1+local[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"local-k"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Tier 2 fixture: external --profile-json path with relative 0600 file secret (app_id=222).
	extDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(extDir, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	extProfilePath := filepath.Join(extDir, "custom-profile.json")
	if err := os.WriteFile(extProfilePath, []byte(`{"version":1,"auth":"app","app_id":"222","git_user_name":"ext[bot]","git_user_email":"2+ext[bot]@users.noreply.github.com","secret_source":"file","secret_file":"secrets/ext.pem"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extDir, "secrets", "ext.pem"), []byte("EXT-PEM"), 0o600); err != nil {
		t.Fatal(err)
	}

	client := &mockClient{}

	// 1. No cold-start params -> uses local workspace profile.json (app_id=111).
	if _, err := ExecuteWithOptions(ctx, client, "project_clone", json.RawMessage(`{"repo":"acme/demo-app"}`), ExecOptions{WorkspaceRoot: wsRoot}); err != nil {
		t.Fatalf("project_clone local tier failed: %v", err)
	}
	if cReq := client.lastReq.(contracts.ProjectCloneRequest); cReq.Profile == nil || cReq.Profile.AppID != "111" {
		t.Fatalf("expected local profile app_id=111, got %+v", cReq)
	}

	// 2. profile_json -> overrides local workspace profile.json (app_id=222 + EXT-PEM).
	body2, _ := json.Marshal(map[string]any{"repo": "acme/demo-app", "profile_json": extProfilePath})
	if _, err := ExecuteWithOptions(ctx, client, "project_clone", body2, ExecOptions{WorkspaceRoot: wsRoot}); err != nil {
		t.Fatalf("project_clone profile_json tier failed: %v", err)
	}
	if cReq := client.lastReq.(contracts.ProjectCloneRequest); cReq.Profile == nil || cReq.Profile.AppID != "222" || cReq.Credentials == nil || cReq.Credentials.ForgeSecret != "EXT-PEM" {
		t.Fatalf("expected profile_json app_id=222 with EXT-PEM, got %+v", cReq)
	}

	// 3. Explicit flags/JSON -> override both profile_json and local workspace profile.json (app_id=333).
	body3, _ := json.Marshal(map[string]any{
		"repo":           "acme/demo-app",
		"profile_json":   extProfilePath,
		"auth":           "app",
		"app_id":         "333",
		"git_user_name":  "explicit[bot]",
		"git_user_email": "3+explicit[bot]@users.noreply.github.com",
		"secret_source":  "ram",
		"secret_key":     "explicit-key",
	})
	if _, err := ExecuteWithOptions(ctx, client, "project_clone", body3, ExecOptions{WorkspaceRoot: wsRoot}); err != nil {
		t.Fatalf("project_clone explicit tier failed: %v", err)
	}
	if cReq := client.lastReq.(contracts.ProjectCloneRequest); cReq.Profile == nil || cReq.Profile.AppID != "333" || cReq.Profile.SecretKey != "explicit-key" || cReq.Credentials != nil {
		t.Fatalf("expected explicit profile app_id=333 without file creds, got %+v", cReq)
	}

	// 4. Cold workspace with file secret directly under WorkspaceRoot/secrets/ without .devcontainer/ yet.
	coldWS := t.TempDir()
	if err := os.MkdirAll(filepath.Join(coldWS, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coldWS, "secrets", "cold.pem"), []byte("COLD-PEM"), 0o600); err != nil {
		t.Fatal(err)
	}
	body4, _ := json.Marshal(map[string]any{
		"repo":           "acme/brand-new",
		"auth":           "app",
		"app_id":         "444",
		"git_user_name":  "cold[bot]",
		"git_user_email": "4+cold[bot]@users.noreply.github.com",
		"secret_source":  "file",
		"secret_file":    "secrets/cold.pem",
	})
	if _, err := ExecuteWithOptions(ctx, client, "project_clone", body4, ExecOptions{WorkspaceRoot: coldWS}); err != nil {
		t.Fatalf("cold project_clone with file secret failed: %v", err)
	}
	if cReq := client.lastReq.(contracts.ProjectCloneRequest); cReq.Profile == nil || cReq.Profile.AppID != "444" || cReq.Credentials == nil || cReq.Credentials.ForgeSecret != "COLD-PEM" {
		t.Fatalf("expected cold profile app_id=444 with COLD-PEM, got %+v", cReq)
	}
}

func TestPrepareAcquireRequest_StripsProfileAndSecrets(t *testing.T) {
	repoDir := t.TempDir()
	dcDir := filepath.Join(repoDir, ".devcontainer")
	agentDir := filepath.Join(dcDir, "agent-devcontainer")
	if err := os.MkdirAll(filepath.Join(agentDir, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dcDir, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dcDir, "devcontainer.json"), []byte(`{"image":"golang:1.25-bookworm"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "README.md"), []byte("# Guide\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mustStrip := []string{
		"profile.json",
		"agent-devcontainer/profile.json",
		"agent-devcontainer/secrets/github-app.pem",
		"agent-devcontainer/secrets/notes.txt",
		"secrets/plain.txt",
		"api.token",
		"forge.pat",
		"db.secret",
		"id_ed25519",
		"id_rsa.pub",
		"container_signing",
	}
	for _, rel := range mustStrip {
		if err := os.WriteFile(filepath.Join(dcDir, filepath.FromSlash(rel)), []byte("TOP-SECRET"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	req, err := PrepareAcquireRequest(contracts.AcquireRequest{Project: repoDir, Holder: "h1"}, repoDir)
	if err != nil {
		t.Fatalf("PrepareAcquireRequest failed: %v", err)
	}
	if _, ok := req.DevcontainerFiles["devcontainer.json"]; !ok {
		t.Fatalf("expected devcontainer.json retained, got %+v", req.DevcontainerFiles)
	}
	if _, ok := req.DevcontainerFiles["agent-devcontainer/README.md"]; !ok {
		t.Fatalf("expected agent-devcontainer/README.md retained, got %+v", req.DevcontainerFiles)
	}
	for _, rel := range mustStrip {
		if _, leaked := req.DevcontainerFiles[rel]; leaked {
			t.Fatalf("secret path %q leaked into DevcontainerFiles", rel)
		}
	}
}
