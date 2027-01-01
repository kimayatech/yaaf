// Package gitproxy is how a sandbox reaches the Git repositories of its run. It adds the
// credential for the Git host, which the sandbox never has, and refuses pushes to branches
// that the agent may not write.
package gitproxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kimayatech/yaaf/runtime/egress"
	"github.com/kimayatech/yaaf/spec"
)

// Path is where the proxy is on the agent plane's address for sandboxes.
const Path = "/git/"

const (
	maxOpen = 16 // requests of one sandbox at a time
	// maxDrained is how much of a refused push is read, so that Git gets to read the answer.
	maxDrained   = 256 << 20
	maxRedirects = 3
	maxReported  = 20 // refusals of one sandbox
	// early is how long before its end a token isn't used any more.
	early = 5 * time.Minute
)

// Credential opens one repository at its Git host.
type Credential struct {
	Username string    `json:"username,omitempty"` // empty means x-access-token
	Token    string    `json:"token,omitempty"`    // empty for a public repository
	Expires  time.Time `json:"expires,omitzero"`   // zero if it doesn't
}

// User is the name that goes with the token.
func (c Credential) User() string {
	if c.Username == "" {
		return "x-access-token"
	}
	return c.Username
}

// Broker finds the credential for a repository of a run. again says that the last one was
// refused.
type Broker interface {
	RepositoryCredential(ctx context.Context, runID, url string, again bool) (Credential, error)
	// PullRequestCredential finds the one for the repository's pull requests. Where the Git
	// host can make such tokens, it can't push.
	PullRequestCredential(ctx context.Context, runID, url string) (Credential, error)
}

// Update is a branch that a push changed.
type Update struct {
	Branch  string
	Commit  string // empty if the branch was deleted
	Created bool
}

// Run is what the proxy knows of a run.
type Run struct {
	ID           string
	Repositories []spec.Repository
	Broker       Broker
	// Pushed is told of pushes that the Git host took, and Refused of what the proxy didn't
	// pass on.
	Pushed  func(repo spec.Repository, updates []Update)
	Refused func(repo spec.Repository, reason string)
}

// Proxy serves the sandboxes that are registered with it.
type Proxy struct {
	transport http.RoundTripper
	plain     bool // also http

	mu       sync.RWMutex
	sessions map[string]*session
}

type session struct {
	Run
	repos map[string]*repository // by host and path
	ctx   context.Context
	end   context.CancelFunc
	slots chan struct{}

	open    sync.WaitGroup
	refused atomic.Int32
}

type repository struct {
	spec.Repository
	mu   sync.Mutex
	base string // where it is: the Git host can have moved it
	cred *Credential
}

// New returns a proxy. With private, repositories can be on hosts with a private address,
// and without TLS.
func New(private bool) *Proxy {
	t := egress.Transport(private)
	t.ResponseHeaderTimeout = 10 * time.Minute // a host checks a large push before it answers
	return &Proxy{transport: t, plain: private, sessions: map[string]*session{}}
}

// NewThrough returns a proxy that reaches Git hosts through rt, for a caller with address
// checks of its own.
func NewThrough(rt http.RoundTripper, plain bool) *Proxy {
	return &Proxy{transport: rt, plain: plain, sessions: map[string]*session{}}
}

// AllowsPrivate says whether repositories can be on hosts with a private address and without TLS.
func (p *Proxy) AllowsPrivate() bool { return p.plain }

// Check refuses repositories that this proxy can't reach.
func (p *Proxy) Check(repos []spec.Repository) error {
	if err := spec.ValidateRepositories(repos); err != nil {
		return err
	}
	for _, r := range repos {
		if strings.HasPrefix(r.URL, "http:") && !p.plain {
			return fmt.Errorf("the repository %s needs an https address. This agent plane allows http and private hosts with YAAF_ALLOW_PRIVATE_EGRESS=1", r.URL)
		}
	}
	return nil
}

