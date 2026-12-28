package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// tenantEnv has an operator admin ("root"), and developer and admin keys for two
// customer tenants, with auth enforced.
func tenantEnv(t *testing.T) *testEnv {
	e := newTestEnv(t)
	g := e.srv.Governance
	g.SetEnforceAuth(true)
	g.RegisterAPIKey("root", enterprise.Principal{Subject: "root@op.io", Role: enterprise.RoleAdmin})
	g.RegisterAPIKey("acme-dev", enterprise.Principal{TenantID: "acme", Subject: "dev@acme.io", Role: enterprise.RoleDeveloper})
	g.RegisterAPIKey("acme-admin", enterprise.Principal{TenantID: "acme", Subject: "admin@acme.io", Role: enterprise.RoleAdmin})
	g.RegisterAPIKey("globex-dev", enterprise.Principal{TenantID: "globex", Subject: "dev@globex.io", Role: enterprise.RoleDeveloper})
	g.RegisterAPIKey("globex-admin", enterprise.Principal{TenantID: "globex", Subject: "admin@globex.io", Role: enterprise.RoleAdmin})
	return e
}

func TestUnauthenticatedReadsAre401(t *testing.T) {
	e := tenantEnv(t)
	for _, path := range []string{
		"/v1/agents", "/v1/agents/agt_x", "/v1/agents/agt_x/versions",
		"/v1/threads", "/v1/threads/thr_x", "/v1/threads/thr_x/events", "/v1/threads/thr_x/stream",
		"/v1/runs", "/v1/runs/run_x", "/v1/runs/run_x/events",
		"/v1/audit", "/v1/metering/summary", "/v1/metering/timeseries",
		"/v1/fleet/clusters", "/v1/oauth/providers", "/v1/members", "/v1/api-keys", "/v1/channels",
	} {
		resp, _ := e.do(http.MethodGet, path, "", nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s without credentials: %d, want 401", path, resp.StatusCode)
		}
	}
}

func TestTenantIsolation(t *testing.T) {
	e := tenantEnv(t)
	resp, agent := e.do(http.MethodPost, "/v1/agents", "acme-dev", agentBody("acme-bot"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("acme create: %d %v", resp.StatusCode, agent)
	}
	agentID := agent["id"].(string)
	resp, thread := e.do(http.MethodPost, "/v1/threads", "acme-dev", map[string]any{"agentId": agentID, "endUserId": "u1"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("acme thread: %d %v", resp.StatusCode, thread)
	}
	threadID := thread["id"].(string)
	e.srv.putRun(&RunRecord{ID: "run_acme", ThreadID: threadID, AgentID: agentID, TenantID: "acme", Status: "completed", CreatedAt: time.Now()})
	e.srv.Governance.RecordUsage(enterprise.UsageRecord{RunID: "run_acme", TenantID: "acme", AgentID: agentID, Harness: "h", Model: "m", InputTokens: 5, Timestamp: time.Now()})

	// Another tenant can't see or touch any of it, and gets 404 rather than 403.
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/agents/" + agentID},
		{http.MethodGet, "/v1/agents/" + agentID + "/versions"},
		{http.MethodPut, "/v1/agents/" + agentID},
		{http.MethodDelete, "/v1/agents/" + agentID},
		{http.MethodPost, "/v1/agents/" + agentID + "/promote"},
		{http.MethodPost, "/v1/agents/" + agentID + "/runs"},
		{http.MethodGet, "/v1/threads/" + threadID},
		{http.MethodGet, "/v1/threads/" + threadID + "/events"},
		{http.MethodPost, "/v1/threads/" + threadID + "/messages"},
		{http.MethodGet, "/v1/runs/run_acme"},
	} {
		var body any
		switch {
		case c.method == http.MethodPut:
			body = agentBody("stolen")
		case strings.HasSuffix(c.path, "/promote"):
			body = map[string]any{"environment": "dev", "version": 1}
		case strings.HasSuffix(c.path, "/runs") || strings.HasSuffix(c.path, "/messages"):
			body = map[string]any{"prompt": "hi", "content": "hi", "endUserId": "u1"}
		}
		resp, out := e.do(c.method, c.path, "globex-admin", body)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("globex %s %s: %d %v, want 404", c.method, c.path, resp.StatusCode, out)
		}
	}
	resp, _ = e.do(http.MethodPost, "/v1/threads", "globex-dev", map[string]any{"agentId": agentID, "endUserId": "u2"})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("globex creating a thread on acme's agent: %d, want 404", resp.StatusCode)
	}

	// Lists are filtered.
	_, list := e.do(http.MethodGet, "/v1/agents", "globex-dev", nil)
	if strings.Contains(toJSON(list), agentID) {
		t.Error("globex agent list includes acme's agent")
	}
	_, list = e.do(http.MethodGet, "/v1/threads", "globex-dev", nil)
	if strings.Contains(toJSON(list), threadID) {
		t.Error("globex thread list includes acme's thread")
	}
	_, list = e.do(http.MethodGet, "/v1/runs", "globex-dev", nil)
	if strings.Contains(toJSON(list), "run_acme") {
		t.Error("globex run list includes acme's run")
	}
	_, sum := e.do(http.MethodGet, "/v1/metering/summary", "globex-dev", nil)
	if n, _ := sum["totalRuns"].(float64); n != 0 {
		t.Errorf("globex usage includes acme's runs: %v", sum)
	}
	_, audit := e.do(http.MethodGet, "/v1/audit", "globex-admin", nil)
	if strings.Contains(toJSON(audit), "acme-bot") || strings.Contains(toJSON(audit), agentID) {
		t.Error("globex audit log includes acme's entries")
	}

	// The owning tenant and the operator still see everything.
	for _, key := range []string{"acme-dev", "root"} {
		resp, _ := e.do(http.MethodGet, "/v1/threads/"+threadID, key, nil)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("%s reading acme's thread: %d", key, resp.StatusCode)
		}
		_, list := e.do(http.MethodGet, "/v1/runs", key, nil)
		if !strings.Contains(toJSON(list), "run_acme") {
			t.Errorf("%s run list misses acme's run", key)
		}
	}
}

