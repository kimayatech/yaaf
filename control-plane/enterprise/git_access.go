package enterprise

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/spec"
)

// StateGitAccess is the persistence kind for a workspace's Git access.
const StateGitAccess = "git_access"

const (
	GitAccessGitHubApp = "github_app"
	GitAccessToken     = "token"

	maxGitAccess        = 100 // in a workspace
	maxGitAccessPattern = 100 // in one entry
)

// DefaultPushBranches is what agents may push where the admin names nothing else.
var DefaultPushBranches = []string{"yaaf/*"}

// GitAccess is a credential of a workspace for repositories at one Git host. The secret
// itself is in the vault.
type GitAccess struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Repositories are addresses without https://, such as github.com/acme/shop, or
	// github.com/acme/* for all that begin so. One that begins with http:// is for a host
	// without TLS.
	Repositories []string `json:"repositories"`
	// Push names the branches that agents may push. Empty means none.
	Push []string `json:"push"`
	// PullRequests gives agents GitHub's tools for pull requests.
	PullRequests bool `json:"pullRequests"`
	// AppID is a GitHub App's id or client id.
	AppID string `json:"appId,omitempty"`
	// Username goes with a token, for a host that wants a certain one.
	Username  string    `json:"username,omitempty"`
	TenantID  string    `json:"tenantId"`
	CreatedBy string    `json:"createdBy,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

var (
	appID       = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	gitUsername = regexp.MustCompile(`^[^\s:[:cntrl:]]{1,200}$`)
)

// Validate checks an entry and brings its repositories in the form they are compared in.
func (a *GitAccess) Validate() error {
	a.AppID, a.Username = strings.TrimSpace(a.AppID), strings.TrimSpace(a.Username)
	switch a.Kind {
	case GitAccessGitHubApp:
		if a.Username != "" {
			return errors.New("username is for access tokens only")
		}
		if !appID.MatchString(a.AppID) {
			return errors.New("appId must be the GitHub App's ID or client ID, from its settings page")
		}
	case GitAccessToken:
		if a.AppID != "" {
			return errors.New("appId is for GitHub Apps only")
		}
		if a.Username != "" && !gitUsername.MatchString(a.Username) {
			return errors.New("username can't have spaces or colons")
		}
	default:
		return fmt.Errorf("kind must be %q or %q", GitAccessGitHubApp, GitAccessToken)
	}
	if len(a.Repositories) == 0 {
		return errors.New("name at least one repository, such as github.com/acme/shop or github.com/acme/*")
	}
	if len(a.Repositories) > maxGitAccessPattern {
		return fmt.Errorf("an entry can name at most %d repositories", maxGitAccessPattern)
	}
	host, patterns := "", make([]string, 0, len(a.Repositories))
	for _, raw := range a.Repositories {
		p, err := parseRepositoryPattern(raw)
		if err != nil {
			return err
		}
		if a.Kind == GitAccessGitHubApp && strings.HasPrefix(p, "http://") {
			return errors.New("a GitHub App needs https addresses")
		}
		at := p[:strings.LastIndex(p, "://")+3]
		at += strings.SplitN(p[len(at):], "/", 2)[0]
		if host != "" && at != host {
			return errors.New("all repositories of an entry must be at the same host, because they share its credential")
		}
		if host = at; !slices.Contains(patterns, strings.TrimPrefix(p, "https://")) {
			patterns = append(patterns, strings.TrimPrefix(p, "https://"))
		}
	}
	a.Repositories = patterns
	for i := range a.Push {
		a.Push[i] = strings.TrimSpace(a.Push[i])
	}
	if a.Push == nil {
		a.Push = slices.Clone(DefaultPushBranches)
	}
	return spec.ValidateBranchPatterns(a.Push)
}

// parseRepositoryPattern returns a pattern with its scheme.
func parseRepositoryPattern(raw string) (string, error) {
	p := strings.TrimSuffix(strings.TrimSpace(raw), "/")
	scheme, rest, ok := strings.Cut(p, "://")
	if !ok {
		scheme, rest = "https", p
	}
	bad := fmt.Errorf("%q must be a repository such as github.com/acme/shop, or github.com/acme/* for all that begin so", raw)
	if scheme != "https" && scheme != "http" {
		return "", bad
	}
	rest, all := strings.CutSuffix(rest, "/*")
	check := scheme + "://" + rest
	if all {
		check += "/x"
	}
	host, repo, err := spec.ParseRepositoryURL(check)
	if err != nil {
		return "", bad
	}
	if all {
		repo = strings.TrimSuffix(repo, "x") + "*"
	}
	return scheme + "://" + host + "/" + repo, nil
}

// covers returns how exactly the entry names a repository, or 0 if it doesn't.
func (a GitAccess) covers(url string) int {
	host, repo, err := spec.ParseRepositoryURL(url)
	if err != nil {
		return 0
	}
	at := host + "/" + repo
	if strings.HasPrefix(url, "http:") {
		at = "http://" + at
	}
	best := 0
	for _, p := range a.Repositories {
		start, all := strings.CutSuffix(p, "*")
		if p == at {
			return len(p) + 1
		}
		if all && strings.HasPrefix(at, start) {
			best = max(best, len(start))
		}
	}
	return best
}

// GitAccessFor picks the entry for a repository: the one that names it most exactly.
func GitAccessFor(all []GitAccess, url string) (GitAccess, bool) {
	var found GitAccess
	best := 0
	for _, a := range all {
		if n := a.covers(url); n > best {
			found, best = a, n
		}
	}
	return found, best > 0
}

// GitAccesses returns a workspace's entries, oldest first. Like SandboxEnvironments, it
// reads the shared store each time.
func (g *Governance) GitAccesses(tenant string) ([]GitAccess, error) {
	g.mu.RLock()
	p := g.persist
	all := maps.Clone(g.gitAccess)
	g.mu.RUnlock()
	if p != nil {
		raw, err := p.ListState(StateGitAccess)
		if err != nil {
			return nil, fmt.Errorf("reading the Git access: %w", err)
		}
		all = map[string]GitAccess{}
		for id, b := range raw {
			var a GitAccess
			if err := json.Unmarshal(b, &a); err != nil {
				return nil, fmt.Errorf("reading the Git access %s: %w", id, err)
			}
			all[id] = a
		}
	}
	out := []GitAccess{}
	for _, a := range all {
		if a.TenantID == tenant {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b GitAccess) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// GitAccessByID finds one of a workspace's entries.
func (g *Governance) GitAccessByID(tenant, id string) (GitAccess, error) {
	all, err := g.GitAccesses(tenant)
	if err != nil {
		return GitAccess{}, err
	}
	for _, a := range all {
		if a.ID == id {
			return a, nil
		}
	}
	return GitAccess{}, ErrNotFound
}

// GitAccessAnywhere finds an entry of any workspace.
func (g *Governance) GitAccessAnywhere(id string) (a GitAccess, err error) {
	g.mu.RLock()
	p, mem := g.persist, g.gitAccess[id]
	g.mu.RUnlock()
	if p == nil {
		if mem.ID == "" {
			return a, ErrNotFound
		}
		return mem, nil
	}
	raw, found, err := p.GetState(StateGitAccess, id)
	if err != nil {
		return a, fmt.Errorf("reading the Git access %s: %w", id, err)
	}
	if !found {
		return a, ErrNotFound
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("reading the Git access %s: %w", id, err)
	}
	return a, nil
}

// Covers reports whether the entry is for a repository.
func (a GitAccess) Covers(url string) bool { return a.covers(url) > 0 }

// CheckGitAccess validates an entry and makes sure that no other one names the same
// repositories, or that there are too many. A new entry gets its id.
func (g *Governance) CheckGitAccess(a *GitAccess) error {
	if err := a.Validate(); err != nil {
		return err
	}
	all, err := g.GitAccesses(a.TenantID)
	if err != nil {
		return err
	}
	for _, other := range all {
		for _, p := range other.Repositories {
			if other.ID != a.ID && slices.Contains(a.Repositories, p) {
				return fmt.Errorf("%w: another entry is for %s already", ErrConflict, p)
			}
		}
	}
	if a.ID == "" {
		if len(all) >= maxGitAccess {
			return fmt.Errorf("%w: a workspace can have at most %d entries for Git access", ErrConflict, maxGitAccess)
		}
		a.ID, a.CreatedAt = newGovID("git"), time.Now().UTC()
	}
	return nil
}

// SaveGitAccess saves an entry that CheckGitAccess took.
func (g *Governance) SaveGitAccess(a GitAccess) (GitAccess, error) {
	a.UpdatedAt = time.Now().UTC()
	if err := g.saveStateErr(StateGitAccess, a.ID, a); err != nil {
		return a, fmt.Errorf("saving the Git access: %w", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gitAccess == nil {
		g.gitAccess = map[string]GitAccess{}
	}
	g.gitAccess[a.ID] = a
	return a, nil
}

// DeleteGitAccess removes an entry.
func (g *Governance) DeleteGitAccess(id string) error {
	if err := g.deleteStateErr(StateGitAccess, id); err != nil {
		return fmt.Errorf("deleting the Git access: %w", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.gitAccess, id)
	return nil
}
