package main

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/operator"
)

//go:embed instructions.md
var mcpInstructions string

type serverConfig struct {
	ReadOnly      bool
	HolderPrefix  string
	SocketPath    string
	Transport     string
	Container     string
	SSHTarget     string
	SSHOpts       []string
	RemoteSocket  string
	WorkspaceRoot string
}

type stringListFlag []string

func (s *stringListFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringListFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

type mcpContentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpCallResult struct {
	Content []mcpContentItem `json:"content"`
	IsError bool             `json:"isError,omitempty"`
}

type mcpServer struct {
	cfg         serverConfig
	client      contracts.EngineClient
	tools       []mcpTool
	roSet       map[string]bool
	rwSet       map[string]bool
	leaseMu     sync.Mutex
	leaseTokens map[string]string
}

func newMCPServer(cfg serverConfig, client contracts.EngineClient) *mcpServer {
	s := &mcpServer{
		cfg:         cfg,
		client:      client,
		roSet:       map[string]bool{},
		rwSet:       map[string]bool{},
		leaseTokens: map[string]string{},
	}
	all := buildTools()
	for _, entry := range all {
		if entry.ro {
			s.roSet[entry.tool.Name] = true
		}
		s.rwSet[entry.tool.Name] = true
		if !cfg.ReadOnly || entry.ro {
			s.tools = append(s.tools, entry.tool)
		}
	}
	return s
}

func main() {
	roFlag := flag.Bool("ro", false, "expose only read-only inspection and diagnostic tools")
	rwFlag := flag.Bool("rw", true, "expose read-write orchestration tools (default)")
	holderPrefixFlag := flag.String("holder-prefix", "", "enforce hierarchical holder ownership prefix")
	defaultSock := os.Getenv("DEVCONTAINER_ORCHESTRATOR_SOCKET")
	if defaultSock == "" {
		defaultSock = operator.DefaultSocketPath
	}
	socketFlag := flag.String("socket", defaultSock, "path to devcontainer-orchestrator Unix domain socket")
	transportFlag := flag.String("transport", string(operator.TransportUnix), "IPC transport: unix, docker, wsl, or ssh")
	defaultContainer := strings.TrimSpace(os.Getenv("DEVCONTAINER_ORCHESTRATOR_CONTAINER"))
	if defaultContainer == "" {
		defaultContainer = "devcontainer-orchestrator"
	}
	containerFlag := flag.String("container", defaultContainer, "daemon container name for docker, wsl, or ssh transports")
	sshTargetFlag := flag.String("ssh-target", "", "SSH destination (user@host) for --transport ssh")
	var sshOptsFlag stringListFlag
	flag.Var(&sshOptsFlag, "ssh-opt", "additional SSH option argument (repeatable)")
	remoteSocketFlag := flag.String("remote-socket", "", "daemon Unix socket path inside remote/container host")
	defaultWSRoot, _ := os.Getwd()
	wsRootFlag := flag.String("workspace-root", defaultWSRoot, "host workspace root for resolving local .devcontainer/ configurations")
	flag.Parse()

	readOnly := *roFlag
	if *roFlag {
		readOnly = true
	} else if !*rwFlag {
		readOnly = true
	}

	cfg := serverConfig{
		ReadOnly:      readOnly,
		HolderPrefix:  strings.Trim(strings.TrimSpace(*holderPrefixFlag), "/"),
		SocketPath:    *socketFlag,
		Transport:     strings.TrimSpace(*transportFlag),
		Container:     strings.TrimSpace(*containerFlag),
		SSHTarget:     strings.TrimSpace(*sshTargetFlag),
		SSHOpts:       append([]string(nil), sshOptsFlag...),
		RemoteSocket:  strings.TrimSpace(*remoteSocketFlag),
		WorkspaceRoot: strings.TrimSpace(*wsRootFlag),
	}
	client, err := buildMCPClient(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent-devcontainers-orchestrator-mcp config error: %v\n", err)
		os.Exit(1)
	}
	srv := newMCPServer(cfg, client)
	if err := srv.serveStdio(context.Background(), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "agent-devcontainers-orchestrator-mcp error: %v\n", err)
		os.Exit(1)
	}
}

func buildMCPClient(cfg serverConfig) (contracts.EngineClient, error) {
	transport := operator.TransportMode(strings.ToLower(strings.TrimSpace(cfg.Transport)))
	if transport == "" || transport == operator.TransportUnix {
		return operator.NewIPCClient(cfg.SocketPath), nil
	}
	sock := strings.TrimSpace(cfg.RemoteSocket)
	if sock == "" {
		sock = strings.TrimSpace(cfg.SocketPath)
	}
	container := strings.TrimSpace(cfg.Container)
	if container == "" {
		container = "devcontainer-orchestrator"
	}
	return operator.NewStdioProxyClient(operator.StdioProxyConfig{
		Transport:  transport,
		SocketPath: sock,
		Container:  container,
		SSHTarget:  cfg.SSHTarget,
		SSHOpts:    append([]string(nil), cfg.SSHOpts...),
	})
}

