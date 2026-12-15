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

	mu             sync.RWMutex
	ramTokens      map[string]string
	ramSigningKeys map[string]string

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
		stateDir:       cfg.StateDir,
		runtimeDir:     runtimeDir,
		httpClient:     client,
		dockerExec:     runner,
		githubAPIBase:  apiBase,
		ramTokens:      make(map[string]string),
		ramSigningKeys: make(map[string]string),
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

func isValidSecretKey(key string) bool {
	return key != "" && key != "." && key != ".." && validKeySegmentRe.MatchString(key)
}

func normalizeSecretKind(kind contracts.SecretKind) (contracts.SecretKind, error) {
	k := strings.ToLower(strings.TrimSpace(string(kind)))
	if k == "" || k == string(contracts.SecretKindForge) {
		return contracts.SecretKindForge, nil
	}
	if k == string(contracts.SecretKindSigning) {
		return contracts.SecretKindSigning, nil
	}
	return "", contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid secret kind %q (must be forge or signing)", kind))
}

func ramSubdirForKind(kind contracts.SecretKind) string {
	if kind == contracts.SecretKindSigning {
		return "ram-signing"
	}
	return "ram-tokens"
}

func ensureTrailingNewline(data []byte) []byte {
	if len(data) == 0 || data[len(data)-1] == '\n' {
		return data
	}
	out := make([]byte, len(data)+1)
	copy(out, data)
	out[len(data)] = '\n'
	return out
}

// ResolveAuthConfig reads agent.env, enforces mode 0600, validates GIT_USER_NAME, GIT_USER_EMAIL,
// 2-axis forge auth (FORGE_AUTH, FORGE_SECRET_SOURCE, FORGE_SECRET_KEY), and SSH commit signing settings.
func (m *Manager) ResolveAuthConfig(_ context.Context, projectRoot string, projectKey string) (*contracts.ProjectAuthConfig, error) {
	envMap, envPath, err := readValidatedAgentEnv(projectRoot)
	if err != nil {
		return nil, err
	}
	return parseAuthConfig(envMap, envPath, projectKey)
}

