package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/fleet"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

const gitPath = "/v1/git-access"

func agentWith(name string, repos ...map[string]any) map[string]any {
	b := agentBody(name)
	b["runtime"] = map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6", "repositories": repos}
	return b
}

func tokenFor(repos ...string) map[string]any {
	return map[string]any{"kind": "token", "repositories": repos, "token": "secret-token"}
}

func appKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func TestGitAccessLifecycle(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	made := e.want(t, 201, "POST", gitPath, tokenFor("https://github.com/Acme/*"))
	id := made["id"].(string)
	if toJSON(made["repositories"]) != `["github.com/acme/*"]` || toJSON(made["push"]) != `["yaaf/*"]` {
		t.Error(made)
	}
	secret := func() string {
		v, _, _ := e.srv.Vault.GetWorkspaceSecret(context.Background(), gitAccessSecretName(defaultTenant, id))
		return v
	}
	for what, out := range map[string]any{"the entry": made, "the list": e.want(t, 200, "GET", gitPath, nil), "the secrets": e.want(t, 200, "GET", "/v1/secrets", nil)} {
		if strings.Contains(toJSON(out), "secret-token") || (what == "the secrets" && strings.Contains(toJSON(out), id)) {
			t.Errorf("%s shows the credential: %v", what, out)
		}
	}
	e.want(t, 409, "POST", gitPath, tokenFor("github.com/acme/*"))
	for why, body := range map[string]map[string]any{
		"no credential":      {"kind": "token", "repositories": []string{"github.com/x/y"}},
		"the wrong one":      {"kind": "token", "repositories": []string{"github.com/x/y"}, "token": "x", "privateKey": "x"},
		"a bad key":          {"kind": "github_app", "appId": "1", "repositories": []string{"github.com/x/y"}, "privateKey": "x"},
		"a typing slip":      {"kind": "token", "repositories": []string{"github.com/x/y"}, "tokn": "x"},
		"a token with lines": {"kind": "token", "repositories": []string{"github.com/x/y"}, "token": "a\nb"},
	} {
		if resp, out := e.do("POST", gitPath, "", body); resp.StatusCode != 400 {
			t.Errorf("%s: %d %v", why, resp.StatusCode, out)
		}
	}

	// The credential stays when it is left out, but doesn't follow the entry to another host.
	path := gitPath + "/" + id
	if out := e.want(t, 400, "PUT", path, map[string]any{"kind": "token", "repositories": []string{"evil.test/a/b"}}); !strings.Contains(out["error"].(string), "required again") {
		t.Error(out)
	}
	changed := e.want(t, 200, "PUT", path, map[string]any{"kind": "token", "repositories": []string{"github.com/acme/shop"}, "push": []string{}})
	if toJSON(changed["push"]) != "[]" || changed["createdAt"] != made["createdAt"] || secret() != "secret-token" {
		t.Error(changed, secret())
	}
	e.want(t, 200, "PUT", path, map[string]any{"kind": "token", "repositories": []string{"github.com/acme/shop"}, "token": "new"})
	if secret() != "new" {
		t.Error(secret())
	}
	e.want(t, 204, "DELETE", path, nil)
	if secret() != "" || len(e.want(t, 200, "GET", gitPath, nil)["gitAccess"].([]any)) != 0 {
		t.Error("something is left")
	}
	e.want(t, 404, "DELETE", path, nil)
}

