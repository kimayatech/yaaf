package persist

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// File keeps state as one JSON file per (kind, id) under dir/state and the ledgers as
// JSON-lines files, so a single-node control plane keeps sign-ins, keys, history and
// the audit log across restarts. It is not meant to be shared by several replicas;
// use Postgres for that.
type File struct {
	dir string
	mu  sync.Mutex
}

var _ enterprise.Persistence = (*File)(nil)
var _ enterprise.StateCreator = (*File)(nil)
var _ enterprise.LedgerPurger = (*File)(nil)

// NewFile creates the directories it needs under dir.
func NewFile(dir string) (*File, error) {
	if err := os.MkdirAll(filepath.Join(dir, "state"), 0o700); err != nil {
		return nil, err
	}
	return &File{dir: dir}, nil
}

func (f *File) statePath(kind, id string) string {
	// Escape so ids can't climb out of the directory.
	return filepath.Join(f.dir, "state", url.PathEscape(kind), url.PathEscape(id)+".json")
}

func (f *File) CreateState(kind, id string, data []byte) (bool, error) {
	if id == "" {
		return false, errors.New("persist: empty id")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.statePath(kind, id)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return false, err
	}
	fh, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	_, werr := fh.Write(data)
	cerr := fh.Close()
	if werr != nil {
		_ = os.Remove(p)
		return false, werr
	}
	if cerr != nil {
		_ = os.Remove(p)
		return false, cerr
	}
	return true, nil
}

func (f *File) SaveState(kind, id string, data []byte) error {
	if id == "" {
		return errors.New("persist: empty id")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.statePath(kind, id)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (f *File) ReplaceState(kind, id string, old, data []byte) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.statePath(kind, id)
	cur, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !bytes.Equal(cur, old)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, p); err != nil {
		return false, err
	}
	return true, nil
}

func (f *File) DeleteState(kind, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := os.Remove(f.statePath(kind, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (f *File) TakeState(kind, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := os.Remove(f.statePath(kind, id))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (f *File) GetState(kind, id string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := os.ReadFile(f.statePath(kind, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return b, true, nil
}

func (f *File) ListState(kind string) (map[string][]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := filepath.Join(f.dir, "state", url.PathEscape(kind))
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string][]byte{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || filepath.Ext(name) != ".json" {
			continue
		}
		id, err := url.PathUnescape(name[:len(name)-len(".json")])
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		out[id] = b
	}
	return out, nil
}

func (f *File) appendLine(name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fh, err := os.OpenFile(filepath.Join(f.dir, name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer fh.Close()
	_, err = fmt.Fprintf(fh, "%s\n", b)
	return err
}

func (f *File) AppendAudit(e enterprise.AuditEntry) error  { return f.appendLine("audit.jsonl", e) }
func (f *File) AppendUsage(u enterprise.UsageRecord) error { return f.appendLine("usage.jsonl", u) }

// PurgeLedger rewrites the ledgers without the entries.
func (f *File) PurgeLedger(orgID string, tenants, resources []string) error {
	if err := dropLines(f, "audit.jsonl", func(e enterprise.AuditEntry) bool { return e.BelongsTo(tenants, resources) }); err != nil {
		return err
	}
	return dropLines(f, "usage.jsonl", func(u enterprise.UsageRecord) bool { return u.BelongsTo(orgID, tenants) })
}

func dropLines[T any](f *File, name string, drop func(T) bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := filepath.Join(f.dir, name)
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	kept := make([]byte, 0, len(b))
	for _, line := range bytes.SplitAfter(b, []byte("\n")) {
		var v T
		if len(line) == 0 || (json.Unmarshal(line, &v) == nil && drop(v)) {
			continue
		}
		kept = append(kept, line...)
	}
	if len(kept) == len(b) {
		return nil
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, kept, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readLines[T any](f *File, name string, since time.Time, limit int, ts func(T) time.Time) ([]T, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fh, err := os.Open(filepath.Join(f.dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	var out []T
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var v T
		if json.Unmarshal(sc.Bytes(), &v) != nil {
			continue // a torn last line after a crash
		}
		if ts(v).Before(since) {
			continue
		}
		out = append(out, v)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func (f *File) LoadAudit(since time.Time, limit int) ([]enterprise.AuditEntry, error) {
	return readLines(f, "audit.jsonl", since, limit, func(e enterprise.AuditEntry) time.Time { return e.Timestamp })
}

func (f *File) LoadUsage(since time.Time, limit int) ([]enterprise.UsageRecord, error) {
	return readLines(f, "usage.jsonl", since, limit, func(u enterprise.UsageRecord) time.Time { return u.Timestamp })
}