func parseAuthConfig(envMap map[string]string, envPath string, projectKey string) (*contracts.ProjectAuthConfig, error) {
	name := strings.TrimSpace(envMap["GIT_USER_NAME"])
	email := strings.TrimSpace(envMap["GIT_USER_EMAIL"])
	if name == "" || email == "" {
		return nil, contracts.NewError(
			contracts.ErrIdentityMissing,
			"GIT_USER_NAME and GIT_USER_EMAIL must both be non-empty in agent.env",
		).WithLocation(envPath, 0, "GIT_USER_NAME/GIT_USER_EMAIL").
			WithHint("Set GIT_USER_NAME and GIT_USER_EMAIL in .devcontainer/agent-devcontainer/agent.env (chmod 0600).")
	}

	rawMode := strings.ToLower(strings.TrimSpace(envMap["FORGE_AUTH"]))
	var mode contracts.AuthMode
	switch rawMode {
	case "ram":
		return nil, contracts.NewError(
			contracts.ErrAuthFailed,
			`legacy FORGE_AUTH=ram is no longer supported`,
		).WithLocation(envPath, 0, "FORGE_AUTH").
			WithHint("Use FORGE_AUTH=token with FORGE_SECRET_SOURCE=ram (default).")
	case string(contracts.AuthModeToken):
		mode = contracts.AuthModeToken
	case string(contracts.AuthModeApp):
		mode = contracts.AuthModeApp
	default:
		return nil, contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("invalid or missing FORGE_AUTH=%q in agent.env", rawMode),
		).WithLocation(envPath, 0, "FORGE_AUTH").
			WithHint("Set FORGE_AUTH to token or app in agent.env.")
	}

	rawSecretSource := strings.ToLower(strings.TrimSpace(envMap["FORGE_SECRET_SOURCE"]))
	var secretSource contracts.SecretSource
	switch rawSecretSource {
	case "", string(contracts.SecretSourceRAM):
		secretSource = contracts.SecretSourceRAM
	case string(contracts.SecretSourceFile):
		secretSource = contracts.SecretSourceFile
	default:
		return nil, contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("invalid FORGE_SECRET_SOURCE=%q in agent.env", rawSecretSource),
		).WithLocation(envPath, 0, "FORGE_SECRET_SOURCE").
			WithHint("Set FORGE_SECRET_SOURCE to ram or file in agent.env.")
	}

	rawSecretKey := strings.TrimSpace(envMap["FORGE_SECRET_KEY"])
	if rawSecretKey != "" && !isValidSecretKey(rawSecretKey) {
		return nil, contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("invalid FORGE_SECRET_KEY=%q in agent.env", rawSecretKey),
		).WithLocation(envPath, 0, "FORGE_SECRET_KEY").
			WithHint("FORGE_SECRET_KEY must match ^[a-zA-Z0-9._-]+$ without path traversal.")
	}

	resolvedSecretKey := ""
	if secretSource == contracts.SecretSourceRAM {
		if rawSecretKey != "" {
			resolvedSecretKey = rawSecretKey
		} else if trimmedPK := strings.TrimSpace(projectKey); trimmedPK != "" {
			resolvedSecretKey = trimmedPK
		}
	}

	rawSigningKey := strings.TrimSpace(envMap["GIT_SIGNING_KEY"])
	if rawSigningKey != "" && !isValidSecretKey(rawSigningKey) {
		return nil, contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("invalid GIT_SIGNING_KEY=%q in agent.env", rawSigningKey),
		).WithLocation(envPath, 0, "GIT_SIGNING_KEY").
			WithHint("GIT_SIGNING_KEY must match ^[a-zA-Z0-9._-]+$ without path traversal.")
	}
	rawSigningKeyFile := strings.TrimSpace(envMap["GIT_SIGNING_KEY_FILE"])
	rawSigningSource := strings.ToLower(strings.TrimSpace(envMap["GIT_SIGNING_SOURCE"]))
	var signingSource contracts.SigningSource
	switch rawSigningSource {
	case "":
		switch {
		case rawSigningKey != "":
			signingSource = contracts.SigningSourceRAM
		case rawSigningKeyFile != "":
			signingSource = contracts.SigningSourceFile
		default:
			signingSource = contracts.SigningSourceAuto
		}
	case string(contracts.SigningSourceRAM):
		signingSource = contracts.SigningSourceRAM
	case string(contracts.SigningSourceFile):
		signingSource = contracts.SigningSourceFile
	case string(contracts.SigningSourceAuto):
		signingSource = contracts.SigningSourceAuto
	default:
		return nil, contracts.NewError(
			contracts.ErrAuthFailed,
			fmt.Sprintf("invalid GIT_SIGNING_SOURCE=%q in agent.env", rawSigningSource),
		).WithLocation(envPath, 0, "GIT_SIGNING_SOURCE").
			WithHint("Set GIT_SIGNING_SOURCE to ram, file, or auto in agent.env.")
	}

	resolvedSigningKey := ""
	if signingSource == contracts.SigningSourceRAM {
		if rawSigningKey != "" {
			resolvedSigningKey = rawSigningKey
		} else if trimmedPK := strings.TrimSpace(projectKey); trimmedPK != "" {
			resolvedSigningKey = trimmedPK
		}
	}

	return &contracts.ProjectAuthConfig{
		GitUserName:   name,
		GitUserEmail:  email,
		AuthMode:      mode,
		SecretSource:  secretSource,
		SecretKey:     resolvedSecretKey,
		SigningSource: signingSource,
		SigningKey:    resolvedSigningKey,
	}, nil
}

// ValidateIdentity reads agent.env, enforces mode 0600, verifies GIT_USER_NAME and GIT_USER_EMAIL,
// and validates FORGE_AUTH=token|app and optional secret/signing settings.
func (m *Manager) ValidateIdentity(ctx context.Context, projectRoot string) (string, string, contracts.AuthMode, error) {
	cfg, err := m.ResolveAuthConfig(ctx, projectRoot, "")
	if err != nil {
		return "", "", "", err
	}
	return cfg.GitUserName, cfg.GitUserEmail, cfg.AuthMode, nil
}

