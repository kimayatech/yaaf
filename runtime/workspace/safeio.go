package workspace

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// checkNoSymlinkParents fails if any existing directory between root and the
// parent of full is a symlink. full must already be confined by SafePath.
func checkNoSymlinkParents(root, full string) error {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absRoot, filepath.Dir(full))
	if err != nil || rel == "." {
		return err
	}
	cur := absRoot
	for _, part := range strings.Split(rel, string(os.PathSeparator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("path component %q is a symlink", part)
		}
	}
	return nil
}

// ReadFileNoSymlinks reads relPath inside root, refusing symlinks anywhere in
// the path and anything that is not a regular file. Agents can create symlinks
// in their workspace, so a plain os.ReadFile could read host files.
func ReadFileNoSymlinks(root, relPath string, maxBytes int64) ([]byte, error) {
	full, err := SafePath(root, relPath)
	if err != nil {
		return nil, err
	}
	if err := checkNoSymlinkParents(root, full); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(full)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", relPath)
	}
	f, err := os.OpenFile(full, os.O_RDONLY|oNoFollow, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if maxBytes > 0 {
		return io.ReadAll(io.LimitReader(f, maxBytes))
	}
	return io.ReadAll(f)
}

// WriteFileNoSymlinks writes data to relPath inside root, creating parent
// directories, and refuses to write through any symlink.
func WriteFileNoSymlinks(root, relPath string, data []byte) error {
	full, err := SafePath(root, relPath)
	if err != nil {
		return err
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if err := mkdirNoSymlinks(absRoot, filepath.Dir(full)); err != nil {
		return err
	}
	if fi, err := os.Lstat(full); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("%q exists and is not a regular file", relPath)
	}
	f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|oNoFollow, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
