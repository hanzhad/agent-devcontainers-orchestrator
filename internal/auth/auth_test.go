package auth_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/auth"
	"github.com/hanzhad/agent-devcontainers-orchestrator/internal/contracts"
)

func TestUnlockRAMValidationAndRedactSecrets(t *testing.T) {
	ctx := context.Background()
	mgr := auth.New(auth.Config{StateDir: t.TempDir()})

	for _, badKey := range []string{"", ".", "..", "../escape", "a/b", "a b"} {
		if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, badKey, "secret"); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
			t.Fatalf("UnlockRAM(%q) = %v, want ERR_INVALID_ARGUMENT", badKey, err)
		}
	}
	if err := mgr.UnlockRAM(ctx, contracts.SecretKind("bogus"), "valid-key", "secret"); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("UnlockRAM invalid kind = %v, want ERR_INVALID_ARGUMENT", err)
	}
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "valid-key", "   \n"); !contracts.IsCode(err, contracts.ErrInvalidArgument) {
		t.Fatalf("UnlockRAM empty secret = %v, want ERR_INVALID_ARGUMENT", err)
	}
	if err := mgr.UnlockRAM(ctx, contracts.SecretKindForge, "valid-key", "custom_secret_val"); err != nil {
		t.Fatalf("UnlockRAM valid forge key failed: %v", err)
	}
	if !mgr.IsRAMUnlocked(contracts.SecretKindForge, "valid-key") || mgr.IsRAMUnlocked(contracts.SecretKindSigning, "valid-key") {
		t.Fatal("unexpected RAM unlock state across forge vs signing namespaces")
	}
	if err := mgr.LockRAM(ctx, "valid-key"); err != nil || mgr.IsRAMUnlocked(contracts.SecretKindForge, "valid-key") {
		t.Fatalf("expected LockRAM to wipe valid-key, err=%v", err)
	}

	pat := "gh" + "p_" + strings.Repeat("Z", 38)
	redacted := auth.RedactSecrets("failed with "+pat+" and custom_secret_val", "custom_secret_val")
	if strings.Contains(redacted, pat) || strings.Contains(redacted, "custom_secret_val") {
		t.Fatalf("RedactSecrets leaked secret material: %q", redacted)
	}
}

func TestRequireTmpfsRejectsDiskAndAcceptsTmpfs(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()

	// 1. Non-tmpfs runtimeDir is rejected: secret stays in process RAM only, zero files written to disk.
	diskDir := t.TempDir()
	mgrDisk := auth.New(auth.Config{
		StateDir:     stateDir,
		RuntimeDir:   diskDir,
		RequireTmpfs: true,
		TmpfsChecker: func(string) error { return os.ErrInvalid },
	})
	if err := mgrDisk.UnlockRAM(ctx, contracts.SecretKindForge, "disk-key", "ghp_InMemoryOnly123"); err != nil {
		t.Fatalf("UnlockRAM failed: %v", err)
	}
	if !mgrDisk.IsRAMUnlocked(contracts.SecretKindForge, "disk-key") {
		t.Fatal("expected secret available in process memory")
	}
	if _, err := os.Stat(filepath.Join(diskDir, "ram-tokens", "disk-key")); !os.IsNotExist(err) {
		t.Fatalf("expected no secret file written to non-tmpfs dir, err=%v", err)
	}

	// 2. Verified tmpfs runtimeDir persists across manager restarts.
	tmpfsDir := t.TempDir()
	okChecker := func(string) error { return nil }
	mgr1 := auth.New(auth.Config{
		StateDir:     stateDir,
		RuntimeDir:   tmpfsDir,
		RequireTmpfs: true,
		TmpfsChecker: okChecker,
	})
	if err := mgr1.UnlockRAM(ctx, contracts.SecretKindForge, "persist-key", "ghp_TmpfsPersisted456"); err != nil {
		t.Fatalf("UnlockRAM tmpfs failed: %v", err)
	}
	mgr2 := auth.New(auth.Config{
		StateDir:     stateDir,
		RuntimeDir:   tmpfsDir,
		RequireTmpfs: true,
		TmpfsChecker: okChecker,
	})
	if !mgr2.IsRAMUnlocked(contracts.SecretKindForge, "persist-key") {
		t.Fatal("expected new manager to reload secret from verified tmpfs runtimeDir")
	}
}
