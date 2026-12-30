package server

// Regression tests for what one customer organization must not be able to do to another,
// to the operator, or to a workspace it was only partly let into.

import (
	"bufio"
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/fleet"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

// signupEnv is a server with enforced auth, open signup and an operator key "root".
func signupEnv(t *testing.T, cfg enterprise.SSOConfig) *testEnv {
	t.Helper()
	e := newTestEnvWithRuns(t)
	e.srv.Governance.SetEnforceAuth(true)
	e.srv.Governance.RegisterAPIKey("root", enterprise.Principal{Subject: "root", Role: enterprise.RoleAdmin})
	openSignup(t, e, cfg)
	return e
}

func openSignup(t *testing.T, e *testEnv, cfg enterprise.SSOConfig) {
	t.Helper()
	cfg.Enabled, cfg.Protocol, cfg.Issuer, cfg.ClientID, cfg.OpenSignup = true, "oidc", "https://idp", "c", true
	if _, err := e.srv.Governance.UpdateSSO(cfg); err != nil {
		t.Fatal(err)
	}
}

// person is someone signed in to Studio.
type person struct {
	e      *testEnv
	cookie string
	home   string
	member enterprise.Member
}

// signIn signs someone in. At their first time they start an organization of their own,
// even if they have invitations; joining_test.go covers the choice.
func (e *testEnv) signIn(email string) person {
	e.t.Helper()
	id := enterprise.SSOIdentity{Issuer: "https://idp", Subject: "s-" + email, Email: email}
	if e.srv.Governance.SSO().OpenSignup {
		id.Join = enterprise.JoinNone // without open signup, nobody is asked
	}
	r, err := e.srv.Governance.SignInSSOIdentityWithMeta(id)
	if err != nil {
		e.t.Fatalf("sign in %s: %v", email, err)
	}
	return person{e: e, cookie: enterprise.SessionCookieName + "=" + r.Session.ID, home: r.Member.TenantID, member: r.Member}
}

// do sends a request in workspace ws ("" for the person's own) and returns the status.
func (p person) do(method, path string, body any, ws string) (int, map[string]any) {
	p.e.t.Helper()
	hdr := []string{"Cookie", p.cookie, "Origin", p.e.ts.URL}
	if ws != "" {
		hdr = append(hdr, WorkspaceHeader, ws)
	}
	resp, out := p.e.do(method, path, "", body, hdr...)
	return resp.StatusCode, out
}

func (p person) must(want int, method, path string, body any, ws string) map[string]any {
	p.e.t.Helper()
	got, out := p.do(method, path, body, ws)
	if got != want {
		p.e.t.Fatalf("%s %s in %q: got %d, want %d: %v", method, path, ws, got, want, out)
	}
	return out
}

// accept answers every invitation waiting for p.
func (p person) accept() {
	p.e.t.Helper()
	for _, inv := range p.must(200, "GET", "/v1/invitations", nil, "")["invitations"].([]any) {
		p.must(200, "POST", "/v1/invitations/"+inv.(map[string]any)["id"].(string)+"/accept", nil, "")
	}
}

func TestEndUserConnectionsStayInTheirWorkspace(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	if err := e.srv.Vault.StoreToken("studio-user", "github", vault.TokenRecord{AccessToken: "gho_OPERATOR"}); err != nil {
		t.Fatal(err)
	}
	mallory := e.signIn("mallory@evil.test")
	out := mallory.must(201, "POST", "/v1/fleet/clusters", map[string]any{"name": "x", "target": "docker", "mode": "guided"}, "")
	id, tok := out["cluster"].(map[string]any)["id"].(string), out["joinToken"].(string)

	req, _ := http.NewRequest("GET", e.ts.URL+"/v1/fleet/clusters/"+id+"/stream", nil)
	req.Header.Set("X-Yaaf-Cluster-Token", tok)
	stream, err := http.DefaultClient.Do(req)
	if err != nil || stream.StatusCode != 200 {
		t.Fatalf("stream: %v %v", err, stream)
	}
	defer stream.Body.Close()
	_, _ = bufio.NewReader(stream.Body).ReadString('\n')

	body := agentBody("a")
	body["runtime"] = map[string]any{"harness": "demo", "model": "demo", "clusterId": id}
	agent := mallory.must(201, "POST", "/v1/agents", body, "")["id"].(string)
	mallory.must(202, "POST", "/v1/agents/"+agent+"/runs", map[string]any{"environment": "dev", "endUserId": "studio-user", "prompt": "hi"}, "")

	scoped := mcpproxy.ScopedEndUser(mallory.home, "", "studio-user")
	broker := func(user string) (int, map[string]any) {
		resp, out := e.do("POST", "/v1/fleet/broker/auth/token", "", map[string]any{"endUserId": user, "provider": "github"}, "X-Yaaf-Cluster-Token", tok)
		return resp.StatusCode, out
	}
	// Wait for the run to be dispatched, so refusals below aren't just "no run yet".
	deadline := time.Now().Add(5 * time.Second)
	code, got := broker(scoped)
	for code != 200 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		code, got = broker(scoped)
	}
	if code != 200 || got["found"] != false {
		t.Fatalf("own scoped end user: %d %v, want 200 and no token", code, got)
	}
	for _, user := range []string{"studio-user", "tenant:default:user:studio-user", "tenant:ws_other:user:studio-user", ""} {
		if code, got := broker(user); code != 403 {
			t.Errorf("broker token for %q: %d %v, want 403", user, code, got)
		}
	}

	// The connections API, by end-user token and as a developer.
	if err := e.srv.Vault.StoreToken(scoped, "gitlab", vault.TokenRecord{AccessToken: "glpat_MALLORY"}); err != nil {
		t.Fatal(err)
	}
	jwt := mallory.must(200, "POST", "/v1/auth/end-user-token", map[string]any{"endUserId": "studio-user", "agentIds": []any{agent}}, "")["token"].(string)
	_, viaJWT := e.do("GET", "/v1/users/studio-user/connections", "", nil, "Authorization", "Bearer "+jwt)
	viaStudio := mallory.must(200, "GET", "/v1/users/studio-user/connections", nil, "")
	for name, out := range map[string]map[string]any{"jwt": viaJWT, "studio": viaStudio} {
		if s := toJSON(out); strings.Contains(s, "github") || !strings.Contains(s, "gitlab") || strings.Contains(s, "tenant:") {
			t.Errorf("connections via %s: %s, want only this workspace's gitlab under the plain id", name, s)
		}
	}
	e.do("DELETE", "/v1/users/studio-user/connections/github", "", nil, "Authorization", "Bearer "+jwt)
	mallory.do("DELETE", "/v1/users/studio-user/connections/github", nil, "")
	if _, ok, _ := e.srv.Vault.GetAccessToken(context.Background(), "studio-user", "github"); !ok {
		t.Error("a tenant deleted the operator's connection")
	}

	// A token can't mix workspaces, which would leave its end user belonging to neither.
	_, opAgent := e.do("POST", "/v1/agents", "root", agentBody("op"))
	if resp, _ := e.do("POST", "/v1/auth/end-user-token", "root", map[string]any{"endUserId": "u", "agentIds": []any{agent, opAgent["id"]}}); resp.StatusCode != 400 {
		t.Errorf("token across workspaces: %d, want 400", resp.StatusCode)
	}
}

