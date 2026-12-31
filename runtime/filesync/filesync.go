// Package filesync copies a thread's files between the agent plane and a sandbox that
// doesn't share its disk. The sandbox gets everything when it starts, and sends back what
// changed. Neither side trusts the other's archive: only directories and regular files are
// taken from it, and only below the folders that are synced.
package filesync

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// What a thread can hold. They are variables for the tests.
var (
	MaxBytes int64 = 2 << 30
	// Headroom is how much more an archive can have. A thread can get over the limit through
	// uploads, and its next sandbox must load it to delete something.
	Headroom   int64 = 512 << 20
	MaxEntries       = 500_000
	// Names are kept in memory while an archive is unpacked, so they have a limit of their own.
	MaxNames = 64 << 20
)

// LeaveOut, if set, names what isn't synced: it is only on this side, and the other one keeps
// what it has of it.
var LeaveOut func(name string, fi fs.FileInfo) bool

const maxName = 4 << 10

// ErrTooBig is wrapped by the errors for a thread or archive that is over the limits.
var ErrTooBig = errors.New("too many files")

// manifestName is the archive entry that lists what was deleted, each name followed by a
// zero byte. It isn't below any synced folder, so no file can have its name.
const manifestName = "deleted"

// Tree is a set of folders that are synced, by the name each has in an archive.
type Tree map[string]string

// Stamp tells whether a file changed.
type Stamp struct {
	Size    int64
	Mode    fs.FileMode
	Mod     time.Time
	Changed int64 // the inode's change time, where there is one: it can't be set back
}

// State is what a tree held at some moment, by archive name. A folder's ends in a slash.
type State map[string]Stamp

func stampOf(fi fs.FileInfo) Stamp {
	if fi.IsDir() {
		return Stamp{Mode: fs.ModeDir} // only whether it is there matters
	}
	return Stamp{Size: fi.Size(), Mode: fi.Mode(), Mod: fi.ModTime(), Changed: changeTime(fi)}
}

