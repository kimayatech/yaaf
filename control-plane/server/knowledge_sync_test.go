package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/knowledge"
)

// docsHost is a Git host with one private repository, acme/shop, that takes the password
// "secret". It can only send whole commits if plain is set.
type docsHost struct {
	t    *testing.T
	url  string
	work string // a clone to change it in

	mu    sync.Mutex
	posts int
	sent  int64
}

func (h *docsHost) git(args ...string) string {
	h.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = h.work
	out, err := cmd.CombinedOutput()
	if err != nil {
		h.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (h *docsHost) commit(files map[string]string) {
	h.t.Helper()
	for name, text := range files {
		p := filepath.Join(h.work, name)
		if text == "" {
			_ = os.Remove(p)
			continue
		}
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			h.t.Fatal(err)
		}
	}
	h.git("add", "-A")
	h.git("commit", "-qm", "change")
	h.git("push", "-q", "origin", "HEAD")
}

func newDocsHost(t *testing.T, plain bool) *docsHost {
	exe, err := exec.LookPath("git")
	if err != nil {
		t.Skip("needs git")
	}
	root := t.TempDir()
	h := &docsHost{t: t, work: filepath.Join(root, "work")}
	_ = os.MkdirAll(h.work, 0o755)
	bare := filepath.Join(root, "acme", "shop.git")
	h.git("init", "-q", "--bare", bare)
	if !plain {
		h.git("--git-dir="+bare, "config", "uploadpack.allowFilter", "true")
		h.git("--git-dir="+bare, "config", "uploadpack.allowAnySHA1InWant", "true")
	}
	h.git("init", "-q")
	h.git("remote", "add", "origin", bare)
	backend := &cgi.Handler{Path: exe, Args: []string{"http-backend"}, InheritEnv: []string{"PATH"}, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=x"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pass, _ := r.BasicAuth(); pass != "secret" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost {
			h.mu.Lock()
			h.posts++
			h.mu.Unlock()
		}
		if r.ContentLength < 0 { // CGI needs the length
			b, _ := io.ReadAll(r.Body)
			r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
		}
		backend.ServeHTTP(&countingWriter{w, h}, r)
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL + "/acme/shop"
	return h
}

type countingWriter struct {
	http.ResponseWriter
	h *docsHost
}

func (c *countingWriter) Write(p []byte) (int, error) {
	c.h.mu.Lock()
	c.h.sent += int64(len(p))
	c.h.mu.Unlock()
	return c.ResponseWriter.Write(p)
}

// names lists a source's documents.
func (e *testEnv) names(t *testing.T, source string) string {
	t.Helper()
	var out []string
	for _, d := range e.want(t, 200, "GET", source+"/documents", nil)["documents"].([]any) {
		out = append(out, d.(map[string]any)["name"].(string))
	}
	return strings.Join(out, " ")
}

func (e *testEnv) syncOf(t *testing.T, source string) map[string]any {
	t.Helper()
	base, id, _ := strings.Cut(source, "/sources/")
	for _, s := range e.want(t, 200, "GET", base, nil)["sources"].([]any) {
		if s := s.(map[string]any); s["id"] == id {
			return s["sync"].(map[string]any)
		}
	}
	t.Fatalf("no source %s", source)
	return nil
}

func TestKnowledgeFromARepository(t *testing.T) {
	for _, plain := range []bool{false, true} {
		t.Run(fmt.Sprintf("whole commits only %v", plain), func(t *testing.T) { knowledgeFromARepository(t, plain) })
	}
}

func knowledgeFromARepository(t *testing.T, plain bool) {
	host := newDocsHost(t, plain)
	e := newTestEnv(t)
	e.srv.AllowPrivateProbes = true
	e.persistIn(enterprise.NewMemoryPersistence())
	ctx := context.Background()
	host.commit(map[string]string{
		"README.md":              "# Shop\nThe quokka shop.",
		"docs/refunds.md":        "# Refunds\nQuokka money comes back in 40 days.",
		"docs/deep/page.html":    "<title>Deep</title><p>A quokka page",
		"docs/strange name ü.md": "# Strange\nquokka",
		"docs/code.go":           "package quokka",
		"docs/bad.md":            "\xff\xfe\x00",
		"docs/empty.md":          " \n",
		"big.bin":                strings.Repeat("0123456789abcdef", 1<<16) + fmt.Sprint(time.Now()),
	})
	if err := os.Symlink("/etc/passwd", filepath.Join(host.work, "docs", "link.md")); err != nil {
		t.Fatal(err)
	}
	host.commit(nil)

	c := "/v1/knowledge/" + e.want(t, 201, "POST", "/v1/knowledge", map[string]any{"name": "Docs"})["id"].(string)
	for _, bad := range []map[string]any{
		{"kind": "git"}, {"kind": "git", "git": map[string]any{"url": "nonsense"}},
		{"kind": "git", "git": map[string]any{"url": host.url, "branch": "--upload-pack=x"}},
		{"kind": "git", "git": map[string]any{"url": host.url, "folder": "../x"}},
		{"kind": "git", "git": map[string]any{"url": host.url, "files": []string{"[x"}}},
		{"kind": "pages"}, {"kind": "pages", "pages": []string{"file:///etc/passwd"}},
	} {
		bad["name"] = "x"
		e.want(t, 400, "POST", c+"/sources", bad)
	}
	source := c + "/sources/" + e.want(t, 201, "POST", c+"/sources", map[string]any{"name": "Guides", "kind": "git", "git": map[string]any{"url": host.url, "folder": "docs/"}})["id"].(string)
	if y := e.syncOf(t, source); y["running"] != true {
		t.Errorf("before: %v", y)
	}
	e.srv.syncDue(ctx)
	if y := e.syncOf(t, source); y["running"] != false || !strings.Contains(fmt.Sprint(y["error"]), "no Git access for it") || e.names(t, source) != "" {
		t.Errorf("without a credential: %v", y)
	}

	e.want(t, 201, "POST", "/v1/git-access", map[string]any{"kind": "token", "token": "secret", "repositories": []string{strings.TrimSuffix(host.url, "shop") + "*"}})
	missing := strings.TrimSuffix(host.url, "shop") + "missing"
	wrong := c + "/sources/" + e.want(t, 201, "POST", c+"/sources", map[string]any{"name": "Wrong", "kind": "git", "git": map[string]any{"url": missing}})["id"].(string)
	e.srv.syncDue(ctx)
	if why := fmt.Sprint(e.syncOf(t, wrong)["error"]); !strings.Contains(why, missing) || strings.Contains(why, "/git/") {
		t.Errorf("a repository that isn't there: %s", why)
	}
	e.want(t, 204, "DELETE", wrong, nil)
	refresh := func() map[string]any {
		t.Helper()
		e.want(t, 202, "POST", source+"/refresh", nil)
		e.srv.syncDue(ctx)
		return e.syncOf(t, source)
	}
	y := refresh()
	if y["error"] != nil || y["branch"] != "main" || y["skipped"] != 1.0 || !strings.Contains(fmt.Sprint(y["skippedWhy"]), "docs/bad.md") {
		t.Errorf("%v", y)
	}
	if got := e.names(t, source); got != "docs/deep/page.html docs/refunds.md docs/strange name ü.md" {
		t.Errorf("%q", got)
	}
	host.mu.Lock()
	if !plain && host.sent > 1<<19 {
		t.Errorf("%d bytes were sent, with a file that nobody wants", host.sent)
	}
	host.mu.Unlock()
	hits := e.want(t, 200, "POST", c+"/search", map[string]any{"query": "money back"})["hits"].([]any)
	if len(hits) != 1 || hits[0].(map[string]any)["url"] != host.url+"/blob/main/docs/refunds.md" {
		t.Errorf("%v", hits)
	}
	e.uploadDocument(t, 409, source, "x.md", "text/plain", "x")
	doc := e.want(t, 200, "GET", source+"/documents", nil)["documents"].([]any)[0].(map[string]any)["id"].(string)
	e.want(t, 409, "DELETE", source+"/documents/"+doc, nil)

	// Nothing has changed, so nothing is downloaded.
	host.mu.Lock()
	posts := host.posts
	host.mu.Unlock()
	if y := refresh(); y["skipped"] != 1.0 || y["error"] != nil {
		t.Errorf("%v", y)
	}
	host.mu.Lock()
	if host.posts-posts > 1 { // ls-remote with version 2 of the protocol
		t.Errorf("%d requests", host.posts-posts)
	}
	host.mu.Unlock()

	// One file changes, one moves and one disappears.
	host.commit(map[string]string{"docs/refunds.md": "# Refunds\nQuokka money comes back in 90 days.", "docs/bad.md": "", "docs/deep/page.html": "", "docs/moved.md": "# Moved\nA quokka page"})
	if y := refresh(); y["skipped"] != nil || y["error"] != nil {
		t.Errorf("%v", y)
	}
	if got := e.names(t, source); got != "docs/moved.md docs/refunds.md docs/strange name ü.md" {
		t.Errorf("%q", got)
	}
	if hits := e.want(t, 200, "POST", c+"/search", map[string]any{"query": "90 days"})["hits"].([]any); len(hits) != 1 {
		t.Errorf("%v", hits)
	}

	// The documents stay while the host refuses.
	host.commit(map[string]string{"docs/new.md": "new"})
	access := e.want(t, 200, "GET", "/v1/git-access", nil)["gitAccess"].([]any)[0].(map[string]any)["id"].(string)
	e.want(t, 204, "DELETE", "/v1/git-access/"+access, nil)
	if y := refresh(); y["error"] == nil || strings.Count(e.names(t, source), "docs/") != 3 {
		t.Errorf("%v", y)
	}

	// A source that is deleted stays deleted.
	src, err := e.srv.Governance.KnowledgeSourceByID(source[strings.LastIndex(source, "/")+1:])
	if err != nil {
		t.Fatal(err)
	}
	was, err := e.srv.Governance.ChangeSync(src.ID, func(*knowledge.Sync) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	e.want(t, 204, "DELETE", source, nil)
	e.srv.syncSource(ctx, src, was)
	if left, err := e.srv.Governance.KnowledgeSyncs(""); err != nil || len(left) != 0 {
		t.Errorf("%v %v", left, err)
	}
	if n, _, err := e.srv.Knowledge.Usage(ctx, defaultTenant); err != nil || n != 0 {
		t.Errorf("%d documents, %v", n, err)
	}
}

func TestKnowledgeSyncIsDoneByOne(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateProbes = true
	e.persistIn(enterprise.NewMemoryPersistence())
	var mu sync.Mutex
	asked := 0
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked++
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		fmt.Fprint(w, "<title>Page</title><p>quokka")
	}))
	defer site.Close()
	c := "/v1/knowledge/" + e.want(t, 201, "POST", "/v1/knowledge", map[string]any{"name": "Site"})["id"].(string)
	e.want(t, 201, "POST", c+"/sources", map[string]any{"name": "Pages", "kind": "pages", "pages": []string{site.URL, " " + site.URL}})
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() { e.srv.syncDue(context.Background()) })
	}
	wg.Wait()
	if asked != 1 {
		t.Errorf("asked %d times", asked)
	}
}