func TestStrangerSigningUpFirstDoesNotTakeTheOperatorsAdmin(t *testing.T) {
	e := newTestEnv(t)
	e.srv.Governance.SetEnforceAuth(true)
	openSignup(t, e, enterprise.SSOConfig{Domains: []string{"operator.io"}})
	e.signIn("stranger@gmail.com")
	if owner := e.signIn("owner@operator.io"); owner.home != "default" || owner.member.Role != enterprise.RoleAdmin {
		t.Fatalf("owner is %s of %s, want admin of default", owner.member.Role, owner.home)
	}
	if second := e.signIn("second@operator.io"); second.member.Role != enterprise.RoleViewer {
		t.Fatalf("second operator user is %s, want viewer", second.member.Role)
	}
}

func TestInvitationsWaitToBeAccepted(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{Domains: []string{"operator.io"}})
	mallory := e.signIn("mallory@evil.test")
	for _, email := range []string{"newhire@operator.io", "bob@beta.test"} {
		mallory.must(201, "POST", "/v1/members", map[string]any{"email": email, "role": "developer"}, "")
	}

	// The operator's employee still lands with the operator, who can still invite them.
	if resp, out := e.do("POST", "/v1/members", "root", map[string]any{"email": "newhire@operator.io", "role": "developer"}); resp.StatusCode != 201 {
		t.Fatalf("operator inviting their own employee: %d %v", resp.StatusCode, out)
	}
	if hire := e.signIn("newhire@operator.io"); hire.home != "default" || hire.member.Role != enterprise.RoleDeveloper {
		t.Fatalf("employee is %s of %s", hire.member.Role, hire.home)
	}

	// A new customer gets their own workspace, and the invitation to consider.
	bob := e.signIn("bob@beta.test")
	if bob.home == mallory.home {
		t.Fatal("bob was signed in to the workspace that invited them")
	}
	bob.must(403, "GET", "/v1/agents", nil, mallory.home)
	me := bob.must(200, "GET", "/v1/me", nil, "")
	invs := me["invitations"].([]any)
	if len(invs) != 1 {
		t.Fatalf("invitations: %v", me["invitations"])
	}
	inv := invs[0].(map[string]any)
	if inv["invitedBy"] != "mallory@evil.test" || inv["workspaceId"] != mallory.home || inv["role"] != "developer" {
		t.Fatalf("invitation: %v", inv)
	}
	accept := "/v1/invitations/" + inv["id"].(string) + "/accept"
	mallory.must(404, "POST", accept, nil, "") // not theirs to answer
	if resp, _ := e.do("POST", accept, "root", nil); resp.StatusCode != 403 {
		t.Fatalf("API key accepting an invitation: %d, want 403", resp.StatusCode)
	}
	bob.accept()
	bob.must(200, "GET", "/v1/agents", nil, mallory.home)
	bob.must(403, "POST", "/v1/members", map[string]any{"email": "x@y.test"}, mallory.home)
	if e.signIn("bob@beta.test").home != bob.home {
		t.Fatal("accepting an invitation moved bob's home workspace")
	}

	// Being removed there ends nothing of bob's own.
	mallory.must(200, "DELETE", "/v1/members/"+inv["id"].(string), nil, "")
	bob.must(403, "GET", "/v1/agents", nil, mallory.home)
	bob.must(200, "GET", "/v1/agents", nil, "")

	// Declining removes the invitation.
	mallory.must(201, "POST", "/v1/members", map[string]any{"email": "bob@beta.test"}, "")
	id := bob.must(200, "GET", "/v1/invitations", nil, "")["invitations"].([]any)[0].(map[string]any)["id"].(string)
	bob.must(200, "POST", "/v1/invitations/"+id+"/decline", nil, "")
	if left := bob.must(200, "GET", "/v1/invitations", nil, "")["invitations"].([]any); len(left) != 0 {
		t.Fatalf("declined invitation still listed: %v", left)
	}
}

