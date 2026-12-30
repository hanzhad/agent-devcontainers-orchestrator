package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type recordedAPIReq struct {
	Method  string
	Path    string
	Query   string
	Body    string
	Headers http.Header
}

func newTestCLI(t *testing.T, apiURL string, gitFn func(args ...string) (string, error)) (*CLI, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cli := &CLI{
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: func(k string) string {
			if k == "ADO_GITHUB_API_URL" {
				return apiURL
			}
			return ""
		},
		GitRunner: gitFn,
	}
	return cli, &stdout, &stderr
}

func defaultMockGit(args ...string) (string, error) {
	joined := strings.Join(args, " ")
	switch joined {
	case "remote get-url origin":
		return "https://github.com/acme/app.git", nil
	case "rev-parse --abbrev-ref HEAD":
		return "feat/api-proxy", nil
	case "log -1 --pretty=%s":
		return "feat: auto-filled title", nil
	case "log -1 --pretty=%b":
		return "auto-filled body line", nil
	default:
		return "", nil
	}
}

func TestADOGH_PRLifecycleAndAPI(t *testing.T) {
	var mu sync.Mutex
	var recorded []recordedAPIReq
	userStatus := http.StatusOK

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		mu.Lock()
		recorded = append(recorded, recordedAPIReq{
			Method:  r.Method,
			Path:    r.URL.Path,
			Query:   r.URL.RawQuery,
			Body:    string(bodyBytes),
			Headers: r.Header.Clone(),
		})
		curUserStatus := userStatus
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/user":
			w.WriteHeader(curUserStatus)
			if curUserStatus == http.StatusOK {
				_, _ = io.WriteString(w, `{"login":"hanzhad-agent"}`)
			} else {
				_, _ = io.WriteString(w, `{"message":"Resource not accessible by integration"}`)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/api/repos/acme/app":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"default_branch":"main"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/repos/acme/app/pulls":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"number":77,"html_url":"https://github.com/acme/app/pull/77"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/repos/acme/app/pulls":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `[{"number":77,"title":"My PR","state":"open","draft":false,"html_url":"https://github.com/acme/app/pull/77","head":{"ref":"feat/api-proxy"},"base":{"ref":"main"},"user":{"login":"hanzhad-agent"}}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/repos/acme/app/pulls/77":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"number":77,"title":"My PR","body":"PR details","state":"open","draft":false,"html_url":"https://github.com/acme/app/pull/77","head":{"ref":"feat/api-proxy"},"base":{"ref":"main"},"user":{"login":"hanzhad-agent"}}`)
		case r.Method == http.MethodPatch && r.URL.Path == "/api/repos/acme/app/pulls/77":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"number":77,"html_url":"https://github.com/acme/app/pull/77"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/repos/acme/app/issues/77/comments":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"html_url":"https://github.com/acme/app/pull/77#issuecomment-1"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/repos/acme/app/issues/77/labels":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `[{"name":"bug"}]`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/repos/acme/app/issues/77/assignees":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/repos/acme/app/pulls/77/requested_reviewers":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"not found"}`)
		}
	}))
	defer srv.Close()

	apiURL := srv.URL + "/api"

	// 1. version
	cli, out, errBuf := newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"--version"}); code != 0 || !strings.Contains(out.String(), "ado-gh") {
		t.Fatalf("version failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 2. auth status (PAT /user 200)
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"auth", "status"}); code != 0 || !strings.Contains(out.String(), "hanzhad-agent") {
		t.Fatalf("auth status 200 failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	// 3. auth status (GitHub App /user 403 -> repo fallback 200)
	mu.Lock()
	userStatus = http.StatusForbidden
	mu.Unlock()
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"auth", "status"}); code != 0 || !strings.Contains(out.String(), "gateway-authenticated") {
		t.Fatalf("auth status 403 fallback failed: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}
	mu.Lock()
	userStatus = http.StatusOK
	mu.Unlock()

	// 4. pr create with --title/--body/--draft/--label/--assignee/--reviewer (auto-detects base & head)
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	code := cli.run([]string{"pr", "create", "--title", "Add gateway API", "--body", "Summary text", "--draft", "--label", "enhancement", "--assignee", "alice", "--reviewer", "bob"})
	if code != 0 {
		t.Fatalf("pr create failed: code=%d err=%q", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "https://github.com/acme/app/pull/77" {
		t.Fatalf("pr create stdout = %q, want PR URL", out.String())
	}

	// Verify POST payload had draft:true, base:"main", head:"feat/api-proxy".
	mu.Lock()
	var foundCreate bool
	for _, req := range recorded {
		if req.Method == http.MethodPost && req.Path == "/api/repos/acme/app/pulls" {
			foundCreate = true
			var payload map[string]any
			if err := json.Unmarshal([]byte(req.Body), &payload); err != nil {
				t.Fatalf("decode create payload: %v", err)
			}
			if payload["title"] != "Add gateway API" || payload["draft"] != true || payload["base"] != "main" || payload["head"] != "feat/api-proxy" {
				t.Fatalf("unexpected create payload: %#v", payload)
			}
		}
	}
	recorded = nil
	mu.Unlock()
	if !foundCreate {
		t.Fatal("expected POST /api/repos/acme/app/pulls")
	}

	// 5. pr create with --body-file and --fill
	bodyFile := filepath.Join(t.TempDir(), "pr-body.md")
	if err := os.WriteFile(bodyFile, []byte("Body from file"), 0o644); err != nil {
		t.Fatal(err)
	}
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"pr", "create", "--fill", "--body-file", bodyFile}); code != 0 {
		t.Fatalf("pr create --fill --body-file failed: code=%d err=%q", code, errBuf.String())
	}
	mu.Lock()
	for _, req := range recorded {
		if req.Method == http.MethodPost && req.Path == "/api/repos/acme/app/pulls" {
			var payload map[string]any
			_ = json.Unmarshal([]byte(req.Body), &payload)
			if payload["title"] != "feat: auto-filled title" || payload["body"] != "Body from file" {
				t.Fatalf("unexpected fill+body-file payload: %#v", payload)
			}
		}
	}
	recorded = nil
	mu.Unlock()

	// 6. pr list with --json and --jq
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"pr", "list", "--state", "open", "--json", "number,title,headRefName", "--jq", ".[0].title"}); code != 0 {
		t.Fatalf("pr list failed: code=%d err=%q", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "My PR" {
		t.Fatalf("pr list --jq output = %q, want 'My PR'", out.String())
	}

	// 7. pr view by number with --json and --jq
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"pr", "view", "77", "--json", "number,url,baseRefName", "--jq", ".url"}); code != 0 {
		t.Fatalf("pr view failed: code=%d err=%q", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "https://github.com/acme/app/pull/77" {
		t.Fatalf("pr view --jq output = %q", out.String())
	}

	// 8. pr edit
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"pr", "edit", "77", "--title", "Updated Title", "--add-label", "bug"}); code != 0 {
		t.Fatalf("pr edit failed: code=%d err=%q", code, errBuf.String())
	}

	// 9. pr comment
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"pr", "comment", "77", "--body", "Looks good"}); code != 0 {
		t.Fatalf("pr comment failed: code=%d err=%q", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "issuecomment-1") {
		t.Fatalf("pr comment stdout = %q", out.String())
	}

	// 10. pr ready & pr close
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"pr", "ready", "77"}); code != 0 {
		t.Fatalf("pr ready failed: code=%d err=%q", code, errBuf.String())
	}
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"pr", "close", "77"}); code != 0 {
		t.Fatalf("pr close failed: code=%d err=%q", code, errBuf.String())
	}

	// 11. pr merge is always rejected
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"pr", "merge", "77"}); code == 0 {
		t.Fatalf("expected pr merge to fail with non-zero exit code")
	}
	if !strings.Contains(errBuf.String(), "gate_merge") {
		t.Fatalf("expected gate_merge guidance in pr merge stderr, got %q", errBuf.String())
	}

	// 12. gh api POST with -f / -F / -H / --jq
	cli, out, errBuf = newTestCLI(t, apiURL, defaultMockGit)
	if code := cli.run([]string{"api", "/repos/:owner/:repo/pulls", "-X", "POST", "-f", "title=Via API", "-F", "draft=true", "-H", "X-Custom: ok", "--jq", ".number"}); code != 0 {
		t.Fatalf("gh api failed: code=%d err=%q", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "77" {
		t.Fatalf("gh api --jq output = %q, want '77'", out.String())
	}
}

func TestADOGH_AutoDetectGatewayFromGitConfig(t *testing.T) {
	cases := []struct {
		name      string
		gitConfig string
		wantURL   string
		wantErr   bool
	}{
		{
			name:      "token mode http gateway insteadOf",
			gitConfig: "user.name=agent\nurl.http://gateway-slot-99:3129/github/.insteadof=https://github.com/\n",
			wantURL:   "http://gateway-slot-99:3129/api",
		},
		{
			name:      "app mode ado:: prefix gateway insteadOf",
			gitConfig: "user.name=demo-app[bot]\nurl.ado::http://gateway-slot-42:3129/github/.insteadof=https://github.com/\n",
			wantURL:   "http://gateway-slot-42:3129/api",
		},
		{
			name:      "app mode uppercase ADO:: prefix gateway insteadOf",
			gitConfig: "url.ADO::http://gateway-slot-7a:3129/github/.insteadof=git@github.com:\n",
			wantURL:   "http://gateway-slot-7a:3129/api",
		},
		{
			name:      "non-gateway insteadOf rejected",
			gitConfig: "url.https://mirror.example.com/github/.insteadof=https://github.com/\n",
			wantErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli, _, _ := newTestCLI(t, "", func(args ...string) (string, error) {
				if strings.Join(args, " ") == "config --list" {
					return tc.gitConfig, nil
				}
				return "", nil
			})
			got, err := cli.resolveAPIBaseURL()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveAPIBaseURL succeeded with %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveAPIBaseURL failed: %v", err)
			}
			if got != tc.wantURL {
				t.Fatalf("resolveAPIBaseURL = %q, want %q", got, tc.wantURL)
			}
		})
	}
}

