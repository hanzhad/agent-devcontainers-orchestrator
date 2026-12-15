package auth

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const (
	defaultGitHubAPIBase = "https://api.github.com"
	defaultRuntimeDir    = "/run/devcontainer-orchestrator"
)

var (
	validRemoteUserRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	validKeySegmentRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	tokenPatternRe    = regexp.MustCompile(`(gh[pousr]_[A-Za-z0-9_]{8,}|github_pat_[A-Za-z0-9_]{8,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})`)
)

// CommandRunner executes an external command such as docker exec -i.
type CommandRunner func(ctx context.Context, stdin []byte, name string, args ...string) (stdout, stderr string, err error)

// Config configures the Auth Manager.
type Config struct {
	StateDir      string
	HTTPClient    *http.Client
	DockerExec    CommandRunner
	RuntimeDir    string
	GitHubAPIBase string
}

// Manager implements contracts.AuthProvider for agent.env validation, RAM pin-vault,
// GitHub App JWT exchange, SSH signing key provisioning, and live token checks.
type Manager struct {
	stateDir      string
	runtimeDir    string
	httpClient    *http.Client
	dockerExec    CommandRunner
	githubAPIBase string

	mu        sync.RWMutex
	ramTokens map[string]string

	signingMu sync.Mutex
}

// New constructs an Auth Manager implementing contracts.AuthProvider.
func New(cfg Config) *Manager {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	runner := cfg.DockerExec
	if runner == nil {
		runner = defaultCommandRunner
	}
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.GitHubAPIBase), "/")
	if apiBase == "" {
		apiBase = defaultGitHubAPIBase
	}
	runtimeDir := strings.TrimSpace(cfg.RuntimeDir)
	if runtimeDir == "" {
		if info, err := os.Stat(defaultRuntimeDir); err == nil && info.IsDir() {
			runtimeDir = defaultRuntimeDir
		}
	}

	return &Manager{
		stateDir:      cfg.StateDir,
		runtimeDir:    runtimeDir,
		httpClient:    client,
		dockerExec:    runner,
		githubAPIBase: apiBase,
		ramTokens:     make(map[string]string),
	}
}

func defaultCommandRunner(ctx context.Context, stdin []byte, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

// AgentEnvPath returns the canonical path to .devcontainer/agent-devcontainer/agent.env.
func AgentEnvPath(projectRoot string) string {
	return filepath.Join(projectRoot, ".devcontainer", "agent-devcontainer", "agent.env")
}

// ValidateIdentity reads agent.env, enforces mode 0600, verifies GIT_USER_NAME and GIT_USER_EMAIL,
// and parses FORGE_AUTH=ram|token|app.
func (m *Manager) ValidateIdentity(_ context.Context, projectRoot string) (string, string, contracts.AuthMode, error) {
	envMap, envPath, err := readValidatedAgentEnv(projectRoot)
	if err != nil {
		return "", "", "", err
	}

	name := strings.TrimSpace(envMap["GIT_USER_NAME"])
	email := strings.TrimSpace(envMap["GIT_USER_EMAIL"])
	if name == "" || email == "" {
		return "", "", "", contracts.NewError(
			contracts.ErrIdentityMissing,
			"GIT_USER_NAME and GIT_USER_EMAIL must both be non-empty in agent.env",
		).WithLocation(envPath, 0, "GIT_USER_NAME/GIT_USER_EMAIL").
			WithHint("Set GIT_USER_NAME and GIT_USER_EMAIL in .devcontainer/agent-devcontainer/agent.env (chmod 0600).")
	}

	rawMode := strings.ToLower(strings.TrimSpace(envMap["FORGE_AUTH"]))
	var mode contracts.AuthMode
	switch rawMode {
	case string(contracts.AuthModeRAM):
		mode = contracts.AuthModeRAM
	case string(contracts.AuthModeToken):
		mode = contracts.AuthModeToken
	case string(contracts.AuthModeApp):
		mode = contracts.AuthModeApp
	default:
		return "", "", "", contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("invalid or missing FORGE_AUTH=%q in agent.env", rawMode),
		).WithLocation(envPath, 0, "FORGE_AUTH").
			WithHint("Set FORGE_AUTH to ram, token, or app in agent.env.")
	}

	return name, email, mode, nil
}