func TestKnowledgeFromWebPages(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	var mu sync.Mutex
	answers := map[string]int{}
	text := "Quokkas eat leaves."
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if code := answers[r.URL.Path]; code != 0 {
			http.Error(w, "secret details", code)
			return
		}
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/food", http.StatusFound)
			return
		}
		fmt.Fprintf(w, "<title>Page %s</title><p>%s", r.URL.Path, text)
	}))
	defer site.Close()
	c := "/v1/knowledge/" + e.want(t, 201, "POST", "/v1/knowledge", map[string]any{"name": "Site"})["id"].(string)
	source := c + "/sources/" + e.want(t, 201, "POST", c+"/sources", map[string]any{"name": "Pages", "kind": "pages",
		"pages": []string{site.URL + "/food", site.URL + "/old", site.URL + "/gone", site.URL + "/down"}})["id"].(string)
	refresh := func() map[string]any {
		t.Helper()
		e.want(t, 202, "POST", source+"/refresh", nil)
		e.srv.syncDue(context.Background())
		return e.syncOf(t, source)
	}
	if y := refresh(); y["skipped"] != 4.0 || e.names(t, source) != "" {
		t.Errorf("a private address: %v", y)
	}
	e.srv.AllowPrivateProbes = true
	if y := refresh(); y["skipped"] != nil || y["error"] != nil || len(strings.Fields(e.names(t, source))) != 4 {
		t.Errorf("%v %s", y, e.names(t, source))
	}
	mu.Lock()
	answers["/gone"], answers["/down"], text = 404, 503, "Quokkas eat grass."
	mu.Unlock()
	y := refresh()
	if y["skipped"] != 2.0 || strings.Contains(fmt.Sprint(y), "secret") {
		t.Errorf("%v", y)
	}
	if got := strings.Fields(e.names(t, source)); len(got) != 3 || slices.ContainsFunc(got, func(n string) bool { return strings.HasSuffix(n, "/gone") }) {
		t.Errorf("%v", got)
	}
	hits := e.want(t, 200, "POST", c+"/search", map[string]any{"query": "grass"})["hits"].([]any)
	if len(hits) != 2 || hits[0].(map[string]any)["url"] != site.URL+"/food" {
		t.Errorf("%v", hits)
	}
}

