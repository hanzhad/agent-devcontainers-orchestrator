package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

type flagDef struct {
	name      string
	short     string
	isBool    bool
	repeatable bool
}

type parsedFlags struct {
	values map[string][]string
	bools  map[string]bool
	args   []string
}

func (p *parsedFlags) str(name string) string {
	vals := p.values[name]
	if len(vals) == 0 {
		return ""
	}
	return vals[len(vals)-1]
}

func (p *parsedFlags) list(name string) []string {
	return p.values[name]
}

func (p *parsedFlags) has(name string) bool {
	if _, ok := p.values[name]; ok {
		return true
	}
	return p.bools[name]
}

func (p *parsedFlags) flagBool(name string) bool {
	return p.bools[name]
}

// parseInterspersedFlags parses GNU-style flags anywhere in args (before or after positional arguments).
func parseInterspersedFlags(args []string, defs []flagDef) (*parsedFlags, error) {
	byName := make(map[string]flagDef, len(defs)*2)
	for _, d := range defs {
		byName[d.name] = d
		if d.short != "" {
			byName[d.short] = d
		}
	}

	out := &parsedFlags{
		values: make(map[string][]string),
		bools:  make(map[string]bool),
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out.args = append(out.args, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "--") && len(arg) > 2 {
			raw := arg[2:]
			name, val, hasEq := strings.Cut(raw, "=")
			def, ok := byName[name]
			if !ok {
				return nil, fmt.Errorf("unknown flag: --%s", name)
			}
			if def.isBool {
				if hasEq {
					b, err := strconv.ParseBool(val)
					if err != nil {
						return nil, fmt.Errorf("invalid boolean value %q for --%s", val, def.name)
					}
					out.bools[def.name] = b
				} else {
					out.bools[def.name] = true
				}
				continue
			}
			if !hasEq {
				if i+1 >= len(args) {
					return nil, fmt.Errorf("flag --%s requires a value", def.name)
				}
				i++
				val = args[i]
			}
			out.values[def.name] = append(out.values[def.name], val)
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			raw := arg[1:]
			short, val, hasEq := strings.Cut(raw, "=")
			if !hasEq && len(short) > 1 {
				// Support attached short value like -XPOST or -Rowner/repo
				first := short[:1]
				if def, ok := byName[first]; ok && !def.isBool {
					out.values[def.name] = append(out.values[def.name], short[1:])
					continue
				}
			}
			def, ok := byName[short]
			if !ok {
				return nil, fmt.Errorf("unknown flag: -%s", short)
			}
			if def.isBool {
				if hasEq {
					b, err := strconv.ParseBool(val)
					if err != nil {
						return nil, fmt.Errorf("invalid boolean value %q for -%s", val, short)
					}
					out.bools[def.name] = b
				} else {
					out.bools[def.name] = true
				}
				continue
			}
			if !hasEq {
				if i+1 >= len(args) {
					return nil, fmt.Errorf("flag -%s requires a value", short)
				}
				i++
				val = args[i]
			}
			out.values[def.name] = append(out.values[def.name], val)
			continue
		}
		out.args = append(out.args, arg)
	}

	return out, nil
}

