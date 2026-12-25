package vault

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestStoreRollsBackWhenFileWriteFails(t *testing.T) {
	v := New("k", "")
	dir := t.TempDir()
	if err := v.AttachFile(filepath.Join(dir, "vault.json")); err != nil {
		t.Fatal(err)
	}
	if err := v.StoreWorkspaceSecret("TOKEN", "old", ""); err != nil {
		t.Fatal(err)
	}
	// A path under a regular file cannot be written.
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	v.mu.Lock()
	v.filePath = filepath.Join(blocker, "vault.json")
	v.mu.Unlock()
	if err := v.StoreWorkspaceSecret("TOKEN", "new", ""); err == nil {
		t.Fatal("store reported success although the file write failed")
	}
	if err := v.StoreWorkspaceSecret("OTHER", "x", ""); err == nil {
		t.Fatal("store reported success although the file write failed")
	}
	if got, _, _ := v.GetWorkspaceSecret(context.Background(), "TOKEN"); got != "old" {
		t.Fatalf("failed store left %q live, want the previous value", got)
	}
	if _, ok, _ := v.GetWorkspaceSecret(context.Background(), "OTHER"); ok {
		t.Fatal("failed store left a new secret live")
	}
	if v.DeleteWorkspaceSecret("TOKEN") {
		t.Fatal("delete reported success although the file write failed")
	}
	if _, ok, _ := v.GetWorkspaceSecret(context.Background(), "TOKEN"); !ok {
		t.Fatal("failed delete removed the secret from memory")
	}
}

func TestDeleteTrimsName(t *testing.T) {
	v := New("k", "")
	if err := v.StoreWorkspaceSecret("TOKEN", "x", ""); err != nil {
		t.Fatal(err)
	}
	if !v.DeleteWorkspaceSecret("  TOKEN ") {
		t.Fatal("delete with surrounding spaces did not find the secret")
	}
	if v.DeleteWorkspaceSecret("TOKEN") || v.DeleteWorkspaceSecret("  ") {
		t.Fatal("deleted a secret that does not exist")
	}
}

func TestUsesDevKey(t *testing.T) {
	if !New("", "").UsesDevKey() {
		t.Fatal("empty master secret should use the development key")
	}
	if New("real-secret", "").UsesDevKey() {
		t.Fatal("configured master secret reported as the development key")
	}
}

// A deployment that turns on a keyring (or KMS) keeps reading records sealed
// with the master key, and a rotation survives a restart that reloads the
// keyring from the environment.
func TestKeyringRotationSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.json")
	v := New("master-secret-for-tests-1234", "")
	if err := v.AttachFile(path); err != nil {
		t.Fatal(err)
	}
	if err := v.StoreWorkspaceSecret("k", "value-1", ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("YAAF_KMS_PROVIDER", "")
	t.Setenv("YAAF_VAULT_KEYS", "v2=keyring-secret-version-2-xyz")
	t.Setenv("YAAF_VAULT_ACTIVE_KEY", "")
	if _, err := v.ConfigureKMSFromEnv(); err != nil {
		t.Fatal(err)
	}
	// Legacy master-key record still decrypts with a keyring installed.
	if got, ok, err := v.GetWorkspaceSecret(context.Background(), "k"); err != nil || !ok || got != "value-1" {
		t.Fatalf("legacy read: %q %v %v", got, ok, err)
	}
	if _, err := v.RotateToLocalKey("v9"); err == nil {
		t.Fatal("rotation to an unknown version succeeded")
	}
	if _, err := v.RotateToLocalKey("v2"); err != nil {
		t.Fatal(err)
	}
	// Restart: a fresh vault with the same env reads the rotated records.
	v2 := New("master-secret-for-tests-1234", "")
	if _, err := v2.ConfigureKMSFromEnv(); err != nil {
		t.Fatal(err)
	}
	if err := v2.AttachFile(path); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := v2.GetWorkspaceSecret(context.Background(), "k"); err != nil || !ok || got != "value-1" {
		t.Fatalf("after restart: %q %v %v", got, ok, err)
	}
}
