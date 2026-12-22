package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestAssetNameSupportedAndUnsupported(t *testing.T) {
	supported := []struct {
		goos   string
		goarch string
		want   string
	}{
		{"linux", "amd64", "ado-linux-amd64"},
		{"linux", "arm64", "ado-linux-arm64"},
		{"darwin", "amd64", "ado-darwin-amd64"},
		{"darwin", "arm64", "ado-darwin-arm64"},
		{"windows", "amd64", "ado-windows-amd64.exe"},
		{"windows", "arm64", "ado-windows-arm64.exe"},
	}
	for _, tc := range supported {
		t.Run(tc.goos+"_"+tc.goarch, func(t *testing.T) {
			got, err := AssetName(tc.goos, tc.goarch)
			if err != nil {
				t.Fatalf("AssetName(%q, %q) unexpected error: %v", tc.goos, tc.goarch, err)
			}
			if got != tc.want {
				t.Fatalf("AssetName(%q, %q) = %q, want %q", tc.goos, tc.goarch, got, tc.want)
			}
		})
	}

	unsupported := []struct {
		goos   string
		goarch string
	}{
		{"freebsd", "amd64"},
		{"linux", "386"},
		{"windows", "arm"},
		{"", "amd64"},
		{"linux", ""},
	}
	for _, tc := range unsupported {
		t.Run("unsupported_"+tc.goos+"_"+tc.goarch, func(t *testing.T) {
			got, err := AssetName(tc.goos, tc.goarch)
			if err == nil {
				t.Fatalf("AssetName(%q, %q) = %q, want error", tc.goos, tc.goarch, got)
			}
		})
	}
}

func TestParseSHA256Sums(t *testing.T) {
	linuxHash := strings.Repeat("a", 64)
	winHash := strings.Repeat("b", 64)
	content := strings.Join([]string{
		"",
		"# comment line",
		"not-a-valid-line",
		"deadbeef  ado-short",
		fmt.Sprintf("%s  ado-linux-amd64", linuxHash),
		fmt.Sprintf("%s *ado-windows-amd64.exe", winHash),
	}, "\n")

	t.Run("double_space_format", func(t *testing.T) {
		got, err := ParseSHA256Sums(content, "ado-linux-amd64")
		if err != nil {
			t.Fatalf("ParseSHA256Sums error: %v", err)
		}
		if got != linuxHash {
			t.Fatalf("got %q, want %q", got, linuxHash)
		}
	})

	t.Run("star_binary_format", func(t *testing.T) {
		got, err := ParseSHA256Sums(content, "ado-windows-amd64.exe")
		if err != nil {
			t.Fatalf("ParseSHA256Sums error: %v", err)
		}
		if got != winHash {
			t.Fatalf("got %q, want %q", got, winHash)
		}
	})

	t.Run("missing_entry", func(t *testing.T) {
		got, err := ParseSHA256Sums(content, "ado-darwin-arm64")
		if err == nil {
			t.Fatalf("ParseSHA256Sums returned %q, want error for missing entry", got)
		}
	})
}

func TestCleanupStaleBackups(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ado")
	stale1 := filepath.Join(dir, "ado.old.1")
	stale2 := filepath.Join(dir, "ado.old.12345")
	unrelated := filepath.Join(dir, "other.old.1")
	sibling := filepath.Join(dir, "ado.bak")

	for _, p := range []string{target, stale1, stale2, unrelated, sibling} {
		if err := os.WriteFile(p, []byte("data"), 0o755); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	if err := CleanupStaleBackups(target); err != nil {
		t.Fatalf("CleanupStaleBackups error: %v", err)
	}

	for _, removed := range []string{stale1, stale2} {
		if _, err := os.Stat(removed); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be removed, stat err=%v", removed, err)
		}
	}
	for _, kept := range []string{target, unrelated, sibling} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to remain, stat err=%v", kept, err)
		}
	}
}

