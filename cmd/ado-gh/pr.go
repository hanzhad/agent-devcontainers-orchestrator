package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const prMergeBlockedErr = "PR merges are blocked inside slots; use the host merge gate (gate_merge)"

func (c *CLI) runPR(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(c.Stderr, "usage: gh pr <create|view|list|edit|comment|ready|close|merge> [flags]")
		return 1
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "create":
		return c.runPRCreate(rest)
	case "view":
		return c.runPRView(rest)
	case "list":
		return c.runPRList(rest)
	case "edit":
		return c.runPREdit(rest)
	case "comment":
		return c.runPRComment(rest)
	case "ready":
		return c.runPRReady(rest)
	case "close":
		return c.runPRClose(rest)
	case "merge":
		fmt.Fprintln(c.Stderr, prMergeBlockedErr)
		return 1
	default:
		fmt.Fprintf(c.Stderr, "unknown command: gh pr %s\n", sub)
		return 1
	}
}

func (c *CLI) readBodyFlag(body, bodyFile string) (string, error) {
	if bodyFile == "" {
		return body, nil
	}
	var raw []byte
	var err error
	if bodyFile == "-" {
		raw, err = io.ReadAll(c.Stdin)
	} else {
		raw, err = os.ReadFile(bodyFile)
	}
	if err != nil {
		return "", fmt.Errorf("read --body-file %q: %w", bodyFile, err)
	}
	return string(raw), nil
}

func (c *CLI) resolvePRNumber(owner, repo, selector string) (int, map[string]any, error) {
	sel := strings.TrimSpace(selector)
	sel = strings.TrimPrefix(sel, "#")
	if sel != "" {
		if n, err := strconv.Atoi(sel); err == nil && n > 0 {
			status, body, err := c.doAPIRequest(http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, n), nil, nil)
			if err != nil {
				return 0, nil, err
			}
			if status >= 400 {
				return 0, nil, formatAPIError(status, body)
			}
			var pr map[string]any
			if err := json.Unmarshal(body, &pr); err != nil {
				return 0, nil, err
			}
			return n, pr, nil
		}
	}

	branch := sel
	if branch == "" {
		var err error
		branch, err = c.runGit("rev-parse", "--abbrev-ref", "HEAD")
		if err != nil || branch == "" || branch == "HEAD" {
			return 0, nil, fmt.Errorf("cannot determine current branch; pass a PR number")
		}
	}

	q := url.Values{}
	q.Set("state", "all")
	q.Set("head", owner+":"+branch)
	q.Set("per_page", "10")
	status, body, err := c.doAPIRequest(http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls?%s", owner, repo, q.Encode()), nil, nil)
	if err != nil {
		return 0, nil, err
	}
	if status >= 400 {
		return 0, nil, formatAPIError(status, body)
	}
	var prs []map[string]any
	if err := json.Unmarshal(body, &prs); err != nil {
		return 0, nil, err
	}
	if len(prs) == 0 {
		return 0, nil, fmt.Errorf("no pull requests found for branch %q", branch)
	}
	chosen := prs[0]
	for _, pr := range prs {
		if pr["state"] == "open" {
			chosen = pr
			break
		}
	}
	numFloat, _ := chosen["number"].(float64)
	return int(numFloat), chosen, nil
}

