package config

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func TestStripJSONCPreservesURLStringsAndLines(t *testing.T) {
	input := []byte("{\n  // line comment\n  \"url\": \"https://example.com/a//b/*c*/\",\n  /* block\n     comment */\n  \"arr\": [1, 2,],\n}\n")
	m, err := ParseJSONCMap(input)
	if err != nil {
		t.Fatalf("ParseJSONCMap failed: %v", err)
	}
	if m["url"] != "https://example.com/a//b/*c*/" {
		t.Fatalf("unexpected url: %v", m["url"])
	}
	if ln := FindJSONKeyLine(input, "arr"); ln != 6 {
		t.Fatalf("expected arr on line 6, got %d", ln)
	}
}

func TestParseMemoryBytes(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"", DefaultSlotMemoryBytes},
		{"4gb", 4 * 1024 * 1024 * 1024},
		{"2GiB", 2 * 1024 * 1024 * 1024},
		{"512mb", 512 * 1024 * 1024},
		{"1024k", 1024 * 1024},
	}
	for _, tc := range cases {
		got, err := ParseMemoryBytes(tc.in)
		if err != nil {
			t.Fatalf("ParseMemoryBytes(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("ParseMemoryBytes(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
	if _, err := ParseMemoryBytes("0gb"); err == nil {
		t.Fatal("expected error for 0gb")
	}
}

func TestDiscoverAndDeepMergeNormalizesPaths(t *testing.T) {
	tmp := t.TempDir()
	devDir := filepath.Join(tmp, ".devcontainer")
	agentDir := filepath.Join(devDir, "agent-devcontainer")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}

	baseCompose := filepath.Join(devDir, "docker-compose.yml")
	if err := os.WriteFile(baseCompose, []byte("services:\n  app:\n    image: node:24\n    ports:\n      - \"3000:3000\"\n  db:\n    image: postgres:16\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	overrideCompose := filepath.Join(agentDir, "docker-compose.override.yml")
	if err := os.WriteFile(overrideCompose, []byte("services:\n  app:\n    shm_size: \"512mb\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	baseJSON := `{
  // team config
  "name": "team-app",
  "dockerComposeFile": "docker-compose.yml",
  "service": "app",
  "forwardPorts": [3000],
  "containerEnv": {"APP_ENV": "dev", "LOG_LEVEL": "info"},
  "mounts": ["source=shared-pnpm-store,target=/home/vscode/.local/share/pnpm/store,type=volume"],
}`
	overlayJSON := `{
  "dockerComposeFile": ["../docker-compose.yml", "docker-compose.override.yml"],
  "forwardPorts": [3000, 5432],
  "containerEnv": {"LOG_LEVEL": "debug", "EXTRA": "1"},
  "hostRequirements": {"memory": "4gb"},
  "customizations": {
    "codespaces": {
      "repositories": {
        "owner/shared-docs": {"permissions": {"contents": "read"}},
        "owner/backend-api": {"permissions": {"contents": "write"}}
      }
    },
    "agentDevcontainer": {
      "firewallExtraDomains": ["api.stripe.com"],
      "dataVolumes": ["pg-data"]
    }
  }
}`
	if err := os.WriteFile(filepath.Join(devDir, "devcontainer.json"), []byte(baseJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "devcontainer.json"), []byte(overlayJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	loader := NewLoader()
	disc, err := loader.Discover(context.Background(), tmp, "")
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}

	if len(disc.ComposeFiles) != 2 {
		t.Fatalf("expected 2 deduplicated compose files, got %v", disc.ComposeFiles)
	}
	if disc.ComposeFiles[0] != baseCompose || disc.ComposeFiles[1] != overrideCompose {
		t.Fatalf("unexpected compose files: %v", disc.ComposeFiles)
	}
	if disc.Merged.ContainerEnv["APP_ENV"] != "dev" || disc.Merged.ContainerEnv["LOG_LEVEL"] != "debug" {
		t.Fatalf("unexpected merged containerEnv: %v", disc.Merged.ContainerEnv)
	}
	if len(disc.Merged.ForwardPorts) != 2 {
		t.Fatalf("expected 2 merged forwardPorts, got %v", disc.Merged.ForwardPorts)
	}
	if disc.Merged.HostRequirements.MemoryBytes != 4*1024*1024*1024 {
		t.Fatalf("unexpected memory bytes: %d", disc.Merged.HostRequirements.MemoryBytes)
	}
	if len(disc.AdditionalRepos) != 2 {
		t.Fatalf("expected 2 additional repos, got %v", disc.AdditionalRepos)
	}
	if disc.AdditionalRepos[0].Name != "backend-api" || disc.AdditionalRepos[0].Mode != contracts.RepoModeRW {
		t.Fatalf("unexpected first additional repo: %+v", disc.AdditionalRepos[0])
	}
	if disc.AdditionalRepos[1].Name != "shared-docs" || disc.AdditionalRepos[1].Mode != contracts.RepoModeRO {
		t.Fatalf("unexpected second additional repo: %+v", disc.AdditionalRepos[1])
	}

	stateDir := t.TempDir()
	plan, err := loader.GenerateSlotConfig(context.Background(), disc, contracts.ComposeGenOptions{
		SlotID:          "slot-1",
		StateDir:        stateDir,
		MainRepoName:    "my-app",
		WorkspaceVolume: "ws-slot-1",
		NetworkName:     "net-slot-1",
		GatewayHost:     "gateway-slot-1",
		GatewayPort:     3128,
		MemoryBytes:     disc.Merged.HostRequirements.MemoryBytes,
		CgroupParent:    "/agent-pool.slice",
		Revision:        "deadbeef",
		DataVolumes:     []string{"pg-data"},
	})
	if err != nil {
		t.Fatalf("GenerateSlotConfig failed: %v", err)
	}

	// Verify static ports stripped from sanitized compose copy.
	sanBytes, err := os.ReadFile(plan.SanitizedComposeFiles[0])
	if err != nil {
		t.Fatal(err)
	}
	var sanDoc map[string]any
	if err := yaml.Unmarshal(sanBytes, &sanDoc); err != nil {
		t.Fatal(err)
	}
	appSvc := sanDoc["services"].(map[string]any)["app"].(map[string]any)
	if _, hasPorts := appSvc["ports"]; hasPorts {
		t.Fatal("expected static ports to be stripped from sanitized compose")
	}

	// Verify override compose injects network + alias on primary service, proxy, memory, cgroup, labels, and workspace volume.
	ovBytes, err := os.ReadFile(plan.OverrideComposeFile)
	if err != nil {
		t.Fatal(err)
	}
	ovStr := string(ovBytes)
	for _, want := range []string{
		"http://gateway-slot-1:3128",
		"net-slot-1",
		"ws-slot-1:/workspaces",
		"/agent-pool.slice",
		"agent-devcontainer.slot: slot-1",
		"org.opencontainers.image.revision: deadbeef",
	} {
		if !strings.Contains(ovStr, want) {
			t.Fatalf("override compose missing %q:\n%s", want, ovStr)
		}
	}
	var ovDoc map[string]any
	if err := yaml.Unmarshal(ovBytes, &ovDoc); err != nil {
		t.Fatal(err)
	}
	svcs := ovDoc["services"].(map[string]any)
	appNets := svcs["app"].(map[string]any)["networks"].(map[string]any)
	aliases := appNets["slot_internal"].(map[string]any)["aliases"].([]any)
	if len(aliases) != 1 || aliases[0] != "slot-slot-1" {
		t.Fatalf("expected primary service alias slot-slot-1, got %v", aliases)
	}
	dbNets, ok := svcs["db"].(map[string]any)["networks"].([]any)
	if !ok || len(dbNets) != 1 || dbNets[0] != "slot_internal" {
		t.Fatalf("expected non-primary service db networks [slot_internal], got %#v", svcs["db"].(map[string]any)["networks"])
	}
	ovVols, ok := ovDoc["volumes"].(map[string]any)
	if !ok {
		t.Fatalf("expected override compose volumes map, got %#v", ovDoc["volumes"])
	}
	pgVol, ok := ovVols["pg-data"].(map[string]any)
	if !ok || pgVol["external"] != true || pgVol["name"] != "ado-data-slot-1-pg-data" {
		t.Fatalf("expected slot-scoped external data volume pg-data -> ado-data-slot-1-pg-data, got %#v", ovVols["pg-data"])
	}

	// Verify generated devcontainer.json references sanitized compose files + override.
	dcBytes, err := os.ReadFile(plan.DevcontainerJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	var dcMap map[string]any
	if err := json.Unmarshal(dcBytes, &dcMap); err != nil {
		t.Fatal(err)
	}
	if dcMap["workspaceFolder"] != "/workspaces/my-app" {
		t.Fatalf("unexpected workspaceFolder: %v", dcMap["workspaceFolder"])
	}
}
func TestGenerateSlotConfigSingleContainerNetworkAlias(t *testing.T) {
	loader := NewLoader()
	disc, err := loader.Discover(context.Background(), "", `{"image":"alpine:3.20","forwardPorts":[8080]}`)
	if err != nil {
		t.Fatalf("Discover inline failed: %v", err)
	}
	stateDir := t.TempDir()
	plan, err := loader.GenerateSlotConfig(context.Background(), disc, contracts.ComposeGenOptions{
		SlotID:          "abc123",
		StateDir:        stateDir,
		MainRepoName:    "app",
		WorkspaceVolume: "ws-abc123",
		NetworkName:     "net-abc123",
		GatewayHost:     "gateway-abc123",
		GatewayPort:     3128,
		MemoryBytes:     2 * 1024 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("GenerateSlotConfig failed: %v", err)
	}
	dcBytes, err := os.ReadFile(plan.DevcontainerJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	var dcMap map[string]any
	if err := json.Unmarshal(dcBytes, &dcMap); err != nil {
		t.Fatal(err)
	}
	runArgs, ok := dcMap["runArgs"].([]any)
	if !ok {
		t.Fatalf("expected runArgs slice, got %T", dcMap["runArgs"])
	}
	var hasNet, hasAlias bool
	for _, a := range runArgs {
		switch a {
		case "--network=net-abc123":
			hasNet = true
		case "--network-alias=slot-abc123":
			hasAlias = true
		}
	}
	if !hasNet || !hasAlias {
		t.Fatalf("expected --network=net-abc123 and --network-alias=slot-abc123 in runArgs, got %v", runArgs)
	}
}
func TestSanitizeComposeYAMLStripsUserNetworks(t *testing.T) {
	raw := []byte("services:\n  app:\n    image: alpine\n    ports:\n      - \"8080:8080\"\n    networks:\n      - internet\nnetworks:\n  internet:\n    driver: bridge\n")
	sanitized, svcs, err := sanitizeComposeYAML(raw, "/tmp")
	if err != nil {
		t.Fatalf("sanitizeComposeYAML: %v", err)
	}
	if len(svcs) != 1 || svcs[0] != "app" {
		t.Fatalf("unexpected services: %v", svcs)
	}
	if strings.Contains(string(sanitized), "internet") || strings.Contains(string(sanitized), "networks") {
		t.Fatalf("expected user networks to be stripped from sanitized compose:\n%s", string(sanitized))
	}
}
func TestHostRequirementsCPUsValidationAndPropagation(t *testing.T) {
	loader := NewLoader()

	// Invalid or non-positive hostRequirements.cpus must return ERR_CONFIG_VALIDATION with key hostRequirements.cpus.
	for _, tc := range []struct {
		name string
		json string
	}{
		{"zero", `{"image":"alpine:3.20","hostRequirements":{"cpus":0}}`},
		{"negative", `{"image":"alpine:3.20","hostRequirements":{"cpus":-1.5}}`},
		{"string", `{"image":"alpine:3.20","hostRequirements":{"cpus":"two"}}`},
		{"bool", `{"image":"alpine:3.20","hostRequirements":{"cpus":true}}`},
	} {
		t.Run("invalid_"+tc.name, func(t *testing.T) {
			_, err := loader.Discover(context.Background(), "", tc.json)
			if !contracts.IsCode(err, contracts.ErrConfigValidation) {
				t.Fatalf("expected ERR_CONFIG_VALIDATION for %s, got %v", tc.name, err)
			}
			ee, ok := contracts.AsEngineError(err)
			if !ok || ee.Key != "hostRequirements.cpus" {
				t.Fatalf("expected key hostRequirements.cpus, got %+v", ee)
			}
		})
	}

	// Valid hostRequirements.cpus propagates to both non-compose --cpus= and compose cpus:.
	discInline, err := loader.Discover(context.Background(), "", `{"image":"alpine:3.20","hostRequirements":{"cpus":2.5,"memory":"2gb"}}`)
	if err != nil {
		t.Fatalf("Discover inline failed: %v", err)
	}
	if discInline.Merged.HostRequirements.CPUs != 2.5 {
		t.Fatalf("expected CPUs=2.5, got %v", discInline.Merged.HostRequirements.CPUs)
	}
	planInline, err := loader.GenerateSlotConfig(context.Background(), discInline, contracts.ComposeGenOptions{
		SlotID:      "slot-cpu-inline",
		StateDir:    t.TempDir(),
		CPUs:        discInline.Merged.HostRequirements.CPUs,
		MemoryBytes: discInline.Merged.HostRequirements.MemoryBytes,
	})
	if err != nil {
		t.Fatalf("GenerateSlotConfig inline failed: %v", err)
	}
	dcBytes, err := os.ReadFile(planInline.DevcontainerJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	var dcMap map[string]any
	if err := json.Unmarshal(dcBytes, &dcMap); err != nil {
		t.Fatal(err)
	}
	runArgs := dcMap["runArgs"].([]any)
	foundCPU := false
	for _, a := range runArgs {
		if a == "--cpus=2.5" {
			foundCPU = true
			break
		}
	}
	if !foundCPU {
		t.Fatalf("expected --cpus=2.5 in runArgs, got %v", runArgs)
	}

	// Compose propagation.
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "docker-compose.yml"), []byte("services:\n  app:\n    image: alpine:3.20\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "devcontainer.json"), []byte(`{"dockerComposeFile":["docker-compose.yml"],"service":"app","hostRequirements":{"cpus":1.5}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	discCompose, err := loader.Discover(context.Background(), tmp, "")
	if err != nil {
		t.Fatalf("Discover compose failed: %v", err)
	}
	planCompose, err := loader.GenerateSlotConfig(context.Background(), discCompose, contracts.ComposeGenOptions{
		SlotID:   "slot-cpu-compose",
		StateDir: t.TempDir(),
		CPUs:     discCompose.Merged.HostRequirements.CPUs,
	})
	if err != nil {
		t.Fatalf("GenerateSlotConfig compose failed: %v", err)
	}
	ovBytes, err := os.ReadFile(planCompose.OverrideComposeFile)
	if err != nil {
		t.Fatal(err)
	}
	var ovDoc map[string]any
	if err := yaml.Unmarshal(ovBytes, &ovDoc); err != nil {
		t.Fatal(err)
	}
	appSvc := ovDoc["services"].(map[string]any)["app"].(map[string]any)
	if appSvc["cpus"] != 1.5 {
		t.Fatalf("expected cpus=1.5 in override compose, got %#v", appSvc["cpus"])
	}
}

func TestGenerateSlotConfigInjectsADOGitHubAPIURL(t *testing.T) {
	loader := NewLoader()

	// 1. Non-compose devcontainer injects ADO_GITHUB_API_URL into containerEnv and remoteEnv.
	discInline, err := loader.Discover(context.Background(), "", `{"image":"golang:1.25"}`)
	if err != nil {
		t.Fatalf("Discover inline failed: %v", err)
	}
	planInline, err := loader.GenerateSlotConfig(context.Background(), discInline, contracts.ComposeGenOptions{
		SlotID:      "slot-gh-inline",
		StateDir:    t.TempDir(),
		GatewayHost: "gateway-slot-gh-inline",
		GatewayPort: 3128,
	})
	if err != nil {
		t.Fatalf("GenerateSlotConfig inline failed: %v", err)
	}
	dcBytes, err := os.ReadFile(planInline.DevcontainerJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	var dcMap map[string]any
	if err := json.Unmarshal(dcBytes, &dcMap); err != nil {
		t.Fatal(err)
	}
	wantAPIURL := "http://gateway-slot-gh-inline:3129/api"
	for _, key := range []string{"containerEnv", "remoteEnv"} {
		envMap, _ := dcMap[key].(map[string]any)
		if envMap["ADO_GITHUB_API_URL"] != wantAPIURL {
			t.Fatalf("%s[ADO_GITHUB_API_URL] = %#v, want %q", key, envMap["ADO_GITHUB_API_URL"], wantAPIURL)
		}
	}

	// 2. Compose devcontainer injects ADO_GITHUB_API_URL into service environment.
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "docker-compose.yml"), []byte("services:\n  app:\n    image: alpine:3.20\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "devcontainer.json"), []byte(`{"dockerComposeFile":["docker-compose.yml"],"service":"app"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	discCompose, err := loader.Discover(context.Background(), tmp, "")
	if err != nil {
		t.Fatalf("Discover compose failed: %v", err)
	}
	planCompose, err := loader.GenerateSlotConfig(context.Background(), discCompose, contracts.ComposeGenOptions{
		SlotID:      "slot-gh-compose",
		StateDir:    t.TempDir(),
		GatewayHost: "gateway-slot-gh-compose",
		GatewayPort: 3128,
	})
	if err != nil {
		t.Fatalf("GenerateSlotConfig compose failed: %v", err)
	}
	ovBytes, err := os.ReadFile(planCompose.OverrideComposeFile)
	if err != nil {
		t.Fatal(err)
	}
	var ovDoc map[string]any
	if err := yaml.Unmarshal(ovBytes, &ovDoc); err != nil {
		t.Fatal(err)
	}
	appEnv := ovDoc["services"].(map[string]any)["app"].(map[string]any)["environment"].(map[string]any)
	wantComposeAPIURL := "http://gateway-slot-gh-compose:3129/api"
	if appEnv["ADO_GITHUB_API_URL"] != wantComposeAPIURL {
		t.Fatalf("compose environment[ADO_GITHUB_API_URL] = %#v, want %q", appEnv["ADO_GITHUB_API_URL"], wantComposeAPIURL)
	}
}

func TestDiscoverReturnsDevcontainerMissing(t *testing.T) {
	loader := NewLoader()
	emptyRepo := t.TempDir()

	_, err := loader.Discover(context.Background(), emptyRepo, "")
	if !contracts.IsCode(err, contracts.ErrDevcontainerMissing) {
		t.Fatalf("expected ERR_DEVCONTAINER_MISSING for repo without .devcontainer, got %v", err)
	}
	ee, ok := contracts.AsEngineError(err)
	if !ok || !strings.Contains(ee.Hint, "devcontainer_files") {
		t.Fatalf("expected actionable hint on ERR_DEVCONTAINER_MISSING, got %+v", ee)
	}

	if _, err := loader.Discover(context.Background(), "", ""); !contracts.IsCode(err, contracts.ErrDevcontainerMissing) {
		t.Fatalf("expected ERR_DEVCONTAINER_MISSING for empty projectRoot and inlineJSON, got %v", err)
	}
}

func TestIsForbiddenDevcontainerSecretPathAndHasDevcontainerJSON(t *testing.T) {
	forbidden := []string{
		"profile.json",
		"agent-devcontainer/profile.json",
		"PROFILE.JSON.",
		"secrets/app.pem",
		"secrets/raw-key",
		"agent-devcontainer/secrets/app.pem",
		"agent-devcontainer/secrets/nested/github-token",
		`agent-devcontainer\SECRETS\key`,
		"foo.token",
		"foo.token.",
		"agent-devcontainer/ci.PAT",
		"agent-devcontainer/db.secret",
		"id_rsa",
		"id_rsa.pub",
		"agent-devcontainer/id_ed25519",
		"agent-devcontainer/id_ed25519.pub",
		"id_ecdsa",
		"container_signing",
		"container_signing.pub",
		".env",
		"local.env",
		"agent-devcontainer/local.env",
		"sub/foo.ENV",
		".env.local",
		"sub/.env.production",
		"certs/id.pem",
		"keys/priv.key",
		`agent-devcontainer\app.KEY`,
		"local.env.",
		"local.env. ",
		".env.",
		".env.local.",
		"cert.pem.",
		"priv.key.",
	}
	for _, p := range forbidden {
		if !IsForbiddenDevcontainerSecretPath(p) {
			t.Fatalf("expected IsForbiddenDevcontainerSecretPath(%q) = true", p)
		}
	}

	allowed := []string{
		"devcontainer.json",
		"agent-devcontainer/devcontainer.json",
		"Dockerfile",
		".envrc",
		"env.txt",
		"scripts/setup.sh",
		"id_mapping.sh",
		"notes.txt",
	}
	for _, p := range allowed {
		if IsForbiddenDevcontainerSecretPath(p) {
			t.Fatalf("expected IsForbiddenDevcontainerSecretPath(%q) = false", p)
		}
	}

	if !HasDevcontainerJSON(map[string]string{"devcontainer.json": "{}"}) {
		t.Fatal("expected HasDevcontainerJSON true for devcontainer.json")
	}
	if !HasDevcontainerJSON(map[string]string{"agent-devcontainer/devcontainer.json": "{}"}) {
		t.Fatal("expected HasDevcontainerJSON true for agent-devcontainer/devcontainer.json")
	}
	if !HasDevcontainerJSON(map[string]string{`.\devcontainer.json`: "{}"}) {
		t.Fatal("expected HasDevcontainerJSON true for normalized path")
	}
	if HasDevcontainerJSON(map[string]string{"Dockerfile": "FROM alpine"}) {
		t.Fatal("expected HasDevcontainerJSON false without devcontainer.json")
	}
}

func TestValidateAndSanitizeDevcontainerFiles(t *testing.T) {
	sanitized, err := ValidateAndSanitizeDevcontainerFiles(map[string]string{
		`agent-devcontainer\devcontainer.json`: `{"image":"alpine:3.20"}`,
		"./Dockerfile":                         "FROM alpine:3.20\n",
	})
	if err != nil {
		t.Fatalf("unexpected error for valid devcontainer_files: %v", err)
	}
	if _, ok := sanitized["agent-devcontainer/devcontainer.json"]; !ok {
		t.Fatalf("expected normalized forward-slash key, got %+v", sanitized)
	}
	if _, ok := sanitized["Dockerfile"]; !ok {
		t.Fatalf("expected cleaned Dockerfile key, got %+v", sanitized)
	}

	// Path escape and traversal rejections -> ERR_PATH_ESCAPE.
	escapeCases := []string{
		"/etc/passwd",
		`\etc\passwd`,
		`C:\secrets.txt`,
		"D:/foo",
		"../escape",
		"sub/../../escape",
		"sub/../ok.txt",
		".git/config",
		".GIT/HEAD",
		"sub/.git/hooks/pre-commit",
		"bad\x00name",
		".",
	}
	for _, p := range escapeCases {
		_, err := ValidateAndSanitizeDevcontainerFiles(map[string]string{p: "x"})
		if !contracts.IsCode(err, contracts.ErrPathEscape) {
			t.Fatalf("path %q: expected ERR_PATH_ESCAPE, got %v", p, err)
		}
	}

	// Empty keys and trailing slash -> ERR_INVALID_ARGUMENT.
	for _, p := range []string{"", "   ", "dir/"} {
		_, err := ValidateAndSanitizeDevcontainerFiles(map[string]string{p: "x"})
		if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("path %q: expected ERR_INVALID_ARGUMENT, got %v", p, err)
		}
	}

	// Duplicate and case-colliding paths -> ERR_INVALID_ARGUMENT.
	for _, m := range []map[string]string{
		{"Dockerfile": "a", "dockerfile": "b"},
		{"./devcontainer.json": "a", "devcontainer.json": "b"},
		{`sub\file.txt`: "a", "sub/FILE.txt": "b"},
	} {
		if _, err := ValidateAndSanitizeDevcontainerFiles(m); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("expected ERR_INVALID_ARGUMENT for collision %v, got %v", m, err)
		}
	}

	// Secret and profile filename rejections -> ERR_CONFIG_VALIDATION with Auth v3 hint.
	for _, sec := range []string{
		"profile.json",
		"agent-devcontainer/profile.json",
		"secrets/app.pem",
		"agent-devcontainer/secrets/raw",
		"foo.token",
		"ci.pat",
		"api.secret",
		"id_rsa",
		"id_ed25519",
		"id_ecdsa",
		"container_signing",
		".env",
		"local.env",
		"local.env.",
		".env.local",
		"sub/foo.ENV",
		"id.pem",
		"cert.pem.",
		"priv.key",
		"priv.key.",
	} {
		_, err := ValidateAndSanitizeDevcontainerFiles(map[string]string{sec: "SECRET=1"})
		ee, ok := contracts.AsEngineError(err)
		if !ok || ee.Code != contracts.ErrConfigValidation {
			t.Fatalf("secret %q: expected ERR_CONFIG_VALIDATION, got %v", sec, err)
		}
		const wantSecretHint = "Remove profile.json, secrets/, .env*, and key or token files from devcontainer_files; configure identity in .devcontainer/agent-devcontainer/profile.json."
		if ee.Hint != wantSecretHint {
			t.Fatalf("secret %q: hint = %q, want %q", sec, ee.Hint, wantSecretHint)
		}
	}

	// File count limit (<= 256).
	atLimit := make(map[string]string, MaxDevcontainerFiles)
	for i := 0; i < MaxDevcontainerFiles; i++ {
		atLimit[fmt.Sprintf("f-%03d.txt", i)] = "x"
	}
	if _, err := ValidateAndSanitizeDevcontainerFiles(atLimit); err != nil {
		t.Fatalf("expected 256 files to pass, got %v", err)
	}
	atLimit["extra.txt"] = "x"
	if _, err := ValidateAndSanitizeDevcontainerFiles(atLimit); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected 257 files to fail with ERR_INVALID_ARGUMENT, got %v", err)
	}

	// Total size limit (<= 1 MiB keys+values).
	exact := map[string]string{"a": strings.Repeat("x", MaxDevcontainerTotalBytes-1)}
	if _, err := ValidateAndSanitizeDevcontainerFiles(exact); err != nil {
		t.Fatalf("expected exact 1 MiB payload to pass, got %v", err)
	}
	over := map[string]string{"a": strings.Repeat("x", MaxDevcontainerTotalBytes)}
	if _, err := ValidateAndSanitizeDevcontainerFiles(over); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("expected >1 MiB payload to fail with ERR_INVALID_ARGUMENT, got %v", err)
	}
}

func TestComputeDevcontainerSHA256AndReadFilteredDevcontainerDir(t *testing.T) {
	if got := ComputeDevcontainerSHA256(nil); got != "" {
		t.Fatalf("expected empty sha for nil map, got %q", got)
	}

	sha1 := ComputeDevcontainerSHA256(map[string]string{
		"devcontainer.json": `{"image":"alpine"}`,
		"Dockerfile":        "FROM alpine\n",
	})
	sha2 := ComputeDevcontainerSHA256(map[string]string{
		"Dockerfile":        "FROM alpine\n",
		"devcontainer.json": `{"image":"alpine"}`,
	})
	if len(sha1) != 64 || sha1 != sha2 {
		t.Fatalf("expected deterministic 64-hex sha, got %q vs %q", sha1, sha2)
	}

	// Length-prefixed hashing prevents key/value boundary collisions.
	shaA := ComputeDevcontainerSHA256(map[string]string{"ab": "c"})
	shaB := ComputeDevcontainerSHA256(map[string]string{"a": "bc"})
	if shaA == shaB {
		t.Fatal("expected distinct SHA-256 digests for ab/c vs a/bc")
	}

	// ReadFilteredDevcontainerDir strips profile.json, secrets/**, key/token files, .env*, and .git/ so remoteSHA matches clean local map.
	repo := t.TempDir()
	missing, err := ReadFilteredDevcontainerDir(repo)
	if err != nil || len(missing) != 0 {
		t.Fatalf("expected empty map for missing .devcontainer, got (%v, %v)", missing, err)
	}

	agentDir := filepath.Join(repo, ".devcontainer", "agent-devcontainer")
	secretsDir := filepath.Join(agentDir, "secrets")
	gitSub := filepath.Join(repo, ".devcontainer", ".git")
	if err := os.MkdirAll(secretsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(gitSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".devcontainer", "devcontainer.json"), []byte(`{"image":"alpine"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".devcontainer", "Dockerfile"), []byte("FROM alpine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for rel, body := range map[string]string{
		"profile.json":         `{"version":1}`,
		"secrets/app.pem":      "PEM",
		"secrets/raw-material": "RAW",
		"local.env":            "X=1\n",
		".env.local":           "X=1\n",
		"app.pem":              "PEM",
		"sign.key":             "KEY",
		"bot.token":            "TOK",
		"ci.pat":               "PAT",
		"api.secret":           "SEC",
		"id_ed25519":           "SSH",
		"container_signing":    "SIGN",
	} {
		if err := os.WriteFile(filepath.Join(agentDir, filepath.FromSlash(rel)), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(gitSub, "config"), []byte("git"), 0o644); err != nil {
		t.Fatal(err)
	}

	filtered, err := ReadFilteredDevcontainerDir(repo)
	if err != nil {
		t.Fatalf("ReadFilteredDevcontainerDir failed: %v", err)
	}
	if len(filtered) != 2 {
		t.Fatalf("expected 2 filtered files, got %+v", filtered)
	}
	if ComputeDevcontainerSHA256(filtered) != sha1 {
		t.Fatalf("expected filtered remoteSHA %s to match clean local sha %s", ComputeDevcontainerSHA256(filtered), sha1)
	}

	// Symlink inside .devcontainer must be rejected with ERR_PATH_ESCAPE.
	if err := os.Symlink("/etc/passwd", filepath.Join(repo, ".devcontainer", "evil-link")); err == nil {
		if _, err := ReadFilteredDevcontainerDir(repo); !contracts.IsCode(err, contracts.ErrPathEscape) {
			t.Fatalf("expected ERR_PATH_ESCAPE on symlink in .devcontainer, got %v", err)
		}
	} else if runtime.GOOS != "windows" {
		t.Fatalf("os.Symlink failed: %v", err)
	}
}

func TestUnpackDevcontainerFiles(t *testing.T) {
	dest := t.TempDir()
	files := map[string]string{
		"devcontainer.json":                    `{"image":"alpine"}`,
		"agent-devcontainer/devcontainer.json": `{"remoteUser":"vscode"}`,
	}
	if err := UnpackDevcontainerFiles(dest, files); err != nil {
		t.Fatalf("UnpackDevcontainerFiles failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "agent-devcontainer", "devcontainer.json"))
	if err != nil || string(got) != `{"remoteUser":"vscode"}` {
		t.Fatalf("unexpected unpacked file: %q, err=%v", string(got), err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dest, "devcontainer.json"))
		if err != nil || info.Mode().Perm() != 0o644 {
			t.Fatalf("expected 0644 mode, got %v (err=%v)", info.Mode().Perm(), err)
		}
	}

	// Symlink at target path must fail with ERR_PATH_ESCAPE without overwriting target.
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkTarget := filepath.Join(dest, "link.txt")
	if err := os.Symlink(outside, linkTarget); err == nil {
		err := UnpackDevcontainerFiles(dest, map[string]string{"link.txt": "pwn"})
		if !contracts.IsCode(err, contracts.ErrPathEscape) {
			t.Fatalf("expected ERR_PATH_ESCAPE overwriting symlink, got %v", err)
		}
		after, _ := os.ReadFile(outside)
		if string(after) != "keep" {
			t.Fatalf("symlink target was modified: %q", string(after))
		}
	} else if runtime.GOOS != "windows" {
		t.Fatalf("os.Symlink failed: %v", err)
	}
}

func TestValidateDevcontainerBuildPaths(t *testing.T) {
	// 1. Snapshot root allows build.context: ".." and compose services.*.build.context: "..".
	snapDir := t.TempDir()
	dcDir := filepath.Join(snapDir, ".devcontainer")
	if err := os.MkdirAll(dcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dcDir, "devcontainer.json"), []byte(`{
  "build": {"context": "..", "dockerfile": "Dockerfile"},
  "dockerComposeFile": ["docker-compose.yml"],
  "service": "app"
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dcDir, "docker-compose.yml"), []byte("services:\n  app:\n    build:\n      context: ..\n      dockerfile: Dockerfile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ValidateDevcontainerBuildPaths(dcDir, snapDir); err != nil {
		t.Fatalf("expected snapshot build.context '..' to be allowed, got %v", err)
	}

	// 2. When allowedRoot is .devcontainer (repoRoot == ""), build.context: ".." must fail with ERR_PATH_ESCAPE.
	if err := ValidateDevcontainerBuildPaths(dcDir, dcDir); !contracts.IsCode(err, contracts.ErrPathEscape) {
		t.Fatalf("expected ERR_PATH_ESCAPE when build.context '..' escapes .devcontainer, got %v", err)
	}

	// 3. Reject absolute, $-prefixed, and ../../ escaping paths across devcontainer.json and compose.
	badJSONs := []struct {
		name string
		json string
	}{
		{"build_ctx_escape", `{"build":{"context":"../..","dockerfile":"Dockerfile"}}`},
		{"build_df_escape", `{"build":{"context":".","dockerfile":"../../etc/Dockerfile"}}`},
		{"build_ctx_abs", `{"build":{"context":"/etc","dockerfile":"Dockerfile"}}`},
		{"build_ctx_var", `{"build":{"context":"${localWorkspaceFolder}/app"}}`},
		{"build_ctx_sub_dollar", `{"build":{"context":"./$ESCAPE"}}`},
		{"build_df_sub_dollar", `{"build":{"context":".","dockerfile":"sub/$ESCAPE"}}`},
		{"legacy_dockerFile_escape", `{"dockerFile":"../../Dockerfile","context":"."}`},
		{"legacy_context_escape", `{"dockerFile":"Dockerfile","context":"../.."}`},
		{"compose_escape", `{"dockerComposeFile":["../../evil.yml"],"service":"app"}`},
	}
	for _, tc := range badJSONs {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dc := filepath.Join(root, ".devcontainer")
			if err := os.MkdirAll(dc, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dc, "devcontainer.json"), []byte(tc.json), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := ValidateDevcontainerBuildPaths(dc, root); !contracts.IsCode(err, contracts.ErrPathEscape) {
				t.Fatalf("%s: expected ERR_PATH_ESCAPE, got %v", tc.name, err)
			}
		})
	}

	badCompose := []struct {
		name string
		yaml string
	}{
		{"string_escape", "services:\n  app:\n    build: ../..\n"},
		{"context_escape", "services:\n  app:\n    build:\n      context: ../../etc\n"},
		{"dockerfile_abs", "services:\n  app:\n    build:\n      context: .\n      dockerfile: /etc/Dockerfile\n"},
		{"context_var", "services:\n  app:\n    build:\n      context: $HOME/app\n"},
		{"context_sub_dollar", "services:\n  app:\n    build:\n      context: ./$ESCAPE\n"},
		{"dockerfile_sub_dollar", "services:\n  app:\n    build:\n      context: .\n      dockerfile: sub/$ESCAPE\n"},
		{"alias_escape", "x-b: &b\n  context: ../../etc\nservices:\n  app:\n    build: *b\n"},
	}
	for _, tc := range badCompose {
		t.Run("compose_"+tc.name, func(t *testing.T) {
			root := t.TempDir()
			dc := filepath.Join(root, ".devcontainer")
			if err := os.MkdirAll(dc, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dc, "devcontainer.json"), []byte(`{"dockerComposeFile":["docker-compose.yml"],"service":"app"}`), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dc, "docker-compose.yml"), []byte(tc.yaml), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := ValidateDevcontainerBuildPaths(dc, root); !contracts.IsCode(err, contracts.ErrPathEscape) {
				t.Fatalf("compose %s: expected ERR_PATH_ESCAPE, got %v", tc.name, err)
			}
		})
	}
}

func TestDiscoverRejectsEscapingAndSymlinkComposeFiles(t *testing.T) {
	loader := NewLoader()
	parent := t.TempDir()
	outsideDir := filepath.Join(parent, "outside-dir")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "outside.yml")
	if err := os.WriteFile(outsideFile, []byte("services:\n  app:\n    image: alpine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name        string
		composePath string
	}{
		{"abs_path", outsideFile},
		{"rel_escape", "../../outside-dir/outside.yml"},
		{"var_prefix", "$HOME/compose.yml"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(parent, "repo-"+tc.name)
			dc := filepath.Join(root, ".devcontainer")
			if err := os.MkdirAll(dc, 0o755); err != nil {
				t.Fatal(err)
			}
			dcJSON, _ := json.Marshal(map[string]any{
				"dockerComposeFile": []string{tc.composePath},
				"service":           "app",
			})
			if err := os.WriteFile(filepath.Join(dc, "devcontainer.json"), dcJSON, 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := loader.Discover(context.Background(), root, ""); !contracts.IsCode(err, contracts.ErrPathEscape) {
				t.Fatalf("%s: expected ERR_PATH_ESCAPE from Discover, got %v", tc.name, err)
			}
		})
	}

	// Symlink compose file inside .devcontainer must be rejected with ERR_PATH_ESCAPE before reading.
	root := filepath.Join(parent, "repo-symlink")
	dc := filepath.Join(root, ".devcontainer")
	if err := os.MkdirAll(dc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dc, "devcontainer.json"), []byte(`{"dockerComposeFile":["link.yml"],"service":"app"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dc, "link.yml")); err == nil {
		if _, err := loader.Discover(context.Background(), root, ""); !contracts.IsCode(err, contracts.ErrPathEscape) {
			t.Fatalf("symlink compose: expected ERR_PATH_ESCAPE from Discover, got %v", err)
		}
	} else if runtime.GOOS != "windows" {
		t.Fatalf("os.Symlink failed: %v", err)
	}
}

func TestProjectProfileJSON_BVAMatrixAndStaticFilterSeam(t *testing.T) {
	// 1. UTF-8 BOM + CRLF valid "app" profile (string app_id) and lower-bound app_id="1".
	bomAppJSON := "\xef\xbb\xbf{\r\n" +
		"  \"version\": 1,\r\n" +
		"  \"auth\": \"app\",\r\n" +
		"  \"app_id\": \"123456\",\r\n" +
		"  \"git_user_name\": \"demo-app[bot]\",\r\n" +
		"  \"git_user_email\": \"98765432+demo-app[bot]@users.noreply.github.com\",\r\n" +
		"  \"secret_source\": \"ram\",\r\n" +
		"  \"secret_key\": \"demo-app_key.v1\"\r\n" +
		"}\r\n"
	gotApp, err := contracts.ParseProjectProfileJSON([]byte(bomAppJSON))
	if err != nil {
		t.Fatalf("expected UTF-8 BOM + CRLF app profile to pass, got %v", err)
	}
	if gotApp.Version != 1 ||
		gotApp.Auth != "app" ||
		gotApp.AppID != "123456" ||
		gotApp.GitUserName != "demo-app[bot]" ||
		gotApp.GitUserEmail != "98765432+demo-app[bot]@users.noreply.github.com" ||
		gotApp.SecretSource != "ram" ||
		gotApp.SecretKey != "demo-app_key.v1" {
		t.Fatalf("unexpected parsed app profile: %+v", gotApp)
	}

	minApp, err := contracts.ParseProjectProfileJSON([]byte(`{"version":1,"auth":"app","app_id":"1","git_user_name":"a[bot]","git_user_email":"1+a[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`))
	if err != nil || minApp.AppID != "1" {
		t.Fatalf("expected lower-bound app_id \"1\" to pass, got profile=%+v err=%v", minApp, err)
	}

	// 2. Valid "token" profiles mixing ram/file sources and non-JWT names/emails ("JoeyJones", "Alice Eyjolfur", "+eyjolfur").
	validTokJSON := `{"version":1,"auth":"token","git_user_name":"JoeyJones","git_user_email":"7+joey@users.noreply.github.com","secret_source":"ram","secret_key":"pat-1","signing_source":"file","signing_file":"secrets/id_ed25519_agent"}`
	gotTok, err := contracts.ParseProjectProfileJSON([]byte(validTokJSON))
	if err != nil {
		t.Fatalf("expected valid token profile to pass, got %v", err)
	}
	if gotTok.Auth != "token" || gotTok.GitUserName != "JoeyJones" || gotTok.SigningSource != "file" || gotTok.SigningFile != "secrets/id_ed25519_agent" {
		t.Fatalf("unexpected parsed token profile: %+v", gotTok)
	}
	eyjNameProf, err := contracts.ParseProjectProfileJSON([]byte(`{"version":1,"auth":"token","git_user_name":"Alice Eyjolfur","git_user_email":"1+eyjolfur@users.noreply.github.com","secret_source":"ram","secret_key":"eyj-key","signing_source":"ram","signing_key":"eyj-sign"}`))
	if err != nil || eyjNameProf.GitUserName != "Alice Eyjolfur" || eyjNameProf.GitUserEmail != "1+eyjolfur@users.noreply.github.com" {
		t.Fatalf("expected Eyjolfur/eyjolfur non-JWT name and email to pass, got prof=%+v err=%v", eyjNameProf, err)
	}

	// Short identifiers and paths starting with ghs_/ghp_/ghu_/github_pat_ must not false-positive as inline tokens.
	shortIDCases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "ram_secret_key_ghs_app",
			raw:  `{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"1+demo-app[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"ghs_app"}`,
			want: "ghs_app",
		},
		{
			name: "ram_secret_key_prod_ghp_key",
			raw:  `{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"1+demo-app[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"prod-ghp_key"}`,
			want: "prod-ghp_key",
		},
		{
			name: "file_secret_file_secrets_ghs_app_pem",
			raw:  `{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"1+demo-app[bot]@users.noreply.github.com","secret_source":"file","secret_file":"secrets/ghs_app.pem"}`,
			want: "secrets/ghs_app.pem",
		},
		{
			name: "token_ghu_bot_and_uppercase_signing_key",
			raw:  `{"version":1,"auth":"token","git_user_name":"ghu_bot","git_user_email":"1+ghu_bot@users.noreply.github.com","secret_source":"ram","secret_key":"github_pat_short","signing_source":"ram","signing_key":"GHU_bot"}`,
			want: "GHU_bot",
		},
	}
	for _, tc := range shortIDCases {
		prof, err := contracts.ParseProjectProfileJSON([]byte(tc.raw))
		if err != nil {
			t.Fatalf("%s: expected valid short identifier/path to pass, got %v", tc.name, err)
		}
		gotField := prof.SecretKey
		if prof.SecretFile != "" {
			gotField = prof.SecretFile
		}
		if prof.SigningKey != "" {
			gotField = prof.SigningKey
		}
		if gotField != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, gotField, tc.want)
		}
	}

	// 3. Cross-package static filter alignment: every legal secret_file / signing_file is blocked by IsForbiddenDevcontainerSecretPath.
	validSecretFiles := []string{
		"secrets/github-app",
		"secrets/nested/app.pem",
		"github-app.pem",
		"signing.key",
		"forge.token",
		"ci.pat",
		"bot.secret",
		"id_rsa",
		"id_ed25519",
		"id_ed25519_bot",
		"id_ecdsa",
	}
	for _, rel := range validSecretFiles {
		raw := fmt.Sprintf(`{"version":1,"auth":"token","git_user_name":"Bot","git_user_email":"1+bot@users.noreply.github.com","secret_source":"file","secret_file":%q,"signing_source":"file","signing_file":%q}`, rel, rel)
		prof, err := contracts.ParseProjectProfileJSON([]byte(raw))
		if err != nil {
			t.Fatalf("valid secret_file %q rejected: %v", rel, err)
		}
		if !IsForbiddenDevcontainerSecretPath(prof.SecretFile) || !IsForbiddenDevcontainerSecretPath("agent-devcontainer/"+prof.SecretFile) {
			t.Fatalf("static filter mismatch: accepted secret_file %q was not blocked by IsForbiddenDevcontainerSecretPath", prof.SecretFile)
		}
	}

	// 4. Nil profile returns ERR_IDENTITY_MISSING.
	if err := contracts.ValidateProjectProfile(nil); !contracts.IsCode(err, contracts.ErrIdentityMissing) {
		t.Fatalf("expected ERR_IDENTITY_MISSING on nil profile, got %v", err)
	}

	// 5. BVA & hostile rejection matrix -> ERR_INVALID_ARGUMENT.
	rejectCases := []struct {
		name string
		raw  string
	}{
		{name: "empty_payload", raw: "   "},
		{name: "version_L_minus_1_zero", raw: `{"version":0,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "version_L_plus_1_two", raw: `{"version":2,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "unknown_field_installation_id", raw: `{"version":1,"auth":"app","app_id":"123","installation_id":"999","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "trailing_json_token", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}{}`},
		{name: "numeric_app_id_type", raw: `{"version":1,"auth":"app","app_id":123456,"git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "app_id_zero", raw: `{"version":1,"auth":"app","app_id":"0","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "app_id_leading_zero", raw: `{"version":1,"auth":"app","app_id":"0123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "app_id_negative", raw: `{"version":1,"auth":"app","app_id":"-5","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "app_id_non_numeric", raw: `{"version":1,"auth":"app","app_id":"abc","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "app_id_missing_in_app_mode", raw: `{"version":1,"auth":"app","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "app_id_forbidden_in_token_mode", raw: `{"version":1,"auth":"token","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k","signing_source":"ram","signing_key":"s"}`},
		{name: "invalid_auth_mode", raw: `{"version":1,"auth":"oauth","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "empty_git_user_name", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":" ","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "email_missing_at", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"invalid-email","secret_source":"ram","secret_key":"k"}`},
		{name: "email_control_newline", raw: "{\"version\":1,\"auth\":\"app\",\"app_id\":\"123\",\"git_user_name\":\"b\",\"git_user_email\":\"a@b\\nc\",\"secret_source\":\"ram\",\"secret_key\":\"k\"}"},
		{name: "inline_pem_marker", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"-----BEGIN RSA PRIVATE KEY-----","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k"}`},
		{name: "inline_ghp_token", raw: fmt.Sprintf(`{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":%q}`, "ghp_"+strings.Repeat("a", 36))},
		{name: "inline_ghs_token", raw: fmt.Sprintf(`{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":%q}`, "ghs_"+strings.Repeat("B", 36))},
		{name: "inline_github_pat", raw: fmt.Sprintf(`{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":%q}`, "github_pat_"+strings.Repeat("c", 22)+"_"+strings.Repeat("d", 59))},
		{name: "inline_jwt_eyJ", raw: fmt.Sprintf(`{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":%q}`, "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJpc3MiOiIxMjM0NTYiLCJpYXQiOjE3MDAwMDAwMDB9."+strings.Repeat("s", 16))},
		{name: "signing_source_auto_rejected", raw: `{"version":1,"auth":"token","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k","signing_source":"auto"}`},
		{name: "secret_source_auto_rejected", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"auto","secret_key":"k"}`},
		{name: "signing_forbidden_in_app_mode", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k","signing_source":"ram","signing_key":"s"}`},
		{name: "ram_with_secret_file", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k","secret_file":"secrets/a.pem"}`},
		{name: "ram_bad_secret_key_chars", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"bad/key"}`},
		{name: "file_with_secret_key", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"file","secret_key":"k","secret_file":"secrets/a.pem"}`},
		{name: "secret_file_notes_txt_rejected", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"file","secret_file":"notes.txt"}`},
		{name: "secret_file_profile_json_rejected", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"file","secret_file":"profile.json"}`},
		{name: "secret_file_devcontainer_json_rejected", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"file","secret_file":"devcontainer.json"}`},
		{name: "secret_file_parent_traversal", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"file","secret_file":"../secrets/a.pem"}`},
		{name: "secret_file_nested_traversal", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"file","secret_file":"secrets/../notes.txt"}`},
		{name: "secret_file_absolute", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"file","secret_file":"/etc/a.pem"}`},
		{name: "secret_file_drive_prefix", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"file","secret_file":"C:/secrets/a.pem"}`},
		{name: "secret_file_backslash", raw: `{"version":1,"auth":"app","app_id":"123","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"file","secret_file":"secrets\\a.pem"}`},
		{name: "signing_file_notes_txt_rejected", raw: `{"version":1,"auth":"token","git_user_name":"b","git_user_email":"1+b@users.noreply.github.com","secret_source":"ram","secret_key":"k","signing_source":"file","signing_file":"notes.txt"}`},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			prof, err := contracts.ParseProjectProfileJSON([]byte(tc.raw))
			if !contracts.IsCode(err, contracts.ErrInvalidArgument) {
				t.Fatalf("%s: expected ERR_INVALID_ARGUMENT, got prof=%+v err=%v", tc.name, prof, err)
			}
		})
	}
}

