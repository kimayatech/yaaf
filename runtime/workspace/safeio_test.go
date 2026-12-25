package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNoSymlinkIO(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "leak.txt")); err != nil {
		t.Skip("symlinks unsupported:", err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(root, "dir")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFileNoSymlinks(root, "leak.txt", 0); err == nil {
		t.Fatal("read through file symlink succeeded")
	}
	if _, err := ReadFileNoSymlinks(root, "dir/secret.txt", 0); err == nil {
		t.Fatal("read through dir symlink succeeded")
	}
	if err := WriteFileNoSymlinks(root, "leak.txt", []byte("x")); err == nil {
		t.Fatal("write through file symlink succeeded")
	}
	if err := WriteFileNoSymlinks(root, "dir/secret.txt", []byte("x")); err == nil {
		t.Fatal("write through dir symlink succeeded")
	}
	if b, _ := os.ReadFile(outside); string(b) != "secret" {
		t.Fatalf("outside file changed: %q", b)
	}
	if err := WriteFileNoSymlinks(root, "a/b/ok.txt", []byte("ok")); err != nil {
		t.Fatal(err)
	}
	if b, err := ReadFileNoSymlinks(root, "a/b/ok.txt", 0); err != nil || string(b) != "ok" {
		t.Fatalf("got %q %v", b, err)
	}
}
