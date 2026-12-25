package server

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
)

type testEnv struct {
	t   *testing.T
	srv *Server
	ts  *httptest.Server
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvAt(t, t.TempDir())
}

// newTestEnvWithRuns is newTestEnv for tests that launch runs: runs finish
// writing state in the background, so its directory is removed best-effort
// rather than by t.TempDir, whose cleanup fails on a late write.
func newTestEnvWithRuns(t *testing.T) *testEnv {
	t.Helper()
	dir, err := os.MkdirTemp("", "yaaf-server-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return newTestEnvAt(t, dir)
}

func newTestEnvAt(t *testing.T, dir string) *testEnv {
	t.Helper()
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := New(st, vault.New("test-secret", "http://127.0.0.1"), broker.New(), nil, "jwt")
	t.Cleanup(func() { closeServer(t, s) })
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &testEnv{t: t, srv: s, ts: ts}
}

func (e *testEnv) do(method, path, key string, body any, hdr ...string) (*http.Response, map[string]any) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("X-Yaaf-API-Key", key)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	if len(out) == 0 {
		out["_raw"] = string(raw)
	}
	return resp, out
}

func agentBody(name string) map[string]any {
	return map[string]any{
		"metadata":     map[string]any{"name": name},
		"instructions": map[string]any{"system": "hi"},
		"runtime":      map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6"},
		"tools":        map[string]any{"builtIn": map[string]any{"memory": true, "workspace": map[string]any{"enabled": false}}},
		"policies":     map[string]any{"approvals": map[string]any{}},
	}
}

func TestMeLocalMode(t *testing.T) {
	e := newTestEnv(t)
	resp, me := e.do(http.MethodGet, "/v1/me", "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if me["authMethod"] != "local" {
		t.Fatalf("authMethod = %v", me["authMethod"])
	}
	if me["principal"].(map[string]any)["role"] != "admin" {
		t.Fatalf("expected local admin, got %v", me["principal"])
	}
	if me["workspace"].(map[string]any)["name"] == "" {
		t.Fatal("workspace name missing")
	}
}

