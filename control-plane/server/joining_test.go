package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// firstSignIn sends someone through sign-in and returns where the browser goes and its cookies.
func firstSignIn(e *testEnv, email string) (string, map[string]string) {
	e.t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", e.ts.URL+"/v1/auth/sso/callback", nil)
	e.srv.completeSSOLogin(w, r, enterprise.SSOIdentity{Issuer: "https://idp", Subject: "s-" + email, Email: email}, "/agents")
	cookies := map[string]string{}
	for _, c := range w.Result().Cookies() {
		cookies[c.Name] = c.Value
	}
	return w.Header().Get("Location"), cookies
}

func (e *testEnv) joining(method, token string, body any) (int, map[string]any, string) {
	e.t.Helper()
	resp, out := e.do(method, "/v1/auth/join", "", body, "Cookie", joinCookie+"="+token, "Origin", e.ts.URL)
	session := ""
	for _, c := range resp.Cookies() {
		if c.Name == enterprise.SessionCookieName {
			session = c.Value
		}
	}
	return resp.StatusCode, out, session
}

func TestInvitedPeopleJoinWithoutAnOrganizationOfTheirOwn(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	alice, mallory := e.signIn("alice@acme.test"), e.signIn("mallory@evil.test")
	id := alice.must(201, "POST", "/v1/members", map[string]any{"email": "bob@acme.test", "role": "developer"}, "")["id"].(string)
	mallory.must(201, "POST", "/v1/members", map[string]any{"email": "bob@acme.test", "role": "admin"}, "")
	orgs := len(e.srv.Governance.ListOrganizations())

	to, cookies := firstSignIn(e, "bob@acme.test")
	token := cookies[joinCookie]
	if to != "/join" || token == "" || cookies[enterprise.SessionCookieName] != "" {
		t.Fatalf("first sign-in went to %q with %v", to, cookies)
	}
	code, out, _ := e.joining("GET", token, nil)
	if code != 200 || out["email"] != "bob@acme.test" || len(out["invitations"].([]any)) != 2 {
		t.Fatalf("invitations: %d %v", code, out)
	}
	if code, _, _ := e.joining("GET", "made-up", nil); code != 404 {
		t.Errorf("another token: %d", code)
	}
	for _, other := range []string{alice.member.ID, "mem_missing"} {
		if code, _, s := e.joining("POST", token, map[string]any{"invitationId": other}); code != 404 || s != "" {
			t.Errorf("joining by %s: %d", other, code)
		}
	}
	if resp, _ := e.do("POST", "/v1/auth/join", "", map[string]any{"invitationId": id}, "Cookie", joinCookie+"="+token, "Origin", "https://evil.test"); resp.StatusCode != http.StatusForbidden {
		t.Errorf("from another site: %d", resp.StatusCode)
	}
	code, out, session := e.joining("POST", token, map[string]any{"invitationId": id})
	if code != 200 || out["returnTo"] != "/agents" || session == "" {
		t.Fatalf("joining: %d %v", code, out)
	}
	bob := person{e: e, cookie: enterprise.SessionCookieName + "=" + session, home: alice.home}
	me := bob.must(200, "GET", "/v1/me", nil, "")
	if me["orgId"] != alice.org() || me["principal"].(map[string]any)["role"] != "developer" || len(me["invitations"].([]any)) != 1 {
		t.Errorf("bob is in %v with %v", me["orgId"], me["invitations"])
	}
	if n := len(e.srv.Governance.ListOrganizations()); n != orgs {
		t.Errorf("%d organizations, want %d", n, orgs)
	}
	if code, _, _ := e.joining("GET", token, nil); code != 404 {
		t.Errorf("the choice can be made again: %d", code)
	}
	// From then on he signs in as usual, and Mallory's invitation still waits.
	if to, cookies := firstSignIn(e, "bob@acme.test"); to != "/agents" || cookies[enterprise.SessionCookieName] == "" {
		t.Errorf("second sign-in went to %q", to)
	}
}

func TestInvitedPeopleCanStartTheirOwn(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	alice := e.signIn("alice@acme.test")
	id := alice.must(201, "POST", "/v1/members", map[string]any{"email": "bob@acme.test", "role": "developer"}, "")["id"].(string)
	_, cookies := firstSignIn(e, "bob@acme.test")
	alice.must(200, "DELETE", "/v1/members/"+id, nil, "")
	if code, _, _ := e.joining("POST", cookies[joinCookie], map[string]any{"invitationId": id}); code != 404 {
		t.Errorf("a withdrawn invitation: %d", code)
	}
	code, _, session := e.joining("POST", cookies[joinCookie], map[string]any{})
	if code != 200 {
		t.Fatal(code)
	}
	bob := person{e: e, cookie: enterprise.SessionCookieName + "=" + session}
	me := bob.must(200, "GET", "/v1/me", nil, "")
	if org := me["organization"].(map[string]any); me["orgId"] == alice.org() || org["namePending"] != true {
		t.Errorf("bob's own: %v", me["orgId"])
	}
	// Nobody else is asked.
	if to, cookies := firstSignIn(e, "carol@acme.test"); to != "/agents" || cookies[enterprise.SessionCookieName] == "" {
		t.Errorf("carol went to %q", to)
	}
}

