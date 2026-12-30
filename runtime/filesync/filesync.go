// Package filesync copies a thread's files between the agent plane and a sandbox that
// doesn't share its disk. The sandbox gets everything when it starts, and sends back what
// changed. Neither side trusts the other's archive: only directories and regular files are
// taken from it, and only below the folders that are synced.
package filesync

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Limits of one archive, unpacked. A sandbox pod's workspace holds 2 GiB.
const (
	MaxBytes   = 3 << 30
	MaxEntries = 500_000
)

// manifestName is the archive entry that lists what was deleted. It isn't below any
// synced folder, so no file can have its name.
const manifestName = "deleted.json"

const maxManifest = 64 << 20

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
// files are left out.
func (t Tree) walk(fn func(name, full string, fi fs.FileInfo) error) error {
	names := make([]string, 0, len(t))
	for name := range t {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, top := range names {
		root := t[top]
		err := filepath.Walk(root, func(full string, fi fs.FileInfo, err error) error {
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) { // else it was deleted meanwhile
					log.Printf("files: leaving out %s: %v", full, err)
				}
				if fi != nil && fi.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if full == root || (!fi.IsDir() && !fi.Mode().IsRegular()) {
				return nil
			}
			rel, err := filepath.Rel(root, full)
			if err != nil {
				return err
			}
			name := top + "/" + filepath.ToSlash(rel)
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
	})
	return st, err
}

// Changed reports whether Pack would send anything.
func (t Tree) Changed(since State) (bool, error) {
	now, err := t.State()
	return err == nil && !maps.Equal(now, since), err
}

// Pack writes an archive of what changed since the given state, or of everything if that
// is nil. It returns the state that the archive brings the other side to.
func (t Tree) Pack(w io.Writer, since State) (now State, err error) {
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	tw := tar.NewWriter(gz)
	now = State{}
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
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: fi.Size(), Mode: int64(filePerm(fi.Mode()))}); err != nil {
			return err
		}
		n, err := io.Copy(tw, io.LimitReader(src, fi.Size()))
		if err == nil && n < fi.Size() { // it shrank
			_, err = io.CopyN(tw, zeros{}, fi.Size()-n)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	var deleted []string
	for name := range since {
		if _, ok := now[name]; !ok {
			deleted = append(deleted, name)
		}
	}
	if len(deleted) > 0 {
		sort.Sort(sort.Reverse(sort.StringSlice(deleted))) // what a folder held comes before it
		b, err := json.Marshal(deleted)
		if err != nil {
			return nil, err
		}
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

type incomingFile struct{ name, tmp string }

// receive unpacks an archive into dirs, a new folder for each synced one.
func (t Tree) receive(r io.Reader, dirs map[string]string) (*incoming, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	in := &incoming{}
	tr := tar.NewReader(gz)
	left := int64(MaxBytes)
	for n := 0; ; n++ {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if n >= MaxEntries {
			return nil, fmt.Errorf("more than %d files", MaxEntries)
		}
		if left -= hdr.Size; left < 0 || hdr.Size < 0 {
			return nil, fmt.Errorf("more than %d GiB of files", MaxBytes>>30)
		}
		if hdr.Name == manifestName {
			if hdr.Size > maxManifest {
				return nil, errors.New("the list of deleted files is too long")
			}
			if err := json.NewDecoder(tr).Decode(&in.deleted); err != nil {
				return nil, fmt.Errorf("list of deleted files: %w", err)
			}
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
		top, _, err := t.split(hdr.Name)
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag == tar.TypeDir {
			in.folders = append(in.folders, path.Clean(hdr.Name))
			continue
		}
		tmp := filepath.Join(dirs[top], fmt.Sprint(n))
		f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm(fs.FileMode(hdr.Mode)))
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(f, tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err
		}
		in.files = append(in.files, incomingFile{path.Clean(hdr.Name), tmp})
	}
	// The checksum is after the last file.
	if _, err := io.Copy(io.Discard, gz); err != nil {
		return nil, err
	}
	return in, gz.Close()
}

// Unpack applies an archive to the tree. Nothing changes unless all of it arrived. keep, if
// set, says which deletions to ignore. It returns the names of the files it wrote.
//
// The archive is first unpacked in scratch, which must be on the same file system as the
// folders. If it is "", that happens inside the folders themselves, which no one else may
// be using then.
func (t Tree) Unpack(r io.Reader, scratch string, keep func(name string) bool) ([]string, error) {
	dirs := map[string]string{}
	for top, folder := range t {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			return nil, err
		}
		in := scratch
		if in == "" {
			in = folder
		}
		dir, err := os.MkdirTemp(in, ".incoming-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		dirs[top] = dir
	}
	in, err := t.receive(r, dirs)
	if err != nil {
		return nil, err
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
			return nil, err
		}
		roots[top] = root
	}
	for _, name := range in.deleted {
		if keep != nil && keep(name) {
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
			return nil, err
		}
	}
	for _, name := range in.folders {
		top, rel, _ := t.split(name)
		if err := makeFolder(roots[top], filepath.FromSlash(rel)); err != nil {
			return nil, err
		}
	}
	written := make([]string, 0, len(in.files))
	for _, f := range in.files {
		top, rel, _ := t.split(f.name)
		rel = filepath.FromSlash(rel)
		if err := makeFolder(roots[top], filepath.Dir(rel)); err != nil {
			return written, err
		}
		if fi, err := roots[top].Lstat(rel); err == nil && fi.IsDir() {
			if err := roots[top].RemoveAll(rel); err != nil {
				return written, err
			}
		}
		// makeFolder made sure that no folder on the way is a link.
		if err := os.Rename(f.tmp, filepath.Join(t[top], rel)); err != nil {
			return written, err
		}
		written = append(written, f.name)
	}
	return written, nil
}

// makeFolder creates a folder one step at a time. A file or link in the way is replaced.
func makeFolder(root *os.Root, rel string) error {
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
		if err == nil {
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