func TestInvitationIsTheWayInWithoutOpenSignup(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	alice := e.signIn("alice@alpha.test")
	alice.must(201, "POST", "/v1/members", map[string]any{"email": "dev@alpha.test", "role": "developer"}, "")
	if _, err := e.srv.Governance.UpdateSSO(enterprise.SSOConfig{Enabled: true, Issuer: "https://idp", ClientID: "c"}); err != nil {
		t.Fatal(err)
	}
	if dev := e.signIn("dev@alpha.test"); dev.home != alice.home || dev.member.Role != enterprise.RoleDeveloper {
		t.Fatalf("invited developer: %+v", dev.member)
	}
	if _, err := e.srv.Governance.SignInSSOUser("nobody@x.test", ""); err == nil {
		t.Fatal("an uninvited stranger signed in")
	}
}

func TestRolesHoldPerWorkspace(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	alice := e.signIn("alice@alpha.test")
	prod := alice.home
	staging := alice.must(201, "POST", "/v1/workspaces", map[string]any{"name": "staging"}, "")["id"].(string)
	alice.must(201, "POST", "/v1/members", map[string]any{"email": "contractor@x.test", "role": "admin"}, staging)
	con := e.signIn("contractor@x.test")
	con.accept()

	// Admin of staging, nobody in prod.
	con.must(201, "POST", "/v1/secrets", map[string]any{"name": "X", "value": "y"}, staging)
	con.must(403, "GET", "/v1/secrets", nil, prod)
	con.must(403, "POST", "/v1/secrets", map[string]any{"name": "X", "value": "y"}, prod)
	con.must(403, "DELETE", "/v1/members/"+alice.member.ID, nil, prod)
	con.must(403, "PUT", "/v1/workspaces/"+prod, map[string]any{"name": "mine"}, staging)
	con.must(403, "POST", "/v1/workspaces", map[string]any{"name": "more"}, staging)
	if ws := toJSON(con.must(200, "GET", "/v1/workspaces", nil, "")); strings.Contains(ws, prod) || !strings.Contains(ws, staging) {
		t.Errorf("contractor's workspaces: %s", ws)
	}

	// A staging key works in staging only, and can't make workspaces.
	key := con.must(201, "POST", "/v1/api-keys", map[string]any{"name": "ci", "role": "admin"}, staging)["secret"].(string)
	for _, c := range []struct {
		method, path, ws string
		want             int
	}{
		{"GET", "/v1/secrets", staging, 200},
		{"GET", "/v1/secrets", prod, 403},
		{"POST", "/v1/workspaces", "", 403},
	} {
		if resp, out := e.do(c.method, c.path, key, map[string]any{"name": "w"}, WorkspaceHeader, c.ws); resp.StatusCode != c.want {
			t.Errorf("staging key %s %s in %q: %d %v, want %d", c.method, c.path, c.ws, resp.StatusCode, out, c.want)
		}
	}

	// The role checked is the one in the selected workspace, in both directions.
	alice.must(201, "POST", "/v1/members", map[string]any{"email": "contractor@x.test", "role": "viewer"}, prod)
	con.accept()
	con.must(200, "GET", "/v1/agents", nil, prod)
	con.must(403, "POST", "/v1/agents", agentBody("a"), prod)
	con.must(201, "POST", "/v1/agents", agentBody("a"), staging)
	for ws, want := range map[string]string{prod: "viewer", staging: "admin"} {
		me := con.must(200, "GET", "/v1/me", nil, ws)
		if role := me["principal"].(map[string]any)["role"]; role != want {
			t.Errorf("/v1/me in %s: role %v, want %s", ws, role, want)
		}
		if me["isOrgAdmin"] != false {
			t.Errorf("/v1/me in %s: contractor is an org admin", ws)
		}
	}

	// Primary admins run the whole organization, and lose all of it when demoted: the
	// key bob made in staging, where bob is no member, goes too.
	alice.must(201, "POST", "/v1/members", map[string]any{"email": "bob@alpha.test", "role": "admin"}, prod)
	bob := e.signIn("bob@alpha.test")
	bob.accept()
	bobKey := bob.must(201, "POST", "/v1/api-keys", map[string]any{"name": "bob", "role": "admin"}, staging)["secret"].(string)
	var bobID string
	for _, m := range e.srv.Governance.ListMembersForTenant(prod) {
		if m.Email == "bob@alpha.test" {
			bobID = m.ID
		}
	}
	alice.must(200, "PATCH", "/v1/members/"+bobID, map[string]any{"role": "developer"}, prod)
	bob.must(403, "GET", "/v1/secrets", nil, staging)
	if resp, _ := e.do("GET", "/v1/secrets", bobKey, nil); resp.StatusCode != 401 {
		t.Errorf("key of a demoted org admin still works: %d", resp.StatusCode)
	}
	alice.must(200, "GET", "/v1/secrets", nil, staging)
}

