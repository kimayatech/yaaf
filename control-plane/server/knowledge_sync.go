package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/knowledge"
	"github.com/kimayatech/yaaf/control-plane/knowledge/filetext"
	"github.com/kimayatech/yaaf/control-plane/triggers"
	"github.com/kimayatech/yaaf/runtime/gitproxy"
	"github.com/kimayatech/yaaf/runtime/webfetch"
	"github.com/kimayatech/yaaf/spec"
)

const (
	gitEvery   = time.Hour
	pagesEvery = 24 * time.Hour
	syncRetry  = time.Hour // after an error
	syncSweep  = 30 * time.Second
	syncLimit  = 10 * time.Minute
	// syncLease is after when another instance takes over from one that died.
	syncLease = syncLimit + 5*time.Minute
	syncsAtOn = 2 // of an instance at a time
	// repairEvery is how often documents that lack a part are read again after the first time.
	repairEvery = 24 * time.Hour
	skippedMax  = 5
	// slowFiles is how many files that take too long a sync tries. Each uses up a minute, in which
	// no other file of its kind is read. The source remembers slowMax of them.
	slowFiles = 3
	slowMax   = 200
)

// syncView is what people see of a source with documents from elsewhere.
type syncView struct {
	Running    bool      `json:"running"`
	At         time.Time `json:"at,omitzero"`
	Next       time.Time `json:"next,omitzero"`
	Commit     string    `json:"commit,omitempty"`
	Branch     string    `json:"branch,omitempty"`
	Error      string    `json:"error,omitempty"`
	Skipped    int       `json:"skipped,omitempty"`
	SkippedWhy []string  `json:"skippedWhy,omitempty"`
}

func viewSync(y knowledge.Sync) *syncView {
	now := time.Now()
	// One that is due starts in a moment.
	return &syncView{Running: y.Until.After(now) || !y.Next.After(now), At: y.At, Next: y.Next, Commit: y.Commit, Branch: y.Branch,
		Error: y.Error, Skipped: y.Skipped, SkippedWhy: y.SkippedWhy}
}

