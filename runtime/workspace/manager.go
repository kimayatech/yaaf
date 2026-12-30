package workspace

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/kimayatech/yaaf/runtime/filesync"
	"github.com/kimayatech/yaaf/spec"
)

// Manager manages isolated per-thread workspace filesystems, native harness
// state directories, and compressed object-storage snapshots (Local, S3, GCS, MinIO).
type Manager struct {
	baseDir string
	objects ObjectStore
}

func NewManager(baseDir string) (*Manager, error) {
	return NewManagerWithStore(baseDir, nil)
}

func NewManagerWithStore(baseDir string, obj ObjectStore) (*Manager, error) {
	if err := os.MkdirAll(filepath.Join(baseDir, "workspaces"), 0o755); err != nil {
		return nil, err
	}
	if obj == nil {
		local, err := NewLocalObjectStore(filepath.Join(baseDir, "snapshots"))
		if err != nil {
			return nil, err
		}
		obj = local
	}
	return &Manager{baseDir: baseDir, objects: obj}, nil
}

// WorkspaceDir returns the jailed files directory for a thread.
func (m *Manager) WorkspaceDir(threadID string) string {
	return filepath.Join(m.baseDir, "workspaces", sanitizeID(threadID), "files")
}

// NativeStatePath returns the path where a specific native harness stores its session state.
func (m *Manager) NativeStatePath(threadID, harness string) string {
	return filepath.Join(m.baseDir, "workspaces", sanitizeID(threadID), "native", sanitizeID(harness), "session.json")
}

