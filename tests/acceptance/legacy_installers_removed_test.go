package acceptance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLegacyInstallersRemoved(t *testing.T) {
	t.Parallel()

	rootDir := filepath.Join("..", "..")
	legacyPaths := []string{
		filepath.Join("deploy", "install-mcp.sh"),
		filepath.Join("deploy", "install-mcp.ps1"),
		filepath.Join("deploy", "devcontainer-orchestrator.sh"),
		filepath.Join("tests", "install_mcp_sh_test.sh"),
		filepath.Join("tests", "install_mcp_ps1_test.ps1"),
	}

	for _, rel := range legacyPaths {
		fullPath := filepath.Join(rootDir, rel)
		if _, err := os.Stat(fullPath); err == nil {
			t.Errorf("legacy file %s must be removed", filepath.ToSlash(rel))
		} else if !os.IsNotExist(err) {
			t.Errorf("stat %s: %v", filepath.ToSlash(rel), err)
		}
	}

	contractsPath := filepath.Join(rootDir, "scripts", "check-contracts.sh")
	raw, err := os.ReadFile(contractsPath)
	if err != nil {
		t.Fatalf("read %s: %v", contractsPath, err)
	}

	var bannedLegacyLine string
	var ideAllowedLine string
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "BANNED_LEGACY_PATTERN=") {
			bannedLegacyLine = trimmed
		}
		if strings.HasPrefix(trimmed, "IDE_ALLOWED_PATH_REGEX=") {
			ideAllowedLine = trimmed
		}
	}

	if bannedLegacyLine == "" {
		t.Fatalf("scripts/check-contracts.sh must define BANNED_LEGACY_PATTERN")
	}
	if ideAllowedLine == "" {
		t.Fatalf("scripts/check-contracts.sh must define IDE_ALLOWED_PATH_REGEX")
	}

	if !strings.Contains(bannedLegacyLine, "install-mcp") {
		t.Errorf("BANNED_LEGACY_PATTERN must ban install-mcp; got %s", bannedLegacyLine)
	}
	if !strings.Contains(bannedLegacyLine, `devcontainer-orchestrator\.sh`) {
		t.Errorf(`BANNED_LEGACY_PATTERN must ban devcontainer-orchestrator\.sh; got %s`, bannedLegacyLine)
	}
	if strings.Contains(ideAllowedLine, "install-mcp") {
		t.Errorf("IDE_ALLOWED_PATH_REGEX must not list install-mcp; got %s", ideAllowedLine)
	}
}