// UnlockRAM stores a project's RAM pin-vault token in memory and optional tmpfs (0600).
func (m *Manager) UnlockRAM(_ context.Context, projectKey string, token string) error {
	key := strings.TrimSpace(projectKey)
	if key == "" || !validKeySegmentRe.MatchString(key) {
		return contracts.NewError(contracts.ErrInvalidArgument, "invalid project_key for RAM unlock")
	}
	trimmedToken := strings.TrimSpace(token)
	if trimmedToken == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "RAM unlock token must be non-empty")
	}

	m.mu.Lock()
	m.ramTokens[key] = trimmedToken
	m.mu.Unlock()

	if m.runtimeDir != "" {
		tokenDir := filepath.Join(m.runtimeDir, "ram-tokens")
		if err := os.MkdirAll(tokenDir, 0o700); err == nil {
			tokenFile := filepath.Join(tokenDir, key)
			_ = writeSecretFileAtomic(tokenFile, []byte(trimmedToken), 0o600)
		}
	}
	return nil
}

// IsRAMUnlocked reports whether a project has a RAM pin-vault token available.
func (m *Manager) IsRAMUnlocked(projectKey string) bool {
	key := strings.TrimSpace(projectKey)
	if key == "" || !validKeySegmentRe.MatchString(key) {
		return false
	}

	m.mu.RLock()
	tok := m.ramTokens[key]
	m.mu.RUnlock()
	if tok != "" {
		return true
	}

	if m.runtimeDir != "" {
		tokenFile := filepath.Join(m.runtimeDir, "ram-tokens", key)
		if info, err := os.Stat(tokenFile); err == nil && info.Mode().IsRegular() {
			if runtime.GOOS == "windows" || info.Mode().Perm() == 0o600 {
				if raw, err := os.ReadFile(tokenFile); err == nil {
					if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
						m.mu.Lock()
						m.ramTokens[key] = trimmed
						m.mu.Unlock()
						return true
					}
				}
			}
		}
	}
	return false
}

// MintGitToken returns a short-lived or project-scoped Git/Forge token strictly for engine operations.
func (m *Manager) MintGitToken(ctx context.Context, projectRoot string, projectKey string) (string, error) {
	_, _, mode, err := m.ValidateIdentity(ctx, projectRoot)
	if err != nil {
		return "", err
	}
	envMap, envPath, err := readValidatedAgentEnv(projectRoot)
	if err != nil {
		return "", err
	}

	switch mode {
	case contracts.AuthModeRAM:
		if !m.IsRAMUnlocked(projectKey) {
			return "", contracts.NewError(
				contracts.ErrAuthLocked,
				fmt.Sprintf("RAM credential for project %q is locked", projectKey),
			).WithHint("Run `pin-vault unlock` or `devcontainer-orchestrator auth-unlock --project " + projectKey + "`.")
		}
		m.mu.RLock()
		tok := m.ramTokens[strings.TrimSpace(projectKey)]
		m.mu.RUnlock()
		if tok == "" {
			return "", contracts.NewError(contracts.ErrAuthLocked, "RAM credential is locked")
		}
		return tok, nil

	case contracts.AuthModeToken:
		tok := strings.TrimSpace(envMap["GH_TOKEN"])
		if tok == "" {
			return "", contracts.NewError(
				contracts.ErrAuthFailed,
				"GH_TOKEN is missing or empty in agent.env",
			).WithLocation(envPath, 0, "GH_TOKEN").
				WithHint("Set GH_TOKEN in agent.env or switch to FORGE_AUTH=ram.")
		}
		return tok, nil

	case contracts.AuthModeApp:
		jwtToken, instID, repos, err := buildAppJWTFromEnv(projectRoot, envMap, envPath)
		if err != nil {
			return "", err
		}
		tok, err := m.exchangeInstallationToken(ctx, jwtToken, instID, repos)
		if err != nil {
			return "", err
		}
		return tok, nil

	default:
		return "", contracts.NewError(contracts.ErrAuthFailed, fmt.Sprintf("unsupported auth mode %q", mode))
	}
}