// UnlockRAM stores a RAM secret (forge token/PEM or SSH signing key) in memory and optional tmpfs (0600).
func (m *Manager) UnlockRAM(_ context.Context, kind contracts.SecretKind, secretKey string, secret string) error {
	normKind, err := normalizeSecretKind(kind)
	if err != nil {
		return err
	}
	key := strings.TrimSpace(secretKey)
	if !isValidSecretKey(key) {
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid secret key %q for RAM unlock", secretKey)).
			WithHint("Key must match ^[a-zA-Z0-9._-]+$ without path traversal.")
	}
	trimmedSecret := strings.TrimSpace(secret)
	if trimmedSecret == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "RAM unlock secret must be non-empty")
	}

	m.mu.Lock()
	if normKind == contracts.SecretKindSigning {
		m.ramSigningKeys[key] = trimmedSecret
	} else {
		m.ramTokens[key] = trimmedSecret
	}
	m.mu.Unlock()

	if m.runtimeDir != "" {
		secretDir := filepath.Join(m.runtimeDir, ramSubdirForKind(normKind))
		if err := os.MkdirAll(secretDir, 0o700); err == nil {
			secretFile := filepath.Join(secretDir, key)
			_ = writeSecretFileAtomic(secretFile, []byte(trimmedSecret), 0o600)
		}
	}
	return nil
}

func (m *Manager) loadRAMSecret(kind contracts.SecretKind, secretKey string) (string, bool) {
	normKind, err := normalizeSecretKind(kind)
	if err != nil {
		return "", false
	}
	key := strings.TrimSpace(secretKey)
	if !isValidSecretKey(key) {
		return "", false
	}

	m.mu.RLock()
	var val string
	if normKind == contracts.SecretKindSigning {
		val = m.ramSigningKeys[key]
	} else {
		val = m.ramTokens[key]
	}
	m.mu.RUnlock()
	if val != "" {
		return val, true
	}

	if m.runtimeDir != "" {
		secretFile := filepath.Join(m.runtimeDir, ramSubdirForKind(normKind), key)
		if info, err := os.Stat(secretFile); err == nil && info.Mode().IsRegular() {
			if runtime.GOOS == "windows" || info.Mode().Perm() == 0o600 {
				if raw, err := os.ReadFile(secretFile); err == nil {
					if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
						m.mu.Lock()
						if normKind == contracts.SecretKindSigning {
							m.ramSigningKeys[key] = trimmed
						} else {
							m.ramTokens[key] = trimmed
						}
						m.mu.Unlock()
						return trimmed, true
					}
				}
			}
		}
	}
	return "", false
}

// IsRAMUnlocked reports whether a named RAM secret (forge or signing) is available.
func (m *Manager) IsRAMUnlocked(kind contracts.SecretKind, secretKey string) bool {
	_, ok := m.loadRAMSecret(kind, secretKey)
	return ok
}