func TestKnowledgeHearsPushes(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	c := "/v1/knowledge/" + e.want(t, 201, "POST", "/v1/knowledge", map[string]any{"name": "Docs"})["id"].(string)
	add := func(url, branch string) string {
		return e.want(t, 201, "POST", c+"/sources", map[string]any{"name": url + branch, "kind": "git", "git": map[string]any{"url": url, "branch": branch}})["id"].(string)
	}
	all := []string{add("github.com/Acme/Shop", ""), add("github.com/acme/shop", "next"), add("github.com/acme/other", ""), add("gitlab.com/acme/shop", "")}
	later := time.Now().Add(time.Hour).UTC()
	a := enterprise.GitAccess{TenantID: defaultTenant, Kind: enterprise.GitAccessGitHubApp, Repositories: []string{"github.com/acme/*"}}
	for name, tc := range map[string]struct{ event, ref, want string }{
		"main":       {"push", "refs/heads/main", "0"},
		"next":       {"push", "refs/heads/next", "1"},
		"a tag":      {"push", "refs/tags/main", ""},
		"not a push": {"create", "refs/heads/main", ""},
	} {
		for _, id := range all {
			if _, err := e.srv.Governance.ChangeSync(id, func(y *knowledge.Sync) error { y.Next = later; return nil }); err != nil {
				t.Fatal(err)
			}
		}
		var event any
		_ = json.Unmarshal(fmt.Appendf(nil, `{"ref":%q,"repository":{"full_name":"acme/shop","default_branch":"main"}}`, tc.ref), &event)
		if err := e.srv.knowledgeHearsPush(a, tc.event, event); err != nil {
			t.Fatal(err)
		}
		got := ""
		for i, id := range all {
			if y, err := e.srv.Governance.ChangeSync(id, func(*knowledge.Sync) error { return enterprise.ErrUnchanged }); y.Next.Before(later) {
				got += fmt.Sprint(i)
			} else if err == nil {
				t.Error("changed")
			}
		}
		if got != tc.want {
			t.Errorf("%s: %q", name, got)
		}
	}
}