func TestWorkspaceSettingsAreOperatorOnly(t *testing.T) {
	e := tenantEnv(t)
	if _, err := e.srv.Governance.CreateWorkspace(enterprise.Workspace{ID: "acme", Name: "Acme"}); err != nil {
		t.Fatal(err)
	}
	// Deployment-wide operator settings remain strictly 403 for non-operator tenants.
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, "/v1/auth/sso", map[string]any{"enabled": false}},
		{http.MethodPost, "/v1/auth/sso/scim-token", nil},
		{http.MethodPut, "/v1/workspaces/default", map[string]any{"name": "pwned"}},
		{http.MethodDelete, "/v1/workspaces/default", nil},
		{http.MethodPost, "/v1/vault/rotate", nil},
		{http.MethodPost, "/v1/oauth/providers", map[string]any{"name": "gh", "authUrl": "https://a", "tokenUrl": "https://t"}},
	} {
		resp, _ := e.do(c.method, c.path, "acme-admin", c.body)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("tenant admin %s %s: %d, want 403", c.method, c.path, resp.StatusCode)
		}
	}
	// Tenant admins can manage their own workspace's members, keys, and settings,
	// strictly isolated from the operator ("default") workspace and other tenants.
	if resp, _ := e.do(http.MethodPost, "/v1/members", "acme-admin", map[string]any{"email": "x@acme.io", "role": "admin"}); resp.StatusCode != http.StatusCreated {
		t.Errorf("acme-admin inviting member to acme: %d, want 201", resp.StatusCode)
	}
	if resp, _ := e.do(http.MethodPost, "/v1/api-keys", "acme-admin", map[string]any{"name": "k", "role": "developer"}); resp.StatusCode != http.StatusCreated {
		t.Errorf("acme-admin creating key for acme: %d, want 201", resp.StatusCode)
	}
	if resp, _ := e.do(http.MethodPut, "/v1/workspace", "acme-admin", map[string]any{"name": "Acme Corp"}); resp.StatusCode != http.StatusOK {
		t.Errorf("acme-admin updating own workspace: %d, want 200", resp.StatusCode)
	}
	if e.srv.Governance.Workspace().Name == "Acme Corp" {
		t.Fatal("acme-admin mutated operator default workspace name")
	}
	// Operator listing default members does not see acme's members, and globex sees none.
	resp, defMembers := e.do(http.MethodGet, "/v1/members", "root", nil)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("operator admin listing members: %d", resp.StatusCode)
	}
	if strings.Contains(toJSON(defMembers), "x@acme.io") {
		t.Errorf("default workspace members leaked acme member: %v", defMembers)
	}
	_, globexMembers := e.do(http.MethodGet, "/v1/members", "globex-admin", nil)
	if strings.Contains(toJSON(globexMembers), "x@acme.io") {
		t.Errorf("globex saw acme member: %v", globexMembers)
	}
}