func TestReplaceBinaryAndCleanup(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ado")
	tmp := filepath.Join(dir, "ado.tmp")
	stale := filepath.Join(dir, "ado.old.99")

	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.WriteFile(stale, []byte("stale"), 0o755); err != nil {
		t.Fatalf("write stale: %v", err)
	}
	if err := os.WriteFile(tmp, []byte("new-binary"), 0o755); err != nil {
		t.Fatalf("write tmp: %v", err)
	}

	res, err := ReplaceBinary(target, tmp)
	if err != nil {
		t.Fatalf("ReplaceBinary error: %v", err)
	}
	if res.ReplacedInUse {
		t.Fatalf("expected ReplacedInUse=false on clean replace")
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(got) != "new-binary" {
		t.Fatalf("target content = %q, want %q", string(got), "new-binary")
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale backup %s to be cleaned, stat err=%v", stale, err)
	}
}

func TestReplaceBinaryWithHooksRenameAsideAndLockedBackup(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ado")
	tmp := filepath.Join(dir, "ado.tmp")
	if err := os.WriteFile(target, []byte("old-exe"), 0o755); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.WriteFile(tmp, []byte("new-exe"), 0o755); err != nil {
		t.Fatalf("write tmp: %v", err)
	}

	var renamedPaths [][2]string
	removeErr := errors.New("access denied: file in use")
	res, err := replaceBinaryWithHooks(target, tmp, replaceHooks{
		forceRenameAside: true,
		rename: func(oldPath, newPath string) error {
			renamedPaths = append(renamedPaths, [2]string{oldPath, newPath})
			return os.Rename(oldPath, newPath)
		},
		remove: func(path string) error {
			if strings.Contains(filepath.Base(path), ".old.") {
				return removeErr
			}
			return os.Remove(path)
		},
	})
	if err != nil {
		t.Fatalf("replaceBinaryWithHooks error: %v", err)
	}
	if !res.ReplacedInUse {
		t.Fatalf("expected ReplacedInUse=true when removing backup fails")
	}
	if len(renamedPaths) < 2 {
		t.Fatalf("expected at least 2 renames (aside + install), got %d", len(renamedPaths))
	}
	if renamedPaths[0][0] != target || !strings.HasPrefix(filepath.Base(renamedPaths[0][1]), "ado.old.") {
		t.Fatalf("expected first rename to move target aside to ado.old.*, got %v", renamedPaths[0])
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read target: %v", err)
	}
	if string(got) != "new-exe" {
		t.Fatalf("target content = %q, want %q", string(got), "new-exe")
	}
}

func TestReplaceBinaryWithHooksRollbackOnMoveFailure(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "ado")
	tmp := filepath.Join(dir, "ado.tmp")
	if err := os.WriteFile(target, []byte("original-exe"), 0o755); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.WriteFile(tmp, []byte("broken-new-exe"), 0o755); err != nil {
		t.Fatalf("write tmp: %v", err)
	}

	moveErr := errors.New("simulated move failure")
	_, err := replaceBinaryWithHooks(target, tmp, replaceHooks{
		forceRenameAside: true,
		rename: func(oldPath, newPath string) error {
			if oldPath == tmp && newPath == target {
				return moveErr
			}
			return os.Rename(oldPath, newPath)
		},
		remove: os.Remove,
	})
	if err == nil {
		t.Fatalf("expected error when moving tmp into target fails")
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("read target after rollback: %v", readErr)
	}
	if string(got) != "original-exe" {
		t.Fatalf("target content after rollback = %q, want %q", string(got), "original-exe")
	}
}