// MintGitToken returns a short-lived or project-scoped Git/Forge token strictly for engine operations.
func (m *Manager) MintGitToken(ctx context.Context, projectRoot string, projectKey string) (string, error) {
	envMap, envPath, err := readValidatedAgentEnv(projectRoot)
	if err != nil {
		return "", err
	}
	cfg, err := parseAuthConfig(envMap, envPath, projectKey)
	if err != nil {
		return "", err
	}

	switch cfg.AuthMode {
	case contracts.AuthModeToken:
		if cfg.SecretSource == contracts.SecretSourceRAM {
			secretKey := cfg.SecretKey
			if !isValidSecretKey(secretKey) {
				return "", contracts.NewError(contracts.ErrInvalidArgument, "missing secret key for RAM forge token")
			}
			tok, ok := m.loadRAMSecret(contracts.SecretKindForge, secretKey)
			if !ok {
				return "", contracts.NewError(
					contracts.ErrAuthLocked,
					fmt.Sprintf("RAM forge secret %q is locked", secretKey),
				).WithHint("Run `devcontainer-orchestrator auth-unlock --key " + secretKey + "` (or `pin-vault unlock`).")
			}
			return tok, nil
		}

		tok := strings.TrimSpace(envMap["GH_TOKEN"])
		if tok == "" {
			return "", contracts.NewError(
				contracts.ErrAuthFailed,
				"GH_TOKEN is missing or empty in agent.env",
			).WithLocation(envPath, 0, "GH_TOKEN").
				WithHint("Set GH_TOKEN in agent.env or switch to FORGE_SECRET_SOURCE=ram.")
		}
		return tok, nil

	case contracts.AuthModeApp:
		jwtToken, instID, repos, err := m.buildAppJWT(projectRoot, envMap, envPath, cfg)
		if err != nil {
			return "", err
		}
		tok, err := m.exchangeInstallationToken(ctx, jwtToken, instID, repos)
		if err != nil {
			return "", err
		}
		return tok, nil

	default:
		return "", contracts.NewError(contracts.ErrAuthFailed, fmt.Sprintf("unsupported auth mode %q", cfg.AuthMode))
	}
}

