package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

var gatewayInsteadOfRe = regexp.MustCompile(`(?i)^url\.(?:ado::)?(http://gateway-[^/\s]+:3129)/github/\.insteadof=`)

func (c *CLI) resolveAPIBaseURL() (string, error) {
	if raw := strings.TrimRight(strings.TrimSpace(c.getenv("ADO_GITHUB_API_URL")), "/"); raw != "" {
		return raw, nil
	}
	// Fallback auto-detection from git config (works on resumed slots without ADO_GITHUB_API_URL env).
	out, err := c.runGit("config", "--list")
	if err == nil {
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)
			if m := gatewayInsteadOfRe.FindStringSubmatch(line); len(m) == 2 {
				return strings.TrimRight(m[1], "/") + "/api", nil
			}
		}
	}
	return "", fmt.Errorf("ADO_GITHUB_API_URL is not set and no gateway git config was found")
}

func (c *CLI) runGitBytes(args ...string) ([]byte, error) {
	if c.GitRunner != nil {
		s, err := c.GitRunner(args...)
		return []byte(s), err
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = c.WorkDir
	var out, errBuf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(errBuf.String()))
	}
	return out.Bytes(), nil
}

func (c *CLI) runGit(args ...string) (string, error) {
	b, err := c.runGitBytes(args...)
	return strings.TrimSpace(string(b)), err
}

func (c *CLI) resolveOwnerRepo(repoFlag string) (string, string, error) {
	if strings.TrimSpace(repoFlag) != "" {
		return parseOwnerRepoSlug(repoFlag)
	}
	remoteURL, err := c.runGit("remote", "get-url", "origin")
	if err != nil {
		return "", "", fmt.Errorf("detect repository from git origin (pass --repo owner/repo): %w", err)
	}
	return parseOwnerRepoSlug(remoteURL)
}

func parseOwnerRepoSlug(raw string) (string, string, error) {
	s := strings.TrimSpace(raw)
	if len(s) >= 5 && strings.EqualFold(s[:5], "ado::") {
		s = strings.TrimSpace(s[5:])
	}
	if s == "" {
		return "", "", fmt.Errorf("empty repository reference")
	}
	// Handle SSH form git@github.com:owner/repo.git
	if strings.HasPrefix(s, "git@") {
		if _, after, ok := strings.Cut(s, ":"); ok {
			s = after
		}
	} else if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", "", fmt.Errorf("invalid repository URL %q: %w", raw, err)
		}
		p := strings.Trim(u.Path, "/")
		p = strings.TrimPrefix(p, "github/")
		s = p
	}
	s = strings.Trim(s, "/")
	s = strings.TrimSuffix(s, ".git")
	parts := strings.Split(s, "/")
	if len(parts) < 2 {
		return "", "", fmt.Errorf("cannot parse owner/repo from %q", raw)
	}
	owner := strings.TrimSpace(parts[0])
	repo := strings.TrimSpace(parts[1])
	if owner == "" || repo == "" {
		return "", "", fmt.Errorf("cannot parse owner/repo from %q", raw)
	}
	return owner, repo, nil
}

func (c *CLI) doAPIRequest(method, endpoint string, body any, extraHeaders map[string]string) (int, []byte, error) {
	targetURL := endpoint
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		base, err := c.resolveAPIBaseURL()
		if err != nil {
			return 0, nil, err
		}
		if !strings.HasPrefix(endpoint, "/") {
			endpoint = "/" + endpoint
		}
		targetURL = base + endpoint
	}

	var bodyReader io.Reader
	if body != nil {
		switch b := body.(type) {
		case []byte:
			bodyReader = bytes.NewReader(b)
		case string:
			bodyReader = strings.NewReader(b)
		case io.Reader:
			bodyReader = b
		default:
			encoded, err := json.Marshal(body)
			if err != nil {
				return 0, nil, fmt.Errorf("encode request JSON: %w", err)
			}
			bodyReader = bytes.NewReader(encoded)
		}
	}

	req, err := http.NewRequest(method, targetURL, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("gateway API request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("read gateway API response: %w", err)
	}
	return resp.StatusCode, respBytes, nil
}

