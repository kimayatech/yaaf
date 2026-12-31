package workspace

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func archiveEntries(t *testing.T, m *Manager, threadID string) map[string]string {
	t.Helper()
	raw, err := m.objects.GetObject(context.Background(), sanitizeID(threadID)+".tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		out[hdr.Name] = string(body)
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeDir {
			t.Errorf("archive entry %s has type %c", hdr.Name, hdr.Typeflag)
		}
	}
}

func TestSnapshotSkipsSymlinksAndKeepsHarnessHome(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "host-secret"), []byte("HOST-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(base)
	if err != nil {
		t.Fatal(err)
	}
	ws, _, err := m.Prepare("thr_1", "claude", nil)
	if err != nil {
		t.Fatal(err)
	}
	home, err := m.HarnessHomeDir("thr_1", "claude")
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(ws, "notes.txt"), []byte("hello"), 0o644))
	must(os.MkdirAll(filepath.Join(home, ".claude", "projects"), 0o700))
	must(os.WriteFile(filepath.Join(home, ".claude", "projects", "s.jsonl"), []byte("transcript"), 0o600))
	// An agent plants links to host files and directories.
	must(os.Symlink(filepath.Join(outside, "host-secret"), filepath.Join(ws, "leak")))
	must(os.Symlink(outside, filepath.Join(ws, "dirleak")))

	if _, err := m.Snapshot("thr_1"); err != nil {
		t.Fatalf("snapshot with symlinks: %v", err)
	}
	entries := archiveEntries(t, m, "thr_1")
	for name, body := range entries {
		if strings.Contains(body, "HOST-SECRET") {
			t.Fatalf("snapshot followed a symlink: %s", name)
		}
	}
	for _, name := range []string{"files/leak", "files/dirleak", "files/dirleak/host-secret"} {
		if _, ok := entries[name]; ok {
			t.Errorf("snapshot contains symlink entry %s", name)
		}
	}
	if entries["files/notes.txt"] != "hello" {
		t.Errorf("workspace file missing from snapshot: %v", entries)
	}
	if entries["native/claude/home/.claude/projects/s.jsonl"] != "transcript" {
		t.Errorf("harness home missing from snapshot: %v", entries)
	}

	// Round trip into a fresh data dir sharing the object store.
	m2 := &Manager{baseDir: t.TempDir(), objects: m.objects}
	must(m2.Restore("thr_1"))
	got, err := os.ReadFile(filepath.Join(m2.WorkspaceDir("thr_1"), "notes.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("restored notes.txt = %q, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(m2.WorkspaceDir("thr_1"), "leak")); !os.IsNotExist(err) {
		t.Errorf("symlink restored: %v", err)
	}
}

func TestRestoreRefusesEscapes(t *testing.T) {
	put := func(m *Manager, threadID string, entries ...tar.Header) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for _, h := range entries {
			h := h
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			if h.Size > 0 {
				_, _ = tw.Write(bytes.Repeat([]byte("x"), int(h.Size)))
			}
		}
		tw.Close()
		gz.Close()
		if _, err := m.objects.PutObject(context.Background(), sanitizeID(threadID)+".tar.gz", buf.Bytes()); err != nil {
			t.Fatal(err)
		}
	}
	base := t.TempDir()
	m, err := NewManager(base)
	if err != nil {
		t.Fatal(err)
	}
	// A sibling thread whose name shares the prefix.
	put(m, "thr_1", tar.Header{Name: "../thr_10/files/x", Typeflag: tar.TypeReg, Size: 1, Mode: 0o644})
	if err := m.Restore("thr_1"); err == nil {
		t.Error("restore wrote into a sibling thread")
	}
	// Link entries are not restored, so a later entry cannot write through one.
	outside := t.TempDir()
	put(m, "thr_2",
		tar.Header{Name: "files/out", Typeflag: tar.TypeSymlink, Linkname: outside, Mode: 0o777},
		tar.Header{Name: "files/out/pwned", Typeflag: tar.TypeReg, Size: 1, Mode: 0o644},
	)
	_ = m.Restore("thr_2")
	if _, err := os.Stat(filepath.Join(outside, "pwned")); err == nil {
		t.Fatal("restore wrote through a symlink")
	}
	// A symlink already on disk is not written through either.
	put(m, "thr_3", tar.Header{Name: "files/out/pwned", Typeflag: tar.TypeReg, Size: 1, Mode: 0o644})
	root := filepath.Join(base, "workspaces", "thr_3", "files")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	if err := m.Restore("thr_3"); err == nil {
		t.Error("restore through an existing symlink succeeded")
	}
	if _, err := os.Stat(filepath.Join(outside, "pwned")); err == nil {
		t.Fatal("restore wrote through an existing symlink")
	}
}