// ProvisionSigningKey generates or loads an ed25519 SSH signing key in STATE_DIR/signing/<project_key>/
// and streams it via docker exec -i into /home/<remoteUser>/.ssh/container_signing without mounting STATE_DIR.
func (m *Manager) ProvisionSigningKey(ctx context.Context, projectKey string, containerID string, remoteUser string) (string, error) {
	key := strings.TrimSpace(projectKey)
	if key == "" || !validKeySegmentRe.MatchString(key) {
		return "", contracts.NewError(contracts.ErrInvalidArgument, "invalid project_key for signing key")
	}
	if strings.TrimSpace(m.stateDir) == "" {
		return "", contracts.NewError(contracts.ErrInvalidArgument, "StateDir is required to store signing keys")
	}

	m.signingMu.Lock()
	defer m.signingMu.Unlock()

	signingDir := filepath.Join(m.stateDir, "signing", key)
	if err := os.MkdirAll(signingDir, 0o700); err != nil {
		return "", contracts.WrapError(contracts.ErrInternal, "create signing directory", err)
	}
	privPath := filepath.Join(signingDir, "container_signing")
	pubPath := privPath + ".pub"

	var privBytes []byte
	var pubStr string

	privInfo, privErr := os.Stat(privPath)
	pubRaw, pubErr := os.ReadFile(pubPath)
	if privErr == nil && pubErr == nil && len(bytes.TrimSpace(pubRaw)) > 0 {
		if runtime.GOOS != "windows" && privInfo.Mode().Perm() != 0o600 {
			return "", contracts.NewError(
				contracts.ErrAuthFailed,
				fmt.Sprintf("signing private key %s has unsafe mode %#o (must be 0600)", privPath, privInfo.Mode().Perm()),
			).WithLocation(privPath, 0, "permissions").WithHint("Run `chmod 0600 " + privPath + "`.")
		}
		var err error
		privBytes, err = os.ReadFile(privPath)
		if err != nil {
			return "", contracts.WrapError(contracts.ErrInternal, "read signing private key", err)
		}
		pubStr = string(pubRaw)
	} else {
		var err error
		privBytes, pubStr, err = generateEd25519Keypair("agent-devcontainer-" + key)
		if err != nil {
			return "", contracts.WrapError(contracts.ErrInternal, "generate ed25519 signing key", err)
		}
		if err := writeSecretFileAtomic(privPath, privBytes, 0o600); err != nil {
			return "", contracts.WrapError(contracts.ErrInternal, "persist signing private key", err)
		}
		if err := writeSecretFileAtomic(pubPath, []byte(pubStr), 0o644); err != nil {
			return "", contracts.WrapError(contracts.ErrInternal, "persist signing public key", err)
		}
	}

	if strings.TrimSpace(containerID) != "" {
		user := strings.TrimSpace(remoteUser)
		if user == "" {
			user = "root"
		}
		if !validRemoteUserRe.MatchString(user) {
			return "", contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid remoteUser %q", remoteUser))
		}
		homeDir := "/home/" + user
		if user == "root" {
			homeDir = "/root"
		}
		sshDir := homeDir + "/.ssh"

		chownSuffix := ""
		if user != "root" {
			chownSuffix = fmt.Sprintf(` && { [ "$(id -u)" != "0" ] || chown -R %s %s; }`, user, sshDir)
		}

		privCmd := fmt.Sprintf(
			"umask 077 && mkdir -p %s && chmod 700 %s && cat > %s/container_signing && chmod 600 %s/container_signing%s",
			sshDir, sshDir, sshDir, sshDir, chownSuffix,
		)
		if _, stderr, err := m.dockerExec(ctx, privBytes, "docker", "exec", "-i", containerID, "sh", "-c", privCmd); err != nil {
			return "", contracts.WrapError(
				contracts.ErrInternal,
				fmt.Sprintf("stream signing private key into container (%s)", strings.TrimSpace(stderr)),
				err,
			)
		}

		pubCmd := fmt.Sprintf("cat > %s/container_signing.pub && chmod 644 %s/container_signing.pub%s", sshDir, sshDir, chownSuffix)
		if _, stderr, err := m.dockerExec(ctx, []byte(pubStr), "docker", "exec", "-i", containerID, "sh", "-c", pubCmd); err != nil {
			return "", contracts.WrapError(
				contracts.ErrInternal,
				fmt.Sprintf("stream signing public key into container (%s)", strings.TrimSpace(stderr)),
				err,
			)
		}
	}

	return strings.TrimSpace(pubStr), nil
}