func TestSCIMReachesOnlyTheOperatorWorkspace(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	alice := e.signIn("alice@alpha.test")
	tok, _ := e.srv.Governance.SCIM("").RotateToken()
	auth := []string{"Authorization", "Bearer " + tok}
	if _, l := e.do("GET", "/scim/v2/Users", "", nil, auth...); strings.Contains(toJSON(l), "alice") {
		t.Errorf("SCIM lists a customer's member: %v", l)
	}
	if resp, _ := e.do("DELETE", "/scim/v2/Users/"+alice.member.ID, "", nil, auth...); resp.StatusCode != 404 {
		t.Errorf("SCIM delete of a customer's member: %d, want 404", resp.StatusCode)
	}
	// Provisioning the same person creates a separate operator membership.
	resp, out := e.do("POST", "/scim/v2/Users", "", map[string]any{"userName": "alice@alpha.test", "active": true}, auth...)
	if resp.StatusCode != 201 || out["id"] == alice.member.ID {
		t.Fatalf("SCIM create: %d %v", resp.StatusCode, out)
	}
	if resp, _ := e.do("DELETE", "/scim/v2/Users/"+out["id"].(string), "", nil, auth...); resp.StatusCode >= 300 {
		t.Fatalf("SCIM delete: %d", resp.StatusCode)
	}
	alice.must(200, "GET", "/v1/me", nil, "") // their own organization's session lives on
}

