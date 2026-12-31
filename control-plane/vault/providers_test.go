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
	"sync"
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
	reply     string // instead of a token
	status    int    // of reply
}

func newTokenServer(t *testing.T) *tokenServer {
	ts := &tokenServer{status: http.StatusBadRequest}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		ts.form = r.PostForm
		ts.basicUser, _, _ = r.BasicAuth()
		if ts.reply != "" {
			http.Error(w, ts.reply, ts.status)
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
	to, err := v.ConfirmSignIn(context.Background(), state, "browser")
	if err != nil {
		t.Fatal(err)
	}
	u, _ = url.Parse(to)
	return state, u.Query()
}

func connect(t *testing.T, v *Vault, ws, user string) {
	t.Helper()
	state, _ := begin(t, v, user)
	if _, _, err := v.ExchangeCallback(context.Background(), ws, state, "code", "browser"); err != nil {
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
		{"ws_a", aliceInA, "app-a", "https://yaaf.test/v1/oauth/workspaces/ws_a/callback"},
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
		if _, _, err := v.ExchangeCallback(context.Background(), c.callback, c.state, "stolen", "browser"); err == nil {
			t.Errorf("a code from callback %q was exchanged", c.callback)
		}
	}
	if ts.form != nil {
		t.Fatalf("a token endpoint was called: %v", ts.form)
	}
	if _, _, err := v.ExchangeCallback(context.Background(), "ws_a", stateA, "code", "browser"); err != nil {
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
	for _, c := range []struct {
		status int
		reply  string
	}{{400, "invalid_grant"}, {200, "bad_refresh_token"}, {200, "invalid_refresh_token"}} {
		if err := v.StoreToken("alice", "github", expired); err != nil {
			t.Fatal(err)
		}
		ts.status, ts.reply = c.status, `{"ok":false,"error":"`+c.reply+`"}`
		if tok, ok, err := v.GetAccessToken(context.Background(), "alice", "github"); tok != "" || ok || err != nil {
			t.Errorf("%s: %q %v %v, want not connected", c.reply, tok, ok, err)
		}
		if len(v.ListConnections("alice")) != 0 {
			t.Errorf("%s: the connection is still there", c.reply)
		}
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
	if _, _, err := v.ExchangeCallback(context.Background(), "ws_a", state, "code", "browser"); err == nil || !strings.Contains(err.Error(), "not public") {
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

// Calls that find the same expired token refresh it once, even though the provider accepts
// each refresh token only once.
func TestParallelCallsRefreshOnce(t *testing.T) {
	var mu sync.Mutex
	current, refreshes := "r0", 0
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		defer mu.Unlock()
		if r.PostForm.Get("refresh_token") != current {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		refreshes++
		current = fmt.Sprintf("r%d", refreshes)
		fmt.Fprintf(w, `{"access_token":"new","refresh_token":%q,"expires_in":3600}`, current)
	}))
	defer idp.Close()
	v := New("k", "https://yaaf.test")
	register(t, v, "", ProviderConfig{Name: "github", ClientID: "c", AuthURL: idp.URL, TokenURL: idp.URL})
	for round := 1; round <= 50; round++ {
		if err := v.StoreToken("alice", "github", TokenRecord{AccessToken: "old", RefreshToken: current, ExpiresAt: time.Now().Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if tok, ok, err := v.GetAccessToken(context.Background(), "alice", "github"); tok != "new" || !ok || err != nil {
					t.Errorf("round %d: %q %v %v", round, tok, ok, err)
				}
			}()
		}
		wg.Wait()
		if refreshes != round {
			t.Fatalf("round %d: %d refreshes", round, refreshes)
		}
	}
	// Someone who asks to connect although the user just did isn't left waiting.
	_, done, err := v.BeginConnectAuth(context.Background(), "run", "alice", "github", nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("still waiting for a connection that exists")
	}
}

func TestOldTokensAreTiedToTheAppOnRefresh(t *testing.T) {
	ts := newTokenServer(t)
	v := New("k", "https://yaaf.test")
	register(t, v, "", ts.app("shared"))
	if err := v.StoreToken("alice", "github", TokenRecord{AccessToken: "old", RefreshToken: "r", ExpiresAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := token(t, v, "alice"); got != "token-of-shared" {
		t.Fatalf("refresh: %q", got)
	}
	ts.form = nil
	moved := ts.app("shared")
	moved.TokenURL += "/elsewhere"
	register(t, v, "", moved)
	if got := token(t, v, "alice"); got != "" || ts.form != nil {
		t.Errorf("after the token URL changed: %q, sent %v", got, ts.form)
	}
}

// Workspaces choose where people are sent, so only providers yaaf knows need no question.
func TestUnknownSignInPagesAreConfirmed(t *testing.T) {
	v := New("k", "https://yaaf.test")
	for _, c := range []struct{ ws, user, auth, confirm, host string }{
		{"ws_a", aliceInA, "https://phish.example.com/login", "ws_a", "phish.example.com"},
		{"ws_a", aliceInA, "https://github.com/login/oauth/authorize?prompt=select_account", "", ""},
		{"ws_a", aliceInA, "https://github.com/some/page", "ws_a", "github.com"},
		{"", "alice", "https://idp.internal/login", "", ""},
	} {
		register(t, v, c.ws, ProviderConfig{Name: "github", AuthURL: c.auth, TokenURL: "https://t.example.com"})
		connect, _, err := v.BeginConnectAuth(context.Background(), "run", c.user, "github", nil)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(connect)
		state := u.Query().Get("state")
		if in, err := v.PendingSignIn(context.Background(), state); err != nil || in.Workspace != c.confirm || in.Host != c.host {
			t.Errorf("%s: %+v, %v", c.auth, in, err)
		}
		if to, err := v.ConfirmSignIn(context.Background(), state, "browser"); err != nil || !strings.HasPrefix(to, c.auth) {
			t.Errorf("%s: %s, %v", c.auth, to, err)
		}
	}
}

// A sign-in can finish, or its user be deleted, while the person agrees in another tab.
func TestConfirmingDoesNotBringBackAnEndedSignIn(t *testing.T) {
	for _, shared := range []bool{false, true} {
		v := New("k", "https://yaaf.test")
		if shared {
			_, db := newFakeDB()
			if err := v.AttachPostgres(db); err != nil {
				t.Fatal(err)
			}
		}
		ctx := context.Background()
		st := pendingOAuthState{State: "s", EndUserID: "alice", Provider: "github", CreatedAt: time.Now()}
		if err := v.saveState(st); err != nil {
			t.Fatal(err)
		}
		st.Browser = []byte("b")
		if err := v.updateState(ctx, st); err != nil {
			t.Fatal(err)
		}
		if got, err := v.takeState(ctx, "s"); err != nil || string(got.Browser) != "b" {
			t.Fatalf("shared=%v: took %+v, %v", shared, got, err)
		}
		if err := v.updateState(ctx, st); !errors.Is(err, ErrUnknownState) {
			t.Errorf("shared=%v: updating an ended sign-in: %v", shared, err)
		}
		if _, err := v.loadState(ctx, "s"); !errors.Is(err, ErrUnknownState) {
			t.Errorf("shared=%v: the sign-in came back: %v", shared, err)
		}
	}
}

// An admin who disconnects while a refresh is on its way stays disconnected: the refreshed
// token is not stored over the removal.
func TestDisconnectDuringARefreshHolds(t *testing.T) {
	asked, release := make(chan struct{}), make(chan struct{})
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(asked)
		<-release
		fmt.Fprint(w, `{"access_token":"new","refresh_token":"r1","expires_in":3600}`)
	}))
	defer idp.Close()
	v := New("k", "https://yaaf.test")
	register(t, v, "", ProviderConfig{Name: "github", ClientID: "c", AuthURL: idp.URL, TokenURL: idp.URL})
	owner := "tenant:default:account:_workspace:user:workspace"
	if err := v.StoreToken(owner, "github", TokenRecord{AccessToken: "old", RefreshToken: "r0", ExpiresAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		tok string
		ok  bool
		err error
	}
	got := make(chan answer, 1)
	go func() {
		tok, ok, err := v.GetAccessToken(context.Background(), owner, "github")
		got <- answer{tok, ok, err}
	}()
	<-asked
	if err := v.DeleteConnection(owner, "github"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if a := <-got; a.ok || a.tok != "" || a.err != nil {
		t.Errorf("the call that was refreshing: %+v, want not connected", a)
	}
	if tok, ok, err := v.GetAccessToken(context.Background(), owner, "github"); ok || tok != "" || err != nil {
		t.Errorf("after the refresh finished: %q %v %v, want not connected", tok, ok, err)
	}
	if list := v.ListConnections(owner); len(list) != 0 {
		t.Errorf("the connection is back: %+v", list)
	}
}

// A key rotation encrypts a connection again while leaving it the same connection. A
// refresh that was on its way stores its token into it, and the connection is kept.
func TestKeyRotationDuringARefreshKeepsTheConnection(t *testing.T) {
	asked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("refresh_token") != "r0" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest) // each one works once
			return
		}
		once.Do(func() { close(asked) })
		<-release
		fmt.Fprint(w, `{"access_token":"new","refresh_token":"r1","expires_in":3600}`)
	}))
	defer idp.Close()
	t.Setenv("YAAF_KMS_PROVIDER", "")
	t.Setenv("YAAF_VAULT_KEYS", "v2=keyring-secret-version-2-xyz")
	t.Setenv("YAAF_VAULT_ACTIVE_KEY", "")
	v := New("k", "https://yaaf.test")
	register(t, v, "", ProviderConfig{Name: "github", ClientID: "c", AuthURL: idp.URL, TokenURL: idp.URL})
	if err := v.StoreToken("alice", "github", TokenRecord{AccessToken: "old", RefreshToken: "r0", ExpiresAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	go func() {
		tok, _, _ := v.GetAccessToken(context.Background(), "alice", "github")
		got <- tok
	}()
	<-asked
	if _, err := v.ConfigureKMSFromEnv(); err != nil {
		t.Fatal(err)
	}
	if _, err := v.RotateToLocalKey("v2"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if tok := <-got; tok != "new" {
		t.Errorf("the call that was refreshing got %q, want the new token", tok)
	}
	if tok, ok, err := v.GetAccessToken(context.Background(), "alice", "github"); tok != "new" || !ok || err != nil {
		t.Errorf("afterwards: %q %v %v, want the new token", tok, ok, err)
	}
}

// A refresh keeps the time the account was connected, and its scopes.
func TestRefreshKeepsTheSignInTime(t *testing.T) {
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"new","refresh_token":"r1","expires_in":3600}`)
	}))
	defer idp.Close()
	v := New("k", "https://yaaf.test")
	register(t, v, "", ProviderConfig{Name: "github", ClientID: "c", AuthURL: idp.URL, TokenURL: idp.URL})
	signedIn := time.Now().Add(-90 * 24 * time.Hour).UTC().Truncate(time.Second)
	if err := v.StoreToken("alice", "github", TokenRecord{AccessToken: "old", RefreshToken: "r0", Scopes: []string{"repo"}, ExpiresAt: time.Now().Add(-time.Hour), SignedInAt: signedIn}); err != nil {
		t.Fatal(err)
	}
	if tok, _, err := v.GetAccessToken(context.Background(), "alice", "github"); tok != "new" || err != nil {
		t.Fatalf("refresh: %q %v", tok, err)
	}
	got := v.ListSignedInConnections("alice")
	if len(got) != 1 || !got[0].ConnectedAt.Equal(signedIn) || len(got[0].Scopes) != 1 || got[0].Scopes[0] != "repo" {
		t.Errorf("after a refresh: %+v, want connected at %v with scope repo", got, signedIn)
	}
}

// A connection records the scopes it has: what the provider says it granted, or else what
// was asked for, which is the app's own list when the request names none.
func TestConnectionRecordsItsScopes(t *testing.T) {
	for name, c := range map[string]struct {
		answer string
		asked  []string
		want   string
	}{
		"the provider says":      {`{"access_token":"t","scope":"repo,read:user"}`, []string{"repo"}, "repo read:user"},
		"the provider says none": {`{"access_token":"t","scope":""}`, []string{"repo"}, ""},
		"asked by name":          {`{"access_token":"t"}`, []string{"gist"}, "gist"},
		"the app's own scope":    {`{"access_token":"t"}`, nil, "repo"},
	} {
		t.Run(name, func(t *testing.T) {
			idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, c.answer) }))
			defer idp.Close()
			v := New("k", "https://yaaf.test")
			v.SetAllowPrivateEndpoints(true)
			register(t, v, "", ProviderConfig{Name: "github", ClientID: "c", AuthURL: idp.URL, TokenURL: idp.URL, Scopes: []string{"repo"}})
			connect, _, err := v.BeginConnectAuth(context.Background(), "", "alice", "github", c.asked)
			if err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(connect)
			state := u.Query().Get("state")
			if _, err := v.ConfirmSignIn(context.Background(), state, "browser"); err != nil {
				t.Fatal(err)
			}
			if _, _, err := v.ExchangeCallback(context.Background(), "", state, "code", "browser"); err != nil {
				t.Fatal(err)
			}
			got := v.ListSignedInConnections("alice")
			if len(got) != 1 || strings.Join(got[0].Scopes, " ") != c.want {
				t.Errorf("%+v, want scopes %q", got, c.want)
			}
		})
	}
}