func (s *mcpServer) serveStdio(parentCtx context.Context, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	var writeMu sync.Mutex
	writeResp := func(resp jsonRPCResponse) {
		b, err := json.Marshal(resp)
		if err != nil {
			return
		}
		b = append(b, '\n')
		writeMu.Lock()
		_, _ = out.Write(b)
		writeMu.Unlock()
	}

	var wg sync.WaitGroup
	reader := bufio.NewReader(in)
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			var req jsonRPCRequest
			if uErr := json.Unmarshal([]byte(trimmed), &req); uErr != nil {
				writeResp(jsonRPCResponse{
					JSONRPC: "2.0",
					ID:      json.RawMessage("null"),
					Error:   &jsonRPCError{Code: -32700, Message: "parse error: " + uErr.Error()},
				})
			} else if len(req.ID) == 0 || string(req.ID) == "null" {
				// JSON-RPC 2.0 notification: no response emitted.
				if req.Method == "notifications/cancelled" {
					// Could cancel specific request ID if needed; stdio EOF cancels all.
				}
			} else {
				wg.Add(1)
				go func(r jsonRPCRequest) {
					defer wg.Done()
					resp := s.handleRequest(ctx, r)
					writeResp(resp)
				}(req)
			}
		}
		if err != nil {
			if err == io.EOF {
				// Caller Lifeline: cancel all in-flight RPCs immediately when stdio closes.
				cancel()
				break
			}
			cancel()
			wg.Wait()
			return err
		}
	}
	wg.Wait()
	return nil
}

func (s *mcpServer) handleRequest(ctx context.Context, req jsonRPCRequest) jsonRPCResponse {
	resp := jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
	}

	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": "2024-11-05",
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    "agent-devcontainers-orchestrator-mcp",
				"version": "1.0.0",
			},
			"instructions": strings.TrimSpace(mcpInstructions),
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{
			"tools": s.tools,
		}
	case "tools/call":
		var params mcpCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			resp.Error = &jsonRPCError{Code: -32602, Message: "invalid tools/call params: " + err.Error()}
			return resp
		}
		resp.Result = s.callTool(ctx, params.Name, params.Arguments)
	default:
		resp.Error = &jsonRPCError{Code: -32601, Message: fmt.Sprintf("method %q not found", req.Method)}
	}
	return resp
}

