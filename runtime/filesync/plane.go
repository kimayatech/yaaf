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
			if last := LoadAgreed(p.Agreed); last.ID != "" && last.ID == have[0] {
				since = last.State
				w.Header().Set(HeaderSince, last.ID)
			}
			id = newID()
			w.Header().Set(HeaderID, id)
		}
		seen, err := p.Tree.Pack(extending{t: t, w: w}, since)
		if err != nil {
			log.Printf("files: sending a thread's files to its sandbox: %v", err)
			panic(http.ErrAbortHandler) // so that the sandbox doesn't take a part for the whole
		}
		p.seen = seen
		if id != "" {
			p.agree(id)
		}
		p.state.Lock()
		p.fetched = true
		p.state.Unlock()
		return
	}
	conflict, err := p.apply(http.MaxBytesReader(w, io.NopCloser(extending{t: t, r: r.Body}), MaxBytes+Headroom+1<<30))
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
		if conflict {
			// The sandbox doesn't have both versions. The next one gets everything.
			_ = ForgetAgreed(p.Agreed)
		} else {
			id := newID()
			p.agree(id)
			w.Header().Set(HeaderID, id)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// apply puts an archive in place. conflict says that something had changed on both sides.
func (p *Plane) apply(r io.Reader) (conflict bool, err error) {
	if err := os.MkdirAll(p.Scratch, 0o700); err != nil {
		return false, err
	}
	// A file that changed here after the sandbox got its copy, such as an upload, isn't the
	// one that the agent changed or deleted. Looked up when the archive has arrived.
	changed := func(name string) bool {
		differs := p.Tree.Stamp(name) != p.seen[name]
		// What is gone here has one version, the sandbox's.
		conflict = conflict || (differs && p.Tree.Stamp(name) != (Stamp{}))
		return differs
	}
	written, err := p.Tree.Unpack(r, p.Scratch, changed)
	if p.seen == nil {
		p.seen = State{}
	}
	for _, name := range written {
		p.seen[name] = p.Tree.Stamp(name)
	}
	if err != nil {
		return conflict, fmt.Errorf("apply the archive: %w", err)
	}
	return conflict, nil
}
