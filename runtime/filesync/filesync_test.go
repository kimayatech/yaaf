package filesync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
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
	if _, _, err := box.Unpack(resp.Body, "", nil); err != nil {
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
	write(t, files, "sub/both.txt", "uploaded", 0o644)
	write(t, box["files"], "sub/both.txt", "newer, from the agent", 0o644)
	write(t, files, "both2", "uploaded", 0o644)
	write(t, box["files"], "both2", "older, from the agent", 0o644)
	write(t, files, "same.txt", "same", 0o644)
	write(t, box["files"], "same.txt", "same", 0o644)
	hour := time.Now().Add(time.Hour)
	_ = os.Chtimes(filepath.Join(box["files"], "sub/both.txt"), hour, hour)
	_ = os.Chtimes(filepath.Join(files, "both2"), hour, hour)
	_ = os.Remove(filepath.Join(box["files"], "a.txt"))
	_ = os.Remove(filepath.Join(box["files"], "b.txt"))
	send(t, url, box, st)
	for name, want := range map[string]string{
		"sub/both.txt": "newer, from the agent", "sub/both.older.txt": "uploaded",
		"both2": "uploaded", "both2.older": "older, from the agent",
		"same.txt": "same", "same.older.txt": "<none>",
	} {
		if got := read(files, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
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

// What the sandbox can't send isn't gone.
func TestWhatIsLeftOutIsntDeleted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no links")
	}
	files, _, url := newPlane(t)
	write(t, files, "priv/a.txt", "a", 0o644)
	write(t, files, "data.txt", "data", 0o644)
	write(t, files, "\xff.txt", "not UTF-8", 0o644)
	box, st := sandboxCopy(t, url)
	ws := box["files"]
	_ = os.Rename(filepath.Join(ws, "data.txt"), filepath.Join(ws, "moved.txt"))
	_ = os.Symlink("moved.txt", filepath.Join(ws, "data.txt"))
	_ = os.Remove(filepath.Join(ws, "\xff.txt"))
	if os.Getuid() != 0 {
		_ = os.Chmod(filepath.Join(ws, "priv"), 0)
		defer os.Chmod(filepath.Join(ws, "priv"), 0o755)
	}
	send(t, url, box, st)
	if read(files, "data.txt") != "data" || read(files, "moved.txt") != "data" || read(files, "priv/a.txt") != "a" {
		t.Error("a file is gone")
	}
	if exists(files, "\xff.txt") {
		t.Error("a deleted file came back")
	}
}

func TestFileTimes(t *testing.T) {
	files, _, url := newPlane(t)
	write(t, files, "main.c", "", 0o644)
	at := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	_ = os.Chtimes(filepath.Join(files, "main.c"), at, at)
	box, _ := sandboxCopy(t, url)
	if fi, err := os.Stat(filepath.Join(box["files"], "main.c")); err != nil || !fi.ModTime().Equal(at) {
		t.Fatalf("%v, want %v (%v)", fi.ModTime(), at, err)
	}
}

func setLimits(t *testing.T, bytes int64, entries int) {
	b, e := MaxBytes, MaxEntries
	MaxBytes, MaxEntries = bytes, entries
	t.Cleanup(func() { MaxBytes, MaxEntries = b, e })
}

// A thread that is over the limits could not be loaded again, and would fill the disk.
func TestLimits(t *testing.T) {
	setLimits(t, 1000, 10)
	files, _, url := newPlane(t)
	full := strings.Repeat("x", 600)
	pack := func(fill func(dir string)) []byte {
		dir := t.TempDir()
		fill(dir)
		var b bytes.Buffer
		if _, err := (Tree{"files": dir}).Pack(&b, nil); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	if got := post(t, url, pack(func(dir string) { write(t, dir, "a", full, 0o644) })); got != http.StatusNoContent {
		t.Fatal(got)
	}
	for name, body := range map[string][]byte{
		"with what is there": pack(func(dir string) { write(t, dir, "b", full, 0o644) }),
		"in one archive":     pack(func(dir string) { write(t, dir, "b", full+full, 0o644) }),
		"too many": pack(func(dir string) {
			for i := range 11 {
				write(t, dir, strings.Repeat("n", i+1), "", 0o644)
			}
		}),
	} {
		if got := post(t, url, body); got != http.StatusRequestEntityTooLarge {
			t.Errorf("%s: %d", name, got)
		}
	}
	// A new version takes the place of the old one.
	if got := post(t, url, pack(func(dir string) { write(t, dir, "a", full+"y", 0o644) })); got != http.StatusNoContent {
		t.Error(got)
	}
	if exists(files, "b") || read(files, "a") != full+"y" {
		t.Error("wrong files")
	}
}

// Names are kept in memory, and compress well.
func TestLongNamesAreRefused(t *testing.T) {
	_, _, url := newPlane(t)
	long := "files/" + strings.Repeat("a/", 100_000)
	if got := post(t, url, archive(t, &tar.Header{Typeflag: tar.TypeDir, Name: long, Format: tar.FormatPAX})); got < 400 {
		t.Fatal(got)
	}
	// This disk's own limit for one name only leaves out that file.
	got := post(t, url, archive(t,
		&tar.Header{Typeflag: tar.TypeReg, Name: "files/" + strings.Repeat("a", 300)},
		&tar.Header{Typeflag: tar.TypeReg, Name: "files/ok"}))
	if got != http.StatusNoContent && runtime.GOOS != "windows" {
		t.Fatal(got)
	}
}

func startUpload(t *testing.T, url string, first []byte) (w *io.PipeWriter, status chan int) {
	t.Helper()
	pr, pw := io.Pipe()
	status = make(chan int, 1)
	go func() {
		resp, err := http.Post(url, "application/gzip", pr)
		if err != nil {
			status <- 0
			return
		}
		resp.Body.Close()
		status <- resp.StatusCode
	}()
	if _, err := pw.Write(first); err != nil {
		t.Fatal(err)
	}
	return pw, status
}

func TestNothingIsAppliedAfterClose(t *testing.T) {
	dir := t.TempDir()
	p := &Plane{Tree: Tree{"files": filepath.Join(dir, "files")}, Scratch: filepath.Join(dir, "scratch")}
	srv := httptest.NewServer(p)
	defer srv.Close()
	body := archive(t, &tar.Header{Typeflag: tar.TypeReg, Name: "files/late"})
	pw, status := startUpload(t, srv.URL, body[:10])
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	p.Close()
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("Close waited %s for a client that sends nothing", d)
	}
	go func() { _, _ = pw.Write(body[10:]); pw.Close() }()
	if got := <-status; got == http.StatusNoContent {
		t.Error("the late upload was accepted")
	}
	if got := post(t, srv.URL, body); got != http.StatusGone {
		t.Errorf("after Close: %d", got)
	}
	if exists(dir, "files/late") {
		t.Fatal("the late file was written")
	}
}

// A sandbox that lost its connection tries again while the first request still hangs.
func TestAStuckUploadDoesntBlockTheNext(t *testing.T) {
	files, _, url := newPlane(t)
	body := archive(t, &tar.Header{Typeflag: tar.TypeReg, Name: "files/a"})
	pw, _ := startUpload(t, url, body[:10])
	defer pw.Close()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	if got := post(t, url, body); got != http.StatusNoContent || time.Since(start) > 5*time.Second || !exists(files, "a") {
		t.Fatalf("%d after %s", got, time.Since(start))
	}
}

func TestPutReplacesLinks(t *testing.T) {
	ws, host := t.TempDir(), t.TempDir()
	write(t, host, "secret", "secret", 0o644)
	if err := os.Symlink(host, filepath.Join(ws, "dir")); err != nil {
		t.Skip(err)
	}
	_ = os.Symlink(filepath.Join(host, "secret"), filepath.Join(ws, "file"))
	for _, name := range []string{"dir/secret", "file"} {
		if err := Put(ws, name, []byte("new")); err != nil {
			t.Fatal(err)
		}
		if read(ws, name) != "new" {
			t.Errorf("%s wasn't written", name)
		}
	}
	if read(host, "secret") != "secret" {
		t.Fatal("wrote through a link")
	}
}

// Whatever the agent does to a name, what a person put there meanwhile stays.
func TestNothingFromThePlaneIsReplacedForGood(t *testing.T) {
	files, _, url := newPlane(t)
	write(t, files, "dir/a", "a", 0o644)
	write(t, files, "file", "old", 0o644)
	write(t, files, "n.txt", "old", 0o644)
	write(t, files, "n.older.txt", "the person's own", 0o644)
	box, st := sandboxCopy(t, url)
	ws := box["files"]
	write(t, files, "dir/upload", "uploaded 1", 0o644)
	write(t, files, "file", "uploaded 2", 0o644)
	write(t, files, "n.txt", "uploaded 3", 0o644)
	_ = os.RemoveAll(filepath.Join(ws, "dir"))
	write(t, ws, "dir", "a file now", 0o644)
	_ = os.Remove(filepath.Join(ws, "file"))
	write(t, ws, "file/x", "a folder now", 0o644)
	write(t, ws, "n.txt", "from the agent", 0o644)
	hour := time.Now().Add(time.Hour)
	_ = os.Chtimes(filepath.Join(ws, "n.txt"), hour, hour)
	send(t, url, box, st)
	for name, want := range map[string]string{
		"dir": "a file now", "dir.older/upload": "uploaded 1",
		"file/x": "a folder now", "file.older": "uploaded 2",
		"n.txt": "from the agent", "n.older.txt": "the person's own", "n.older-2.txt": "uploaded 3",
	} {
		if got := read(files, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestARepeatedUploadKeepsOneOlderVersion(t *testing.T) {
	files, _, url := newPlane(t)
	write(t, files, "a", "1", 0o644)
	box, st := sandboxCopy(t, url)
	write(t, files, "a", "uploaded", 0o644)
	hour := time.Now().Add(time.Hour)
	_ = os.Chtimes(filepath.Join(files, "a"), hour, hour)
	write(t, box["files"], "a", "from the agent", 0o644)
	send(t, url, box, st)
	send(t, url, box, st)
	if read(files, "a") != "uploaded" || read(files, "a.older") != "from the agent" || exists(files, "a.older-2") {
		t.Fatal("wrong versions")
	}
}

// A file that is there already isn't unpacked again: there may be no room for it twice.
func TestUnpackReusesWhatIsThere(t *testing.T) {
	long := strings.Repeat("0123456789abcdef", 10_000)
	from, to := t.TempDir(), t.TempDir()
	want := map[string]string{"same": long, "empty": "", "end": long + "x", "size": long + "more", "sub/linked": long}
	for name, text := range want {
		p := filepath.Join(from, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	elsewhere := t.TempDir()
	for p, text := range map[string]string{
		filepath.Join(to, "same"): long, filepath.Join(to, "empty"): "", filepath.Join(to, "end"): long + "y",
		filepath.Join(to, "size"): long, filepath.Join(elsewhere, "linked"): long,
	} {
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(elsewhere, filepath.Join(to, "sub")); err != nil {
		t.Skip(err)
	}
	before, _ := os.Stat(filepath.Join(to, "same"))
	var b bytes.Buffer
	if _, err := (Tree{"files": from}).Pack(&b, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (Tree{"files": to}).Unpack(&b, "", nil); err != nil {
		t.Fatal(err)
	}
	for name, text := range want {
		got, err := os.ReadFile(filepath.Join(to, name))
		a, _ := os.Stat(filepath.Join(from, name))
		fi, _ := os.Stat(filepath.Join(to, name))
		if err != nil || string(got) != text || fi.Mode() != a.Mode() || !fi.ModTime().Equal(a.ModTime()) {
			t.Errorf("%s: %d bytes, %v, %v", name, len(got), fi, err)
		}
	}
	if after, _ := os.Stat(filepath.Join(to, "same")); !os.SameFile(before, after) {
		t.Error("the file that was the same was written again")
	}
	if fi, err := os.Lstat(filepath.Join(to, "sub")); err != nil || !fi.IsDir() {
		t.Errorf("the link: %v, %v", fi, err)
	}
}