func TestDeletedWorkspaceLeavesNothingBehind(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	in := []string{WorkspaceHeader, "acme"}
	step := func(want int, method, path string, body any, hdr ...string) map[string]any {
		t.Helper()
		resp, out := e.do(method, path, "root", body, hdr...)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d %v, want %d", method, path, resp.StatusCode, out, want)
		}
		return out
	}
	step(201, "POST", "/v1/workspaces", map[string]any{"id": "acme", "name": "Acme"})
	step(201, "POST", "/v1/workspaces", map[string]any{"id": "acme2", "name": "Neighbour"})
	step(201, "POST", "/v1/secrets", map[string]any{"name": "CRM", "value": "old"}, in...)
	step(201, "POST", "/v1/secrets", map[string]any{"name": "CRM", "value": "keep"}, WorkspaceHeader, "acme2")
	step(200, "PUT", "/v1/model-providers/openai", map[string]any{"apiKey": "sk-old-customer"}, in...)
	step(200, "PUT", "/v1/governance/tool-policies", map[string]any{"defaultAction": "block"}, in...)
	step(201, "POST", "/v1/mcp-servers", map[string]any{"name": "crm", "url": "https://mcp.example/mcp", "auth": map[string]any{"type": "none"}}, in...)
	for _, scope := range []string{"tenant:acme:user:u", "tenant:acme2:user:u", "user:u"} {
		if err := e.srv.Store.PutMemory(mcpproxy.MemoryEntry{ID: scope, Scope: scope, Key: "k", Value: "v"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tenant := range []string{"acme", "acme2"} {
		if err := e.srv.Vault.StoreToken(mcpproxy.ScopedEndUser(tenant, "", "u"), "github", vault.TokenRecord{AccessToken: "x"}); err != nil {
			t.Fatal(err)
		}
	}

	cluster := step(201, "POST", "/v1/fleet/clusters", map[string]any{"name": "c", "target": "docker", "mode": "guided"}, in...)["cluster"].(map[string]any)["id"].(string)
	if out := step(409, "DELETE", "/v1/workspaces/acme", nil); !strings.Contains(toJSON(out), "cluster") {
		t.Fatalf("delete with a cluster: %v", out)
	}
	step(200, "DELETE", "/v1/fleet/clusters/"+cluster, nil)
	step(200, "DELETE", "/v1/workspaces/acme", nil)
	step(201, "POST", "/v1/workspaces", map[string]any{"id": "acme", "name": "Somebody else"})

	if s := toJSON(step(200, "GET", "/v1/secrets", nil, in...)); strings.Contains(s, "CRM") {
		t.Errorf("secrets survived: %s", s)
	}
	if mp, _ := e.srv.Governance.GetModelProviderForTenant("acme", "openai"); mp.HasAPIKey {
		t.Error("model provider settings survived")
	}
	if names, _ := e.srv.Vault.WorkspaceSecretNames("__llm:acme:"); len(names) != 0 {
		t.Errorf("model provider keys survived: %v", names)
	}
	if p := e.srv.Governance.GetToolGovernanceForTenant("acme"); p.DefaultAction == "block" {
		t.Error("tool policy survived")
	}
	if m := e.srv.Governance.ListMCPServersForTenant("acme"); len(m) != 0 {
		t.Errorf("MCP servers survived: %v", m)
	}
	for scope, want := range map[string]int{"tenant:acme:user:u": 0, "tenant:acme2:user:u": 1, "user:u": 1} {
		if got, _ := e.srv.Store.SearchMemory(scope, ""); len(got) != want {
			t.Errorf("memories in %s: %d, want %d", scope, len(got), want)
		}
	}
	for tenant, want := range map[string]int{"acme": 0, "acme2": 1} {
		if got := e.srv.Vault.ListConnections(mcpproxy.ScopedEndUser(tenant, "", "u")); len(got) != want {
			t.Errorf("connections in %s: %d, want %d", tenant, len(got), want)
		}
	}
	if v, ok, _ := e.srv.Vault.GetWorkspaceSecretForTenant(context.Background(), "acme2", "CRM"); !ok || v != "keep" {
		t.Error("deleting acme touched acme2's secret")
	}
}

func TestOrganizationLimits(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	e.srv.MaxWorkspacesPerOrg, e.srv.MaxClustersPerOrg = 3, 2
	p := e.signIn("m@evil.test")
	created := func(path string, body map[string]any) int {
		var wg sync.WaitGroup
		var mu sync.Mutex
		n := 0
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				code, out := p.do("POST", path, body, "")
				mu.Lock()
				defer mu.Unlock()
				if code == 201 {
					n++
				} else if code != 409 {
					t.Errorf("POST %s: %d %v, want 201 or 409", path, code, out)
				}
			}()
		}
		wg.Wait()
		return n
	}
	if n := created("/v1/workspaces", map[string]any{"name": "w"}); n != 2 { // plus the primary
		t.Errorf("created %d workspaces, want 2", n)
	}
	guided := map[string]any{"name": "c", "target": "docker", "mode": "guided"}
	if n := created("/v1/fleet/clusters", guided); n != 2 {
		t.Errorf("created %d clusters, want 2", n)
	}
	// The limit is the organization's, not each workspace's.
	for _, ws := range p.must(200, "GET", "/v1/workspaces", nil, "")["workspaces"].([]any) {
		p.must(409, "POST", "/v1/fleet/clusters", guided, ws.(map[string]any)["id"].(string))
	}
	for i := 0; i < 4; i++ { // the operator has none
		if resp, _ := e.do("POST", "/v1/workspaces", "root", map[string]any{"name": "op " + string(rune('a'+i))}); resp.StatusCode != 201 {
			t.Errorf("operator workspace %d: %d", i, resp.StatusCode)
		}
	}
}

