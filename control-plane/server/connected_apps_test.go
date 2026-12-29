package server

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

const (
	testClient   = "https://app.example/client.json"
	testRedirect = "https://app.example/callback"
	testVerifier = "a-verifier-that-is-long-enough-to-be-a-real-one-0123456789"
)

// appEnv is signupEnv with a client that yaaf already knows.
func appEnv(t *testing.T) *testEnv {
	t.Helper()
	e := newTestEnvWithDemo(t)
	e.srv.Governance.SetEnforceAuth(true)
	e.srv.Governance.RegisterAPIKey("root", enterprise.Principal{Subject: "root", Role: enterprise.RoleAdmin})
	openSignup(t, e, enterprise.SSOConfig{})
	e.srv.PublicURL = e.ts.URL
	e.srv.appClients.put(testClient, cachedClient{until: time.Now().Add(time.Hour), client: oauthClient{
		ID: testClient, Name: "Test App", RedirectURIs: []string{testRedirect, "http://127.0.0.1/callback"},
	}})
	return e
}

func authorizeURL(e *testEnv, change map[string]string) string {
	sum := sha256.Sum256([]byte(testVerifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {testClient}, "redirect_uri": {testRedirect}, "state": {"st"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"resource": {e.ts.URL + "/mcp"}, "scope": {"read build"},
	}
	for k, v := range change {
		q.Set(k, v)
		if v == "" {
			q.Del(k)
		}
	}
	return e.ts.URL + "/oauth/authorize?" + q.Encode()
}

var noFollow = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// openRequest starts an authorization and returns the signed request the consent page gets.
func openRequest(e *testEnv, authorize string) string {
	e.t.Helper()
	resp, err := noFollow.Get(authorize)
	if err != nil {
		e.t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || loc.Path != connectAppPath {
		e.t.Fatalf("authorize: %d %q %s", resp.StatusCode, resp.Header.Get("Location"), b)
	}
	return loc.Query().Get("request")
}

// approve answers the consent page as p and returns the parameters the app gets back.
func (p person) approve(request, ws string, permissions ...string) url.Values {
	p.e.t.Helper()
	out := p.must(200, "POST", "/v1/connected-apps/request", map[string]any{
		"request": request, "workspaceId": ws, "permissions": permissions, "approve": true}, "")
	u, err := url.Parse(out["redirectTo"].(string))
	if err != nil {
		p.e.t.Fatal(err)
	}
	return u.Query()
}

func (e *testEnv) token(form map[string]string) (int, map[string]any) {
	e.t.Helper()
	f := url.Values{"client_id": {testClient}, "resource": {e.ts.URL + "/mcp"}}
	for k, v := range form {
		f.Set(k, v)
	}
	resp, err := http.PostForm(e.ts.URL+"/oauth/token", f)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *testEnv) redeem(code string) (int, map[string]any) {
	return e.token(map[string]string{"grant_type": "authorization_code", "code": code, "code_verifier": testVerifier, "redirect_uri": testRedirect})
}

// connect runs the whole sign-in and returns the tokens.
func (p person) connect(ws string, permissions ...string) (access, refresh string) {
	p.e.t.Helper()
	q := p.approve(openRequest(p.e, authorizeURL(p.e, nil)), ws, permissions...)
	status, out := p.e.redeem(q.Get("code"))
	if status != 200 {
		p.e.t.Fatalf("token: %d %v", status, out)
	}
	return out["access_token"].(string), out["refresh_token"].(string)
}

// mcpStatus sends a tools/list with a token and returns the HTTP status.
func (e *testEnv) mcpStatus(token string) int {
	e.t.Helper()
	hdr := []string{"Accept", "application/json, text/event-stream"}
	if token != "" {
		hdr = append(hdr, "Authorization", "Bearer "+token)
	}
	resp, _ := e.do("POST", "/mcp", "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, hdr...)
	return resp.StatusCode
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func (e *testEnv) mcpSession(tr *mcp.StreamableClientTransport) *mcp.ClientSession {
	e.t.Helper()
	tr.Endpoint = e.ts.URL + "/mcp"
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), tr, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func (e *testEnv) mcpWith(token string) *mcp.ClientSession {
	return e.mcpSession(&mcp.StreamableClientTransport{HTTPClient: &http.Client{Transport: bearer{token}}})
}

// callTool returns a tool's structured result, or its error text.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args any) (map[string]any, string) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if res.IsError {
		return nil, res.Content[0].(*mcp.TextContent).Text
	}
	var out map[string]any
	b, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out, ""
}

// A real MCP client finds the sign-in from the 401, signs in, and builds an agent.
func TestMCPClientSignsInAndBuildsAnAgent(t *testing.T) {
	e := appEnv(t)
	pat := e.signIn("pat@acme.test")
	h, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		ClientIDMetadataDocumentConfig: &auth.ClientIDMetadataDocumentConfig{URL: testClient},
		RedirectURL:                    "http://127.0.0.1:43127/callback",
		RequestRefreshToken:            true,
		AuthorizationCodeFetcher: func(_ context.Context, a *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			request := openRequest(e, a.URL)
			page := pat.must(200, "GET", "/v1/connected-apps/request?request="+url.QueryEscape(request), nil, "")
			if page["name"] != "Test App" || page["clientHost"] != "app.example" || page["redirectHost"] != "127.0.0.1" || page["local"] != true {
				t.Errorf("consent page: %v", page)
			}
			q := pat.approve(request, pat.home, "read", "build")
			return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cs := e.mcpSession(&mcp.StreamableClientTransport{OAuthHandler: h})

	tools, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if a := tool.Annotations; tool.Title == "" || tool.Description == "" || a == nil || a.DestructiveHint == nil || a.OpenWorldHint == nil || tool.OutputSchema == nil {
			t.Errorf("%s lacks a title, description, hints or output schema", tool.Name)
		}
	}
	if want := []string{"create_agent", "get_agent", "get_run", "get_setup_status", "list_agents", "list_models", "test_agent"}; !slices.Equal(names, want) {
		t.Fatalf("tools: %v", names)
	}

	st, msg := callTool(t, cs, "get_setup_status", nil)
	if msg != "" || st["workspaceId"] != pat.home || st["role"] != "admin" || st["agentCount"] != 0.0 || !strings.HasPrefix(st["nextUrl"].(string), e.ts.URL+"/integrations") {
		t.Fatalf("setup: %v %s", st, msg)
	}
	if _, msg := callTool(t, cs, "create_agent", map[string]any{"name": "a", "instructions": "b"}); !strings.Contains(msg, "no model provider is connected") {
		t.Fatalf("without a provider: %q", msg)
	}
	agent, msg := callTool(t, cs, "create_agent", map[string]any{"name": "Greeter", "instructions": "Greet people.", "harness": "demo", "memory": true})
	if msg != "" || agent["model"] != "demo" || agent["devVersion"] != 1.0 || agent["prodVersion"] != nil || agent["memory"] != true {
		t.Fatalf("create: %v %s", agent, msg)
	}
	run, msg := callTool(t, cs, "test_agent", map[string]any{"agentId": agent["id"], "message": "hello there"})
	if msg != "" || run["status"] != "completed" || !strings.Contains(run["reply"].(string), "hello there") {
		t.Fatalf("test: %v %s", run, msg)
	}
	again, msg := callTool(t, cs, "test_agent", map[string]any{"agentId": agent["id"], "message": "and again", "threadId": run["threadId"]})
	if msg != "" || again["threadId"] != run["threadId"] {
		t.Fatalf("second message: %v %s", again, msg)
	}
	if got, msg := callTool(t, cs, "get_run", map[string]any{"runId": run["runId"]}); msg != "" || got["reply"] != run["reply"] {
		t.Fatalf("get_run: %v %s", got, msg)
	}
	if list, msg := callTool(t, cs, "list_agents", map[string]any{"query": "greet"}); msg != "" || list["total"] != 1.0 {
		t.Fatalf("list: %v %s", list, msg)
	}

	// The audit log names the person and the app.
	found := false
	for _, a := range pat.must(200, "GET", "/v1/audit?action=agent.created", nil, "")["entries"].([]any) {
		m := a.(map[string]any)
		d, _ := m["details"].(map[string]any)
		found = found || (m["actor"] == "pat@acme.test" && d["app"] == "Test App")
	}
	if !found {
		t.Error("the audit log doesn't say which app created the agent")
	}
}

func TestMCPNeedsItsOwnToken(t *testing.T) {
	e := appEnv(t)
	pat := e.signIn("pat@acme.test")
	access, refresh := pat.connect(pat.home, "read", "build")

	resp, _ := e.do("POST", "/mcp", "", map[string]any{})
	if resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), `resource_metadata="`+e.ts.URL+`/.well-known/oauth-protected-resource/mcp"`) {
		t.Fatalf("challenge: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	if got := e.mcpStatus(access); got != 200 {
		t.Fatalf("access token: %d", got)
	}
	for name, tok := range map[string]string{"refresh token": refresh, "made up": access + "0", "other id": strings.Replace(access, "app_", "app_0", 1)} {
		if got := e.mcpStatus(tok); got != 401 {
			t.Errorf("%s: got %d, want 401", name, got)
		}
	}
	// A Studio session is not a credential here, and the token is none elsewhere.
	if resp, _ := e.do("POST", "/mcp", "", map[string]any{}, "Cookie", pat.cookie, "Origin", e.ts.URL); resp.StatusCode != 401 {
		t.Errorf("session cookie: got %d, want 401", resp.StatusCode)
	}
	if resp, _ := e.do("GET", "/v1/agents", "", nil, "Authorization", "Bearer "+access); resp.StatusCode != 401 {
		t.Errorf("token on the API: got %d, want 401", resp.StatusCode)
	}
	// API keys work, in their own workspace only.
	if out, msg := callTool(t, e.mcpWith("root"), "get_setup_status", nil); msg != "" || out["workspaceId"] != "default" {
		t.Errorf("API key: %v %s", out, msg)
	}
}

func TestConnectedAppStaysInItsWorkspace(t *testing.T) {
	e := appEnv(t)
	pat, sam := e.signIn("pat@acme.test"), e.signIn("sam@other.test")
	theirs := sam.must(201, "POST", "/v1/agents", demoAgent("sams"), "")["id"].(string)
	_, op := e.do("POST", "/v1/agents", "root", demoAgent("operators"))

	// An operator's connection doesn't reach customers either.
	_, inv := e.do("POST", "/v1/members", "root", map[string]any{"email": "op@yaaf.test", "role": "admin"})
	if inv["error"] != nil {
		t.Fatal(inv)
	}
	oper := e.signIn("op@yaaf.test")
	if oper.home != "default" {
		oper.accept()
	}
	for who, c := range map[string]struct{ token, hidden string }{
		"customer": {first(pat.connect(pat.home, "read", "build")), op["id"].(string)},
		"operator": {first(oper.connect("default", "read", "build")), theirs},
	} {
		cs := e.mcpWith(c.token)
		for _, id := range []string{theirs, c.hidden} {
			if _, msg := callTool(t, cs, "get_agent", map[string]any{"agentId": id}); msg != "agent not found" {
				t.Errorf("%s reads %s: %q", who, id, msg)
			}
			if _, msg := callTool(t, cs, "test_agent", map[string]any{"agentId": id, "message": "hi"}); msg != "agent not found" {
				t.Errorf("%s runs %s: %q", who, id, msg)
			}
		}
		if _, msg := callTool(t, cs, "get_agent", map[string]any{"agentId": "x/../../me"}); !strings.Contains(msg, "not valid") {
			t.Errorf("%s: path in an id: %q", who, msg)
		}
	}

	// People can't connect an app to a workspace they aren't in.
	request := openRequest(e, authorizeURL(e, nil))
	if got, _ := pat.do("POST", "/v1/connected-apps/request", map[string]any{"request": request, "workspaceId": sam.home, "approve": true}, ""); got != 403 {
		t.Errorf("connecting to another workspace: %d", got)
	}
	// Nor see or end other people's connections.
	apps, _ := e.srv.Governance.ListConnectedApps(pat.home, "")
	if got, _ := sam.do("DELETE", "/v1/connected-apps/"+apps[0].ID, nil, ""); got != 404 {
		t.Errorf("ending another workspace's connection: %d", got)
	}
}

func first(a, _ string) string { return a }

func TestConnectedAppFollowsRoleAndPermissions(t *testing.T) {
	e := appEnv(t)
	pat := e.signIn("pat@acme.test")
	pat.must(201, "POST", "/v1/members", map[string]any{"email": "dev@acme.test", "role": "developer"}, "")
	dev := e.signIn("dev@acme.test")
	dev.accept()
	create := map[string]any{"name": "a", "instructions": "b", "harness": "demo"}

	reader := e.mcpWith(first(dev.connect(pat.home, "read")))
	if _, msg := callTool(t, reader, "create_agent", create); !strings.Contains(msg, `"build" permission`) {
		t.Errorf("read-only connection created an agent: %q", msg)
	}
	access, refresh := dev.connect(pat.home, "read", "build")
	builder := e.mcpWith(access)
	if _, msg := callTool(t, builder, "create_agent", create); msg != "" {
		t.Fatal(msg)
	}
	var id string
	for _, m := range pat.must(200, "GET", "/v1/members", nil, "")["members"].([]any) {
		if m := m.(map[string]any); m["email"] == "dev@acme.test" {
			id = m["id"].(string)
		}
	}
	pat.must(200, "PUT", "/v1/members/"+id, map[string]any{"role": "viewer"}, "")
	if _, msg := callTool(t, builder, "create_agent", create); !strings.Contains(msg, "insufficient") {
		t.Errorf("a viewer's connection created an agent: %q", msg)
	}

	// Removing the person ends their connections, and adding them back doesn't restore them.
	pat.must(200, "DELETE", "/v1/members/"+id, nil, "")
	if got := e.mcpStatus(access); got != 401 {
		t.Errorf("after removal: %d", got)
	}
	pat.must(201, "POST", "/v1/members", map[string]any{"email": "dev@acme.test", "role": "developer"}, "")
	e.signIn("dev@acme.test").accept()
	if got := e.mcpStatus(access); got != 401 {
		t.Errorf("after adding back: %d", got)
	}
	if status, out := e.token(map[string]string{"grant_type": "refresh_token", "refresh_token": refresh}); status != 400 || out["error"] != "invalid_grant" {
		t.Errorf("refresh after removal: %d %v", status, out)
	}
}

func TestAppTokensRotateAndEnd(t *testing.T) {
	e := appEnv(t)
	pat := e.signIn("pat@acme.test")
	refreshWith := func(tok string) (int, map[string]any) {
		return e.token(map[string]string{"grant_type": "refresh_token", "refresh_token": tok})
	}

	access, refresh := pat.connect(pat.home, "read")
	_, a := refreshWith(refresh)
	_, b := refreshWith(refresh) // a retry whose first answer was lost
	if a["refresh_token"] == nil || a["refresh_token"] == refresh || a["refresh_token"] != b["refresh_token"] {
		t.Fatalf("a quick retry should get the same refresh token: %v %v", a, b)
	}
	for _, tok := range []string{access, a["access_token"].(string), b["access_token"].(string)} {
		if got := e.mcpStatus(tok); got != 200 {
			t.Errorf("live access token: %d", got)
		}
	}
	if status, _ := e.token(map[string]string{"grant_type": "refresh_token", "refresh_token": a["refresh_token"].(string), "client_id": "https://other.example/c"}); status != 400 {
		t.Errorf("another client's refresh: %d", status)
	}
	// Once its successor is used, the first token is dead.
	if status, _ := refreshWith(a["refresh_token"].(string)); status != 200 {
		t.Fatalf("second refresh: %d", status)
	}
	if status, out := refreshWith(refresh); status != 400 || out["error"] != "invalid_grant" {
		t.Errorf("a used refresh token: %d %v", status, out)
	}

	// A code works once, and using it again ends the connection.
	q := pat.approve(openRequest(e, authorizeURL(e, nil)), pat.home, "read")
	_, first := e.redeem(q.Get("code"))
	if status, out := e.redeem(q.Get("code")); status != 400 || out["error"] != "invalid_grant" {
		t.Errorf("a used code: %d %v", status, out)
	}
	if got := e.mcpStatus(first["access_token"].(string)); got != 401 {
		t.Errorf("token of a replayed code: %d", got)
	}

	// Disconnecting and revoking end the tokens at once.
	access, refresh = pat.connect(pat.home, "read")
	if resp, err := http.PostForm(e.ts.URL+"/oauth/revoke", url.Values{"token": {refresh}, "client_id": {testClient}}); err != nil || resp.StatusCode != 200 {
		t.Fatal(err, resp)
	}
	if got := e.mcpStatus(access); got != 401 {
		t.Errorf("after revoking: %d", got)
	}
	access, _ = pat.connect(pat.home, "read")
	list := pat.must(200, "GET", "/v1/connected-apps", nil, "")
	if list["mcpUrl"] != e.ts.URL+"/mcp" {
		t.Errorf("mcpUrl: %v", list["mcpUrl"])
	}
	raw, _ := json.Marshal(list)
	if strings.Contains(string(raw), "ash\"") || strings.Contains(string(raw), "rotationKey") {
		t.Errorf("the list shows secrets: %s", raw)
	}
	for _, a := range list["apps"].([]any) {
		pat.must(200, "DELETE", "/v1/connected-apps/"+a.(map[string]any)["id"].(string), nil, "")
	}
	if got := e.mcpStatus(access); got != 401 {
		t.Errorf("after disconnecting: %d", got)
	}
}

func TestAppTokenRequestChecks(t *testing.T) {
	e := appEnv(t)
	pat := e.signIn("pat@acme.test")
	for name, change := range map[string]map[string]string{
		"wrong verifier":     {"code_verifier": "nope"},
		"no verifier":        {"code_verifier": ""},
		"other client":       {"client_id": "https://other.example/c"},
		"other redirect":     {"redirect_uri": "https://app.example/other"},
		"other resource":     {"resource": "https://elsewhere.example/mcp"},
		"unknown grant type": {"grant_type": "password"},
	} {
		code := pat.approve(openRequest(e, authorizeURL(e, nil)), pat.home, "read").Get("code")
		form := map[string]string{"grant_type": "authorization_code", "code": code, "code_verifier": testVerifier, "redirect_uri": testRedirect}
		for k, v := range change {
			form[k] = v
		}
		if status, out := e.token(form); status != 400 || out["access_token"] != nil {
			t.Errorf("%s: %d %v", name, status, out)
		}
	}
}

func TestAuthorizeChecksTheApp(t *testing.T) {
	e := appEnv(t)
	get := func(u string) (int, *url.URL) {
		resp, err := noFollow.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		loc, _ := url.Parse(resp.Header.Get("Location"))
		return resp.StatusCode, loc
	}
	// Bad clients and redirect addresses never send the browser anywhere.
	for name, change := range map[string]map[string]string{
		"unregistered redirect": {"redirect_uri": "https://evil.example/callback"},
		"similar redirect":      {"redirect_uri": testRedirect + "/../x"},
		"no redirect":           {"redirect_uri": ""},
		"script redirect":       {"redirect_uri": "javascript:alert(1)"},
		"other loopback path":   {"redirect_uri": "http://127.0.0.1:99/other"},
		"other loopback name":   {"redirect_uri": "http://localhost:99/callback"},
		"plain client id":       {"client_id": "test"},
		"http client id":        {"client_id": "http://app.example/client.json"},
		"private client id":     {"client_id": "https://127.0.0.1/client.json"},
	} {
		if status, loc := get(authorizeURL(e, change)); status != 400 || loc.String() != "" {
			t.Errorf("%s: %d %s", name, status, loc)
		}
	}
	// Other mistakes go back to the app, with the issuer.
	for code, change := range map[string]map[string]string{
		"unsupported_response_type": {"response_type": "token"},
		"invalid_request":           {"code_challenge_method": "plain"},
		"invalid_target":            {"resource": "https://elsewhere.example/mcp"},
	} {
		status, loc := get(authorizeURL(e, change))
		if q := loc.Query(); status != 302 || loc.Host != "app.example" || q.Get("error") != code || q.Get("iss") != e.ts.URL || q.Get("state") != "st" {
			t.Errorf("%s: %d %s", code, status, loc)
		}
	}

	pat := e.signIn("pat@acme.test")
	request := openRequest(e, authorizeURL(e, map[string]string{"scope": "read"}))
	if got, _ := pat.do("GET", "/v1/connected-apps/request?request="+url.QueryEscape("x"+request), nil, ""); got != 400 {
		t.Errorf("tampered request: %d", got)
	}
	// An app gets no more than it asked for, and an API key can't answer for a person.
	pat.approve(request, pat.home, "read", "build")
	code := pat.approve(request, pat.home, "read", "build").Get("code")
	if _, out := e.redeem(code); out["scope"] != "read" {
		t.Errorf("scope: %v", out)
	}
	if resp, _ := e.do("POST", "/v1/connected-apps/request", "root", map[string]any{"request": request, "workspaceId": "default", "approve": true}); resp.StatusCode != 403 {
		t.Errorf("an API key answered the consent page: %d", resp.StatusCode)
	}
	out := pat.must(200, "POST", "/v1/connected-apps/request", map[string]any{"request": request}, "")
	if to := out["redirectTo"].(string); !strings.Contains(to, "error=access_denied") || !strings.Contains(to, "iss=") {
		t.Errorf("declined: %s", to)
	}
}

func TestClientDocumentIsChecked(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateProbes = true
	fetches := 0
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		id := ts.URL + r.URL.Path
		switch r.URL.Path {
		case "/other":
			id = "https://claude.ai/client"
		case "/moved":
			http.Redirect(w, r, "/good", http.StatusFound)
			return
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat(" ", maxClientDoc+1)))
		}
		writeJSON(w, 200, map[string]any{"client_id": id, "client_name": "Good\n\u202e App", "redirect_uris": []string{testRedirect}})
	}))
	defer ts.Close()
	c, err := e.srv.oauthClientByID(context.Background(), ts.URL+"/good")
	if err != nil || c.Name != "Good App" {
		t.Fatalf("good: %+v %v", c, err)
	}
	for _, path := range []string{"/other", "/moved", "/big", "/", "/a/../good", "/good#x"} {
		if _, err := e.srv.oauthClientByID(context.Background(), ts.URL+path); err == nil {
			t.Errorf("%s was accepted", path)
		}
	}
	before := fetches
	_, _ = e.srv.oauthClientByID(context.Background(), ts.URL+"/good")
	_, _ = e.srv.oauthClientByID(context.Background(), ts.URL+"/other")
	if fetches != before {
		t.Error("documents aren't cached")
	}
	e.srv.AllowPrivateProbes = false
	e.srv.appClients = newClientCache()
	if _, _, err := e.srv.fetchOAuthClient(ts.URL + "/good"); err == nil {
		t.Error("a private address was fetched")
	}
}