func TestADOGH_ParseOwnerRepoSlug_ADOPrefixBVA(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		wantOwner string
		wantRepo  string
		wantErr   bool
	}{
		{
			name:      "ado:: gateway github URL with .git",
			raw:       "ado::http://gateway-slot-7:3129/github/acme/demo-app.git",
			wantOwner: "acme",
			wantRepo:  "demo-app",
		},
		{
			name:      "uppercase ADO:: gateway github URL without .git",
			raw:       "ADO::http://gateway-slot-7:3129/github/acme/demo-app",
			wantOwner: "acme",
			wantRepo:  "demo-app",
		},
		{
			name:      "ado:: https github URL",
			raw:       "ado::https://github.com/acme/demo-app.git",
			wantOwner: "acme",
			wantRepo:  "demo-app",
		},
		{
			name:      "ado:: git@ scp-like SSH URL",
			raw:       "ado::git@github.com:acme/demo-app.git",
			wantOwner: "acme",
			wantRepo:  "demo-app",
		},
		{
			name:      "ado:: ssh:// URL",
			raw:       "ado::ssh://git@github.com/acme/demo-app.git",
			wantOwner: "acme",
			wantRepo:  "demo-app",
		},
		{
			name:      "ado:: owner/repo shorthand",
			raw:       "ado::acme/demo-app",
			wantOwner: "acme",
			wantRepo:  "demo-app",
		},
		{
			name:    "bare ado:: prefix rejected",
			raw:     "ado::",
			wantErr: true,
		},
		{
			name:    "ado:: missing repo segment rejected",
			raw:     "ado::http://gateway-slot-7:3129/github/acme",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner, repo, err := parseOwnerRepoSlug(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseOwnerRepoSlug(%q) = (%q, %q), want error", tc.raw, owner, repo)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseOwnerRepoSlug(%q) unexpected error: %v", tc.raw, err)
			}
			if owner != tc.wantOwner || repo != tc.wantRepo {
				t.Fatalf("parseOwnerRepoSlug(%q) = (%q, %q), want (%q, %q)", tc.raw, owner, repo, tc.wantOwner, tc.wantRepo)
			}
		})
	}

	// Seam check: gh auth status in app mode resolves ado:: rewritten origin remote.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/user":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"Resource not accessible by integration"}`)
		case "/api/repos/acme/demo-app":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"default_branch":"main"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli, out, errBuf := newTestCLI(t, srv.URL+"/api", func(args ...string) (string, error) {
		if strings.Join(args, " ") == "remote get-url origin" {
			return "ado::http://gateway-slot-7:3129/github/acme/demo-app.git", nil
		}
		return "", nil
	})
	if code := cli.run([]string{"auth", "status"}); code != 0 {
		t.Fatalf("auth status with ado:: origin failed: code=%d err=%q", code, errBuf.String())
	}
	want := "github.com\n  Logged in to github.com (gateway-authenticated app/token; repo acme/demo-app)\n"
	if out.String() != want {
		t.Fatalf("auth status stdout = %q, want %q", out.String(), want)
	}
}