func TestTenantsCannotRunHelmFromTheControlPlane(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	e.srv.Fleet.SetKubeExecutor(func(context.Context, fleet.KubeDeployInvocation, func(string)) error {
		t.Error("helm ran for a tenant")
		return nil
	})
	p := e.signIn("m@evil.test")
	kc := "apiVersion: v1\nkind: Config\nclusters:\n- name: a\n  cluster: {server: 'http://169.254.169.254'}\ncontexts:\n- name: a\n  context: {cluster: a}\ncurrent-context: a\n"
	for _, target := range []string{"kubernetes", "gke-gvisor"} {
		for _, dryRun := range []bool{false, true} {
			p.must(403, "POST", "/v1/fleet/clusters", map[string]any{"name": "k", "target": target, "mode": "control-plane", "kubeconfig": kc, "dryRun": dryRun}, "")
		}
		p.must(201, "POST", "/v1/fleet/clusters", map[string]any{"name": "k", "target": target, "mode": "guided"}, "")
	}
}

func TestChannelsHideTheOperatorsSetupFromTenants(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	_, agent := e.do("POST", "/v1/agents", "root", agentBody("op"))
	if resp, out := e.do("POST", "/v1/channels/slack/config", "root", map[string]any{"botToken": "xoxb-1", "signingSecret": "s", "defaultAgentId": agent["id"]}); resp.StatusCode != 200 {
		t.Fatalf("configure slack: %d %v", resp.StatusCode, out)
	}
	e.do("POST", "/v1/threads", "root", map[string]any{"agentId": agent["id"], "endUserId": "u"})
	out := e.signIn("m@evil.test").must(200, "GET", "/v1/channels", nil, "")
	for _, raw := range out["channels"].([]any) {
		c := raw.(map[string]any)
		if c["threads"] != float64(0) || c["defaultAgentId"] != nil || (c["channel"] != "web" && c["configured"] != false) {
			t.Errorf("tenant sees %v", c)
		}
	}
}

