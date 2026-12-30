package filesync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func write(t *testing.T, dir, name, text string, perm os.FileMode) {
	t.Helper()
	full := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), perm); err != nil {
		t.Fatal(err)
	}
}

func read(dir, name string) string {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "<none>"
	}
	return string(b)
}

func exists(dir, name string) bool {
	_, err := os.Lstat(filepath.Join(dir, name))
	return err == nil
}

// sandboxCopy fetches the plane's files into new folders, as a sandbox does.
func sandboxCopy(t *testing.T, url string) (Tree, State) {
	t.Helper()
	dir := t.TempDir()
	box := Tree{"files": filepath.Join(dir, "workspace"), "native": filepath.Join(dir, "native")}
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := box.Unpack(resp.Body, "", nil); err != nil {
		t.Fatal(err)
	}
	st, err := box.State()
	if err != nil {
		t.Fatal(err)
	}
	return box, st
}

func send(t *testing.T, url string, box Tree, since State) State {
	t.Helper()
	var b bytes.Buffer
	now, err := box.Pack(&b, since)
	if err != nil {
		t.Fatal(err)
	}
	if got := post(t, url, b.Bytes()); got != http.StatusNoContent {
		t.Fatalf("POST: %d", got)
	}
	return now
}

func post(t *testing.T, url string, body []byte) int {
	t.Helper()
	resp, err := http.Post(url, "application/gzip", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func newPlane(t *testing.T) (files, native, url string) {
	t.Helper()
	dir := t.TempDir()
	files, native = filepath.Join(dir, "files"), filepath.Join(dir, "native")
	for _, d := range []string{files, native} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(&Plane{Tree: Tree{"files": files, "native": native}, Scratch: filepath.Join(dir, "scratch")})
	t.Cleanup(srv.Close)
	return files, native, srv.URL
}

func TestRoundTrip(t *testing.T) {
	files, native, url := newPlane(t)
	write(t, files, "keep.txt", "keep", 0o644)
	write(t, files, "edit.txt", "old", 0o644)
	write(t, files, "old/deep/gone.txt", "gone", 0o644)
	write(t, files, "becomes-folder", "file", 0o644)
	write(t, files, "becomes-file/x", "x", 0o644)
	write(t, files, "run.sh", "#!/bin/sh\n", 0o755)
	write(t, native, "session.json", "{}", 0o600)

	box, st := sandboxCopy(t, url)
	ws := box["files"]
	if read(ws, "keep.txt") != "keep" || read(ws, "old/deep/gone.txt") != "gone" || read(box["native"], "session.json") != "{}" {
		t.Fatal("the sandbox didn't get the files")
	}
	if fi, _ := os.Stat(filepath.Join(ws, "run.sh")); runtime.GOOS != "windows" && fi.Mode()&0o111 == 0 {
		t.Fatal("a program lost its exec bit")
	}
	if changed, err := box.Changed(st); err != nil || changed {
		t.Fatalf("changed = %v, %v right after the copy", changed, err)
	}

	write(t, ws, "edit.txt", "new", 0o644)
	write(t, ws, "new/a.txt", "a", 0o644)
	_ = os.Mkdir(filepath.Join(ws, "empty"), 0o755)
	_ = os.RemoveAll(filepath.Join(ws, "old"))
	_ = os.Remove(filepath.Join(ws, "becomes-folder"))
	write(t, ws, "becomes-folder/y", "y", 0o644)
	_ = os.RemoveAll(filepath.Join(ws, "becomes-file"))
	write(t, ws, "becomes-file", "now a file", 0o644)
	st = send(t, url, box, st)

	for name, want := range map[string]string{
		"keep.txt": "keep", "edit.txt": "new", "new/a.txt": "a", "becomes-folder/y": "y", "becomes-file": "now a file",
	} {
		if got := read(files, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if exists(files, "old") || !exists(files, "empty") {
		t.Error("deleted or new folders didn't arrive")
	}

	// A second save sends only what is new, and can take back what the first one added.
	_ = os.RemoveAll(filepath.Join(ws, "new"))
	send(t, url, box, st)
	if exists(files, "new") || read(files, "edit.txt") != "new" {
		t.Error("the second save went wrong")
	}
}

// The person can upload a file while the agent works.
func TestPlaneKeepsWhatChangedThereMeanwhile(t *testing.T) {
	files, _, url := newPlane(t)
	write(t, files, "a.txt", "1", 0o644)
	write(t, files, "b.txt", "1", 0o644)
	box, st := sandboxCopy(t, url)
	write(t, files, "a.txt", "uploaded", 0o644)
	write(t, files, "c.txt", "uploaded", 0o644)
	_ = os.Remove(filepath.Join(box["files"], "a.txt"))
	_ = os.Remove(filepath.Join(box["files"], "b.txt"))
	send(t, url, box, st)
	if read(files, "a.txt") != "uploaded" || read(files, "c.txt") != "uploaded" || exists(files, "b.txt") {
		t.Fatalf("a=%s b=%s c=%s", read(files, "a.txt"), read(files, "b.txt"), read(files, "c.txt"))
	}
}

func archive(t *testing.T, hdrs ...*tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, h := range hdrs {
		h.Size = 0
		if h.Typeflag == tar.TypeReg {
			h.Size = 4
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte("evil"))
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	return b.Bytes()
}

// What runs in a sandbox can send any archive.
func TestPlaneRefusesToWriteElsewhere(t *testing.T) {
	files, _, url := newPlane(t)
	outside := t.TempDir()
	write(t, outside, "secret", "secret", 0o644)
	for _, name := range []string{"../x", "/etc/x", "files/../../x", "other/x", "files", "x"} {
		if got := post(t, url, archive(t, &tar.Header{Typeflag: tar.TypeReg, Name: name})); got < 400 {
			t.Errorf("%s: %d", name, got)
		}
	}
	// Links in an archive are left out, and links that are there aren't followed.
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outside, filepath.Join(files, "dir")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(files, "file")); err != nil {
			t.Fatal(err)
		}
	}
	got := post(t, url, archive(t,
		&tar.Header{Typeflag: tar.TypeSymlink, Name: "files/link", Linkname: outside},
		&tar.Header{Typeflag: tar.TypeReg, Name: "files/link/secret"},
		&tar.Header{Typeflag: tar.TypeReg, Name: "files/dir/secret"},
		&tar.Header{Typeflag: tar.TypeReg, Name: "files/file"}))
	if got != http.StatusNoContent {
		t.Fatalf("POST: %d", got)
	}
	if read(outside, "secret") != "secret" {
		t.Fatal("wrote through a link")
	}
	if read(files, "dir/secret") != "evil" || read(files, "file") != "evil" {
		t.Error("the links weren't replaced")
	}
}

func TestPartOfAnArchiveChangesNothing(t *testing.T) {
	files, _, url := newPlane(t)
	write(t, files, "a.txt", "1", 0o644)
	box, st := sandboxCopy(t, url)
	write(t, box["files"], "a.txt", "2", 0o644)
	write(t, box["files"], "b.txt", "2", 0o644)
	var b bytes.Buffer
	if _, err := box.Pack(&b, st); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{0, 5, b.Len() / 2, b.Len() - 1} {
		if got := post(t, url, b.Bytes()[:n]); got < 400 {
			t.Errorf("%d of %d bytes: %d", n, b.Len(), got)
		}
	}
	if read(files, "a.txt") != "1" || exists(files, "b.txt") {
		t.Fatal("a part was applied")
	}
}
