package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type stubEngineClient struct {
	mu           sync.Mutex
	calls        []string
	lastAcquire  *contracts.AcquireRequest
	lastResume   *contracts.ResumeRequest
	lastRelease  *contracts.ReleaseRequest
	lastExec     *contracts.ExecRequest
	slots        []contracts.SlotTelemetryV1
	blockAcquire chan struct{}
	acquireCtxCh chan context.Context
}

func (s *stubEngineClient) Call(ctx context.Context, method string, req any, resp any) error {
	s.mu.Lock()
	s.calls = append(s.calls, method)
	s.mu.Unlock()

	switch method {
	case contracts.MethodStatus:
		out := resp.(*contracts.PoolStatusV1)
		out.Version = contracts.OperatorAPIVersion
		out.Slots = append([]contracts.SlotTelemetryV1(nil), s.slots...)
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
		out.LeaseToken = "tok-1"
		out.State = contracts.SlotStateActive
		return nil
	case contracts.MethodResume:
		r := req.(contracts.ResumeRequest)
		s.mu.Lock()
		s.lastResume = &r
		s.mu.Unlock()
		out := resp.(*contracts.ResumeResponse)
		out.SlotID = r.Target
		out.LeaseToken = "tok-resumed"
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
	case contracts.MethodFS:
		r := req.(contracts.SlotFSRequest)
		if r.Path == "bad.json" {
			return contracts.NewError(contracts.ErrConfigValidation, "forbidden initializeCommand").
				WithLocation(".devcontainer/devcontainer.json", 4, "initializeCommand").
				WithHint("Move setup into onCreateCommand.")
		}
		out := resp.(*contracts.SlotFSResponse)
		out.Target = r.Target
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

func TestAgentMCP_ROAndRWModes(t *testing.T) {
	client := &stubEngineClient{}

	roSrv := newMCPServer(serverConfig{ReadOnly: true}, client)
	resps := runStdioSession(t, roSrv,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"slot_write","arguments":{"target":"slot-1","path":"a.txt","content":"x"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"slot_read","arguments":{"target":"@main","project":"demo","path":"a.txt"}}}`,
	)

	// Notification produces no response -> 4 responses total
	if len(resps) != 4 {
		t.Fatalf("expected 4 responses (notification silent), got %d", len(resps))
	}

	// tools/list in --ro mode exposes only 6 read-only tools
	listBytes, _ := json.Marshal(resps["2"].Result)
	var listRes struct {
		Tools []mcpTool `json:"tools"`
	}
	_ = json.Unmarshal(listBytes, &listRes)
	if len(listRes.Tools) != 6 {
		t.Fatalf("expected 6 --ro tools, got %d", len(listRes.Tools))
	}
	for _, tool := range listRes.Tools {
		if tool.Name == "acquire" || tool.Name == "slot_write" || tool.Name == "slot_exec" {
			t.Fatalf("mutating tool %q must not appear in --ro tools/list", tool.Name)
		}
	}

	// Calling slot_write in --ro returns isError: true
	callWriteBytes, _ := json.Marshal(resps["3"].Result)
	var callWrite mcpCallResult
	_ = json.Unmarshal(callWriteBytes, &callWrite)
	if !callWrite.IsError || !strings.Contains(callWrite.Content[0].Text, "disabled in --ro mode") {
		t.Fatalf("expected --ro error for slot_write, got %+v", callWrite)
	}

	// Calling slot_read succeeds
	callReadBytes, _ := json.Marshal(resps["4"].Result)
	var callRead mcpCallResult
	_ = json.Unmarshal(callReadBytes, &callRead)
	if callRead.IsError {
		t.Fatalf("expected slot_read to succeed, got %+v", callRead)
	}

	// --rw exposes all 27 tools
	rwSrv := newMCPServer(serverConfig{ReadOnly: false}, client)
	rwResps := runStdioSession(t, rwSrv, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	listBytes, _ = json.Marshal(rwResps["1"].Result)
	listRes = struct{ Tools []mcpTool `json:"tools"` }{}
	_ = json.Unmarshal(listBytes, &listRes)
	if len(listRes.Tools) != 27 {
		t.Fatalf("expected 27 --rw tools, got %d", len(listRes.Tools))
	}
	for _, tool := range listRes.Tools {
		if tool.Name == "slot_exec" {
			props := tool.InputSchema["properties"].(map[string]any)
			if _, hasTok := props["lease_token"]; hasTok {
				t.Fatalf("slot_exec schema must NOT expose lease_token property")
			}
			reqList := tool.InputSchema["required"].([]any)
			if len(reqList) != 2 || reqList[0] != "slot_id" || reqList[1] != "command" {
				t.Fatalf("unexpected slot_exec required fields: %v", reqList)
			}
		}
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
	srv.setLeaseToken("slot-alice", "tok-alice")
	resps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"demo","holder":"chat-9"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"release","arguments":{"slot_id":"slot-bob","holder":"bob/chat-1"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"park","arguments":{"slot_id":"slot-bob","holder":"bob/chat-1"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"slot_exec","arguments":{"slot_id":"slot-bob","command":["ls"]}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"resume","arguments":{"target":"slot-bob","holder":"chat-9"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"slot_exec","arguments":{"slot_id":"slot-alice","command":["ls"]}}}`,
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
		t.Fatalf("expected alice slot_exec to succeed, got %+v", res6)
	}
	relResps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"release","arguments":{"slot_id":"slot-alice","holder":"chat-1"}}}`,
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
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slot_read","arguments":{"target":"slot-1","path":"bad.json"}}}`,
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

