package server

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

func TestWorkspaceAdminsManageTheirOAuthApps(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	alice, bob := e.signIn("alice@a.test"), e.signIn("bob@b.test")
	const path = "/v1/oauth/providers"
	app := map[string]any{"name": "github", "clientId": "alices-app", "clientSecret": "alices-secret", "authUrl": "https://github.com/a", "tokenUrl": "https://github.com/t"}

	alice.must(201, "POST", path, app, "")
	got := alice.must(200, "GET", path, nil, "")
	if s := toJSON(got); !strings.Contains(s, "alices-app") || strings.Contains(s, "alices-secret") {
		t.Errorf("alice's apps: %s", s)
	}
	if cb, _ := got["callbackUrl"].(string); !strings.HasSuffix(cb, "/v1/oauth/workspaces/"+alice.home+"/callback") {
		t.Errorf("callback URL: %q", cb)
	}

	// Nobody else sees or removes it, and it doesn't become a shared one.
	bob.must(403, "GET", path, nil, alice.home)
	bob.must(403, "POST", path, app, alice.home)
	bob.must(404, "DELETE", path+"/github", nil, "")
	_, op := e.do("GET", path, "root", nil)
	for name, out := range map[string]map[string]any{"bob": bob.must(200, "GET", path, nil, ""), "operator": op} {
		if strings.Contains(toJSON(out), "alices-app") {
			t.Errorf("%s sees alice's app: %v", name, out)
		}
	}

	// A shared app is listed as such, and only the operator can remove it.
	if resp, out := e.do("POST", path, "root", map[string]any{"name": "linear", "clientId": "shared", "authUrl": "https://linear.app/a", "tokenUrl": "https://linear.app/t"}); resp.StatusCode != 201 {
		t.Fatalf("operator: %d %v", resp.StatusCode, out)
	}
	if s := toJSON(bob.must(200, "GET", path, nil, "")); !strings.Contains(s, `"shared":true`) {
		t.Errorf("bob's apps: %s", s)
	}
	bob.must(404, "DELETE", path+"/linear", nil, "")

	// Within the workspace it takes an admin.
	alice.must(201, "POST", "/v1/members", map[string]any{"email": "bob@b.test", "role": "developer"}, "")
	bob.accept()
	bob.must(200, "GET", path, nil, alice.home)
	bob.must(403, "POST", path, app, alice.home)
	bob.must(403, "DELETE", path+"/github", nil, alice.home)

	alice.must(400, "POST", path, map[string]any{"name": "x", "authUrl": "https://a.test", "tokenUrl": "http://169.254.169.254/token"}, "")
	alice.must(200, "DELETE", path+"/github", nil, "")
}