// walk calls fn for every folder and regular file. What it can't read, links and special
// files are left out, and named to skipped if that is set. There fi is only set for a file
// that LeaveOut named.
func (t Tree) walk(fn func(name, full string, fi fs.FileInfo) error, skipped func(name string, fi fs.FileInfo)) error {
	names := make([]string, 0, len(t))
	for name := range t {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, top := range names {
		root := t[top]
		err := filepath.Walk(root, func(full string, fi fs.FileInfo, err error) error {
			rel, relErr := filepath.Rel(root, full)
			if relErr != nil {
				return relErr
			}
			name := path.Join(top, filepath.ToSlash(rel))
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) { // else it was deleted meanwhile
					log.Printf("files: leaving out %s: %v", full, err)
					if skipped != nil {
						skipped(name, nil)
					}
				}
				if fi != nil && fi.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if full == root {
				return nil
			}
			if !fi.IsDir() && !fi.Mode().IsRegular() {
				if skipped != nil {
					skipped(name, nil)
				}
				return nil
			}
			if LeaveOut != nil && LeaveOut(name, fi) {
				left := fi
				if fi.IsDir() {
					left = nil
				}
				if skipped != nil {
					skipped(name, left)
				}
				if fi.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if fi.IsDir() {
				name += "/"
			}
			return fn(name, full, fi)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// State reads what the tree holds now.
func (t Tree) State() (State, error) {
	st := State{}
	err := t.walk(func(name, _ string, fi fs.FileInfo) error {
		st[name] = stampOf(fi)
		return nil
	}, nil)
	return st, err
}

// outgrown reports whether the other side has an older version of a file that isn't synced
// now, because it got too large. That version has to go: it would pass for the current one.
func outgrown(name string, fi fs.FileInfo, since State) bool {
	was, ok := since[name]
	return ok && fi != nil && !stampOf(fi).SameContent(was)
}

// Changed reports whether Pack would send anything.
func (t Tree) Changed(since State) (bool, error) {
	seen, changed := 0, false
	skipped := map[string]bool{}
	err := t.walk(func(name, _ string, fi fs.FileInfo) error {
		if was, ok := since[name]; ok && was == stampOf(fi) {
			seen++
		} else {
			changed = true
		}
		return nil
	}, func(name string, fi fs.FileInfo) {
		skipped[name] = true
		changed = changed || outgrown(name, fi, since)
	})
	if err != nil || changed || seen == len(since) {
		return changed, err
	}
	// The others were deleted, or are there and not sent.
	for name := range since {
		if !within(name, skipped) {
			top, rel, err := t.split(name)
			if err != nil {
				continue
			}
			if _, err := os.Lstat(filepath.Join(t[top], filepath.FromSlash(rel))); err != nil {
				return true, nil
			}
		}
	}
	return false, nil
}

// within reports whether a name, or a folder that it is in, is in the set.
func within(name string, set map[string]bool) bool {
	for p := path.Clean(name); p != "."; p = path.Dir(p) {
		if set[p] {
			return true
		}
	}
	return false
}

// Stamp is the state of one name now. It is empty for what isn't there.
func (t Tree) Stamp(name string) Stamp {
	top, rel, err := t.split(name)
	if err != nil {
		return Stamp{}
	}
	fi, err := os.Lstat(filepath.Join(t[top], filepath.FromSlash(rel)))
	if err != nil || fi.IsDir() != strings.HasSuffix(name, "/") {
		return Stamp{}
	}
	return stampOf(fi)
}

// Pack writes an archive of what changed since the given state, or of everything if that
// is nil. It returns the state that the archive brings the other side to.
func (t Tree) Pack(w io.Writer, since State) (now State, err error) {
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	tw := tar.NewWriter(gz)
	now = State{}
	skipped := map[string]bool{}
	err = t.walk(func(name, full string, fi fs.FileInfo) error {
		if was, ok := since[name]; ok && was == stampOf(fi) {
			now[name] = was
			return nil
		}
		if fi.IsDir() {
			now[name] = stampOf(fi)
			return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: 0o755})
		}
		// Not through a link that was put there since the walk saw a file.
		src, err := os.OpenFile(full, os.O_RDONLY|noFollow, 0)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("files: leaving out %s: %v", full, err)
				if was, ok := since[name]; ok {
					now[name] = was // it is there: don't report it as deleted
				}
			}
			return nil
		}
		defer src.Close()
		if fi, err = src.Stat(); err != nil || !fi.Mode().IsRegular() {
			return err
		}
		// A change from here on makes the next stamp differ, so it is sent next time.
		now[name] = stampOf(fi)
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Name: name, Size: fi.Size(), Mode: int64(filePerm(fi.Mode())),
			ModTime: fi.ModTime(), Format: tar.FormatPAX, // with fractions of a second, for make
		}); err != nil {
			return err
		}
		n, err := io.Copy(tw, io.LimitReader(src, fi.Size()))
		if err == nil && n < fi.Size() { // it shrank
			_, err = io.CopyN(tw, zeros{}, fi.Size()-n)
		}
		return err
	}, func(name string, fi fs.FileInfo) { skipped[name] = !outgrown(name, fi, since) })
	if err != nil {
		return nil, err
	}
	var deleted []string
	for name, was := range since {
		if _, ok := now[name]; ok {
			continue
		}
		// Something is still there that isn't sent. The other side keeps what it has.
		if within(name, skipped) {
			now[name] = was
		} else {
			deleted = append(deleted, name)
		}
	}
	if len(deleted) > 0 {
		sort.Sort(sort.Reverse(sort.StringSlice(deleted))) // what a folder held comes before it
		b := []byte(strings.Join(deleted, "\x00") + "\x00")
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: manifestName, Size: int64(len(b)), Mode: 0o600}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(b); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return now, gz.Close()
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// filePerm keeps the one permission that matters to an agent: whether a file is a program.
func filePerm(m fs.FileMode) fs.FileMode {
	if m&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// split checks an archive name and returns the synced folder it is in and the path there.
func (t Tree) split(name string) (top, rel string, err error) {
	clean := path.Clean(name)
	// Archive names have slashes. A backslash separates folders on Windows only.
	if !filepath.IsLocal(filepath.FromSlash(clean)) || strings.ContainsRune(clean, '\x00') {
		return "", "", fmt.Errorf("invalid path %q", name)
	}
	for top := range t {
		if rel, ok := strings.CutPrefix(clean, top+"/"); ok {
			return top, rel, nil
		}
	}
	return "", "", fmt.Errorf("path %q is not in a synced folder", name)
}

// incoming is an archive that arrived whole and waits to be put in place.
type incoming struct {
	folders []string
	files   []incomingFile
	deleted []string
}

type incomingFile struct {
	name string
	tmp  string // empty if the file that is there has the same content
	perm fs.FileMode
	size int64
	mod  time.Time
}

// limited fails once more than left bytes were read.
type limited struct {
	r    io.Reader
	left int64
}

func (l *limited) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if l.left -= int64(n); l.left < 0 {
		return 0, fmt.Errorf("%w: the archive is too long", ErrTooBig)
	}
	return n, err
}

