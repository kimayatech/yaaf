package spec

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestRepositories(t *testing.T) {
	good := []Repository{{URL: " https://GitHub.com/Acme/Shop.git/ "}, {URL: "https://git.example.com:8443/a/b/c", Path: "/libs/c/", Branch: "release/1.0", Push: []string{"yaaf/*", "main"}}}
	if err := ValidateRepositories(good); err != nil {
		t.Fatal(err)
	}
	if good[0].Path != "shop" || good[0].URL != "https://github.com/Acme/Shop.git" || good[1].Path != "libs/c" {
		t.Errorf("%+v", good)
	}
	for _, bad := range [][]Repository{
		{{URL: "git@github.com:acme/shop"}}, {{URL: "https://github.com"}}, {{URL: "https://user:pass@github.com/a/b"}},
		{{URL: "https://github.com/a/../b"}}, {{URL: "https://github.com/a/b?x=1"}}, {{URL: "https://github.com/a/%2e%2e/b"}}, {{URL: "file:///etc"}},
		{{URL: "https://github.com/a/b", Path: "../x"}}, {{URL: "https://github.com/a/b", Path: ".git"}}, {{URL: "https://github.com/a/b", Path: "a/.claude"}},
		{{URL: "https://github.com/a/b", Branch: "--upload-pack=x"}}, {{URL: "https://github.com/a/b", Branch: "a b"}},
		{{URL: "https://github.com/a/b", Push: []string{""}}}, {{URL: "https://github.com/a/b", Push: []string{"refs heads"}}}, {{URL: "https://github.com/a/b", Depth: -1}},
		{{URL: "https://github.com/a/b"}, {URL: "https://GITHUB.com/A/B.git", Path: "c"}},
		{{URL: "https://github.com/a/b"}, {URL: "https://github.com/c/b"}},
		{{URL: "https://github.com/a/b"}, {URL: "https://github.com/c/d", Path: "b/d"}},
		{{URL: "https://github.com;x/a/b"}}, {{URL: "https://git*.example.com/a/b"}},
		{{URL: "https://github.com/a/b", Push: slices.Repeat([]string{"yaaf/x"}, 51)}},
		make([]Repository, MaxRepositories+1),
	} {
		if err := ValidateRepositories(bad); err == nil {
			t.Errorf("%+v is allowed", bad)
		}
	}
}

func TestRepositoryAddressesHaveOneForm(t *testing.T) {
	for in, want := range map[string]string{
		"HTTP://GitHub.com/a/B": "http://github.com/a/B", "https://github.com:443/a/b": "https://github.com/a/b",
		"http://git.test:80/a/b": "http://git.test/a/b", "https://git.test:80/a/b/": "https://git.test:80/a/b",
	} {
		if r := (Repository{URL: in}); r.Validate() != nil || r.URL != want {
			t.Errorf("%s became %s, not %s", in, r.URL, want)
		}
	}
}

// An empty list is not the same as none.
func TestAnEmptyPushListIsReadOnly(t *testing.T) {
	for in, want := range map[string]int{`{"url":"https://github.com/a/b","push":[]}`: 0, `{"url":"https://github.com/a/b"}`: 1, `{"url":"https://github.com/a/b","push":null}`: 1} {
		var r Repository
		if err := json.Unmarshal([]byte(in), &r); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(r) // as it is saved
		r = Repository{}
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatal(err)
		}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		if push, err := r.NarrowPush([]string{"yaaf/*"}); err != nil || len(push) != want {
			t.Errorf("%s: %q %v", in, push, err)
		}
	}
}

func TestMayPush(t *testing.T) {
	for _, c := range []struct {
		pattern, branch string
		want            bool
	}{
		{"yaaf/*", "yaaf/a", true}, {"yaaf/*", "yaaf/a/b", true}, {"yaaf/*", "yaaf/", true}, {"yaaf/*", "yaaf", false}, {"yaaf/*", "x/yaaf/a", false},
		{"main", "main", true}, {"main", "main2", false}, {"*", "main", true}, {"a*a", "a", false}, {"a*b*c", "a-b-c", true}, {"a*b*c", "acb", false}, {"a*bc*c", "abc", false},
	} {
		if got := (Repository{Push: []string{c.pattern}}).MayPush(c.branch); got != c.want {
			t.Errorf("%s, %s: %v", c.pattern, c.branch, got)
		}
	}
	if (Repository{}).MayPush("x") {
		t.Error("without a pattern")
	}
}

func TestNarrowPush(t *testing.T) {
	for _, c := range []struct {
		repo    Repository
		allowed string
		want    string // "error" if it goes beyond allowed
	}{
		{Repository{}, "yaaf/*", "yaaf/*"},
		{Repository{ReadOnly: true}, "yaaf/*", ""},
		{Repository{Push: []string{"yaaf/docs-*"}}, "yaaf/*", "yaaf/docs-*"},
		{Repository{Push: []string{"yaaf/x", "main"}}, "yaaf/*", "error"},
		{Repository{Push: []string{"*"}}, "yaaf/*", "error"},
		{Repository{Push: []string{"y*"}}, "yaaf/*", "error"},
		{Repository{Push: []string{"*/x"}}, "yaaf/*", "error"},
		{Repository{Push: []string{"yaaf/x"}}, "", "error"},
		{Repository{}, "", ""},
	} {
		got, err := c.repo.NarrowPush(strings.Fields(c.allowed))
		if have := strings.Join(got, " "); (err != nil) != (c.want == "error") || (err == nil && have != c.want) {
			t.Errorf("%+v within %q: %q, %v", c.repo, c.allowed, have, err)
		}
	}
}