func (c *CLI) runPRCreate(args []string) int {
	pf, err := parseInterspersedFlags(args, []flagDef{
		{name: "title", short: "t"},
		{name: "body", short: "b"},
		{name: "body-file", short: "F"},
		{name: "base", short: "B"},
		{name: "head", short: "H"},
		{name: "draft", short: "d", isBool: true},
		{name: "fill", short: "f", isBool: true},
		{name: "repo", short: "R"},
		{name: "label", short: "l", repeatable: true},
		{name: "assignee", short: "a", repeatable: true},
		{name: "reviewer", short: "r", repeatable: true},
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr create: %v\n", err)
		return 1
	}

	owner, repo, err := c.resolveOwnerRepo(pf.str("repo"))
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr create: %v\n", err)
		return 1
	}

	title := pf.str("title")
	body, err := c.readBodyFlag(pf.str("body"), pf.str("body-file"))
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr create: %v\n", err)
		return 1
	}

	if pf.flagBool("fill") {
		if title == "" {
			if subj, gErr := c.runGit("log", "-1", "--pretty=%s"); gErr == nil {
				title = subj
			}
		}
		if body == "" && !pf.has("body") && !pf.has("body-file") {
			if msg, gErr := c.runGit("log", "-1", "--pretty=%b"); gErr == nil {
				body = msg
			}
		}
	}

	if strings.TrimSpace(title) == "" {
		fmt.Fprintln(c.Stderr, "gh pr create: --title is required (or pass --fill)")
		return 1
	}

	head := pf.str("head")
	if head == "" {
		head, err = c.runGit("rev-parse", "--abbrev-ref", "HEAD")
		if err != nil || head == "" || head == "HEAD" {
			fmt.Fprintln(c.Stderr, "gh pr create: cannot detect --head branch; pass --head")
			return 1
		}
	}

	base := pf.str("base")
	if base == "" {
		status, repoBody, rErr := c.doAPIRequest(http.MethodGet, fmt.Sprintf("/repos/%s/%s", owner, repo), nil, nil)
		if rErr != nil {
			fmt.Fprintf(c.Stderr, "gh pr create: detect default branch: %v\n", rErr)
			return 1
		}
		if status >= 400 {
			fmt.Fprintf(c.Stderr, "gh pr create: detect default branch: %v\n", formatAPIError(status, repoBody))
			return 1
		}
		var repoMeta struct {
			DefaultBranch string `json:"default_branch"`
		}
		_ = json.Unmarshal(repoBody, &repoMeta)
		base = strings.TrimSpace(repoMeta.DefaultBranch)
		if base == "" {
			base = "main"
		}
	}

	payload := map[string]any{
		"title": title,
		"body":  body,
		"head":  head,
		"base":  base,
		"draft": pf.flagBool("draft"),
	}

	status, respBody, err := c.doAPIRequest(http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls", owner, repo), payload, nil)
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr create: %v\n", err)
		return 1
	}
	if status >= 400 {
		fmt.Fprintf(c.Stderr, "gh pr create: %v\n", formatAPIError(status, respBody))
		return 1
	}

	var created struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(respBody, &created); err != nil {
		fmt.Fprintf(c.Stderr, "gh pr create: decode response: %v\n", err)
		return 1
	}

	labels := splitCommaList(pf.list("label"))
	if len(labels) > 0 && created.Number > 0 {
		if st, eb, lErr := c.doAPIRequest(http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/labels", owner, repo, created.Number), map[string]any{"labels": labels}, nil); lErr != nil || st >= 400 {
			fmt.Fprintf(c.Stderr, "warning: failed to add labels: %v\n", firstErr(lErr, formatAPIError(st, eb)))
		}
	}
	assignees := splitCommaList(pf.list("assignee"))
	if len(assignees) > 0 && created.Number > 0 {
		if st, eb, aErr := c.doAPIRequest(http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/assignees", owner, repo, created.Number), map[string]any{"assignees": assignees}, nil); aErr != nil || st >= 400 {
			fmt.Fprintf(c.Stderr, "warning: failed to add assignees: %v\n", firstErr(aErr, formatAPIError(st, eb)))
		}
	}
	reviewers := splitCommaList(pf.list("reviewer"))
	if len(reviewers) > 0 && created.Number > 0 {
		if st, eb, rErr := c.doAPIRequest(http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls/%d/requested_reviewers", owner, repo, created.Number), map[string]any{"reviewers": reviewers}, nil); rErr != nil || st >= 400 {
			fmt.Fprintf(c.Stderr, "warning: failed to request reviewers: %v\n", firstErr(rErr, formatAPIError(st, eb)))
		}
	}

	fmt.Fprintln(c.Stdout, created.HTMLURL)
	return 0
}