func TestGitAccessNeedsAnAdminAndStaysInItsWorkspace(t *testing.T) {
	e := newTestEnv(t)
	g := e.srv.Governance
	g.SetEnforceAuth(true)
	g.RegisterAPIKey("root", enterprise.Principal{Subject: "root@acme.io", Role: enterprise.RoleAdmin})
	if _, err := g.CreateWorkspace(enterprise.Workspace{ID: "acme", Name: "Acme"}); err != nil {
		t.Fatal(err)
	}
	key := func(tenant string, role enterprise.Role) string {
		_, secret, err := g.CreateAPIKeyForTenant(tenant, "k", role, "test")
		if err != nil {
			t.Fatal(err)
		}
		return secret
	}
	want := func(code int, method, path, key string, body any) map[string]any {
		t.Helper()
		resp, out := e.do(method, path, key, body)
		if resp.StatusCode != code {
			t.Errorf("%s %s: got %d, want %d: %v", method, path, resp.StatusCode, code, out)
		}
		return out
	}
	path := gitPath + "/" + want(201, "POST", gitPath, "root", tokenFor("github.com/acme/shop"))["id"].(string)
	want(200, "GET", gitPath, key(defaultTenant, enterprise.RoleViewer), nil)
	dev, acme := key(defaultTenant, enterprise.RoleDeveloper), key("acme", enterprise.RoleAdmin)
	for key, code := range map[string]int{dev: 403, acme: 404} {
		want(code, "PUT", path, key, tokenFor("github.com/acme/shop"))
		want(code, "POST", path+"/test", key, map[string]any{"repository": "github.com/acme/shop"})
		want(code, "DELETE", path, key, nil)
	}
	want(403, "POST", gitPath, dev, tokenFor("github.com/x/y"))
	if got := want(200, "GET", gitPath, acme, nil)["gitAccess"].([]any); len(got) != 0 {
		t.Error(got)
	}
	// What one workspace may push says nothing about another's agents.
	repo := map[string]any{"url": "https://github.com/acme/shop", "push": []string{"yaaf/x"}}
	want(400, "POST", "/v1/agents", acme, agentWith("a", repo))
	want(201, "POST", "/v1/agents", dev, agentWith("a", repo))
	want(201, "POST", gitPath, acme, tokenFor("github.com/acme/shop"))
}

func TestAgentsAndThreadsWithRepositories(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	e.want(t, 201, "POST", gitPath, tokenFor("github.com/acme/*"))
	shop := "https://github.com/acme/shop"
	for why, repo := range map[string]map[string]any{
		"goes beyond that":       {"url": shop, "push": []string{"main"}},
		"may not push to":        {"url": "https://github.com/other/x", "push": []string{"yaaf/x"}},
		"readOnly":               {"url": shop, "push": []string{"yaaf/x"}, "readOnly": true},
		"is not a repository":    {"url": "git@github.com:acme/shop"},
		"can't be the folder of": {"url": shop, "path": "../x"},
	} {
		if out := e.want(t, 400, "POST", "/v1/agents", agentWith("bad", repo)); !strings.Contains(out["error"].(string), why) {
			t.Errorf("%s: %v", why, out)
		}
	}
	none := e.want(t, 201, "POST", "/v1/agents", agentWith("none", map[string]any{"url": shop, "push": []string{}}))["id"].(string)
	rec, _ := e.srv.Store.GetAgent(none)
	if got, err := e.srv.repositoriesForRun(rec.ActiveSpec(), nil, false); err != nil || len(got) != 1 || len(got[0].Push) != 0 {
		t.Errorf("an empty push list: %+v %v", got, err)
	}
	other := agentWith("demo", map[string]any{"url": shop})
	other["runtime"].(map[string]any)["harness"] = "demo"
	e.want(t, 400, "POST", "/v1/agents", other)
	id := e.want(t, 201, "POST", "/v1/agents", agentWith("a", map[string]any{"url": shop}))["id"].(string)
	e.want(t, 400, "PUT", "/v1/agents/"+id, agentWith("a", map[string]any{"url": shop, "push": []string{"main"}}))

	mine := []map[string]any{{"url": "https://github.com/acme/other", "branch": "next"}}
	thread := e.want(t, 201, "POST", "/v1/threads", map[string]any{"agentId": id, "endUserId": "u", "repositories": mine})
	if got := e.want(t, 200, "GET", "/v1/threads/"+thread["id"].(string), nil); !strings.Contains(toJSON(got["repositories"]), "acme/other") {
		t.Error(got)
	}
	e.want(t, 400, "POST", "/v1/threads", map[string]any{"agentId": id, "endUserId": "u", "repositories": []map[string]any{{"url": shop, "push": []string{"main"}}}})
	e.want(t, 400, "POST", "/v1/agents/"+id+"/runs", map[string]any{"prompt": "x", "threadId": thread["id"], "repositories": mine})

	tok := e.want(t, 200, "POST", "/v1/auth/end-user-token", map[string]any{"endUserId": "u", "agentIds": []string{id}, "environment": "dev"})["token"].(string)
	for path, body := range map[string]map[string]any{
		"/v1/threads":                {"agentId": id, "repositories": mine},
		"/v1/agents/" + id + "/runs": {"prompt": "x", "repositories": mine},
	} {
		if resp, out := e.do("POST", path, tok, body); resp.StatusCode != 403 || !strings.Contains(toJSON(out), "developer key") {
			t.Errorf("an end user at %s: %d %v", path, resp.StatusCode, out)
		}
	}
}