func TestDeployRoles(t *testing.T) {
	e := tenantEnv(t)
	_, agent := e.do(http.MethodPost, "/v1/agents", "acme-dev", agentBody("bot"))
	id := agent["id"].(string)
	resp, _ := e.do(http.MethodPost, "/v1/agents/"+id+"/promote", "acme-dev", map[string]any{"environment": "dev", "version": 1})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("developer promoting to dev: %d", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodPost, "/v1/agents/"+id+"/promote", "acme-dev", map[string]any{"environment": "prod", "version": 1})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("developer promoting to prod: %d, want 403", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodPost, "/v1/agents/"+id+"/promote", "acme-admin", map[string]any{"environment": "prod", "version": 99})
	if resp.StatusCode == http.StatusOK {
		t.Error("promoting a version that doesn't exist should fail")
	}
	resp, _ = e.do(http.MethodPost, "/v1/agents/"+id+"/archive", "acme-dev", map[string]any{"archived": true})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("archive: %d", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodPost, "/v1/agents/"+id+"/runs", "acme-dev", map[string]any{"prompt": "hi", "endUserId": "u"})
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("running an archived agent: %d, want 409", resp.StatusCode)
	}
}

func TestEndUserTokenReachesOnlyOwnThreads(t *testing.T) {
	e := tenantEnv(t)
	_, agent := e.do(http.MethodPost, "/v1/agents", "acme-dev", agentBody("bot"))
	id := agent["id"].(string)
	_, mine := e.do(http.MethodPost, "/v1/threads", "acme-dev", map[string]any{"agentId": id, "endUserId": "alice"})
	_, theirs := e.do(http.MethodPost, "/v1/threads", "acme-dev", map[string]any{"agentId": id, "endUserId": "bob"})
	resp, tok := e.do(http.MethodPost, "/v1/auth/end-user-token", "acme-dev", map[string]any{"endUserId": "alice", "agentIds": []string{id}})
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		t.Fatalf("mint: %d %v", resp.StatusCode, tok)
	}
	jwt, _ := tok["token"].(string)
	if jwt == "" {
		t.Fatalf("no token in %v", tok)
	}
	resp, _ = e.do(http.MethodGet, "/v1/threads/"+mine["id"].(string), "", nil, "Authorization", "Bearer "+jwt)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("alice reading her thread: %d", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodGet, "/v1/threads/"+theirs["id"].(string), "", nil, "Authorization", "Bearer "+jwt)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("alice reading bob's thread: %d, want 404", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodGet, "/v1/agents", "", nil, "Authorization", "Bearer "+jwt)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("an end-user token is not a workspace credential: %d, want 401", resp.StatusCode)
	}
	// A tenant can't mint tokens for agents it can't see.
	resp, _ = e.do(http.MethodPost, "/v1/auth/end-user-token", "globex-dev", map[string]any{"endUserId": "mallory", "agentIds": []string{id}})
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
		t.Error("globex minted a token for acme's agent")
	}
}

func TestRunsListValidatesFilters(t *testing.T) {
	e := newTestEnv(t)
	for _, q := range []string{"status=bogus", "sort=random"} {
		resp, _ := e.do(http.MethodGet, "/v1/runs?"+q, "", nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("/v1/runs?%s: %d, want 400", q, resp.StatusCode)
		}
	}
	now := time.Now()
	e.srv.putRun(&RunRecord{ID: "r1", ClusterID: "c1", Status: "completed", CostUSD: 1, CreatedAt: now.Add(-2 * time.Minute)})
	e.srv.putRun(&RunRecord{ID: "r2", ClusterID: "c2", Status: "completed", CostUSD: 3, CreatedAt: now.Add(-time.Minute)})
	_, out := e.do(http.MethodGet, "/v1/runs?clusterId=c1", "", nil)
	if out["total"].(float64) != 1 {
		t.Errorf("clusterId filter: %v", out)
	}
	_, out = e.do(http.MethodGet, "/v1/runs?sort=oldest", "", nil)
	if runs := out["runs"].([]any); runs[0].(map[string]any)["id"] != "r1" {
		t.Errorf("sort=oldest: %v", out)
	}
}