// HarnessHomeDir creates and returns the HOME a harness worker uses for this
// thread on the process driver. It sits beside the native state, outside the
// agent's workspace (so file tools cannot plant settings there), and is
// snapshotted with the thread so native sessions can resume.
func (m *Manager) HarnessHomeDir(threadID, harness string) (string, error) {
	dir := filepath.Join(m.baseDir, "workspaces", sanitizeID(threadID), "native", sanitizeID(harness), "home")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("mkdir harness home: %w", err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return abs, nil
}

// SyncTree is what a sandbox with a disk of its own gets of a thread and sends back: the
// workspace files, and the harness's session state and HOME.
func (m *Manager) SyncTree(threadID, harness string) (tree filesync.Tree, scratch string) {
	return filesync.Tree{
		"files":  m.WorkspaceDir(threadID),
		"native": filepath.Dir(m.NativeStatePath(threadID, harness)),
	}, filepath.Join(m.baseDir, "incoming")
}

// Prepare ensures the workspace and native state dirs exist, restores from snapshot if needed,
// and materializes any inline SKILL.md bundles into .yaaf/skills/<name>/SKILL.md.
func (m *Manager) Prepare(threadID, harness string, skills []spec.SkillRef) (workspaceDir string, nativeStatePath string, err error) {
	workspaceDir = m.WorkspaceDir(threadID)
	nativeStatePath = m.NativeStatePath(threadID, harness)

	if err := m.catchUp(threadID); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(workspaceDir, 0o755); err != nil {
		return "", "", fmt.Errorf("mkdir workspace: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(nativeStatePath), 0o755); err != nil {
		return "", "", fmt.Errorf("mkdir native state: %w", err)
	}

	// Materialize SKILL.md bundles so workspace-centric harnesses discover them natively.
	for _, sk := range skills {
		if sk.Name == "" || sk.Content == "" {
			continue
		}
		skillDir := filepath.Join(workspaceDir, ".yaaf", "skills", sanitizeID(sk.Name))
		if err := os.MkdirAll(skillDir, 0o755); err != nil {
			return "", "", err
		}
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(sk.Content), 0o644); err != nil {
			return "", "", err
		}
	}

	return workspaceDir, nativeStatePath, nil
}

// Snapshot archives the thread's directory and uploads it to the ObjectStore:
// the workspace files, and for each harness its native session state and the
// per-thread HOME the worker ran with (HarnessHomeDir; for Claude Code that is
// its config dir with session transcripts), so a thread resumes with them.
//
// Only directories and regular files are archived. Symlinks (which an agent
// can create in its workspace) are skipped and logged, never followed: a link
// to a host file would otherwise copy that file into the snapshot. Other
// special files (sockets, devices, FIFOs) are skipped too.
func (m *Manager) Snapshot(threadID string) (string, error) {
	threadRoot := filepath.Join(m.baseDir, "workspaces", sanitizeID(threadID))
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	// filepath.Walk reports entries with Lstat and does not descend into
	// symlinked directories.
	err := filepath.Walk(threadRoot, func(path string, info os.FileInfo, walkErr error) error {
		if errors.Is(walkErr, os.ErrPermission) {
			// Made by a container that ran as another user.
			log.Printf("workspace snapshot %s: skipping %v", sanitizeID(threadID), walkErr)
			if info != nil && info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(threadRoot, path)
		if err != nil || rel == "." {
			return err
		}
		mode := info.Mode()
		if mode&os.ModeSymlink != 0 {
			log.Printf("workspace snapshot %s: skipping symlink %s", sanitizeID(threadID), filepath.ToSlash(rel))
			return nil
		}
		if !mode.IsDir() && !mode.IsRegular() {
			log.Printf("workspace snapshot %s: skipping special file %s", sanitizeID(threadID), filepath.ToSlash(rel))
			return nil
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			return tw.WriteHeader(hdr)
		}
		// Open without following a link swapped in since the walk saw a file.
		src, err := os.OpenFile(path, os.O_RDONLY|oNoFollow, 0)
		if err != nil {
			log.Printf("workspace snapshot %s: skipping %s: %v", sanitizeID(threadID), filepath.ToSlash(rel), err)
			return nil
		}
		defer src.Close()
		st, err := src.Stat()
		if err != nil {
			return err
		}
		if !st.Mode().IsRegular() {
			return nil
		}
		hdr.Size = st.Size()
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		// Copy exactly the size in the header, even if the file grows meanwhile.
		n, err := io.Copy(tw, io.LimitReader(src, hdr.Size))
		if err != nil {
			return err
		}
		if n < hdr.Size {
			// The file shrank; pad so the archive stays well formed.
			_, err = io.CopyN(tw, zeroReader{}, hdr.Size-n)
		}
		return err
	})
	if err != nil {
		return "", err
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}

	key := sanitizeID(threadID) + ".tar.gz"
	ref, err := m.objects.PutObject(context.Background(), key, buf.Bytes())
	if err == nil {
		m.markSnapshot(threadID, buf.Bytes())
	}
	return ref, err
}

// objectHasher is an ObjectStore that can tell an object's SHA-256 (in hex) without
// sending all of it.
type objectHasher interface {
	ObjectHash(ctx context.Context, key string) (string, error)
}

// Shared reports whether other processes use the same snapshots.
func (m *Manager) Shared() bool {
	_, local := m.objects.(*LocalObjectStore)
	return !local
}

// CatchUp gets the thread's latest files from a shared store. Nothing else may use the
// thread's directory meanwhile.
func (m *Manager) CatchUp(threadID string) error { return m.catchUp(threadID) }

// catchUp brings the thread's directory up to its latest snapshot. When the store is
// shared, the previous turn may have run on another instance, and this one's copy is
// then out of date.
func (m *Manager) catchUp(threadID string) error {
	root := filepath.Join(m.baseDir, "workspaces", sanitizeID(threadID))
	_, statErr := os.Stat(m.WorkspaceDir(threadID))
	if !m.Shared() {
		if os.IsNotExist(statErr) {
			_ = m.Restore(threadID)
		}
		return nil
	}
	key := sanitizeID(threadID) + ".tar.gz"
	mark, _ := os.ReadFile(m.snapshotMark(threadID))
	if h, ok := m.objects.(objectHasher); ok && statErr == nil && len(mark) > 0 {
		if hash, err := h.ObjectHash(context.Background(), key); err == nil && hash == string(mark) {
			return nil
		}
	}
	raw, err := m.objects.GetObject(context.Background(), key)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			// Working on old or missing files would then overwrite the good snapshot.
			return fmt.Errorf("load the thread's files: %w", err)
		}
		return nil
	}
	if statErr == nil && string(mark) == snapshotHash(raw) {
		return nil
	}
	if err := os.RemoveAll(root); err != nil {
		return err
	}
	if err := m.unpack(threadID, raw); err != nil {
		_ = os.RemoveAll(root)
		return fmt.Errorf("restore the thread's files: %w", err)
	}
	m.markSnapshot(threadID, raw)
	return nil
}

