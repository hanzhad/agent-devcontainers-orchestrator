package acceptance

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func hasWorkingPython3() bool {
	if _, err := exec.LookPath("python3"); err != nil {
		return false
	}
	cmd := exec.Command("python3", "-c", "import json")
	return cmd.Run() == nil
}

func TestMCPInstaller_BashSuite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping POSIX bash installer suite on windows")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, jqErr := exec.LookPath("jq"); !hasWorkingPython3() && jqErr != nil {
		t.Skip("neither working python3 nor jq available")
	}

	root := repoRootDir(t)
	scriptPath := filepath.Join(root, "tests", "install_mcp_sh_test.sh")
	cmd := exec.Command("bash", scriptPath)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install_mcp_sh_test.sh failed: %v\n%s", err, string(out))
	}
}

func TestMCPInstaller_PowerShellSuite(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("skipping Windows PowerShell installer suite on non-windows OS")
	}
	if _, err := exec.LookPath("powershell.exe"); err != nil {
		t.Skip("powershell.exe not available")
	}

	root := repoRootDir(t)
	scriptPath := filepath.Join(root, "tests", "install_mcp_ps1_test.ps1")
	cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", scriptPath)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("install_mcp_ps1_test.ps1 failed: %v\n%s", err, string(out))
	}
}