func TestOAuthCallbackPages(t *testing.T) {
	e := newTestEnv(t)
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"access_token":"x"}`) }))
	defer idp.Close()
	const name = `</script><script>alert(1)</script>`
	if err := e.srv.Vault.RegisterProvider(vault.ProviderConfig{Name: name, AuthURL: idp.URL, TokenURL: idp.URL}); err != nil {
		t.Fatal(err)
	}
	connect, _, err := e.srv.Vault.BeginConnectAuth(t.Context(), "run", mcpproxy.ScopedEndUser("", "", "u"), name, nil)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(connect)
	// Saying no at the provider doesn't use up the sign-in.
	declined, err := http.Get(e.ts.URL + "/v1/oauth/callback?error=access_denied%3Cb%3E&" + u.RawQuery)
	if err != nil {
		t.Fatal(err)
	}
	said, _ := io.ReadAll(declined.Body)
	declined.Body.Close()
	if declined.StatusCode != 400 || !strings.Contains(string(said), "<code>access_denied&lt;b&gt;</code>") {
		t.Errorf("declined: %d %s", declined.StatusCode, said)
	}
	c, state := browser(t), u.Query().Get("state")
	agreeToConnect(t, c, e.ts.URL, state)
	resp, err := c.Get(e.ts.URL + "/v1/oauth/callback?code=c&" + u.RawQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || strings.Contains(string(page), "<script>alert") {
		t.Errorf("%d %s", resp.StatusCode, page)
	}
}

// Two instances share OAuth apps and connections through Postgres. When a refresh token is
// refused because the other instance just used it, the new connection is kept.
func TestOAuthAppsOnSeveralInstances(t *testing.T) {
	db := testDatabase(t)
	open := func() *vault.Vault {
		v := vault.New("test-secret", "https://yaaf.test")
		v.SetAllowPrivateEndpoints(true)
		if err := v.AttachPostgres(db); err != nil {
			t.Fatal(err)
		}
		return v
	}
	a, b := open(), open()
	user := mcpproxy.ScopedEndUser("ws_a", "", "u")
	var rotated func()
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if f := rotated; f != nil {
			go func() { time.Sleep(4 * time.Second); f() }() // saved a moment later
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"error":"invalid_grant"}`)
	}))
	defer idp.Close()
	if err := a.RegisterProviderFor("ws_a", vault.ProviderConfig{Name: "crm", ClientID: "c", AuthURL: idp.URL, TokenURL: idp.URL}); err != nil {
		t.Fatal(err)
	}
	if list, err := b.ListProvidersFor("ws_a"); err != nil || len(list) != 1 {
		t.Fatalf("the other instance lists %v %v", list, err)
	}
	put := func(v *vault.Vault, token string, expires time.Duration) {
		t.Helper()
		if err := v.StoreToken(user, "crm", vault.TokenRecord{AccessToken: token, RefreshToken: "r", ExpiresAt: time.Now().Add(expires), ClientID: "c", Workspace: "ws_a"}); err != nil {
			t.Fatal(err)
		}
	}
	put(a, "old", -time.Hour)
	rotated = func() { put(b, "new", time.Hour) }
	if tok, ok, err := a.GetAccessToken(t.Context(), user, "crm"); tok != "new" || !ok || err != nil {
		t.Errorf("after the other instance refreshed: %q %v %v", tok, ok, err)
	}
	rotated = nil
	a.RefreshGrace = time.Second
	put(a, "old", -time.Hour)
	if tok, ok, err := a.GetAccessToken(t.Context(), user, "crm"); tok != "" || ok || err != nil {
		t.Errorf("revoked: %q %v %v", tok, ok, err)
	}
	if n := len(b.ListConnections(user)); n != 0 {
		t.Errorf("the other instance still lists %d connections", n)
	}

	// An app that can't be read isn't one that was removed: the connection stays.
	put(a, "good", time.Hour)
	if _, err := db.Exec("ALTER TABLE workspace_secrets RENAME TO hidden"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := freshVault(db).GetAccessToken(t.Context(), user, "crm"); err == nil {
		t.Error("an unreadable app wasn't reported")
	}
	if _, err := db.Exec("ALTER TABLE hidden RENAME TO workspace_secrets"); err != nil {
		t.Fatal(err)
	}
	if tok, ok, err := a.GetAccessToken(t.Context(), user, "crm"); tok != "good" || !ok || err != nil {
		t.Errorf("after the app couldn't be read: %q %v %v", tok, ok, err)
	}
}

// freshVault is a vault on db that has read nothing yet.
func freshVault(db *sql.DB) *vault.Vault {
	v := vault.New("test-secret", "https://yaaf.test")
	_ = v.AttachPostgres(db) // fails on the hidden table, after attaching
	return v
}

func TestOAuthStartNamesAnUnknownDestination(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	alice := e.signIn("alice@a.test")
	alice.must(200, "PUT", "/v1/workspaces/"+alice.home, map[string]any{"name": "Alice <b>& co"}, "")
	alice.must(201, "POST", "/v1/oauth/providers", map[string]any{"name": "crm", "clientId": "c", "authUrl": "https://crm.example.com/login", "tokenUrl": "https://crm.example.com/t"}, "")
	connect, _, err := e.srv.Vault.BeginConnectAuth(t.Context(), "run", mcpproxy.ScopedEndUser(alice.home, "", "u"), "crm", nil)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(connect)
	resp, err := http.Get(e.ts.URL + u.RequestURI())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	for _, want := range []string{"<strong>Alice &lt;b&gt;&amp; co</strong>", "<strong>crm.example.com</strong>", "Continue to crm.example.com<"} {
		if !strings.Contains(string(page), want) {
			t.Errorf("no %q in %s", want, page)
		}
	}
	c := browser(t)
	if to := agreeToConnect(t, c, e.ts.URL, u.Query().Get("state")); !strings.HasPrefix(to, "https://crm.example.com/login?") {
		t.Errorf("agreeing led to %s", to)
	}
	// Its app has its own callback, also in the right browser.
	resp, err = c.Get(e.ts.URL + "/v1/oauth/callback?code=c&" + u.RawQuery)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("another app's callback: %d", resp.StatusCode)
	}
}