// DoctorLive validates the project's live GitHub credential against /user or /app
// and redacts all token material from error messages.
func (m *Manager) DoctorLive(ctx context.Context, projectRoot string, projectKey string) (*contracts.DoctorCheck, error) {
	_, _, mode, err := m.ValidateIdentity(ctx, projectRoot)
	if err != nil {
		return &contracts.DoctorCheck{
			Name:    "auth_live",
			Status:  "fail",
			Message: RedactSecrets(err.Error()),
			Hint:    "Fix .devcontainer/agent-devcontainer/agent.env identity and permissions (0600).",
		}, err
	}

	tok, err := m.MintGitToken(ctx, projectRoot, projectKey)
	if err != nil {
		return &contracts.DoctorCheck{
			Name:    "auth_live",
			Status:  "fail",
			Message: RedactSecrets(err.Error()),
			Hint:    "Ensure credentials are unlocked or configured correctly.",
		}, contracts.WrapError(extractCode(err, contracts.ErrAuthFailed), RedactSecrets(err.Error()), nil)
	}

	var checkURL string
	var authHeader string
	var secretsToRedact []string
	secretsToRedact = append(secretsToRedact, tok)

	if mode == contracts.AuthModeApp {
		envMap, envPath, envErr := readValidatedAgentEnv(projectRoot)
		if envErr != nil {
			return &contracts.DoctorCheck{
				Name:    "auth_live",
				Status:  "fail",
				Message: RedactSecrets(envErr.Error()),
			}, envErr
		}
		jwtToken, _, _, jwtErr := buildAppJWTFromEnv(projectRoot, envMap, envPath)
		if jwtErr != nil {
			return &contracts.DoctorCheck{
				Name:    "auth_live",
				Status:  "fail",
				Message: RedactSecrets(jwtErr.Error()),
			}, jwtErr
		}
		secretsToRedact = append(secretsToRedact, jwtToken)
		checkURL = m.githubAPIBase + "/app"
		authHeader = "Bearer " + jwtToken
	} else {
		checkURL = m.githubAPIBase + "/user"
		authHeader = "Bearer " + tok
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, checkURL, nil)
	if err != nil {
		msg := RedactSecrets(err.Error(), secretsToRedact...)
		return &contracts.DoctorCheck{Name: "auth_live", Status: "fail", Message: msg}, contracts.NewError(contracts.ErrAuthFailed, msg)
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		msg := RedactSecrets(fmt.Sprintf("GitHub API check failed: %v", err), secretsToRedact...)
		return &contracts.DoctorCheck{
			Name:    "auth_live",
			Status:  "fail",
			Message: msg,
			Hint:    "Verify network connectivity to GitHub API.",
		}, contracts.NewError(contracts.ErrAuthFailed, msg)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := RedactSecrets(
			fmt.Sprintf("GitHub API %s returned HTTP %d: %s", checkURL, resp.StatusCode, strings.TrimSpace(string(body))),
			secretsToRedact...,
		)
		return &contracts.DoctorCheck{
			Name:    "auth_live",
			Status:  "fail",
			Message: msg,
			Hint:    "Refresh or replace the project credential.",
		}, contracts.NewError(contracts.ErrAuthFailed, msg)
	}

	return &contracts.DoctorCheck{
		Name:    "auth_live",
		Status:  "pass",
		Message: fmt.Sprintf("GitHub %s credential check succeeded (%s)", mode, checkURL),
	}, nil
}

// RedactSecrets strips explicit secret literals and recognized token formats from text.
func RedactSecrets(text string, secrets ...string) string {
	out := text
	for _, s := range secrets {
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "[REDACTED]")
		}
	}
	out = tokenPatternRe.ReplaceAllString(out, "[REDACTED]")
	return out
}

