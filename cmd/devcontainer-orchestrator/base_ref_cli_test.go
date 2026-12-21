package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

type recordingCLIClient struct {
	lastMethod string
	lastReq    any
}

func (c *recordingCLIClient) Call(_ context.Context, method string, req any, resp any) error {
	c.lastMethod = method
	c.lastReq = req
	if resp == nil {
		return nil
	}
	switch method {
	case contracts.MethodAcquire:
		raw, _ := json.Marshal(contracts.AcquireResponse{
			SlotID: "slot-1",
			Holder: "alice",
			State:  contracts.SlotStateActive,
		})
		return json.Unmarshal(raw, resp)
	case contracts.MethodFS:
		fsReq, _ := req.(contracts.SlotFSRequest)
		raw, _ := json.Marshal(contracts.SlotFSResponse{
			Target: fsReq.SlotID,
			Path:   fsReq.Path,
		})
		return json.Unmarshal(raw, resp)
	default:
		return nil
	}
}

func (c *recordingCLIClient) CallStream(_ context.Context, method string, req any, _, _ io.Writer) error {
	c.lastMethod = method
	c.lastReq = req
	return nil
}

func TestCLI_BaseRefAndRefFlagParity(t *testing.T) {
	ctx := context.Background()

	t.Run("acquire --base-ref forwards BaseRef", func(t *testing.T) {
		client := &recordingCLIClient{}
		var out, errOut bytes.Buffer
		code, err := runCLIWithClient(ctx, []string{
			"acquire",
			"--project", "owner/repo",
			"--holder", "alice",
			"--config-source", "remote",
			"--base-ref", "staging/feature-x",
			"--json",
		}, client, strings.NewReader(""), &out, &errOut)
		if err != nil || code != 0 {
			t.Fatalf("acquire --base-ref failed: code=%d err=%v stderr=%s", code, err, errOut.String())
		}
		if client.lastMethod != contracts.MethodAcquire {
			t.Fatalf("method = %q, want %q", client.lastMethod, contracts.MethodAcquire)
		}
		req, ok := client.lastReq.(contracts.AcquireRequest)
		if !ok {
			t.Fatalf("expected AcquireRequest, got %T", client.lastReq)
		}
		if req.BaseRef != "staging/feature-x" {
			t.Fatalf("AcquireRequest.BaseRef = %q, want %q", req.BaseRef, "staging/feature-x")
		}
	})

	fsCases := []struct {
		name string
		args []string
		op   contracts.FSOperation
	}{
		{
			name: "read --ref",
			args: []string{"read", "--slot", "@main", "--project", "owner/repo", "--path", "README.md", "--ref", "staging/feature-x", "--json"},
			op:   contracts.FSOpRead,
		},
		{
			name: "glob --ref",
			args: []string{"glob", "--slot", "@main", "--project", "owner/repo", "--pattern", "**/*.go", "--ref", "staging/feature-x", "--json"},
			op:   contracts.FSOpGlob,
		},
		{
			name: "grep --ref",
			args: []string{"grep", "--slot", "@main", "--project", "owner/repo", "--pattern", "needle", "--ref", "staging/feature-x", "--json"},
			op:   contracts.FSOpGrep,
		},
		{
			name: "diff --ref",
			args: []string{"diff", "--slot", "@main", "--project", "owner/repo", "--ref", "staging/feature-x", "--json"},
			op:   contracts.FSOpDiff,
		},
	}

	for _, tc := range fsCases {
		t.Run(tc.name, func(t *testing.T) {
			client := &recordingCLIClient{}
			var out, errOut bytes.Buffer
			code, err := runCLIWithClient(ctx, tc.args, client, strings.NewReader(""), &out, &errOut)
			if err != nil || code != 0 {
				t.Fatalf("%s failed: code=%d err=%v stderr=%s", tc.name, code, err, errOut.String())
			}
			if client.lastMethod != contracts.MethodFS {
				t.Fatalf("method = %q, want %q", client.lastMethod, contracts.MethodFS)
			}
			req, ok := client.lastReq.(contracts.SlotFSRequest)
			if !ok {
				t.Fatalf("expected SlotFSRequest, got %T", client.lastReq)
			}
			if req.Op != tc.op || req.SlotID != "@main" || req.Project != "owner/repo" || req.Ref != "staging/feature-x" {
				t.Fatalf("unexpected SlotFSRequest: %+v", req)
			}
		})
	}
}
