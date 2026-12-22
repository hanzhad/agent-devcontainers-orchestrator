package selfupdate

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
)

// DefaultRepo is the canonical repository slug used for release downloads.
const DefaultRepo = "hanzhad/agent-devcontainers-orchestrator"

const maxSHA256SumsBytes = 1 << 20 // 1 MiB

// Options configures a self-update download and replacement run.
type Options struct {
	Version         string
	Repo            string
	DownloadBaseURL string
	TargetPath      string
	GOOS            string
	GOARCH          string
	HTTPClient      *http.Client
}

// Result summarizes a completed self-update operation.
type Result struct {
	Version       string `json:"version"`
	Asset         string `json:"asset"`
	TargetPath    string `json:"target_path"`
	SHA256        string `json:"sha256"`
	ReplacedInUse bool   `json:"replaced_in_use,omitempty"`
}

// ReplaceResult reports details about the binary replacement step.
type ReplaceResult struct {
	ReplacedInUse bool
}

type replaceHooks struct {
	forceRenameAside bool
	rename           func(oldPath, newPath string) error
	remove           func(path string) error
}

// AssetName returns the release artifact filename for the given OS and arch.
func AssetName(goos, goarch string) (string, error) {
	switch goos {
	case "linux", "darwin":
		switch goarch {
		case "amd64", "arm64":
			return fmt.Sprintf("ado-%s-%s", goos, goarch), nil
		}
	case "windows":
		switch goarch {
		case "amd64", "arm64":
			return fmt.Sprintf("ado-%s-%s.exe", goos, goarch), nil
		}
	}
	return "", fmt.Errorf("unsupported platform %s/%s", goos, goarch)
}

// ParseSHA256Sums extracts the expected SHA-256 hex digest for filename from
// the contents of a SHA256SUMS file.
func ParseSHA256Sums(content, filename string) (string, error) {
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(line) < 67 || line[64] != ' ' || (line[65] != ' ' && line[65] != '*') {
			continue
		}
		hash := line[:64]
		if !isHex64(hash) {
			continue
		}
		name := line[66:]
		if name == filename {
			return strings.ToLower(hash), nil
		}
	}
	return "", fmt.Errorf("checksum entry for %q not found in SHA256SUMS", filename)
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}

// CleanupStaleBackups removes <base>.old.* siblings in the target directory.
// Removal errors on individual files are ignored on a best-effort basis.
func CleanupStaleBackups(targetPath string) error {
	if strings.TrimSpace(targetPath) == "" {
		return nil
	}
	dir := filepath.Dir(targetPath)
	prefix := filepath.Base(targetPath) + ".old."
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if strings.HasPrefix(entry.Name(), prefix) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
	return nil
}

// ReplaceBinary replaces targetPath with tmpPath, sweeping stale backups and
// falling back to rename-aside when direct replacement fails or on Windows.
func ReplaceBinary(targetPath, tmpPath string) (ReplaceResult, error) {
	return replaceBinaryWithHooks(targetPath, tmpPath, replaceHooks{
		forceRenameAside: runtime.GOOS == "windows",
		rename:           os.Rename,
		remove:           os.Remove,
	})
}

func replaceBinaryWithHooks(targetPath, tmpPath string, hooks replaceHooks) (ReplaceResult, error) {
	if hooks.rename == nil {
		hooks.rename = os.Rename
	}
	if hooks.remove == nil {
		hooks.remove = os.Remove
	}

	_ = CleanupStaleBackups(targetPath)

	if !hooks.forceRenameAside {
		if err := hooks.rename(tmpPath, targetPath); err == nil {
			return ReplaceResult{}, nil
		}
	}

	suffix, err := randomHex(6)
	if err != nil {
		return ReplaceResult{}, fmt.Errorf("generate backup suffix: %w", err)
	}
	backupPath := targetPath + ".old." + suffix

	movedAside := false
	if _, statErr := os.Stat(targetPath); statErr == nil {
		if err := hooks.rename(targetPath, backupPath); err != nil {
			return ReplaceResult{}, fmt.Errorf("move existing binary aside: %w", err)
		}
		movedAside = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return ReplaceResult{}, fmt.Errorf("stat target binary: %w", statErr)
	}

	if err := hooks.rename(tmpPath, targetPath); err != nil {
		if movedAside {
			_ = hooks.rename(backupPath, targetPath)
		}
		return ReplaceResult{}, fmt.Errorf("install replacement binary: %w", err)
	}

	if movedAside {
		if err := hooks.remove(backupPath); err != nil {
			return ReplaceResult{ReplacedInUse: true}, nil
		}
	}
	return ReplaceResult{}, nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func validateVersion(version string) error {
	if strings.Contains(version, "..") {
		return fmt.Errorf("invalid version %q: path traversal is not allowed", version)
	}
	for _, r := range version {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return fmt.Errorf("invalid version %q: whitespace and control characters are not allowed", version)
		}
		if r == '/' || r == '\\' {
			return fmt.Errorf("invalid version %q: path separators are not allowed", version)
		}
	}
	return nil
}

