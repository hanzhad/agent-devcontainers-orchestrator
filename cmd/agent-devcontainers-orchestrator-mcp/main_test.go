package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/agentapi"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
)

type stubEngineClient struct {
	mu              sync.Mutex
	calls           []string
	lastAcquire     *contracts.AcquireRequest
	lastResume      *contracts.ResumeRequest
	lastRelease     *contracts.ReleaseRequest
	lastExec        *contracts.ExecRequest
	lastClone       *contracts.ProjectCloneRequest
	lastProfileInit *contracts.ProfileInitRequest
	lastDoctor      *contracts.DoctorRequest
	lastStatus      *contracts.StatusRequest
	lastFS          *contracts.SlotFSRequest
	slots           []contracts.SlotTelemetryV1
	projects        []contracts.ProjectTelemetryV1
	blockAcquire    chan struct{}
	acquireCtxCh    chan context.Context
	nextErr         error
}

func (s *stubEngineClient) Call(ctx context.Context, method string, req any, resp any) error {
	s.mu.Lock()
	s.calls = append(s.calls, method)
	err := s.nextErr
	s.nextErr = nil
	s.mu.Unlock()
	if err != nil {
		return err
	}

	switch method {
	case contracts.MethodStatus, contracts.MethodOperatorPool:
		if r, ok := req.(contracts.StatusRequest); ok {
			s.mu.Lock()
			s.lastStatus = &r
			s.mu.Unlock()
		}
		out := resp.(*contracts.PoolStatusV1)
		out.Version = contracts.OperatorAPIVersion
		out.RAM.PoolLimitBytes = 8 << 30
		out.Slots = append([]contracts.SlotTelemetryV1(nil), s.slots...)
		out.Projects = append([]contracts.ProjectTelemetryV1(nil), s.projects...)
		return nil
	case contracts.MethodProfileInit:
		r := req.(contracts.ProfileInitRequest)
		s.mu.Lock()
		s.lastProfileInit = &r
		s.mu.Unlock()
		out := resp.(*contracts.ProfileInitResponse)
		out.Profile = contracts.ProjectProfile{
			Version:       1,
			Auth:          r.Auth,
			AppID:         r.AppID,
			GitUserName:   "demo-app[bot]",
			GitUserEmail:  "101+demo-app[bot]@users.noreply.github.com",
			SecretSource:  r.SecretSource,
			SecretKey:     r.SecretKey,
			SecretFile:    r.SecretFile,
			SigningSource: r.SigningSource,
			SigningKey:    r.SigningKey,
			SigningFile:   r.SigningFile,
		}
		if r.Auth == contracts.AuthModeToken {
			out.Profile.GitUserName = "Demo User"
			out.Profile.GitUserEmail = "202+demo-user@users.noreply.github.com"
			out.VerifiedLogin = "demo-user"
			out.VerifiedDatabaseID = 202
		} else {
			out.VerifiedLogin = "demo-app[bot]"
			out.VerifiedDatabaseID = 101
		}
		return nil
	case contracts.MethodDoctor:
		r := req.(contracts.DoctorRequest)
		s.mu.Lock()
		s.lastDoctor = &r
		s.mu.Unlock()
		out := resp.(*contracts.DoctorResponse)
		out.OK = r.ProfileLoadError == nil
		return nil
	case contracts.MethodAcquire:
		if s.acquireCtxCh != nil {
			s.acquireCtxCh <- ctx
		}
		if s.blockAcquire != nil {
			select {
			case <-s.blockAcquire:
			case <-ctx.Done():
				return contracts.WrapError(contracts.ErrCallerCancelled, "cancelled", ctx.Err())
			}
		}
		r := req.(contracts.AcquireRequest)
		s.mu.Lock()
		s.lastAcquire = &r
		s.mu.Unlock()
		out := resp.(*contracts.AcquireResponse)
		out.SlotID = "slot-1"
		out.Holder = r.Holder
		out.LeaseToken = "tok-internal-secret"
		out.State = contracts.SlotStateActive
		return nil
	case contracts.MethodResume:
		r := req.(contracts.ResumeRequest)
		s.mu.Lock()
		s.lastResume = &r
		s.mu.Unlock()
		out := resp.(*contracts.ResumeResponse)
		if r.SlotID != "" {
			out.SlotID = r.SlotID
		} else {
			out.SlotID = r.Target
		}
		out.LeaseToken = "tok-resumed-secret"
		out.Holder = r.Holder
		out.State = contracts.SlotStateActive
		return nil
	case contracts.MethodRelease:
		r := req.(contracts.ReleaseRequest)
		s.mu.Lock()
		s.lastRelease = &r
		s.mu.Unlock()
		out := resp.(*contracts.ReleaseResponse)
		out.SlotID = r.SlotID
		out.Released = true
		out.State = contracts.SlotStateRemoved
		return nil
	case contracts.MethodExec:
		r := req.(contracts.ExecRequest)
		s.mu.Lock()
		s.lastExec = &r
		s.mu.Unlock()
		out := resp.(*contracts.ExecResponse)
		out.SlotID = r.SlotID
		out.ExitCode = 0
		out.Stdout = "ok\n"
		return nil
	case contracts.MethodProjectClone:
		r := req.(contracts.ProjectCloneRequest)
		s.mu.Lock()
		s.lastClone = &r
		s.mu.Unlock()
		out := resp.(*contracts.ProjectCloneResponse)
		out.ProjectKey = "abcd1234"
		out.ProjectLabel = "demo"
		out.RepoRoot = "/projects/acme/demo"
		out.RemoteURL = "https://github.com/acme/demo.git"
		out.Branch = "main"
		out.Cloned = true
		return nil
	case contracts.MethodFS:
		r := req.(contracts.SlotFSRequest)
		s.mu.Lock()
		s.lastFS = &r
		s.mu.Unlock()
		if r.Path == "bad.json" {
			return contracts.NewError(contracts.ErrConfigValidation, "forbidden initializeCommand").
				WithLocation(".devcontainer/devcontainer.json", 4, "initializeCommand").
				WithHint("Move setup into onCreateCommand.")
		}
		out := resp.(*contracts.SlotFSResponse)
		out.Target = r.SlotID
		out.Path = r.Path
		out.Content = "hello"
		return nil
	}
	return nil
}

func (s *stubEngineClient) CallStream(context.Context, string, any, io.Writer, io.Writer) error {
	return nil
}

func runStdioSession(t *testing.T, srv *mcpServer, requests ...string) map[string]jsonRPCResponse {
	t.Helper()
	input := strings.Join(requests, "\n") + "\n"
	var out bytes.Buffer
	if err := srv.serveStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("serveStdio failed: %v", err)
	}
	resps := map[string]jsonRPCResponse{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var r jsonRPCResponse
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("invalid jsonrpc output line %q: %v", line, err)
		}
		resps[string(r.ID)] = r
	}
	return resps
}

func normalizeJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	return out
}

