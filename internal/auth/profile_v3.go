package auth

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

const verifyCacheTTL, postRestartFileCredsHint = 15 * time.Minute, "daemon restarted; park and resume the slot to reload file credentials"

type (
	ttlEntry[T any] struct {
		val T
		exp time.Time
	}
	slotCredentialBinding struct {
		profile                 contracts.ProjectProfile
		primaryRepo             string
		forgeSecret, signingKey []byte
		mintedTokens            map[string]*ttlEntry[[]byte]
	}
	ghJSON struct {
		ID                                   int64
		Slug, Login, Name, Email, Key, Token string
		Verified                             bool
		ExpiresAt                            string `json:"expires_at"`
	}
)

func zeroBytes(buf []byte) { clear(buf[:cap(buf)]) }
func wipeSlotBinding(b *slotCredentialBinding) {
	if b != nil {
		zeroBytes(b.forgeSecret)
		zeroBytes(b.signingKey)
		for k, e := range b.mintedTokens {
			zeroBytes(e.val)
			delete(b.mintedTokens, k)
		}
	}
}
func (m *Manager) ValidateProfile(p *contracts.ProjectProfile) error {
	return contracts.ValidateProjectProfile(p)
}
func (m *Manager) LockRAM(_ context.Context, secretKey string) error {
	key := strings.TrimSpace(secretKey)
	if !isValidSecretKey(key) {
		return contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("invalid secret key %q for RAM lock", secretKey)).WithHint("Key must match ^[a-zA-Z0-9._-]+$ without path traversal.")
	}
	m.mu.Lock()
	delete(m.ramTokens, key)
	delete(m.ramSigningKeys, key)
	m.mu.Unlock()
	var removeErr error
	for _, sub := range map[bool][]string{true: {"ram-tokens", "ram-signing"}}[m.canUseRuntimeDir()] {
		p := filepath.Join(m.runtimeDir, sub, key)
		if info, err := os.Lstat(p); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			_ = os.WriteFile(p, make([]byte, info.Size()), 0o600)
		}
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) && removeErr == nil {
			removeErr = contracts.WrapError(contracts.ErrInternal, "remove RAM secret file during lock", err)
		}
	}
	m.slotMu.Lock()
	for id, b := range m.slotBindings {
		if b != nil && ((b.profile.SecretSource == contracts.SecretSourceRAM && b.profile.SecretKey == key) || (b.profile.SigningSource == contracts.SigningSourceRAM && b.profile.SigningKey == key)) {
			m.slotLocked[id] = b.profile
			wipeSlotBinding(b)
			delete(m.slotBindings, id)
		}
	}
	m.slotMu.Unlock()
	return removeErr
}

func (m *Manager) lockedSlotErr(id string, signFirst bool) error {
	lp, errFor := m.slotLocked[id], func(on bool, k contracts.SecretKind, key string) error {
		if on && !m.IsRAMUnlocked(k, key) {
			return contracts.NewRAMLockedError(key, k, "")
		}
		return nil
	}
	fErr, sErr := errFor(lp.SecretSource == contracts.SecretSourceRAM, contracts.SecretKindForge, lp.SecretKey), errFor(lp.SigningSource == contracts.SigningSourceRAM, contracts.SecretKindSigning, lp.SigningKey)
	return map[bool]error{true: cmp.Or(sErr, fErr), false: cmp.Or(fErr, sErr)}[signFirst]
}

func (m *Manager) resolveProfileSecrets(p *contracts.ProjectProfile, creds *contracts.EphemeralCredentials, needSigning, checkKeys bool) ([]byte, []byte, error) {
	creds = cmp.Or(creds, &contracts.EphemeralCredentials{})
	load := func(kind contracts.SecretKind, src, keyName, fileName, eph string) ([]byte, error) {
		if src == string(contracts.SecretSourceRAM) {
			if raw, ok := m.loadRAMSecret(kind, keyName); ok {
				return []byte(strings.TrimSpace(raw)), nil
			}
			return nil, contracts.NewRAMLockedError(keyName, kind, "")
		}
		if v := strings.TrimSpace(eph); v != "" {
			return []byte(v), nil
		}
		return nil, contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("missing ephemeral credential for %q", fileName))
	}
	forge, err := load(contracts.SecretKindForge, string(p.SecretSource), p.SecretKey, p.SecretFile, creds.ForgeSecret)
	var sign []byte
	if err == nil && needSigning && p.Auth == contracts.AuthModeToken {
		if sign, err = load(contracts.SecretKindSigning, string(p.SigningSource), p.SigningKey, p.SigningFile, creds.SigningPrivateKey); err == nil {
			sign = append(sign, '\n')
		}
	}
	if err == nil && checkKeys && p.Auth == contracts.AuthModeApp {
		_, err = parseRSAPrivateKey(forge)
	} else if err == nil && checkKeys && len(sign) > 0 {
		_, err = deriveSSHPublicKey(sign)
	}
	if err != nil {
		msg := RedactSecrets(err.Error(), string(forge), string(sign))
		zeroBytes(forge)
		zeroBytes(sign)
		if _, ok := contracts.AsEngineError(err); !ok {
			err = contracts.NewError(contracts.ErrInvalidArgument, "invalid credential private key: "+msg)
		}
		return nil, nil, err
	}
	return forge, sign, nil
}