func TestAgentMCP_LeaseTokenKeptInSessionMemory(t *testing.T) {
	client := &stubEngineClient{
		slots: []contracts.SlotTelemetryV1{
			{SlotID: "slot-1", Holder: "h1", State: contracts.SlotStateActive},
		},
	}
	srv := newMCPServer(serverConfig{ReadOnly: false}, client)

	// 1. slot_exec before acquire fails with ERR_LEASE_TOKEN_INVALID
	preResps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slot_exec","arguments":{"slot_id":"slot-1","command":["echo","hi"]}}}`,
	)
	b, _ := json.Marshal(preResps["1"].Result)
	var preExec mcpCallResult
	_ = json.Unmarshal(b, &preExec)
	if !preExec.IsError || !strings.Contains(preExec.Content[0].Text, string(contracts.ErrLeaseTokenInvalid)) {
		t.Fatalf("expected ERR_LEASE_TOKEN_INVALID before acquire, got %+v", preExec)
	}

	// 2. acquire strips lease_token from LLM output and stores it in session memory
	acqResps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"acquire","arguments":{"project":"demo","holder":"h1"}}}`,
	)
	b, _ = json.Marshal(acqResps["2"].Result)
	var acqRes mcpCallResult
	_ = json.Unmarshal(b, &acqRes)
	if acqRes.IsError {
		t.Fatalf("acquire failed: %+v", acqRes)
	}
	if strings.Contains(acqRes.Content[0].Text, "lease_token") || strings.Contains(acqRes.Content[0].Text, "tok-1") {
		t.Fatalf("acquire output must NOT expose lease_token to LLM, got: %s", acqRes.Content[0].Text)
	}

	// 3. slot_exec succeeds using session-stored token
	execResps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"slot_exec","arguments":{"slot_id":"slot-1","command":["echo","ok"]}}}`,
	)
	b, _ = json.Marshal(execResps["3"].Result)
	var execRes mcpCallResult
	_ = json.Unmarshal(b, &execRes)
	if execRes.IsError {
		t.Fatalf("expected slot_exec to succeed using session token, got %+v", execRes)
	}
	if client.lastExec == nil || client.lastExec.LeaseToken != "tok-1" {
		t.Fatalf("expected agent-devcontainers-orchestrator-mcp to inject tok-1 internally, got %+v", client.lastExec)
	}

	// 4. release clears session token; subsequent slot_exec fails with ERR_LEASE_TOKEN_INVALID
	relResps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"release","arguments":{"slot_id":"slot-1","holder":"h1"}}}`,
	)
	b, _ = json.Marshal(relResps["4"].Result)
	var relRes mcpCallResult
	_ = json.Unmarshal(b, &relRes)
	if relRes.IsError {
		t.Fatalf("release failed: %+v", relRes)
	}

	postResps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"slot_exec","arguments":{"slot_id":"slot-1","command":["echo","after"]}}}`,
	)
	b, _ = json.Marshal(postResps["5"].Result)
	var postExec mcpCallResult
	_ = json.Unmarshal(b, &postExec)
	if !postExec.IsError || !strings.Contains(postExec.Content[0].Text, string(contracts.ErrLeaseTokenInvalid)) {
		t.Fatalf("expected ERR_LEASE_TOKEN_INVALID after release, got %+v", postExec)
	}

	// 5. resume also stores token internally and strips lease_token from LLM output
	resResps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"resume","arguments":{"target":"slot-1","holder":"h1"}}}`,
	)
	b, _ = json.Marshal(resResps["6"].Result)
	var resCall mcpCallResult
	_ = json.Unmarshal(b, &resCall)
	if resCall.IsError || strings.Contains(resCall.Content[0].Text, "lease_token") || strings.Contains(resCall.Content[0].Text, "tok-resumed") {
		t.Fatalf("resume output must succeed and NOT expose lease_token, got %+v", resCall)
	}
	exec2Resps := runStdioSession(t, srv,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"slot_exec","arguments":{"slot_id":"slot-1","command":["pwd"]}}}`,
	)
	b, _ = json.Marshal(exec2Resps["7"].Result)
	var exec2Res mcpCallResult
	_ = json.Unmarshal(b, &exec2Res)
	if exec2Res.IsError || client.lastExec.LeaseToken != "tok-resumed" {
		t.Fatalf("expected resumed session token injection, got res=%+v lastExec=%+v", exec2Res, client.lastExec)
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
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slot_write","arguments":{"target":"slot-team-a","path":"README.md","content":"pwn"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slot_edit","arguments":{"target":"slot-team-a","path":"README.md","expected_sha256":"abc","old_text":"a","new_text":"b"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"slot_put","arguments":{"target":"slot-team-a","path":"bin.dat","data_base64":"YWI="}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"slot_write","arguments":{"target":"slot-team-b","path":"README.md","content":"ok"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"slot_read","arguments":{"target":"slot-team-a","path":"README.md"}}}`,
	)

	for _, tc := range []struct {
		id   string
		name string
	}{
		{"1", "slot_write"},
		{"2", "slot_edit"},
		{"3", "slot_put"},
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
