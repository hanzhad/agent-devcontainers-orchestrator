package mcpserver

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/agentapi"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

//go:embed instructions.md
var mcpInstructions string

type Options struct {
	ReadOnly                                               bool
	AllowDedicated                                         bool
	HolderPrefix, WorkspaceRoot, ServerName, ServerVersion string
}

type rpcReq struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   map[string]any  `json:"error,omitempty"`
}

type Server struct {
	opts   Options
	client contracts.EngineClient
	tools  []map[string]any
}

func New(opts Options, client contracts.EngineClient) *Server {
	opts.HolderPrefix = strings.Trim(strings.TrimSpace(opts.HolderPrefix), "/")
	opts.WorkspaceRoot = strings.TrimSpace(opts.WorkspaceRoot)
	if strings.TrimSpace(opts.ServerName) == "" {
		opts.ServerName = "ado"
	}
	if strings.TrimSpace(opts.ServerVersion) == "" {
		opts.ServerVersion = "1.0.0"
	}
	specs := agentapi.ActionsForMode(opts.ReadOnly)
	tools := make([]map[string]any, 0, len(specs))
	for _, spec := range specs {
		tools = append(tools, map[string]any{"name": spec.Name, "description": spec.Description, "inputSchema": spec.InputSchema()})
	}
	return &Server{opts: opts, client: client, tools: tools}
}

func (s *Server) ServeStdio(parentCtx context.Context, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	emit := func(r rpcResp) {
		if b, err := json.Marshal(r); err == nil {
			mu.Lock()
			_, _ = out.Write(append(b, '\n'))
			mu.Unlock()
		}
	}
	for br := bufio.NewReader(in); ; {
		line, err := br.ReadBytes('\n')
		if sLine := strings.TrimSpace(string(line)); sLine != "" {
			var req rpcReq
			if uErr := json.Unmarshal([]byte(sLine), &req); uErr != nil {
				emit(rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: map[string]any{"code": -32700, "message": "parse error: " + uErr.Error()}})
			} else if len(req.ID) > 0 && string(req.ID) != "null" {
				wg.Add(1)
				go func(rq rpcReq) { defer wg.Done(); emit(s.handle(ctx, rq)) }(req)
			}
		}
		if err != nil {
			if err == io.EOF {
				wg.Wait()
				cancel()
				return nil
			}
			cancel()
			wg.Wait()
			return err
		}
	}
}

func (s *Server) handle(ctx context.Context, req rpcReq) rpcResp {
	resp := rpcResp{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo":   map[string]any{"name": s.opts.ServerName, "version": s.opts.ServerVersion},
			"instructions": strings.TrimSpace(mcpInstructions),
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": s.tools}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments,omitempty"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = map[string]any{"code": -32602, "message": "invalid tools/call params: " + err.Error()}
			return resp
		}
		resp.Result = s.callTool(ctx, p.Name, p.Arguments)
	default:
		resp.Error = map[string]any{"code": -32601, "message": fmt.Sprintf("method %q not found", req.Method)}
	}
	return resp
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) map[string]any {
	res, err := agentapi.ExecuteWithOptions(ctx, s.client, name, rawArgs, agentapi.ExecOptions{
		ReadOnly: s.opts.ReadOnly, AllowDedicated: s.opts.AllowDedicated, HolderPrefix: s.opts.HolderPrefix, WorkspaceRoot: s.opts.WorkspaceRoot,
	})
	if err == nil {
		if b, mErr := json.MarshalIndent(res, "", "  "); mErr == nil {
			return map[string]any{"content": []map[string]string{{"type": "text", "text": string(b)}}}
		} else {
			err = mErr
		}
	}
	parts := []string{err.Error()}
	if ee, ok := contracts.AsEngineError(err); ok {
		parts = []string{ee.Error()}
		if ee.Key != "" {
			parts = append(parts, "Key: "+ee.Key)
		}
		if h := ee.Hint; h != "" {
			parts = append(parts, "Hint: "+h)
		} else if h := contracts.DefaultHint(ee.Code); h != "" {
			parts = append(parts, "Hint: "+h)
		}
		if ee.Retryable {
			parts = append(parts, "Retryable: true")
		}
	}
	return map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": strings.Join(parts, "\n")}}}
}