// Delete removes a thread's files for good: its snapshot and this machine's copy.
// Nothing else may use the thread meanwhile.
func (m *Manager) Delete(ctx context.Context, threadID string) error {
	if err := m.objects.DeleteObject(ctx, sanitizeID(threadID)+".tar.gz"); err != nil {
		return fmt.Errorf("delete the thread's snapshot: %w", err)
	}
	return m.DropCopy(threadID)
}

// DropCopy removes this machine's copy of a thread's files.
func (m *Manager) DropCopy(threadID string) error {
	if err := os.RemoveAll(filepath.Join(m.baseDir, "workspaces", sanitizeID(threadID))); err != nil {
		return err
	}
	if err := os.Remove(m.snapshotMark(threadID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Copies lists the threads whose files are on this machine.
func (m *Manager) Copies() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(m.baseDir, "workspaces"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// snapshotMark is the file that names the snapshot the thread's directory is based on.
func (m *Manager) snapshotMark(threadID string) string {
	return filepath.Join(m.baseDir, "workspaces", sanitizeID(threadID)+".snapshot")
}

func (m *Manager) markSnapshot(threadID string, raw []byte) {
	if err := os.WriteFile(m.snapshotMark(threadID), []byte(snapshotHash(raw)), 0o600); err != nil {
		log.Printf("workspace snapshot %s: %v", sanitizeID(threadID), err)
	}
}

func snapshotHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0
	}
	return len(p), nil
}

// Restore downloads a previously saved snapshot from ObjectStore into the
// thread directory. Only directories and regular files are restored, and
// never through a symlink already on disk.
func (m *Manager) Restore(threadID string) error {
	key := sanitizeID(threadID) + ".tar.gz"
	raw, err := m.objects.GetObject(context.Background(), key)
	if err != nil {
		return err
	}
	return m.unpack(threadID, raw)
}

func (m *Manager) unpack(threadID string, raw []byte) error {
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	threadRoot := filepath.Clean(filepath.Join(m.baseDir, "workspaces", sanitizeID(threadID)))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		target := filepath.Clean(filepath.Join(threadRoot, filepath.FromSlash(hdr.Name)))
		if target == threadRoot || !strings.HasPrefix(target, threadRoot+string(os.PathSeparator)) {
			return fmt.Errorf("invalid archive path %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeReg:
		default:
			log.Printf("workspace restore %s: skipping non-regular entry %s", sanitizeID(threadID), hdr.Name)
			continue
		}
		if err := mkdirNoSymlinks(threadRoot, filepath.Dir(target)); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeDir {
			if err := mkdirNoSymlinks(threadRoot, target); err != nil {
				return err
			}
			continue
		}
		if fi, err := os.Lstat(target); err == nil && !fi.Mode().IsRegular() {
			if err := os.RemoveAll(target); err != nil {
				return err
			}
		}
		dst, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|oNoFollow, 0o644)
		if err != nil {
			return err
		}
		if hdr.Mode&0o111 != 0 {
			_ = dst.Chmod(0o755) // a program the agent made
		}
		if _, err := io.Copy(dst, tr); err != nil {
			dst.Close()
			return err
		}
		dst.Close()
	}
	return nil
}

// mkdirNoSymlinks creates dir (inside root) one component at a time and fails
// if any existing component below root is a symlink.
func mkdirNoSymlinks(root, dir string) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	cur := root
	if rel == "." {
		return nil
	}
	for _, part := range strings.Split(rel, string(os.PathSeparator)) {
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		switch {
		case os.IsNotExist(err):
			if err := os.Mkdir(cur, 0o755); err != nil && !os.IsExist(err) {
				return err
			}
		case err != nil:
			return err
		case fi.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("restore: %s is a symlink", cur)
		case !fi.IsDir():
			return fmt.Errorf("restore: %s is not a directory", cur)
		}
	}
	return nil
}

// SafePath resolves a relative path inside workspaceDir, preventing directory traversal.
func SafePath(workspaceDir, relPath string) (string, error) {
	cleaned := filepath.Clean(relPath)
	if filepath.IsAbs(cleaned) || strings.HasPrefix(cleaned, "..") {
		return "", fmt.Errorf("path %q escapes workspace", relPath)
	}
	full := filepath.Join(workspaceDir, cleaned)
	absRoot, err := filepath.Abs(workspaceDir)
	if err != nil {
		return "", err
	}
	absFull, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	if absFull != absRoot && !strings.HasPrefix(absFull, absRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("path %q escapes workspace", relPath)
	}
	return absFull, nil
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}