func readValidatedAgentEnv(projectRoot string) (map[string]string, string, error) {
	if strings.TrimSpace(projectRoot) == "" {
		return nil, "", contracts.NewError(contracts.ErrIdentityMissing, "projectRoot is required to locate agent.env")
	}
	envPath := AgentEnvPath(projectRoot)
	info, err := os.Stat(envPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, envPath, contracts.NewError(
				contracts.ErrIdentityMissing,
				fmt.Sprintf("missing required identity file %s", envPath),
			).WithLocation(envPath, 0, "").
				WithHint("Create .devcontainer/agent-devcontainer/agent.env with chmod 0600 defining GIT_USER_NAME, GIT_USER_EMAIL, and FORGE_AUTH.")
		}
		return nil, envPath, contracts.WrapError(contracts.ErrAuthFailed, "stat agent.env", err).WithLocation(envPath, 0, "")
	}
	if !info.Mode().IsRegular() {
		return nil, envPath, contracts.NewError(contracts.ErrAuthFailed, "agent.env must be a regular file").WithLocation(envPath, 0, "")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		return nil, envPath, contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("agent.env permissions %#o are too permissive; mode 0600 is required", info.Mode().Perm()),
		).WithLocation(envPath, 0, "permissions").
			WithHint("Run `chmod 0600 " + envPath + "`.")
	}

	raw, err := os.ReadFile(envPath)
	if err != nil {
		return nil, envPath, contracts.WrapError(contracts.ErrAuthFailed, "read agent.env", err).WithLocation(envPath, 0, "")
	}
	return parseDotEnv(raw), envPath, nil
}

func parseDotEnv(raw []byte) map[string]string {
	out := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		out[key] = val
	}
	return out
}

func buildAppJWTFromEnv(projectRoot string, envMap map[string]string, envPath string) (jwtToken string, installationID string, repos []string, err error) {
	appID := strings.TrimSpace(envMap["FORGE_APP_ID"])
	installationID = strings.TrimSpace(envMap["FORGE_APP_INSTALLATION_ID"])
	keyFile := strings.TrimSpace(envMap["FORGE_APP_KEY_FILE"])
	rawRepos := strings.TrimSpace(envMap["FORGE_APP_REPOS"])

	if appID == "" {
		return "", "", nil, contracts.NewError(contracts.ErrAuthFailed, "FORGE_APP_ID is required for FORGE_AUTH=app").WithLocation(envPath, 0, "FORGE_APP_ID")
	}
	if installationID == "" {
		return "", "", nil, contracts.NewError(contracts.ErrAuthFailed, "FORGE_APP_INSTALLATION_ID is required for FORGE_AUTH=app").WithLocation(envPath, 0, "FORGE_APP_INSTALLATION_ID")
	}
	if keyFile == "" {
		return "", "", nil, contracts.NewError(contracts.ErrAuthFailed, "FORGE_APP_KEY_FILE is required for FORGE_AUTH=app").WithLocation(envPath, 0, "FORGE_APP_KEY_FILE")
	}

	resolvedKey := resolveAppKeyPath(projectRoot, keyFile)
	lowerExt := strings.ToLower(filepath.Ext(resolvedKey))
	if lowerExt != ".pem" && lowerExt != ".key" {
		return "", "", nil, contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("FORGE_APP_KEY_FILE %q must have .pem or .key extension", keyFile),
		).WithLocation(resolvedKey, 0, "FORGE_APP_KEY_FILE")
	}

	info, err := os.Stat(resolvedKey)
	if err != nil {
		return "", "", nil, contracts.WrapError(contracts.ErrAuthFailed, "stat FORGE_APP_KEY_FILE", err).WithLocation(resolvedKey, 0, "FORGE_APP_KEY_FILE")
	}
	if !info.Mode().IsRegular() {
		return "", "", nil, contracts.NewError(contracts.ErrAuthFailed, "FORGE_APP_KEY_FILE must be a regular file").WithLocation(resolvedKey, 0, "FORGE_APP_KEY_FILE")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		return "", "", nil, contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("FORGE_APP_KEY_FILE %s has mode %#o; mode 0600 is required", resolvedKey, info.Mode().Perm()),
		).WithLocation(resolvedKey, 0, "permissions").
			WithHint("Run `chmod 0600 " + resolvedKey + "`.")
	}

	pemRaw, err := os.ReadFile(resolvedKey)
	if err != nil {
		return "", "", nil, contracts.WrapError(contracts.ErrAuthFailed, "read FORGE_APP_KEY_FILE", err).WithLocation(resolvedKey, 0, "FORGE_APP_KEY_FILE")
	}
	rsaKey, err := parseRSAPrivateKey(pemRaw)
	if err != nil {
		return "", "", nil, contracts.WrapError(contracts.ErrAuthFailed, "parse GitHub App RSA private key", err).WithLocation(resolvedKey, 0, "FORGE_APP_KEY_FILE")
	}

	jwtToken, err = signRS256JWT(appID, rsaKey, time.Now().UTC())
	if err != nil {
		return "", "", nil, contracts.WrapError(contracts.ErrAuthFailed, "sign GitHub App JWT", err)
	}

	if rawRepos != "" {
		for _, r := range strings.Split(rawRepos, ",") {
			item := strings.TrimSpace(r)
			if item == "" {
				continue
			}
			if idx := strings.LastIndex(item, "/"); idx >= 0 {
				item = item[idx+1:]
			}
			repos = append(repos, item)
		}
	}

	return jwtToken, installationID, repos, nil
}

