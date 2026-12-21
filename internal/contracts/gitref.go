package contracts

import (
	"fmt"
	"strings"
	"unicode"
)

// ValidateGitBranchRef trims and validates an optional Git branch name against
// git-check-ref-format rules and flag/path injection vectors.
func ValidateGitBranchRef(field, raw string) (string, error) {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return "", nil
	}
	if strings.HasPrefix(ref, "-") {
		return "", NewError(ErrInvalidArgument, fmt.Sprintf("%s %q cannot start with '-'", field, ref))
	}
	if ref == "@" || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") {
		return "", NewError(ErrInvalidArgument, fmt.Sprintf("invalid %s %q", field, ref))
	}
	if strings.Contains(ref, "..") || strings.Contains(ref, "//") || strings.Contains(ref, "@{") {
		return "", NewError(ErrInvalidArgument, fmt.Sprintf("invalid %s %q", field, ref))
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", NewError(ErrInvalidArgument, fmt.Sprintf("%s contains invalid whitespace or control characters", field))
		}
		switch r {
		case '~', '^', ':', '?', '*', '[', '\\':
			return "", NewError(ErrInvalidArgument, fmt.Sprintf("%s %q contains forbidden git ref character %q", field, ref, r))
		}
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return "", NewError(ErrInvalidArgument, fmt.Sprintf("invalid %s segment %q in %q", field, seg, ref))
		}
	}
	return ref, nil
}