func splitCommaList(items []string) []string {
	var out []string
	for _, item := range items {
		for _, part := range strings.Split(item, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// projectPRFields projects a GitHub REST API PR object into gh-compatible JSON fields.
func projectPRFields(pr map[string]any, fields []string) map[string]any {
	if len(fields) == 0 {
		return pr
	}
	out := make(map[string]any, len(fields))
	for _, f := range fields {
		switch f {
		case "url":
			out["url"] = pr["html_url"]
		case "headRefName":
			if head, ok := pr["head"].(map[string]any); ok {
				out["headRefName"] = head["ref"]
			}
		case "baseRefName":
			if base, ok := pr["base"].(map[string]any); ok {
				out["baseRefName"] = base["ref"]
			}
		case "headRefOid":
			if head, ok := pr["head"].(map[string]any); ok {
				out["headRefOid"] = head["sha"]
			}
		case "isDraft":
			out["isDraft"] = pr["draft"]
		case "author":
			if user, ok := pr["user"].(map[string]any); ok {
				out["author"] = map[string]any{"login": user["login"]}
			}
		case "mergedAt":
			out["mergedAt"] = pr["merged_at"]
		case "createdAt":
			out["createdAt"] = pr["created_at"]
		case "updatedAt":
			out["updatedAt"] = pr["updated_at"]
		case "closedAt":
			out["closedAt"] = pr["closed_at"]
		case "changedFiles":
			out["changedFiles"] = pr["changed_files"]
		case "mergeStateStatus":
			out["mergeStateStatus"] = pr["mergeable_state"]
		case "state":
			if s, ok := pr["state"].(string); ok {
				if pr["merged_at"] != nil {
					out["state"] = "MERGED"
				} else {
					out["state"] = strings.ToUpper(s)
				}
			}
		default:
			if v, ok := pr[f]; ok {
				out[f] = v
			} else {
				out[f] = nil
			}
		}
	}
	return out
}

// evalSimpleJQ evaluates simple jq expressions: `.`, `.a`, `.a.b`, `.[0]`, `.[].a`, `.[0].a`.
func evalSimpleJQ(data any, expr string) (string, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" || expr == "." {
		b, err := json.MarshalIndent(data, "", "  ")
		return string(b), err
	}
	if !strings.HasPrefix(expr, ".") {
		return "", fmt.Errorf("unsupported --jq expression %q (must start with '.')", expr)
	}

	results, isStream, err := walkJQ(data, expr[1:])
	if err != nil {
		return "", err
	}
	if isStream {
		var lines []string
		for _, item := range results {
			lines = append(lines, formatJQValue(item))
		}
		return strings.Join(lines, "\n"), nil
	}
	if len(results) == 0 {
		return "null", nil
	}
	return formatJQValue(results[0]), nil
}

func walkJQ(cur any, path string) ([]any, bool, error) {
	if path == "" {
		return []any{cur}, false, nil
	}
	if strings.HasPrefix(path, "[]") {
		rest := strings.TrimPrefix(path[2:], ".")
		arr, ok := cur.([]any)
		if !ok {
			return nil, true, fmt.Errorf("cannot iterate over non-array in --jq")
		}
		var out []any
		for _, elem := range arr {
			sub, _, err := walkJQ(elem, rest)
			if err != nil {
				return nil, true, err
			}
			out = append(out, sub...)
		}
		return out, true, nil
	}
	if strings.HasPrefix(path, "[") {
		end := strings.IndexByte(path, ']')
		if end <= 1 {
			return nil, false, fmt.Errorf("invalid index expression in --jq: %q", path)
		}
		idx, err := strconv.Atoi(path[1:end])
		if err != nil {
			return nil, false, fmt.Errorf("invalid array index in --jq: %q", path[1:end])
		}
		arr, ok := cur.([]any)
		if !ok || idx < 0 || idx >= len(arr) {
			return []any{nil}, false, nil
		}
		rest := strings.TrimPrefix(path[end+1:], ".")
		return walkJQ(arr[idx], rest)
	}

	// Field segment up to next '.' or '['
	nextIdx := len(path)
	for i := 0; i < len(path); i++ {
		if path[i] == '.' || path[i] == '[' {
			nextIdx = i
			break
		}
	}
	field := path[:nextIdx]
	rest := path[nextIdx:]
	if strings.HasPrefix(rest, ".") {
		rest = rest[1:]
	}
	obj, ok := cur.(map[string]any)
	if !ok {
		return []any{nil}, false, nil
	}
	return walkJQ(obj[field], rest)
}

func formatJQValue(v any) string {
	switch val := v.(type) {
	case nil:
		return "null"
	case string:
		return val
	case bool:
		return strconv.FormatBool(val)
	case float64:
		if val == float64(int64(val)) {
			return strconv.FormatInt(int64(val), 10)
		}
		return strconv.FormatFloat(val, 'f', -1, 64)
	default:
		b, err := json.Marshal(val)
		if err != nil {
			return fmt.Sprintf("%v", val)
		}
		return string(b)
	}
}