func resolveAppKeyPath(projectRoot, keyFile string) string {
	if filepath.IsAbs(keyFile) {
		return keyFile
	}
	inAgentDir := filepath.Join(projectRoot, ".devcontainer", "agent-devcontainer", keyFile)
	if _, err := os.Stat(inAgentDir); err == nil {
		return inAgentDir
	}
	return filepath.Join(projectRoot, keyFile)
}

func parseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("no PEM block found")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	anyKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rsaKey, ok := anyKey.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("private key is %T, expected *rsa.PrivateKey", anyKey)
	}
	return rsaKey, nil
}

func signRS256JWT(appID string, key *rsa.PrivateKey, now time.Time) (string, error) {
	headerJSON := `{"alg":"RS256","typ":"JWT"}`
	claims := map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(10 * time.Minute).Unix(),
		"iss": appID,
	}
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}

	headerB64 := base64.RawURLEncoding.EncodeToString([]byte(headerJSON))
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadJSON)
	signingInput := headerB64 + "." + payloadB64

	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (m *Manager) exchangeInstallationToken(ctx context.Context, jwtToken, installationID string, repos []string) (string, error) {
	endpoint := fmt.Sprintf("%s/app/installations/%s/access_tokens", m.githubAPIBase, installationID)

	var bodyReader io.Reader
	if len(repos) > 0 {
		payload, err := json.Marshal(map[string]any{"repositories": repos})
		if err != nil {
			return "", contracts.WrapError(contracts.ErrInternal, "marshal installation token request", err)
		}
		bodyReader = bytes.NewReader(payload)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bodyReader)
	if err != nil {
		return "", contracts.NewError(contracts.ErrAuthFailed, RedactSecrets(err.Error(), jwtToken))
	}
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if bodyReader != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", contracts.NewError(contracts.ErrAuthFailed, RedactSecrets(fmt.Sprintf("GitHub App token exchange failed: %v", err), jwtToken))
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", contracts.NewError(contracts.ErrAuthFailed, RedactSecrets(err.Error(), jwtToken))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", contracts.NewError(
			contracts.ErrAuthFailed,
			RedactSecrets(fmt.Sprintf("GitHub App token exchange returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(rawBody))), jwtToken),
		)
	}

	var parsed struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rawBody, &parsed); err != nil || strings.TrimSpace(parsed.Token) == "" {
		return "", contracts.NewError(contracts.ErrAuthFailed, "GitHub App token response missing installation token")
	}
	return parsed.Token, nil
}

func writeSecretFileAtomic(target string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	cleanup = false
	return os.Chmod(target, mode)
}

func extractCode(err error, fallback contracts.ErrorCode) contracts.ErrorCode {
	if ee, ok := contracts.AsEngineError(err); ok {
		return ee.Code
	}
	return fallback
}