type fakeAuthProvider struct {
	clearedSlots []string
	clearedAll   int
}

func (f *fakeAuthProvider) UnlockRAM(_ context.Context, _ contracts.SecretKind, _, _ string) error {
	return nil
}
func (f *fakeAuthProvider) LockRAM(_ context.Context, _ string) error           { return nil }
func (f *fakeAuthProvider) IsRAMUnlocked(_ contracts.SecretKind, _ string) bool { return true }
func (f *fakeAuthProvider) ValidateProfile(p *contracts.ProjectProfile) error {
	return contracts.ValidateProjectProfile(p)
}
func (f *fakeAuthProvider) VerifyProfile(_ context.Context, p *contracts.ProjectProfile, _ *contracts.EphemeralCredentials, _ []string, _ bool) (*contracts.VerifiedIdentity, error) {
	return &contracts.VerifiedIdentity{Login: "demo-app[bot]", DatabaseID: 42, GitName: p.GitUserName, GitEmail: p.GitUserEmail}, nil
}
func (f *fakeAuthProvider) InitProfile(_ context.Context, req contracts.ProfileInitRequest) (*contracts.ProfileInitResponse, error) {
	return &contracts.ProfileInitResponse{
		Profile: contracts.ProjectProfile{
			Version:      1,
			Auth:         req.Auth,
			AppID:        req.AppID,
			GitUserName:  "demo-app[bot]",
			GitUserEmail: "42+demo-app[bot]@users.noreply.github.com",
			SecretSource: req.SecretSource,
			SecretKey:    req.SecretKey,
		},
		VerifiedLogin:      "demo-app[bot]",
		VerifiedDatabaseID: 42,
	}, nil
}
func (f *fakeAuthProvider) BindSlotCredentials(_ context.Context, _ string, _ string, _ *contracts.ProjectProfile, _ *contracts.EphemeralCredentials) error {
	return nil
}
func (f *fakeAuthProvider) ClearSlotCredentials(slotID string) {
	f.clearedSlots = append(f.clearedSlots, slotID)
}
func (f *fakeAuthProvider) ClearAllSlotCredentials() { f.clearedAll++ }
func (f *fakeAuthProvider) MintSlotGitToken(_ context.Context, _ string, _ string, _ *contracts.ProjectProfile) (string, time.Time, error) {
	return "ghs_ephemeral", time.Unix(1700000000, 0).UTC(), nil
}
func (f *fakeAuthProvider) MintTokenForProfile(_ context.Context, _ *contracts.ProjectProfile, _ *contracts.EphemeralCredentials, _ string) (string, time.Time, error) {
	return "ghs_clone", time.Unix(1700000000, 0).UTC(), nil
}
func (f *fakeAuthProvider) ProvisionSlotSigningKey(_ context.Context, _, _, _ string) (string, error) {
	return "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey", nil
}

