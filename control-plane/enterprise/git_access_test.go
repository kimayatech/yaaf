package enterprise

import (
	"slices"
	"strings"
	"testing"
)

func TestGitAccessValidation(t *testing.T) {
	a := GitAccess{Kind: GitAccessToken, Repositories: []string{" https://GitHub.com/Acme/Shop.git ", "github.com/acme/shop", "github.com/acme/*"}}
	if err := a.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(a.Repositories, " "); got != "github.com/acme/shop github.com/acme/*" {
		t.Error(got)
	}
	if !slices.Equal(a.Push, DefaultPushBranches) {
		t.Error(a.Push)
	}
	a.Push = []string{}
	if err := a.Validate(); err != nil || len(a.Push) != 0 {
		t.Errorf("no pushes at all: %v %v", a.Push, err)
	}
	for why, bad := range map[string]GitAccess{
		"no kind":           {Repositories: []string{"github.com/a/b"}},
		"no repositories":   {Kind: GitAccessToken},
		"only a host":       {Kind: GitAccessToken, Repositories: []string{"github.com"}},
		"a star inside":     {Kind: GitAccessToken, Repositories: []string{"github.com/*/shop"}},
		"part of a name":    {Kind: GitAccessToken, Repositories: []string{"github.com/acme/shop-*"}},
		"any host":          {Kind: GitAccessToken, Repositories: []string{"*/acme/shop"}},
		"a user name":       {Kind: GitAccessToken, Repositories: []string{"https://me:pw@github.com/a/b"}},
		"two hosts":         {Kind: GitAccessToken, Repositories: []string{"github.com/a/b", "gitlab.com/a/b"}},
		"http and https":    {Kind: GitAccessToken, Repositories: []string{"git.test/a/b", "http://git.test/a/c"}},
		"no app id":         {Kind: GitAccessGitHubApp, Repositories: []string{"github.com/a/b"}},
		"an app over http":  {Kind: GitAccessGitHubApp, AppID: "1", Repositories: []string{"http://git.test/a/b"}},
		"an app's username": {Kind: GitAccessGitHubApp, AppID: "1", Username: "x", Repositories: []string{"github.com/a/b"}},
		"a colon":           {Kind: GitAccessToken, Username: "a:b", Repositories: []string{"github.com/a/b"}},
		"a bad branch":      {Kind: GitAccessToken, Push: []string{"refs/../x"}, Repositories: []string{"github.com/a/b"}},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%s: no error", why)
		}
	}
}

func TestGitAccessForPicksTheMostExactOne(t *testing.T) {
	var all []GitAccess
	for id, p := range map[string]string{"host": "git.test/*", "org": "git.test/acme/*", "one": "git.test/acme/shop", "plain": "http://git.test/*"} {
		all = append(all, GitAccess{ID: id, Repositories: []string{p}})
	}
	for url, want := range map[string]string{
		"https://git.test/acme/shop": "one", "https://GIT.test/Acme/Shop.git": "one", "https://git.test:443/acme/shop": "one",
		"https://git.test/acme/shop2": "org", "https://git.test/acme/sub/x": "org", "https://git.test/acme2/shop": "host",
		"http://git.test/acme/shop": "plain", "https://git.test.evil/acme/shop": "", "https://git.test:8443/acme/shop": "",
	} {
		if a, _ := GitAccessFor(all, url); a.ID != want {
			t.Errorf("%s: got %q, want %q", url, a.ID, want)
		}
	}
}