func (s *mcpServer) callTool(ctx context.Context, name string, rawArgs json.RawMessage) mcpCallResult {
	if !s.rwSet[name] {
		return toolErrResult(contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("unknown MCP tool %q", name)).
			WithHint("Call tools/list to inspect available tools."))
	}
	if s.cfg.ReadOnly && !s.roSet[name] {
		return toolErrResult(contracts.NewError(contracts.ErrHolderForbidden, fmt.Sprintf("tool %q is disabled in --ro mode", name)).
			WithHint("Use read-only tools (slot_read, slot_grep, slot_glob, slot_diff, slot_status, doctor) or restart agent-devcontainers-orchestrator-mcp with --rw."))
	}
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage("{}")
	}

	switch name {
	case "slot_read":
		return s.callSlotFS(ctx, contracts.FSOpRead, rawArgs)
	case "slot_grep":
		return s.callSlotFS(ctx, contracts.FSOpGrep, rawArgs)
	case "slot_glob":
		return s.callSlotFS(ctx, contracts.FSOpGlob, rawArgs)
	case "slot_diff":
		return s.callSlotFS(ctx, contracts.FSOpDiff, rawArgs)
	case "slot_write":
		return s.callSlotFS(ctx, contracts.FSOpWrite, rawArgs)
	case "slot_edit":
		return s.callSlotFS(ctx, contracts.FSOpEdit, rawArgs)
	case "slot_put":
		return s.callSlotFS(ctx, contracts.FSOpPut, rawArgs)
	case "slot_get":
		return s.callSlotFS(ctx, contracts.FSOpGet, rawArgs)
	case "slot_status":
		var req contracts.StatusRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.PoolStatusV1
		if err := s.client.Call(ctx, contracts.MethodStatus, req, &out); err != nil {
			return toolErrResult(err)
		}
		b, err := json.MarshalIndent(projectSlotStatusForAgent(out), "", "  ")
		if err != nil {
			return toolErrResult(err)
		}
		return mcpCallResult{
			Content: []mcpContentItem{{Type: "text", Text: string(b)}},
		}
	case "doctor":
		var req contracts.DoctorRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.DoctorResponse
		return s.ipcCallJSON(ctx, contracts.MethodDoctor, req, &out)
	case "init":
		var req contracts.InitRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.InitResponse
		return s.ipcCallJSON(ctx, contracts.MethodInit, req, &out)
	case "project_create":
		var req contracts.ProjectCreateRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		if s.cfg.HolderPrefix != "" {
			req.Holder = applyHolderPrefix(s.cfg.HolderPrefix, req.Holder)
		}
		var out contracts.ProjectCreateResponse
		return s.ipcCallJSON(ctx, contracts.MethodProjectCreate, req, &out)
	case "project_clone":
		var req contracts.ProjectCloneRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.ProjectCloneResponse
		return s.ipcCallJSON(ctx, contracts.MethodProjectClone, req, &out)
	case "project_sync":
		var req contracts.ProjectSyncRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.ProjectSyncResponse
		return s.ipcCallJSON(ctx, contracts.MethodProjectSync, req, &out)
	case "set_remote":
		var req contracts.SetRemoteRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.SetRemoteResponse
		return s.ipcCallJSON(ctx, contracts.MethodSetRemote, req, &out)
	case "acquire":
		var req contracts.AcquireRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var err error
		req, err = prepareAcquireRequest(req, s.cfg.WorkspaceRoot)
		if err != nil {
			return toolErrResult(err)
		}
		if s.cfg.HolderPrefix != "" {
			req.Holder = applyHolderPrefix(s.cfg.HolderPrefix, req.Holder)
		}
		var out contracts.AcquireResponse
		if err := s.client.Call(ctx, contracts.MethodAcquire, req, &out); err != nil {
			return toolErrResult(err)
		}
		if out.SlotID != "" && out.LeaseToken != "" {
			s.setLeaseToken(out.SlotID, out.LeaseToken)
		}
		return s.marshalRedactedLeaseResponse(out)
	case "resume":
		var req contracts.ResumeRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		if s.cfg.HolderPrefix != "" {
			if err := s.verifyTargetSlotOwnershipIfLive(ctx, req.Target); err != nil {
				return toolErrResult(err)
			}
			req.Holder = applyHolderPrefix(s.cfg.HolderPrefix, req.Holder)
		}
		var out contracts.ResumeResponse
		if err := s.client.Call(ctx, contracts.MethodResume, req, &out); err != nil {
			return toolErrResult(err)
		}
		if out.SlotID != "" && out.LeaseToken != "" {
			s.setLeaseToken(out.SlotID, out.LeaseToken)
		}
		return s.marshalRedactedLeaseResponse(out)
	case "park":
		var req contracts.ParkRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		if s.cfg.HolderPrefix != "" {
			owner, err := s.verifySlotOwnership(ctx, req.SlotID)
			if err != nil {
				return toolErrResult(err)
			}
			if req.Holder == "" {
				req.Holder = owner
			} else {
				req.Holder = applyHolderPrefix(s.cfg.HolderPrefix, req.Holder)
			}
		}
		var out contracts.ParkResponse
		return s.ipcCallJSON(ctx, contracts.MethodPark, req, &out)
	case "release":
		var req contracts.ReleaseRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		if s.cfg.HolderPrefix != "" {
			owner, err := s.verifySlotOwnership(ctx, req.SlotID)
			if err != nil {
				return toolErrResult(err)
			}
			if req.Holder == "" {
				req.Holder = owner
			} else {
				req.Holder = applyHolderPrefix(s.cfg.HolderPrefix, req.Holder)
			}
		}
		var out contracts.ReleaseResponse
		if err := s.client.Call(ctx, contracts.MethodRelease, req, &out); err != nil {
			return toolErrResult(err)
		}
		s.deleteLeaseToken(req.SlotID)
		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return toolErrResult(err)
		}
		return mcpCallResult{
			Content: []mcpContentItem{{Type: "text", Text: string(b)}},
		}
	case "slot_exec":
		var req contracts.ExecRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		if s.cfg.HolderPrefix != "" {
			if _, err := s.verifySlotOwnership(ctx, req.SlotID); err != nil {
				return toolErrResult(err)
			}
		}
		tok, ok := s.getLeaseToken(req.SlotID)
		if !ok || tok == "" {
			return toolErrResult(contracts.NewError(contracts.ErrLeaseTokenInvalid,
				fmt.Sprintf("no lease token held in this MCP session for slot %q", req.SlotID)).
				WithHint("Call acquire or resume in this MCP session first so agent-devcontainers-orchestrator-mcp holds the slot lease token."))
		}
		req.LeaseToken = tok
		var out contracts.ExecResponse
		return s.ipcCallJSON(ctx, contracts.MethodExec, req, &out)
	case "rescue_inspect":
		var req contracts.RescueInspectRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.RescueInspectResponse
		return s.ipcCallJSON(ctx, contracts.MethodRescueInspect, req, &out)
	case "rescue_annotate":
		var req contracts.RescueAnnotateRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.RescueMetadata
		return s.ipcCallJSON(ctx, contracts.MethodRescueAnnotate, req, &out)
	case "rescue_purge":
		var req contracts.RescuePurgeRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out map[string]any
		return s.ipcCallJSON(ctx, contracts.MethodRescuePurge, req, &out)
	case "operator_pool":
		var req contracts.StatusRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.PoolStatusV1
		return s.ipcCallJSON(ctx, contracts.MethodOperatorPool, req, &out)
	case "operator_logs":
		var req contracts.OperatorLogsRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.LogsResponseV1
		return s.ipcCallJSON(ctx, contracts.MethodOperatorLogs, req, &out)
	case "operator_pause":
		var req contracts.OperatorPauseRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.PoolStatusV1
		return s.ipcCallJSON(ctx, contracts.MethodOperatorPause, req, &out)
	case "operator_quota":
		var req contracts.OperatorQuotaRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		method := contracts.MethodOperatorQuotaGet
		if strings.TrimSpace(req.HolderPrefix) != "" || req.MaxSlots != nil {
			method = contracts.MethodOperatorQuotaSet
		}
		var out contracts.QuotaResponseV1
		return s.ipcCallJSON(ctx, method, req, &out)
	case "operator_cache_prune":
		var req contracts.OperatorCachePruneRequest
		if err := json.Unmarshal(rawArgs, &req); err != nil {
			return invalidArgs(err)
		}
		var out contracts.CachePruneResponseV1
		return s.ipcCallJSON(ctx, contracts.MethodOperatorCachePrune, req, &out)
	default:
		return toolErrResult(contracts.NewError(contracts.ErrInvalidArgument, "unsupported tool "+name))
	}
}