func decodeStrictWire[T any](t *testing.T, raw []byte) T {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var out T
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("strict decode %T failed: %v", out, err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		t.Fatalf("unexpected trailing data decoding %T: %v", out, err)
	}
	return out
}

func TestAuthV3Contracts_WireIPCContextAndInterfaceSeam(t *testing.T) {
	if string(contracts.ErrIdentityMismatch) != "ERR_IDENTITY_MISMATCH" {
		t.Fatalf("ErrIdentityMismatch = %q, want ERR_IDENTITY_MISMATCH", contracts.ErrIdentityMismatch)
	}
	if string(contracts.ErrIdentityDrift) != "ERR_IDENTITY_DRIFT" {
		t.Fatalf("ErrIdentityDrift = %q, want ERR_IDENTITY_DRIFT", contracts.ErrIdentityDrift)
	}
	if contracts.MethodProfileInit != "profile_init" {
		t.Fatalf("MethodProfileInit = %q, want profile_init", contracts.MethodProfileInit)
	}

	// Context carrier round-trip and nil safety.
	if p, c := contracts.ProfileAuthFromContext(nil); p != nil || c != nil {
		t.Fatalf("expected nil profile auth from nil ctx, got (%+v, %+v)", p, c)
	}
	if p, c := contracts.ProfileAuthFromContext(contracts.WithProfileAuth(context.Background(), nil, nil)); p != nil || c != nil {
		t.Fatalf("expected nil profile auth when attaching nils, got (%+v, %+v)", p, c)
	}
	prof := &contracts.ProjectProfile{
		Version:      1,
		Auth:         contracts.AuthModeApp,
		AppID:        "123456",
		GitUserName:  "demo-app[bot]",
		GitUserEmail: "42+demo-app[bot]@users.noreply.github.com",
		SecretSource: contracts.SecretSourceFile,
		SecretFile:   "secrets/app.pem",
	}
	creds := &contracts.EphemeralCredentials{ForgeSecret: "pem-bytes", SigningPrivateKey: "ssh-bytes"}
	ctx := contracts.WithProfileAuth(nil, prof, creds)
	gotProf, gotCreds := contracts.ProfileAuthFromContext(ctx)
	if gotProf == nil || gotProf.AppID != "123456" || gotCreds == nil || gotCreds.ForgeSecret != "pem-bytes" {
		t.Fatalf("unexpected context carrier result: prof=%+v creds=%+v", gotProf, gotCreds)
	}

	// Strict wire round-trips for IPC requests, DoctorCheck.Code, LeaseRecord, and RescueMetadata.
	acq := decodeStrictWire[contracts.AcquireRequest](t, []byte(`{"holder":"h1","project":"acme/demo-app","profile":{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"42+demo-app[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"k"},"credentials":{"forge_secret":"s"}}`))
	if acq.Profile == nil || acq.Profile.AppID != "123456" || acq.Credentials == nil || acq.Credentials.ForgeSecret != "s" {
		t.Fatalf("unexpected AcquireRequest wire decode: %+v", acq)
	}
	res := decodeStrictWire[contracts.ResumeRequest](t, []byte(`{"slot_id":"slot-1","profile":{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"42+demo-app[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"k"},"credentials":{"forge_secret":"s"}}`))
	if res.Profile == nil || res.Credentials == nil {
		t.Fatalf("unexpected ResumeRequest wire decode: %+v", res)
	}
	docReq := decodeStrictWire[contracts.DoctorRequest](t, []byte(`{"project":"acme/demo-app","live":true,"profile":{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"42+demo-app[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"k"},"credentials":{"forge_secret":"s"},"profile_load_error":{"code":"ERR_IDENTITY_MISSING","message":"missing profile.json"}}`))
	if docReq.ProfileLoadError == nil || docReq.ProfileLoadError.Code != contracts.ErrIdentityMissing {
		t.Fatalf("unexpected DoctorRequest wire decode: %+v", docReq)
	}
	docChk := decodeStrictWire[contracts.DoctorCheck](t, []byte(`{"name":"auth_profile","status":"fail","code":"ERR_IDENTITY_MISMATCH","message":"mismatch","hint":"fix email"}`))
	if docChk.Code != contracts.ErrIdentityMismatch {
		t.Fatalf("unexpected DoctorCheck.Code: %+v", docChk)
	}
	stReq := decodeStrictWire[contracts.StatusRequest](t, []byte(`{"project":"acme/demo-app","profile":{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"42+demo-app[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"k"}}`))
	if stReq.Profile == nil {
		t.Fatalf("unexpected StatusRequest wire decode: %+v", stReq)
	}
	initReq := decodeStrictWire[contracts.InitRequest](t, []byte(`{"project":"acme/demo-app","profile":{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"42+demo-app[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"k"},"credentials":{"forge_secret":"s"}}`))
	if initReq.Profile == nil || initReq.Credentials == nil {
		t.Fatalf("unexpected InitRequest wire decode: %+v", initReq)
	}
	fsReq := decodeStrictWire[contracts.SlotFSRequest](t, []byte(`{"op":"read","slot_id":"@main","project":"acme/demo-app","profile":{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"42+demo-app[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"k"},"credentials":{"forge_secret":"s"}}`))
	if fsReq.Profile == nil || fsReq.Credentials == nil {
		t.Fatalf("unexpected SlotFSRequest wire decode: %+v", fsReq)
	}
	cloneReq := decodeStrictWire[contracts.ProjectCloneRequest](t, []byte(`{"repo":"acme/demo-app","profile":{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"42+demo-app[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"k"},"credentials":{"forge_secret":"s"}}`))
	if cloneReq.Profile == nil || cloneReq.Credentials == nil {
		t.Fatalf("unexpected ProjectCloneRequest wire decode: %+v", cloneReq)
	}
	piReq := decodeStrictWire[contracts.ProfileInitRequest](t, []byte(`{"project":"acme/demo-app","auth":"app","app_id":"123456","secret_source":"ram","secret_key":"k","credentials":{"forge_secret":"s"},"target_repos":["acme/demo-app"]}`))
	if piReq.Auth != contracts.AuthModeApp || len(piReq.TargetRepos) != 1 {
		t.Fatalf("unexpected ProfileInitRequest wire decode: %+v", piReq)
	}

	var provider contracts.AuthProvider = &fakeAuthProvider{}
	piResp, err := provider.InitProfile(ctx, piReq)
	if err != nil || piResp.VerifiedDatabaseID != 42 {
		t.Fatalf("AuthProvider.InitProfile failed: resp=%+v err=%v", piResp, err)
	}
	provider.ClearSlotCredentials("slot-1")
	provider.ClearAllSlotCredentials()

	// LeaseRecord and RescueMetadata carry non-secret Profile only and reject embedded secret fields.
	leaseRec := decodeStrictWire[contracts.LeaseRecord](t, []byte(`{"slot_id":"slot-1","project_key":"12345678","project_label":"demo-app","main_repo_name":"demo-app","state":"active","ephemeral":false,"idle_limit_sec":900,"created_at":"2026-12-21T00:00:00Z","last_activity_at":"2026-12-21T00:00:00Z","workspace_volume":"vol-1","network_name":"net-1","ram_peak_bytes":0,"ram_limit_bytes":1024,"profile":{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"42+demo-app[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"k"}}`))
	if leaseRec.Profile == nil || leaseRec.Profile.AppID != "123456" {
		t.Fatalf("expected LeaseRecord.Profile round-trip, got %+v", leaseRec)
	}
	rescueMeta := decodeStrictWire[contracts.RescueMetadata](t, []byte(`{"archive_id":"arc-1","slot_id":"slot-1","project_key":"12345678","project_label":"demo-app","main_repo_name":"demo-app","created_at":"2026-12-21T00:00:00Z","verified_delivered":false,"profile":{"version":1,"auth":"app","app_id":"123456","git_user_name":"demo-app[bot]","git_user_email":"42+demo-app[bot]@users.noreply.github.com","secret_source":"ram","secret_key":"k"}}`))
	if rescueMeta.Profile == nil || rescueMeta.Profile.AppID != "123456" {
		t.Fatalf("expected RescueMetadata.Profile round-trip, got %+v", rescueMeta)
	}

	for _, secretLeakPayload := range []string{
		`{"slot_id":"slot-1","credentials":{"forge_secret":"leak"}}`,
		`{"slot_id":"slot-1","forge_secret":"leak"}`,
	} {
		decLease := json.NewDecoder(strings.NewReader(secretLeakPayload))
		decLease.DisallowUnknownFields()
		if err := decLease.Decode(&contracts.LeaseRecord{}); err == nil {
			t.Fatalf("LeaseRecord accepted secret field in %s", secretLeakPayload)
		}
		decRescue := json.NewDecoder(strings.NewReader(secretLeakPayload))
		decRescue.DisallowUnknownFields()
		if err := decRescue.Decode(&contracts.RescueMetadata{}); err == nil {
			t.Fatalf("RescueMetadata accepted secret field in %s", secretLeakPayload)
		}
	}
}