func TestRunSuccessChecksumMismatchAnd404(t *testing.T) {
	asset, err := AssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatalf("AssetName for current platform: %v", err)
	}
	goodBytes := []byte("#!/bin/sh\necho upgraded\n")
	goodSum := sha256Hex(goodBytes)

	t.Run("valid_checksum", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1.2.3/SHA256SUMS":
				_, _ = fmt.Fprintf(w, "%s  %s\n", goodSum, asset)
			case "/v1.2.3/" + asset:
				_, _ = w.Write(goodBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		dir := t.TempDir()
		target := filepath.Join(dir, "ado")
		if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
			t.Fatalf("write target: %v", err)
		}

		res, err := Run(context.Background(), Options{
			Version:         "v1.2.3",
			DownloadBaseURL: srv.URL,
			TargetPath:      target,
			GOOS:            runtime.GOOS,
			GOARCH:          runtime.GOARCH,
		})
		if err != nil {
			t.Fatalf("Run error: %v", err)
		}
		if res.Version != "v1.2.3" || res.Asset != asset || res.SHA256 != goodSum {
			t.Fatalf("unexpected Run result: %+v", res)
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read target: %v", err)
		}
		if string(got) != string(goodBytes) {
			t.Fatalf("target content mismatch: got %q, want %q", string(got), string(goodBytes))
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(target)
			if err != nil {
				t.Fatalf("stat target: %v", err)
			}
			if info.Mode().Perm()&0o111 == 0 {
				t.Fatalf("expected executable mode, got %v", info.Mode().Perm())
			}
		}
	})

	t.Run("checksum_mismatch_leaves_existing_untouched", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1.2.3/SHA256SUMS":
				_, _ = fmt.Fprintf(w, "%s  %s\n", strings.Repeat("0", 64), asset)
			case "/v1.2.3/" + asset:
				_, _ = w.Write(goodBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		dir := t.TempDir()
		target := filepath.Join(dir, "ado")
		if err := os.WriteFile(target, []byte("keep-me"), 0o755); err != nil {
			t.Fatalf("write target: %v", err)
		}

		_, err := Run(context.Background(), Options{
			Version:         "v1.2.3",
			DownloadBaseURL: srv.URL,
			TargetPath:      target,
			GOOS:            runtime.GOOS,
			GOARCH:          runtime.GOARCH,
		})
		if err == nil {
			t.Fatalf("expected error on checksum mismatch")
		}
		got, readErr := os.ReadFile(target)
		if readErr != nil {
			t.Fatalf("read target: %v", readErr)
		}
		if string(got) != "keep-me" {
			t.Fatalf("target was modified on mismatch: got %q", string(got))
		}
	})

	t.Run("http_404_leaves_existing_untouched", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		defer srv.Close()

		dir := t.TempDir()
		target := filepath.Join(dir, "ado")
		if err := os.WriteFile(target, []byte("keep-me-404"), 0o755); err != nil {
			t.Fatalf("write target: %v", err)
		}

		_, err := Run(context.Background(), Options{
			Version:         "v9.9.9",
			DownloadBaseURL: srv.URL,
			TargetPath:      target,
			GOOS:            runtime.GOOS,
			GOARCH:          runtime.GOARCH,
		})
		if err == nil {
			t.Fatalf("expected error on HTTP 404")
		}
		got, readErr := os.ReadFile(target)
		if readErr != nil {
			t.Fatalf("read target: %v", readErr)
		}
		if string(got) != "keep-me-404" {
			t.Fatalf("target was modified on 404: got %q", string(got))
		}
	})
}

func TestRunRejectsInvalidVersion(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	dir := t.TempDir()
	target := filepath.Join(dir, "ado")
	invalid := []string{
		"../evil",
		"v1.0.0 with space",
		"v1.0.0\nline",
		"v1.0.0\x00null",
		"v1/../../secret",
	}
	for _, ver := range invalid {
		t.Run("invalid_"+strings.ReplaceAll(ver, "\x00", "NUL"), func(t *testing.T) {
			_, err := Run(context.Background(), Options{
				Version:         ver,
				DownloadBaseURL: srv.URL,
				TargetPath:      target,
				GOOS:            runtime.GOOS,
				GOARCH:          runtime.GOARCH,
			})
			if err == nil {
				t.Fatalf("expected error for invalid version %q", ver)
			}
		})
	}
}
