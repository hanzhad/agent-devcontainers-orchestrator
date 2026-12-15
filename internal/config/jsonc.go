package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// StripJSONC removes // line comments, /* */ block comments, and trailing commas
// while preserving string literals and newlines (so line numbers stay aligned).
func StripJSONC(input []byte) []byte {
	noComments := stripCommentsPreserveLines(input)
	return stripTrailingCommas(noComments)
}

func stripCommentsPreserveLines(src []byte) []byte {
	out := make([]byte, 0, len(src))
	inString := false
	escaped := false
	inLineComment := false
	inBlockComment := false

	for i := 0; i < len(src); i++ {
		c := src[i]

		if inLineComment {
			if c == '\n' {
				inLineComment = false
				out = append(out, '\n')
			}
			continue
		}

		if inBlockComment {
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlockComment = false
				i++
				continue
			}
			if c == '\n' {
				out = append(out, '\n')
			}
			continue
		}

		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}

		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}

		if c == '/' && i+1 < len(src) {
			next := src[i+1]
			if next == '/' {
				inLineComment = true
				i++
				continue
			}
			if next == '*' {
				inBlockComment = true
				i++
				continue
			}
		}

		out = append(out, c)
	}

	return out
}

func stripTrailingCommas(src []byte) []byte {
	out := make([]byte, 0, len(src))
	inString := false
	escaped := false

	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}

		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}

		if c == ',' {
			j := i + 1
			for j < len(src) && (src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n') {
				j++
			}
			if j < len(src) && (src[j] == '}' || src[j] == ']') {
				continue
			}
		}

		out = append(out, c)
	}

	return out
}

// ParseJSONCMap decodes JSONC bytes into a generic JSON object map.
func ParseJSONCMap(raw []byte) (map[string]any, error) {
	cleaned := StripJSONC(raw)
	trimmed := bytes.TrimSpace(cleaned)
	if len(trimmed) == 0 {
		return map[string]any{}, nil
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("decode jsonc: %w", err)
	}
	if obj == nil {
		obj = map[string]any{}
	}
	return obj, nil
}

// FindJSONKeyLine locates the 1-based line number of a JSON key in stripped JSONC content.
func FindJSONKeyLine(raw []byte, key string) int {
	cleaned := stripCommentsPreserveLines(raw)
	needle := `"` + key + `"`
	lines := strings.Split(string(cleaned), "\n")
	for idx, line := range lines {
		if strings.Contains(line, needle) {
			return idx + 1
		}
	}
	return 0
}