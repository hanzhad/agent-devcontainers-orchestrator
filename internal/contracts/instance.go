package contracts

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

const (
	// InstanceLabelKey scopes Docker containers, networks, and volumes to a single orchestrator instance.
	InstanceLabelKey = "ado.instance"

	instanceIDEnvVar = "ADO_INSTANCE_ID"
	instanceIDFile   = ".instance_id"
)

// ResolveInstanceID returns the orchestrator instance identifier used for Docker resource isolation.
// Priority: explicit argument > ADO_INSTANCE_ID env var > persisted STATE_DIR/.instance_id.
// When stateDir is empty and neither explicit nor env is set, it returns an empty string.
func ResolveInstanceID(explicit string, stateDir string) string {
	if id := sanitizeInstanceID(explicit); id != "" {
		return id
	}
	if id := sanitizeInstanceID(os.Getenv(instanceIDEnvVar)); id != "" {
		return id
	}
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		return ""
	}
	idPath := filepath.Join(dir, instanceIDFile)
	if raw, err := os.ReadFile(idPath); err == nil {
		if id := sanitizeInstanceID(string(raw)); id != "" {
			return id
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ""
	}
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return ""
	}
	generated := "ado-" + hex.EncodeToString(buf[:])
	// Use O_CREATE|O_EXCL so concurrent callers in the same stateDir converge on the same ID.
	f, err := os.OpenFile(idPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, _ = f.WriteString(generated + "\n")
		_ = f.Close()
		return generated
	}
	if raw, rErr := os.ReadFile(idPath); rErr == nil {
		if id := sanitizeInstanceID(string(raw)); id != "" {
			return id
		}
	}
	return generated
}

func sanitizeInstanceID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
