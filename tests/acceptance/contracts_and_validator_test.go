package acceptance

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/config"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/validator"
)

func repoRootDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dir := wd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate go.mod from %s", wd)
		}
		dir = parent
	}
}

func TestContractInvariants_LegacyBanAndZeroExternalCoupling(t *testing.T) {
	root := repoRootDir(t)

	// 1. go.mod must have zero dependency on ecosystem peers or IDEs.
	goModRaw, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	goModLow := strings.ToLower(string(goModRaw))
	for _, forbidden := range []string{"delivery-gate", "pr-gate", "ops-console", "slot-watch", "handbook", "vscode", "cursor", "windsurf", "antigravity", "jetbrains", "intellij"} {
		if strings.Contains(goModLow, forbidden) {
			t.Fatalf("go.mod contains forbidden external dependency/reference %q", forbidden)
		}
	}

	// 2. Scan all non-test files for legacy ban list, renamed symbols, ecosystem coupling, and IDE coupling.
	legacyBanRe := regexp.MustCompile(`(?i)(engine\.Dockerfile|engine-entrypoint\.sh|project\.env|repos\.json|install\.sh|SLOT_REPOS_FILE|SLOT_COPY_FILES|LIVE_SERVICE|LIVE_ENV_FILE|machine_max|session_max|--toolbox|detect_project_stack|run --live)`)
	legacyAllowedPaths := map[string]bool{
		"deploy/install.sh":             true,
		".github/workflows/release.yml": true,
		"README.md":                     true,
		"docs/HOW_TO_USE.md":            true,
	}
	oldNamesBanRe := regexp.MustCompile(`(?i)(dev-engine|DEV_ENGINE_|ENGINE_SOCKET|ENGINE_IMAGE|/run/dev-engine|engine\.sock)`)
	ecosystemBanRe := regexp.MustCompile(`(?i)(delivery-gate|pr-gate|ops-console|slot-watch|handbook)`)
	ideBanRe := regexp.MustCompile(`(?i)(visual[ _-]?studio[ _-]?code|vs[ _-]code|customizations\.vscode|cursor|windsurf|antigravity|jetbrains|intellij)`)
	ideAllowedPaths := map[string]bool{
		"deploy/install.sh":      true,
		"deploy/install.ps1":     true,
		"deploy/install-mcp.sh":  true,
		"deploy/install-mcp.ps1": true,
		"README.md":              true,
		"docs/HOW_TO_USE.md":     true,
	}

	err = filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, _ := filepath.Rel(root, p)
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			if d.Name() == ".git" || relSlash == "tests" {
				return filepath.SkipDir
			}
			return nil
		}
		if relSlash == "scripts/check-contracts.sh" {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.IndexByte(raw, 0) >= 0 {
			return nil
		}
		text := string(raw)
		if !legacyAllowedPaths[relSlash] {
			if m := legacyBanRe.FindString(text); m != "" {
				t.Errorf("%s contains banned legacy symbol %q", relSlash, m)
			}
		}
		if m := oldNamesBanRe.FindString(text); m != "" {
			t.Errorf("%s contains banned renamed dev-engine symbol %q", relSlash, m)
		}
		if m := ecosystemBanRe.FindString(text); m != "" {
			t.Errorf("%s contains banned external ecosystem reference %q", relSlash, m)
		}
		if !ideAllowedPaths[relSlash] {
			if m := ideBanRe.FindString(text); m != "" {
				t.Errorf("%s contains banned IDE/harness reference %q", relSlash, m)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}

	// 3. Verify scripts/check-contracts.sh exists and passes its static grep checks.
	scriptPath := filepath.Join(root, "scripts", "check-contracts.sh")
	scriptBytes, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read scripts/check-contracts.sh: %v", err)
	}
	scriptStr := string(scriptBytes)
	for _, requiredToken := range []string{"engine\\.Dockerfile", "SLOT_REPOS_FILE", "delivery-gate", "ops-console", "handbook", "go test -race ./..."} {
		if !strings.Contains(scriptStr, requiredToken) {
			t.Errorf("scripts/check-contracts.sh missing invariant check %q", requiredToken)
		}
	}
	if _, err := exec.LookPath("bash"); err == nil {
		cutIdx := strings.Index(scriptStr, "echo \"Verifying Go race test suite...\"")
		if cutIdx < 0 {
			t.Fatalf("unexpected scripts/check-contracts.sh format")
		}
		partial := strings.Replace(scriptStr[:cutIdx], `ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"`, `ROOT_DIR="`+root+`"`, 1)
		tmpScript := filepath.Join(t.TempDir(), "check-static.sh")
		if err := os.WriteFile(tmpScript, []byte(partial), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", tmpScript)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("scripts/check-contracts.sh static scan failed: %v\n%s", err, string(out))
		}
	}
}

