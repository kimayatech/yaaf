package server

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// orgEnv is signupEnv with a DNS that the test fills in.
func orgEnv(t *testing.T) (*testEnv, map[string][]string) {
	e := signupEnv(t, enterprise.SSOConfig{})
	e.srv.AllowPrivateProbes = true
	e.persistIn(enterprise.NewMemoryPersistence())
	openSignup(t, e, enterprise.SSOConfig{})
	dns := map[string][]string{}
	e.srv.LookupTXT = func(_ context.Context, name string) ([]string, error) { return dns[name], nil }
	return e, dns
}

func (p person) org() string {
	return p.must(200, "GET", "/v1/me", nil, "")["orgId"].(string)
}

func (p person) ssoPath() string { return "/v1/organizations/" + p.org() + "/sso" }

// verify proves that p's organization owns domain.
func (p person) verify(dns map[string][]string, domain string) {
	p.e.t.Helper()
	out := p.must(201, "POST", p.ssoPath()+"/domains", map[string]any{"domain": domain}, "")
	for _, raw := range out["domains"].([]any) {
		d := raw.(map[string]any)
		name := d["recordName"].(string) + "."
		dns[name] = append(dns[name], d["recordValue"].(string))
	}
	p.must(200, "POST", p.ssoPath()+"/domains/"+domain+"/verify", nil, "")
}