// gitHub plays GitHub's API and one of its repositories.
type gitHub struct {
	hook      map[string]string // where the app sends its events
	slug      string
	hookFails bool
	*httptest.Server
	mu    sync.Mutex
	asked []string // what tokens were asked for
	key   *rsa.PrivateKey
}

func newGitHub(t *testing.T, e *testEnv) (*gitHub, string) {
	key, text := appKey(t)
	h := &gitHub{key: key}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := func(code int, v any) {
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(v)
		}
		if strings.HasSuffix(r.URL.Path, "/info/refs") {
			if _, pass, _ := r.BasicAuth(); pass != "ghs_acme/shop_write" {
				answer(403, nil)
				return
			}
			w.Header().Set("Content-Type", "application/x-"+r.URL.Query().Get("service")+"-advertisement")
			return
		}
		if h.asApp(w, r) {
			return
		}
		claims := jwt.RegisteredClaims{}
		_, err := jwt.ParseWithClaims(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), &claims, func(*jwt.Token) (any, error) { return &key.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}))
		switch {
		case err != nil || claims.Issuer != "42" || time.Until(claims.ExpiresAt.Time) > 10*time.Minute:
			answer(401, map[string]any{"message": "A JSON web token could not be decoded"})
		case r.Method == "GET" && r.URL.Path == "/repos/acme/shop/installation":
			answer(200, map[string]any{"id": 7, "permissions": map[string]string{"contents": "write", "pull_requests": "write", "checks": "write", "actions": "read"}})
		case r.Method == "GET" && r.URL.Path == "/repos/acme/readable/installation":
			answer(200, map[string]any{"id": 8})
		case r.Method == "GET" && r.URL.Path == "/app":
			answer(200, map[string]any{"slug": cmp.Or(h.slug, "acme-agents"), "html_url": "https://github.com/apps/acme-agents", "events": []string{"issues"}})
		case r.URL.Path == "/app/hook/config":
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.hookFails {
				answer(404, map[string]any{"message": "Not Found"})
				return
			}
			if r.Method == "PATCH" {
				h.hook = map[string]string{}
				_ = json.NewDecoder(r.Body).Decode(&h.hook)
			}
			answer(200, map[string]any{"url": h.hook["url"], "secret": "********"})
		case r.Method == "GET":
			answer(404, map[string]any{"message": "Not Found"})
		default:
			var in struct {
				Repositories []string          `json:"repositories"`
				Permissions  map[string]string `json:"permissions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			ask := fmt.Sprintf("%s %v %v", r.URL.Path, in.Repositories, in.Permissions)
			h.mu.Lock()
			h.asked = append(h.asked, ask)
			h.mu.Unlock()
			if strings.Contains(r.URL.Path, "/8/") && in.Permissions["contents"] == "write" {
				answer(422, map[string]any{"message": "The permissions requested are not granted to this installation."})
				return
			}
			answer(201, map[string]any{"token": "ghs_acme/" + in.Repositories[0] + "_" + in.Permissions["contents"], "expires_at": time.Now().Add(time.Hour)})
		}
	}))
	t.Cleanup(h.Close)
	e.srv.AllowPrivateProbes = true
	e.srv.GitHubAPI = func(string) string { return h.URL }
	return h, text
}

func TestGitHubAppMakesTokensForOneRepository(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	h, key := newGitHub(t, e)
	made := e.want(t, 201, "POST", gitPath, map[string]any{"kind": "github_app", "appId": "42", "privateKey": key, "repositories": []string{"github.com/acme/*"}})
	get := func(name string, push ...string) (string, error) {
		repo := spec.Repository{URL: "https://github.com/acme/" + name, Push: push}
		c, err := e.srv.credentialForRun(context.Background(), defaultTenant, []spec.Repository{repo}, repo.URL, false)
		if err == nil && time.Until(c.Expires) < 50*time.Minute {
			t.Errorf("ends %v", c.Expires)
		}
		return c.Token, err
	}
	if tok, err := get("shop", "yaaf/*"); tok != "ghs_acme/shop_write" {
		t.Error(tok, err)
	}
	if tok, err := get("shop"); tok != "ghs_acme/shop_read" {
		t.Error(tok, err)
	}
	pulls := spec.Repository{URL: "https://github.com/acme/shop", Push: []string{"yaaf/*"}, PullRequests: true}
	if c, err := e.srv.credentialForRun(context.Background(), defaultTenant, []spec.Repository{pulls}, pulls.URL, true); err == nil {
		t.Error("pull requests that the entry doesn't allow", c)
	}
	path := gitPath + "/" + made["id"].(string)
	e.want(t, 200, "PUT", path, map[string]any{"kind": "github_app", "appId": "42", "repositories": []string{"github.com/acme/*"}, "pullRequests": true})
	if c, err := e.srv.credentialForRun(context.Background(), defaultTenant, []spec.Repository{pulls}, pulls.URL, true); c.Token != "ghs_acme/shop_read" {
		t.Error(c, err)
	}
	pulls.PullRequests = false
	if c, err := e.srv.credentialForRun(context.Background(), defaultTenant, []spec.Repository{pulls}, pulls.URL, true); err == nil {
		t.Error("pull requests that the run doesn't have", c)
	}
	h.mu.Lock()
	if want := []string{"/app/installations/7/access_tokens [shop] map[contents:write]", "/app/installations/7/access_tokens [shop] map[contents:read]", "/app/installations/7/access_tokens [shop] map[checks:read contents:read pull_requests:write]"}; !slices.Equal(h.asked, want) {
		t.Errorf("%q", h.asked)
	}
	h.mu.Unlock()
	if _, err := get("elsewhere"); err == nil || !strings.Contains(err.Error(), "isn't installed on acme/elsewhere") {
		t.Error(err)
	}
	if _, err := get("readable", "yaaf/*"); err == nil || !strings.Contains(err.Error(), "needs the repository permission Contents (write)") {
		t.Error(err)
	}
	if _, err := e.srv.credentialForRun(context.Background(), defaultTenant, nil, "https://github.com/acme/shop", false); err == nil {
		t.Error("a repository that isn't the run's")
	}

	// With another app's key.
	_, wrong := appKey(t)
	e.want(t, 200, "PUT", path, map[string]any{"kind": "github_app", "appId": "42", "privateKey": wrong, "repositories": []string{"github.com/acme/*"}})
	if _, err := get("shop"); err == nil || !strings.Contains(err.Error(), "doesn't take the app's ID with this private key") {
		t.Error(err)
	}
}

func TestTryingGitAccess(t *testing.T) {
	e := newTestEnv(t)
	h, _ := newGitHub(t, e)
	made := e.want(t, 201, "POST", gitPath, map[string]any{"kind": "token", "token": "ghs_acme/shop_write", "repositories": []string{h.URL + "/*"}})
	path := gitPath + "/" + made["id"].(string)
	if out := e.want(t, 200, "POST", path+"/test", map[string]any{"repository": h.URL + "/acme/shop"}); out["ok"] != true {
		t.Error(out)
	}
	e.want(t, 400, "POST", path+"/test", map[string]any{"repository": "github.com/acme/shop"})
	e.want(t, 200, "PUT", path, map[string]any{"kind": "token", "token": "wrong", "repositories": []string{h.URL + "/*"}})
	out := e.want(t, 200, "POST", path+"/test", map[string]any{"repository": h.URL + "/acme/shop"})
	if out["ok"] != false || !strings.Contains(out["error"].(string), "can't push to this repository") || strings.Contains(toJSON(out), "wrong") {
		t.Error(out)
	}
	e.srv.AllowPrivateProbes = false
	if out := e.want(t, 200, "POST", path+"/test", map[string]any{"repository": h.URL + "/acme/shop"}); out["ok"] != false || !strings.Contains(out["error"].(string), "can't be reached") {
		t.Errorf("a private address: %v", out)
	}
}

// A connected cluster gets a run's repositories, and credentials for those only while it
// has the run.
func TestRepositoriesReachTheCluster(t *testing.T) {
	e := newTestEnvWithRuns(t)
	e.want(t, 201, "POST", gitPath, tokenFor("github.com/acme/*"))
	body := agentWith("byoc", map[string]any{"url": "https://github.com/acme/shop"}, map[string]any{"url": "https://github.com/public/lib"})
	body["runtime"].(map[string]any)["clusterId"] = "east"
	cmds := connectCluster(t, e, "east", "repositories=1")
	id := e.want(t, 201, "POST", "/v1/agents", body)["id"].(string)
	rec, _ := e.srv.Store.GetAgent(id)
	run := e.launch(rec.ActiveSpec())
	var cmd = <-cmds
	if got := cmd.Repositories; len(got) != 2 || !slices.Equal(got[0].Push, []string{"yaaf/*"}) || len(got[1].Push) != 0 {
		t.Errorf("%+v", got)
	}
	ask := func(run, url string) (int, map[string]any) {
		resp, out := e.do("POST", "/v1/fleet/broker/repository/credential", "", map[string]any{"runId": run, "url": url}, "X-Yaaf-Cluster", "east")
		return resp.StatusCode, out
	}
	if code, out := ask(run.ID, "https://github.com/acme/shop"); code != 200 || out["token"] != "secret-token" {
		t.Error(code, out)
	}
	if code, out := ask(run.ID, "https://github.com/public/lib"); code != 200 || out["token"] != nil {
		t.Error(code, out)
	}
	if code, _ := ask(run.ID, "https://github.com/acme/other"); code != 422 {
		t.Errorf("a repository that isn't the run's: %d", code)
	}
	postFleet(t, e, "/v1/fleet/runs/"+cmd.RunID+"/events", protocol.CanonicalEvent{Type: protocol.EventRunCompleted, Payload: map[string]any{"finalText": "hi"}})
	postFleet(t, e, "/v1/fleet/runs/"+cmd.RunID+"/done", map[string]any{})
	e.waitStatus(run.ID, "completed")
	if code, _ := ask(run.ID, "https://github.com/acme/shop"); code != 410 {
		t.Errorf("after the run: %d", code)
	}
}

func TestCustomersNeedTheirOwnClusterForRepositories(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	e, _ := heldInstance(t, st, broker.New(), nil)
	sp := e.longAgent("agt_1", "acme")
	thread := []spec.Repository{{URL: "https://github.com/acme/shop"}}
	if got, err := e.srv.repositoriesForRun(sp, thread, true); err != nil || len(got) != 1 {
		t.Errorf("without sign-in there are no customers: %v", err)
	}
	e.srv.Governance.SetEnforceAuth(true)
	if _, err := e.srv.repositoriesForRun(sp, thread, true); err == nil || !strings.Contains(err.Error(), "cluster of your own") {
		t.Error(err)
	}
	if got, err := e.srv.repositoriesForRun(sp, thread, false); err != nil || len(got) != 1 {
		t.Error(err)
	}
}

// The built-in agent plane gets credentials for a run while it lasts, and a long-running run
// keeps its repositories when the agent's change meanwhile.
func TestARunKeepsItsRepositories(t *testing.T) {
	e, d, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
	id := e.want(t, 201, "POST", gitPath, tokenFor("github.com/acme/*"))["id"].(string)
	shop := "https://github.com/acme/shop"
	sp.Runtime.Repositories = []spec.Repository{{URL: shop}}
	d.say = "One. "
	run := e.launch(sp)
	d.nextStart(t)
	if c, err := e.srv.RepositoryCredential(context.Background(), run.ID, shop, false); err != nil || c.Token != "secret-token" {
		t.Error(c, err)
	}
	if _, err := e.srv.RepositoryCredential(context.Background(), "another", shop, false); err == nil {
		t.Error("a run that doesn't exist")
	}
	if code, out := e.say(run.ID, "m1", "also this"); code != 202 { // it is under way
		t.Fatalf("%d %v", code, out)
	}
	e.want(t, 200, "PUT", gitPath+"/"+id, map[string]any{"kind": "token", "repositories": []string{"github.com/acme/*"}, "push": []string{}})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.srv.Drain(ctx)

	next, nd := e.restarted(t, p)
	git := make(chan *protocol.GitSetup, 1)
	nd.during = func(_ context.Context, cmd protocol.StartRunCommand) { git <- cmd.Git }
	next.srv.RecoverRuns(ctx, false)
	nd.nextStart(t)
	close(nd.finish)
	next.waitStatus(run.ID, "completed")
	if got := <-git; got == nil || len(got.Repositories) != 1 || !slices.Equal(got.Repositories[0].Push, []string{"yaaf/*"}) {
		t.Errorf("%+v", got)
	}
	if _, err := next.srv.RepositoryCredential(ctx, run.ID, shop, false); err == nil {
		t.Error("a credential after the run")
	}
}

// brokenFor fails to save or list one kind of state while it is on.
type brokenFor struct {
	enterprise.Persistence
	kind         string
	saves, lists bool
}

func (b *brokenFor) SaveState(kind, id string, data []byte) error {
	if b.saves && kind == b.kind {
		return errors.New("the disk is full")
	}
	return b.Persistence.SaveState(kind, id, data)
}

func (b *brokenFor) ListState(kind string) (map[string][]byte, error) {
	if b.lists && kind == b.kind {
		return nil, errors.New("the database is away")
	}
	return b.Persistence.ListState(kind)
}

func TestGitAccessWhileTheStoreFails(t *testing.T) {
	e := newTestEnv(t)
	p := &brokenFor{Persistence: enterprise.NewMemoryPersistence(), kind: enterprise.StateGitAccess}
	e.persistIn(p)
	path := gitPath + "/" + e.want(t, 201, "POST", gitPath, tokenFor("github.com/acme/*"))["id"].(string)
	repo := spec.Repository{URL: "https://github.com/acme/shop"}
	get := func() (string, error) {
		c, err := e.srv.credentialForRun(context.Background(), defaultTenant, []spec.Repository{repo}, repo.URL, false)
		return c.Token, err
	}
	// The old host doesn't get the credential for the new one.
	p.saves = true
	e.want(t, 500, "PUT", path, map[string]any{"kind": "token", "repositories": []string{"git.test/acme/*"}, "token": "for-the-new-host"})
	if tok, err := get(); tok != "secret-token" {
		t.Error(tok, err)
	}
	// Without a copy of the old one there is nothing to put back, and the answer says so.
	e.srv.Vault.SetCipher(awayCipher{vault.NewVersionedLocalCipher("v1", "k")})
	if err := e.srv.Vault.StoreWorkspaceSecret(gitAccessSecretName(defaultTenant, path[len(gitPath)+1:]), "secret-token", ""); err != nil {
		t.Fatal(err)
	}
	answer := e.want(t, 500, "PUT", path, map[string]any{"kind": "token", "repositories": []string{"git.test/acme/*"}, "token": "for-the-new-host"})
	if msg, _ := answer["error"].(string); !strings.Contains(msg, "Enter the credential again") {
		t.Error(answer)
	}
	e.srv.Vault.SetCipher(nil)
	// A cluster asks again after this, and not after a refusal.
	p.lists = true
	if _, err := get(); !errors.Is(err, fleet.ErrMayPass) {
		t.Error(err)
	}
	p.lists = false
	repo.URL = "https://github.com/acme/shop.git"
	if _, err := e.srv.credentialForRun(context.Background(), defaultTenant, nil, repo.URL, false); err == nil || errors.Is(err, fleet.ErrMayPass) {
		t.Error(err)
	}
}

// Only the workspace's Git access gives an agent the tools for pull requests.
func TestWhoMayWorkWithPullRequests(t *testing.T) {
	e := newTestEnv(t)
	entry := tokenFor("github.com/acme/*")
	path := gitPath + "/" + e.want(t, 201, "POST", gitPath, entry)["id"].(string)
	repos := []spec.Repository{{URL: "https://github.com/acme/shop", PullRequests: true}, {URL: "https://github.com/acme/docs", ReadOnly: true}, {URL: "https://github.com/public/lib", PullRequests: true}}
	may := func() (out []bool) {
		got, err := e.srv.withPushBranches(defaultTenant, repos)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range got {
			out = append(out, r.PullRequests)
		}
		return out
	}
	if got := may(); !slices.Equal(got, []bool{false, false, false}) {
		t.Error("without the entry's permission", got)
	}
	entry["pullRequests"] = true
	if got := e.want(t, 200, "PUT", path, entry); got["pullRequests"] != true {
		t.Error(got)
	}
	if got := may(); !slices.Equal(got, []bool{true, false, false}) {
		t.Error("with it", got)
	}
	// An agent that may only read a repository gets the tools if it asks for them, and
	// still can't push.
	repos = append(repos, spec.Repository{URL: "https://github.com/acme/site", ReadOnly: true, PullRequests: true})
	if got := may(); !slices.Equal(got, []bool{true, false, false, true}) {
		t.Error("read-only with pull requests", got)
	}
	if got, _ := e.srv.withPushBranches(defaultTenant, repos); len(got[3].Push) != 0 {
		t.Errorf("a read-only repository can push %v", got[3].Push)
	}
	repos = repos[:3]
}

func TestReplacingAGitCredentialThatCannotBeRead(t *testing.T) {
	e := newTestEnv(t)
	repo := spec.Repository{URL: "https://github.com/acme/shop"}
	get := func() (string, error) {
		c, err := e.srv.credentialForRun(context.Background(), defaultTenant, []spec.Repository{repo}, repo.URL, false)
		return c.Token, err
	}
	e.srv.Vault.SetCipher(vault.NewVersionedLocalCipher("lost", "another key"))
	path := gitPath + "/" + e.want(t, 201, "POST", gitPath, tokenFor("github.com/acme/*"))["id"].(string)
	e.srv.Vault.SetCipher(nil)
	if _, err := get(); err == nil || errors.Is(err, fleet.ErrMayPass) {
		t.Error("asking again doesn't help:", err)
	}
	e.want(t, 200, "PUT", path, map[string]any{"kind": "token", "repositories": []string{"github.com/acme/*"}, "token": "entered-again"})
	if tok, err := get(); tok != "entered-again" {
		t.Error(tok, err)
	}
}

func TestARefusedGitHubAddressStaysRefused(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateProbes = false
	if _, _, err := e.srv.callGitHub(context.Background(), "GET", "http://127.0.0.1:1/", "x", nil, nil); err == nil || errors.Is(err, fleet.ErrMayPass) {
		t.Error(err)
	}
	e.srv.AllowPrivateProbes = true
	if _, _, err := e.srv.callGitHub(context.Background(), "GET", "http://127.0.0.1:1/", "x", nil, nil); !errors.Is(err, fleet.ErrMayPass) {
		t.Error(err)
	}
}

// awayCipher is a key service that doesn't answer when a secret is opened.
type awayCipher struct{ vault.EnvelopeCipher }

func (awayCipher) Decrypt([]byte) ([]byte, error) { return nil, errors.New("the key service is away") }