// receive unpacks an archive into dirs, a new folder for each synced one. With reuse, files
// that the tree has already aren't unpacked: there may be no room for them twice.
func (t Tree) receive(r io.Reader, dirs map[string]string, reuse bool) (*incoming, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	in := &incoming{}
	// Headers take room too, and can be made to take a lot.
	tr := tar.NewReader(&limited{r: gz, left: MaxBytes + Headroom + 1<<30})
	left, names := MaxBytes+Headroom, 0
	for n := 0; ; n++ {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if n >= MaxEntries {
			return nil, fmt.Errorf("%w: more than %d", ErrTooBig, MaxEntries)
		}
		if left -= hdr.Size; left < 0 || hdr.Size < 0 {
			return nil, fmt.Errorf("%w: more than %d MiB", ErrTooBig, (MaxBytes+Headroom)>>20)
		}
		if hdr.Name == manifestName {
			if names += int(min(hdr.Size, int64(MaxNames))); names >= MaxNames {
				return nil, fmt.Errorf("%w: the names of the deleted ones are too long", ErrTooBig)
			}
			b, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			if bytes.Count(b, []byte{0}) > MaxEntries {
				return nil, fmt.Errorf("%w: more than %d deleted", ErrTooBig, MaxEntries)
			}
			in.deleted = strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
			for _, name := range in.deleted {
				if _, _, err := t.split(name); err != nil {
					return nil, err
				}
			}
			continue
		}
		if hdr.Typeflag != tar.TypeDir && hdr.Typeflag != tar.TypeReg {
			continue
		}
		if len(hdr.Name) > maxName {
			return nil, fmt.Errorf("a file's path is longer than %d bytes", maxName)
		}
		if names += len(hdr.Name); names > MaxNames {
			return nil, fmt.Errorf("%w: their names are too long", ErrTooBig)
		}
		top, _, err := t.split(hdr.Name)
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag == tar.TypeDir {
			in.folders = append(in.folders, path.Clean(hdr.Name))
			continue
		}
		file := incomingFile{path.Clean(hdr.Name), filepath.Join(dirs[top], fmt.Sprint(n)), filePerm(fs.FileMode(hdr.Mode)), hdr.Size, hdr.ModTime}
		var old *os.File
		if reuse {
			old = t.openSized(file.name, file.size)
		}
		same, err := unpackFile(tr, file, old)
		if old != nil {
			old.Close()
		}
		if err != nil {
			return nil, err
		}
		if same {
			file.tmp = ""
		} else if !hdr.ModTime.IsZero() {
			_ = os.Chtimes(file.tmp, time.Time{}, hdr.ModTime)
		}
		in.files = append(in.files, file)
	}
	// The checksum is after the last file.
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return nil, err
	}
	return in, gz.Close()
}

