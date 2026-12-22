package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/clientcfg"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/corectl"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/selfupdate"
)

func TestADOVersionSubcommand(t *testing.T) {
	orig := version
	version = "v2.3.4"
	t.Cleanup(func() { version = orig })

	t.Run("plain", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{"version"}, nil, strings.NewReader(""), &stdout, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("runADO version failed: code=%d err=%v stderr=%s", code, err, stderr.String())
		}
		if !strings.Contains(stdout.String(), "v2.3.4") {
			t.Fatalf("expected version output to contain v2.3.4, got %q", stdout.String())
		}
	})

	t.Run("json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code, err := runADO(context.Background(), []string{"version", "--json"}, nil, strings.NewReader(""), &stdout, &stderr)
		if err != nil || code != 0 {
			t.Fatalf("runADO version --json failed: code=%d err=%v stderr=%s", code, err, stderr.String())
		}
		var got struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal version json %q: %v", stdout.String(), err)
		}
		if got.Version != "v2.3.4" {
			t.Fatalf("got version %q, want %q", got.Version, "v2.3.4")
		}
	})
}

func newUpgradeTestServer(t *testing.T, ver string, body []byte) (*httptest.Server, string, string) {
	t.Helper()
	asset, err := selfupdate.AssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatalf("AssetName: %v", err)
	}
	sum := sha256.Sum256(body)
	sumHex := hex.EncodeToString(sum[:])
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + ver + "/SHA256SUMS":
			_, _ = fmt.Fprintf(w, "%s  %s\n", sumHex, asset)
		case "/" + ver + "/" + asset:
			_, _ = w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, asset, sumHex
}

func TestADOUpgradeWithoutDaemonClient(t *testing.T) {
	payload := []byte("#!/bin/sh\necho upgraded-cli\n")
	srv, asset, sumHex := newUpgradeTestServer(t, "v1.5.0", payload)

	dir := t.TempDir()
	target := filepath.Join(dir, "ado")
	if err := os.WriteFile(target, []byte("old-cli"), 0o755); err != nil {
		t.Fatalf("write target: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code, err := runADO(context.Background(), []string{
		"upgrade",
		"--version", "v1.5.0",
		"--download-base-url", srv.URL,
		"--target", target,
		"--json",
	}, nil, strings.NewReader(""), &stdout, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("runADO upgrade failed: code=%d err=%v stderr=%s", code, err, stderr.String())
	}

	var got struct {
		Version    string `json:"version"`
		Asset      string `json:"asset"`
		TargetPath string `json:"target_path"`
		SHA256     string `json:"sha256"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal upgrade json %q: %v", stdout.String(), err)
	}
	if got.Version != "v1.5.0" || got.Asset != asset || got.TargetPath != target || got.SHA256 != sumHex {
		t.Fatalf("unexpected upgrade result: %+v", got)
	}

	updated, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(updated) != string(payload) {
		t.Fatalf("target content = %q, want %q", string(updated), string(payload))
	}
}

func TestADOUpgradeWithCoreFlagCallsCoreUpdate(t *testing.T) {
	payload := []byte("#!/bin/sh\necho upgraded-with-core\n")
	srv, _, _ := newUpgradeTestServer(t, "v1.6.0", payload)

	dir := t.TempDir()
	target := filepath.Join(dir, "ado")
	if err := os.WriteFile(target, []byte("old-cli"), 0o755); err != nil {
		t.Fatalf("write target: %v", err)
	}

	origRunner := coreUpdateRunner
	t.Cleanup(func() { coreUpdateRunner = origRunner })

	var called bool
	var gotAction corectl.Action
	var targetAtCoreCall []byte
	coreUpdateRunner = func(_ context.Context, _ clientcfg.Config, req corectl.Request, _ io.Reader, _, _ io.Writer) error {
		called = true
		gotAction = req.Action
		var err error
		targetAtCoreCall, err = os.ReadFile(target)
		return err
	}

	var stdout, stderr bytes.Buffer
	code, err := runADO(context.Background(), []string{
		"upgrade",
		"--version", "v1.6.0",
		"--download-base-url", srv.URL,
		"--target", target,
		"--core",
		"--json",
	}, nil, strings.NewReader(""), &stdout, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("runADO upgrade --core failed: code=%d err=%v stderr=%s", code, err, stderr.String())
	}
	if !called {
		t.Fatalf("expected coreUpdateRunner to be called when --core is set")
	}
	if gotAction != corectl.ActionUpdate {
		t.Fatalf("coreUpdateRunner action = %q, want %q", gotAction, corectl.ActionUpdate)
	}
	if string(targetAtCoreCall) != string(payload) {
		t.Fatalf("expected binary to be replaced before core update; saw %q", string(targetAtCoreCall))
	}
}