func TestAChoiceHoldsWhenSignupCloses(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	alice, mallory := e.signIn("alice@acme.test"), e.signIn("mallory@evil.test")
	mallory.must(201, "POST", "/v1/members", map[string]any{"email": "bob@acme.test", "role": "admin"}, "")
	id := alice.must(201, "POST", "/v1/members", map[string]any{"email": "bob@acme.test", "role": "developer"}, "")["id"].(string)
	_, cookies := firstSignIn(e, "bob@acme.test")
	cfg := e.srv.Governance.SSO()
	cfg.OpenSignup = false
	if _, err := e.srv.Governance.UpdateSSO(cfg); err != nil {
		t.Fatal(err)
	}
	if code, _, session := e.joining("POST", cookies[joinCookie], map[string]any{}); code != 409 || session != "" {
		t.Errorf("an organization of his own: %d", code)
	}
	code, _, session := e.joining("POST", cookies[joinCookie], map[string]any{"invitationId": id})
	if code != 200 {
		t.Fatal(code)
	}
	bob := person{e: e, cookie: enterprise.SessionCookieName + "=" + session}
	if me := bob.must(200, "GET", "/v1/me", nil, ""); me["orgId"] != alice.org() {
		t.Errorf("bob is in %v", me["orgId"])
	}
}

func TestJoiningAfterAnAccountWasMadeElsewhere(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	alice := e.signIn("alice@acme.test")
	id := alice.must(201, "POST", "/v1/members", map[string]any{"email": "bob@acme.test", "role": "developer"}, "")["id"].(string)
	_, one := firstSignIn(e, "bob@acme.test")
	_, two := firstSignIn(e, "bob@acme.test")
	if code, _, _ := e.joining("POST", one[joinCookie], map[string]any{}); code != 200 {
		t.Fatal(code)
	}
	if code, _, _ := e.joining("POST", two[joinCookie], map[string]any{"invitationId": id}); code != 200 {
		t.Fatal(code)
	}
	for _, m := range e.srv.Governance.InvitationsFor("bob@acme.test") {
		t.Errorf("still waiting: %v", m)
	}
}

func TestInvitationsAreAnnouncedWithinLimits(t *testing.T) {
	var a announced
	now := time.Now()
	if !a.allow("o", "a@x.test", now) || a.allow("o", "a@x.test", now) || !a.allow("p", "a@x.test", now) {
		t.Error("each person once for each organization")
	}
	n := 1
	for i := range 2 * maxAnnounced {
		if a.allow("o", fmt.Sprintf("%d@x.test", i), now) {
			n++
		}
	}
	if n != maxAnnounced {
		t.Errorf("%d announced", n)
	}
	if !a.allow("o", "a@x.test", now.Add(announceEvery)) {
		t.Error("not announced a day later")
	}
}

func TestInvitationsNeedAnAddress(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	alice := e.signIn("alice@acme.test")
	for _, bad := range []string{"a@x.test, b@y.test", "call me <v@x.test>", "a@x.test\r\nBcc: b@y.test", "a b@x.test", "@x.test"} {
		alice.must(400, "POST", "/v1/members", map[string]any{"email": bad, "role": "viewer"}, "")
	}
}

func TestOperatorHearsOfInvitations(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	got := make(chan map[string]any, 4)
	e.srv.AllowPrivateWebhooks = true
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev map[string]any
		_ = json.NewDecoder(r.Body).Decode(&ev)
		got <- ev
	}))
	defer hook.Close()
	alice := e.signIn("alice@acme.test")
	body := map[string]any{"url": hook.URL, "events": []string{"member.invited"}}
	alice.must(403, "POST", "/v1/webhooks", map[string]any{"url": "https://hooks.acme.test", "events": body["events"]}, "")
	if resp, out := e.do("POST", "/v1/webhooks", "root", body); resp.StatusCode != 201 {
		t.Fatalf("subscribe: %d %v", resp.StatusCode, out)
	}
	alice.must(200, "PATCH", "/v1/organizations/"+alice.org(), map[string]any{"name": "Acme"}, "")
	alice.must(201, "POST", "/v1/members", map[string]any{"email": "bob@acme.test", "role": "viewer"}, "")
	select {
	case ev := <-got:
		d := ev["data"].(map[string]any)
		if ev["type"] != "member.invited" || d["email"] != "bob@acme.test" || d["orgName"] != "Acme" || d["orgId"] != alice.org() || d["invitedBy"] != "alice@acme.test" {
			t.Errorf("event %v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
}