func (m *Manager) bindSlot(slotID, primaryRepo string, p *contracts.ProjectProfile, creds *contracts.EphemeralCredentials, strict bool) error {
	id := strings.TrimSpace(slotID)
	if id == "" {
		return contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	if err := contracts.ValidateProjectProfile(p); err != nil {
		return err
	}
	o, r, _, rErr := parseGitHubOwnerRepo(primaryRepo)
	if rErr != nil && strict && strings.TrimSpace(primaryRepo) != "" {
		return rErr
	}
	normPrimary := map[bool]string{true: o + "/" + r}[rErr == nil]
	forge, sign, err := m.resolveProfileSecrets(p, creds, strict, strict || p.Auth == contracts.AuthModeApp)
	if err != nil {
		return err
	}
	b := &slotCredentialBinding{profile: *p, primaryRepo: normPrimary, forgeSecret: forge, signingKey: sign, mintedTokens: make(map[string]*ttlEntry[[]byte])}
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	if !strict && m.slotBindings[id] != nil {
		wipeSlotBinding(b)
		return nil
	}
	wipeSlotBinding(m.slotBindings[id])
	m.slotBindings[id] = b
	delete(m.slotLocked, id)
	return nil
}

func (m *Manager) BindSlotCredentials(_ context.Context, slotID, primaryRepo string, p *contracts.ProjectProfile, c *contracts.EphemeralCredentials) error {
	return m.bindSlot(slotID, primaryRepo, p, c, true)
}

func (m *Manager) ClearSlotCredentials(slotID string) {
	id := strings.TrimSpace(slotID)
	m.slotMu.Lock()
	wipeSlotBinding(m.slotBindings[id])
	delete(m.slotBindings, id)
	delete(m.slotLocked, id)
	m.slotMu.Unlock()
}

func (m *Manager) ClearAllSlotCredentials() {
	m.slotMu.Lock()
	for id, b := range m.slotBindings {
		wipeSlotBinding(b)
		delete(m.slotBindings, id)
	}
	clear(m.slotLocked)
	m.slotMu.Unlock()
}

func (m *Manager) MintSlotGitToken(ctx context.Context, slotID, targetRepo string, activeProfile *contracts.ProjectProfile) (tok string, exp time.Time, err error) {
	id := strings.TrimSpace(slotID)
	if id == "" {
		return "", time.Time{}, contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	}
	m.slotMu.RLock()
	if m.slotBindings[id] == nil {
		lErr := m.lockedSlotErr(id, false)
		m.slotMu.RUnlock()
		if activeProfile == nil || activeProfile.SecretSource != contracts.SecretSourceRAM {
			return "", time.Time{}, cmp.Or(lErr, error(contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("no active RAM credentials bound for slot %q", id)).WithHint(postRestartFileCredsHint)))
		}
		if err = m.bindSlot(id, targetRepo, activeProfile, nil, false); err != nil {
			return "", time.Time{}, err
		}
		m.slotMu.RLock()
	}
	b := m.slotBindings[id]
	if b == nil {
		err = cmp.Or(m.lockedSlotErr(id, false), error(contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("slot %q credentials were cleared during token mint", id))))
		m.slotMu.RUnlock()
		return "", time.Time{}, err
	}
	if b.profile.Auth == contracts.AuthModeToken {
		tok = string(b.forgeSecret)
		m.slotMu.RUnlock()
		return tok, time.Time{}, nil
	}
	effRepo := cmp.Or(strings.TrimSpace(targetRepo), b.primaryRepo)
	_, _, lower, err := parseGitHubOwnerRepo(effRepo)
	if e := b.mintedTokens[lower]; err == nil && e != nil && len(e.val) > 0 && m.now().UTC().Add(5*time.Minute).Before(e.exp) {
		tok, exp = string(e.val), e.exp
		m.slotMu.RUnlock()
		return tok, exp, nil
	}
	appID, forgeCopy := b.profile.AppID, append([]byte(nil), b.forgeSecret...)
	m.slotMu.RUnlock()
	defer zeroBytes(forgeCopy)
	if err != nil {
		return "", time.Time{}, err
	}
	tokBytes, exp, err := m.exchangeAppRepoToken(ctx, appID, "", "", forgeCopy, effRepo, true, true, map[int64]bool{})
	if err != nil {
		return "", time.Time{}, err
	}
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	if m.slotBindings[id] != b {
		zeroBytes(tokBytes)
		return "", time.Time{}, contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("slot %q credentials were cleared during token mint", id))
	}
	if prev := b.mintedTokens[lower]; prev != nil {
		zeroBytes(prev.val)
	}
	b.mintedTokens[lower] = &ttlEntry[[]byte]{val: tokBytes, exp: exp}
	return string(tokBytes), exp, nil
}