// Register lets a sandbox use its run's repositories with the token it returns, until end is
// called. That also ends its requests.
func (p *Proxy) Register(run Run) (token string, end func()) {
	token = "yaaf_git_" + rand.Text()
	s := &session{Run: run, repos: map[string]*repository{}, slots: make(chan struct{}, maxOpen)}
	for _, r := range run.Repositories {
		host, repo, err := spec.ParseRepositoryURL(r.URL)
		if err == nil {
			s.repos[host+"/"+repo] = &repository{Repository: r, base: r.URL}
		}
	}
	s.ctx, s.end = context.WithCancel(context.Background())
	p.mu.Lock()
	p.sessions[token] = s
	p.mu.Unlock()
	return token, func() {
		p.mu.Lock()
		delete(p.sessions, token)
		p.mu.Unlock()
		s.end()
		s.open.Wait()
	}
}

// say answers with a text that Git shows to its user.
func say(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, "yaaf: "+text+"\n")
}

const (
	uploadPack  = "git-upload-pack"
	receivePack = "git-receive-pack"
)

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	p.mu.RLock()
	s := p.sessions[token]
	if s != nil {
		s.open.Add(1)
		defer s.open.Done()
	}
	p.mu.RUnlock()
	if s == nil {
		say(w, http.StatusForbidden, "this Git access has ended")
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		say(w, http.StatusTooManyRequests, "this sandbox has too many Git requests open")
		return
	}

	name, service, call := strings.TrimPrefix(r.URL.Path, Path), "", ""
	switch {
	case strings.HasSuffix(name, "/info/refs"):
		name, call, service = strings.TrimSuffix(name, "/info/refs"), "/info/refs", r.URL.Query().Get("service")
	case strings.HasSuffix(name, "/"+uploadPack), strings.HasSuffix(name, "/"+receivePack):
		i := strings.LastIndexByte(name, '/')
		name, call, service = name[:i], name[i:], name[i+1:]
	case strings.Contains(name, "/info/lfs"):
		say(w, http.StatusNotFound, "Git LFS doesn't work through yaaf")
		return
	}
	repo := s.repos[strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(name, "/"), ".git"))]
	switch {
	case repo == nil:
		say(w, http.StatusForbidden, "https://"+strings.TrimSuffix(name, "/")+" isn't one of this agent's repositories")
		return
	case service != uploadPack && service != receivePack:
		say(w, http.StatusForbidden, "this Git request isn't supported")
		return
	case (call == "/info/refs") != (r.Method == http.MethodGet), r.Method != http.MethodGet && r.Method != http.MethodPost:
		say(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	case service == receivePack && len(repo.Push) == 0:
		s.refuse(repo, "This agent may not push to "+repo.URL+".")
		say(w, http.StatusForbidden, "this agent may not push to "+repo.URL)
		return
	}

	during := r.Context()
	if call == "/"+receivePack {
		// A client that leaves doesn't undo its push, and yaaf wants to know what became of it.
		during = context.WithoutCancel(during)
	}
	ctx, cancel := context.WithCancel(during)
	defer cancel()
	defer context.AfterFunc(s.ctx, func() {
		cancel()
		// A sandbox that is gone, but whose connection isn't, would hold up the end otherwise.
		c, now := http.NewResponseController(w), time.Now()
		_ = c.SetReadDeadline(now)
		_ = c.SetWriteDeadline(now)
	})()
	r = r.WithContext(ctx)
	if call == "/info/refs" {
		p.refs(w, r, s, repo, service)
		return
	}
	var push *push
	body := io.Reader(r.Body)
	if service == receivePack {
		r.Header.Del("Accept-Encoding") // the answer is read here too
		switch encoding := strings.Join(r.Header.Values("Content-Encoding"), ","); encoding {
		case "":
		case "gzip":
			gz, err := gzip.NewReader(body)
			if err != nil {
				say(w, http.StatusBadRequest, err.Error())
				return
			}
			body = gz
			r.Header.Del("Content-Encoding")
			r.ContentLength = -1
		default: // the Git host could read other branches in it than this proxy does
			say(w, http.StatusUnsupportedMediaType, "a push can't have the encoding "+encoding)
			return
		}
		var err error
		if push, err = readPush(body); err != nil {
			say(w, http.StatusBadRequest, err.Error())
			return
		}
		if refused := push.refusedBy(repo.Repository); len(refused) > 0 {
			may := "It may push the branches " + strings.Join(repo.Push, ", ") + "."
			s.refuse(repo, fmt.Sprintf("The agent tried to push %s to %s. %s", strings.Join(refused, ", "), repo.URL, may))
			_, _ = io.CopyN(io.Discard, body, maxDrained)
			push.answer(w, "yaaf: this agent may only push "+strings.Join(repo.Push, ", "))
			return
		}
		if push.options {
			s.refuse(repo, "The agent tried to push to "+repo.URL+" with push options.")
			_, _ = io.CopyN(io.Discard, body, maxDrained)
			push.answer(w, "yaaf: push options don't work through yaaf. Push without -o")
			return
		}
		body = io.MultiReader(bytes.NewReader(push.read), body)
	}
	p.call(w, r, s, repo, call, body, push)
}