func TestAgentMCP_ParityWithAgentAPICatalog(t *testing.T) {
	client := &stubEngineClient{}

	for _, tc := range []struct {
		name     string
		readOnly bool
		want     []agentapi.ActionSpec
	}{
		{name: "rw", readOnly: false, want: agentapi.Actions()},
		{name: "ro", readOnly: true, want: agentapi.ActionsForMode(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newMCPServer(serverConfig{ReadOnly: tc.readOnly}, client)
			resps := runStdioSession(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
			listBytes, _ := json.Marshal(resps["1"].Result)
			var listRes struct {
				Tools []mcpTool `json:"tools"`
			}
			if err := json.Unmarshal(listBytes, &listRes); err != nil {
				t.Fatalf("decode tools/list: %v", err)
			}
			if len(listRes.Tools) != len(tc.want) {
				t.Fatalf("tools/list count = %d, want %d", len(listRes.Tools), len(tc.want))
			}
			for i, spec := range tc.want {
				got := listRes.Tools[i]
				if got.Name != spec.Name {
					t.Fatalf("tool[%d].Name = %q, want %q", i, got.Name, spec.Name)
				}
				if got.Description != spec.Description {
					t.Fatalf("tool %q description mismatch", spec.Name)
				}
				if !reflect.DeepEqual(normalizeJSON(t, got.InputSchema), normalizeJSON(t, spec.InputSchema())) {
					t.Fatalf("tool %q inputSchema mismatch:\ngot:  %#v\nwant: %#v", spec.Name, got.InputSchema, spec.InputSchema())
				}
				if strings.HasPrefix(got.Name, "slot_") || strings.HasPrefix(got.Name, "operator_") || got.Name == "rescue_purge" || got.Name == "auth_unlock" {
					t.Fatalf("forbidden tool name exposed in MCP tools/list: %q", got.Name)
				}
				if props, ok := got.InputSchema["properties"].(map[string]any); ok {
					for _, forbiddenProp := range []string{"lease_token", "old_text", "new_text", "operator"} {
						if _, exists := props[forbiddenProp]; exists {
							t.Fatalf("tool %q must not expose forbidden property %q", got.Name, forbiddenProp)
						}
					}
				}
			}
		})
	}

	// Operator, rescue_purge, and legacy slot_* names are rejected on tools/call.
	rwSrv := newMCPServer(serverConfig{ReadOnly: false}, client)
	for i, forbidden := range []string{"operator_pool", "operator_logs", "operator_pause", "operator_quota", "operator_cache_prune", "rescue_purge", "slot_read", "slot_exec"} {
		resps := runStdioSession(t, rwSrv, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":`+mustJSONString(t, forbidden)+`,"arguments":{}}}`)
		b, _ := json.Marshal(resps["1"].Result)
		var res mcpCallResult
		_ = json.Unmarshal(b, &res)
		if !res.IsError || !strings.Contains(res.Content[0].Text, string(contracts.ErrInvalidArgument)) {
			t.Fatalf("case %d (%s): expected ERR_INVALID_ARGUMENT, got %+v", i, forbidden, res)
		}
	}
}

func TestAgentMCP_ROAndRWModes(t *testing.T) {
	client := &stubEngineClient{}

	roSrv := newMCPServer(serverConfig{ReadOnly: true}, client)
	resps := runStdioSession(t, roSrv,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"write","arguments":{"slot_id":"slot-1","path":"a.txt","content":"x"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"read","arguments":{"slot_id":"@main","project":"demo","path":"a.txt"}}}`,
	)

	// Notification produces no response -> 4 responses total
	if len(resps) != 4 {
		t.Fatalf("expected 4 responses (notification silent), got %d", len(resps))
	}

	// initialize returns embedded instructions <= 15 lines
	initBytes, _ := json.Marshal(resps["1"].Result)
	var initRes struct {
		Instructions string `json:"instructions"`
	}
	_ = json.Unmarshal(initBytes, &initRes)
	if strings.TrimSpace(initRes.Instructions) == "" {
		t.Fatal("expected initialize response to include non-empty instructions")
	}
	lines := strings.Split(strings.TrimSpace(initRes.Instructions), "\n")
	if len(lines) > 15 {
		t.Fatalf("expected initialize instructions <= 15 lines, got %d:\n%s", len(lines), initRes.Instructions)
	}
	for _, kw := range []string{
		"profile_init", "profile.json", "acquire", "config_source", "project_clone", "inline_json",
		"ERR_DEVCONTAINER_MISSING", "ERR_IDENTITY_MISSING", "ERR_IDENTITY_MISMATCH", "ERR_IDENTITY_DRIFT", "ERR_RAM_LOCKED", "auth-unlock",
	} {
		if !strings.Contains(initRes.Instructions, kw) {
			t.Fatalf("initialize instructions missing %q:\n%s", kw, initRes.Instructions)
		}
	}

	// tools/list in --ro mode exposes only AccessRead tools
	listBytes, _ := json.Marshal(resps["2"].Result)
	var listRes struct {
		Tools []mcpTool `json:"tools"`
	}
	_ = json.Unmarshal(listBytes, &listRes)
	wantRO := agentapi.ActionsForMode(true)
	if len(listRes.Tools) != len(wantRO) {
		t.Fatalf("expected %d --ro tools, got %d", len(wantRO), len(listRes.Tools))
	}
	if len(listRes.Tools) != 8 {
		t.Fatalf("expected 8 --ro tools, got %d", len(listRes.Tools))
	}
	for _, tool := range listRes.Tools {
		if tool.Name == "acquire" || tool.Name == "profile_init" || tool.Name == "write" || tool.Name == "exec" {
			t.Fatalf("mutating tool %q must not appear in --ro tools/list", tool.Name)
		}
	}
	roPIResp := runStdioSession(t, roSrv,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"profile_init","arguments":{"auth":"app","app_id":"123","secret_source":"ram","secret_key":"k"}}}`,
	)
	var callPI mcpCallResult
	bPI, _ := json.Marshal(roPIResp["9"].Result)
	_ = json.Unmarshal(bPI, &callPI)
	if !callPI.IsError || !strings.Contains(callPI.Content[0].Text, string(contracts.ErrHolderForbidden)) {
		t.Fatalf("expected --ro error for profile_init, got %+v", callPI)
	}

	// Calling write in --ro returns isError: true with ERR_HOLDER_FORBIDDEN
	callWriteBytes, _ := json.Marshal(resps["3"].Result)
	var callWrite mcpCallResult
	_ = json.Unmarshal(callWriteBytes, &callWrite)
	if !callWrite.IsError || !strings.Contains(callWrite.Content[0].Text, string(contracts.ErrHolderForbidden)) {
		t.Fatalf("expected --ro error for write, got %+v", callWrite)
	}

	// Calling read succeeds
	callReadBytes, _ := json.Marshal(resps["4"].Result)
	var callRead mcpCallResult
	_ = json.Unmarshal(callReadBytes, &callRead)
	if callRead.IsError {
		t.Fatalf("expected read to succeed, got %+v", callRead)
	}

	// --rw exposes all 23 agent tools
	rwSrv := newMCPServer(serverConfig{ReadOnly: false}, client)
	rwResps := runStdioSession(t, rwSrv, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	listBytes, _ = json.Marshal(rwResps["1"].Result)
	listRes = struct {
		Tools []mcpTool `json:"tools"`
	}{}
	_ = json.Unmarshal(listBytes, &listRes)
	if len(listRes.Tools) != 23 {
		t.Fatalf("expected 23 --rw tools, got %d", len(listRes.Tools))
	}
	foundClone := false
	foundProfileInit := false
	for _, tool := range listRes.Tools {
		if tool.Name == "project_clone" {
			foundClone = true
		}
		if tool.Name == "profile_init" {
			foundProfileInit = true
		}
		if tool.Name == "exec" {
			props := tool.InputSchema["properties"].(map[string]any)
			if _, hasTok := props["lease_token"]; hasTok {
				t.Fatalf("exec schema must NOT expose lease_token property")
			}
			reqList := tool.InputSchema["required"].([]any)
			if len(reqList) != 2 || reqList[0] != "slot_id" || reqList[1] != "command" {
				t.Fatalf("unexpected exec required fields: %v", reqList)
			}
		}
	}
	if !foundClone || !foundProfileInit {
		t.Fatalf("expected project_clone (%v) and profile_init (%v) in --rw tools/list", foundClone, foundProfileInit)
	}
}

func TestAgentMCP_HolderPrefixEnforcement(t *testing.T) {
	client := &stubEngineClient{
		slots: []contracts.SlotTelemetryV1{
			{SlotID: "slot-alice", Holder: "alice/chat-1", State: contracts.SlotStateActive},
			{SlotID: "slot-bob", Holder: "bob/chat-1", State: contracts.SlotStateActive},
		},
	}

	srv := newMCPServer(serverConfig{ReadOnly: false, HolderPrefix: "alice"}, client)
	resps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"demo","holder":"chat-9","session_id":"s-alice"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"release","arguments":{"slot_id":"slot-bob","holder":"bob/chat-1","session_id":"s-alice"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"park","arguments":{"slot_id":"slot-bob","holder":"bob/chat-1","session_id":"s-alice"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"exec","arguments":{"slot_id":"slot-bob","session_id":"s-alice","command":["ls"]}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"resume","arguments":{"slot_id":"slot-bob","holder":"chat-9","session_id":"s-alice"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"exec","arguments":{"slot_id":"slot-alice","session_id":"s-alice","command":["ls"]}}}`,
	)

	if client.lastAcquire == nil || client.lastAcquire.Holder != "alice/chat-9" {
		t.Fatalf("expected acquire holder prefixed to alice/chat-9, got %+v", client.lastAcquire)
	}

	for _, tc := range []struct {
		id    string
		label string
	}{
		{"2", "release bob"},
		{"3", "park bob"},
		{"4", "exec bob"},
		{"5", "resume bob"},
	} {
		b, _ := json.Marshal(resps[tc.id].Result)
		var res mcpCallResult
		_ = json.Unmarshal(b, &res)
		if !res.IsError || !strings.Contains(res.Content[0].Text, string(contracts.ErrHolderForbidden)) {
			t.Fatalf("%s should fail with ERR_HOLDER_FORBIDDEN, got %+v", tc.label, res)
		}
	}

	// slot-alice succeeds for exec, then release sequentially
	b6, _ := json.Marshal(resps["6"].Result)
	var res6 mcpCallResult
	_ = json.Unmarshal(b6, &res6)
	if res6.IsError {
		t.Fatalf("expected alice exec to succeed, got %+v", res6)
	}
	relResps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"release","arguments":{"slot_id":"slot-alice","holder":"chat-1","session_id":"s-alice"}}}`,
	)
	b7, _ := json.Marshal(relResps["7"].Result)
	var res7 mcpCallResult
	_ = json.Unmarshal(b7, &res7)
	if res7.IsError {
		t.Fatalf("expected alice release to succeed, got %+v", res7)
	}
	if client.lastRelease == nil || client.lastRelease.Holder != "alice/chat-1" {
		t.Fatalf("expected release holder alice/chat-1, got %+v", client.lastRelease)
	}
}

func TestAgentMCP_CallerLifelineOnStdinEOF(t *testing.T) {
	client := &stubEngineClient{
		blockAcquire: make(chan struct{}),
		acquireCtxCh: make(chan context.Context, 1),
	}
	srv := newMCPServer(serverConfig{ReadOnly: false}, client)

	pr, pw := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- srv.serveStdio(context.Background(), pr, &out)
	}()

	_, _ = io.WriteString(pw, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acquire","arguments":{"holder":"h1","wait":true}}}`+"\n")
	var reqCtx context.Context
	select {
	case reqCtx = <-client.acquireCtxCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for acquire to start")
	}

	// Simulate client crash / stdin EOF
	_ = pw.Close()

	select {
	case <-reqCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("expected acquire request context to cancel immediately on stdin EOF")
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveStdio returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serveStdio did not exit after stdin EOF")
	}
}

func TestAgentMCP_ActionableErrorFormatting(t *testing.T) {
	client := &stubEngineClient{}
	srv := newMCPServer(serverConfig{ReadOnly: true}, client)
	resps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","arguments":{"slot_id":"slot-1","path":"bad.json"}}}`,
	)
	b, _ := json.Marshal(resps["1"].Result)
	var res mcpCallResult
	_ = json.Unmarshal(b, &res)
	if !res.IsError {
		t.Fatal("expected error result")
	}
	msg := res.Content[0].Text
	if !strings.Contains(msg, "ERR_CONFIG_VALIDATION") || !strings.Contains(msg, ".devcontainer/devcontainer.json:4") || !strings.Contains(msg, "Hint: Move setup into onCreateCommand.") {
		t.Fatalf("unexpected formatted error: %q", msg)
	}
}

func TestAgentMCP_StatelessSessionNoLeaseTokenAndEditFormat(t *testing.T) {
	client := &stubEngineClient{
		slots: []contracts.SlotTelemetryV1{
			{SlotID: "slot-1", Holder: "h1", State: contracts.SlotStateActive},
		},
	}
	srv := newMCPServer(serverConfig{ReadOnly: false}, client)

	// 1. acquire strips lease_token from LLM output
	acqResps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"demo","holder":"h1","session_id":"sess-1","root_session_id":"coord-1"}}}`,
	)
	b, _ := json.Marshal(acqResps["1"].Result)
	var acqRes mcpCallResult
	_ = json.Unmarshal(b, &acqRes)
	if acqRes.IsError {
		t.Fatalf("acquire failed: %+v", acqRes)
	}
	if strings.Contains(acqRes.Content[0].Text, "lease_token") || strings.Contains(acqRes.Content[0].Text, "tok-internal-secret") {
		t.Fatalf("acquire output must NOT expose lease_token to LLM, got: %s", acqRes.Content[0].Text)
	}
	if client.lastAcquire == nil || client.lastAcquire.SessionID != "sess-1" || client.lastAcquire.RootSessionID != "coord-1" {
		t.Fatalf("expected session_id and root_session_id forwarded, got %+v", client.lastAcquire)
	}

	// 2. exec works statelessly on a fresh mcpServer instance with session_id (no in-memory leaseTokens map)
	freshSrv := newMCPServer(serverConfig{ReadOnly: false}, client)
	execResps := runStdioSession(t, freshSrv,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"exec","arguments":{"slot_id":"slot-1","session_id":"sess-1","command":["echo","ok"]}}}`,
	)
	b, _ = json.Marshal(execResps["2"].Result)
	var execRes mcpCallResult
	_ = json.Unmarshal(b, &execRes)
	if execRes.IsError {
		t.Fatalf("expected stateless exec to succeed, got %+v", execRes)
	}
	if client.lastExec == nil || client.lastExec.SessionID != "sess-1" || client.lastExec.LeaseToken != "" {
		t.Fatalf("expected exec with session_id=sess-1 and empty lease_token, got %+v", client.lastExec)
	}

	// 3. exec rejects lease_token argument
	badExecResps := runStdioSession(t, freshSrv,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"exec","arguments":{"slot_id":"slot-1","lease_token":"tok","command":["echo","no"]}}}`,
	)
	b, _ = json.Marshal(badExecResps["3"].Result)
	var badExec mcpCallResult
	_ = json.Unmarshal(b, &badExec)
	if !badExec.IsError {
		t.Fatalf("expected exec with lease_token to be rejected, got %+v", badExec)
	}

	// 4. resume strips lease_token from LLM output
	resResps := runStdioSession(t, freshSrv,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"resume","arguments":{"slot_id":"slot-1","holder":"h1","session_id":"sess-2","takeover":true}}}`,
	)
	b, _ = json.Marshal(resResps["4"].Result)
	var resCall mcpCallResult
	_ = json.Unmarshal(b, &resCall)
	if resCall.IsError || strings.Contains(resCall.Content[0].Text, "lease_token") || strings.Contains(resCall.Content[0].Text, "tok-resumed-secret") {
		t.Fatalf("resume output must succeed and NOT expose lease_token, got %+v", resCall)
	}
	if client.lastResume == nil || !client.lastResume.Takeover {
		t.Fatalf("expected resume takeover forwarded, got %+v", client.lastResume)
	}

	// 5. edit rejects old_text/new_text and accepts {target, replacement} and {edits: [{target, replacement}]}
	editResps := runStdioSession(t, freshSrv,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"edit","arguments":{"slot_id":"slot-1","path":"a.txt","expected_sha256":"abc","old_text":"a","new_text":"b"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"edit","arguments":{"slot_id":"slot-1","session_id":"sess-1","path":"a.txt","expected_sha256":"abc","target":"a","replacement":"b"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"edit","arguments":{"slot_id":"slot-1","session_id":"sess-1","path":"a.txt","expected_sha256":"abc","edits":[{"target":"a","replacement":"b"},{"target":"c","replacement":"d"}]}}}`,
	)
	var oldEditRes, singleEditRes, batchEditRes mcpCallResult
	b5, _ := json.Marshal(editResps["5"].Result)
	_ = json.Unmarshal(b5, &oldEditRes)
	if !oldEditRes.IsError {
		t.Fatalf("expected edit with old_text/new_text to be rejected, got %+v", oldEditRes)
	}
	b6, _ := json.Marshal(editResps["6"].Result)
	_ = json.Unmarshal(b6, &singleEditRes)
	if singleEditRes.IsError {
		t.Fatalf("expected edit with target/replacement to succeed, got %+v", singleEditRes)
	}
	b7, _ := json.Marshal(editResps["7"].Result)
	_ = json.Unmarshal(b7, &batchEditRes)
	if batchEditRes.IsError {
		t.Fatalf("expected edit with edits array to succeed, got %+v", batchEditRes)
	}
}

func TestAgentMCP_HolderPrefixBlocksSlotFSMutations(t *testing.T) {
	client := &stubEngineClient{
		slots: []contracts.SlotTelemetryV1{
			{SlotID: "slot-team-a", Holder: "team-a/agent-1", State: contracts.SlotStateActive},
			{SlotID: "slot-team-b", Holder: "team-b/agent-1", State: contracts.SlotStateActive},
		},
	}
	srv := newMCPServer(serverConfig{ReadOnly: false, HolderPrefix: "team-b"}, client)

	resps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"write","arguments":{"slot_id":"slot-team-a","path":"README.md","content":"pwn"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"edit","arguments":{"slot_id":"slot-team-a","path":"README.md","expected_sha256":"abc","target":"a","replacement":"b"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"put","arguments":{"slot_id":"slot-team-a","path":"bin.dat","data_base64":"YWI="}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"write","arguments":{"slot_id":"slot-team-b","path":"README.md","content":"ok"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"read","arguments":{"slot_id":"slot-team-a","path":"README.md"}}}`,
	)

	for _, tc := range []struct {
		id   string
		name string
	}{
		{"1", "write"},
		{"2", "edit"},
		{"3", "put"},
	} {
		b, _ := json.Marshal(resps[tc.id].Result)
		var res mcpCallResult
		_ = json.Unmarshal(b, &res)
		if !res.IsError || !strings.Contains(res.Content[0].Text, string(contracts.ErrHolderForbidden)) {
			t.Fatalf("expected ERR_HOLDER_FORBIDDEN for team-b calling %s on team-a slot, got %+v", tc.name, res)
		}
	}

	for _, id := range []string{"4", "5"} {
		b, _ := json.Marshal(resps[id].Result)
		var res mcpCallResult
		_ = json.Unmarshal(b, &res)
		if res.IsError {
			t.Fatalf("expected operation %s to succeed, got %+v", id, res)
		}
	}
}