func (m *Manager) MintTokenForProfile(ctx context.Context, p *contracts.ProjectProfile, creds *contracts.EphemeralCredentials, targetRepo string) (string, time.Time, error) {
	if err := contracts.ValidateProjectProfile(p); err != nil {
		return "", time.Time{}, err
	}
	forge, _, err := m.resolveProfileSecrets(p, creds, false, p.Auth == contracts.AuthModeApp)
	defer zeroBytes(forge)
	if err != nil || p.Auth == contracts.AuthModeToken {
		return string(forge), time.Time{}, err
	}
	tokBytes, exp, err := m.exchangeAppRepoToken(ctx, p.AppID, "", "", forge, targetRepo, true, true, map[int64]bool{})
	defer zeroBytes(tokBytes)
	return string(tokBytes), exp, err
}

func (m *Manager) ProvisionSlotSigningKey(ctx context.Context, slotID, containerID, remoteUser string) (string, error) {
	id := strings.TrimSpace(slotID)
	m.slotMu.Lock()
	b, privBytes, userEmail, err := m.slotBindings[id], []byte(nil), "", error(nil)
	switch {
	case id == "":
		err = contracts.NewError(contracts.ErrInvalidArgument, "slotID is required")
	case b == nil:
		err = cmp.Or(m.lockedSlotErr(id, true), error(contracts.NewError(contracts.ErrIdentityMissing, fmt.Sprintf("no active RAM credentials bound for slot %q", id)).WithHint("Bind slot credentials before provisioning a container signing key.")))
	case b.profile.Auth != contracts.AuthModeToken:
		err = contracts.NewError(contracts.ErrInvalidArgument, fmt.Sprintf("SSH signing key provisioning is not allowed when auth is %q", b.profile.Auth))
	case len(b.signingKey) == 0 && b.profile.SigningSource != contracts.SigningSourceRAM:
		err = contracts.NewError(contracts.ErrIdentityMissing, "missing bound SSH signing key").WithHint(postRestartFileCredsHint)
	case len(b.signingKey) == 0:
		if raw, ok := m.loadRAMSecret(contracts.SecretKindSigning, b.profile.SigningKey); ok {
			b.signingKey = append([]byte(strings.TrimSpace(raw)), '\n')
		} else {
			err = contracts.NewRAMLockedError(b.profile.SigningKey, contracts.SecretKindSigning, "")
		}
	}
	if err == nil {
		privBytes, userEmail = append([]byte(nil), b.signingKey...), b.profile.GitUserEmail
	}
	m.slotMu.Unlock()
	if err != nil {
		return "", err
	}
	defer zeroBytes(privBytes)
	pubStr, err := deriveSSHPublicKey(privBytes)
	if err != nil {
		return "", contracts.NewError(contracts.ErrInvalidArgument, "invalid SSH signing private key: "+RedactSecrets(err.Error(), string(privBytes)))
	}
	return m.streamSigningMaterial(ctx, containerID, remoteUser, userEmail, privBytes, pubStr)
}