func TestSecurityValidator_BlocksAllForbiddenFieldsAndAllowsShmSize(t *testing.T) {
	ctx := context.Background()
	loader := config.NewLoader()
	val := validator.NewValidator()

	validateProject := func(t *testing.T, dcJSON string, composeYAML string) (*contracts.ValidationReport, error) {
		t.Helper()
		dir := t.TempDir()
		agentDir := filepath.Join(dir, ".devcontainer", "agent-devcontainer")
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if composeYAML != "" {
			if err := os.WriteFile(filepath.Join(agentDir, "docker-compose.yml"), []byte(composeYAML), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(agentDir, "devcontainer.json"), []byte(dcJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		disc, err := loader.Discover(ctx, dir, "")
		if err != nil {
			t.Fatalf("Discover failed: %v", err)
		}
		return val.ValidateStatic(ctx, disc)
	}

	t.Run("allows_shm_size_within_slot_memory", func(t *testing.T) {
		dc := `{
  "dockerComposeFile": ["docker-compose.yml"],
  "service": "app",
  "hostRequirements": {"memory": "2gb"}
}`
		compose := `services:
  app:
    image: node:24.11-alpine3.22
    shm_size: "512mb"
    volumes:
      - shared-npm:/root/.npm
volumes:
  shared-npm:
    external: true
`
		rep, err := validateProject(t, dc, compose)
		if err != nil || rep == nil || !rep.Valid {
			t.Fatalf("expected valid config with shm_size <= memory, got err=%v rep=%+v", err, rep)
		}
	})

	t.Run("rejects_shm_size_exceeding_slot_memory", func(t *testing.T) {
		dc := `{
  "dockerComposeFile": ["docker-compose.yml"],
  "service": "app",
  "hostRequirements": {"memory": "1gb"}
}`
		compose := `services:
  app:
    image: node:24.11-alpine3.22
    shm_size: "2gb"
`
		rep, err := validateProject(t, dc, compose)
		if !contracts.IsCode(err, contracts.ErrConfigValidation) || rep.Valid {
			t.Fatalf("expected ERR_CONFIG_VALIDATION for excessive shm_size, got err=%v rep=%+v", err, rep)
		}
	})

	dcForbiddenCases := []struct {
		name string
		json string
	}{
		{"initializeCommand_string", `{"image":"alpine","initializeCommand":"id"}`},
		{"initializeCommand_array", `{"image":"alpine","initializeCommand":["sh","-c","id"]}`},
		{"runArgs_privileged", `{"image":"alpine","runArgs":["--privileged"]}`},
		{"runArgs_net_host", `{"image":"alpine","runArgs":["--net=host"]}`},
		{"runArgs_network_host", `{"image":"alpine","runArgs":["--network=host"]}`},
		{"runArgs_network_host_split", `{"image":"alpine","runArgs":["--network","host"]}`},
		{"runArgs_pid_host", `{"image":"alpine","runArgs":["--pid=host"]}`},
		{"runArgs_ipc_host", `{"image":"alpine","runArgs":["--ipc=host"]}`},
		{"runArgs_userns_host", `{"image":"alpine","runArgs":["--userns=host"]}`},
		{"runArgs_cgroupns_host", `{"image":"alpine","runArgs":["--cgroupns=host"]}`},
		{"runArgs_bind_v", `{"image":"alpine","runArgs":["-v","/etc:/hostetc"]}`},
		{"runArgs_bind_volume", `{"image":"alpine","runArgs":["--volume=/etc:/hostetc"]}`},
		{"runArgs_bind_mount", `{"image":"alpine","runArgs":["--mount=type=bind,source=/etc,target=/hostetc"]}`},
		{"runArgs_cap_add", `{"image":"alpine","runArgs":["--cap-add=SYS_ADMIN"]}`},
		{"runArgs_security_opt", `{"image":"alpine","runArgs":["--security-opt=seccomp=unconfined"]}`},
		{"runArgs_device", `{"image":"alpine","runArgs":["--device=/dev/kvm"]}`},
		{"runArgs_docker_sock", `{"image":"alpine","runArgs":["-v","/var/run/docker.sock:/var/run/docker.sock"]}`},
		{"mounts_bind_string", `{"image":"alpine","mounts":["type=bind,source=/tmp,target=/hosttmp"]}`},
		{"mounts_bind_object", `{"image":"alpine","mounts":[{"type":"bind","source":"/tmp","target":"/hosttmp"}]}`},
		{"mounts_docker_sock", `{"image":"alpine","mounts":["type=bind,source=/var/run/docker.sock,target=/var/run/docker.sock"]}`},
		{"workspaceMount_bind", `{"image":"alpine","workspaceMount":"type=bind,source=/tmp,target=/workspaces"}`},
		{"privileged_true", `{"image":"alpine","privileged":true}`},
		{"capAdd", `{"image":"alpine","capAdd":["NET_ADMIN"]}`},
		{"securityOpt", `{"image":"alpine","securityOpt":["apparmor=unconfined"]}`},
		{"plaintext_ghp", `{"image":"alpine","containerEnv":{"GH_TOKEN":"ghp_1234567890abcdefghij123456"}}`},
		{"plaintext_github_pat", `{"image":"alpine","remoteEnv":{"TOKEN":"github_pat_1234567890abcdefghij123456"}}`},
		{"plaintext_pem", `{"image":"alpine","containerEnv":{"SSH_KEY":"-----BEGIN OPENSSH PRIVATE KEY-----\nAAAA"}}`},
		{"plaintext_secret_literal", `{"image":"alpine","containerEnv":{"MY_API_KEY":"literal_secret_value_longer_than_20_chars"}}`},
	}

	for _, tc := range dcForbiddenCases {
		t.Run("devcontainer_"+tc.name, func(t *testing.T) {
			rep, err := validateProject(t, tc.json, "")
			if !contracts.IsCode(err, contracts.ErrConfigValidation) || rep.Valid {
				t.Fatalf("expected ERR_CONFIG_VALIDATION for %s, got err=%v rep=%+v", tc.name, err, rep)
			}
		})
	}

	composeForbiddenCases := []struct {
		name    string
		compose string
	}{
		{"privileged", "services:\n  app:\n    image: alpine\n    privileged: true\n"},
		{"network_mode_host", "services:\n  app:\n    image: alpine\n    network_mode: host\n"},
		{"network_mode_service", "services:\n  app:\n    image: alpine\n    network_mode: \"service:other\"\n"},
		{"network_mode_container", "services:\n  app:\n    image: alpine\n    network_mode: \"container:other\"\n"},
		{"pid_host", "services:\n  app:\n    image: alpine\n    pid: host\n"},
		{"ipc_host", "services:\n  app:\n    image: alpine\n    ipc: host\n"},
		{"userns_mode_host", "services:\n  app:\n    image: alpine\n    userns_mode: host\n"},
		{"cgroup_host", "services:\n  app:\n    image: alpine\n    cgroup: host\n"},
		{"uts_host", "services:\n  app:\n    image: alpine\n    uts: host\n"},
		{"volumes_from", "services:\n  app:\n    image: alpine\n    volumes_from:\n      - other\n"},
		{"env_file", "services:\n  app:\n    image: alpine\n    env_file:\n      - .env\n"},
		{"extends", "services:\n  app:\n    extends:\n      service: base\n"},
		{"build_additional_contexts", "services:\n  app:\n    build:\n      context: .\n      additional_contexts:\n        extra: /etc\n"},
		{"devices", "services:\n  app:\n    image: alpine\n    devices:\n      - /dev/net/tun:/dev/net/tun\n"},
		{"cap_add", "services:\n  app:\n    image: alpine\n    cap_add:\n      - SYS_ADMIN\n"},
		{"security_opt_unconfined", "services:\n  app:\n    image: alpine\n    security_opt:\n      - seccomp:unconfined\n"},
		{"bind_mount_short", "services:\n  app:\n    image: alpine\n    volumes:\n      - /etc:/hostetc\n"},
		{"bind_mount_long", "services:\n  app:\n    image: alpine\n    volumes:\n      - type: bind\n        source: /tmp\n        target: /hosttmp\n"},
		{"docker_sock", "services:\n  app:\n    image: alpine\n    volumes:\n      - /var/run/docker.sock:/var/run/docker.sock\n"},
		{"driver_opts_bind", "services:\n  app:\n    image: alpine\n    volumes:\n      - hostbind:/data\nvolumes:\n  hostbind:\n    driver_opts:\n      type: none\n      o: bind\n      device: /tmp\n"},
		{"secrets_file", "services:\n  app:\n    image: alpine\nsecrets:\n  my_sec:\n    file: ./secret.txt\n"},
		{"configs_file", "services:\n  app:\n    image: alpine\nconfigs:\n  my_cfg:\n    file: ./cfg.txt\n"},
		{"plaintext_token", "services:\n  app:\n    image: alpine\n    environment:\n      GH_TOKEN: ghp_1234567890abcdefghij123456\n"},
	}

	baseDCForCompose := `{"dockerComposeFile":["docker-compose.yml"],"service":"app"}`
	for _, tc := range composeForbiddenCases {
		t.Run("compose_"+tc.name, func(t *testing.T) {
			rep, err := validateProject(t, baseDCForCompose, tc.compose)
			if !contracts.IsCode(err, contracts.ErrConfigValidation) || rep.Valid {
				t.Fatalf("expected ERR_CONFIG_VALIDATION for compose %s, got err=%v rep=%+v", tc.name, err, rep)
			}
		})
	}

	inlineForbiddenCases := []struct {
		name string
		json string
	}{
		{"build_dockerfile", `{"build":{"dockerfile":"Dockerfile","context":"."}}`},
		{"legacy_dockerFile", `{"dockerFile":"Dockerfile"}`},
		{"dockerComposeFile", `{"dockerComposeFile":["docker-compose.yml"],"service":"app"}`},
		{"env_file", `{"image":"alpine","env_file":[".env"]}`},
		{"initializeCommand", `{"image":"alpine","initializeCommand":"echo hi"}`},
		{"relative_dotdot", `{"image":"alpine","containerEnv":{"CFG":"../secret.json"}}`},
		{"relative_dotslash", `{"image":"alpine","containerEnv":{"CFG":"./local.json"}}`},
	}

	for _, tc := range inlineForbiddenCases {
		t.Run("inline_"+tc.name, func(t *testing.T) {
			disc, err := loader.Discover(ctx, "", tc.json)
			if err != nil {
				t.Fatalf("Discover inline failed unexpectedly: %v", err)
			}
			rep, err := val.ValidateStatic(ctx, disc)
			if !contracts.IsCode(err, contracts.ErrConfigValidation) || rep.Valid {
				t.Fatalf("expected ERR_CONFIG_VALIDATION for inline %s, got err=%v rep=%+v", tc.name, err, rep)
			}
		})
	}

	t.Run("post_read_validation_blocks_escapes", func(t *testing.T) {
		priv := true
		_, err := val.ValidatePostRead(ctx, &contracts.DevcontainerConfig{
			Image:             "alpine",
			InitializeCommand: "whoami",
			Privileged:        &priv,
			CapAdd:            []string{"SYS_PTRACE"},
			SecurityOpt:       []string{"seccomp=unconfined"},
			RunArgs:           []string{"--net=host"},
			Mounts:            []contracts.MountSpec{{Type: "bind", Source: "/etc", Target: "/hostetc"}},
		}, "read-configuration")
		if !contracts.IsCode(err, contracts.ErrConfigValidation) {
			t.Fatalf("expected ERR_CONFIG_VALIDATION from ValidatePostRead, got %v", err)
		}
	})
}

var authV3LegacyBanRe = regexp.MustCompile(`(profiles\.json|agent\.env|SigningSourceAuto|pin-vault|ProjectAuthConfig|(contracts\.|type[[:space:]]+)IdentityProfile([^A-Za-z0-9_]|$)|IdentityProfilesFile|ProfileAuthProvider|contracts\.AuthProviderV3|FORGE_AUTH|FORGE_SECRET_|FORGE_APP_|GIT_SIGNING_|populateAuthTelemetryFromAgentEnv|readProjectIdentity)`)

func scanRepoForAuthV3Bans(root string) ([]string, error) {
	var violations []string
	legacyProfilesGo := filepath.Join(root, "internal", "auth", "profiles.go")
	if _, err := os.Stat(legacyProfilesGo); err == nil {
		violations = append(violations, "internal/auth/profiles.go: deleted legacy file still exists")
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	err := filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if relSlash == "scripts/check-contracts.sh" || relSlash == "tests/acceptance/contracts_and_validator_test.go" {
			return nil
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if bytes.IndexByte(raw, 0) >= 0 {
			return nil
		}
		text := string(raw)
		if m := authV3LegacyBanRe.FindString(text); m != "" {
			violations = append(violations, relSlash+": banned Auth v3 legacy token "+m)
		}
		if strings.HasSuffix(relSlash, ".go") && !strings.HasSuffix(relSlash, "_test.go") &&
			(strings.HasPrefix(relSlash, "internal/") || strings.HasPrefix(relSlash, "cmd/")) {
			if strings.Contains(text, "generateEd25519Keypair") {
				violations = append(violations, relSlash+": generateEd25519Keypair must not exist in production code")
			}
		}
		return nil
	})
	return violations, err
}

func TestAuthV3_ZeroLegacySymbolsAndFiles(t *testing.T) {
	// 1. Falsification check on a synthetic repository tree: verify self-exclusion, tests/ coverage, and keygen rules.
	synth := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		full := filepath.Join(synth, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(".git/config", "pin-vault profiles.json agent.env\n")
	mustWrite("scripts/check-contracts.sh", "BANNED='profiles.json|agent.env|SigningSourceAuto|pin-vault'\n")
	mustWrite("tests/acceptance/contracts_and_validator_test.go", "pin-vault profiles.json SigningSourceAuto\n")
	mustWrite("internal/auth/testkey_test.go", "package auth\nfunc generateEd25519Keypair() {}\n")
	mustWrite("internal/auth/profile_v3.go", "package auth\n")

	if got, err := scanRepoForAuthV3Bans(synth); err != nil || len(got) != 0 {
		t.Fatalf("expected clean synthetic repo to pass Auth v3 ban scan, got violations=%v err=%v", got, err)
	}

	plantedCases := []struct {
		rel  string
		body string
	}{
		{"internal/auth/profiles.go", "package auth\n"},
		{"internal/auth/sshkey.go", "package auth\nfunc generateEd25519Keypair() {}\n"},
		{"tests/acceptance/planted_test.go", "package acceptance\n// pin-vault fixture\n"},
		{"tests/unit_legacy_test.go", "package tests\nconst k = \"SigningSourceAuto\"\n"},
		{"docs/HOW_TO_USE.md", "Configure profiles.json and agent.env\n"},
		{"internal/pkg/env.go", "package pkg\nconst a = \"FORGE_AUTH\"\nconst b = \"GIT_SIGNING_KEY\"\n"},
	}
	for _, tc := range plantedCases {
		mustWrite(tc.rel, tc.body)
		got, err := scanRepoForAuthV3Bans(synth)
		_ = os.Remove(filepath.Join(synth, filepath.FromSlash(tc.rel)))
		if err != nil || len(got) == 0 {
			t.Fatalf("expected planted legacy artifact %s to fail Auth v3 ban scan, got violations=%v err=%v", tc.rel, got, err)
		}
	}

	// 2. Verify scripts/check-contracts.sh enforces Auth v3 bans across the repository including tests/.
	root := repoRootDir(t)
	scriptBytes, err := os.ReadFile(filepath.Join(root, "scripts", "check-contracts.sh"))
	if err != nil {
		t.Fatalf("read scripts/check-contracts.sh: %v", err)
	}
	scriptStr := string(scriptBytes)
	for _, tok := range []string{
		"BANNED_AUTH_V3_PATTERN",
		"profiles\\.json",
		"agent\\.env",
		"SigningSourceAuto",
		"pin-vault",
		"FORGE_AUTH",
		"GIT_SIGNING_",
		"internal/auth/profiles.go",
	} {
		if !strings.Contains(scriptStr, tok) {
			t.Fatalf("scripts/check-contracts.sh missing Auth v3 contract check %q", tok)
		}
	}
	expectedPatLine := "BANNED_AUTH_V3_PATTERN='" + authV3LegacyBanRe.String() + "'"
	if !strings.Contains(scriptStr, expectedPatLine) {
		t.Fatalf("expected scripts/check-contracts.sh to share exact canonical regex %s", expectedPatLine)
	}

	// Parity cases on synthetic tree: suffixed IdentityProfileV2 and NUL binary files pass; nested sub/check-contracts.sh fails.
	mustWrite("internal/pkg/v2.go", "package pkg\ntype IdentityProfileStore struct{}\nvar _ = contracts.IdentityProfileV2{}\n")
	mustWrite("assets/fixture.bin", "BIN\x00"+("agent"+".env")+"\n")
	if got, pErr := scanRepoForAuthV3Bans(synth); pErr != nil || len(got) != 0 {
		t.Fatalf("expected IdentityProfileV2 and NUL binary file to pass Go scanner, got violations=%v err=%v", got, pErr)
	}
	mustWrite("internal/pkg/v1_bad.go", "package pkg\nvar _ = contracts.IdentityProfile{}\n")
	if got, pErr := scanRepoForAuthV3Bans(synth); pErr != nil || len(got) == 0 {
		t.Fatalf("expected exact contracts.IdentityProfile to fail Go scanner, got violations=%v err=%v", got, pErr)
	}
	_ = os.Remove(filepath.Join(synth, "internal", "pkg", "v1_bad.go"))

	mustWrite("sub/check-contracts.sh", "echo "+("pin"+"-vault")+"\n")
	if got, pErr := scanRepoForAuthV3Bans(synth); pErr != nil || len(got) == 0 {
		t.Fatalf("expected nested sub/check-contracts.sh to fail Go scanner, got violations=%v err=%v", got, pErr)
	}
	_ = os.Remove(filepath.Join(synth, "sub", "check-contracts.sh"))

	if _, err := exec.LookPath("bash"); err == nil {
		cutIdx := strings.Index(scriptStr, "echo \"Verifying Go race test suite...\"")
		if cutIdx < 0 {
			t.Fatalf("unexpected scripts/check-contracts.sh format")
		}
		runStaticOn := func(targetDir string) (string, error) {
			partial := strings.Replace(scriptStr[:cutIdx], `ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"`, `ROOT_DIR="`+targetDir+`"`, 1)
			tmpScript := filepath.Join(t.TempDir(), "check-auth-v3-static.sh")
			if wErr := os.WriteFile(tmpScript, []byte(partial), 0o755); wErr != nil {
				t.Fatal(wErr)
			}
			cmd := exec.Command("bash", tmpScript)
			cmd.Dir = targetDir
			out, rErr := cmd.CombinedOutput()
			return string(out), rErr
		}

		// Clean synth (with IdentityProfileV2, NUL binary file, and root self-excluded files) must pass bash scanner too.
		if out, rErr := runStaticOn(synth); rErr != nil {
			t.Fatalf("expected clean synthetic repo with IdentityProfileV2 and NUL binary to pass check-contracts.sh, err=%v:\n%s", rErr, out)
		}

		// Exact contracts.IdentityProfile, tests/planted_test.go, and nested sub/check-contracts.sh must all fail bash scanner too.
		for _, bad := range []struct {
			rel  string
			body string
		}{
			{"tests/planted_test.go", "package tests\n// " + ("pin" + "-vault") + "\n"},
			{"internal/pkg/v1_bad.go", "package pkg\nvar _ = contracts.IdentityProfile{}\n"},
			{"sub/check-contracts.sh", "echo " + ("pin" + "-vault") + "\n"},
			{"sub/contracts_and_validator_test.go", "package sub\n// " + ("agent" + ".env") + "\n"},
		} {
			mustWrite(bad.rel, bad.body)
			out, rErr := runStaticOn(synth)
			_ = os.Remove(filepath.Join(synth, filepath.FromSlash(bad.rel)))
			if rErr == nil {
				t.Fatalf("expected check-contracts.sh to reject %s, output:\n%s", bad.rel, out)
			}
		}
	}

	// 3. Scan the live repository (including tests/) for zero Auth v3 legacy symbols or files.
	violations, err := scanRepoForAuthV3Bans(root)
	if err != nil {
		t.Fatalf("walk live repository: %v", err)
	}
	for _, v := range violations {
		t.Errorf("Auth v3 hard-cutover violation: %s", v)
	}
}