func (c *CLI) runPRView(args []string) int {
	pf, err := parseInterspersedFlags(args, []flagDef{
		{name: "repo", short: "R"},
		{name: "json"},
		{name: "jq"},
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr view: %v\n", err)
		return 1
	}

	owner, repo, err := c.resolveOwnerRepo(pf.str("repo"))
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr view: %v\n", err)
		return 1
	}

	selector := ""
	if len(pf.args) > 0 {
		selector = pf.args[0]
	}
	_, pr, err := c.resolvePRNumber(owner, repo, selector)
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr view: %v\n", err)
		return 1
	}

	if jsonFields := pf.str("json"); jsonFields != "" {
		projected := projectPRFields(pr, splitCommaList([]string{jsonFields}))
		if jqExpr := pf.str("jq"); jqExpr != "" {
			out, jqErr := evalSimpleJQ(projected, jqExpr)
			if jqErr != nil {
				fmt.Fprintf(c.Stderr, "gh pr view: %v\n", jqErr)
				return 1
			}
			fmt.Fprintln(c.Stdout, out)
			return 0
		}
		enc, _ := json.MarshalIndent(projected, "", "  ")
		fmt.Fprintln(c.Stdout, string(enc))
		return 0
	}

	if jqExpr := pf.str("jq"); jqExpr != "" {
		out, jqErr := evalSimpleJQ(pr, jqExpr)
		if jqErr != nil {
			fmt.Fprintf(c.Stderr, "gh pr view: %v\n", jqErr)
			return 1
		}
		fmt.Fprintln(c.Stdout, out)
		return 0
	}

	title, _ := pr["title"].(string)
	state, _ := pr["state"].(string)
	if pr["merged_at"] != nil {
		state = "MERGED"
	} else {
		state = strings.ToUpper(state)
	}
	num := int(toFloat(pr["number"]))
	htmlURL, _ := pr["html_url"].(string)
	bodyText, _ := pr["body"].(string)
	fmt.Fprintf(c.Stdout, "%s #%d\n%s\n%s\n", title, num, state, htmlURL)
	if strings.TrimSpace(bodyText) != "" {
		fmt.Fprintf(c.Stdout, "\n%s\n", bodyText)
	}
	return 0
}

func (c *CLI) runPRList(args []string) int {
	pf, err := parseInterspersedFlags(args, []flagDef{
		{name: "repo", short: "R"},
		{name: "state", short: "s"},
		{name: "head", short: "H"},
		{name: "base", short: "B"},
		{name: "limit", short: "L"},
		{name: "json"},
		{name: "jq"},
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr list: %v\n", err)
		return 1
	}

	owner, repo, err := c.resolveOwnerRepo(pf.str("repo"))
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr list: %v\n", err)
		return 1
	}

	state := strings.ToLower(strings.TrimSpace(pf.str("state")))
	if state == "" {
		state = "open"
	}
	onlyMerged := state == "merged"
	apiState := state
	if onlyMerged {
		apiState = "closed"
	}

	limit := 30
	if lStr := strings.TrimSpace(pf.str("limit")); lStr != "" {
		if n, convErr := strconv.Atoi(lStr); convErr == nil && n > 0 {
			limit = n
		}
	}

	q := url.Values{}
	q.Set("state", apiState)
	q.Set("per_page", strconv.Itoa(limit))
	if head := strings.TrimSpace(pf.str("head")); head != "" {
		if !strings.Contains(head, ":") {
			head = owner + ":" + head
		}
		q.Set("head", head)
	}
	if base := strings.TrimSpace(pf.str("base")); base != "" {
		q.Set("base", base)
	}

	status, body, err := c.doAPIRequest(http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls?%s", owner, repo, q.Encode()), nil, nil)
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr list: %v\n", err)
		return 1
	}
	if status >= 400 {
		fmt.Fprintf(c.Stderr, "gh pr list: %v\n", formatAPIError(status, body))
		return 1
	}

	var prs []map[string]any
	if err := json.Unmarshal(body, &prs); err != nil {
		fmt.Fprintf(c.Stderr, "gh pr list: decode response: %v\n", err)
		return 1
	}
	if onlyMerged {
		filtered := make([]map[string]any, 0, len(prs))
		for _, pr := range prs {
			if pr["merged_at"] != nil {
				filtered = append(filtered, pr)
			}
		}
		prs = filtered
	}
	if len(prs) > limit {
		prs = prs[:limit]
	}

	if jsonFields := pf.str("json"); jsonFields != "" {
		fields := splitCommaList([]string{jsonFields})
		projected := make([]any, 0, len(prs))
		for _, pr := range prs {
			projected = append(projected, projectPRFields(pr, fields))
		}
		if jqExpr := pf.str("jq"); jqExpr != "" {
			out, jqErr := evalSimpleJQ(projected, jqExpr)
			if jqErr != nil {
				fmt.Fprintf(c.Stderr, "gh pr list: %v\n", jqErr)
				return 1
			}
			fmt.Fprintln(c.Stdout, out)
			return 0
		}
		enc, _ := json.MarshalIndent(projected, "", "  ")
		fmt.Fprintln(c.Stdout, string(enc))
		return 0
	}

	for _, pr := range prs {
		num := int(toFloat(pr["number"]))
		title, _ := pr["title"].(string)
		headRef := ""
		if h, ok := pr["head"].(map[string]any); ok {
			headRef, _ = h["ref"].(string)
		}
		st, _ := pr["state"].(string)
		if pr["merged_at"] != nil {
			st = "MERGED"
		} else {
			st = strings.ToUpper(st)
		}
		fmt.Fprintf(c.Stdout, "%d\t%s\t%s\t%s\n", num, title, headRef, st)
	}
	return 0
}