func formatAPIError(status int, body []byte) error {
	var payload struct {
		Message string `json:"message"`
		Errors  []any  `json:"errors"`
	}
	if json.Unmarshal(body, &payload) == nil && strings.TrimSpace(payload.Message) != "" {
		if len(payload.Errors) > 0 {
			eb, _ := json.Marshal(payload.Errors)
			return fmt.Errorf("GitHub API error (HTTP %d): %s (%s)", status, payload.Message, string(eb))
		}
		return fmt.Errorf("GitHub API error (HTTP %d): %s", status, payload.Message)
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed != "" {
		return fmt.Errorf("GitHub API error (HTTP %d): %s", status, trimmed)
	}
	return fmt.Errorf("GitHub API error (HTTP %d)", status)
}

func (c *CLI) runAuth(args []string) int {
	if len(args) == 0 || args[0] != "status" {
		fmt.Fprintln(c.Stderr, "usage: gh auth status")
		return 1
	}
	status, body, err := c.doAPIRequest(http.MethodGet, "/user", nil, nil)
	if err != nil {
		fmt.Fprintf(c.Stderr, "auth status failed: %v\n", err)
		return 1
	}
	if status == http.StatusOK {
		var u struct {
			Login string `json:"login"`
		}
		_ = json.Unmarshal(body, &u)
		if u.Login != "" {
			fmt.Fprintf(c.Stdout, "github.com\n  Logged in to github.com account %s (gateway-proxied)\n", u.Login)
		} else {
			fmt.Fprintln(c.Stdout, "github.com\n  Logged in to github.com (gateway-proxied)")
		}
		return 0
	}

	// GitHub App installation tokens return 403 on /user; verify repo or rate_limit access instead.
	if status == http.StatusForbidden {
		if owner, repo, rErr := c.resolveOwnerRepo(""); rErr == nil {
			rStatus, _, rReqErr := c.doAPIRequest(http.MethodGet, fmt.Sprintf("/repos/%s/%s", owner, repo), nil, nil)
			if rReqErr == nil && rStatus == http.StatusOK {
				fmt.Fprintf(c.Stdout, "github.com\n  Logged in to github.com (gateway-authenticated app/token; repo %s/%s)\n", owner, repo)
				return 0
			}
		}
		rlStatus, _, rlErr := c.doAPIRequest(http.MethodGet, "/rate_limit", nil, nil)
		if rlErr == nil && rlStatus == http.StatusOK {
			fmt.Fprintln(c.Stdout, "github.com\n  Logged in to github.com (gateway-authenticated app/token)")
			return 0
		}
	}

	fmt.Fprintf(c.Stderr, "not authenticated via gateway: %v\n", formatAPIError(status, body))
	return 1
}

func (c *CLI) runAPI(args []string) int {
	pf, err := parseInterspersedFlags(args, []flagDef{
		{name: "method", short: "X"},
		{name: "raw-field", short: "f", repeatable: true},
		{name: "field", short: "F", repeatable: true},
		{name: "header", short: "H", repeatable: true},
		{name: "input"},
		{name: "jq"},
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh api: %v\n", err)
		return 1
	}
	if len(pf.args) < 1 {
		fmt.Fprintln(c.Stderr, "usage: gh api <endpoint> [-X METHOD] [-f key=val] [-F key=val] [-H Header:Val] [--input file]")
		return 1
	}

	endpoint := pf.args[0]
	if strings.Contains(endpoint, ":owner") || strings.Contains(endpoint, ":repo") ||
		strings.Contains(endpoint, "{owner}") || strings.Contains(endpoint, "{repo}") {
		owner, repo, rErr := c.resolveOwnerRepo("")
		if rErr != nil {
			fmt.Fprintf(c.Stderr, "gh api: %v\n", rErr)
			return 1
		}
		endpoint = strings.NewReplacer(":owner", owner, ":repo", repo, "{owner}", owner, "{repo}", repo).Replace(endpoint)
	}

	method := strings.ToUpper(strings.TrimSpace(pf.str("method")))
	rawFields := pf.list("raw-field")
	typedFields := pf.list("field")
	inputFile := pf.str("input")

	var body any
	if inputFile != "" {
		var raw []byte
		if inputFile == "-" {
			raw, err = io.ReadAll(c.Stdin)
		} else {
			raw, err = os.ReadFile(inputFile)
		}
		if err != nil {
			fmt.Fprintf(c.Stderr, "gh api: read --input: %v\n", err)
			return 1
		}
		body = raw
		if method == "" {
			method = http.MethodPost
		}
	} else if len(rawFields) > 0 || len(typedFields) > 0 {
		fieldsMap := make(map[string]any)
		for _, kv := range rawFields {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				fmt.Fprintf(c.Stderr, "gh api: invalid -f field %q (expected key=value)\n", kv)
				return 1
			}
			fieldsMap[k] = v
		}
		for _, kv := range typedFields {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				fmt.Fprintf(c.Stderr, "gh api: invalid -F field %q (expected key=value)\n", kv)
				return 1
			}
			val, parseErr := parseTypedFieldValue(v, c.Stdin)
			if parseErr != nil {
				fmt.Fprintf(c.Stderr, "gh api: %v\n", parseErr)
				return 1
			}
			fieldsMap[k] = val
		}
		body = fieldsMap
		if method == "" {
			method = http.MethodPost
		}
	}

	if method == "" {
		method = http.MethodGet
	}

	headers := make(map[string]string)
	for _, h := range pf.list("header") {
		k, v, ok := strings.Cut(h, ":")
		if !ok {
			fmt.Fprintf(c.Stderr, "gh api: invalid header %q\n", h)
			return 1
		}
		headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}

	status, respBody, err := c.doAPIRequest(method, endpoint, body, headers)
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh api: %v\n", err)
		return 1
	}
	if status >= 400 {
		if len(respBody) > 0 {
			_, _ = c.Stderr.Write(respBody)
			if respBody[len(respBody)-1] != '\n' {
				fmt.Fprintln(c.Stderr)
			}
		} else {
			fmt.Fprintf(c.Stderr, "%v\n", formatAPIError(status, respBody))
		}
		return 1
	}

	if jqExpr := pf.str("jq"); jqExpr != "" {
		var parsed any
		if err := json.Unmarshal(respBody, &parsed); err != nil {
			fmt.Fprintf(c.Stderr, "gh api: parse JSON for --jq: %v\n", err)
			return 1
		}
		out, err := evalSimpleJQ(parsed, jqExpr)
		if err != nil {
			fmt.Fprintf(c.Stderr, "gh api: %v\n", err)
			return 1
		}
		fmt.Fprintln(c.Stdout, out)
		return 0
	}

	if len(respBody) > 0 {
		_, _ = c.Stdout.Write(respBody)
		if respBody[len(respBody)-1] != '\n' {
			fmt.Fprintln(c.Stdout)
		}
	}
	return 0
}

func parseTypedFieldValue(v string, stdin io.Reader) (any, error) {
	if strings.HasPrefix(v, "@") {
		path := v[1:]
		var raw []byte
		var err error
		if path == "-" {
			raw, err = io.ReadAll(stdin)
		} else {
			raw, err = os.ReadFile(path)
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", v, err)
		}
		return string(raw), nil
	}
	switch v {
	case "true":
		return true, nil
	case "false":
		return false, nil
	case "null":
		return nil, nil
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n, nil
	}
	return v, nil
}
