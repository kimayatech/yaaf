package filesync

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"sync"
	"time"
)

// How long a transfer may stand still.
var idleLimit = time.Minute

// Plane is the agent plane's side of one run's sync. It does one transfer at a time: a new
// one ends the one before it, which the sandbox has given up.
type Plane struct {
	Tree    Tree
	Scratch string // a folder on the same disk as the tree
	// Agreed is the file that remembers what a sandbox with a volume has. See resume.go.
	Agreed string

	mu   sync.Mutex // held during a transfer
	seen State      // what the sandbox's copy is based on
	// remembers is set if the sandbox has a volume.
	remembers bool
	// before is what the sandbox had when it last asked for files.
	before Agreed

	state   sync.Mutex // guards the fields below
	current *transfer
	closed  bool
	fetched bool
}

// transfer is one request in progress. It can be ended from outside.
type transfer struct {
	rc      *http.ResponseController
	mu      sync.Mutex
	stopped bool
}

func (t *transfer) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopped = true
	past := time.Unix(1, 0)
	_, _ = t.rc.SetReadDeadline(past), t.rc.SetWriteDeadline(past)
}

var errStopped = errors.New("the transfer was ended")

// extend gives the transfer more time after it got on.
func (t *transfer) extend() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return errStopped
	}
	until := time.Now().Add(idleLimit)
	_, _ = t.rc.SetReadDeadline(until), t.rc.SetWriteDeadline(until)
	return nil
}

type extending struct {
	t *transfer
	r io.Reader
	w io.Writer
}

func (e extending) Read(p []byte) (int, error) {
	if err := e.t.extend(); err != nil {
		return 0, err
	}
	return e.r.Read(p)
}

func (e extending) Write(p []byte) (int, error) {
	if err := e.t.extend(); err != nil {
		return 0, err
	}
	return e.w.Write(p)
}

// Close ends what is in progress and refuses everything after that. The tree doesn't
// change any more once it returns.
func (p *Plane) Close() {
	p.state.Lock()
	p.closed = true
	cur := p.current
	p.state.Unlock()
	if cur != nil {
		cur.stop()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
}

// Fetched reports whether the sandbox got the files. Images from before yaaf-sandbox don't.
func (p *Plane) Fetched() bool {
	p.state.Lock()
	defer p.state.Unlock()
	return p.fetched
}

// agree gives the state that both sides have now a new ID, which the sandbox gets too.
func (p *Plane) agree(id string) {
	if err := SaveAgreed(p.Agreed, Agreed{ID: id, State: p.seen}); err != nil {
		log.Printf("files: remembering what a sandbox has: %v", err)
		_ = ForgetAgreed(p.Agreed)
	}
}

// ServeHTTP answers GET with everything, or what the sandbox doesn't have, and POST by applying what changed in the sandbox.
func (p *Plane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	t := &transfer{rc: http.NewResponseController(w)}
	p.state.Lock()
	if p.closed {
		p.state.Unlock()
		http.Error(w, "the run has ended", http.StatusGone)
		return
	}
	before := p.current
	p.current = t
	p.state.Unlock()
	if before != nil {
		before.stop()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Connection", "close") // it has deadlines of this transfer
	if t.extend() != nil {
		http.Error(w, errStopped.Error(), http.StatusConflict)
		return
	}
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/gzip")
		var since State
		id := ""
		if have := r.Header.Values(HeaderHave); len(have) > 0 && p.Agreed != "" {
			p.remembers = true
			// If not, the sandbox may have been unable to use the last answer, and ask again.
			if last := LoadAgreed(p.Agreed); last.ID == have[0] {
				p.before = last
			}
			if p.before.ID != "" && p.before.ID == have[0] {
				since = p.before.State
				w.Header().Set(HeaderSince, p.before.ID)
			}
			if r.Header.Get(HeaderNoRoom) == "" {
				id = newID()
				w.Header().Set(HeaderID, id)
			}
		}
		tree := p.Tree
		if r.Header.Get(HeaderNoRoom) != "" {
			tree = maps.Clone(tree)
			delete(tree, "files")
		}
		seen, err := tree.Pack(extending{t: t, w: w}, sinceIn(tree, since))
		if err != nil {
			log.Printf("files: sending a thread's files to its sandbox: %v", err)
			panic(http.ErrAbortHandler) // so that the sandbox doesn't take a part for the whole
		}
		p.seen = seen
		if id != "" {
			p.agree(id)
		} else if p.remembers {
			maps.Copy(p.seen, since)
			if err := SaveAgreed(p.Agreed, p.before); err != nil {
				log.Printf("files: remembering what a sandbox has: %v", err)
			}
		}
		p.state.Lock()
		p.fetched = true
		p.state.Unlock()
		return
	}
	err := p.apply(http.MaxBytesReader(w, io.NopCloser(extending{t: t, r: r.Body}), MaxBytes+Headroom+1<<30))
	_ = t.extend() // applying it can take longer than the limit for standing still
	if err != nil {
		log.Printf("files: saving what changed in a sandbox: %v", err)
		status := http.StatusInternalServerError
		var big *http.MaxBytesError
		if errors.As(err, &big) || errors.Is(err, ErrTooBig) {
			status = http.StatusRequestEntityTooLarge
		} else if errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) || errors.Is(err, io.ErrUnexpectedEOF) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}
	if p.remembers {
		id := newID()
		p.agree(id)
		w.Header().Set(HeaderID, id)
	}
	w.WriteHeader(http.StatusNoContent)
}

// sinceIn is the part of a state that is in a tree.
func sinceIn(t Tree, since State) State {
	in := maps.Clone(since)
	maps.DeleteFunc(in, func(name string, _ Stamp) bool {
		_, _, err := t.split(name)
		return err != nil
	})
	return in
}

// apply puts an archive in place. Where something had changed on both sides, seen doesn't
// name what is kept beside the sandbox's version, so the thread's next turn gets it.
func (p *Plane) apply(r io.Reader) error {
	if err := os.MkdirAll(p.Scratch, 0o700); err != nil {
		return err
	}
	// A file that changed here after the sandbox got its copy, such as an upload, isn't the
	// one that the agent changed or deleted. Looked up when the archive has arrived.
	changed := func(name string) bool {
		return p.Tree.Stamp(name) != p.seen[name]
	}
	written, _, err := p.Tree.Unpack(r, p.Scratch, changed)
	if p.seen == nil {
		p.seen = State{}
	}
	for _, name := range written {
		p.seen[name] = p.Tree.Stamp(name)
	}
	if err != nil {
		return fmt.Errorf("apply the archive: %w", err)
	}
	return nil
}