func (s *mcpServer) callSlotFS(ctx context.Context, op contracts.FSOperation, rawArgs json.RawMessage) mcpCallResult {
	var req contracts.SlotFSRequest
	if err := json.Unmarshal(rawArgs, &req); err != nil {
		return invalidArgs(err)
	}
	req.Op = op
	if s.cfg.HolderPrefix != "" && isMutatingFSOp(op) && req.Target != "" && req.Target != "@main" {
		if _, err := s.verifySlotOwnership(ctx, req.Target); err != nil {
			return toolErrResult(err)
		}
	}
	var out contracts.SlotFSResponse
	return s.ipcCallJSON(ctx, contracts.MethodFS, req, &out)
}

func isMutatingFSOp(op contracts.FSOperation) bool {
	switch op {
	case contracts.FSOpWrite, contracts.FSOpEdit, contracts.FSOpPut:
		return true
	default:
		return false
	}
}

func (s *mcpServer) ipcCallJSON(ctx context.Context, method string, req any, resp any) mcpCallResult {
	if err := s.client.Call(ctx, method, req, resp); err != nil {
		return toolErrResult(err)
	}
	b, err := json.MarshalIndent(resp, "", "  ")
	if err != nil {
		return toolErrResult(err)
	}
	return mcpCallResult{
		Content: []mcpContentItem{{Type: "text", Text: string(b)}},
	}
}

func (s *mcpServer) setLeaseToken(slotID, token string) {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	s.leaseTokens[slotID] = token
}

func (s *mcpServer) getLeaseToken(slotID string) (string, bool) {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	tok, ok := s.leaseTokens[slotID]
	return tok, ok
}

func (s *mcpServer) deleteLeaseToken(slotID string) {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	delete(s.leaseTokens, slotID)
}

func (s *mcpServer) marshalRedactedLeaseResponse(v any) mcpCallResult {
	raw, err := json.Marshal(v)
	if err != nil {
		return toolErrResult(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return toolErrResult(err)
	}
	delete(m, "lease_token")
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return toolErrResult(err)
	}
	return mcpCallResult{
		Content: []mcpContentItem{{Type: "text", Text: string(b)}},
	}
}

type mcpSlotStatusResponse struct {
	Version  string                        `json:"version"`
	Paused   bool                          `json:"paused"`
	Slots    []mcpSlotStatusItem           `json:"slots"`
	Projects []contracts.ProjectTelemetryV1 `json:"projects"`
}

type mcpSlotStatusItem struct {
	SlotID         string                 `json:"slot_id"`
	ProjectKey     string                 `json:"project_key"`
	ProjectLabel   string                 `json:"project_label"`
	RepoRoot       string                 `json:"repo_root,omitempty"`
	State          contracts.SlotState    `json:"state"`
	Holder         string                 `json:"holder,omitempty"`
	SessionSHA256  string                 `json:"session_sha256,omitempty"`
	Ephemeral      bool                   `json:"ephemeral"`
	CreatedAt      time.Time              `json:"created_at"`
	LastActivityAt time.Time              `json:"last_activity_at"`
	LeaseAgeSec    int64                  `json:"lease_age_sec"`
	Branch         string                 `json:"branch,omitempty"`
	Branches       map[string]string      `json:"branches,omitempty"`
	ForwardPorts   map[string]string      `json:"forward_ports,omitempty"`
	AllowedHosts   []string               `json:"allowed_hosts,omitempty"`
	Repos          []contracts.RepoStatus `json:"repos,omitempty"`
}