// handleSourceRefresh looks for changes now.
func (s *Server) handleSourceRefresh(w http.ResponseWriter, r *http.Request) {
	src, p, ok := s.sourceFor(w, r, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	if src.Kind == knowledge.KindFiles {
		writeErr(w, http.StatusConflict, "someone uploads the documents of this source, so there is nowhere to look for changes")
		return
	}
	y, err := s.Governance.ChangeSync(src.ID, func(y *knowledge.Sync) error {
		y.Next = time.Now().UTC()
		if !y.RepairAt.IsZero() || y.Skipped > 0 {
			y.RepairAt, y.SlowAt = y.Next, time.Time{} // also if there is no new commit
		}
		return nil
	})
	if err != nil {
		s.knowledgeError(w, err)
		return
	}
	s.Governance.RecordAudit(p, "knowledge.source.refresh", src.ID, map[string]any{"collectionId": src.CollectionID})
	s.syncSoon()
	writeJSON(w, http.StatusAccepted, viewSync(y))
}

// syncSoon has this instance look for sources that are due, without waiting for the next time.
func (s *Server) syncSoon() {
	select {
	case s.syncNow <- struct{}{}:
	default:
	}
}

// WatchKnowledge keeps documents from elsewhere up to date until ctx ends, or stop is called.
// That gives back the sources that aren't done, and waits for it.
func (s *Server) WatchKnowledge(ctx context.Context) (stop func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(ctx)
	var all sync.WaitGroup
	for range syncsAtOn {
		all.Go(func() {
			t := time.NewTicker(syncSweep)
			defer t.Stop()
			for {
				if !s.life.isDraining() {
					s.syncDue(ctx)
				}
				select {
				case <-ctx.Done():
					return
				case <-s.syncNow:
				case <-t.C:
				}
			}
		})
	}
	return func(ctx context.Context) {
		cancel()
		ended := make(chan struct{})
		go func() { all.Wait(); close(ended) }()
		select {
		case <-ended:
		case <-ctx.Done():
		}
	}
}

// syncDue takes the sources that are due, one after the other.
func (s *Server) syncDue(ctx context.Context) {
	all, err := s.Governance.KnowledgeSyncs("")
	if err != nil {
		log.Printf("knowledge: looking for sources to refresh: %v", err)
		return
	}
	due := func(y knowledge.Sync) bool {
		now := time.Now()
		// An instance that died left Until behind.
		return (!y.Next.After(now) || !y.Until.IsZero()) && !y.Until.After(now)
	}
	all = slices.DeleteFunc(all, func(y knowledge.Sync) bool { return !due(y) })
	rand.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	for _, y := range all {
		if ctx.Err() != nil || s.life.isDraining() {
			return
		}
		src, err := s.Governance.KnowledgeSourceByID(y.SourceID)
		if errors.Is(err, enterprise.ErrNotFound) {
			// It was deleted, or is being created. The second takes no minute.
			if time.Since(y.Next) > time.Minute {
				err = s.Governance.DeleteKnowledgeSource(y.SourceID)
			} else {
				err = nil
			}
			if err != nil {
				log.Printf("knowledge: %v", err)
			}
			continue
		} else if err != nil {
			log.Printf("knowledge: %v", err)
			continue
		}
		every := gitEvery
		if src.Kind == knowledge.KindPages {
			every = pagesEvery
		}
		mine, err := s.Governance.ChangeSync(src.ID, func(y *knowledge.Sync) error {
			if !due(*y) {
				return enterprise.ErrUnchanged
			}
			now := time.Now().UTC()
			// Not all at the same minute. A push meanwhile sets Next again.
			y.Next, y.Until = now.Add(every+rand.N(every/10)), now.Add(syncLease)
			return nil
		})
		if errors.Is(err, enterprise.ErrUnchanged) || errors.Is(err, enterprise.ErrNotFound) {
			continue // another instance has it
		} else if err != nil {
			log.Printf("knowledge: %v", err)
			continue
		}
		s.syncSource(ctx, src, mine)
	}
}

// syncSource brings a source up to date and notes how that went.
func (s *Server) syncSource(ctx context.Context, src knowledge.Source, y knowledge.Sync) {
	limited, cancel := context.WithTimeout(ctx, syncLimit)
	defer cancel()
	res := &syncResult{Sync: y, kept: map[string]bool{}}
	res.Skipped, res.SkippedWhy = 0, nil
	var err error
	if src.Kind == knowledge.KindGit {
		err = s.syncGit(limited, src, res)
	} else {
		err = s.syncPages(limited, src, res)
	}
	if errors.Is(err, knowledge.ErrSameCommit) {
		res.Skipped, res.SkippedWhy, err = y.Skipped, y.SkippedWhy, nil
	} else if err == nil {
		var whole bool
		if whole, err = s.dropOthers(limited, src.ID, res.kept); !whole || res.unread {
			// The server or a service may only have been short of something. What never works isn't
			// worth a download every hour.
			res.RepairAt, res.Unfinished = time.Now().UTC(), res.untried
			if res.Commit != y.Commit {
				res.Repairs = 0
			}
			if !res.untried {
				res.Repairs++
			}
			if res.Repairs > 1 && !res.untried {
				res.RepairAt = res.RepairAt.Add(repairEvery)
			}
		} else {
			res.RepairAt, res.Repairs, res.Unfinished = time.Time{}, 0, false
			res.Slow, res.SlowAt = nil, time.Time{}
		}
	}
	res.Error = ""
	switch {
	case ctx.Err() != nil: // this instance is going away
		res.Sync, res.Next = y, time.Now().UTC()
	case errors.Is(err, enterprise.ErrNotFound): // deleted meanwhile
		return
	case err != nil:
		if limited.Err() != nil {
			err = fmt.Errorf("it took longer than %d minutes", int(syncLimit.Minutes()))
		}
		log.Printf("knowledge: source %s: %v", src.ID, err)
		res.Error = syncError(err)
		res.Commit, res.Unfinished = "", true // read it all again, but not what was too slow
	}
	_, err = s.Governance.ChangeSync(src.ID, func(now *knowledge.Sync) error {
		next := now.Next
		if !now.Until.Equal(y.Until) {
			return enterprise.ErrUnchanged // another instance took over
		}
		if res.Error != "" {
			next = earlier(next, time.Now().UTC().Add(syncRetry))
		}
		*now = res.Sync
		now.Next, now.Until = earlier(next, res.Next), time.Time{}
		if ctx.Err() == nil {
			now.At = time.Now().UTC()
		}
		return nil
	})
	if err != nil && !errors.Is(err, enterprise.ErrNotFound) && !errors.Is(err, enterprise.ErrUnchanged) {
		log.Printf("knowledge: source %s: %v", src.ID, err)
	}
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// syncError is what people see. The store's errors are for the log only.
func syncError(err error) string {
	if errors.Is(err, enterprise.ErrStore) || errors.Is(err, errKnowledgeStore) {
		return "the documents couldn't be saved"
	}
	text := strings.TrimPrefix(err.Error(), enterprise.ErrConflict.Error()+": ")
	if r := []rune(text); len(r) > 500 {
		text = string(r[:500]) + "…"
	}
	return text
}

var errKnowledgeStore = errors.New("the documents' store failed")

type syncResult struct {
	knowledge.Sync
	kept   map[string]bool // ids of the documents that the source has now
	unread bool            // a file wasn't read, but may be the next time
	slow   int             // files that took too long, this time
	// untried says that files were left for the next sync.
	untried bool
}

func (r *syncResult) skip(what string, why error) {
	if r.Skipped++; len(r.SkippedWhy) < skippedMax {
		r.SkippedWhy = append(r.SkippedWhy, fmt.Sprintf("%.200s: %.200s", what, why))
	}
}

// take saves a document of a source.
func (s *Server) take(ctx context.Context, src knowledge.Source, r *syncResult, name, title, address, text, hash string) error {
	d, err := knowledge.NewDocument(src, name, title, address, text, time.Now().UTC())
	if err != nil {
		if strings.TrimSpace(text) != "" { // else there is nothing to miss
			r.skip(name, err)
		}
		return nil
	}
	d.FileHash = hash
	r.kept[d.ID] = true
	if err := s.saveDocument(ctx, d); errors.Is(err, enterprise.ErrConflict) || errors.Is(err, enterprise.ErrNotFound) {
		return err
	} else if err != nil {
		return fmt.Errorf("%w: %w", errKnowledgeStore, err)
	}
	return nil
}

// dropOthers deletes a source's documents that aren't there any more. It says whether the others
// were saved whole.
func (s *Server) dropOthers(ctx context.Context, source string, kept map[string]bool) (whole bool, err error) {
	after := ""
	whole = true
	for {
		docs, err := s.Knowledge.List(ctx, source, after, 500)
		if err != nil {
			return false, fmt.Errorf("%w: %w", errKnowledgeStore, err)
		}
		for _, d := range docs {
			if kept[d.ID] {
				whole = whole && d.Hash != ""
			} else {
				if err := s.Knowledge.Delete(ctx, d.ID); err != nil && !errors.Is(err, knowledge.ErrNotFound) {
					return false, fmt.Errorf("%w: %w", errKnowledgeStore, err)
				}
			}
			after = d.Name
		}
		if len(docs) < 500 {
			return whole, nil
		}
	}
}

/* ---- Repositories ---- */

// workspaceGit finds the credential for a repository in a workspace's Git access. It can only
// read.
type workspaceGit struct {
	s      *Server
	tenant string
}

func (g workspaceGit) RepositoryCredential(ctx context.Context, _, url string, _ bool) (gitproxy.Credential, error) {
	return g.s.credentialForRun(ctx, g.tenant, []spec.Repository{{URL: url}}, url, false)
}

func (workspaceGit) PullRequestCredential(context.Context, string, string) (gitproxy.Credential, error) {
	return gitproxy.Credential{}, errors.New("not for documents")
}

func (s *Server) syncGit(ctx context.Context, src knowledge.Source, r *syncResult) error {
	reader := knowledge.GitReader{Proxy: gitproxy.NewThrough(s.probeClient(false).Transport, s.AllowPrivateProbes), Broker: workspaceGit{s, src.TenantID}, Program: s.Program}
	// What is gone makes room for what is new.
	reader.Listed = func(files []string) error {
		there := make(map[string]bool, len(files))
		for _, f := range files {
			there[knowledge.DocumentID(src.ID, f)] = true
		}
		_, err := s.dropOthers(ctx, src.ID, there)
		return err
	}
	last := r.Commit
	if !r.RepairAt.IsZero() && !time.Now().Before(r.RepairAt) {
		last = ""
		if !r.Unfinished && time.Since(r.SlowAt) >= repairEvery {
			r.Slow, r.SlowAt = nil, time.Now().UTC() // the server may have been slow, not the files
		}
	}
	// later keeps the text from before, which is better than none.
	later := func(file string, why error) {
		r.skip(file, why)
		r.unread, r.kept[knowledge.DocumentID(src.ID, file)] = true, true
	}
	found, err := reader.Read(ctx, *src.Git, last, func(at knowledge.Commit, file string, body []byte) error {
		if len(body) > knowledge.MaxFile {
			r.skip(file, fmt.Errorf("a file can have at most %d MB", knowledge.MaxFile>>20))
			return nil
		}
		address, hash := fileAddress(src.Git.URL, at.Branch, file), fileHash(file, body)
		if id := knowledge.DocumentID(src.ID, file); hash != "" {
			if old, err := s.Knowledge.Get(ctx, id); err == nil && old.Hash != "" && old.FileHash == hash && old.URL == address {
				r.kept[id] = true
				return nil
			}
		}
		// One that was too slow gets a second try, but after the files that had none.
		before := r.Slow[hash]
		if before > 1 || before == 1 && r.Unfinished {
			later(file, filetext.TooSlow)
			return nil
		}
		if hash != "" && r.slow >= slowFiles {
			if before == 0 && len(r.Slow) < slowMax { // else it is for the next repair
				r.untried = true
			}
			later(file, errors.New("other files took too long, so this one has to wait for the next time"))
			return nil
		}
		title, text, err := s.fileText(ctx, file, address, "", body)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, filetext.TooSlow) {
			if r.slow++; before > 0 || len(r.Slow) < slowMax {
				if r.Slow = maps.Clone(r.Slow); r.Slow == nil {
					r.Slow = map[string]int{}
				}
				r.Slow[hash]++
			}
			if r.SlowAt.IsZero() {
				r.SlowAt = time.Now().UTC()
			}
		}
		if err != nil && readLater(err) {
			later(file, err)
			return nil
		} else if err != nil {
			r.skip(file, err)
			return nil
		}
		return s.take(ctx, src, r, file, title, address, text, hash)
	})
	if found.Branch != "" {
		r.Branch = found.Branch
	}
	if err == nil {
		r.Commit = found.ID
	}
	return err
}

// fileAddress is where people see a file of a repository, if yaaf knows how its host shows files.
func fileAddress(repository, branch, file string) string {
	u, err := url.Parse(strings.TrimSuffix(repository, ".git"))
	if err != nil || branch == "" || u.Host == "bitbucket.org" {
		return ""
	}
	u.Path = path.Join(u.Path, "blob", branch, file) // GitLab takes this too
	return u.String()
}

// knowledgeHearsPush has sources read a repository again that someone pushed to.
func (s *Server) knowledgeHearsPush(a enterprise.GitAccess, name string, event any) error {
	if name != "push" {
		return nil
	}
	full, _ := triggers.Text(event, "repository.full_name")
	ref, _ := triggers.Text(event, "ref")
	main, _ := triggers.Text(event, "repository.default_branch")
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if full == "" || !ok {
		return nil
	}
	host := strings.TrimPrefix(gitHost(a), "http://")
	all, err := s.Governance.GitSources(a.TenantID)
	if err != nil {
		return err
	}
	for _, src := range all {
		h, repo, err := spec.ParseRepositoryURL(src.Git.URL)
		wanted := src.Git.Branch
		if wanted == "" {
			wanted = main
		}
		if err != nil || h != host || !strings.EqualFold(repo, full) || wanted != branch || !a.Covers(src.Git.URL) {
			continue
		}
		if _, err := s.Governance.ChangeSync(src.ID, func(y *knowledge.Sync) error {
			y.Next = time.Now().UTC()
			return nil
		}); err != nil && !errors.Is(err, enterprise.ErrNotFound) {
			return err
		}
		s.syncSoon()
	}
	return nil
}

/* ---- Web pages ---- */

const pagesAtOnce = 4

// syncPages saves each page as it arrives, because all of them can be too much to hold.
func (s *Server) syncPages(ctx context.Context, src knowledge.Source, r *syncResult) error {
	there := map[string]bool{}
	for _, address := range src.Pages {
		there[knowledge.DocumentID(src.ID, address)] = true
	}
	if _, err := s.dropOthers(ctx, src.ID, there); err != nil {
		return err
	}
	// In a full workspace, a page may only fit once others are gone or got shorter. So those that
	// don't fit get a second try.
	full, err := s.takePages(ctx, src, r, src.Pages, true)
	if err == nil && len(full) > 0 {
		_, err = s.takePages(ctx, src, r, full, false)
	}
	return err
}

// takePages reads pages and saves them. With again, it returns those that the workspace has no
// room for, and otherwise ends with the error.
func (s *Server) takePages(ctx context.Context, src knowledge.Source, r *syncResult, pages []string, again bool) (full []string, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	why := make([]error, len(pages))
	slots := make(chan struct{}, pagesAtOnce)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, address := range pages {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			p, err := webfetch.Get(ctx, s.probeClient(false).Transport, address)
			mu.Lock()
			defer mu.Unlock()
			if ctx.Err() != nil {
				return
			}
			if err = s.takePage(ctx, src, r, address, p, err, &why[i]); again && errors.Is(err, enterprise.ErrConflict) {
				full = append(full, address)
			} else if err != nil {
				cancel(err)
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	for i, err := range why {
		if err != nil {
			r.skip(pages[i], err)
		}
	}
	return full, nil
}

// takePage saves a page, or notes why not.
func (s *Server) takePage(ctx context.Context, src knowledge.Source, r *syncResult, address string, p webfetch.Page, err error, why *error) error {
	if err == nil && p.Cut {
		err = errors.New("the page is too long")
	} else if err == nil && strings.TrimSpace(p.Text) == "" {
		err = errors.New("the page has no text. It may need a browser to show it")
	}
	if err == nil {
		return s.take(ctx, src, r, address, p.Title, p.URL, p.Text, "")
	}
	id := knowledge.DocumentID(src.ID, address)
	var refused *webfetch.Refused
	if errors.As(err, &refused) {
		err = fmt.Errorf("the server answered %d", refused.Status)
	}
	*why = webfetch.Explain(err)
	if refused == nil || (refused.Status != http.StatusNotFound && refused.Status != http.StatusGone) {
		r.kept[id] = true // the site may only be down
		return nil
	}
	if err := s.Knowledge.Delete(ctx, id); err != nil && !errors.Is(err, knowledge.ErrNotFound) {
		return fmt.Errorf("%w: %w", errKnowledgeStore, err)
	}
	return nil
}
