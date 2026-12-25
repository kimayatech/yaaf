package vault

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// brokenFile points the vault's file copy at a path that can't be written.
func brokenFile(t *testing.T, v *Vault) {
	t.Helper()
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	v.mu.Lock()
	v.filePath = filepath.Join(blocker, "vault.json")
	v.mu.Unlock()
}

// With Postgres attached it is the system of record: once it has the write,
// the secret is stored (here and for every replica) even if the local file
// copy fails, so memory and Postgres never disagree.
func TestSecretStoredWhenPostgresSucceedsAndFileFails(t *testing.T) {
	f, db := newFakeDB()
	v := New("k", "")
	if err := v.AttachPostgres(db); err != nil {
		t.Fatal(err)
	}
	brokenFile(t, v)
	if err := v.StoreWorkspaceSecret("API", "one", ""); err != nil {
		t.Fatalf("store reported failure though postgres has it: %v", err)
	}
	if got, ok, _ := v.GetWorkspaceSecret(context.Background(), "API"); !ok || got != "one" {
		t.Fatalf("got %q %v", got, ok)
	}
	f.set(func() { f.failQuery = true })
	v.mu.RLock()
	_, cached := v.secrets["API"]
	v.mu.RUnlock()
	if !cached {
		t.Fatal("memory rolled back although postgres kept the secret")
	}
	f.set(func() { f.failQuery = false })
	deleted, err := v.RemoveWorkspaceSecret("API")
	if err != nil || !deleted {
		t.Fatalf("remove: %v %v", deleted, err)
	}
	if _, ok, _ := v.GetWorkspaceSecret(context.Background(), "API"); ok {
		t.Fatal("secret back after delete")
	}
}

// Without Postgres the file is the only durable copy: a failed write is a
// failed store, and memory is rolled back.
func TestSecretRolledBackWhenOnlyFileFails(t *testing.T) {
	v := New("k", "")
	brokenFile(t, v)
	if err := v.StoreWorkspaceSecret("API", "one", ""); err == nil {
		t.Fatal("store succeeded although nothing durable was written")
	}
	if _, ok, _ := v.GetWorkspaceSecret(context.Background(), "API"); ok {
		t.Fatal("unstored secret is live in memory")
	}
	if created, err := v.CreateWorkspaceSecret("API", "one", ""); err == nil || created {
		t.Fatalf("create: %v %v", created, err)
	}
}

// A failing Postgres write stores nothing anywhere.
func TestSecretNotStoredWhenPostgresFails(t *testing.T) {
	f, db := newFakeDB()
	v := New("k", "")
	if err := v.AttachPostgres(db); err != nil {
		t.Fatal(err)
	}
	f.set(func() { f.failExec = true })
	if err := v.StoreWorkspaceSecret("API", "one", ""); err == nil {
		t.Fatal("store succeeded with postgres down")
	}
	v.mu.RLock()
	_, cached := v.secrets["API"]
	v.mu.RUnlock()
	if cached {
		t.Fatal("secret live in memory though postgres refused it")
	}
	if _, err := v.RemoveWorkspaceSecret("API"); err == nil {
		t.Fatal("remove reported success with postgres down")
	}
}

func TestStrictReadFailsClosed(t *testing.T) {
	f, db := newFakeDB()
	v := New("k", "")
	if err := v.AttachPostgres(db); err != nil {
		t.Fatal(err)
	}
	if err := v.StoreWorkspaceSecret("TOK", "hash", ""); err != nil {
		t.Fatal(err)
	}
	f.set(func() { f.failQuery = true })
	if _, _, err := v.GetWorkspaceSecretStrict(context.Background(), "TOK"); err == nil {
		t.Fatal("strict read served the cached copy with postgres down")
	}
	if got, ok, err := v.GetWorkspaceSecret(context.Background(), "TOK"); err != nil || !ok || got != "hash" {
		t.Fatalf("lenient read: %q %v %v", got, ok, err)
	}
}

func TestCreateWorkspaceSecretIsCreateIfAbsent(t *testing.T) {
	_, db := newFakeDB()
	a, b := New("k", ""), New("k", "")
	for _, v := range []*Vault{a, b} {
		if err := v.AttachPostgres(db); err != nil {
			t.Fatal(err)
		}
	}
	if created, err := a.CreateWorkspaceSecret("X", "from-a", ""); err != nil || !created {
		t.Fatalf("first create: %v %v", created, err)
	}
	// Replica B has never cached X; the shared table still refuses it.
	if created, err := b.CreateWorkspaceSecret("X", "from-b", ""); err != nil || created {
		t.Fatalf("second create on another replica: %v %v", created, err)
	}
	if got, _, _ := b.GetWorkspaceSecret(context.Background(), "X"); got != "from-a" {
		t.Fatalf("X = %q, want from-a", got)
	}
	plain := New("k", "")
	if created, _ := plain.CreateWorkspaceSecret("Y", "1", ""); !created {
		t.Fatal("create without postgres")
	}
	if created, _ := plain.CreateWorkspaceSecret("Y", "2", ""); created {
		t.Fatal("create overwrote an existing secret")
	}
}