// openSized opens a file of the tree if it has that size and no link leads to it.
func (t Tree) openSized(name string, size int64) *os.File {
	top, rel, _ := t.split(name)
	full := t[top]
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		full = filepath.Join(full, part)
		if fi, err := os.Lstat(full); err != nil || !fi.IsDir() {
			return nil
		}
	}
	full = filepath.Join(full, parts[len(parts)-1])
	if fi, err := os.Lstat(full); err != nil || !fi.Mode().IsRegular() || fi.Size() != size {
		return nil
	}
	f, err := os.OpenFile(full, os.O_RDONLY|noFollow, 0)
	if err != nil {
		return nil
	}
	return f
}

// unpackFile writes a file to its temporary name, unless old, if set, holds the same.
func unpackFile(r io.Reader, file incomingFile, old *os.File) (same bool, err error) {
	var begin []byte // read, and not the same as in old
	var equal int64
	if old != nil {
		p, q := make([]byte, 64<<10), make([]byte, 64<<10)
		for {
			n, err := io.ReadFull(r, p)
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return false, err
			}
			if m, _ := io.ReadFull(old, q[:n]); m < n || !bytes.Equal(p[:n], q[:n]) {
				begin = p[:n]
				break
			}
			equal += int64(n)
			if equal == file.size {
				return true, nil
			}
			if err != nil { // the archive was cut off
				return false, io.ErrUnexpectedEOF
			}
		}
	}
	f, err := os.OpenFile(file.tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, file.perm)
	if err != nil {
		return false, err
	}
	if equal > 0 {
		_, err = io.Copy(f, io.NewSectionReader(old, 0, equal))
	}
	if err == nil {
		_, err = f.Write(begin)
	}
	if err == nil {
		_, err = io.Copy(f, r)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return false, err
}

// Unpack applies an archive to the tree. Nothing changes unless all of it arrived and the
// tree stays within the limits. It returns the names of what is now as the sender has it,
// and what the sender has where this side's version of a file kept the name.
//
// changed, if set, says that something here isn't what the archive's sender had. It isn't
// deleted then, and of two versions of a file the newer one keeps the name and the other
// one stays beside it, under OlderName.
//
// The archive is first unpacked in scratch, which must be on the same file system as the
// folders. If it is "", that happens inside the folders themselves, which no one else may
// be using then.
func (t Tree) Unpack(r io.Reader, scratch string, changed func(name string) bool) (written []string, other State, err error) {
	dirs := map[string]string{}
	for top, folder := range t {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			return nil, nil, err
		}
		in := scratch
		if in == "" {
			in = folder
		}
		dir, err := os.MkdirTemp(in, ".incoming-")
		if err != nil {
			return nil, nil, err
		}
		defer os.RemoveAll(dir)
		dirs[top] = dir
	}
	in, err := t.receive(r, dirs, scratch == "")
	if err != nil {
		return nil, nil, err
	}
	if err := t.checkLimits(in, changed); err != nil {
		return nil, nil, err
	}
	roots := map[string]*os.Root{}
	defer func() {
		for _, r := range roots {
			r.Close()
		}
	}()
	for top, folder := range t {
		root, err := os.OpenRoot(folder)
		if err != nil {
			return nil, nil, err
		}
		roots[top] = root
	}
	for _, name := range in.deleted {
		if changed != nil && changed(name) {
			continue
		}
		top, rel, _ := t.split(name)
		rel = filepath.FromSlash(rel)
		fi, err := roots[top].Lstat(rel)
		if err != nil || fi.IsDir() != strings.HasSuffix(name, "/") {
			continue
		}
		// A folder that still holds something stays.
		if err := roots[top].Remove(rel); err != nil && !fi.IsDir() {
			return nil, nil, err
		}
	}
	arriving := make(map[string]bool, len(in.folders)+len(in.files))
	for _, name := range in.folders {
		arriving[name] = true
	}
	for _, f := range in.files {
		arriving[f.name] = true
	}
	// free finds an unused name for the older version of something.
	free := func(name string) string {
		for n := 1; ; n++ {
			older := OlderName(name, n)
			top, rel, _ := t.split(older)
			if _, err := roots[top].Lstat(filepath.FromSlash(rel)); err != nil && !arriving[older] {
				return older
			}
		}
	}
	written, other = make([]string, 0, len(in.folders)+len(in.files)), State{}
	for _, name := range in.folders {
		top, rel, _ := t.split(name)
		if err := makeFolder(roots[top], filepath.FromSlash(rel), t.setAside(top, free)); err == nil {
			written = append(written, name+"/")
		} else if !tooLong(name, err) {
			return nil, nil, err
		}
	}
	for _, f := range in.files {
		name := f.name
		if f.tmp == "" {
			top, rel, _ := t.split(name)
			full := filepath.Join(t[top], filepath.FromSlash(rel))
			if fi, err := os.Lstat(full); err == nil && filePerm(fi.Mode()) != f.perm {
				_ = os.Chmod(full, f.perm)
			}
			if !f.mod.IsZero() {
				_ = os.Chtimes(full, time.Time{}, f.mod)
			}
			written = append(written, name)
			continue
		}
		if changed != nil && changed(name) {
			if name, err = t.keepBoth(roots, f, free); err != nil {
				return written, other, err
			}
			if name != f.name {
				other[f.name] = Stamp{Size: f.size, Mode: f.perm, Mod: f.mod}
			}
			if name == "" {
				continue // this version is there already
			}
		}
		if err := t.place(roots, name, f.tmp, free); err == nil {
			if name == f.name {
				written = append(written, name)
			}
		} else if !tooLong(name, err) {
			return written, other, err
		}
	}
	return written, other, nil
}