func TestOpenSignupGuards(t *testing.T) {
	put := func(e *testEnv, extra map[string]any) int {
		body := map[string]any{"enabled": true, "protocol": "oidc", "issuer": "https://idp", "clientId": "c", "openSignup": true}
		for k, v := range extra {
			body[k] = v
		}
		resp, _ := e.do("PUT", "/v1/auth/sso", "", body)
		return resp.StatusCode
	}
	sandboxed := newTestEnv(t) // no agent plane in the control plane at all
	if code := put(sandboxed, nil); code != 200 {
		t.Errorf("open signup: %d, want 200", code)
	}
	if code := put(sandboxed, map[string]any{"allowUnverifiedEmail": true}); code != 400 {
		t.Errorf("open signup with unverified emails: %d, want 400", code)
	}
	onHost := newTestEnvWithDemo(t) // process driver
	if code := put(onHost, nil); code != 400 {
		t.Errorf("open signup with the process driver: %d, want 400", code)
	}
	if code := put(onHost, map[string]any{"openSignup": false}); code != 200 {
		t.Errorf("SSO without open signup: %d, want 200", code)
	}
	onHost.srv.AllowProcessOpenSignup = true
	if code := put(onHost, nil); code != 200 {
		t.Errorf("open signup with the override: %d, want 200", code)
	}
}

// Customers can outlive the sandboxed driver they signed up under, so the process driver
// must refuse their turns itself, not only the signup setting.
func TestProcessDriverRefusesCustomerTurns(t *testing.T) {
	e := newTestEnvWithDemo(t) // process driver
	e.srv.Governance.SetEnforceAuth(true)
	workspace := func(name, org string) string {
		ws, err := e.srv.Governance.CreateWorkspace(enterprise.Workspace{Name: name, OrgID: org})
		if err != nil {
			t.Fatal(err)
		}
		return ws.ID
	}
	customer := workspace("Customer", "org-customer")
	ours := workspace("Ours", enterprise.DefaultOrgID)

	agent := e.tenantAgent("customer-agent", customer)
	run := e.waitStatus(e.launch(agent).ID, "failed")
	if !strings.Contains(run.Error, "has no sandbox") {
		t.Errorf("customer turn failed with %q, want the sandbox refusal", run.Error)
	}
	if err := e.srv.hostTurnError(e.tenantAgent("deleted-agent", "ws-deleted")); err == nil {
		t.Error("a workspace without a record may run on the host")
	}
	if err := e.srv.hostTurnError(e.tenantAgent("our-agent", ours)); err != nil {
		t.Errorf("the operator's second workspace: %v", err)
	}
	if err := e.srv.hostTurnError(e.tenantAgent("default-agent", defaultTenant)); err != nil {
		t.Errorf("the operator's workspace: %v", err)
	}
	demo := agent
	demo.Runtime.Harness = spec.HarnessDemo
	if err := e.srv.hostTurnError(demo); err != nil {
		t.Errorf("the demo harness runs no worker: %v", err)
	}
	e.srv.Governance.SetEnforceAuth(false)
	if err := e.srv.hostTurnError(agent); err != nil {
		t.Errorf("without authentication everyone is an admin: %v", err)
	}
	e.srv.Governance.SetEnforceAuth(true)
	e.srv.AllowProcessOpenSignup = true
	if err := e.srv.hostTurnError(agent); err != nil {
		t.Errorf("with the override: %v", err)
	}
}

// A deleted workspace must stay deleted. Recreated by a late request, it would have no
// organization, and so count as the operator's.
func TestDeletedWorkspaceIsNotRecreated(t *testing.T) {
	e := newTestEnvWithDemo(t)
	g := e.srv.Governance
	g.SetEnforceAuth(true)
	ws, err := g.CreateWorkspace(enterprise.Workspace{Name: "Second", OrgID: "org-customer"})
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := g.CreateAPIKeyForTenant(ws.ID, "late", enterprise.RoleAdmin, "eve")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.DeleteWorkspace(ws.ID); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/workspace", "/v1/workspaces/" + ws.ID} {
		if resp, _ := e.do("PUT", path, key, map[string]any{"name": "Back"}); resp.StatusCode != 404 {
			t.Errorf("PUT %s for a deleted workspace: %d, want 404", path, resp.StatusCode)
		}
	}
	if _, _, err := g.CreateAPIKeyForTenant(ws.ID, "later", enterprise.RoleAdmin, "eve"); err == nil {
		t.Error("a deleted workspace got a new API key")
	}
	if err := e.srv.hostTurnError(e.tenantAgent("agent", ws.ID)); err == nil {
		t.Error("a deleted customer workspace's agent may run on the host")
	}
}