func (c *CLI) runPREdit(args []string) int {
	pf, err := parseInterspersedFlags(args, []flagDef{
		{name: "title", short: "t"},
		{name: "body", short: "b"},
		{name: "body-file", short: "F"},
		{name: "base", short: "B"},
		{name: "add-label", repeatable: true},
		{name: "remove-label", repeatable: true},
		{name: "add-assignee", repeatable: true},
		{name: "add-reviewer", repeatable: true},
		{name: "repo", short: "R"},
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr edit: %v\n", err)
		return 1
	}

	owner, repo, err := c.resolveOwnerRepo(pf.str("repo"))
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr edit: %v\n", err)
		return 1
	}

	selector := ""
	if len(pf.args) > 0 {
		selector = pf.args[0]
	}
	num, pr, err := c.resolvePRNumber(owner, repo, selector)
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr edit: %v\n", err)
		return 1
	}

	patch := map[string]any{}
	if pf.has("title") {
		patch["title"] = pf.str("title")
	}
	if pf.has("body") || pf.has("body-file") {
		b, bErr := c.readBodyFlag(pf.str("body"), pf.str("body-file"))
		if bErr != nil {
			fmt.Fprintf(c.Stderr, "gh pr edit: %v\n", bErr)
			return 1
		}
		patch["body"] = b
	}
	if pf.has("base") {
		patch["base"] = pf.str("base")
	}

	htmlURL, _ := pr["html_url"].(string)
	if len(patch) > 0 {
		status, respBody, pErr := c.doAPIRequest(http.MethodPatch, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, num), patch, nil)
		if pErr != nil {
			fmt.Fprintf(c.Stderr, "gh pr edit: %v\n", pErr)
			return 1
		}
		if status >= 400 {
			fmt.Fprintf(c.Stderr, "gh pr edit: %v\n", formatAPIError(status, respBody))
			return 1
		}
		var updated struct {
			HTMLURL string `json:"html_url"`
		}
		if json.Unmarshal(respBody, &updated) == nil && updated.HTMLURL != "" {
			htmlURL = updated.HTMLURL
		}
	}

	if labels := splitCommaList(pf.list("add-label")); len(labels) > 0 {
		st, eb, lErr := c.doAPIRequest(http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/labels", owner, repo, num), map[string]any{"labels": labels}, nil)
		if lErr != nil || st >= 400 {
			fmt.Fprintf(c.Stderr, "gh pr edit: add labels: %v\n", firstErr(lErr, formatAPIError(st, eb)))
			return 1
		}
	}
	for _, lbl := range splitCommaList(pf.list("remove-label")) {
		st, eb, lErr := c.doAPIRequest(http.MethodDelete, fmt.Sprintf("/repos/%s/%s/issues/%d/labels/%s", owner, repo, num, url.PathEscape(lbl)), nil, nil)
		if lErr != nil || st >= 400 {
			fmt.Fprintf(c.Stderr, "gh pr edit: remove label %q: %v\n", lbl, firstErr(lErr, formatAPIError(st, eb)))
			return 1
		}
	}
	if assignees := splitCommaList(pf.list("add-assignee")); len(assignees) > 0 {
		st, eb, aErr := c.doAPIRequest(http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/assignees", owner, repo, num), map[string]any{"assignees": assignees}, nil)
		if aErr != nil || st >= 400 {
			fmt.Fprintf(c.Stderr, "gh pr edit: add assignees: %v\n", firstErr(aErr, formatAPIError(st, eb)))
			return 1
		}
	}
	if reviewers := splitCommaList(pf.list("add-reviewer")); len(reviewers) > 0 {
		st, eb, rErr := c.doAPIRequest(http.MethodPost, fmt.Sprintf("/repos/%s/%s/pulls/%d/requested_reviewers", owner, repo, num), map[string]any{"reviewers": reviewers}, nil)
		if rErr != nil || st >= 400 {
			fmt.Fprintf(c.Stderr, "gh pr edit: request reviewers: %v\n", firstErr(rErr, formatAPIError(st, eb)))
			return 1
		}
	}

	fmt.Fprintln(c.Stdout, htmlURL)
	return 0
}

func (c *CLI) runPRComment(args []string) int {
	pf, err := parseInterspersedFlags(args, []flagDef{
		{name: "body", short: "b"},
		{name: "body-file", short: "F"},
		{name: "repo", short: "R"},
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr comment: %v\n", err)
		return 1
	}

	owner, repo, err := c.resolveOwnerRepo(pf.str("repo"))
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr comment: %v\n", err)
		return 1
	}

	body, err := c.readBodyFlag(pf.str("body"), pf.str("body-file"))
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr comment: %v\n", err)
		return 1
	}
	if strings.TrimSpace(body) == "" {
		fmt.Fprintln(c.Stderr, "gh pr comment: --body or --body-file is required")
		return 1
	}

	selector := ""
	if len(pf.args) > 0 {
		selector = pf.args[0]
	}
	num, _, err := c.resolvePRNumber(owner, repo, selector)
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr comment: %v\n", err)
		return 1
	}

	status, respBody, err := c.doAPIRequest(http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repo, num), map[string]any{"body": body}, nil)
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr comment: %v\n", err)
		return 1
	}
	if status >= 400 {
		fmt.Fprintf(c.Stderr, "gh pr comment: %v\n", formatAPIError(status, respBody))
		return 1
	}

	var comment struct {
		HTMLURL string `json:"html_url"`
	}
	_ = json.Unmarshal(respBody, &comment)
	if comment.HTMLURL != "" {
		fmt.Fprintln(c.Stdout, comment.HTMLURL)
	}
	return 0
}

