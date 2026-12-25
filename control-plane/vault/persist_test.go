package vault

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFilePersistenceRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cp", "vault.json")
	v := New("test-master", "")
	if err := v.AttachFile(path); err != nil {
		t.Fatal(err)
	}
	if err := v.StoreWorkspaceSecret("GITHUB_TOKEN", "ghp_supersecret", "test"); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "ghp_supersecret") {
		t.Fatal("vault file holds the plaintext secret")
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("vault file mode = %v, want 0600", fi.Mode().Perm())
	}

	// A new process with the same master secret reads it back.
	v2 := New("test-master", "")
	if err := v2.AttachFile(path); err != nil {
		t.Fatal(err)
	}
	got, ok, err := v2.GetWorkspaceSecret(context.Background(), "GITHUB_TOKEN")
	if err != nil || !ok || got != "ghp_supersecret" {
		t.Fatalf("reloaded secret = %q, %v, %v", got, ok, err)
	}

	// Deletes persist too.
	v2.DeleteWorkspaceSecret("GITHUB_TOKEN")
	v3 := New("test-master", "")
	if err := v3.AttachFile(path); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := v3.GetWorkspaceSecret(context.Background(), "GITHUB_TOKEN"); ok {
		t.Fatal("deleted secret came back after reload")
	}
}

func TestWrongMasterSecretCannotDecrypt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.json")
	v := New("right", "")
	_ = v.AttachFile(path)
	_ = v.StoreWorkspaceSecret("K", "value", "")
	w := New("wrong", "")
	if err := w.AttachFile(path); err != nil {
		t.Fatal(err)
	}
	if got, ok, _ := w.GetWorkspaceSecret(context.Background(), "K"); ok && got == "value" {
		t.Fatal("a different master secret decrypted the vault")
	}
}
