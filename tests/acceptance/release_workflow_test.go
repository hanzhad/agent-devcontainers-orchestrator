package acceptance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type releaseWorkflowSpec struct {
	Jobs map[string]releaseJobSpec `yaml:"jobs"`
}

type releaseJobSpec struct {
	Env   map[string]string `yaml:"env"`
	Steps []releaseStepSpec `yaml:"steps"`
}

type releaseStepSpec struct {
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
	With map[string]string `yaml:"with"`
}

func TestReleaseWorkflowBuildsADOBinaries(t *testing.T) {
	t.Parallel()

	workflowPath := filepath.Join("..", "..", ".github", "workflows", "release.yml")
	raw, err := os.ReadFile(workflowPath)
	if err != nil {
		t.Fatalf("read %s: %v", workflowPath, err)
	}

	var wf releaseWorkflowSpec
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse %s: %v", workflowPath, err)
	}

	job, ok := wf.Jobs["release"]
	if !ok {
		t.Fatalf("release workflow must define a release job")
	}

	expectedTargets := []struct {
		path   string
		goos   string
		goarch string
	}{
		{path: "dist/ado-linux-amd64", goos: "linux", goarch: "amd64"},
		{path: "dist/ado-linux-arm64", goos: "linux", goarch: "arm64"},
		{path: "dist/ado-darwin-amd64", goos: "darwin", goarch: "amd64"},
		{path: "dist/ado-darwin-arm64", goos: "darwin", goarch: "arm64"},
		{path: "dist/ado-windows-amd64.exe", goos: "windows", goarch: "amd64"},
	}

	var buildStep *releaseStepSpec
	var checksumStep *releaseStepSpec
	var publishStep *releaseStepSpec

	for i := range job.Steps {
		step := &job.Steps[i]
		if strings.Contains(step.Run, "go build") && strings.Contains(step.Run, "./cmd/ado") {
			buildStep = step
		}
		if strings.Contains(step.Run, "sha256sum") &&
			(strings.Contains(step.Run, "dist/SHA256SUMS") ||
				(strings.Contains(step.Run, "cd dist") && strings.Contains(step.Run, "SHA256SUMS"))) {
			checksumStep = step
		}
		if strings.HasPrefix(step.Uses, "softprops/action-gh-release@") {
			publishStep = step
		}
	}

	if buildStep == nil {
		t.Errorf("release job must include a step that builds ./cmd/ado with go build")
	} else {
		hasCGODisabled := strings.Contains(buildStep.Run, "CGO_ENABLED=0") ||
			buildStep.Env["CGO_ENABLED"] == "0" ||
			job.Env["CGO_ENABLED"] == "0"
		if !hasCGODisabled {
			t.Errorf("ado build step must disable CGO with CGO_ENABLED=0")
		}

		for _, target := range expectedTargets {
			hasExplicitBinary := strings.Contains(buildStep.Run, target.path)
			hasLoopTarget := strings.Contains(buildStep.Run, "dist/ado-") &&
				strings.Contains(buildStep.Run, target.goos+"/"+target.goarch) &&
				(target.goos != "windows" || strings.Contains(buildStep.Run, ".exe"))
			if !hasExplicitBinary && !hasLoopTarget {
				t.Errorf("ado build step must build %s (%s/%s)", target.path, target.goos, target.goarch)
			}
		}
	}

	if checksumStep == nil {
		t.Errorf("release job must include a step that generates dist/SHA256SUMS via sha256sum")
	}

	if publishStep == nil {
		t.Fatalf("release job must include a softprops/action-gh-release step")
	}

	attachedFiles := make(map[string]bool)
	for _, line := range strings.Split(publishStep.With["files"], "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			attachedFiles[trimmed] = true
		}
	}

	if !attachedFiles["dist/SHA256SUMS"] {
		t.Errorf("softprops/action-gh-release with.files must include dist/SHA256SUMS; got %q", publishStep.With["files"])
	}

	if !attachedFiles["dist/ado-*"] {
		for _, target := range expectedTargets {
			if !attachedFiles[target.path] {
				t.Errorf("softprops/action-gh-release with.files must include dist/ado-* or %s; got %q", target.path, publishStep.With["files"])
			}
		}
	}
}

func TestReleaseWorkflowPublishesUnifiedInstallersAndComposeChecksum(t *testing.T) {
	t.Parallel()

	workflowPath := filepath.Join("..", "..", ".github", "workflows", "release.yml")
	raw, err := os.ReadFile(workflowPath)
	if err != nil {
		t.Fatalf("read %s: %v", workflowPath, err)
	}

	rawStr := string(raw)
	for _, legacy := range []string{
		"deploy/install-mcp.sh",
		"deploy/install-mcp.ps1",
		"deploy/devcontainer-orchestrator.sh",
	} {
		if strings.Contains(rawStr, legacy) {
			t.Errorf("release workflow must not reference legacy artifact %s", legacy)
		}
	}

	var wf releaseWorkflowSpec
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatalf("parse %s: %v", workflowPath, err)
	}

	job, ok := wf.Jobs["release"]
	if !ok {
		t.Fatalf("release workflow must define a release job")
	}

	var checksumStep *releaseStepSpec
	var publishStep *releaseStepSpec
	copiesComposeToDist := false

	for i := range job.Steps {
		step := &job.Steps[i]
		if strings.Contains(step.Run, "cp") &&
			strings.Contains(step.Run, "deploy/docker-compose.yml") &&
			(strings.Contains(step.Run, "dist/docker-compose.yml") || strings.Contains(step.Run, "dist/")) {
			copiesComposeToDist = true
		}
		if strings.Contains(step.Run, "sha256sum") &&
			(strings.Contains(step.Run, "dist/SHA256SUMS") ||
				(strings.Contains(step.Run, "cd dist") && strings.Contains(step.Run, "SHA256SUMS"))) {
			checksumStep = step
		}
		if strings.HasPrefix(step.Uses, "softprops/action-gh-release@") {
			publishStep = step
		}
	}

	if !copiesComposeToDist {
		t.Errorf("release job must copy deploy/docker-compose.yml into dist/")
	}

	if checksumStep == nil {
		t.Errorf("release job must include a step that generates dist/SHA256SUMS via sha256sum")
	} else if !strings.Contains(checksumStep.Run, "ado-*") || !strings.Contains(checksumStep.Run, "docker-compose.yml") {
		t.Errorf("checksum step must hash docker-compose.yml alongside ado-* into dist/SHA256SUMS; got:\n%s", checksumStep.Run)
	}

	if publishStep == nil {
		t.Fatalf("release job must include a softprops/action-gh-release step")
	}

	attachedFiles := make(map[string]bool)
	for _, line := range strings.Split(publishStep.With["files"], "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			attachedFiles[trimmed] = true
		}
	}

	for _, required := range []string{"deploy/install.sh", "deploy/install.ps1"} {
		if !attachedFiles[required] {
			t.Errorf("softprops/action-gh-release with.files must include %s; got %q", required, publishStep.With["files"])
		}
	}

	if !attachedFiles["deploy/docker-compose.yml"] && !attachedFiles["dist/docker-compose.yml"] {
		t.Errorf("softprops/action-gh-release with.files must include deploy/docker-compose.yml or dist/docker-compose.yml; got %q", publishStep.With["files"])
	}
}