func (c *CLI) runPRReady(args []string) int {
	pf, err := parseInterspersedFlags(args, []flagDef{
		{name: "repo", short: "R"},
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr ready: %v\n", err)
		return 1
	}

	owner, repo, err := c.resolveOwnerRepo(pf.str("repo"))
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr ready: %v\n", err)
		return 1
	}

	selector := ""
	if len(pf.args) > 0 {
		selector = pf.args[0]
	}
	num, _, err := c.resolvePRNumber(owner, repo, selector)
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr ready: %v\n", err)
		return 1
	}

	status, respBody, err := c.doAPIRequest(http.MethodPatch, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, num), map[string]any{"draft": false}, nil)
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr ready: %v\n", err)
		return 1
	}
	if status >= 400 {
		fmt.Fprintf(c.Stderr, "gh pr ready: %v\n", formatAPIError(status, respBody))
		return 1
	}

	fmt.Fprintf(c.Stdout, "Pull request #%d is marked as \"ready for review\"\n", num)
	return 0
}

func (c *CLI) runPRClose(args []string) int {
	pf, err := parseInterspersedFlags(args, []flagDef{
		{name: "repo", short: "R"},
		{name: "comment", short: "c"},
	})
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr close: %v\n", err)
		return 1
	}

	owner, repo, err := c.resolveOwnerRepo(pf.str("repo"))
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr close: %v\n", err)
		return 1
	}

	selector := ""
	if len(pf.args) > 0 {
		selector = pf.args[0]
	}
	num, _, err := c.resolvePRNumber(owner, repo, selector)
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr close: %v\n", err)
		return 1
	}

	if comment := strings.TrimSpace(pf.str("comment")); comment != "" {
		st, eb, cErr := c.doAPIRequest(http.MethodPost, fmt.Sprintf("/repos/%s/%s/issues/%d/comments", owner, repo, num), map[string]any{"body": comment}, nil)
		if cErr != nil || st >= 400 {
			fmt.Fprintf(c.Stderr, "gh pr close: post comment: %v\n", firstErr(cErr, formatAPIError(st, eb)))
			return 1
		}
	}

	status, respBody, err := c.doAPIRequest(http.MethodPatch, fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, num), map[string]any{"state": "closed"}, nil)
	if err != nil {
		fmt.Fprintf(c.Stderr, "gh pr close: %v\n", err)
		return 1
	}
	if status >= 400 {
		fmt.Fprintf(c.Stderr, "gh pr close: %v\n", formatAPIError(status, respBody))
		return 1
	}

	fmt.Fprintf(c.Stdout, "Closed pull request #%d\n", num)
	return 0
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

func toFloat(v any) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return 0
}
