package server

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/vault"
)

func browser(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// agreeToConnect opens the page of a sign-in, agrees and returns where that leads.
func agreeToConnect(t *testing.T, c *http.Client, base, state string) string {
	t.Helper()
	resp, err := c.Get(base + "/v1/oauth/start?state=" + url.QueryEscape(state))
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	_, rest, _ := strings.Cut(string(page), `name="secret" value="`)
	secret, _, _ := strings.Cut(rest, `"`)
	resp, err = c.PostForm(base+"/v1/oauth/start", url.Values{"state": {state}, "secret": {secret}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("agreeing: %d", resp.StatusCode)
	}
	if len(resp.Cookies()) != 1 || resp.Cookies()[0].MaxAge != connectCookieAge {
		t.Errorf("agreeing didn't renew the cookie: %v", resp.Cookies())
	}
	return resp.Header.Get("Location")
}

func TestConnectPageNamesTheChatApp(t *testing.T) {
	for user, want := range map[string]string{
		"slack:U012ABC": "the Slack user with the ID <code>U012ABC</code>",
		"teams:29:1abc": "the Microsoft Teams user with the ID <code>29:1abc</code>",
		"ann@x.test":    "the chat user <code>ann@x.test</code>",
	} {
		chat, id := chatUser(user)
		var b strings.Builder
		if err := connectPage.Execute(&b, map[string]string{"Provider": "github", "Chat": chat, "User": id}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), want) || strings.Contains(b.String(), "You'll sign in at") {
			t.Errorf("%s: no %q in %s", user, want, b.String())
		}
	}
}

func TestConnectLinkNeedsConsentInTheSameBrowser(t *testing.T) {
	exchanged := 0
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanged++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"tok"}`)
	}))
	defer provider.Close()
	e := newTestEnvWithDemo(t)
	v := e.srv.Vault
	v.SetPublicBaseURL(e.ts.URL)
	v.RegisterProvider(vault.ProviderConfig{Name: "github", ClientID: "id", ClientSecret: "s", AuthURL: provider.URL + "/authorize", TokenURL: provider.URL + "/token"})

	const user = `mallory"><script>alert(1)</script>`
	link, _, err := v.BeginConnectAuth(context.Background(), "run", user, "github", nil)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(link)
	state := u.Query().Get("state")

	do := func(resp *http.Response, err error) (*http.Response, string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	open := func(c *http.Client) (string, string) { // the page and its secret
		t.Helper()
		resp, page := do(c.Get(link))
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("opening the link: %d %v", resp.StatusCode, resp.Header)
		}
		_, rest, _ := strings.Cut(page, `name="secret" value="`)
		secret, _, _ := strings.Cut(rest, `"`)
		if secret == "" {
			t.Fatalf("no secret in the page:\n%s", page)
		}
		return page, secret
	}
	agree := func(c *http.Client, secret string) *http.Response {
		t.Helper()
		resp, _ := do(c.PostForm(e.ts.URL+"/v1/oauth/start", url.Values{"state": {state}, "secret": {secret}}))
		return resp
	}
	callback := func(c *http.Client) int {
		t.Helper()
		resp, _ := do(c.Get(e.ts.URL + "/v1/oauth/callback?code=c&state=" + url.QueryEscape(state)))
		return resp.StatusCode
	}
	connected := func() bool { return len(v.ListConnections(user)) > 0 }

	mallory, victim := browser(t), browser(t)

	// Before anyone agrees, the callback is refused.
	page, _ := open(victim)
	if strings.Contains(page, "<script>") || !strings.Contains(page, "mallory") {
		t.Fatalf("the page must name the user, escaped:\n%s", page)
	}
	if got := callback(victim); got != http.StatusForbidden {
		t.Fatalf("callback without consent: %d", got)
	}

	// Mallory agrees, then sends the provider's address to the victim.
	_, malloryKnows := open(mallory)
	if got := agree(mallory, malloryKnows); got.StatusCode != http.StatusSeeOther || !strings.HasPrefix(got.Header.Get("Location"), provider.URL+"/authorize?") {
		t.Fatalf("agreeing: %d %s", got.StatusCode, got.Header.Get("Location"))
	}
	for name, c := range map[string]*http.Client{"the victim": victim, "a browser without cookies": browser(t)} {
		if got := callback(c); got != http.StatusForbidden {
			t.Fatalf("callback in %s: %d", name, got)
		}
	}
	// Nor can her page agree for the victim, with a secret that isn't the victim's.
	for _, secret := range []string{malloryKnows, ""} {
		if got := agree(victim, secret); got.StatusCode != http.StatusForbidden {
			t.Fatalf("agreeing with secret %q: %d", secret, got.StatusCode)
		}
	}
	if connected() || exchanged != 0 {
		t.Fatalf("connected=%v, codes exchanged: %d", connected(), exchanged)
	}

	// The refused tries didn't end the sign-in. A second tab keeps the first one working.
	_, first := open(mallory)
	if _, second := open(mallory); second != first {
		t.Fatal("opening the link again changed the secret")
	}
	if got := agree(mallory, first); got.StatusCode != http.StatusSeeOther {
		t.Fatalf("agreeing: %d", got.StatusCode)
	}
	if got := callback(mallory); got != http.StatusOK || !connected() {
		t.Fatalf("callback: %d, connected=%v", got, connected())
	}
	if got := callback(mallory); got == http.StatusOK || exchanged != 1 {
		t.Fatalf("callback again: %d, codes exchanged: %d", got, exchanged)
	}
	if resp, _ := do(mallory.Get(link)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("opening a used link: %d", resp.StatusCode)
	}
}