// tooLong reports an error about one name, which mustn't keep the other files from being
// saved: this disk's limits can be lower than the sender's.
func tooLong(name string, err error) bool {
	if !errors.Is(err, syscall.ENAMETOOLONG) {
		return false
	}
	log.Printf("files: leaving out %.200s: %v", name, syscall.ENAMETOOLONG)
	return true
}

// checkLimits refuses an archive after which the tree would be over the limits. The next
// sandbox couldn't load it.
func (t Tree) checkLimits(in *incoming, changed func(name string) bool) error {
	sizes := map[string]int64{}
	var before int64
	err := t.walk(func(name, _ string, fi fs.FileInfo) error {
		sizes[name] = 0
		if !fi.IsDir() {
			sizes[name] = fi.Size()
			before += fi.Size()
		}
		return nil
	}, nil)
	if err != nil {
		return err
	}
	for _, name := range in.deleted {
		if changed == nil || !changed(name) {
			delete(sizes, name)
		}
	}
	for _, name := range in.folders {
		sizes[name+"/"] = 0
	}
	for _, f := range in.files {
		if changed != nil && f.tmp != "" && changed(f.name) && !t.has(f) {
			sizes[f.name+"\x00"] = f.size // both are kept
		} else {
			sizes[f.name] = f.size
		}
	}
	var total int64
	names := 0
	for name, n := range sizes {
		total += n
		names += len(name) + 8 // for a longer name of an older version
	}
	if names > MaxNames {
		return fmt.Errorf("%w: their names are too long", ErrTooBig)
	}
	// If the thread was over the limit already, this must not be a reason to refuse deletions.
	if total > max(MaxBytes, before) || len(sizes) > MaxEntries {
		return fmt.Errorf("%w: a thread can keep %d MiB in %d files, and this would be %d MiB in %d",
			ErrTooBig, MaxBytes>>20, MaxEntries, total>>20, len(sizes))
	}
	return nil
}

// OlderName is where the older of two versions of a file is kept: notes.older.txt, or
// notes.older-2.txt if that name is taken.
func OlderName(name string, n int) string {
	ext := path.Ext(name)
	if ext == path.Base(name) {
		ext = "" // .env
	}
	mark := ".older"
	if n > 1 {
		mark = fmt.Sprintf(".older-%d", n)
	}
	return strings.TrimSuffix(name, ext) + mark + ext
}

