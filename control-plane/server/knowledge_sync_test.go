package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/kimayatech/yaaf/control-plane/knowledge/filetext"
)

func TestMain(m *testing.M) {
	filetext.Main() // if a test started this program to run git
	os.Exit(m.Run())
}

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
	e.srv.AllowPrivateProbes, e.srv.Program = true, os.Args[0]
	e.persistIn(enterprise.NewMemoryPersistence())
	ctx := context.Background()
	host.commit(map[string]string{
		"README.md":              "# Shop\nThe quokka shop.",
		"docs/refunds.md":        "# Refunds\nQuokka money comes back in 40 days.",
		"docs/deep/page.html":    "<title>Deep</title><p>A quokka page",
		"docs/strange name ü.md": "# Strange\nquokka",
		"docs/code.go":           "package quokka",
		"docs/bad.md":            "\xff\xfe\x00",
		"docs/caf\xe9.md":        "An old name",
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
	if y["error"] != nil || y["branch"] != "main" || y["skipped"] != 2.0 || !strings.Contains(fmt.Sprint(y["skippedWhy"]), "docs/bad.md") || !strings.Contains(fmt.Sprint(y["skippedWhy"]), "isn't in UTF-8") {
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

	// Nothing has changed, so nothing is downloaded, unless someone asks for it.
	host.mu.Lock()
	posts := host.posts
	host.mu.Unlock()
	due := func(source string) map[string]any {
		t.Helper()
		if _, err := e.srv.Governance.ChangeSync(source[strings.LastIndex(source, "/")+1:], func(y *knowledge.Sync) error {
			y.Next = time.Now()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e.srv.syncDue(ctx)
		return e.syncOf(t, source)
	}
	if y := due(source); y["skipped"] != 2.0 || y["error"] != nil {
		t.Errorf("%v", y)
	}
	host.mu.Lock()
	if host.posts-posts > 1 { // ls-remote with version 2 of the protocol
		t.Errorf("%d requests", host.posts-posts)
	}
	host.mu.Unlock()

	// One file changes, one moves and one disappears.
	host.commit(map[string]string{"docs/refunds.md": "# Refunds\nQuokka money comes back in 90 days.", "docs/bad.md": "", "docs/caf\xe9.md": "", "docs/deep/page.html": "", "docs/moved.md": "# Moved\nA quokka page"})
	if y := refresh(); y["skipped"] != nil || y["error"] != nil {
		t.Errorf("%v", y)
	}
	if got := e.names(t, source); got != "docs/moved.md docs/refunds.md docs/strange name ü.md" {
		t.Errorf("%q", got)
	}
	if hits := e.want(t, 200, "POST", c+"/search", map[string]any{"query": "90 days"})["hits"].([]any); len(hits) != 1 {
		t.Errorf("%v", hits)
	}

	// A Word file is read once, and again when it changed.
	word := func(text string) string {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		w, _ := z.Create("word/document.xml")
		_, _ = io.WriteString(w, `<w:document><w:body><w:p><w:r><w:t>`+text+`</w:t></w:r></w:p></w:body></w:document>`)
		_ = z.Close()
		return b.String()
	}
	filed := e.want(t, 201, "POST", c+"/sources", map[string]any{"name": "Files", "kind": "git", "git": map[string]any{"url": host.url, "files": []string{"*.docx"}}})["id"].(string)
	host.commit(map[string]string{"docs/lamps.docx": word("A wombat lamp"), "docs/other.docx": word("Other")})
	e.srv.syncDue(ctx)
	id := knowledge.DocumentID(filed, "docs/lamps.docx")
	first, err := e.srv.Knowledge.Get(ctx, id)
	if err != nil || strings.TrimSpace(first.Text) != "A wombat lamp" || first.FileHash == "" {
		t.Fatalf("%+v %v", first, err)
	}
	reader := e.srv.Files
	e.srv.Files = &filetext.Reader{Program: "false"} // it would fail
	host.commit(map[string]string{"docs/unrelated.md": "x"})
	e.want(t, 202, "POST", c+"/sources/"+filed+"/refresh", nil)
	e.srv.syncDue(ctx)
	if y := e.syncOf(t, c+"/sources/"+filed); y["skipped"] != nil || y["error"] != nil {
		t.Errorf("it read the files again: %v", y)
	}
	e.srv.Files = reader
	host.commit(map[string]string{"docs/lamps.docx": word("A new wombat lamp"), "docs/unrelated.md": ""})
	e.want(t, 202, "POST", c+"/sources/"+filed+"/refresh", nil)
	e.srv.syncDue(ctx)
	if d, err := e.srv.Knowledge.Get(ctx, id); err != nil || strings.TrimSpace(d.Text) != "A new wombat lamp" {
		t.Errorf("%+v %v", d, err)
	}

	// A reader that fails for now loses nothing, and the next sync of the same commit tries again.
	files := c + "/sources/" + filed
	for name, refreshed := range map[string]bool{"by itself": false, "refreshed": true} {
		e.srv.Files = &filetext.Reader{Program: "false"}
		before, _ := e.srv.Knowledge.Get(ctx, id)
		host.commit(map[string]string{"docs/lamps.docx": word("A lamp " + name)})
		if y := due(files); y["skipped"] != 1.0 || y["error"] != nil {
			t.Errorf("%s: %v", name, y)
		}
		if d, err := e.srv.Knowledge.Get(ctx, id); err != nil || d.Text != before.Text {
			t.Errorf("%s: the document is lost: %+v %v", name, d, err)
		}
		e.srv.Files = reader
		if refreshed {
			e.want(t, 202, "POST", files+"/refresh", nil)
		}
		y := due(files)
		if d, err := e.srv.Knowledge.Get(ctx, id); err != nil || strings.TrimSpace(d.Text) != "A lamp "+name || y["skipped"] != nil {
			t.Errorf("%s: %+v %v %v", name, d, err, y)
		}
	}
	e.want(t, 204, "DELETE", files, nil)

	// Files that take too long don't keep the others out, however many they are. Each is tried
	// at most twice a day.
	tried := filepath.Join(t.TempDir(), "tried")
	slow := filepath.Join(t.TempDir(), "slow")
	// Files with WAIT in them fail, as if they took too long. This program reads the others.
	script := "#!/bin/sh\nf=$(mktemp)\ncat > $f\nif grep -aq WAIT $f; then echo >> " + tried + "; exit 1; fi\nexec " + os.Args[0] + " \"$@\" < $f\n"
	if err := os.WriteFile(slow, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	stored := func(text string) string { // not compressed, for the script
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		w, _ := z.CreateHeader(&zip.FileHeader{Name: "word/document.xml", Method: zip.Store})
		_, _ = io.WriteString(w, `<w:document><w:body><w:p><w:r><w:t>`+text+`</w:t></w:r></w:p></w:body></w:document>`)
		_ = z.Close()
		return b.String()
	}
	count := func() int {
		b, _ := os.ReadFile(tried)
		return len(b)
	}
	e.srv.Files = &filetext.Reader{Program: slow, MaxText: knowledge.MaxText}
	many := map[string]string{"slow/z.docx": stored("A good file"), "slow/z.md": "Good too"}
	for i := range 7 {
		many[fmt.Sprintf("slow/a%d.docx", i)] = stored(fmt.Sprint("WAIT ", i))
	}
	host.commit(many)
	files = c + "/sources/" + e.want(t, 201, "POST", c+"/sources", map[string]any{"name": "Slow", "kind": "git", "git": map[string]any{"url": host.url, "folder": "slow", "files": []string{"*.docx", "*.md"}}})["id"].(string)
	for i, want := range []struct {
		tried int
		names string
	}{{3, "slow/z.md"}, {6, "slow/z.md"}, {7, "slow/z.docx slow/z.md"}, {10, "slow/z.docx slow/z.md"}, {10, "slow/z.docx slow/z.md"}} {
		if y := due(files); y["error"] != nil || count() != want.tried || e.names(t, files) != want.names {
			t.Errorf("sync %d: %d tried, %q, %v", i, count(), e.names(t, files), y)
		}
	}
	// Commits don't change that.
	for i := range 6 {
		host.commit(map[string]string{"slow/new.docx": stored(fmt.Sprint("New ", i))})
		due(files)
	}
	if got := e.names(t, files); count() != 14 || got != "slow/new.docx slow/z.docx slow/z.md" {
		t.Errorf("%d tried, %q", count(), got)
	}
	e.want(t, 202, "POST", files+"/refresh", nil)
	if due(files); count() != 17 {
		t.Errorf("refreshed: %d tried", count())
	}
	// Nor does a list that is full.
	id = files[strings.LastIndex(files, "/")+1:]
	if _, err := e.srv.Governance.ChangeSync(id, func(y *knowledge.Sync) error {
		y.Commit, y.Unfinished, y.Slow = "", false, map[string]int{}
		for i := range slowMax {
			y.Slow[fmt.Sprint(i)] = 2
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if y := due(files); count() != 20 || y["error"] != nil {
		t.Errorf("a full list: %d tried, %v", count(), y)
	}
	e.srv.Files = reader
	e.want(t, 204, "DELETE", files, nil)

	// While a part of a document isn't saved, each sync reads the same commit again.
	index := &partialIndex{Index: e.srv.Knowledge}
	e.srv.Knowledge = index
	host.commit(map[string]string{"docs/other.md": "other"})
	refresh()
	refresh()
	index.whole = true
	refresh()
	if index.puts != 2 {
		t.Errorf("saved %d times", index.puts)
	}
	if y := refresh(); index.puts != 2 || y["commit"] == nil {
		t.Errorf("saved %d times: %v", index.puts, y)
	}
	e.srv.Knowledge = index.Index
	host.commit(map[string]string{"docs/other.md": ""})
	refresh()

	// By itself, it does so once, and then after a day.
	index.whole, index.puts = false, 0
	e.srv.Knowledge = index
	host.commit(map[string]string{"docs/other.md": "another"})
	id = source[strings.LastIndex(source, "/")+1:]
	for i, want := range []int{1, 2, 2, 3} {
		if _, err := e.srv.Governance.ChangeSync(id, func(y *knowledge.Sync) error {
			if y.Next = time.Now(); i == 3 {
				y.RepairAt = y.RepairAt.Add(-repairEvery)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if e.srv.syncDue(ctx); index.puts != want {
			t.Errorf("sync %d: saved %d times, want %d", i, index.puts, want)
		}
	}
	host.commit(map[string]string{"docs/other.md": ""})
	refresh()

	// In a full workspace, files that moved take the place of the old ones.
	names := e.names(t, source)
	e.srv.Knowledge = fullIndex{index.Index, strings.Count(names, "docs/")}
	host.commit(map[string]string{"docs/moved.md": "", "docs/a new place.md": "# Moved\nA quokka page"})
	if y, now := refresh(), e.names(t, source); y["error"] != nil || !strings.Contains(now, "a new place") || strings.Contains(now, "moved") || strings.Count(now, "docs/") != strings.Count(names, "docs/") {
		t.Errorf("%v %s", y, now)
	}
	e.srv.Knowledge = index.Index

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

// partialIndex says that docs/other.md lacks a part until whole is set, and counts how often it
// is saved.
type partialIndex struct {
	knowledge.Index
	whole bool
	puts  int
}

// fullIndex has room for so many documents.
type fullIndex struct {
	knowledge.Index
	most int
}

func (x fullIndex) Usage(ctx context.Context, tenant string) (int, int64, error) {
	n, bytes, err := x.Index.Usage(ctx, tenant)
	return n + knowledge.MaxDocuments - x.most, bytes, err
}

func (x *partialIndex) Put(ctx context.Context, d knowledge.Document) error {
	if d.Name == "docs/other.md" {
		x.puts++
	}
	return x.Index.Put(ctx, d)
}

func (x *partialIndex) Get(ctx context.Context, id string) (knowledge.Document, error) {
	d, err := x.Index.Get(ctx, id)
	if d.Name == "docs/other.md" && !x.whole {
		d.Hash = ""
	}
	return d, err
}

func (x *partialIndex) List(ctx context.Context, source, after string, limit int) ([]knowledge.Document, error) {
	all, err := x.Index.List(ctx, source, after, limit)
	for i := range all {
		if all[i].Name == "docs/other.md" && !x.whole {
			all[i].Hash = ""
		}
	}
	return all, err
}

// Folders that are all the same make a tiny repository with more files than anyone can list.
func TestKnowledgeFromARepositoryMadeToBeHuge(t *testing.T) {
	host := newDocsHost(t, false)
	host.commit(map[string]string{"small/a.md": "# A\nquokka", "x/a.go": "x"})
	tree := strings.TrimSpace(host.git("rev-parse", "HEAD:x"))
	small := strings.TrimSpace(host.git("rev-parse", "HEAD:small"))
	mktree := func(entries string) string {
		cmd := exec.Command("git", "mktree")
		cmd.Dir, cmd.Stdin = host.work, strings.NewReader(entries)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	for range 10 {
		var entries strings.Builder
		for i := range 10 {
			fmt.Fprintf(&entries, "040000 tree %s\tf%d\n", tree, i)
		}
		tree = mktree(entries.String())
	}
	tree = mktree(fmt.Sprintf("040000 tree %s\thuge\n040000 tree %s\tsmall\n", tree, small))
	host.git("push", "-q", "-f", "origin", strings.TrimSpace(host.git("commit-tree", "-m", "x", tree))+":refs/heads/main")

	e := newTestEnv(t)
	e.srv.AllowPrivateProbes, e.srv.Program = true, os.Args[0]
	e.persistIn(enterprise.NewMemoryPersistence())
	e.want(t, 201, "POST", "/v1/git-access", map[string]any{"kind": "token", "token": "secret", "repositories": []string{host.url}})
	c := "/v1/knowledge/" + e.want(t, 201, "POST", "/v1/knowledge", map[string]any{"name": "Docs"})["id"].(string)
	for folder, want := range map[string]string{"": "more than 500000 files", "small": "<nil>"} {
		source := c + "/sources/" + e.want(t, 201, "POST", c+"/sources", map[string]any{"name": "x" + folder, "kind": "git", "git": map[string]any{"url": host.url, "folder": folder}})["id"].(string)
		e.srv.syncDue(context.Background())
		if y := e.syncOf(t, source); !strings.Contains(fmt.Sprint(y["error"]), want) {
			t.Errorf("folder %q: %v", folder, y)
		}
	}
}

// An instance that stops gives back what it was reading.
func TestKnowledgeSyncEndsWithItsInstance(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateProbes = true
	e.persistIn(enterprise.NewMemoryPersistence())
	asked := make(chan struct{}, 10)
	site := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		<-r.Context().Done()
	}))
	defer site.Close()
	c := "/v1/knowledge/" + e.want(t, 201, "POST", "/v1/knowledge", map[string]any{"name": "Site"})["id"].(string)
	id := e.want(t, 201, "POST", c+"/sources", map[string]any{"name": "Pages", "kind": "pages", "pages": []string{site.URL}})["id"].(string)
	stop := e.srv.WatchKnowledge(context.Background())
	<-asked
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stop(ctx)
	y, err := e.srv.Governance.ChangeSync(id, func(*knowledge.Sync) error { return nil })
	if err != nil || ctx.Err() != nil || !y.Until.IsZero() || y.Next.After(time.Now()) || y.Error != "" {
		t.Errorf("%+v %v", y, err)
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

	// An instance that died in the middle has another one take over, but not before its time.
	left := func(until time.Time) {
		t.Helper()
		all, err := e.srv.Governance.KnowledgeSyncs("")
		if err != nil || len(all) != 1 {
			t.Fatal(all, err)
		}
		if _, err := e.srv.Governance.ChangeSync(all[0].SourceID, func(y *knowledge.Sync) error { y.Until = until; return nil }); err != nil {
			t.Fatal(err)
		}
		e.srv.syncDue(context.Background())
		e.srv.syncDue(context.Background())
	}
	if left(time.Now().Add(time.Minute)); asked != 1 {
		t.Errorf("asked %d times while another is at it", asked)
	}
	if left(time.Now().Add(-time.Second)); asked != 2 {
		t.Errorf("asked %d times after another died", asked)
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

// The pages of a source can be too much to hold at once.
func TestKnowledgePagesAreSavedAsTheyArrive(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	e.srv.AllowPrivateProbes = true
	e.srv.Knowledge = fullIndex{e.srv.Knowledge, 20}
	var mu sync.Mutex
	asked, gone, source := 0, "", ""
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		asked++
		if saved := len(strings.Fields(e.names(t, source))); gone == "" && asked-saved > pagesAtOnce {
			t.Errorf("%d pages asked for, but %d saved", asked, saved)
		}
		if gone != "" && strings.HasSuffix(r.URL.Path, gone) {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, "<p>Page %s", r.URL.Path)
	}))
	defer site.Close()
	var pages []string
	for i := range 20 {
		pages = append(pages, fmt.Sprintf("%s/%d", site.URL, i))
	}
	c := "/v1/knowledge/" + e.want(t, 201, "POST", "/v1/knowledge", map[string]any{"name": "Site"})["id"].(string)
	add := func(pages []string) string {
		return c + "/sources/" + e.want(t, 201, "POST", c+"/sources", map[string]any{"name": pages[0], "kind": "pages", "pages": pages})["id"].(string)
	}
	source = add(pages)
	e.srv.syncDue(context.Background())
	if y := e.syncOf(t, source); y["error"] != nil || asked != 20 || len(strings.Fields(e.names(t, source))) != 20 {
		t.Errorf("%v, %d asked", y, asked)
	}

	// The workspace is full. Another page fits only once one is gone, wherever that is in the list.
	mu.Lock()
	gone = "/19"
	mu.Unlock()
	src, err := e.srv.Governance.KnowledgeSourceByID(source[strings.LastIndex(source, "/")+1:])
	if err != nil {
		t.Fatal(err)
	}
	r := &syncResult{kept: map[string]bool{}}
	src.Pages = append([]string{site.URL + "/new"}, pages...)
	if err := e.srv.syncPages(context.Background(), src, r); err != nil || r.Skipped != 1 {
		t.Errorf("%v %v", err, r.SkippedWhy)
	}
	if got := e.names(t, source); !strings.Contains(got, "/new") || strings.Contains(got, "/19") {
		t.Errorf("%s", got)
	}
	r = &syncResult{kept: map[string]bool{}}
	src.Pages = append([]string{site.URL + "/newer"}, src.Pages...)
	if err := e.srv.syncPages(context.Background(), src, r); !errors.Is(err, enterprise.ErrConflict) {
		t.Errorf("a full workspace: %v", err)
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