func oidcSettings(idp *fakeIdP, extra map[string]any) map[string]any {
	body := map[string]any{"enabled": true, "protocol": "oidc", "issuer": idp.ts.URL, "clientId": idp.clientID, "clientSecret": "shh", "defaultRole": "developer"}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

// orgLogin signs in from path with whatever identity idp has now. It returns the
// person, or where an error sent the browser.
func (e *testEnv) orgLogin(idp *fakeIdP, path string) (person, string) {
	e.t.Helper()
	c := noFollowClient(e.t)
	loc := path
	for range 3 { // start may first go to the organization's own start
		loc = follow(e.t, e, c, loc).Header.Get("Location")
		if !strings.HasPrefix(loc, "/v1/auth/sso/org/") {
			break
		}
	}
	u, _ := url.Parse(loc)
	if !strings.HasPrefix(loc, idp.ts.URL+"/authorize") {
		return person{}, loc
	}
	q := u.Query()
	idp.nonce, idp.chal = q.Get("nonce"), q.Get("code_challenge")
	back, _ := url.Parse(q.Get("redirect_uri"))
	resp := follow(e.t, e, c, back.Path+"?code=c&state="+q.Get("state"))
	return e.personFrom(resp), resp.Header.Get("Location")
}

func (e *testEnv) personFrom(resp *http.Response) person {
	for _, ck := range resp.Cookies() {
		if ck.Name == enterprise.SessionCookieName {
			return person{e: e, cookie: ck.Name + "=" + ck.Value}
		}
	}
	return person{}
}

func TestOrganizationsSetUpTheirOwnSSO(t *testing.T) {
	e, dns := orgEnv(t)
	alice := e.signIn("alice@acme.test")
	org, sso := alice.org(), alice.ssoPath()
	idp := newFakeIdP(t, "acme-client")

	out := alice.must(200, "PUT", sso, oidcSettings(idp, nil), "")
	if s := toJSON(out); strings.Contains(s, "shh") || out["clientSecretSet"] != true || !strings.HasSuffix(out["oidcRedirectUrl"].(string), "/v1/auth/sso/org/"+org+"/callback") {
		t.Fatalf("settings: %v", out)
	}

	// Nobody gets in on a domain the organization hasn't proven to own.
	start := "/v1/auth/sso/org/" + org + "/start?returnTo=/agents"
	idp.email = "bob@acme.test"
	if _, loc := e.orgLogin(idp, start); !strings.HasPrefix(loc, "/signin?error=") {
		t.Fatalf("unverified domain: sent to %s", loc)
	}
	alice.must(201, "POST", sso+"/domains", map[string]any{"domain": "@Acme.test"}, "")
	alice.must(400, "POST", sso+"/domains/acme.test/verify", nil, "") // no record yet
	alice.verify(dns, "acme.test")

	bob, loc := e.orgLogin(idp, start)
	if bob.cookie == "" || loc != "/agents" {
		t.Fatalf("sign-in went to %s", loc)
	}
	me := bob.must(200, "GET", "/v1/me", nil, "")
	if me["orgId"] != org || me["principal"].(map[string]any)["role"] != "developer" || me["isOrgAdmin"] != false {
		t.Fatalf("bob: %v", me)
	}
	bob.must(403, "GET", sso, nil, "")

	// The email address finds the organization too.
	if again, _ := e.orgLogin(idp, "/v1/auth/sso/start?email=bob@acme.test"); again.cookie == "" {
		t.Fatal("sign-in by email address failed")
	}
	if n := len(alice.must(200, "GET", "/v1/members", nil, "")["members"].([]any)); n != 2 {
		t.Fatalf("%d members, want 2", n)
	}

	// Another subject with the same address isn't the same person.
	idp.sub = "someone-else"
	if p, _ := e.orgLogin(idp, start); p.cookie != "" {
		t.Fatal("a reused address got the old member's account")
	}
	idp.sub = ""

	// Turning it off ends the sessions it opened, and only those.
	alice.must(200, "PUT", sso, oidcSettings(idp, map[string]any{"enabled": false}), "")
	bob.must(401, "GET", "/v1/me", nil, "")
	alice.must(200, "GET", "/v1/me", nil, "")
}

func TestOrganizationSSOCannotReachAnyoneElse(t *testing.T) {
	e, dns := orgEnv(t)
	mallory, victim := e.signIn("m@evil.test"), e.signIn("victim@corp.test")
	idp := newFakeIdP(t, "c")
	mallory.must(200, "PUT", mallory.ssoPath(), oidcSettings(idp, nil), "")
	mallory.verify(dns, "evil.test")
	start := "/v1/auth/sso/org/" + mallory.org() + "/start"

	// Mallory's provider can say anything about other people.
	idp.email = "victim@corp.test"
	if p, _ := e.orgLogin(idp, start); p.cookie != "" {
		t.Fatal("signed in as someone on another domain")
	}

	// And about someone on its own domain who also works elsewhere.
	victim.must(201, "POST", "/v1/members", map[string]any{"email": "guest@evil.test", "role": "admin"}, "")
	guest := e.signIn("guest@evil.test")
	guest.accept()
	guest.must(200, "GET", "/v1/agents", nil, victim.home)
	victim.must(201, "POST", "/v1/workspaces", map[string]any{"name": "second"}, "")
	victim.must(201, "POST", "/v1/members", map[string]any{"email": "new@evil.test", "role": "admin"}, "")
	for _, email := range []string{"guest@evil.test", "new@evil.test"} {
		idp.email = email
		p, _ := e.orgLogin(idp, start)
		if p.cookie == "" {
			t.Fatalf("%s can't sign in", email)
		}
		p.must(403, "GET", "/v1/agents", nil, victim.home)
		p.must(403, "GET", "/v1/organizations/"+victim.org()+"/sso", nil, "")
		for _, ws := range p.must(200, "GET", "/v1/workspaces", nil, "")["workspaces"].([]any) {
			if ws.(map[string]any)["orgId"] != mallory.org() {
				t.Errorf("%s sees %v", email, ws)
			}
		}
		if n := len(p.must(200, "GET", "/v1/invitations", nil, "")["invitations"].([]any)); n != 0 {
			t.Errorf("%s sees %d invitations from elsewhere", email, n)
		}
	}

	// Not into the operator's workspace either, whatever role they hold there.
	if _, err := e.srv.Governance.InviteMember("boss@evil.test", "", enterprise.RoleAdmin, "root"); err != nil {
		t.Fatal(err)
	}
	e.signIn("boss@evil.test")
	idp.email = "boss@evil.test"
	boss, _ := e.orgLogin(idp, start)
	if me := boss.must(200, "GET", "/v1/me", nil, ""); me["isOperator"] != false || me["orgId"] != mallory.org() {
		t.Fatalf("boss: %v", me)
	}
	boss.must(403, "GET", "/v1/agents", nil, "default")

	// Only one organization can have a domain, and only with its own DNS record.
	victim.must(201, "POST", victim.ssoPath()+"/domains", map[string]any{"domain": "evil.test"}, "")
	victim.must(400, "POST", victim.ssoPath()+"/domains/evil.test/verify", nil, "")
	out := victim.must(200, "GET", victim.ssoPath(), nil, "")
	d := out["domains"].([]any)[0].(map[string]any)
	dns[d["recordName"].(string)+"."] = []string{d["recordValue"].(string)}
	victim.must(409, "POST", victim.ssoPath()+"/domains/evil.test/verify", nil, "")

	mallory.must(403, "PUT", victim.ssoPath(), oidcSettings(idp, nil), "")
	mallory.must(403, "PUT", "/v1/organizations/"+enterprise.DefaultOrgID+"/sso", oidcSettings(idp, nil), "")
}

// A login started with one organization's provider can't be finished at another's.
func TestOrganizationLoginsDontMix(t *testing.T) {
	e, dns := orgEnv(t)
	a, b := e.signIn("a@a.test"), e.signIn("b@b.test")
	idp := newFakeIdP(t, "c")
	for p, domain := range map[person]string{a: "a.test", b: "b.test"} {
		p.must(200, "PUT", p.ssoPath(), oidcSettings(idp, nil), "")
		p.verify(dns, domain)
	}
	c := noFollowClient(t)
	loc, _ := url.Parse(follow(t, e, c, "/v1/auth/sso/org/"+a.org()+"/start").Header.Get("Location"))
	q := loc.Query()
	idp.email, idp.nonce, idp.chal = "b@b.test", q.Get("nonce"), q.Get("code_challenge")
	resp := follow(t, e, c, "/v1/auth/sso/org/"+b.org()+"/callback?code=c&state="+q.Get("state"))
	if !isSignInError(resp) {
		t.Fatalf("finished elsewhere: %s", resp.Header.Get("Location"))
	}
}

func TestOrganizationsRequireSSO(t *testing.T) {
	e, dns := orgEnv(t)
	alice := e.signIn("alice@acme.test")
	org, sso := alice.org(), alice.ssoPath()
	idp := newFakeIdP(t, "c")
	alice.must(201, "POST", "/v1/members", map[string]any{"email": "guest@other.test", "role": "admin"}, "")
	guest := e.signIn("guest@other.test")
	guest.accept()

	alice.must(400, "PUT", sso, oidcSettings(idp, map[string]any{"enforceSso": true}), "")
	alice.must(200, "PUT", sso, oidcSettings(idp, nil), "")
	alice.verify(dns, "acme.test")
	alice.must(400, "PUT", sso, oidcSettings(idp, map[string]any{"enforceSso": true}), "") // not tried yet

	idp.email = "alice@acme.test"
	viaSSO, _ := e.orgLogin(idp, "/v1/auth/sso/org/"+org+"/start")
	if me := viaSSO.must(200, "GET", "/v1/me", nil, ""); me["isOrgAdmin"] != true {
		t.Fatalf("alice through her own provider: %v", me)
	}
	viaSSO.must(200, "PUT", sso, oidcSettings(idp, map[string]any{"enforceSso": true, "clientSecret": ""}), "")

	// Alice's other session no longer opens the organization; the guest's does.
	alice.must(401, "GET", "/v1/me", nil, "")
	guest.must(200, "GET", "/v1/agents", nil, alice.home)
	viaSSO.must(200, "GET", "/v1/agents", nil, "")

	// Signing in the usual way leads to the organization's provider, for new people too.
	for _, email := range []string{"alice@acme.test", "carol@acme.test"} {
		_, err := e.srv.Governance.SignInSSOIdentity(enterprise.SSOIdentity{Issuer: "https://idp", Subject: "s-" + email, Email: email})
		if own, ok := err.(*enterprise.OrgSSORequiredError); !ok || own.OrgID != org {
			t.Fatalf("%s: %v", email, err)
		}
	}

	// The provider can't be changed from under everyone, but the rule can be lifted.
	viaSSO.must(409, "PUT", sso, oidcSettings(idp, map[string]any{"enforceSso": true, "clientId": "typo"}), "")
	resp, out := e.do("PUT", sso, "root", oidcSettings(idp, nil))
	if resp.StatusCode != 200 {
		t.Fatalf("operator: %d %v", resp.StatusCode, out)
	}
	alice.must(200, "GET", "/v1/me", nil, "")
}

func TestOrganizationSAML(t *testing.T) {
	e, dns := orgEnv(t)
	pat := e.signIn("owner@acme.io")
	base := "/v1/auth/sso/org/" + pat.org()
	idp := newTestSAMLIdP(t, e.ts.URL+base+"/saml/metadata")
	pat.must(200, "PUT", pat.ssoPath(), map[string]any{"enabled": true, "protocol": "saml", "samlMetadataXml": idp.metadataXML(), "defaultRole": "viewer"}, "")
	pat.verify(dns, "acme.io")

	c := noFollowClient(t)
	form := idp.answer(follow(t, e, c, base+"/start?returnTo=/agents").Header.Get("Location"))
	req, _ := http.NewRequest("POST", e.ts.URL+base+"/saml/acs", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://idp.example.test")
	req.Header.Set("Cookie", pat.cookie) // signed in already: the cross-site check must let it through
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if !strings.HasPrefix(loc, base+"/saml/finish?t=") {
		t.Fatalf("acs: %d %s %s", resp.StatusCode, loc, body)
	}
	fin := follow(t, e, c, loc)
	if fin.Header.Get("Location") != "/agents" {
		t.Fatalf("finish: %s", fin.Header.Get("Location"))
	}
	if me := e.personFrom(fin).must(200, "GET", "/v1/me", nil, ""); me["email"] != "pat@acme.io" || me["orgId"] != pat.org() {
		t.Fatalf("me: %v", me)
	}
}

func TestOrganizationSCIM(t *testing.T) {
	e, dns := orgEnv(t)
	alice, other := e.signIn("alice@acme.test"), e.signIn("x@other.test")
	idp := newFakeIdP(t, "c")
	alice.must(200, "PUT", alice.ssoPath(), oidcSettings(idp, nil), "")
	alice.verify(dns, "acme.test")
	tok := alice.must(201, "POST", alice.ssoPath()+"/scim-token", nil, "")["token"].(string)
	scim := func(method, path string, body any) (int, map[string]any) {
		resp, out := e.do(method, "/scim/v2/Users"+path, "", body, "Authorization", "Bearer "+tok)
		return resp.StatusCode, out
	}

	if code, _ := scim("POST", "", map[string]any{"userName": "x@other.test"}); code != 400 {
		t.Fatalf("someone on another domain: %d", code)
	}
	if code, _ := scim("GET", "/"+other.member.ID, nil); code != 404 {
		t.Fatalf("a member of another organization: %d", code)
	}
	code, bob := scim("POST", "", map[string]any{"userName": "bob@acme.test", "displayName": "Bob"})
	if code != 201 {
		t.Fatalf("create: %d %v", code, bob)
	}
	if _, list := scim("GET", "", nil); list["totalResults"] != float64(2) {
		t.Fatalf("list: %v", list)
	}

	second := alice.must(201, "POST", "/v1/workspaces", map[string]any{"name": "second"}, "")["id"].(string)
	alice.must(201, "POST", "/v1/members", map[string]any{"email": "bob@acme.test", "role": "admin"}, second)
	idp.email = "bob@acme.test"
	start := "/v1/auth/sso/org/" + alice.org() + "/start"
	p, _ := e.orgLogin(idp, start)
	p.must(200, "GET", "/v1/agents", nil, second)

	// Deactivating ends access to every workspace of the organization.
	if code, out := scim("PATCH", "/"+bob["id"].(string), map[string]any{"Operations": []any{map[string]any{"op": "replace", "path": "active", "value": false}}}); code != 200 {
		t.Fatalf("deactivate: %d %v", code, out)
	}
	p.must(401, "GET", "/v1/me", nil, "")
	if again, _ := e.orgLogin(idp, start); again.cookie != "" {
		t.Fatal("a deactivated person signed in")
	}
	for _, ws := range []string{alice.home, second} {
		for _, m := range e.srv.Governance.ListMembersForTenant(ws) {
			if m.Email == "bob@acme.test" && m.Status != "suspended" {
				t.Errorf("bob is %s in %s", m.Status, ws)
			}
		}
	}

	alice.must(204, "DELETE", alice.ssoPath()+"/scim-token", nil, "")
	if code, _ := scim("GET", "", nil); code != 401 {
		t.Fatalf("revoked token: %d", code)
	}
}

func TestOrganizationSSOAddressesArePublic(t *testing.T) {
	e, _ := orgEnv(t)
	e.srv.AllowPrivateProbes = false
	p := e.signIn("m@evil.test")
	for _, issuer := range []string{"http://idp.example.com", "https://169.254.169.254", "https://localhost", "https://metadata.google.internal"} {
		p.must(400, "PUT", p.ssoPath(), map[string]any{"enabled": true, "issuer": issuer, "clientId": "c"}, "")
	}
	// A public name that leads inside is refused when it is reached.
	for _, addr := range []string{"http://idp.example.com/x", "https://127.0.0.1:1/x"} {
		if _, err := e.srv.OrgOIDC.HTTP.Get(addr); err == nil || !strings.Contains(err.Error(), "must use https") && !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("%s: %v", addr, err)
		}
	}
}

func TestOrganizationSSOKeepsTheMemberLimit(t *testing.T) {
	e, dns := orgEnv(t)
	alice := e.signIn("alice@acme.test")
	idp := newFakeIdP(t, "c")
	alice.must(200, "PUT", alice.ssoPath(), oidcSettings(idp, nil), "")
	alice.verify(dns, "acme.test")
	tok := alice.must(201, "POST", alice.ssoPath()+"/scim-token", nil, "")["token"].(string)
	provision := func(email string) int {
		resp, _ := e.do("POST", "/scim/v2/Users", "", map[string]any{"userName": email}, "Authorization", "Bearer "+tok)
		return resp.StatusCode
	}
	if resp, out := e.do("PUT", "/v1/organizations/"+alice.org()+"/limits", "root", map[string]any{"maxMembers": 2}); resp.StatusCode != 200 {
		t.Fatalf("set the limit: %d %v", resp.StatusCode, out)
	}

	start := "/v1/auth/sso/org/" + alice.org() + "/start"
	if code := provision("bob@acme.test"); code != 201 {
		t.Fatalf("the second person: %d", code)
	}
	if code := provision("carol@acme.test"); code != 409 {
		t.Errorf("SCIM past the limit: %d", code)
	}
	idp.email = "carol@acme.test"
	if p, loc := e.orgLogin(idp, start); p.cookie != "" || !strings.HasPrefix(loc, "/signin?error=") {
		t.Errorf("signed in past the limit: %q", loc)
	}
	idp.email = "bob@acme.test" // counted already
	if p, loc := e.orgLogin(idp, start); p.cookie == "" {
		t.Errorf("a member couldn't sign in: %q", loc)
	}
}

func TestRequiringSSONeedsTheProviderThatWasTried(t *testing.T) {
	e, dns := orgEnv(t)
	alice := e.signIn("alice@acme.test")
	sso, start := alice.ssoPath(), "/v1/auth/sso/org/"+alice.org()+"/start"
	idp := newFakeIdP(t, "c")
	kept := func(extra map[string]any) map[string]any {
		body := oidcSettings(idp, extra)
		body["clientSecret"] = ""
		return body
	}
	alice.must(200, "PUT", sso, oidcSettings(idp, nil), "")
	alice.verify(dns, "acme.test")
	idp.email = "alice@acme.test"
	viaSSO, _ := e.orgLogin(idp, start)

	// Not together with another provider.
	viaSSO.must(400, "PUT", sso, kept(map[string]any{"enforceSso": true, "clientId": "typo"}), "")
	// Nor after changing it, which ends the sessions it opened.
	viaSSO.must(200, "PUT", sso, oidcSettings(idp, map[string]any{"clientSecret": "another"}), "")
	viaSSO.must(401, "PUT", sso, kept(map[string]any{"enforceSso": true}), "")

	viaSSO, _ = e.orgLogin(idp, start)
	viaSSO.must(200, "PUT", sso, kept(map[string]any{"enforceSso": true, "displayName": "Acme"}), "")
	for _, change := range []map[string]any{{"clientSecret": "wrong"}, {"allowUnverifiedEmail": true}, {"enabled": false}} {
		body := kept(map[string]any{"enforceSso": true})
		for k, v := range change {
			body[k] = v
		}
		viaSSO.must(409, "PUT", sso, body, "")
	}

	// Sessions from before it was turned off don't come back with it.
	alice2 := viaSSO
	alice2.must(200, "PUT", sso, kept(map[string]any{"enabled": false}), "")
	alice2.must(401, "GET", "/v1/me", nil, "")
	alice.must(200, "PUT", sso, kept(nil), "")
	alice2.must(401, "GET", "/v1/me", nil, "")
}

func TestOrganizationSSOSurvivesANewClient(t *testing.T) {
	e, dns := orgEnv(t)
	alice := e.signIn("alice@acme.test")
	start := "/v1/auth/sso/org/" + alice.org() + "/start"
	idp := newFakeIdP(t, "c")
	alice.must(200, "PUT", alice.ssoPath(), oidcSettings(idp, nil), "")
	alice.verify(dns, "acme.test")
	idp.email, idp.sub = "bob@acme.test", "for-c"
	if p, loc := e.orgLogin(idp, start); p.cookie == "" {
		t.Fatal(loc)
	}
	idp.sub = "somebody else"
	if p, _ := e.orgLogin(idp, start); p.cookie != "" {
		t.Fatal("another person got bob's reused address")
	}
	idp.clientID, idp.sub = "c2", "for-c2"
	alice.must(200, "PUT", alice.ssoPath(), oidcSettings(idp, nil), "")
	if p, loc := e.orgLogin(idp, start); p.cookie == "" {
		t.Fatalf("bob after the client changed: %s", loc)
	}
}

func TestOrganizationSSOLinksDontSwapAccounts(t *testing.T) {
	e, dns := orgEnv(t)
	mallory, victim := e.signIn("mallory@evil.test"), e.signIn("victim@acme.test")
	idp := newFakeIdP(t, "c")
	mallory.must(200, "PUT", mallory.ssoPath(), oidcSettings(idp, nil), "")
	mallory.verify(dns, "evil.test")
	start := func(p person) string {
		req, _ := http.NewRequest("GET", e.ts.URL+"/v1/auth/sso/org/"+mallory.org()+"/start", nil)
		req.Header.Set("Cookie", p.cookie)
		resp, err := noFollowClient(t).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.Header.Get("Location")
	}
	if loc := start(victim); !strings.HasPrefix(loc, "/signin?error=") {
		t.Errorf("the victim is sent to %s", loc)
	}
	if loc := start(mallory); !strings.HasPrefix(loc, idp.ts.URL) {
		t.Errorf("mallory is sent to %s", loc)
	}

	// Nor when the victim signs in elsewhere while the link waits.
	c := noFollowClient(t)
	u, _ := url.Parse(follow(t, e, c, "/v1/auth/sso/org/"+mallory.org()+"/start").Header.Get("Location"))
	idp.email, idp.nonce, idp.chal = "mallory@evil.test", u.Query().Get("nonce"), u.Query().Get("code_challenge")
	back, _ := url.Parse(u.Query().Get("redirect_uri"))
	name, value, _ := strings.Cut(victim.cookie, "=")
	here, _ := url.Parse(e.ts.URL)
	c.Jar.SetCookies(here, []*http.Cookie{{Name: name, Value: value, Path: "/"}})
	resp := follow(t, e, c, back.Path+"?code=c&state="+u.Query().Get("state"))
	if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/signin?error=") || e.personFrom(resp).cookie != "" {
		t.Errorf("the waiting link ended at %s", loc)
	}
}