func TestAgentMCP_AcquireAndProfileInitSchemas(t *testing.T) {
	srv := newMCPServer(serverConfig{ReadOnly: false}, &stubEngineClient{})
	resps := runStdioSession(t, srv, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	listBytes, _ := json.Marshal(resps["1"].Result)
	var listRes struct {
		Tools []mcpTool `json:"tools"`
	}
	_ = json.Unmarshal(listBytes, &listRes)

	var acquireTool, profileInitTool, cloneTool *mcpTool
	for i := range listRes.Tools {
		tool := &listRes.Tools[i]
		lowerDesc := strings.ToLower(tool.Description)
		if strings.Contains(lowerDesc, "git clone") {
			t.Fatalf("tool %q description must not mention manual git clone: %q", tool.Name, tool.Description)
		}
		if props, ok := tool.InputSchema["properties"].(map[string]any); ok {
			for pname, rawProp := range props {
				if pm, ok := rawProp.(map[string]any); ok {
					if d, ok := pm["description"].(string); ok {
						ld := strings.ToLower(d)
						if strings.Contains(ld, "git clone") {
							t.Fatalf("tool %q property %q description must not mention manual git clone: %q", tool.Name, pname, d)
						}
					}
				}
			}
		}
		switch tool.Name {
		case "acquire":
			acquireTool = tool
		case "profile_init":
			profileInitTool = tool
		case "project_clone":
			cloneTool = tool
		}
	}
	if acquireTool == nil || profileInitTool == nil || cloneTool == nil {
		t.Fatalf("missing acquire (%v), profile_init (%v), or project_clone (%v)", acquireTool != nil, profileInitTool != nil, cloneTool != nil)
	}
	piProps := profileInitTool.InputSchema["properties"].(map[string]any)
	if _, hasMode := piProps["mode"]; hasMode {
		t.Fatal("profile_init schema must expose 'auth', never 'mode'")
	}
	authEnum := piProps["auth"].(map[string]any)["enum"].([]any)
	if len(authEnum) != 2 || authEnum[0] != "app" || authEnum[1] != "token" {
		t.Fatalf("unexpected profile_init.auth enum: %#v", authEnum)
	}
	cloneProps := cloneTool.InputSchema["properties"].(map[string]any)
	for _, p := range []string{"profile_json", "auth", "app_id", "secret_source", "secret_key", "secret_file", "signing_source", "signing_key", "signing_file"} {
		if _, ok := cloneProps[p]; !ok {
			t.Fatalf("project_clone schema missing %q", p)
		}
	}

	props := acquireTool.InputSchema["properties"].(map[string]any)
	csProp, ok := props["config_source"].(map[string]any)
	if !ok {
		t.Fatal("acquire schema missing config_source property")
	}
	enumRaw, ok := csProp["enum"].([]any)
	if !ok || len(enumRaw) != 3 || enumRaw[0] != "auto" || enumRaw[1] != "local" || enumRaw[2] != "remote" {
		t.Fatalf("unexpected config_source enum: %#v", csProp["enum"])
	}
	if _, ok := props["devcontainer_files"].(map[string]any); !ok {
		t.Fatal("acquire schema missing devcontainer_files property")
	}
}

func TestAgentMCP_ProjectCloneAndErrorHints(t *testing.T) {
	client := &stubEngineClient{}
	srv := newMCPServer(serverConfig{ReadOnly: false}, client)

	resps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"project_clone","arguments":{"repo":"acme/demo"}}}`,
	)
	b, _ := json.Marshal(resps["1"].Result)
	var cloneRes mcpCallResult
	_ = json.Unmarshal(b, &cloneRes)
	if cloneRes.IsError {
		t.Fatalf("project_clone failed: %+v", cloneRes)
	}
	if client.lastClone == nil || client.lastClone.Repo != "acme/demo" {
		t.Fatalf("expected project_clone request forwarded, got %+v", client.lastClone)
	}
	if !strings.Contains(cloneRes.Content[0].Text, `"cloned": true`) {
		t.Fatalf("unexpected project_clone response: %s", cloneRes.Content[0].Text)
	}

	// ERR_DEVCONTAINER_MISSING and ERR_RAM_LOCKED preserve hints cleanly
	client.nextErr = contracts.NewDevcontainerMissingError("no devcontainer.json found")
	missResps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"acme/demo","holder":"h1"}}}`,
	)
	b, _ = json.Marshal(missResps["2"].Result)
	var missRes mcpCallResult
	_ = json.Unmarshal(b, &missRes)
	if !missRes.IsError || !strings.Contains(missRes.Content[0].Text, "ERR_DEVCONTAINER_MISSING") || !strings.Contains(missRes.Content[0].Text, "inline_json") {
		t.Fatalf("expected ERR_DEVCONTAINER_MISSING with hint, got %+v", missRes)
	}

	client.nextErr = contracts.NewRAMLockedError("org-agent", contracts.SecretKindForge, "")
	lockResps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"acme/demo","holder":"h1"}}}`,
	)
	b, _ = json.Marshal(lockResps["3"].Result)
	var lockRes mcpCallResult
	_ = json.Unmarshal(b, &lockRes)
	if !lockRes.IsError || !strings.Contains(lockRes.Content[0].Text, "ERR_RAM_LOCKED") || !strings.Contains(lockRes.Content[0].Text, "auth-unlock --key org-agent") {
		t.Fatalf("expected ERR_RAM_LOCKED with auth-unlock hint, got %+v", lockRes)
	}
}

func TestAgentMCP_TransportClientWiring(t *testing.T) {
	unixClient, err := buildMCPClient(serverConfig{Transport: "unix", SocketPath: "/tmp/ado.sock"})
	if err != nil {
		t.Fatalf("buildMCPClient unix failed: %v", err)
	}
	if _, ok := unixClient.(*operator.IPCClient); !ok {
		t.Fatalf("expected *operator.IPCClient for unix transport, got %T", unixClient)
	}

	dockerClient, err := buildMCPClient(serverConfig{
		Transport:    "docker",
		Container:    "ado-daemon",
		RemoteSocket: "/run/ado/custom.sock",
	})
	if err != nil {
		t.Fatalf("buildMCPClient docker failed: %v", err)
	}
	proxyDocker, ok := dockerClient.(*operator.StdioProxyClient)
	if !ok {
		t.Fatalf("expected *operator.StdioProxyClient for docker, got %T", dockerClient)
	}
	bin, args, err := proxyDocker.BuildArgs()
	if err != nil || bin != "docker" || len(args) < 6 || args[len(args)-1] != "/run/ado/custom.sock" {
		t.Fatalf("unexpected docker proxy args: bin=%q args=%v err=%v", bin, args, err)
	}

	wslClient, err := buildMCPClient(serverConfig{Transport: "wsl", Container: "ado-daemon"})
	if err != nil {
		t.Fatalf("buildMCPClient wsl failed: %v", err)
	}
	bin, _, err = wslClient.(*operator.StdioProxyClient).BuildArgs()
	if err != nil || bin != "wsl.exe" {
		t.Fatalf("unexpected wsl proxy bin=%q err=%v", bin, err)
	}

	sshClient, err := buildMCPClient(serverConfig{
		Transport: "ssh",
		Container: "ado-daemon",
		SSHTarget: "alice@vps.example",
		SSHOpts:   []string{"-p", "2222"},
	})
	if err != nil {
		t.Fatalf("buildMCPClient ssh failed: %v", err)
	}
	bin, args, err = sshClient.(*operator.StdioProxyClient).BuildArgs()
	if err != nil || bin != "ssh" || len(args) < 4 || args[1] != "-p" || args[2] != "2222" {
		t.Fatalf("unexpected ssh proxy args: bin=%q args=%v err=%v", bin, args, err)
	}

	if _, err := buildMCPClient(serverConfig{Transport: "ssh", Container: "ado-daemon"}); err == nil {
		t.Fatal("expected error when ssh transport has empty --ssh-target")
	}
	if _, err := buildMCPClient(serverConfig{Transport: "bogus"}); err == nil {
		t.Fatal("expected error for unsupported transport")
	}
}

func TestAgentMCP_LocalDevcontainerScan(t *testing.T) {
	wsRoot := t.TempDir()
	repoDir := filepath.Join(wsRoot, "acme", "svc")
	dcDir := filepath.Join(repoDir, ".devcontainer")
	subDir := filepath.Join(dcDir, "agent-devcontainer")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dcDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://x-access-token:ghp_secret123@github.com/acme/svc.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dcDir, "devcontainer.json"), []byte(`{"image":"ubuntu:24.04","build":{"context":"..","dockerfile":"Dockerfile"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dcDir, "Dockerfile"), []byte("FROM ubuntu:24.04\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(subDir, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Secret files, profile.json, secrets/*, & .git inside .devcontainer must be stripped silently during auto-scan
	for _, secretRel := range []string{
		".env",
		"dev.env",
		".env.local",
		"cert.pem",
		"priv.key",
		"api.token",
		"user.pat",
		"db.secret",
		"id_ed25519",
		"container_signing",
		"agent-devcontainer/secrets/app.pem",
		".git/HEAD",
	} {
		if err := os.WriteFile(filepath.Join(dcDir, filepath.FromSlash(secretRel)), []byte("SECRET=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	validProf := `{"version":1,"auth":"app","app_id":"321","git_user_name":"svc[bot]","git_user_email":"3+svc[bot]@users.noreply.github.com","secret_source":"file","secret_file":"secrets/app.pem"}`
	if err := os.WriteFile(filepath.Join(subDir, "profile.json"), []byte(validProf), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &stubEngineClient{}
	srv := newMCPServer(serverConfig{ReadOnly: false, WorkspaceRoot: wsRoot}, client)

	// 1. Auto-scan via owner/repo + workspace-root fallback + sanitized ProjectRemoteHint
	resps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"acme/svc","holder":"h1"}}}`,
	)
	b, _ := json.Marshal(resps["1"].Result)
	var acqRes mcpCallResult
	_ = json.Unmarshal(b, &acqRes)
	if acqRes.IsError {
		t.Fatalf("acquire auto-scan failed: %+v", acqRes)
	}
	if client.lastAcquire == nil {
		t.Fatal("expected acquire request")
	}
	if client.lastAcquire.ProjectRemoteHint != "https://github.com/acme/svc.git" {
		t.Fatalf("ProjectRemoteHint = %q, want sanitized https://github.com/acme/svc.git", client.lastAcquire.ProjectRemoteHint)
	}
	if got := client.lastAcquire.DevcontainerFiles["devcontainer.json"]; !strings.Contains(got, `"ubuntu:24.04"`) {
		t.Fatalf("missing devcontainer.json in scanned files: %+v", client.lastAcquire.DevcontainerFiles)
	}
	if got := client.lastAcquire.DevcontainerFiles["Dockerfile"]; got != "FROM ubuntu:24.04\n" {
		t.Fatalf("missing Dockerfile in scanned files: %+v", client.lastAcquire.DevcontainerFiles)
	}
	for _, stripped := range []string{
		".env", "dev.env", ".env.local", "cert.pem", "priv.key", "api.token", "user.pat", "db.secret",
		"id_ed25519", "container_signing", "agent-devcontainer/profile.json", "agent-devcontainer/secrets/app.pem", ".git/HEAD",
	} {
		if _, exists := client.lastAcquire.DevcontainerFiles[stripped]; exists {
			t.Fatalf("auto-scan must strip secret/.git file %q", stripped)
		}
	}
	if client.lastAcquire.Profile == nil || client.lastAcquire.Profile.AppID != "321" || client.lastAcquire.Credentials == nil || client.lastAcquire.Credentials.ForgeSecret != "SECRET=1" {
		t.Fatalf("expected acquire to load profile.json + 0600 file credential separately from devcontainer_files, got profile=%+v creds=%+v", client.lastAcquire.Profile, client.lastAcquire.Credentials)
	}

	// 2. Bare repo name fallback via <wsRoot>/<repo> with conflicting origin rejection
	bareRepo := filepath.Join(wsRoot, "bare-app")
	if err := os.MkdirAll(filepath.Join(bareRepo, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bareRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bareRepo, ".git", "config"), []byte("[remote \"origin\"]\n\turl = git@github.com:other-org/bare-app.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bareRepo, ".devcontainer", "devcontainer.json"), []byte(`{"image":"alpine:3.20"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	client.lastAcquire = nil
	_ = runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"owner-a/bare-app","holder":"h1"}}}`,
	)
	if len(client.lastAcquire.DevcontainerFiles) != 0 {
		t.Fatalf("conflicting origin must not attach bare-app .devcontainer, got %+v", client.lastAcquire.DevcontainerFiles)
	}
	_ = runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"bare-app","holder":"h1"}}}`,
	)
	if !strings.Contains(client.lastAcquire.DevcontainerFiles["devcontainer.json"], "alpine:3.20") {
		t.Fatalf("bare repo fallback did not scan .devcontainer, got %+v", client.lastAcquire.DevcontainerFiles)
	}

	// 3. config_source="remote" skips local .devcontainer scan
	_ = runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"acme/svc","holder":"h1","config_source":"remote"}}}`,
	)
	if len(client.lastAcquire.DevcontainerFiles) != 0 {
		t.Fatalf("config_source=remote must send empty devcontainer_files, got %+v", client.lastAcquire.DevcontainerFiles)
	}

	// 4. inline_json skips local .devcontainer scan
	_ = runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"acme/svc","holder":"h1","inline_json":"{\"image\":\"busybox\"}"}}}`,
	)
	if len(client.lastAcquire.DevcontainerFiles) != 0 {
		t.Fatalf("inline_json must skip local .devcontainer scan, got %+v", client.lastAcquire.DevcontainerFiles)
	}

	// 5. Explicit devcontainer_files rejects forbidden secrets and traversal on host client
	badPayloads := []string{
		`{"holder":"h1","devcontainer_files":{"devcontainer.json":"{}","profile.json":"{}"}}`,
		`{"holder":"h1","devcontainer_files":{"devcontainer.json":"{}","secrets/app.pem":"PEM"}}`,
		`{"holder":"h1","devcontainer_files":{"devcontainer.json":"{}",".env":"A=1"}}`,
		`{"holder":"h1","devcontainer_files":{"devcontainer.json":"{}","prod.env":"A=1"}}`,
		`{"holder":"h1","devcontainer_files":{"devcontainer.json":"{}",".env.local":"A=1"}}`,
		`{"holder":"h1","devcontainer_files":{"devcontainer.json":"{}","key.pem":"PEM"}}`,
		`{"holder":"h1","devcontainer_files":{"devcontainer.json":"{}","priv.key":"KEY"}}`,
		`{"holder":"h1","devcontainer_files":{"../escape":"bad"}}`,
	}
	for i, argsJSON := range badPayloads {
		client.lastAcquire = nil
		badResp := runStdioSession(t, srv,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acquire","arguments":`+argsJSON+`}}`,
		)
		b, _ = json.Marshal(badResp["1"].Result)
		var r mcpCallResult
		_ = json.Unmarshal(b, &r)
		if !r.IsError {
			t.Fatalf("payload %d (%s) should be rejected on host client", i, argsJSON)
		}
		if client.lastAcquire != nil {
			t.Fatalf("payload %d (%s) must not reach daemon IPC", i, argsJSON)
		}
	}

	// 6. Symlink rejection on .devcontainer directory itself and on file inside .devcontainer
	if runtime.GOOS != "windows" {
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}

		symRepo := filepath.Join(t.TempDir(), "sym-dc")
		if err := os.MkdirAll(symRepo, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(symRepo, ".devcontainer")); err != nil {
			t.Fatal(err)
		}
		symResp := runStdioSession(t, srv,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acquire","arguments":{"project":`+mustJSONString(t, symRepo)+`,"holder":"h1"}}}`,
		)
		b, _ = json.Marshal(symResp["1"].Result)
		var r mcpCallResult
		_ = json.Unmarshal(b, &r)
		if !r.IsError || !strings.Contains(r.Content[0].Text, string(contracts.ErrPathEscape)) {
			t.Fatalf("expected ERR_PATH_ESCAPE when .devcontainer is symlink, got %+v", r)
		}

		symFileRepo := filepath.Join(t.TempDir(), "sym-entry")
		if err := os.MkdirAll(filepath.Join(symFileRepo, ".devcontainer"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(symFileRepo, ".devcontainer", "devcontainer.json"), []byte(`{"image":"ubuntu"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(symFileRepo, ".devcontainer", "link.txt")); err != nil {
			t.Fatal(err)
		}
		symFileResp := runStdioSession(t, srv,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acquire","arguments":{"project":`+mustJSONString(t, symFileRepo)+`,"holder":"h1"}}}`,
		)
		b, _ = json.Marshal(symFileResp["1"].Result)
		_ = json.Unmarshal(b, &r)
		if !r.IsError || !strings.Contains(r.Content[0].Text, string(contracts.ErrPathEscape)) {
			t.Fatalf("expected ERR_PATH_ESCAPE when file inside .devcontainer is symlink, got %+v", r)
		}

		for _, csVal := range []string{"REMOTE", " remote "} {
			client.lastAcquire = nil
			remResp := runStdioSession(t, srv,
				`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acquire","arguments":{"project":`+mustJSONString(t, symRepo)+`,"holder":"h1","config_source":`+mustJSONString(t, csVal)+`}}}`,
			)
			b, _ = json.Marshal(remResp["1"].Result)
			var remRes mcpCallResult
			_ = json.Unmarshal(b, &remRes)
			if remRes.IsError {
				t.Fatalf("config_source=%q should skip symlinked .devcontainer scan, got %+v", csVal, remRes)
			}
			if client.lastAcquire == nil || len(client.lastAcquire.DevcontainerFiles) != 0 {
				t.Fatalf("config_source=%q must send no devcontainer_files, got %+v", csVal, client.lastAcquire)
			}
		}
	}
}