// projectSlotStatusForAgent strips daemon-internal operator telemetry (RAM/CPU limits,
// exec queue depth, caches, cleaners, quotas) from slot_status so agents do not
// self-throttle slot counts against pool_limit_bytes. Operators inspect full
// PoolStatusV1 via operator_pool.
func projectSlotStatusForAgent(in contracts.PoolStatusV1) mcpSlotStatusResponse {
	slots := make([]mcpSlotStatusItem, 0, len(in.Slots))
	for _, sl := range in.Slots {
		slots = append(slots, mcpSlotStatusItem{
			SlotID:         sl.SlotID,
			ProjectKey:     sl.ProjectKey,
			ProjectLabel:   sl.ProjectLabel,
			RepoRoot:       sl.RepoRoot,
			State:          sl.State,
			Holder:         sl.Holder,
			SessionSHA256:  sl.SessionSHA256,
			Ephemeral:      sl.Ephemeral,
			CreatedAt:      sl.CreatedAt,
			LastActivityAt: sl.LastActivityAt,
			LeaseAgeSec:    sl.LeaseAgeSec,
			Branch:         sl.Branch,
			Branches:       sl.Branches,
			ForwardPorts:   sl.ForwardPorts,
			AllowedHosts:   sl.AllowedHosts,
			Repos:          sl.Repos,
		})
	}
	projects := in.Projects
	if projects == nil {
		projects = []contracts.ProjectTelemetryV1{}
	}
	return mcpSlotStatusResponse{
		Version:  in.Version,
		Paused:   in.Paused,
		Slots:    slots,
		Projects: projects,
	}
}

func (s *mcpServer) verifySlotOwnership(ctx context.Context, slotID string) (string, error) {
	if strings.TrimSpace(slotID) == "" {
		return "", contracts.NewError(contracts.ErrInvalidArgument, "slot_id is required")
	}
	var pool contracts.PoolStatusV1
	if err := s.client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{}, &pool); err != nil {
		return "", err
	}
	for _, sl := range pool.Slots {
		if sl.SlotID == slotID {
			if !holderMatchesPrefix(sl.Holder, s.cfg.HolderPrefix) {
				return "", contracts.NewError(contracts.ErrHolderForbidden,
					fmt.Sprintf("slot %q is owned by holder %q, outside --holder-prefix %q", slotID, sl.Holder, s.cfg.HolderPrefix)).
					WithHint("Only operate on slots owned by your holder prefix or acquire a new slot.")
			}
			return sl.Holder, nil
		}
	}
	return "", contracts.NewError(contracts.ErrSlotNotFound, fmt.Sprintf("slot %q was not found", slotID)).
		WithHint("Call slot_status to list live slots.")
}

func (s *mcpServer) verifyTargetSlotOwnershipIfLive(ctx context.Context, target string) error {
	if strings.TrimSpace(target) == "" {
		return nil
	}
	var pool contracts.PoolStatusV1
	if err := s.client.Call(ctx, contracts.MethodStatus, contracts.StatusRequest{}, &pool); err != nil {
		return err
	}
	for _, sl := range pool.Slots {
		if sl.SlotID == target {
			if !holderMatchesPrefix(sl.Holder, s.cfg.HolderPrefix) {
				return contracts.NewError(contracts.ErrHolderForbidden,
					fmt.Sprintf("slot %q is owned by holder %q, outside --holder-prefix %q", target, sl.Holder, s.cfg.HolderPrefix)).
					WithHint("Acquire a new slot under your own holder prefix instead of resuming another holder's slot.")
			}
			return nil
		}
	}
	return nil
}

func applyHolderPrefix(prefix, holder string) string {
	p := strings.Trim(strings.TrimSpace(prefix), "/")
	h := strings.Trim(strings.TrimSpace(holder), "/")
	if p == "" {
		return h
	}
	if h == "" {
		return p
	}
	if h == p || strings.HasPrefix(h, p+"/") {
		return h
	}
	return p + "/" + h
}

func holderMatchesPrefix(holder, prefix string) bool {
	p := strings.Trim(strings.TrimSpace(prefix), "/")
	if p == "" {
		return true
	}
	return holder == p || strings.HasPrefix(holder, p+"/")
}

func invalidArgs(err error) mcpCallResult {
	return toolErrResult(contracts.WrapError(contracts.ErrInvalidArgument, "invalid tool arguments", err))
}

