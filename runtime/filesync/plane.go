package filesync

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
)

// Plane is the agent plane's side of one run's sync.
type Plane struct {
	Tree    Tree
	Scratch string // a folder on the same disk as the tree

	// OnSaved, if set, is called after the sandbox's files were put in place, while no
	// other archive is applied.
	OnSaved func()

	mu   sync.Mutex
	seen State // what the sandbox's copy is based on
}

// ServeHTTP answers GET with everything, and POST by applying what changed in the sandbox.
func (p *Plane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/gzip")
		seen, err := p.Tree.Pack(w, nil)
		if err != nil {
			log.Printf("files: sending a thread's files to its sandbox: %v", err)
			panic(http.ErrAbortHandler) // so that the sandbox doesn't take a part for the whole
		}
		p.seen = seen
	case http.MethodPost:
		if err := p.apply(http.MaxBytesReader(w, r.Body, MaxBytes)); err != nil {
			log.Printf("files: saving what changed in a sandbox: %v", err)
			status := http.StatusInternalServerError
			var big *http.MaxBytesError
			if errors.As(err, &big) {
				status = http.StatusRequestEntityTooLarge
			} else if errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) || errors.Is(err, io.ErrUnexpectedEOF) {
				status = http.StatusBadRequest
			}
			http.Error(w, err.Error(), status)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (p *Plane) apply(r io.Reader) error {
	if err := os.MkdirAll(p.Scratch, 0o700); err != nil {
		return err
	}
	now, err := p.Tree.State()
	if err != nil {
		return err
	}
	// A file that changed here after the sandbox got its copy, such as an upload, isn't the
	// one that the agent deleted.
	keep := func(name string) bool {
		was, known := p.seen[name]
		return !known || now[name] != was
	}
	written, err := p.Tree.Unpack(r, p.Scratch, keep)
	if err != nil {
		return fmt.Errorf("apply the archive: %w", err)
	}
	if now, err = p.Tree.State(); err != nil {
		return err
	}
	if p.seen == nil {
		p.seen = State{}
	}
	for name, st := range now {
		if st.Mode.IsDir() {
			p.seen[name] = st
		}
	}
	for _, name := range written {
		p.seen[name] = now[name]
	}
	if p.OnSaved != nil {
		p.OnSaved()
	}
	return nil
}
