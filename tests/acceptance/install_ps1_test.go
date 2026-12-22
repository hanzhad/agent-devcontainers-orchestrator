package acceptance

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestInstallPS1Contracts(t *testing.T) {
	root := repoRootDir(t)
	installerPath := filepath.Join(root, "deploy", "install.ps1")
	data, err := os.ReadFile(installerPath)
	if err != nil {
		t.Fatalf("read deploy/install.ps1: %v", err)
	}
	src := string(data)
	if strings.TrimSpace(src) == "" {
		t.Fatal("deploy/install.ps1 must be non-empty")
	}

	requiredTokens := []string{
		"#Requires -Version 5.1",
		"$Detect",
		"$Json",
		"$Yes",
		"$DryRun",
		"SHA256SUMS",
		"Utf8NoBom",
		"ReadAllText",
		"ReadAllLines",
		"mcp_servers.",
		"opencode",
		"Invalid role",
		"Invalid transport",
		"socket_path",
		"agent-devcontainers-orchestrator",
	}
	for _, tok := range requiredTokens {
		if !strings.Contains(src, tok) {
			t.Errorf("deploy/install.ps1 missing required token %q", tok)
		}
	}

	ps7Only := regexp.MustCompile(`(\?\?|\?\.|&&|\|\||-AsHashtable)`)
	if m := ps7Only.FindString(src); m != "" {
		t.Errorf("deploy/install.ps1 contains PowerShell 7-only syntax %q", m)
	}

	if strings.Contains(src, "Get-Content") {
		t.Error("deploy/install.ps1 must use explicit UTF-8 .NET file reads instead of Get-Content")
	}

	for _, badKey := range []string{"$cfgObj['socket']", "$cfgObj['wsl_distro']", "$cfgObj['core_dir']"} {
		if strings.Contains(src, badKey) {
			t.Errorf("deploy/install.ps1 writes unknown clientcfg.Config key %q", badKey)
		}
	}

	lines := strings.Count(src, "\n")
	if lines > 500 {
		t.Errorf("deploy/install.ps1 has %d lines; expected <= 500", lines)
	}
}
