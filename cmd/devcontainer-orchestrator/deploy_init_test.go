package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestDaemonDeployConfigReapsZombies(t *testing.T) {
	dockerfilePath := filepath.Join("..", "..", "deploy", "Dockerfile")
	dockerfileBytes, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatalf("read %s: %v", dockerfilePath, err)
	}
	dockerfile := string(dockerfileBytes)
	if !strings.Contains(dockerfile, "tini") {
		t.Fatalf("%s must install tini for PID 1 zombie reaping", dockerfilePath)
	}
	wantEntrypoint := `ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/devcontainer-orchestrator"]`
	if !strings.Contains(dockerfile, wantEntrypoint) {
		t.Fatalf("%s must wrap ENTRYPOINT with tini (%s)", dockerfilePath, wantEntrypoint)
	}

	composePath := filepath.Join("..", "..", "deploy", "docker-compose.yml")
	composeBytes, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatalf("read %s: %v", composePath, err)
	}
	var compose struct {
		Services map[string]struct {
			Init bool `yaml:"init"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(composeBytes, &compose); err != nil {
		t.Fatalf("parse %s: %v", composePath, err)
	}
	svc, ok := compose.Services["devcontainer-orchestrator"]
	if !ok {
		t.Fatalf("%s missing services.devcontainer-orchestrator", composePath)
	}
	if !svc.Init {
		t.Fatalf("%s services.devcontainer-orchestrator must set init: true", composePath)
	}
}