func TestGenerateSlotConfigInstanceIDLabel(t *testing.T) {
	loader := NewLoader()

	// Setup minimal Compose project with primary and sidecar services.
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, ".devcontainer", "agent-devcontainer")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "docker-compose.yml"), []byte("services:\n  app:\n    image: alpine:3.20\n  db:\n    image: postgres:16\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "devcontainer.json"), []byte(`{"dockerComposeFile":["docker-compose.yml"],"service":"app"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	discCompose, err := loader.Discover(context.Background(), tmp, "")
	if err != nil {
		t.Fatalf("Discover compose failed: %v", err)
	}

	t.Run("compose_with_instance_id", func(t *testing.T) {
		plan, err := loader.GenerateSlotConfig(context.Background(), discCompose, contracts.ComposeGenOptions{
			SlotID:     "slot-inst-1",
			StateDir:   t.TempDir(),
			InstanceID: "inst-abc",
		})
		if err != nil {
			t.Fatalf("GenerateSlotConfig compose failed: %v", err)
		}
		ovBytes, err := os.ReadFile(plan.OverrideComposeFile)
		if err != nil {
			t.Fatal(err)
		}
		var ovDoc map[string]any
		if err := yaml.Unmarshal(ovBytes, &ovDoc); err != nil {
			t.Fatal(err)
		}
		svcs := ovDoc["services"].(map[string]any)
		for _, svcName := range []string{"app", "db"} {
			labels, ok := svcs[svcName].(map[string]any)["labels"].(map[string]any)
			if !ok {
				t.Fatalf("service %q missing labels map in override compose:\n%s", svcName, string(ovBytes))
			}
			if got := labels["ado.instance"]; got != "inst-abc" {
				t.Fatalf("service %q labels[ado.instance] = %#v, want %q", svcName, got, "inst-abc")
			}
		}
	})

	t.Run("compose_without_instance_id", func(t *testing.T) {
		plan, err := loader.GenerateSlotConfig(context.Background(), discCompose, contracts.ComposeGenOptions{
			SlotID:   "slot-inst-2",
			StateDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("GenerateSlotConfig compose failed: %v", err)
		}
		ovBytes, err := os.ReadFile(plan.OverrideComposeFile)
		if err != nil {
			t.Fatal(err)
		}
		var ovDoc map[string]any
		if err := yaml.Unmarshal(ovBytes, &ovDoc); err != nil {
			t.Fatal(err)
		}
		svcs := ovDoc["services"].(map[string]any)
		for _, svcName := range []string{"app", "db"} {
			labels, _ := svcs[svcName].(map[string]any)["labels"].(map[string]any)
			if _, exists := labels["ado.instance"]; exists {
				t.Fatalf("service %q unexpectedly emitted ado.instance label when InstanceID is empty: %#v", svcName, labels)
			}
		}
	})

	discInline, err := loader.Discover(context.Background(), "", `{"image":"alpine:3.20"}`)
	if err != nil {
		t.Fatalf("Discover inline failed: %v", err)
	}

	hasInstanceRunArg := func(runArgs []any, want string) bool {
		for i, a := range runArgs {
			s, ok := a.(string)
			if !ok {
				continue
			}
			if s == "--label=ado.instance="+want {
				return true
			}
			if s == "--label" && i+1 < len(runArgs) && runArgs[i+1] == "ado.instance="+want {
				return true
			}
		}
		return false
	}

	t.Run("single_container_with_instance_id", func(t *testing.T) {
		plan, err := loader.GenerateSlotConfig(context.Background(), discInline, contracts.ComposeGenOptions{
			SlotID:     "slot-inst-3",
			StateDir:   t.TempDir(),
			InstanceID: "inst-abc",
		})
		if err != nil {
			t.Fatalf("GenerateSlotConfig inline failed: %v", err)
		}
		dcBytes, err := os.ReadFile(plan.DevcontainerJSONPath)
		if err != nil {
			t.Fatal(err)
		}
		var dcMap map[string]any
		if err := json.Unmarshal(dcBytes, &dcMap); err != nil {
			t.Fatal(err)
		}
		runArgs, _ := dcMap["runArgs"].([]any)
		if !hasInstanceRunArg(runArgs, "inst-abc") {
			t.Fatalf("expected --label=ado.instance=inst-abc (or --label ado.instance=inst-abc) in runArgs, got %v", runArgs)
		}
	})

	t.Run("single_container_without_instance_id", func(t *testing.T) {
		plan, err := loader.GenerateSlotConfig(context.Background(), discInline, contracts.ComposeGenOptions{
			SlotID:   "slot-inst-4",
			StateDir: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("GenerateSlotConfig inline failed: %v", err)
		}
		dcBytes, err := os.ReadFile(plan.DevcontainerJSONPath)
		if err != nil {
			t.Fatal(err)
		}
		var dcMap map[string]any
		if err := json.Unmarshal(dcBytes, &dcMap); err != nil {
			t.Fatal(err)
		}
		runArgs, _ := dcMap["runArgs"].([]any)
		for _, a := range runArgs {
			if s, ok := a.(string); ok && strings.Contains(s, "ado.instance") {
				t.Fatalf("unexpected ado.instance in runArgs when InstanceID is empty: %v", runArgs)
			}
		}
	})
}