func TestADOGH_IsGitRemoteADOInvocation(t *testing.T) {
	cases := []struct {
		arg0 string
		want bool
	}{
		{arg0: "git-remote-ado", want: true},
		{arg0: "/usr/local/bin/git-remote-ado", want: true},
		{arg0: "git-remote-ado.exe", want: true},
		{arg0: "GIT-REMOTE-ADO.EXE", want: true},
		{arg0: "gh", want: false},
		{arg0: "/usr/local/bin/gh", want: false},
		{arg0: "ado-gh", want: false},
		{arg0: "ado-gh.exe", want: false},
		{arg0: "git-remote-https", want: false},
	}
	for _, tc := range cases {
		if got := isGitRemoteADOInvocation(tc.arg0); got != tc.want {
			t.Fatalf("isGitRemoteADOInvocation(%q) = %v, want %v", tc.arg0, got, tc.want)
		}
	}
}


func TestGatewayAwareProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.internal:3128")
	t.Setenv("HTTPS_PROXY", "http://proxy.internal:3128")
	t.Setenv("NO_PROXY", "")

	for _, rawURL := range []string{
		"http://gateway-slot-123:3129/api/repos/acme/app/actions/runs/1/logs",
		"http://127.0.0.1:3129/api/user",
		"http://localhost:3129/api/user",
	} {
		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		proxyURL, err := gatewayAwareProxy(req)
		if err != nil {
			t.Fatalf("gatewayAwareProxy(%s) returned error: %v", rawURL, err)
		}
		if proxyURL != nil {
			t.Fatalf("gatewayAwareProxy(%s) = %q, want nil", rawURL, proxyURL.String())
		}
	}

	extReq, err := http.NewRequest(http.MethodGet, "https://results-receiver.actions.githubusercontent.com/rest/runs/1/logs", nil)
	if err != nil {
		t.Fatal(err)
	}
	extProxy, err := gatewayAwareProxy(extReq)
	if err != nil {
		t.Fatalf("gatewayAwareProxy(external) returned error: %v", err)
	}
	if extProxy == nil || extProxy.String() != "http://proxy.internal:3128" {
		t.Fatalf("gatewayAwareProxy(external) = %v, want http://proxy.internal:3128", extProxy)
	}
}