func TestAgentMCP_LocalScanWorktreeAndQuotedOrigin(t *testing.T) {
	wsRoot := t.TempDir()
	mainGitDir := filepath.Join(t.TempDir(), "main-repo.git")
	wtGitDir := filepath.Join(mainGitDir, "worktrees", "feat-a")
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainGitDir, "config"), []byte("[remote \"origin\"]\n\turl = \"https://x-access-token:ghp_tok@github.com/acme/worktree-app.git\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wtRepo := filepath.Join(wsRoot, "worktree-app")
	if err := os.MkdirAll(filepath.Join(wtRepo, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtRepo, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtRepo, ".devcontainer", "devcontainer.json"), []byte(`{"image":"ubuntu:24.04"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &stubEngineClient{}
	srv := newMCPServer(serverConfig{ReadOnly: false, WorkspaceRoot: wsRoot}, client)
	resps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"acme/worktree-app","holder":"h1"}}}`,
	)
	b, _ := json.Marshal(resps["1"].Result)
	var res mcpCallResult
	_ = json.Unmarshal(b, &res)
	if res.IsError {
		t.Fatalf("acquire on worktree repo failed: %+v", res)
	}
	if client.lastAcquire == nil {
		t.Fatal("expected acquire request")
	}
	if client.lastAcquire.ProjectRemoteHint != "https://github.com/acme/worktree-app.git" {
		t.Fatalf("ProjectRemoteHint = %q, want unquoted sanitized URL", client.lastAcquire.ProjectRemoteHint)
	}
	if !strings.Contains(client.lastAcquire.DevcontainerFiles["devcontainer.json"], "ubuntu:24.04") {
		t.Fatalf("expected worktree .devcontainer scanned, got %+v", client.lastAcquire.DevcontainerFiles)
	}

	wsRoot2 := t.TempDir()
	subRepo := filepath.Join(wsRoot2, "quoted-app")
	subGitDir := filepath.Join(subRepo, ".git-meta")
	if err := os.MkdirAll(subGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(subRepo, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subRepo, ".git"), []byte("gitdir: .git-meta\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subGitDir, "config"), []byte("[remote \"origin\"]\n\turl = 'git@github.com:org-z/quoted-app.git'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subRepo, ".devcontainer", "devcontainer.json"), []byte(`{"image":"debian:12"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	client.lastAcquire = nil
	srv2 := newMCPServer(serverConfig{ReadOnly: false, WorkspaceRoot: wsRoot2}, client)
	resps2 := runStdioSession(t, srv2,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"org-z/quoted-app","holder":"h1"}}}`,
	)
	b, _ = json.Marshal(resps2["1"].Result)
	_ = json.Unmarshal(b, &res)
	if res.IsError {
		t.Fatalf("acquire on single-quoted relative gitdir repo failed: %+v", res)
	}
	if client.lastAcquire.ProjectRemoteHint != "git@github.com:org-z/quoted-app.git" {
		t.Fatalf("ProjectRemoteHint = %q, want git@github.com:org-z/quoted-app.git", client.lastAcquire.ProjectRemoteHint)
	}
	if !strings.Contains(client.lastAcquire.DevcontainerFiles["devcontainer.json"], "debian:12") {
		t.Fatalf("expected .devcontainer scanned, got %+v", client.lastAcquire.DevcontainerFiles)
	}

	req, err := agentapi.PrepareAcquireRequest(contracts.AcquireRequest{
		Project:      subRepo,
		Holder:       "h1",
		ConfigSource: contracts.ConfigSourceMode(" remote "),
	}, wsRoot2)
	if err != nil {
		t.Fatalf("PrepareAcquireRequest unexpected error: %v", err)
	}
	if len(req.DevcontainerFiles) != 0 || req.ProjectRemoteHint != "" {
		t.Fatalf("expected remote config_source to skip local scan, got %+v", req)
	}
}

func TestMCPStatusOmitsOperatorTelemetryAndToolDocsClean(t *testing.T) {
	client := &stubEngineClient{
		slots: []contracts.SlotTelemetryV1{
			{
				SlotID:               "slot-1",
				ProjectKey:           "abcd1234",
				ProjectLabel:         "demo_abcd1234",
				State:                contracts.SlotStateActive,
				Holder:               "h1",
				RAMCurrentBytes:      128 << 20,
				RAMObservedPeakBytes: 512 << 20,
				RAMPeakBytes:         4 << 30,
				RAMLimitBytes:        4 << 30,
			},
		},
	}
	srv := newMCPServer(serverConfig{ReadOnly: false}, client)
	resps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"status","arguments":{}}}`,
	)

	listBytes, _ := json.Marshal(resps["1"].Result)
	var listRes struct {
		Tools []mcpTool `json:"tools"`
	}
	if err := json.Unmarshal(listBytes, &listRes); err != nil {
		t.Fatal(err)
	}
	for _, tl := range listRes.Tools {
		if tl.Name == "exec" && strings.Contains(tl.Description, "RAM Admission Queue") {
			t.Fatalf("exec description still mentions RAM Admission Queue: %q", tl.Description)
		}
		if tl.Name == "acquire" {
			b, _ := json.Marshal(tl.InputSchema)
			if strings.Contains(string(b), "quota/capacity") {
				t.Fatalf("acquire.wait schema still mentions quota/capacity: %s", string(b))
			}
		}
	}

	var statusRes mcpCallResult
	b2, _ := json.Marshal(resps["2"].Result)
	_ = json.Unmarshal(b2, &statusRes)
	if statusRes.IsError || len(statusRes.Content) == 0 {
		t.Fatalf("status failed: %+v", statusRes)
	}
	statusText := statusRes.Content[0].Text
	for _, forbidden := range []string{
		`"ram"`, `"pool_limit_bytes"`, `"pool_cpu_limit"`, `"exec_queue_depth"`,
		`"caches"`, `"cleaners"`, `"holder_quotas"`,
		`"ram_current_bytes"`, `"ram_peak_bytes"`, `"ram_limit_bytes"`, `"ram_observed_peak_bytes"`,
	} {
		if strings.Contains(statusText, forbidden) {
			t.Fatalf("status must not expose operator field %s:\n%s", forbidden, statusText)
		}
	}
	if !strings.Contains(statusText, `"slot-1"`) {
		t.Fatalf("status missing slot-1:\n%s", statusText)
	}
}

func TestAgentMCP_ProfileInitResumeAndColdClone(t *testing.T) {
	wsRoot := t.TempDir()
	repoDir := filepath.Join(wsRoot, "acme", "demo-app")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "config"), []byte("[remote \"origin\"]\n\turl = https://github.com/acme/demo-app.git\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	client := &stubEngineClient{
		slots: []contracts.SlotTelemetryV1{
			{
				SlotID:       "slot-demo",
				ProjectKey:   "9dd4c1c3",
				ProjectLabel: "demo-app_9dd4c1c3",
				RepoRoot:     "/projects/acme/demo-app",
				State:        contracts.SlotStateParked,
				Holder:       "h1",
				Repos:        []contracts.RepoStatus{{Name: "demo-app", RemoteURL: "https://github.com/acme/demo-app.git"}},
			},
			{
				SlotID:       "slot-inline",
				ProjectKey:   "11223344",
				ProjectLabel: "inline-11223344",
				State:        contracts.SlotStateParked,
				Holder:       "h1",
			},
		},
	}
	srv := newMCPServer(serverConfig{ReadOnly: false, WorkspaceRoot: wsRoot}, client)

	// 1. profile_init writes profile.json and .gitignore in <wsRoot>/acme/demo-app.
	resps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"profile_init","arguments":{"project":"acme/demo-app","auth":"app","app_id":"456","secret_source":"ram","secret_key":"demo-app-key"}}}`,
	)
	var piRes mcpCallResult
	b1, _ := json.Marshal(resps["1"].Result)
	_ = json.Unmarshal(b1, &piRes)
	if piRes.IsError {
		t.Fatalf("MCP profile_init failed: %+v", piRes)
	}
	if client.lastProfileInit == nil || len(client.lastProfileInit.TargetRepos) != 1 || client.lastProfileInit.TargetRepos[0] != "acme/demo-app" {
		t.Fatalf("unexpected MCP ProfileInitRequest: %+v", client.lastProfileInit)
	}
	if _, err := os.Stat(filepath.Join(repoDir, ".devcontainer", "agent-devcontainer", "profile.json")); err != nil {
		t.Fatalf("expected written profile.json: %v", err)
	}

	// 2. resume without project resolves <wsRoot>/acme/demo-app via MethodStatus; inline_json slot sends nil Profile.
	resps2 := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"resume","arguments":{"slot_id":"slot-demo","session_id":"s1"}}}`,
	)
	var rRes mcpCallResult
	b2, _ := json.Marshal(resps2["2"].Result)
	_ = json.Unmarshal(b2, &rRes)
	if rRes.IsError || client.lastResume == nil || client.lastResume.Profile == nil || client.lastResume.Profile.AppID != "456" {
		t.Fatalf("expected MCP resume to attach resolved profile, got res=%+v req=%+v", rRes, client.lastResume)
	}

	resps3 := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"resume","arguments":{"slot_id":"slot-inline","session_id":"s1"}}}`,
	)
	var inlRes mcpCallResult
	b3, _ := json.Marshal(resps3["3"].Result)
	_ = json.Unmarshal(b3, &inlRes)
	if inlRes.IsError || client.lastResume == nil || client.lastResume.Profile != nil {
		t.Fatalf("expected MCP repo-less resume to succeed with nil Profile, got res=%+v req=%+v", inlRes, client.lastResume)
	}

	// 3. Cold project_clone with explicit profile fields.
	resps4 := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"project_clone","arguments":{"repo":"acme/cold-app","auth":"app","app_id":"987","git_user_name":"cold[bot]","git_user_email":"9+cold[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"cold-key"}}}`,
	)
	var clRes mcpCallResult
	b4, _ := json.Marshal(resps4["4"].Result)
	_ = json.Unmarshal(b4, &clRes)
	if clRes.IsError || client.lastClone == nil || client.lastClone.Profile == nil || client.lastClone.Profile.AppID != "987" {
		t.Fatalf("expected MCP cold project_clone profile app_id=987, got res=%+v req=%+v", clRes, client.lastClone)
	}
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
