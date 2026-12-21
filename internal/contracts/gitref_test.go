package contracts

import "testing"

func TestValidateGitBranchRef(t *testing.T) {
	t.Run("accepts valid branch names and empty ref", func(t *testing.T) {
		valid := []struct {
			raw  string
			want string
		}{
			{raw: "", want: ""},
			{raw: "   ", want: ""},
			{raw: "main", want: "main"},
			{raw: "  main  ", want: "main"},
			{raw: "staging/feature-x", want: "staging/feature-x"},
			{raw: "release/v1.2.3-rc1", want: "release/v1.2.3-rc1"},
			{raw: "team_a/issue-31.fix", want: "team_a/issue-31.fix"},
		}
		for _, tc := range valid {
			got, err := ValidateGitBranchRef("base_ref", tc.raw)
			if err != nil {
				t.Fatalf("ValidateGitBranchRef(%q) unexpected error: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("ValidateGitBranchRef(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		}
	})

	t.Run("rejects malformed refs with ERR_INVALID_ARGUMENT", func(t *testing.T) {
		invalid := []struct {
			name string
			raw  string
		}{
			{name: "single dash flag injection", raw: "-foo"},
			{name: "double dash flag injection", raw: "--upload-pack=evil"},
			{name: "parent traversal", raw: "../main"},
			{name: "double dot range", raw: "a..b"},
			{name: "embedded space", raw: "staging feature"},
			{name: "tab character", raw: "staging\tfeature"},
			{name: "newline character", raw: "staging\nfeature"},
			{name: "nul control character", raw: "staging\x00feature"},
			{name: "del control character", raw: "staging\x7ffeature"},
			{name: "tilde character", raw: "main~1"},
			{name: "caret character", raw: "main^2"},
			{name: "colon character", raw: "origin:main"},
			{name: "question mark", raw: "feat?1"},
			{name: "asterisk wildcard", raw: "feat/*"},
			{name: "open bracket", raw: "feat[1]"},
			{name: "backslash", raw: `staging\feature`},
			{name: "reflog sequence", raw: "main@{0}"},
			{name: "lock suffix", raw: "staging/feature.lock"},
			{name: "segment lock suffix", raw: "staging.lock/feature"},
			{name: "leading slash", raw: "/staging/feature"},
			{name: "trailing slash", raw: "staging/feature/"},
			{name: "consecutive slashes", raw: "staging//feature"},
			{name: "leading dot", raw: ".hidden"},
			{name: "segment leading dot", raw: "staging/.hidden"},
			{name: "trailing dot", raw: "staging/feature."},
			{name: "bare at sign", raw: "@"},
		}
		for _, tc := range invalid {
			t.Run(tc.name, func(t *testing.T) {
				got, err := ValidateGitBranchRef("base_ref", tc.raw)
				if !IsCode(err, ErrInvalidArgument) {
					t.Fatalf("ValidateGitBranchRef(%q) = (%q, %v), want %s", tc.raw, got, err, ErrInvalidArgument)
				}
			})
		}
	})
}