func toolErrResult(err error) mcpCallResult {
	if ee, ok := contracts.AsEngineError(err); ok {
		var b strings.Builder
		b.WriteString(ee.Error())
		if ee.Key != "" {
			b.WriteString("\nKey: " + ee.Key)
		}
		hint := ee.Hint
		if hint == "" {
			hint = contracts.DefaultHint(ee.Code)
		}
		if hint != "" {
			b.WriteString("\nHint: " + hint)
		}
		if ee.Retryable {
			b.WriteString("\nRetryable: true")
		}
		return mcpCallResult{
			IsError: true,
			Content: []mcpContentItem{{Type: "text", Text: b.String()}},
		}
	}
	return mcpCallResult{
		IsError: true,
		Content: []mcpContentItem{{Type: "text", Text: err.Error()}},
	}
}

type toolSpec struct {
	ro   bool
	tool mcpTool
}

func schemaObj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func intProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func strArrayProp(desc string) map[string]any {
	return map[string]any{
		"type":        "array",
		"items":       map[string]any{"type": "string"},
		"description": desc,
	}
}

func buildTools() []toolSpec {
	return []toolSpec{
		{
			ro: true,
			tool: mcpTool{
				Name:        "slot_read",
				Description: "Read a file or line slice from an active slot or @main via a --network none helper container. Auto-clones/fetches owner/repo on @main. Returns full-file sha256 for CAS edits with slot_edit.",
				InputSchema: schemaObj(map[string]any{
					"target":     strProp("Active slot_id or '@main' for read-only default branch inspection"),
					"project":    strProp("Project identifier: owner/repo slug (auto-cloned on @main), client path, sticky label, or 8-hex project_key (required when target is '@main')"),
					"path":       strProp("Relative file path inside /workspaces"),
					"start_line": intProp("Optional 1-based start line"),
					"end_line":   intProp("Optional 1-based inclusive end line"),
					"max_bytes":  intProp("Optional maximum bytes to return"),
				}, "target", "path"),
			},
		},
		{
			ro: true,
			tool: mcpTool{
				Name:        "slot_grep",
				Description: "Search text files in an active slot or @main using a Go regular expression, skipping .git directories and binary files.",
				InputSchema: schemaObj(map[string]any{
					"target":  strProp("Active slot_id or '@main'"),
					"project": strProp("Project identifier: owner/repo slug (auto-cloned on @main), client path, sticky label, or 8-hex project_key (required when target is '@main')"),
					"pattern": strProp("Go regular expression pattern"),
					"subdir":  strProp("Optional relative subdirectory to search"),
					"path":    strProp("Optional relative path filter"),
				}, "target", "pattern"),
			},
		},
		{
			ro: true,
			tool: mcpTool{
				Name:        "slot_glob",
				Description: "Find files matching a glob pattern (supports '**') inside an active slot or @main.",
				InputSchema: schemaObj(map[string]any{
					"target":  strProp("Active slot_id or '@main'"),
					"project": strProp("Project identifier: owner/repo slug (auto-cloned on @main), client path, sticky label, or 8-hex project_key (required when target is '@main')"),
					"pattern": strProp("Glob pattern such as '**/*.go'"),
					"subdir":  strProp("Optional relative subdirectory"),
				}, "target", "pattern"),
			},
		},
		{
			ro: true,
			tool: mcpTool{
				Name:        "slot_diff",
				Description: "Run safe git diff inside an active slot or @main, optionally scoped to a sub-repository directory.",
				InputSchema: schemaObj(map[string]any{
					"target":    strProp("Active slot_id or '@main'"),
					"project":   strProp("Project identifier: owner/repo slug (auto-cloned on @main), client path, sticky label, or 8-hex project_key (required when target is '@main')"),
					"subdir":    strProp("Optional relative repository subdirectory"),
					"max_bytes": intProp("Optional maximum diff output bytes"),
				}, "target"),
			},
		},
		{
			ro: true,
			tool: mcpTool{
				Name:        "slot_status",
				Description: "Return versioned v1 JSON slot and project status including states, holders, port mappings, allowed hosts, and Git repo cleanliness.",
				InputSchema: schemaObj(map[string]any{
					"project": strProp("Optional project filter: owner/repo slug, client path, sticky label, or 8-hex project_key"),
				}),
			},
		},
		{
			ro: true,
			tool: mcpTool{
				Name:        "doctor",
				Description: "Check Docker socket, cgroups v2, STATE_DIR/PROJECTS_ROOT, identity profiles, optional 0600 auth file overrides, config security validation, and optional live forge token check.",
				InputSchema: schemaObj(map[string]any{
					"project": strProp("Optional project identifier: owner/repo slug, client path, sticky label, or 8-hex project_key"),
					"live":    boolProp("Verify forge credentials against remote API"),
				}),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "init",
				Description: "Generate .devcontainer/agent-devcontainer/ templates (.gitignore, devcontainer.json, README.md, AGENTS.md) without modifying existing team files.",
				InputSchema: schemaObj(map[string]any{
					"project": strProp("Project identifier: owner/repo slug (auto-cloned when missing), client path, sticky label, or 8-hex project_key"),
					"force":   boolProp("Overwrite existing files inside .devcontainer/agent-devcontainer/"),
				}, "project"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "project_create",
				Description: "Create a fresh git init -b main repository under the daemon project root and initialize .devcontainer/agent-devcontainer/ templates.",
				InputSchema: schemaObj(map[string]any{
					"name":   strProp("Project directory name"),
					"holder": strProp("Optional holder identifier"),
				}, "name"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "project_clone",
				Description: "Clone or refresh a repository (owner/repo slug or HTTPS/SSH remote URL) into the daemon's managed project cache using configured identity profiles.",
				InputSchema: schemaObj(map[string]any{
					"repo": strProp("Repository slug (owner/repo) or HTTPS/SSH remote URL"),
				}, "repo"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "project_sync",
				Description: "Import a file map or tar.gz base64 archive into the daemon project root, stripping .env, *.pem, *.key, and .git/ before initializing git main.",
				InputSchema: schemaObj(map[string]any{
					"name":           strProp("Target project name"),
					"files":          map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Map of relative path to UTF-8 file contents"},
					"archive_base64": strProp("Base64-encoded tar.gz archive"),
					"remote_url":     strProp("Optional origin remote URL"),
				}, "name"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "set_remote",
				Description: "Bind or update the origin remote URL on an existing project repository.",
				InputSchema: schemaObj(map[string]any{
					"project":    strProp("Project identifier: owner/repo slug, client path, sticky label, or 8-hex project_key"),
					"remote_url": strProp("Git origin remote URL"),
				}, "project", "remote_url"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "acquire",
				Description: "Acquire or create an isolated active slot. agent-devcontainers-orchestrator-mcp holds lease_token internally for the stdio session. Auto-clones owner/repo projects, transfers local .devcontainer/ configs when present, and supports inline_json sandboxes.",
				InputSchema: schemaObj(map[string]any{
					"project":     strProp("Project identifier: owner/repo slug (auto-cloned when missing), client path, sticky label, or 8-hex project_key (optional with inline_json)"),
					"holder":      strProp("Holder identifier (prefixed automatically if --holder-prefix is set)"),
					"session_id":  strProp("Optional session ID stored as sha256"),
					"slot_id":     strProp("Optional specific slot ID to acquire or reuse"),
					"ephemeral":   boolProp("Use 15m idle limit and skip rescue archive on release/reap"),
					"wait":        boolProp("Wait on holder quota notification channel until timeout_sec"),
					"timeout_sec": intProp("Maximum seconds to wait when wait=true"),
					"fresh_db":    boolProp("Reset customizations.agentDevcontainer.dataVolumes"),
					"refresh":     boolProp("Rebuild image with --build-no-cache"),
					"allow_hosts": strArrayProp("Extra egress domains allowed for this lease only"),
					"inline_json": strProp("Raw devcontainer.json string for standalone ephemeral sandbox or combined with project"),
					"config_source": map[string]any{
						"type":        "string",
						"enum":        []string{"auto", "local", "remote"},
						"description": "Configuration source: 'auto' (default: local .devcontainer/, else remote), 'local', or 'remote' (use only to ignore local .devcontainer/ edits explicitly)",
					},
					"devcontainer_files": map[string]any{
						"type":                 "object",
						"additionalProperties": map[string]any{"type": "string"},
						"description":          "Optional map of relative .devcontainer/ file paths to UTF-8 contents (auto-populated from local .devcontainer/ when omitted unless config_source is 'remote')",
					},
				}, "holder"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "resume",
				Description: "Resume an existing live/parked slot, restore a rescue archive safely, or check out a remote branch into a fresh slot. agent-devcontainers-orchestrator-mcp holds lease_token internally for the stdio session.",
				InputSchema: schemaObj(map[string]any{
					"target":      strProp("Slot ID, rescue archive ID, or branch name"),
					"project":     strProp("Project identifier: owner/repo slug, client path, sticky label, or 8-hex project_key"),
					"holder":      strProp("Holder identifier"),
					"session_id":  strProp("Optional session ID"),
					"allow_hosts": strArrayProp("Extra egress domains allowed for this lease"),
				}, "target", "holder"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "park",
				Description: "Suspend an active slot while preserving its workspace volume and lease ownership.",
				InputSchema: schemaObj(map[string]any{
					"slot_id": strProp("Slot ID to park"),
					"holder":  strProp("Owning holder identifier"),
					"reason":  strProp("Optional reason for parking"),
				}, "slot_id", "holder"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "release",
				Description: "Release a slot after verifying clean working trees and commit delivery across rw repos (or pass discard=true to drop changes).",
				InputSchema: schemaObj(map[string]any{
					"slot_id": strProp("Slot ID to release"),
					"holder":  strProp("Owning holder identifier"),
					"discard": boolProp("Discard uncommitted or unpushed changes instead of blocking"),
				}, "slot_id", "holder"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "slot_write",
				Description: "Create or overwrite a UTF-8 file inside an active slot volume. Allows .devcontainer/ and .env; blocks @main, .git/, and ro sub-repos.",
				InputSchema: schemaObj(map[string]any{
					"target":  strProp("Active slot_id"),
					"path":    strProp("Relative file path inside /workspaces"),
					"content": strProp("Full file contents"),
				}, "target", "path", "content"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "slot_edit",
				Description: "Perform a compare-and-swap text replacement inside an active slot using expected_sha256 returned by slot_read.",
				InputSchema: schemaObj(map[string]any{
					"target":          strProp("Active slot_id"),
					"path":            strProp("Relative file path inside /workspaces"),
					"expected_sha256": strProp("SHA-256 hex digest from slot_read"),
					"old_text":        strProp("Exact unique text block to replace"),
					"new_text":        strProp("Replacement text"),
				}, "target", "path", "expected_sha256", "old_text", "new_text"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "slot_put",
				Description: "Write binary or large file contents (base64) into an active slot volume.",
				InputSchema: schemaObj(map[string]any{
					"target":      strProp("Active slot_id"),
					"path":        strProp("Relative file path inside /workspaces"),
					"data_base64": strProp("Base64-encoded file bytes"),
					"max_bytes":   intProp("Optional payload size cap"),
				}, "target", "path", "data_base64"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "slot_get",
				Description: "Read binary or large file contents (base64) from an active slot or @main.",
				InputSchema: schemaObj(map[string]any{
					"target":    strProp("Active slot_id or '@main'"),
					"project":   strProp("Project identifier: owner/repo slug, client path, sticky label, or 8-hex project_key (required for @main)"),
					"path":      strProp("Relative file path inside /workspaces"),
					"max_bytes": intProp("Optional byte cap"),
				}, "target", "path"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "slot_exec",
				Description: "Run a command inside an active slot. Uses the lease_token held internally by agent-devcontainers-orchestrator-mcp for this stdio session; forge tokens are never injected.",
				InputSchema: schemaObj(map[string]any{
					"slot_id":     strProp("Active slot_id"),
					"cwd":         strProp("Optional relative working directory inside /workspaces"),
					"command":     strArrayProp("Command and arguments to execute"),
					"env":         map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Optional non-secret environment overrides"},
					"timeout_sec": intProp("Optional command timeout in seconds"),
				}, "slot_id", "command"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "rescue_inspect",
				Description: "Inspect a rescue archive's metadata, new file list, and git patch for external review.",
				InputSchema: schemaObj(map[string]any{
					"archive_id": strProp("Rescue archive ID"),
				}, "archive_id"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "rescue_annotate",
				Description: "Attach an operator or external review note to a rescue archive.",
				InputSchema: schemaObj(map[string]any{
					"archive_id": strProp("Rescue archive ID"),
					"author":     strProp("Optional annotation author"),
					"note":       strProp("Annotation text"),
				}, "archive_id", "note"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "rescue_purge",
				Description: "Delete a rescue archive after review or verified delivery.",
				InputSchema: schemaObj(map[string]any{
					"archive_id": strProp("Rescue archive ID"),
					"force":      boolProp("Force deletion even if delivery is unverified"),
				}, "archive_id"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "operator_pool",
				Description: "Return versioned v1 pool telemetry snapshot for operators and dashboards.",
				InputSchema: schemaObj(map[string]any{
					"project": strProp("Optional project filter: owner/repo slug, client path, sticky label, or 8-hex project_key"),
				}),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "operator_logs",
				Description: "Fetch recent container logs for a slot or its gateway sidecar.",
				InputSchema: schemaObj(map[string]any{
					"slot_id": strProp("Target slot ID"),
					"service": strProp("Optional service name (e.g. 'gateway')"),
					"tail":    intProp("Number of trailing lines (default 200)"),
				}, "slot_id"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "operator_pause",
				Description: "Pause or resume new acquire requests globally while keeping active slots running.",
				InputSchema: schemaObj(map[string]any{
					"paused": boolProp("Set true to pause new acquires, false to resume"),
				}, "paused"),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "operator_quota",
				Description: "Get or set hierarchical holder slot quotas (0 pauses a holder subtree).",
				InputSchema: schemaObj(map[string]any{
					"holder_prefix": strProp("Holder prefix to update (omit to list quotas)"),
					"max_slots":     intProp("Maximum concurrent slots for holder_prefix (0 pauses)"),
				}),
			},
		},
		{
			ro: false,
			tool: mcpTool{
				Name:        "operator_cache_prune",
				Description: "Trigger shared cache volume and BuildKit LRU pruning asynchronously or wait for completion.",
				InputSchema: schemaObj(map[string]any{
					"wait": boolProp("Wait for pruning to finish and return reclaimed_bytes"),
				}),
			},
		},
	}
}