func TestOrganizationSCIMLeavesGuestsAlone(t *testing.T) {
	e, dns := orgEnv(t)
	alice := e.signIn("alice@acme.test")
	alice.verify(dns, "acme.test")
	guest := alice.must(201, "POST", "/v1/members", map[string]any{"email": "guest@other.test", "role": "viewer"}, "")["id"].(string)
	tok := alice.must(201, "POST", alice.ssoPath()+"/scim-token", nil, "")["token"].(string)
	scim := func(method, path string, body any) (int, map[string]any) {
		resp, out := e.do(method, "/scim/v2/Users"+path, "", body, "Authorization", "Bearer "+tok)
		return resp.StatusCode, out
	}
	if _, list := scim("GET", "", nil); list["totalResults"] != float64(1) {
		t.Errorf("list: %v", list)
	}
	for _, m := range []string{"GET", "DELETE", "PUT"} {
		if code, _ := scim(m, "/"+guest, map[string]any{"userName": "guest@acme.test"}); code != 404 {
			t.Errorf("%s a guest: %d", m, code)
		}
	}
}

func TestSCIMReportsWhatItCouldNotSave(t *testing.T) {
	e, dns := orgEnv(t)
	mem := e.srv.Governance.Persistence()
	alice := e.signIn("alice@acme.test")
	alice.verify(dns, "acme.test")
	tok := alice.must(201, "POST", alice.ssoPath()+"/scim-token", nil, "")["token"].(string)
	scim := func(method, path string, body any) (int, map[string]any) {
		resp, out := e.do(method, "/scim/v2/Users"+path, "", body, "Authorization", "Bearer "+tok)
		return resp.StatusCode, out
	}
	_, bob := scim("POST", "", map[string]any{"userName": "bob@acme.test"})
	id := bob["id"].(string)

	e.persistIn(unsavedKind{mem, enterprise.StateMember})
	if code, _ := scim("DELETE", "/"+id, nil); code != 503 {
		t.Errorf("a deactivation that wasn't saved: %d", code)
	}
	e.persistIn(mem)
	if code, _ := scim("DELETE", "/"+id, nil); code != 204 {
		t.Errorf("trying again: %d", code)
	}
	if _, out := scim("GET", "/"+id, nil); out["active"] != false {
		t.Errorf("bob: %v", out)
	}

	// A refused change leaves nothing behind.
	if code, _ := scim("PUT", "/"+alice.member.ID, map[string]any{"userName": "new@acme.test", "active": false}); code != 409 {
		t.Errorf("the last admin: %d", code)
	}
	if me := alice.must(200, "GET", "/v1/me", nil, ""); me["email"] != "alice@acme.test" {
		t.Errorf("alice: %v", me["email"])
	}
}
