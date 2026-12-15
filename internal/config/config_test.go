package config

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
