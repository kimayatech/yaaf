package gitproxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/spec"
)

// lab is a real Git server that wants a token, and the proxy in front of it.
type lab struct {
	t           *testing.T
	root        string // the server's repositories
	host, proxy *httptest.Server
	p           *Proxy

	mu       sync.Mutex
	token    string // what the server takes
	give     string // what the broker gives
	asked    int
	requests []string // that reached the server
	pushed   []Update
	refused  []string
}

func newLab(t *testing.T) *lab {
	exe, err := exec.LookPath("git")
	if err != nil {
		t.Skip("needs git")
	}
	l := &lab{t: t, root: t.TempDir(), token: "secret-1", give: "secret-1"}
	backend := &cgi.Handler{Path: exe, Args: []string{"http-backend"}, Env: []string{"GIT_PROJECT_ROOT=" + l.root, "GIT_HTTP_EXPORT_ALL=1", "REMOTE_USER=x"}}
	l.host = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.requests = append(l.requests, r.Method+" "+r.URL.RequestURI())
		_, pass, _ := r.BasicAuth()
		ok := pass == l.token
		l.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/old/") {
			http.Redirect(w, r, strings.Replace(r.URL.RequestURI(), "/old/", "/acme/", 1), http.StatusMovedPermanently)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/away/") {
			http.Redirect(w, r, "http://elsewhere.test"+r.URL.RequestURI(), http.StatusFound)
			return
		}
		if !ok && !strings.HasPrefix(r.URL.Path, "/public/") {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		if r.ContentLength < 0 { // CGI needs the length
			b, _ := io.ReadAll(r.Body)
			r.Body, r.ContentLength, r.TransferEncoding = io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(l.host.Close)
	l.p = New(true)
	l.p.transport = http.DefaultTransport // this machine is out of reach otherwise
	l.proxy = httptest.NewServer(l.p)
	t.Cleanup(l.proxy.Close)
	for _, name := range []string{"acme/shop", "acme/other", "public/lib"} {
		bare := filepath.Join(l.root, name)
		l.git("", "init", "-q", "--bare", "-b", "main", bare)
		l.git(bare, "config", "http.receivepack", "true")
		l.git(bare, "config", "receive.advertisePushOptions", "true")
		work := t.TempDir()
		l.git("", "clone", "-q", bare, work)
		write(t, filepath.Join(work, "a.txt"), "one\n")
		l.git(work, "add", ".")
		l.git(work, "commit", "-qm", "first")
		l.git(work, "push", "-q", "origin", "HEAD:main")
	}
	return l
}

func write(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (l *lab) PullRequestCredential(context.Context, string, string) (Credential, error) {
	return Credential{}, errors.New("not here")
}

func (l *lab) RepositoryCredential(_ context.Context, runID, url string, again bool) (Credential, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked++
	if runID != "run_1" {
		return Credential{}, errors.New("which run?")
	}
	if again {
		l.give = l.token
	}
	if strings.Contains(url, "/public/") {
		return Credential{}, nil
	}
	return Credential{Token: l.give}, nil
}

func (l *lab) url(name string) string { return l.host.URL + "/" + name }

func (l *lab) register(repos ...spec.Repository) (env []string, end func()) {
	l.t.Helper()
	if err := l.p.Check(repos); err != nil {
		l.t.Fatal(err)
	}
	token, end := l.p.Register(Run{ID: "run_1", Repositories: repos, Broker: l,
		Pushed:  func(_ spec.Repository, u []Update) { l.mu.Lock(); l.pushed = append(l.pushed, u...); l.mu.Unlock() },
		Refused: func(_ spec.Repository, why string) { l.mu.Lock(); l.refused = append(l.refused, why); l.mu.Unlock() },
	})
	at := l.proxy.URL + Path
	return []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http." + at + ".extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer " + token,
		"GIT_CONFIG_KEY_1=url." + at + strings.TrimPrefix(l.host.URL, "http://") + "/.insteadOf", "GIT_CONFIG_VALUE_1=" + l.host.URL + "/",
	}, end
}

func (l *lab) try(env []string, dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + l.root, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com",
	}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (l *lab) git(dir string, args ...string) string { return l.do(nil, dir, args...) }

func (l *lab) do(env []string, dir string, args ...string) string {
	l.t.Helper()
	out, err := l.try(env, dir, args...)
	if err != nil {
		l.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(out)
}

func (l *lab) fails(env []string, dir, want string, args ...string) {
	l.t.Helper()
	out, err := l.try(env, dir, args...)
	if err == nil || !strings.Contains(out, want) {
		l.t.Errorf("git %s: %v, want %q in\n%s", strings.Join(args, " "), err, want, out)
	}
	if strings.Contains(out, "secret-") {
		l.t.Errorf("git %s shows the credential:\n%s", strings.Join(args, " "), out)
	}
}

func (l *lab) commit(dir, file, text string) {
	l.t.Helper()
	write(l.t, filepath.Join(dir, file), text)
	l.git(dir, "add", ".")
	l.git(dir, "commit", "-qm", file)
}

func TestCloneAndPush(t *testing.T) {
	l := newLab(t)
	env, end := l.register(spec.Repository{URL: l.url("acme/shop"), Push: []string{"yaaf/*", "fix-*"}})
	work := filepath.Join(t.TempDir(), "shop")
	l.do(env, "", "clone", "-q", l.url("acme/shop"), work)
	if got := l.git(work, "remote", "get-url", "origin"); got != l.url("acme/shop") {
		t.Errorf("origin is %s", got)
	}
	l.git(work, "checkout", "-qb", "yaaf/one/two")
	l.commit(work, "b.txt", "two\n")
	l.do(env, work, "push", "origin", "HEAD")
	head := l.git(work, "rev-parse", "HEAD")
	bare := filepath.Join(l.root, "acme/shop")
	if got := l.git(bare, "rev-parse", "yaaf/one/two"); got != head {
		t.Errorf("the server has %s, not %s", got, head)
	}
	// More than Git sends at once: it asks first whether it may, and then sends it in pieces.
	l.commit(work, "big", strings.Repeat("0123456789", 300_000)+t.TempDir())
	l.do(env, work, "-c", "http.postBuffer=65536", "-c", "core.compression=0", "push", "origin", "HEAD", "HEAD:fix-1")
	l.do(env, work, "push", "origin", ":fix-1")

	const only = "this agent may only push yaaf/*, fix-*"
	l.fails(env, work, "main (yaaf: "+only, "push", "origin", "HEAD:main")
	l.fails(env, work, only, "push", "origin", "+HEAD:refs/heads/main")
	l.fails(env, work, only, "push", "origin", ":main")
	l.fails(env, work, only, "push", "origin", "HEAD:refs/tags/v1")
	l.fails(env, work, only, "push", "origin", "HEAD:refs/for/main")
	l.fails(env, work, "push options don't work through yaaf", "push", "-o", "merge_request.create", "origin", "HEAD:yaaf/three")
	// One that is allowed doesn't take the others along, nor get there itself.
	l.fails(env, work, "fix-2 (yaaf", "push", "origin", "HEAD:fix-2", "HEAD:main")
	if out, err := l.try(nil, bare, "rev-parse", "--verify", "fix-2"); err == nil {
		t.Errorf("fix-2 is there: %s", out)
	}
	if n := l.git(bare, "rev-list", "--count", "main"); n != "1" {
		t.Errorf("main has %s commits", n)
	}
	end() // waits for what is in progress
	if len(l.pushed) != 4 || l.pushed[0] != (Update{"yaaf/one/two", head, true}) || l.pushed[1].Created || l.pushed[2].Branch != "fix-1" || l.pushed[3] != (Update{Branch: "fix-1"}) {
		t.Errorf("pushed: %+v", l.pushed)
	}
	if len(l.refused) != 7 || !strings.Contains(l.refused[3], "the tag v1") {
		t.Errorf("refused: %q", l.refused)
	}
	l.fails(env, work, "this Git access has ended", "fetch")
}

func TestWhatASandboxCantReach(t *testing.T) {
	l := newLab(t)
	env, end := l.register(
		spec.Repository{URL: l.url("acme/shop")},
		spec.Repository{URL: l.url("away/x")},
		spec.Repository{URL: l.url("acme/none"), Push: []string{"*"}},
		spec.Repository{URL: l.url("public/none"), Path: "public"})
	defer end()
	dir := t.TempDir()
	l.fails(env, dir, "isn't one of this agent's repositories", "clone", l.url("acme/other"))
	l.fails(env, dir, "isn't one of this agent's repositories", "clone", l.url("acme/shop/../other"))
	l.fails(env, dir, "sends Git to another host", "clone", l.url("away/x"))
	l.fails(env, dir, "the workspace's Git access for it was refused, or doesn't cover it", "clone", l.url("acme/none"))
	l.fails(env, dir, "it doesn't exist or isn't public", "clone", l.url("public/none"))
	work := filepath.Join(dir, "shop")
	l.do(env, "", "clone", "-q", "--depth", "1", l.url("acme/shop"), work)
	l.fails(env, work, "this agent may not push to "+l.url("acme/shop"), "push", "origin", "HEAD:yaaf/x")

	before := len(l.requests)
	for _, path := range []string{"acme/shop/info/refs", "acme/shop/HEAD", "acme/shop/objects/info/packs", "acme/shop/info/lfs/objects/batch", "acme/shop/git-receive-pack", "acme/shop/git-upload-archive", "api/v3/user"} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut} {
			req, _ := http.NewRequest(method, l.proxy.URL+Path+strings.TrimPrefix(l.host.URL, "http://")+"/"+path, strings.NewReader("0000"))
			req.Header.Set("Authorization", strings.TrimPrefix(env[2], "GIT_CONFIG_VALUE_0=Authorization: "))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode < 400 {
				t.Errorf("%s %s: %d", method, path, resp.StatusCode)
			}
		}
	}
	// What a server takes that isn't how Git writes it.
	change := strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/x\x00"
	for caps, want := range map[string]string{
		" report-status push-options": "ng refs/heads/x yaaf: push options", " report-status push-options=1": "ng refs/heads/x yaaf: push options", " report-status push-options\x00x": "push", " report-status\tpush-options": "push",
		" report-status\x00push-options": "push", "report-status new-thing": "new-thing", " report-status side-band-64k=1": "side-band-64k=1", " report-status=1": "report-status=1", " quiet": "report", "": "report",
	} {
		req, _ := http.NewRequest(http.MethodPost, l.proxy.URL+Path+strings.TrimPrefix(l.host.URL, "http://")+"/acme/none/git-receive-pack", strings.NewReader(packet(change+caps)+"0000"+packet("merge_request.create")+"0000"))
		req.Header.Set("Authorization", strings.TrimPrefix(env[2], "GIT_CONFIG_VALUE_0=Authorization: "))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := io.ReadAll(resp.Body); (resp.StatusCode != http.StatusBadRequest && want != "ng refs/heads/x yaaf: push options") || !strings.Contains(string(b), want) {
			t.Errorf("%q: %d %s", caps, resp.StatusCode, b)
		}
		resp.Body.Close()
	}
	// An encoding that the server might undo, and this proxy doesn't.
	req, _ := http.NewRequest(http.MethodPost, l.proxy.URL+Path+strings.TrimPrefix(l.host.URL, "http://")+"/acme/none/git-receive-pack", strings.NewReader("0000"))
	req.Header.Set("Authorization", strings.TrimPrefix(env[2], "GIT_CONFIG_VALUE_0=Authorization: "))
	req.Header.Set("Content-Encoding", "deflate")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("a push with an encoding: %v %v", resp, err)
	}
	if len(l.requests) != before { // none of these
		t.Errorf("reached the server: %q", l.requests[before:])
	}
}