func TestMeRequiresSignInWhenEnforced(t *testing.T) {
	e := newTestEnv(t)
	e.srv.Governance.EnforceAuth = true
	resp, me := e.do(http.MethodGet, "/v1/me", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, ok := me["sso"].(map[string]any); !ok {
		t.Fatalf("expected sso summary for sign-in page, got %v", me)
	}
}

func TestAgentVersionMetadataDeploymentsArchiveDelete(t *testing.T) {
	e := newTestEnv(t)
	resp, rec := e.do(http.MethodPost, "/v1/agents", "", agentBody("ops"))
	if resp.StatusCode != 201 {
		t.Fatalf("create: %d %v", resp.StatusCode, rec)
	}
	id := rec["id"].(string)
	if env := rec["environments"].(map[string]any); len(env) != 1 || env["dev"] == nil {
		t.Fatalf("a new agent should be deployed to dev only, got %v", env)
	}
	resp, _ = e.do(http.MethodPost, "/v1/agents/"+id+"/runs", "", map[string]any{"prompt": "hi", "environment": "prod"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("running prod before any promote: %d, want 409", resp.StatusCode)
	}

	b := agentBody("ops")
	b["runtime"] = map[string]any{"harness": "pi", "model": "qwen-2.5-72b"}
	resp, rec = e.do(http.MethodPut, "/v1/agents/"+id+"?note="+url.QueryEscape("Switch to Pi"), "", b)
	if resp.StatusCode != 200 {
		t.Fatalf("publish: %d %v", resp.StatusCode, rec)
	}
	meta := rec["versionMeta"].(map[string]any)["2"].(map[string]any)
	if meta["note"] != "Switch to Pi" || meta["author"] != "local-studio" {
		t.Fatalf("version meta = %v", meta)
	}

	resp, _ = e.do(http.MethodPost, "/v1/agents/"+id+"/promote", "", map[string]any{"environment": "staging", "version": 2})
	if resp.StatusCode != 400 {
		t.Fatalf("staging promote should be rejected, got %d", resp.StatusCode)
	}
	resp, rec = e.do(http.MethodPost, "/v1/agents/"+id+"/promote", "", map[string]any{"environment": "prod", "version": 2, "note": "GA"})
	if resp.StatusCode != 200 {
		t.Fatalf("promote: %d %v", resp.StatusCode, rec)
	}
	deps := rec["deployments"].([]any)
	d := deps[len(deps)-1].(map[string]any)
	if d["environment"] != "prod" || d["version"].(float64) != 2 || d["fromVersion"].(float64) != 0 || d["note"] != "GA" {
		t.Fatalf("deployment = %v", d)
	}

	resp, _ = e.do(http.MethodPost, "/v1/agents/"+id+"/archive", "", map[string]any{"archived": true})
	if resp.StatusCode != 200 {
		t.Fatalf("archive: %d", resp.StatusCode)
	}
	_, list := e.do(http.MethodGet, "/v1/agents", "", nil)
	if n := len(list["agents"].([]any)); n != 0 {
		t.Fatalf("archived agent should be hidden, got %d", n)
	}
	_, list = e.do(http.MethodGet, "/v1/agents?includeArchived=1", "", nil)
	if n := len(list["agents"].([]any)); n != 1 {
		t.Fatalf("includeArchived should list it, got %d", n)
	}

	resp, _ = e.do(http.MethodDelete, "/v1/agents/"+id, "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodGet, "/v1/agents/"+id, "", nil)
	if resp.StatusCode != 404 {
		t.Fatalf("expected 404 after delete, got %d", resp.StatusCode)
	}

	_, audit := e.do(http.MethodGet, "/v1/audit?action=agent.", "", nil)
	actions := map[string]bool{}
	for _, a := range audit["entries"].([]any) {
		actions[a.(map[string]any)["action"].(string)] = true
	}
	for _, want := range []string{"agent.created", "agent.version_published", "agent.promoted", "agent.archived", "agent.deleted"} {
		if !actions[want] {
			t.Errorf("missing audit action %s (have %v)", want, actions)
		}
	}
}

func TestThreadsListFiltersAndAuditCSV(t *testing.T) {
	e := newTestEnv(t)
	_, a1 := e.do(http.MethodPost, "/v1/agents", "", agentBody("a1"))
	_, a2 := e.do(http.MethodPost, "/v1/agents", "", agentBody("a2"))
	for i := 0; i < 3; i++ {
		e.do(http.MethodPost, "/v1/threads", "", map[string]any{"agentId": a1["id"], "endUserId": "alice"})
	}
	e.do(http.MethodPost, "/v1/threads", "", map[string]any{"agentId": a2["id"], "endUserId": "bob"})

	_, res := e.do(http.MethodGet, "/v1/threads?agentId="+a1["id"].(string)+"&limit=2", "", nil)
	if res["total"].(float64) != 3 || len(res["threads"].([]any)) != 2 {
		t.Fatalf("filter/paginate: total=%v len=%d", res["total"], len(res["threads"].([]any)))
	}
	first := res["threads"].([]any)[0].(map[string]any)
	if first["channel"] != "web" {
		t.Fatalf("channel = %v", first["channel"])
	}
	_, res = e.do(http.MethodGet, "/v1/threads?q=bob", "", nil)
	if res["total"].(float64) != 1 {
		t.Fatalf("search total = %v", res["total"])
	}

	_, runs := e.do(http.MethodGet, "/v1/runs", "", nil)
	if runs["total"].(float64) != 0 {
		t.Fatalf("runs total = %v", runs["total"])
	}

	req, _ := http.NewRequest(http.MethodGet, e.ts.URL+"/v1/audit?format=csv", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/csv") {
		t.Fatalf("content-type = %s", resp.Header.Get("Content-Type"))
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if lines[0] != "timestamp,actor,role,action,resource,tenant,details" || len(lines) != 3 {
		t.Fatalf("csv = %q", body)
	}
}

func TestMembersAndManagedAPIKeys(t *testing.T) {
	e := newTestEnv(t)
	g := e.srv.Governance
	g.EnforceAuth = true
	g.RegisterAPIKey("root", enterprise.Principal{Subject: "root@acme.io", Role: enterprise.RoleAdmin})

	resp, m := e.do(http.MethodPost, "/v1/members", "root", map[string]any{"email": "Dana@Acme.io", "role": "developer"})
	if resp.StatusCode != 201 || m["email"] != "dana@acme.io" || m["status"] != "invited" {
		t.Fatalf("invite: %d %v", resp.StatusCode, m)
	}
	resp, m = e.do(http.MethodPatch, "/v1/members/"+m["id"].(string), "root", map[string]any{"role": "viewer"})
	if resp.StatusCode != 200 || m["role"] != "viewer" {
		t.Fatalf("role change: %d %v", resp.StatusCode, m)
	}
	resp, _ = e.do(http.MethodPatch, "/v1/members/"+m["id"].(string), "root", map[string]any{"role": "owner"})
	if resp.StatusCode != 400 {
		t.Fatalf("invalid role should 400, got %d", resp.StatusCode)
	}

	resp, created := e.do(http.MethodPost, "/v1/api-keys", "root", map[string]any{"name": "ci", "role": "viewer"})
	if resp.StatusCode != 201 {
		t.Fatalf("create key: %d %v", resp.StatusCode, created)
	}
	secret := created["secret"].(string)
	keyID := created["key"].(map[string]any)["id"].(string)
	if !strings.HasPrefix(secret, "yaaf_sk_") {
		t.Fatalf("secret = %s", secret)
	}
	_, keys := e.do(http.MethodGet, "/v1/api-keys", "root", nil)
	raw, _ := json.Marshal(keys)
	if strings.Contains(string(raw), secret) {
		t.Fatal("key listing must never include the secret")
	}

	resp, _ = e.do(http.MethodGet, "/v1/agents", secret, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("viewer key GET agents: %d", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodPost, "/v1/agents", secret, agentBody("x"))
	if resp.StatusCode != 403 {
		t.Fatalf("viewer key POST agents should 403, got %d", resp.StatusCode)
	}
	resp, me := e.do(http.MethodGet, "/v1/me", secret, nil)
	if resp.StatusCode != 200 || me["authMethod"] != "api-key" {
		t.Fatalf("me via key: %d %v", resp.StatusCode, me)
	}

	resp, _ = e.do(http.MethodDelete, "/v1/api-keys/"+keyID, "root", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("revoke: %d", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodGet, "/v1/agents", secret, nil)
	if resp.StatusCode != 401 {
		t.Fatalf("revoked key should 401, got %d", resp.StatusCode)
	}
}

// fakeIdP is a minimal OpenID provider: discovery, JWKS and a token endpoint that
// checks PKCE and returns an RS256 ID token.
type fakeIdP struct {
	t        *testing.T
	ts       *httptest.Server
	key      *rsa.PrivateKey
	clientID string
	email    string
	nonce    string
	chal     string
	badSig   bool

	sub             string // defaults to one per email
	unverified      bool   // send email_verified: false
	azp             string // authorized party claim, if set
	extraAud        string // a second audience, if set
	dropStateCookie bool   // finish the login in a browser that didn't start it
}

func newFakeIdP(t *testing.T, clientID string) *fakeIdP {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdP{t: t, key: k, clientID: clientID, email: "pat@acme.io"}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 f.ts.URL,
			"authorization_endpoint": f.ts.URL + "/authorize",
			"token_endpoint":         f.ts.URL + "/token",
			"jwks_uri":               f.ts.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kty": "RSA", "kid": "k1", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != f.chal {
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant", "error_description": "PKCE mismatch"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": f.idToken()})
	})
	f.ts = httptest.NewServer(mux)
	t.Cleanup(f.ts.Close)
	return f
}

func (f *fakeIdP) idToken() string {
	hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	sub := f.sub
	if sub == "" {
		sub = "u-" + f.email
	}
	claims := map[string]any{
		"iss": f.ts.URL, "aud": f.clientID, "sub": sub, "email": f.email, "email_verified": !f.unverified,
		"name": "Pat Lee", "nonce": f.nonce, "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	if f.extraAud != "" {
		claims["aud"] = []string{f.clientID, f.extraAud}
	}
	if f.azp != "" {
		claims["azp"] = f.azp
	}
	pl, _ := json.Marshal(claims)
	signing := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pl)
	d := sha256.Sum256([]byte(signing))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, d[:])
	if f.badSig {
		sig[0] ^= 0xff
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// login drives start -> IdP -> callback and returns the callback response.
func (f *fakeIdP) login(e *testEnv, returnTo string) *http.Response {
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noRedirect.Get(e.ts.URL + "/v1/auth/sso/start?returnTo=" + url.QueryEscape(returnTo))
	if err != nil {
		f.t.Fatal(err)
	}
	resp.Body.Close()
	stateCookies := resp.Cookies()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if !strings.HasPrefix(loc.String(), f.ts.URL+"/authorize") {
		f.t.Fatalf("start should redirect to IdP, got %s", loc)
	}
	q := loc.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("client_id") != f.clientID {
		f.t.Fatalf("bad authorize params: %v", q)
	}
	f.nonce, f.chal = q.Get("nonce"), q.Get("code_challenge")
	cb := q.Get("redirect_uri") + "?code=abc&state=" + url.QueryEscape(q.Get("state"))
	req, _ := http.NewRequest(http.MethodGet, cb, nil)
	if !f.dropStateCookie {
		for _, c := range stateCookies {
			req.AddCookie(c)
		}
	}
	resp, err = noRedirect.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestOIDCSignInFlow(t *testing.T) {
	e := newTestEnv(t)
	idp := newFakeIdP(t, "studio")
	_, err := e.srv.Governance.UpdateSSO(enterprise.SSOConfig{
		Enabled: true, Protocol: "oidc", Issuer: idp.ts.URL, ClientID: "studio", ClientSecret: "s3cret",
		EnforceSSO: true, Domains: []string{"acme.io"}, DefaultRole: enterprise.RoleDeveloper,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !e.srv.Governance.EnforceAuth {
		t.Fatal("enforceSso should turn on auth enforcement")
	}

	resp := idp.login(e, "/agents?tab=all")
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/agents?tab=all" {
		t.Fatalf("callback: %d -> %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == enterprise.SessionCookieName {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly {
		t.Fatal("expected HttpOnly session cookie")
	}

	req, _ := http.NewRequest(http.MethodGet, e.ts.URL+"/v1/me", nil)
	req.AddCookie(cookie)
	r2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var me map[string]any
	_ = json.NewDecoder(r2.Body).Decode(&me)
	r2.Body.Close()
	if r2.StatusCode != 200 || me["authMethod"] != "session" || me["email"] != "pat@acme.io" || me["name"] != "Pat Lee" {
		t.Fatalf("me: %d %v", r2.StatusCode, me)
	}
	// First user to sign in to a workspace with no admins becomes admin.
	if me["principal"].(map[string]any)["role"] != "admin" {
		t.Fatalf("first SSO user should be admin, got %v", me["principal"])
	}

	// Second user from an allowed domain gets the default role.
	idp.email = "sam@acme.io"
	idp.login(e, "/")
	var sam *enterprise.Member
	for _, m := range e.srv.Governance.ListMembers() {
		if m.Email == "sam@acme.io" {
			mm := m
			sam = &mm
		}
	}
	if sam == nil || sam.Role != enterprise.RoleDeveloper || sam.Source != "sso" {
		t.Fatalf("sam = %+v", sam)
	}

	// Disallowed domain is refused.
	idp.email = "eve@evil.test"
	resp = idp.login(e, "/")
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/signin?error=") {
		t.Fatalf("expected sign-in error redirect, got %s", loc)
	}

	// Tampered ID token signature is refused.
	idp.email = "pat@acme.io"
	idp.badSig = true
	resp = idp.login(e, "/")
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "invalid+signature") {
		t.Fatalf("expected invalid signature error, got %s", loc)
	}

	// Open redirects are neutralised.
	idp.badSig = false
	resp = idp.login(e, "//evil.test/phish")
	if resp.Header.Get("Location") != "/" {
		t.Fatalf("returnTo should be sanitised, got %s", resp.Header.Get("Location"))
	}

	// Logout ends the session.
	req, _ = http.NewRequest(http.MethodPost, e.ts.URL+"/v1/auth/logout", nil)
	req.AddCookie(cookie)
	r3, _ := http.DefaultClient.Do(req)
	r3.Body.Close()
	req, _ = http.NewRequest(http.MethodGet, e.ts.URL+"/v1/me", nil)
	req.AddCookie(cookie)
	r4, _ := http.DefaultClient.Do(req)
	r4.Body.Close()
	if r4.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after logout /v1/me should 401, got %d", r4.StatusCode)
	}
}

func TestUsageTimeseriesGrouping(t *testing.T) {
	g := enterprise.NewGovernance()
	base := time.Date(2026, 12, 1, 10, 15, 0, 0, time.UTC)
	g.RecordUsage(enterprise.UsageRecord{AgentID: "a", Harness: "pi", Model: "qwen", InputTokens: 10, OutputTokens: 5, Timestamp: base})
	g.RecordUsage(enterprise.UsageRecord{AgentID: "a", Harness: "pi", Model: "qwen", InputTokens: 1, OutputTokens: 1, Timestamp: base.Add(10 * time.Minute)})
	g.RecordUsage(enterprise.UsageRecord{AgentID: "b", Harness: "claude-agent-sdk", Model: "claude", InputTokens: 7, Timestamp: base.Add(2 * time.Hour)})
	pts := g.UsageTimeseries(enterprise.UsageQuery{GroupBy: "agent", Bucket: time.Hour})
	if len(pts) != 2 || pts[0].Key != "a" || pts[0].Runs != 2 || pts[0].InputTokens != 11 || pts[1].Key != "b" {
		t.Fatalf("points = %+v", pts)
	}
	sum := g.MeteringSummary()
	if sum.ByAgent["a"].Runs != 2 || sum.ByModel["claude"].Runs != 1 {
		t.Fatalf("summary = %+v", sum)
	}
}