func (s *session) refuse(repo *repository, reason string) {
	if s.Refused != nil && s.refused.Add(1) <= maxReported {
		s.Refused(repo.Repository, reason)
	}
}

// credential returns the repository's credential. again replaces one that was refused.
func (s *session) credential(ctx context.Context, repo *repository, again bool) (Credential, error) {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	if c := repo.cred; c != nil && !again && (c.Expires.IsZero() || time.Until(c.Expires) > early) {
		return *c, nil
	}
	if s.Broker == nil {
		return Credential{}, nil
	}
	c, err := s.Broker.RepositoryCredential(ctx, s.ID, repo.URL, again)
	if err != nil {
		return Credential{}, err
	}
	repo.cred = &c
	return c, nil
}

func (repo *repository) address() string {
	repo.mu.Lock()
	defer repo.mu.Unlock()
	return repo.base
}

// Headers that Git and its hosts use. Others could carry something that isn't theirs to see.
var (
	requestHeaders  = []string{"Accept", "Accept-Encoding", "Accept-Language", "Content-Type", "Content-Encoding", "Git-Protocol", "User-Agent"}
	responseHeaders = []string{"Content-Type", "Content-Encoding", "Cache-Control", "Expires", "Pragma", "Retry-After"}
)

func (p *Proxy) send(r *http.Request, method, target string, body io.Reader, length int64, c Credential) (*http.Response, error) {
	req, err := http.NewRequestWithContext(r.Context(), method, target, body)
	if err != nil {
		return nil, err
	}
	for _, h := range requestHeaders {
		if v := r.Header.Values(h); len(v) > 0 {
			req.Header[h] = v
		}
	}
	if body != nil {
		req.ContentLength = length
	}
	if c.Token != "" {
		req.SetBasicAuth(c.User(), c.Token)
	}
	return p.transport.RoundTrip(req)
}

