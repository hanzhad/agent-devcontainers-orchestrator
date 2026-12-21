package auth

import (
	"bytes"
	"cmp"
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

// TmpfsChecker verifies whether path resides on a tmpfs filesystem.
type TmpfsChecker func(path string) error

// Config configures the Auth Manager.
type Config struct {
	StateDir      string
	HTTPClient    *http.Client
	DockerExec    CommandRunner
	RuntimeDir    string
	RequireTmpfs  bool
	TmpfsChecker  TmpfsChecker
	GitHubAPIBase string

	GitHubAPIBaseURL string
	Now              func() time.Time
}

// Manager implements contracts.AuthProvider for Auth v3 profiles, RAM secrets, and SSH commit signing.
type Manager struct {
	runtimeDir    string
	requireTmpfs  bool
	tmpfsChecker  TmpfsChecker
	httpClient    *http.Client
	dockerExec    CommandRunner
	githubAPIBase string

	mu             sync.RWMutex
	ramTokens      map[string]string
	ramSigningKeys map[string]string

	now             func() time.Time
	slotMu, cacheMu sync.RWMutex
	slotBindings    map[string]*slotCredentialBinding
	slotLocked      map[string]contracts.ProjectProfile
	verifiedCache   map[string]ttlEntry[contracts.VerifiedIdentity]
	installCache    map[string]ttlEntry[int64]
}

var _ contracts.AuthProvider = (*Manager)(nil)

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
	apiBase := cmp.Or(strings.TrimRight(strings.TrimSpace(cfg.GitHubAPIBaseURL), "/"), strings.TrimRight(strings.TrimSpace(cfg.GitHubAPIBase), "/"), defaultGitHubAPIBase)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	runtimeDir := strings.TrimSpace(cfg.RuntimeDir)
	if runtimeDir == "" {
		if info, err := os.Stat(defaultRuntimeDir); err == nil && info.IsDir() {
			runtimeDir = defaultRuntimeDir
		}
	}
	checker := cfg.TmpfsChecker
	if checker == nil && cfg.RequireTmpfs {
		checker = defaultTmpfsChecker
	}
	if runtimeDir != "" && checker != nil {
		if err := checker(runtimeDir); err != nil {
			runtimeDir = ""
		}
	}

	return &Manager{
		runtimeDir:     runtimeDir,
		requireTmpfs:   cfg.RequireTmpfs,
		tmpfsChecker:   checker,
		httpClient:     client,
		dockerExec:     runner,
		githubAPIBase:  apiBase,
		ramTokens:      make(map[string]string),
		ramSigningKeys: make(map[string]string),
		now:            cfg.Now,
		slotBindings:   make(map[string]*slotCredentialBinding),
		slotLocked:     make(map[string]contracts.ProjectProfile),
		verifiedCache:  make(map[string]ttlEntry[contracts.VerifiedIdentity]),
		installCache:   make(map[string]ttlEntry[int64]),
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

	if m.canUseRuntimeDir() {
		secretDir := filepath.Join(m.runtimeDir, ramSubdirForKind(normKind))
		if err := os.MkdirAll(secretDir, 0o700); err == nil {
			secretFile := filepath.Join(secretDir, key)
			if info, statErr := os.Lstat(secretFile); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
				_ = writeSecretFileAtomic(secretFile, []byte(trimmedSecret), 0o600)
			}
		}
	}
	return nil
}

func (m *Manager) canUseRuntimeDir() bool {
	if m.runtimeDir == "" {
		return false
	}
	if m.tmpfsChecker != nil {
		if err := m.tmpfsChecker(m.runtimeDir); err != nil {
			return false
		}
	}
	return true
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

	if m.canUseRuntimeDir() {
		secretFile := filepath.Join(m.runtimeDir, ramSubdirForKind(normKind), key)
		if info, err := os.Lstat(secretFile); err == nil && info.Mode().IsRegular() {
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

func (m *Manager) streamSigningMaterial(ctx context.Context, containerID, remoteUser, userEmail string, privBytes []byte, pubStr string) (string, error) {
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
		"exp": now.Add(9 * time.Minute).Unix(),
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