// Run downloads the release binary and SHA256SUMS, verifies the digest, and
// replaces TargetPath atomically.
func Run(ctx context.Context, opts Options) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	asset, err := AssetName(goos, goarch)
	if err != nil {
		return Result{}, err
	}

	ver := opts.Version
	if ver != "" {
		if err := validateVersion(ver); err != nil {
			return Result{}, err
		}
	}

	repo := strings.TrimSpace(opts.Repo)
	if repo == "" {
		repo = DefaultRepo
	}

	releaseBase := buildReleaseBaseURL(opts.DownloadBaseURL, repo, ver)

	targetPath := strings.TrimSpace(opts.TargetPath)
	if targetPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return Result{}, fmt.Errorf("resolve executable path: %w", err)
		}
		targetPath = exe
	}

	client := opts.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}

	sumsBytes, err := fetchSHA256Sums(ctx, client, releaseBase+"/SHA256SUMS")
	if err != nil {
		return Result{}, err
	}
	expectedSum, err := ParseSHA256Sums(string(sumsBytes), asset)
	if err != nil {
		return Result{}, err
	}

	tmpPath, actualSum, err := downloadAndHash(ctx, client, releaseBase+"/"+asset, filepath.Dir(targetPath))
	if err != nil {
		return Result{}, err
	}
	if actualSum != expectedSum {
		_ = os.Remove(tmpPath)
		return Result{}, fmt.Errorf("sha256 mismatch for %s: got %s, want %s", asset, actualSum, expectedSum)
	}

	if goos != "windows" {
		if err := os.Chmod(tmpPath, 0o755); err != nil {
			_ = os.Remove(tmpPath)
			return Result{}, fmt.Errorf("chmod replacement binary: %w", err)
		}
	}

	rep, err := ReplaceBinary(targetPath, tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return Result{}, err
	}

	resolvedVersion := ver
	if resolvedVersion == "" {
		resolvedVersion = "latest"
	}
	return Result{
		Version:       resolvedVersion,
		Asset:         asset,
		TargetPath:    targetPath,
		SHA256:        actualSum,
		ReplacedInUse: rep.ReplacedInUse,
	}, nil
}

func buildReleaseBaseURL(downloadBaseURL, repo, ver string) string {
	base := strings.TrimRight(strings.TrimSpace(downloadBaseURL), "/")
	if base != "" {
		if ver == "" {
			return base + "/latest"
		}
		return base + "/" + ver
	}
	if ver == "" {
		return fmt.Sprintf("https://github.com/%s/releases/latest/download", repo)
	}
	return fmt.Sprintf("https://github.com/%s/releases/download/%s", repo, ver)
}

func fetchSHA256Sums(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build SHA256SUMS request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download SHA256SUMS: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download SHA256SUMS: unexpected HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSHA256SumsBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read SHA256SUMS: %w", err)
	}
	if len(data) > maxSHA256SumsBytes {
		return nil, fmt.Errorf("SHA256SUMS exceeds maximum size of %d bytes", maxSHA256SumsBytes)
	}
	return bytes.Clone(data), nil
}

func downloadAndHash(ctx context.Context, client *http.Client, url, dir string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", "", fmt.Errorf("build asset request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("download asset: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("download asset: unexpected HTTP %d", resp.StatusCode)
	}

	tmpFile, err := os.CreateTemp(dir, ".ado-upgrade-*")
	if err != nil {
		return "", "", fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmpFile.Name()

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmpFile, h), resp.Body); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("write temp binary: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("close temp binary: %w", err)
	}
	return tmpPath, hex.EncodeToString(h.Sum(nil)), nil
}
