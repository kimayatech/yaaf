package knowledge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// Local is an Index for a server without Postgres. It keeps the documents in memory, and as
// files in Dir if that is set.
type Local struct {
	dir  string
	mu   sync.RWMutex
	docs map[string]localDocument
}

type localDocument struct {
	Document
	passages []passage
}

// localFile is a document with the field that the API leaves out.
type localFile struct {
	Document
	Hash     string `json:"hash"`
	FileHash string `json:"fileHash,omitempty"`
}

func NewLocal(dir string) (*Local, error) {
	l := &Local{dir: dir, docs: map[string]localDocument{}}
	if dir == "" {
		return l, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(dir, "doc_*.json"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var d localFile
		if err := json.Unmarshal(b, &d); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		d.Document.Hash, d.Document.FileHash = d.Hash, d.FileHash
		l.docs[d.ID] = localDocument{d.Document, passages(d.Document)}
	}
	return l, nil
}

func (l *Local) file(id string) string { return filepath.Join(l.dir, id+".json") }

func (l *Local) Put(_ context.Context, d Document) error {
	cut := passages(d)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.dir != "" {
		b, err := json.Marshal(localFile{d, d.Hash, d.FileHash})
		if err != nil {
			return err
		}
		tmp := l.file(d.ID) + ".tmp"
		if err := os.WriteFile(tmp, b, 0o600); err != nil {
			return err
		}
		if err := os.Rename(tmp, l.file(d.ID)); err != nil {
			return err
		}
	}
	l.docs[d.ID] = localDocument{d, cut}
	return nil
}

func (l *Local) Get(_ context.Context, id string) (Document, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	d, ok := l.docs[id]
	if !ok {
		return Document{}, ErrNotFound
	}
	return d.Document, nil
}

func (l *Local) List(_ context.Context, source, after string, limit int) ([]Document, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := []Document{}
	for _, d := range l.docs {
		if d.SourceID == source && d.Name > after {
			doc := d.Document
			doc.Text = ""
			out = append(out, doc)
		}
	}
	slices.SortFunc(out, func(a, b Document) int { return strings.Compare(a.Name, b.Name) })
	return out[:min(limit, len(out))], nil
}

func (l *Local) drop(which func(Document) bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, d := range l.docs {
		if !which(d.Document) {
			continue
		}
		if l.dir != "" {
			if err := os.Remove(l.file(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		delete(l.docs, id)
	}
	return nil
}

func (l *Local) Delete(_ context.Context, id string) error {
	return l.drop(func(d Document) bool { return d.ID == id })
}

func (l *Local) DeleteSource(_ context.Context, source string) error {
	return l.drop(func(d Document) bool { return d.SourceID == source })
}

func (l *Local) DeleteTenant(_ context.Context, tenant string) error {
	return l.drop(func(d Document) bool { return d.TenantID == tenant })
}

func (l *Local) Usage(_ context.Context, tenant string) (n int, bytes int64, err error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, d := range l.docs {
		if d.TenantID == tenant {
			n++
			bytes += d.Bytes
		}
	}
	return n, bytes, nil
}

func (l *Local) Counts(_ context.Context, sources []string) (map[string]int, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := map[string]int{}
	for _, d := range l.docs {
		if slices.Contains(sources, d.SourceID) {
			out[d.SourceID]++
		}
	}
	return out, nil
}

func (l *Local) Search(_ context.Context, sources []string, query string, limit int) ([]Hit, error) {
	l.mu.RLock()
	var all []Hit
	for _, d := range l.docs {
		if !slices.Contains(sources, d.SourceID) {
			continue
		}
		for n, p := range d.passages {
			all = append(all, Hit{DocumentID: d.ID, SourceID: d.SourceID, Name: d.Name, Title: d.Title, URL: d.URL, Heading: p.heading, Text: p.text, n: n})
		}
	}
	l.mu.RUnlock()
	slices.SortFunc(all, func(a, b Hit) int {
		return cmp.Or(strings.Compare(a.DocumentID, b.DocumentID), cmp.Compare(a.n, b.n))
	})
	hits := byWords(query, all, true)
	return hits[:min(limit, len(hits))], nil
}
