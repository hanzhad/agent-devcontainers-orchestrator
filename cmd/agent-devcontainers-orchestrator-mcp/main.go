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

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/agentapi"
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
	cfg    serverConfig
	client contracts.EngineClient
	tools  []mcpTool
}

func newMCPServer(cfg serverConfig, client contracts.EngineClient) *mcpServer {
	specs := agentapi.ActionsForMode(cfg.ReadOnly)
	tools := make([]mcpTool, 0, len(specs))
	for _, spec := range specs {
		tools = append(tools, mcpTool{
			Name:        spec.Name,
			Description: spec.Description,
			InputSchema: spec.InputSchema(),
		})
	}
	return &mcpServer{
		cfg:    cfg,
		client: client,
		tools:  tools,
	}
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
	wsRootFlag := flag.String("workspace-root", defaultWSRoot, "host workspace root for resolving local .devcontainer/ configurations and profile.json")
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
	res, err := agentapi.ExecuteWithOptions(ctx, s.client, name, rawArgs, agentapi.ExecOptions{
		ReadOnly:      s.cfg.ReadOnly,
		HolderPrefix:  s.cfg.HolderPrefix,
		WorkspaceRoot: s.cfg.WorkspaceRoot,
	})
	if err != nil {
		return toolErrResult(err)
	}
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return toolErrResult(err)
	}
	return mcpCallResult{
		Content: []mcpContentItem{{Type: "text", Text: string(b)}},
	}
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