func TestRunMapIsBounded(t *testing.T) {
	e := newTestEnv(t)
	base := time.Now()
	for i := 0; i < maxRunsInMemory+50; i++ {
		e.srv.putRun(&RunRecord{ID: "r" + itoa(i), Status: "completed", CreatedAt: base.Add(time.Duration(i) * time.Millisecond)})
	}
	e.srv.putRun(&RunRecord{ID: "live", Status: "running", CreatedAt: base.Add(-time.Hour)})
	e.srv.runsMu.RLock()
	n := len(e.srv.runs)
	_, live := e.srv.runs["live"]
	_, oldest := e.srv.runs["r0"]
	e.srv.runsMu.RUnlock()
	if n > maxRunsInMemory || !live || oldest {
		t.Fatalf("len=%d live=%v oldestKept=%v", n, live, oldest)
	}
}

func TestRunsPersistAcrossRestart(t *testing.T) {
	p := enterprise.NewMemoryPersistence()
	e := newTestEnv(t)
	if err := e.srv.Governance.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	e.srv.putRun(&RunRecord{ID: "r-keep", Status: "running", CreatedAt: time.Now()})
	e.srv.finishRunRecord("r-keep", "completed", "done", "", "")

	e2 := newTestEnv(t)
	if err := e2.srv.Governance.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	rec, ok := e2.srv.getRun("r-keep")
	if !ok || rec.Status != "completed" || rec.FinalText != "done" {
		t.Fatalf("run after restart: %+v %v", rec, ok)
	}
	_, out := e2.do(http.MethodGet, "/v1/runs", "", nil)
	if out["total"].(float64) != 1 {
		t.Fatalf("run list after restart: %v", out)
	}
}

func TestWebhookURLValidation(t *testing.T) {
	s := &Server{}
	for _, bad := range []string{
		"ftp://example.com/x", "/relative", "http://", "http://user:pw@example.com/",
		"http://127.0.0.1:9000/x", "http://localhost/x", "http://10.0.0.5/x", "http://169.254.169.254/latest/meta-data",
		"http://[::1]/x", "http://metadata.google.internal/x",
	} {
		if err := s.validateWebhookURL(bad); err == nil {
			t.Errorf("%s should be refused", bad)
		}
	}
	if err := s.validateWebhookURL("https://hooks.example.com/yaaf"); err != nil {
		t.Errorf("public https URL refused: %v", err)
	}
	s.AllowPrivateWebhooks = true
	if err := s.validateWebhookURL("http://127.0.0.1:9000/x"); err != nil {
		t.Errorf("AllowPrivateWebhooks should allow loopback: %v", err)
	}
}

func TestCookieWritesNeedSameOrigin(t *testing.T) {
	e := newTestEnv(t)
	g := e.srv.Governance
	if _, err := g.UpdateSSO(enterprise.SSOConfig{Enabled: true, Protocol: "oidc", Issuer: "https://idp.test", ClientID: "c", Domains: []string{"acme.io"}}); err != nil {
		t.Fatal(err)
	}
	g.SetEnforceAuth(true)
	sess, err := g.SignInSSOIdentity(enterprise.SSOIdentity{Issuer: "https://idp.test", Subject: "1", Email: "pat@acme.io"})
	if err != nil {
		t.Fatal(err)
	}
	cookie := enterprise.SessionCookieName + "=" + sess.ID
	resp, _ := e.do(http.MethodPost, "/v1/agents", "", agentBody("x"), "Cookie", cookie, "Origin", "https://evil.test")
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-origin cookie write: %d, want 403", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodPost, "/v1/agents", "", agentBody("x"), "Cookie", cookie, "Origin", e.ts.URL)
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("same-origin cookie write: %d, want 201", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodPost, "/v1/agents", "", agentBody("x"), "Cookie", cookie, "Content-Type", "application/x-www-form-urlencoded")
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("form-encoded cookie write with no Origin: %d, want 403", resp.StatusCode)
	}
}

func TestProxyHeadersTrustedOnlyWhenEnabled(t *testing.T) {
	s := &Server{}
	r, _ := http.NewRequest(http.MethodGet, "http://cp.internal/v1/auth/sso/start", nil)
	r.Header.Set("X-Forwarded-Host", "evil.test")
	r.Header.Set("X-Forwarded-Proto", "https")
	if got := s.requestOrigin(r); got != "http://cp.internal" {
		t.Errorf("untrusted proxy headers changed the origin: %s", got)
	}
	s.TrustProxyHeaders = true
	if got := s.requestOrigin(r); got != "https://evil.test" {
		t.Errorf("trusted proxy headers ignored: %s", got)
	}
}