func TestMCPWithoutAuthentication(t *testing.T) {
	e := newTestEnvWithDemo(t)
	e.srv.PublicURL = e.ts.URL
	cs := e.mcpSession(&mcp.StreamableClientTransport{})
	if out, msg := callTool(t, cs, "get_setup_status", nil); msg != "" || out["role"] != "admin" {
		t.Fatalf("local: %v %s", out, msg)
	}
	// A web page can't use it, and a wrong token isn't ignored.
	if resp, _ := e.do("POST", "/mcp", "", map[string]any{}, "Origin", "https://evil.example"); resp.StatusCode != 403 {
		t.Errorf("another site's page: %d", resp.StatusCode)
	}
	if got := e.mcpStatus("wrong"); got != 401 {
		t.Errorf("wrong token: %d", got)
	}
}

func TestOAuthNeedsAPublicURL(t *testing.T) {
	e := newTestEnv(t)
	e.srv.Governance.SetEnforceAuth(true)
	for public, want := range map[string]int{"http://127.0.0.1:8080": 404, "http://yaaf.example": 404, "https://yaaf.example": 200} {
		e.srv.PublicURL = public
		req, _ := http.NewRequest("GET", e.ts.URL+"/.well-known/oauth-authorization-server", nil)
		req.Host = "yaaf.example"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != want || (want == 200 && out["issuer"] != public) {
			t.Errorf("%s: %d %v", public, resp.StatusCode, out)
		}
	}
}

// Studio's fallback page must not answer addresses that belong to the control plane.
func TestStudioLeavesProtocolPathsToTheAPI(t *testing.T) {
	dist := t.TempDir()
	if err := os.WriteFile(filepath.Join(dist, "index.html"), []byte("studio"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := WithStudio(newTestEnv(t).srv.Handler(), dist, StudioConfig{})
	for path, studio := range map[string]bool{
		"/mcp": false, "/oauth/authorize": false, "/.well-known/oauth-authorization-server": false, "/.well-known/openid-configuration": false,
		"/scim/v2/ServiceProviderConfig": false, connectAppPath: true, "/agents": true,
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if (rec.Body.String() == "studio") != studio {
			t.Errorf("%s: %d %q", path, rec.Code, rec.Body)
		}
		if framed := rec.Header().Get("X-Frame-Options") == ""; path == connectAppPath && framed {
			t.Error("the consent page can be framed")
		}
	}
}