// keepBoth returns the name for a file that also changed here, and moves this side's
// version away if it is the older one. The name is empty if both versions are here.
func (t Tree) keepBoth(roots map[string]*os.Root, f incomingFile, free func(string) string) (string, error) {
	top, rel, _ := t.split(f.name)
	rel = filepath.FromSlash(rel)
	fi, err := roots[top].Lstat(rel)
	if err != nil || !fi.Mode().IsRegular() {
		return f.name, nil
	}
	full := filepath.Join(t[top], rel)
	if fi.Size() == f.size && sameContent(full, f.tmp) {
		return f.name, nil
	}
	if fi.ModTime().After(f.mod) {
		older := free(f.name)
		// The sandbox may have sent it before, and not got the answer.
		for n := 1; OlderName(f.name, n) != older; n++ {
			if _, rel, _ := t.split(OlderName(f.name, n)); sameContent(filepath.Join(t[top], filepath.FromSlash(rel)), f.tmp) {
				return "", nil
			}
		}
		return older, nil
	}
	if err := t.setAside(top, free)(rel); err != nil && !tooLong(f.name, err) {
		return "", err
	}
	return f.name, nil
}

// setAside returns a function that moves something in a synced folder to a free name.
func (t Tree) setAside(top string, free func(string) string) func(rel string) error {
	return func(rel string) error {
		_, to, _ := t.split(free(top + "/" + filepath.ToSlash(rel)))
		return os.Rename(filepath.Join(t[top], rel), filepath.Join(t[top], filepath.FromSlash(to)))
	}
}

// has reports whether a file that arrived is in the tree already.
func (t Tree) has(f incomingFile) bool {
	top, rel, _ := t.split(f.name)
	full := filepath.Join(t[top], filepath.FromSlash(rel))
	fi, err := os.Lstat(full)
	return err == nil && fi.Size() == f.size && sameContent(full, f.tmp)
}

func sameContent(a, b string) bool {
	if fi, err := os.Lstat(a); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	x, err := os.OpenFile(a, os.O_RDONLY|noFollow, 0)
	if err != nil {
		return false
	}
	defer x.Close()
	y, err := os.Open(b)
	if err != nil {
		return false
	}
	defer y.Close()
	p, q := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		n, err := io.ReadFull(x, p)
		m, _ := io.ReadFull(y, q)
		if n != m || !bytes.Equal(p[:n], q[:m]) {
			return false
		}
		if err != nil {
			return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		}
	}
}

// place moves a file on the same disk to its name in the tree. A folder there holds
// something that the sender didn't know of, else it would have been deleted before.
func (t Tree) place(roots map[string]*os.Root, name, from string, free func(string) string) error {
	top, rel, _ := t.split(name)
	rel = filepath.FromSlash(rel)
	aside := t.setAside(top, free)
	if err := makeFolder(roots[top], filepath.Dir(rel), aside); err != nil {
		return err
	}
	if fi, err := roots[top].Lstat(rel); err == nil && fi.IsDir() {
		if err := aside(rel); err != nil {
			return err
		}
	}
	// makeFolder made sure that no folder on the way is a link.
	return os.Rename(from, filepath.Join(t[top], rel))
}

// Put writes a file in a folder that an agent can change. Links in the way are replaced.
func Put(folder, rel string, data []byte) error {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := makeFolder(root, filepath.Dir(rel), root.Remove); err != nil {
		return err
	}
	if fi, err := root.Lstat(rel); err == nil && !fi.Mode().IsRegular() {
		if err := root.RemoveAll(rel); err != nil {
			return err
		}
	}
	return root.WriteFile(rel, data, 0o644)
}

// makeFolder creates a folder one step at a time. A link in the way is replaced,
// and a file handed to aside.
func makeFolder(root *os.Root, rel string, aside func(rel string) error) error {
	if rel == "." {
		return nil
	}
	cur := ""
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, part)
		fi, err := root.Lstat(cur)
		if err == nil && fi.IsDir() {
			continue
		}
		if err == nil && fi.Mode().IsRegular() {
			err = aside(cur)
		} else if err == nil {
			err = root.Remove(cur)
		} else if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
		if err == nil {
			err = root.Mkdir(cur, 0o755)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