func TestOIDCRejectsUnsafeLogins(t *testing.T) {
	e := newTestEnv(t)
	idp := newFakeIdP(t, "studio")
	if _, err := e.srv.Governance.UpdateSSO(enterprise.SSOConfig{
		Enabled: true, Protocol: "oidc", Issuer: idp.ts.URL, ClientID: "studio", ClientSecret: "s",
		Domains: []string{"acme.io"}, DefaultRole: enterprise.RoleViewer,
	}); err != nil {
		t.Fatal(err)
	}
	signedIn := func(resp *http.Response) bool {
		for _, c := range resp.Cookies() {
			if c.Name == enterprise.SessionCookieName && c.Value != "" {
				return true
			}
		}
		return false
	}
	cases := []struct {
		name  string
		setup func()
	}{
		{"login finished in another browser", func() { idp.dropStateCookie = true }},
		{"unverified email", func() { idp.unverified = true }},
		{"token issued to another client", func() { idp.extraAud = "other"; idp.azp = "other" }},
	}
	for _, c := range cases {
		*idp = fakeIdP{t: idp.t, ts: idp.ts, key: idp.key, clientID: idp.clientID, email: "pat@acme.io"}
		c.setup()
		resp := idp.login(e, "/")
		if signedIn(resp) || !strings.HasPrefix(resp.Header.Get("Location"), "/signin?error=") {
			t.Errorf("%s: should be refused, got %s", c.name, resp.Header.Get("Location"))
		}
	}
	// And the happy path still works after those.
	*idp = fakeIdP{t: idp.t, ts: idp.ts, key: idp.key, clientID: idp.clientID, email: "pat@acme.io"}
	if resp := idp.login(e, "/"); !signedIn(resp) {
		loc, _ := url.QueryUnescape(resp.Header.Get("Location"))
		t.Fatalf("valid login refused: %s", loc)
	}
}

func TestSCIMEndpoints(t *testing.T) {
	e := tenantEnv(t)
	resp, _ := e.do(http.MethodGet, "/scim/v2/Users", "", nil, "Authorization", "Bearer yaaf_scim_wrong")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("SCIM without a valid token: %d", resp.StatusCode)
	}
	resp, out := e.do(http.MethodPost, "/v1/auth/sso/scim-token", "root", nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("mint SCIM token: %d %v", resp.StatusCode, out)
	}
	bearer := "Bearer " + out["token"].(string)
	resp, user := e.do(http.MethodPost, "/scim/v2/Users", "", map[string]any{
		"schemas": []string{scimUserSchema}, "userName": "lee@acme.io", "displayName": "Lee", "active": true,
	}, "Authorization", bearer)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("SCIM create: %d %v", resp.StatusCode, user)
	}
	id := user["id"].(string)
	resp, _ = e.do(http.MethodPost, "/scim/v2/Users", "", map[string]any{"userName": "lee@acme.io"}, "Authorization", bearer)
	if resp.StatusCode != http.StatusConflict {
		t.Errorf("SCIM duplicate create: %d, want 409", resp.StatusCode)
	}
	_, list := e.do(http.MethodGet, "/scim/v2/Users?filter="+url.QueryEscape(`userName eq "lee@acme.io"`), "", nil, "Authorization", bearer)
	if list["totalResults"].(float64) != 1 {
		t.Errorf("SCIM filter: %v", list)
	}
	resp, patched := e.do(http.MethodPatch, "/scim/v2/Users/"+id, "", map[string]any{
		"schemas":    []string{scimPatchSchema},
		"Operations": []map[string]any{{"op": "replace", "value": map[string]any{"active": "False"}}},
	}, "Authorization", bearer)
	if resp.StatusCode != http.StatusOK || patched["active"] != false {
		t.Fatalf("SCIM deactivate: %d %v", resp.StatusCode, patched)
	}
	if m, _ := e.srv.Governance.SCIM("").Member(id); m.Status != "suspended" {
		t.Errorf("member status after deactivation: %s", m.Status)
	}
	resp, _ = e.do(http.MethodDelete, "/scim/v2/Users/"+id, "", nil, "Authorization", bearer)
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("SCIM delete: %d", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodDelete, "/v1/auth/sso/scim-token", "root", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke SCIM token: %d", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodGet, "/scim/v2/Users", "", nil, "Authorization", bearer)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("SCIM after revoke: %d", resp.StatusCode)
	}
}

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func itoa(i int) string { return strconv.Itoa(i) }
