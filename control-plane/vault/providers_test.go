package vault

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	aliceInA = "tenant:ws_a:user:alice"
	aliceInB = "tenant:ws_b:user:alice"
)

// tokenServer is a provider's token endpoint. It answers with a token named after the
// client that asked, and remembers the last request.
type tokenServer struct {
	*httptest.Server
	form      url.Values
	basicUser string
	reply     string // instead of a token, with status 400
}

func newTokenServer(t *testing.T) *tokenServer {
	ts := &tokenServer{}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		ts.form = r.PostForm
		ts.basicUser, _, _ = r.BasicAuth()
		if ts.reply != "" {
			http.Error(w, ts.reply, http.StatusBadRequest)
			return
		}
		client := r.PostForm.Get("client_id") + ts.basicUser
		fmt.Fprintf(w, `{"access_token":"token-of-%s","refresh_token":"r","expires_in":3600}`, client)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func (ts *tokenServer) app(client string) ProviderConfig {
	return ProviderConfig{Name: "github", ClientID: client, ClientSecret: "s", AuthURL: ts.URL + "/authorize", TokenURL: ts.URL + "/token"}
}

func register(t *testing.T, v *Vault, ws string, cfg ProviderConfig) {
	t.Helper()
	if err := v.RegisterProviderFor(ws, cfg); err != nil {
		t.Fatal(err)
	}
}

// begin starts a sign-in and returns its state and the provider's address for it.
func begin(t *testing.T, v *Vault, user string) (string, url.Values) {
	t.Helper()
	connect, _, err := v.BeginConnectAuth(context.Background(), "run", user, "github", nil)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(connect)
	state := u.Query().Get("state")
	to, err := v.BuildAuthorizeRedirect(state)
	if err != nil {
		t.Fatal(err)
	}
	u, _ = url.Parse(to)
	return state, u.Query()
}

func connect(t *testing.T, v *Vault, ws, user string) {
	t.Helper()
	state, _ := begin(t, v, user)
	if _, _, err := v.ExchangeCallback(context.Background(), ws, state, "code"); err != nil {
		t.Fatal(err)
	}
}

func token(t *testing.T, v *Vault, user string) string {
	t.Helper()
	tok, _, err := v.GetAccessToken(context.Background(), user, "github")
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestWorkspacesUseTheirOwnOAuthApps(t *testing.T) {
	ts := newTokenServer(t)
	v := New("k", "https://yaaf.test")
	v.SetAllowPrivateEndpoints(true)
	register(t, v, "ws_a", ts.app("app-a"))

	if _, _, err := v.BeginConnectAuth(context.Background(), "run", aliceInB, "github", nil); err == nil {
		t.Fatal("ws_b could use ws_a's app")
	}
	register(t, v, "default", ts.app("shared"))

	for _, c := range []struct{ ws, user, client, callback string }{
		{"ws_a", aliceInA, "app-a", "https://yaaf.test/v1/oauth/callback/ws_a"},
		{"", aliceInB, "shared", "https://yaaf.test/v1/oauth/callback"},
		{"", "alice", "shared", "https://yaaf.test/v1/oauth/callback"},
	} {
		_, q := begin(t, v, c.user)
		if q.Get("client_id") != c.client || q.Get("redirect_uri") != c.callback {
			t.Errorf("%s: sent to the provider with %v", c.user, q)
		}
		connect(t, v, c.ws, c.user)
		if got := token(t, v, c.user); got != "token-of-"+c.client {
			t.Errorf("%s: token %q", c.user, got)
		}
		if ts.form.Get("redirect_uri") != c.callback {
			t.Errorf("%s: exchanged with %v", c.user, ts.form)
		}
	}

	list, err := v.ListProvidersFor("ws_a")
	if err != nil || len(list) != 1 || list[0].ClientID != "app-a" || list[0].ClientSecret != "" {
		t.Errorf("ws_a's apps: %+v %v", list, err)
	}
	if ok, _ := v.DeleteProviderFor("ws_b", "github"); ok {
		t.Error("ws_b deleted an app that isn't its own")
	}
	if ok, err := v.DeleteProviderFor("ws_a", "github"); !ok || err != nil {
		t.Errorf("delete: %v %v", ok, err)
	}
	if got := token(t, v, aliceInA); got != "" {
		t.Errorf("a deleted app's token is still used: %q", got)
	}
	if got := token(t, v, "alice"); got == "" {
		t.Error("deleting ws_a's app ended a connection to the shared one")
	}
}

// A workspace controls its app's addresses. Its authorization URL could send people to the
// real provider with another app's client id; the code then must not reach its token URL.
func TestCallbackMustMatchTheApp(t *testing.T) {
	ts := newTokenServer(t)
	v := New("k", "https://yaaf.test")
	v.SetAllowPrivateEndpoints(true)
	register(t, v, "", ts.app("shared"))
	register(t, v, "ws_a", ts.app("app-a"))
	stateA, _ := begin(t, v, aliceInA)
	stateB, _ := begin(t, v, aliceInB)
	for _, c := range []struct{ callback, state string }{{"", stateA}, {"ws_b", stateA}, {"ws_a", stateB}} {
		if _, _, err := v.ExchangeCallback(context.Background(), c.callback, c.state, "stolen"); err == nil {
			t.Errorf("a code from callback %q was exchanged", c.callback)
		}
	}
	if ts.form != nil {
		t.Fatalf("a token endpoint was called: %v", ts.form)
	}
	if _, _, err := v.ExchangeCallback(context.Background(), "ws_a", stateA, "code"); err != nil {
		t.Errorf("the real callback failed afterwards: %v", err)
	}
}

func TestReplacedAppAsksToConnectAgain(t *testing.T) {
	ts := newTokenServer(t)
	v := New("k", "https://yaaf.test")
	v.SetAllowPrivateEndpoints(true)
	register(t, v, "", ts.app("shared"))
	connect(t, v, "", aliceInB)
	ts.form = nil

	register(t, v, "ws_b", ts.app("app-b"))
	if got := token(t, v, aliceInB); got != "" {
		t.Errorf("the shared app's token was used with ws_b's app: %q", got)
	}
	if ts.form != nil {
		t.Errorf("the shared app's refresh token was sent to ws_b's app: %v", ts.form)
	}
	if n := len(v.ListConnections(aliceInB)); n != 0 {
		t.Errorf("%d connections still listed", n)
	}
	connect(t, v, "ws_b", aliceInB)
	if got := token(t, v, aliceInB); got != "token-of-app-b" {
		t.Errorf("after connecting again: %q", got)
	}
}

func TestEndedGrantAsksToConnectAgain(t *testing.T) {
	ts := newTokenServer(t)
	v := New("k", "https://yaaf.test")
	register(t, v, "", ts.app("shared"))
	expired := TokenRecord{AccessToken: "old", RefreshToken: "r", ExpiresAt: time.Now().Add(-time.Hour)}
	if err := v.StoreToken("alice", "github", expired); err != nil {
		t.Fatal(err)
	}

	ts.reply = `{"error":"server_error"}`
	if _, _, err := v.GetAccessToken(context.Background(), "alice", "github"); err == nil {
		t.Error("a failed refresh wasn't reported")
	}
	if len(v.ListConnections("alice")) != 1 {
		t.Error("a failed refresh ended the connection")
	}
	ts.reply = `{"error":"invalid_grant"}`
	if tok, ok, err := v.GetAccessToken(context.Background(), "alice", "github"); tok != "" || ok || err != nil {
		t.Errorf("revoked grant: %q %v %v, want not connected", tok, ok, err)
	}
	if len(v.ListConnections("alice")) != 0 {
		t.Error("the revoked connection is still there")
	}
}

func TestBasicTokenAuth(t *testing.T) {
	ts := newTokenServer(t)
	v := New("k", "https://yaaf.test")
	app := ts.app("shared")
	app.TokenAuth = TokenAuthBasic
	register(t, v, "", app)
	connect(t, v, "", "alice")
	if ts.basicUser != "shared" || ts.form.Has("client_secret") || ts.form.Get("code") != "code" {
		t.Errorf("basic user %q, form %v", ts.basicUser, ts.form)
	}
}

func TestWorkspaceAppsReachOnlyPublicAddresses(t *testing.T) {
	ts := newTokenServer(t)
	v := New("k", "https://yaaf.test")
	ok := ProviderConfig{Name: "crm", AuthURL: "https://crm.example.com/a", TokenURL: "https://crm.example.com/t"}
	if err := v.RegisterProviderFor("ws_a", ok); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"http://crm.example.com/t", "https://localhost/t", "https://127.0.0.1/t", "https://169.254.169.254/t",
		"https://metadata.google.internal/t", "https://u:p@crm.example.com/t", "javascript:alert(1)", "https://"} {
		for _, cfg := range []ProviderConfig{{Name: "crm", AuthURL: ok.AuthURL, TokenURL: bad}, {Name: "crm", AuthURL: bad, TokenURL: ok.TokenURL}} {
			if err := v.RegisterProviderFor("ws_a", cfg); !errors.Is(err, ErrInvalidProvider) {
				t.Errorf("%+v: %v", cfg, err)
			}
		}
	}
	if err := v.RegisterProviderFor("ws_a", ProviderConfig{Name: "</script>", AuthURL: ok.AuthURL, TokenURL: ok.TokenURL}); !errors.Is(err, ErrInvalidProvider) {
		t.Errorf("bad name: %v", err)
	}

	// A public name can resolve to a private address, so the connection is checked too.
	v.SetAllowPrivateEndpoints(true)
	register(t, v, "ws_a", ts.app("app-a"))
	v.SetAllowPrivateEndpoints(false)
	state, _ := begin(t, v, aliceInA)
	if _, _, err := v.ExchangeCallback(context.Background(), "ws_a", state, "code"); err == nil || !strings.Contains(err.Error(), "not public") {
		t.Errorf("exchange with a loopback token endpoint: %v", err)
	}
	if ts.form != nil {
		t.Error("the loopback token endpoint was called")
	}
}

func TestOAuthAppsSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.json")
	open := func() *Vault {
		v := New("k", "https://yaaf.test")
		if err := v.AttachFile(path); err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := open()
	register(t, v, "", ProviderConfig{Name: "shared", AuthURL: "https://a.test", TokenURL: "https://t.test"})
	register(t, v, "ws_a", ProviderConfig{Name: "own", AuthURL: "https://a.example.com", TokenURL: "https://t.example.com"})
	v = open()
	if list, err := v.ListProvidersFor("ws_a"); err != nil || len(list) != 2 {
		t.Fatalf("after a restart: %+v %v", list, err)
	}
	if err := v.PurgeTenant("ws_a"); err != nil {
		t.Fatal(err)
	}
	if list, _ := open().ListProvidersFor("ws_a"); len(list) != 1 || list[0].Name != "shared" {
		t.Errorf("after deleting ws_a: %+v", list)
	}
}