// ProvisionSigningKey resolves the project's SSH commit signing key (ram, file, or auto),
// derives its public key, streams private/public keys and allowed_signers into the container via
// docker exec -i, and configures gpg.ssh.allowedSignersFile.
func (m *Manager) ProvisionSigningKey(ctx context.Context, projectRoot string, projectKey string, containerID string, remoteUser string) (string, error) {
	signingSource := contracts.SigningSourceAuto
	signingKey := strings.TrimSpace(projectKey)
	signingKeyFile := ""
	userEmail := ""
	envPath := ""

	if strings.TrimSpace(projectRoot) != "" {
		envMap, p, err := readValidatedAgentEnv(projectRoot)
		if err != nil {
			return "", err
		}
		envPath = p
		cfg, err := parseAuthConfig(envMap, envPath, projectKey)
		if err != nil {
			return "", err
		}
		signingSource = cfg.SigningSource
		signingKey = cfg.SigningKey
		signingKeyFile = strings.TrimSpace(envMap["GIT_SIGNING_KEY_FILE"])
		userEmail = cfg.GitUserEmail
	}

	var privBytes []byte
	var pubStr string

	switch signingSource {
	case contracts.SigningSourceRAM:
		if !isValidSecretKey(signingKey) {
			return "", contracts.NewError(contracts.ErrInvalidArgument, "invalid signing key name for RAM signing")
		}
		raw, ok := m.loadRAMSecret(contracts.SecretKindSigning, signingKey)
		if !ok {
			return "", contracts.NewError(
				contracts.ErrAuthLocked,
				fmt.Sprintf("RAM signing key %q is locked", signingKey),
			).WithHint("Run `devcontainer-orchestrator auth-unlock --key " + signingKey + " --kind signing` (or `pin-vault unlock`).")
		}
		privBytes = ensureTrailingNewline([]byte(raw))
		var err error
		pubStr, err = deriveSSHPublicKey(privBytes)
		if err != nil {
			return "", contracts.WrapError(contracts.ErrAuthFailed, "derive public key from RAM signing key", err)
		}

	case contracts.SigningSourceFile:
		if signingKeyFile == "" {
			return "", contracts.NewError(
				contracts.ErrAuthFailed,
				"GIT_SIGNING_KEY_FILE is required for GIT_SIGNING_SOURCE=file",
			).WithLocation(envPath, 0, "GIT_SIGNING_KEY_FILE").
				WithHint("Set GIT_SIGNING_KEY_FILE in agent.env (chmod 0600).")
		}
		resolvedKey := resolveProjectSecretPath(projectRoot, signingKeyFile)
		info, err := os.Stat(resolvedKey)
		if err != nil {
			return "", contracts.WrapError(contracts.ErrAuthFailed, "stat GIT_SIGNING_KEY_FILE", err).
				WithLocation(resolvedKey, 0, "GIT_SIGNING_KEY_FILE")
		}
		if !info.Mode().IsRegular() {
			return "", contracts.NewError(contracts.ErrAuthFailed, "GIT_SIGNING_KEY_FILE must be a regular file").
				WithLocation(resolvedKey, 0, "GIT_SIGNING_KEY_FILE")
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			return "", contracts.NewError(
				contracts.ErrAuthFailed,
				fmt.Sprintf("GIT_SIGNING_KEY_FILE %s has mode %#o; mode 0600 is required", resolvedKey, info.Mode().Perm()),
			).WithLocation(resolvedKey, 0, "permissions").
				WithHint("Run `chmod 0600 " + resolvedKey + "`.")
		}
		raw, err := os.ReadFile(resolvedKey)
		if err != nil {
			return "", contracts.WrapError(contracts.ErrAuthFailed, "read GIT_SIGNING_KEY_FILE", err).
				WithLocation(resolvedKey, 0, "GIT_SIGNING_KEY_FILE")
		}
		if len(bytes.TrimSpace(raw)) == 0 {
			return "", contracts.NewError(contracts.ErrAuthFailed, "GIT_SIGNING_KEY_FILE is empty").
				WithLocation(resolvedKey, 0, "GIT_SIGNING_KEY_FILE")
		}
		privBytes = ensureTrailingNewline(raw)
		pubStr, err = deriveSSHPublicKey(privBytes)
		if err != nil {
			return "", contracts.WrapError(contracts.ErrAuthFailed, "derive public key from GIT_SIGNING_KEY_FILE", err).
				WithLocation(resolvedKey, 0, "GIT_SIGNING_KEY_FILE")
		}

	case contracts.SigningSourceAuto:
		key := strings.TrimSpace(projectKey)
		if !isValidSecretKey(key) {
			return "", contracts.NewError(contracts.ErrInvalidArgument, "invalid project_key for signing key")
		}
		if strings.TrimSpace(m.stateDir) == "" {
			return "", contracts.NewError(contracts.ErrInvalidArgument, "StateDir is required to store signing keys")
		}

		m.signingMu.Lock()
		signingDir := filepath.Join(m.stateDir, "signing", key)
		if err := os.MkdirAll(signingDir, 0o700); err != nil {
			m.signingMu.Unlock()
			return "", contracts.WrapError(contracts.ErrInternal, "create signing directory", err)
		}
		privPath := filepath.Join(signingDir, "container_signing")
		pubPath := privPath + ".pub"

		privInfo, privErr := os.Stat(privPath)
		pubRaw, pubErr := os.ReadFile(pubPath)
		if privErr == nil && pubErr == nil && len(bytes.TrimSpace(pubRaw)) > 0 {
			if runtime.GOOS != "windows" && privInfo.Mode().Perm() != 0o600 {
				m.signingMu.Unlock()
				return "", contracts.NewError(
					contracts.ErrAuthFailed,
					fmt.Sprintf("signing private key %s has unsafe mode %#o (must be 0600)", privPath, privInfo.Mode().Perm()),
				).WithLocation(privPath, 0, "permissions").WithHint("Run `chmod 0600 " + privPath + "`.")
			}
			var err error
			privBytes, err = os.ReadFile(privPath)
			if err != nil {
				m.signingMu.Unlock()
				return "", contracts.WrapError(contracts.ErrInternal, "read signing private key", err)
			}
			pubStr = string(pubRaw)
		} else {
			var err error
			privBytes, pubStr, err = generateEd25519Keypair("agent-devcontainer-" + key)
			if err != nil {
				m.signingMu.Unlock()
				return "", contracts.WrapError(contracts.ErrInternal, "generate ed25519 signing key", err)
			}
			if err := writeSecretFileAtomic(privPath, privBytes, 0o600); err != nil {
				m.signingMu.Unlock()
				return "", contracts.WrapError(contracts.ErrInternal, "persist signing private key", err)
			}
			if err := writeSecretFileAtomic(pubPath, []byte(pubStr), 0o644); err != nil {
				m.signingMu.Unlock()
				return "", contracts.WrapError(contracts.ErrInternal, "persist signing public key", err)
			}
		}
		m.signingMu.Unlock()

	default:
		return "", contracts.NewError(contracts.ErrAuthFailed, fmt.Sprintf("unsupported signing source %q", signingSource))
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
		if _, stderr, err := m.dockerExec(ctx, ensureTrailingNewline([]byte(strings.TrimSpace(pubStr))), "docker", "exec", "-i", containerID, "sh", "-c", pubCmd); err != nil {
			return "", contracts.WrapError(
				contracts.ErrInternal,
				fmt.Sprintf("stream signing public key into container (%s)", strings.TrimSpace(stderr)),
				err,
			)
		}

		allowedPrincipal := strings.TrimSpace(userEmail)
		if allowedPrincipal == "" {
			allowedPrincipal = "*"
		}
		allowedSignersLine := fmt.Sprintf("%s %s\n", allowedPrincipal, strings.TrimSpace(pubStr))
		allowedCmd := fmt.Sprintf(
			"cat > %s/allowed_signers && chmod 644 %s/allowed_signers%s && { ! command -v git >/dev/null 2>&1 || git config --system gpg.ssh.allowedSignersFile %s/allowed_signers || git config --global gpg.ssh.allowedSignersFile %s/allowed_signers; }",
			sshDir, sshDir, chownSuffix, sshDir, sshDir,
		)
		if _, stderr, err := m.dockerExec(ctx, []byte(allowedSignersLine), "docker", "exec", "-i", containerID, "sh", "-c", allowedCmd); err != nil {
			return "", contracts.WrapError(
				contracts.ErrInternal,
				fmt.Sprintf("configure allowed_signers in container (%s)", strings.TrimSpace(stderr)),
				err,
			)
		}
	}

	return strings.TrimSpace(pubStr), nil
}

