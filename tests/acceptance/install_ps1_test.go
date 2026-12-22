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

func extractPSFunction(t *testing.T, src, funcName string) string {
	t.Helper()
	marker := "function " + funcName + " {"
	start := strings.Index(src, marker)
	if start < 0 {
		t.Fatalf("deploy/install.ps1 missing %q", marker)
	}
	depth := 0
	for i := start; i < len(src); i++ {
		switch src[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[start : i+1]
			}
		}
	}
	t.Fatalf("unterminated function %s in deploy/install.ps1", funcName)
	return ""
}

func TestInstallPS1PS51CompatibilityContracts(t *testing.T) {
	t.Parallel()

	root := repoRootDir(t)
	installerPath := filepath.Join(root, "deploy", "install.ps1")
	raw, err := os.ReadFile(installerPath)
	if err != nil {
		t.Fatalf("read %s: %v", installerPath, err)
	}
	src := string(raw)

	unaryCommaReturn := regexp.MustCompile(`(?m)\breturn\s*,`)
	for _, fnName := range []string{"Get-DetectedClients", "Normalize-Clients"} {
		body := extractPSFunction(t, src, fnName)
		if unaryCommaReturn.MatchString(body) {
			t.Errorf("%s must not use unary-comma 'return ,' which causes nested arrays in PowerShell 5.1:\n%s", fnName, body)
		}
	}

	writeAtomicBody := extractPSFunction(t, src, "Write-FileAtomic")
	if !strings.Contains(writeAtomicBody, "[System.IO.File]::Replace") {
		t.Errorf("Write-FileAtomic must use [System.IO.File]::Replace when replacing an existing destination in PowerShell 5.1:\n%s", writeAtomicBody)
	}
	if strings.Contains(writeAtomicBody, "Move-Item -LiteralPath $tmp -Destination $DestPath -Force") &&
		!strings.Contains(writeAtomicBody, "Test-Path") {
		t.Errorf("Write-FileAtomic must not rely on bare Move-Item -Force to overwrite an existing destination:\n%s", writeAtomicBody)
	}
	if !strings.Contains(writeAtomicBody, "[System.IO.File]::Move($DestPath,") ||
		!strings.Contains(writeAtomicBody, ".old.") {
		t.Errorf("Write-FileAtomic must rename existing destination aside with .old. backup suffix via [System.IO.File]::Move($DestPath, ...):\n%s", writeAtomicBody)
	}
	if strings.Contains(writeAtomicBody, "[System.IO.File]::Copy($tmp, $DestPath, $true)") {
		t.Errorf("Write-FileAtomic must not fall back to overwriting destination with [System.IO.File]::Copy($tmp, $DestPath, $true):\n%s", writeAtomicBody)
	}
	if !strings.Contains(writeAtomicBody, "*.old.*") && !strings.Contains(writeAtomicBody, ".old.*") {
		t.Errorf("Write-FileAtomic must clean up stale .old.* backup files:\n%s", writeAtomicBody)
	}
}