// A sandbox can be lost while its connection stays open.
func TestEndDoesntWaitForAStalledPush(t *testing.T) {
	l := newLab(t)
	refused := packet(strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/main\x00report-status")
	for what, sent := range map[string]string{"in the list": "00", "in a refused push": refused + "0000", "in one that is passed on": strings.Replace(refused, "main", "fix1", 1) + "0000PACK"} {
		env, end := l.register(spec.Repository{URL: l.url("acme/shop"), Push: []string{"fix*"}})
		in, out := io.Pipe()
		req, _ := http.NewRequest(http.MethodPost, l.proxy.URL+Path+strings.TrimPrefix(l.host.URL, "http://")+"/acme/shop/git-receive-pack", in)
		req.Header.Set("Authorization", strings.TrimPrefix(env[2], "GIT_CONFIG_VALUE_0=Authorization: "))
		go func() {
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
		_, _ = io.WriteString(out, sent)
		time.Sleep(50 * time.Millisecond) // the proxy waits for more
		done := make(chan struct{})
		go func() { end(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("%s: end still waits", what)
		}
		out.Close()
	}
}

func TestAPushWhoseClientLeavesIsReported(t *testing.T) {
	l := newLab(t)
	env, end := l.register(spec.Repository{URL: l.url("acme/shop"), Push: []string{"yaaf/*"}})
	defer end()
	work := filepath.Join(t.TempDir(), "shop")
	l.do(env, "", "clone", "-q", l.url("acme/shop"), work)
	hook, started := filepath.Join(l.root, "acme/shop/hooks/pre-receive"), filepath.Join(l.root, "started")
	write(t, hook, "#!/bin/sh\ntouch "+started+"\nsleep 1\n")
	if err := os.Chmod(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	head := l.git(work, "rev-parse", "HEAD")
	list := packet(strings.Repeat("0", 40)+" "+head+" refs/heads/yaaf/x\x00 report-status") + "0000"
	pack, err := exec.Command("sh", "-c", "echo "+head+" | git -C "+work+" pack-objects --revs --stdout -q").Output()
	if err != nil {
		t.Fatal(err)
	}
	ctx, leave := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, l.proxy.URL+Path+strings.TrimPrefix(l.host.URL, "http://")+"/acme/shop/git-receive-pack", strings.NewReader(list+string(pack)))
	req.Header.Set("Authorization", strings.TrimPrefix(env[2], "GIT_CONFIG_VALUE_0=Authorization: "))
	req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	go func() {
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(started); err == nil {
				break
			}
		}
		leave()
	}()
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("the push ended before the client left")
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		l.mu.Lock()
		n := len(l.pushed)
		l.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("nobody heard of the push")
		}
	}
}

func TestANewCredentialAndAMovedRepository(t *testing.T) {
	l := newLab(t)
	env, end := l.register(spec.Repository{URL: l.url("old/shop"), Push: []string{"*"}}, spec.Repository{URL: l.url("public/lib")})
	defer end()
	l.do(env, "", "clone", "-q", l.url("public/lib"), filepath.Join(t.TempDir(), "lib"))
	work := filepath.Join(t.TempDir(), "shop")
	l.do(env, "", "clone", "-q", l.url("old/shop"), work)
	l.mu.Lock()
	asked := l.asked
	l.token = "secret-2"
	l.mu.Unlock()
	l.commit(work, "b.txt", "two\n")
	l.do(env, work, "push", "-q", "origin", "HEAD:next")
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.asked != asked+1 {
		t.Errorf("asked %d times, then %d", asked, l.asked)
	}
}

func TestCheckNeedsHTTPS(t *testing.T) {
	if err := New(false).Check([]spec.Repository{{URL: "http://github.com/a/b"}}); err == nil {
		t.Error("http is allowed")
	}
	if err := New(false).Check([]spec.Repository{{URL: "https://github.com/a/b"}}); err != nil {
		t.Error(err)
	}
}