// DoctorLive validates the project's live GitHub credential against /user or /app
// and redacts all token material from error messages.
func (m *Manager) DoctorLive(ctx context.Context, projectRoot string, projectKey string) (*contracts.DoctorCheck, error) {
	cfg, err := m.ResolveAuthConfig(ctx, projectRoot, projectKey)
	if err != nil {
		hint := "Fix .devcontainer/agent-devcontainer/agent.env identity and permissions (0600)."
		if ee, ok := contracts.AsEngineError(err); ok && ee.Hint != "" {
			hint = ee.Hint
		}
		return &contracts.DoctorCheck{
			Name:    "auth_live",
			Status:  "fail",
			Message: RedactSecrets(err.Error()),
			Hint:    hint,
		}, err
	}

	tok, err := m.MintGitToken(ctx, projectRoot, projectKey)
	if err != nil {
		hint := "Ensure credentials are unlocked or configured correctly."
		if ee, ok := contracts.AsEngineError(err); ok && ee.Hint != "" {
			hint = ee.Hint
		}
		return &contracts.DoctorCheck{
			Name:    "auth_live",
			Status:  "fail",
			Message: RedactSecrets(err.Error()),
			Hint:    hint,
		}, contracts.WrapError(extractCode(err, contracts.ErrAuthFailed), RedactSecrets(err.Error()), nil).WithHint(hint)
	}

	var checkURL string
	var authHeader string
	var secretsToRedact []string
	secretsToRedact = append(secretsToRedact, tok)

	if cfg.AuthMode == contracts.AuthModeApp {
		envMap, envPath, envErr := readValidatedAgentEnv(projectRoot)
		if envErr != nil {
			return &contracts.DoctorCheck{
				Name:    "auth_live",
				Status:  "fail",
				Message: RedactSecrets(envErr.Error()),
			}, envErr
		}
		jwtToken, _, _, jwtErr := m.buildAppJWT(projectRoot, envMap, envPath, cfg)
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
		Message: fmt.Sprintf("GitHub %s (%s) credential check succeeded (%s)", cfg.AuthMode, cfg.SecretSource, checkURL),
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

func (m *Manager) buildAppJWT(projectRoot string, envMap map[string]string, envPath string, cfg *contracts.ProjectAuthConfig) (jwtToken string, installationID string, repos []string, err error) {
	appID := strings.TrimSpace(envMap["FORGE_APP_ID"])
	installationID = strings.TrimSpace(envMap["FORGE_APP_INSTALLATION_ID"])
	rawRepos := strings.TrimSpace(envMap["FORGE_APP_REPOS"])

	if appID == "" {
		return "", "", nil, contracts.NewError(contracts.ErrAuthFailed, "FORGE_APP_ID is required for FORGE_AUTH=app").WithLocation(envPath, 0, "FORGE_APP_ID")
	}
	if installationID == "" {
		return "", "", nil, contracts.NewError(contracts.ErrAuthFailed, "FORGE_APP_INSTALLATION_ID is required for FORGE_AUTH=app").WithLocation(envPath, 0, "FORGE_APP_INSTALLATION_ID")
	}

	var pemRaw []byte
	keyLocation := envPath
	keyField := "FORGE_SECRET_KEY"

	if cfg.SecretSource == contracts.SecretSourceRAM {
		secretKey := cfg.SecretKey
		if !isValidSecretKey(secretKey) {
			return "", "", nil, contracts.NewError(contracts.ErrInvalidArgument, "missing secret key for RAM GitHub App private key")
		}
		raw, ok := m.loadRAMSecret(contracts.SecretKindForge, secretKey)
		if !ok {
			return "", "", nil, contracts.NewError(
				contracts.ErrAuthLocked,
				fmt.Sprintf("RAM GitHub App key %q is locked", secretKey),
			).WithHint("Run `devcontainer-orchestrator auth-unlock --key " + secretKey + "` (or `pin-vault unlock`).")
		}
		pemRaw = []byte(raw)
	} else {
		keyFile := strings.TrimSpace(envMap["FORGE_APP_KEY_FILE"])
		keyField = "FORGE_APP_KEY_FILE"
		if keyFile == "" {
			return "", "", nil, contracts.NewError(contracts.ErrAuthFailed, "FORGE_APP_KEY_FILE is required for FORGE_AUTH=app with FORGE_SECRET_SOURCE=file").
				WithLocation(envPath, 0, "FORGE_APP_KEY_FILE").
				WithHint("Set FORGE_APP_KEY_FILE in agent.env (chmod 0600) or switch to FORGE_SECRET_SOURCE=ram.")
		}

		resolvedKey := resolveProjectSecretPath(projectRoot, keyFile)
		keyLocation = resolvedKey
		lowerExt := strings.ToLower(filepath.Ext(resolvedKey))
		if lowerExt != ".pem" && lowerExt != ".key" {
			return "", "", nil, contracts.NewError(
				contracts.ErrAuthFailed,
				fmt.Sprintf("FORGE_APP_KEY_FILE %q must have .pem or .key extension", keyFile),
			).WithLocation(resolvedKey, 0, "FORGE_APP_KEY_FILE")
		}

		info, statErr := os.Stat(resolvedKey)
		if statErr != nil {
			return "", "", nil, contracts.WrapError(contracts.ErrAuthFailed, "stat FORGE_APP_KEY_FILE", statErr).WithLocation(resolvedKey, 0, "FORGE_APP_KEY_FILE")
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

		var readErr error
		pemRaw, readErr = os.ReadFile(resolvedKey)
		if readErr != nil {
			return "", "", nil, contracts.WrapError(contracts.ErrAuthFailed, "read FORGE_APP_KEY_FILE", readErr).WithLocation(resolvedKey, 0, "FORGE_APP_KEY_FILE")
		}
	}

	rsaKey, err := parseRSAPrivateKey(pemRaw)
	if err != nil {
		return "", "", nil, contracts.WrapError(contracts.ErrAuthFailed, "parse GitHub App RSA private key", err).WithLocation(keyLocation, 0, keyField)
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

func resolveProjectSecretPath(projectRoot, keyFile string) string {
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