// memStore is a store that instances share.
type memStore map[string][]byte

func (m memStore) PutObject(_ context.Context, key string, data []byte) (string, error) {
	m[key] = bytes.Clone(data)
	return "mem://" + key, nil
}

func (m memStore) GetObject(_ context.Context, key string) ([]byte, error) {
	if data, ok := m[key]; ok {
		return data, nil
	}
	return nil, os.ErrNotExist
}

func (m memStore) DeleteObject(_ context.Context, key string) error {
	delete(m, key)
	return nil
}

type brokenStore struct{ memStore }

func (brokenStore) GetObject(context.Context, string) ([]byte, error) {
	return nil, errors.New("store is down")
}

func TestTurnsOnDifferentInstancesSeeTheSameFiles(t *testing.T) {
	shared := memStore{}
	var instances [2]*Manager
	for i := range instances {
		m, err := NewManager(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		m.objects = shared
		instances[i] = m
	}
	turn := func(m *Manager, change func(dir string)) {
		t.Helper()
		dir, _, err := m.Prepare("thr_1", "claude", nil)
		if err != nil {
			t.Fatal(err)
		}
		change(dir)
		if _, err := m.Snapshot("thr_1"); err != nil {
			t.Fatal(err)
		}
	}
	a, b := instances[0], instances[1]
	turn(a, func(dir string) {
		_ = os.WriteFile(filepath.Join(dir, "x"), []byte("1"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "gone"), nil, 0o644)
	})
	turn(b, func(dir string) {
		if got, _ := os.ReadFile(filepath.Join(dir, "x")); string(got) != "1" {
			t.Fatalf("B sees %q", got)
		}
		_ = os.WriteFile(filepath.Join(dir, "x"), []byte("2"), 0o644)
		_ = os.Remove(filepath.Join(dir, "gone"))
	})
	turn(a, func(dir string) {
		if got, _ := os.ReadFile(filepath.Join(dir, "x")); string(got) != "2" {
			t.Fatalf("A sees %q after B's turn", got)
		}
		if _, err := os.Stat(filepath.Join(dir, "gone")); err == nil {
			t.Fatal("A still has a file that B deleted")
		}
	})

	// Without the latest files a turn must not start: it would overwrite them.
	b.objects = brokenStore{shared}
	if _, _, err := b.Prepare("thr_1", "claude", nil); err == nil {
		t.Fatal("a turn started on files that may be out of date")
	}
}

func TestDeletedFilesDontComeBack(t *testing.T) {
	for name, objects := range map[string]ObjectStore{"local": nil, "shared": memStore{}} {
		t.Run(name, func(t *testing.T) {
			m, err := NewManagerWithStore(t.TempDir(), objects)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"thr_1", "thr_2"} {
				if err := os.MkdirAll(m.WorkspaceDir(id), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(m.WorkspaceDir(id), "f.txt"), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := m.Snapshot(id); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 { // a second time is no error
				if err := m.Delete(t.Context(), "thr_1"); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.Restore("thr_1"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the snapshot is still there: %v", err)
			}
			if ids, err := m.Copies(); err != nil || len(ids) != 1 || ids[0] != "thr_2" {
				t.Errorf("copies: %v %v", ids, err)
			}
			if err := m.Restore("thr_2"); err != nil {
				t.Errorf("another thread's snapshot: %v", err)
			}
		})
	}
}

// A long-running agent's files are copied while it works on them.
func TestSnapshotWhileFilesComeAndGo(t *testing.T) {
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws, _, err := m.Prepare("thr_1", "claude", nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 500 {
		if err := os.WriteFile(filepath.Join(ws, fmt.Sprintf("f%d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				_ = os.WriteFile(filepath.Join(ws, "zz"), []byte("x"), 0o644)
				_ = os.Remove(filepath.Join(ws, "zz"))
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	for range 20 {
		if _, err := m.Snapshot("thr_1"); err != nil {
			t.Fatal(err)
		}
	}
}