// refs passes on the first request of each Git command. It is the one that finds out whether
// the credential works, and where the repository is.
func (p *Proxy) refs(w http.ResponseWriter, r *http.Request, s *session, repo *repository, service string) {
	const call = "/info/refs"
	base := repo.address()
	redirects := 0
	for again := false; ; {
		c, err := s.credential(r.Context(), repo, again)
		if err != nil {
			say(w, http.StatusBadGateway, "no access to "+repo.URL+": "+err.Error())
			return
		}
		resp, err := p.send(r, http.MethodGet, base+call+"?service="+service, nil, 0, c)
		if err != nil {
			p.unreachable(w, repo, err)
			return
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && redirects < maxRedirects {
			to := movedTo(base+call, resp.Header.Get("Location"))
			resp.Body.Close()
			if to == "" {
				say(w, http.StatusBadGateway, repo.URL+" sends Git to another host. Use the repository's own address")
				return
			}
			base, redirects = strings.TrimSuffix(to, call), redirects+1
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized && c.Token != "" && !again {
			resp.Body.Close()
			again = true
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK && redirects > 0 {
			repo.mu.Lock()
			repo.base = base
			repo.mu.Unlock()
		}
		if p.denied(w, repo, resp, c) {
			return
		}
		pass(w, resp, resp.Body)
		return
	}
}

// movedTo is where a redirect leads, if that is a repository on the same host.
func movedTo(from, location string) string {
	a, err := url.Parse(from)
	if err != nil || location == "" {
		return ""
	}
	b, err := a.Parse(location)
	if err != nil || a.Scheme != b.Scheme || a.Host != b.Host || b.User != nil || !strings.HasSuffix(b.Path, "/info/refs") || path.Clean(b.Path) != b.Path {
		return ""
	}
	b.RawQuery, b.Fragment = "", ""
	return b.String()
}

func (p *Proxy) call(w http.ResponseWriter, r *http.Request, s *session, repo *repository, call string, body io.Reader, push *push) {
	c, err := s.credential(r.Context(), repo, false)
	if err != nil {
		say(w, http.StatusBadGateway, "no access to "+repo.URL+": "+err.Error())
		return
	}
	resp, err := p.send(r, http.MethodPost, repo.address()+call, body, r.ContentLength, c)
	if err != nil {
		p.unreachable(w, repo, err)
		return
	}
	defer resp.Body.Close()
	if p.denied(w, repo, resp, c) {
		return
	}
	if push == nil || len(push.updates) == 0 || resp.StatusCode != http.StatusOK {
		pass(w, resp, resp.Body)
		return
	}
	rep := &report{bands: slices.Contains(push.caps, "side-band-64k")}
	pass(w, resp, io.TeeReader(resp.Body, rep))
	if done := push.accepted(rep); len(done) > 0 && s.Pushed != nil {
		s.Pushed(repo.Repository, done)
	}
}

func (p *Proxy) unreachable(w http.ResponseWriter, repo *repository, err error) {
	if !errors.Is(err, context.Canceled) {
		log.Printf("git proxy: %s: %v", repo.URL, err)
	}
	say(w, http.StatusBadGateway, repo.URL+" can't be reached: "+err.Error())
}

// denied answers for a Git host that refused the credential. Git must not get to see that:
// it would ask for a password.
func (p *Proxy) denied(w http.ResponseWriter, repo *repository, resp *http.Response, c Credential) bool {
	switch resp.StatusCode {
	case http.StatusOK:
		return false
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
	default:
		return false
	}
	host, _, _ := spec.ParseRepositoryURL(repo.URL)
	reason := "the workspace's Git access for it was refused, or doesn't cover it"
	if c.Token == "" {
		reason = "it doesn't exist or isn't public, and the workspace has no Git access for it"
	}
	say(w, http.StatusForbidden, fmt.Sprintf("%s answered %d for %s: %s", host, resp.StatusCode, repo.URL, reason))
	return true
}

// pass sends an answer on as it arrives.
func pass(w http.ResponseWriter, resp *http.Response, body io.Reader) {
	for _, h := range responseHeaders {
		if v := resp.Header.Values(h); len(v) > 0 {
			w.Header()[h] = v
		}
	}
	w.WriteHeader(resp.StatusCode)
	flush := http.NewResponseController(w)
	b := make([]byte, 32<<10)
	gone := false
	for {
		n, err := body.Read(b)
		if n > 0 && !gone {
			_, werr := w.Write(b[:n])
			gone = werr != nil
			_ = flush.Flush()
		}
		if err == io.EOF {
			return
		}
		if err != nil {
			panic(http.ErrAbortHandler) // so that Git sees a cut-off answer
		}
	}
}
