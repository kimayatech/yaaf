package spec

import (
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
)

// Repository is a Git repository that an agent works in.
type Repository struct {
	URL string `json:"url"` // https://github.com/acme/shop
	// Branch is what is checked out, and Depth how many commits of history. Empty and zero
	// mean the default branch and all of it.
	Branch string `json:"branch,omitempty"`
	Depth  int    `json:"depth,omitempty"`
	// Path is the folder in the workspace. Empty means the repository's name.
	Path string `json:"path,omitempty"`
	// Push names the branches that the agent may push, such as yaaf/*. A * stands for any
	// text. In an agent and a thread, nil means those that the workspace's Git access allows,
	// and an empty list or ReadOnly that there are none. In a run, Push has all of them.
	Push     []string `json:"push,omitzero"`
	ReadOnly bool     `json:"readOnly,omitempty"`
	// PullRequests is set in a run, from the workspace's Git access: the agent gets GitHub's
	// tools for pull requests. In an agent and a thread it counts only with ReadOnly: the
	// agent can't push, and still gets those tools, to read pull requests and comment.
	PullRequests bool `json:"pullRequests,omitempty"`
}

// MaxRepositories is how many one thread can have.
const MaxRepositories = 10

var (
	repositoryPath = regexp.MustCompile(`^[A-Za-z0-9_~][A-Za-z0-9._~-]*(/[A-Za-z0-9_~][A-Za-z0-9._~-]*)*$`)
	repositoryHost = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9.-]+)(:[0-9]+)?$`)
	branchName     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/@+=#-]*$`)
	branchPattern  = regexp.MustCompile(`^[A-Za-z0-9_*][A-Za-z0-9._/@+=#*-]*$`)
)

// ParseRepositoryURL checks a repository's address and returns its host and its path there,
// both in the form that yaaf compares them in.
func ParseRepositoryURL(raw string) (host, repo string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", "", fmt.Errorf("%q is not a repository's address, such as https://github.com/acme/shop", raw)
	}
	if u.User != nil {
		return "", "", errors.New("a repository's address can't hold a user name or a password")
	}
	repo = strings.TrimPrefix(u.Path, "/")
	if u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || !repositoryHost.MatchString(u.Host) || !repositoryPath.MatchString(repo) {
		return "", "", fmt.Errorf("%q is not a repository's address, such as https://github.com/acme/shop", raw)
	}
	host = strings.ToLower(u.Host)
	if u.Scheme == "https" {
		host = strings.TrimSuffix(host, ":443")
	} else {
		host = strings.TrimSuffix(host, ":80")
	}
	return host, strings.ToLower(strings.TrimSuffix(repo, ".git")), nil
}

// Validate checks a repository and fills in its folder.
func (r *Repository) Validate() error {
	r.URL = strings.TrimSuffix(strings.TrimSpace(r.URL), "/")
	host, repo, err := ParseRepositoryURL(r.URL)
	if err != nil {
		return err
	}
	// One form of each address, because others compare them as texts.
	scheme, rest, _ := strings.Cut(r.URL, "://")
	r.URL = strings.ToLower(scheme) + "://" + host + rest[strings.IndexByte(rest, '/'):]
	if r.Branch = strings.TrimSpace(r.Branch); r.Branch != "" && !validBranch(branchName, r.Branch) {
		return fmt.Errorf("%q is not a branch's name", r.Branch)
	}
	if r.Depth < 0 {
		return errors.New("depth is the number of commits to fetch, so it can't be negative")
	}
	if r.Path = strings.Trim(strings.TrimSpace(r.Path), "/"); r.Path == "" {
		r.Path = path.Base(repo)
	}
	if !repositoryPath.MatchString(r.Path) {
		return fmt.Errorf("%q can't be the folder of a repository. Use letters, digits, -, _ and dots, and no hidden folders", r.Path)
	}
	if r.ReadOnly && len(r.Push) > 0 {
		return errors.New("a repository can't be readOnly and have branches to push")
	}
	if r.Push != nil && len(r.Push) == 0 {
		r.ReadOnly = true
	}
	return ValidateBranchPatterns(r.Push)
}

// ValidateBranchPatterns checks names of branches that may have a * in them.
func ValidateBranchPatterns(all []string) error {
	if len(all) > 50 {
		return errors.New("a repository can have at most 50 branch patterns")
	}
	for _, p := range all {
		if !validBranch(branchPattern, p) {
			return fmt.Errorf("%q is not a branch or a pattern such as yaaf/*", p)
		}
	}
	return nil
}

// NarrowPush returns the branches that an agent may push where allowed is what the
// workspace lets it: the ones that the repository names, or all of allowed.
func (r Repository) NarrowPush(allowed []string) ([]string, error) {
	if r.ReadOnly {
		return nil, nil
	}
	if len(r.Push) == 0 {
		return allowed, nil
	}
	for _, p := range r.Push {
		// A pattern is within another one if that matches it as a name, * included.
		if !(Repository{Push: allowed}).MayPush(p) {
			if len(allowed) == 0 {
				return nil, fmt.Errorf("agents may not push to %s in this workspace, but push names %s", r.URL, p)
			}
			return nil, fmt.Errorf("agents may push only %s to %s in this workspace, and %s goes beyond that", strings.Join(allowed, ", "), r.URL, p)
		}
	}
	return r.Push, nil
}

func validBranch(form *regexp.Regexp, name string) bool {
	return len(name) <= 200 && form.MatchString(name) && !strings.Contains(name, "..") && !strings.Contains(name, "//") &&
		!strings.HasSuffix(name, "/") && !strings.HasSuffix(name, ".") && !strings.HasSuffix(name, ".lock")
}

// ValidateRepositories checks all that one thread has.
func ValidateRepositories(repos []Repository) error {
	if len(repos) > MaxRepositories {
		return fmt.Errorf("an agent can work in %d repositories at most", MaxRepositories)
	}
	urls, paths := map[string]bool{}, []string{}
	for i := range repos {
		if err := repos[i].Validate(); err != nil {
			return err
		}
		host, repo, _ := ParseRepositoryURL(repos[i].URL)
		if urls[host+"/"+repo] {
			return fmt.Errorf("the repository %s is there twice", repos[i].URL)
		}
		urls[host+"/"+repo] = true
		for _, p := range paths {
			a, b := strings.ToLower(p)+"/", strings.ToLower(repos[i].Path)+"/"
			if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
				return fmt.Errorf("two repositories would be in the same folder: %s and %s. Set path for one of them", p, repos[i].Path)
			}
		}
		paths = append(paths, repos[i].Path)
	}
	return nil
}

// MayPush reports whether the agent may push to a branch.
func (r Repository) MayPush(branch string) bool {
	for _, p := range r.Push {
		if matchBranch(p, branch) {
			return true
		}
	}
	return false
}

func matchBranch(pattern, name string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == name
	}
	name, ok := strings.CutPrefix(name, parts[0])
	if !ok {
		return false
	}
	last := parts[len(parts)-1]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(name, part)
		if i < 0 {
			return false
		}
		name = name[i+len(part):]
	}
	return strings.HasSuffix(name, last)
}
