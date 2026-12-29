package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/protocol"
)

func TestOrganizationLimitsOverrideTheDefaults(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	none, two := 0, 2
	e.srv.DefaultOrgLimits = enterprise.OrgLimits{MaxClusters: &none, MaxMembers: &two}
	a, b := e.signIn("a@one.test"), e.signIn("b@two.test")
	guided := map[string]any{"name": "c", "target": "docker", "mode": "guided"}
	a.must(409, "POST", "/v1/fleet/clusters", guided, "")

	invite := func(email string) map[string]any { return map[string]any{"email": email, "role": "viewer"} }
	a.must(201, "POST", "/v1/members", invite("x@one.test"), "")
	a.must(409, "POST", "/v1/members", invite("y@one.test"), "")
	a.must(201, "POST", "/v1/members", invite("x@one.test"), "") // already counted

	limits := "/v1/organizations/" + a.org() + "/limits"
	resp, out := e.do("PUT", limits, "root", map[string]any{"maxClusters": 1, "maxMembers": -1})
	if resp.StatusCode != 200 {
		t.Fatalf("set limits: %d %v", resp.StatusCode, out)
	}
	a.must(201, "POST", "/v1/fleet/clusters", guided, "")
	a.must(409, "POST", "/v1/fleet/clusters", guided, "")
	a.must(201, "POST", "/v1/members", invite("y@one.test"), "")
	b.must(409, "POST", "/v1/fleet/clusters", guided, "") // another organization keeps the defaults

	eff := out["effectiveLimits"].(map[string]any)
	if eff["maxClusters"] != 1.0 || eff["maxWorkspaces"] != float64(DefaultMaxWorkspacesPerOrg) {
		t.Errorf("effective limits: %v", eff)
	}
	for _, body := range []map[string]any{{"maxClusters": -2}, {"maxCluster": 1}, {"maxConcurrentTurns": 0}} {
		if resp, _ := e.do("PUT", limits, "root", body); resp.StatusCode != 400 {
			t.Errorf("limits %v: got %d, want 400", body, resp.StatusCode)
		}
	}
	for id, want := range map[string]int{enterprise.DefaultOrgID: 400, "org_missing": 404} {
		if resp, _ := e.do("PUT", "/v1/organizations/"+id+"/limits", "root", map[string]any{}); resp.StatusCode != want {
			t.Errorf("limits of %s: got %d, want %d", id, resp.StatusCode, want)
		}
	}
}

func TestOrganizationAccess(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	a, b := e.signIn("a@one.test"), e.signIn("b@two.test")
	mine, theirs := "/v1/organizations/"+a.org(), "/v1/organizations/"+b.org()
	a.must(200, "GET", mine, nil, "")
	a.must(200, "GET", mine+"/usage", nil, "")
	a.must(403, "PUT", mine+"/limits", map[string]any{"maxClusters": -1}, "")
	a.must(403, "GET", "/v1/organizations", nil, "")
	a.must(403, "GET", theirs, nil, "")
	a.must(403, "GET", theirs+"/usage", nil, "")
	a.must(403, "GET", "/v1/organizations/org_missing", nil, "")

	// Only the operator's workspace has metering keys, and members can't have the role.
	a.must(400, "POST", "/v1/api-keys", map[string]any{"name": "k", "role": "metering"}, "")
	a.must(400, "POST", "/v1/members", map[string]any{"email": "x@one.test", "role": "metering"}, "")
	if resp, _ := e.do("POST", "/v1/api-keys", "root", map[string]any{"name": "k", "role": "metering"}, WorkspaceHeader, a.home); resp.StatusCode != 400 {
		t.Errorf("a metering key in a customer's workspace: %d", resp.StatusCode)
	}
	_, out := e.do("POST", "/v1/api-keys", "root", map[string]any{"name": "k", "role": "metering"})
	key, _ := out["secret"].(string)
	if key == "" {
		t.Fatalf("no metering key: %v", out)
	}
	status := func(method, path string, body any, hdr ...string) int {
		resp, _ := e.do(method, path, key, body, hdr...)
		return resp.StatusCode
	}
	for _, path := range []string{"/v1/organizations", mine, mine + "/usage"} {
		if got := status("GET", path, nil); got != 200 {
			t.Errorf("metering key GET %s: %d", path, got)
		}
	}
	if got := status("PUT", mine+"/limits", map[string]any{"maxClusters": 3}); got != 200 {
		t.Errorf("metering key setting limits: %d", got)
	}
	for _, path := range []string{"/v1/agents", "/v1/threads", "/v1/runs", "/v1/secrets", "/v1/members", "/v1/api-keys", "/v1/workspaces",
		"/v1/workspace", "/v1/audit", "/v1/metering/summary", "/v1/fleet/clusters", "/v1/webhooks"} {
		for _, ws := range []string{"", a.home} {
			if got := status("GET", path, nil, WorkspaceHeader, ws); got != 403 {
				t.Errorf("metering key GET %s in %q: got %d, want 403", path, ws, got)
			}
		}
	}
	if got := status("POST", "/v1/api-keys", map[string]any{"name": "x", "role": "admin"}); got != 403 {
		t.Errorf("metering key creating a key: %d", got)
	}
}

func TestMeteringKeyEndsWithItsCreatorsAdminRole(t *testing.T) {
	g := enterprise.NewGovernance()
	for _, email := range []string{"boss@op.test", "ops@op.test"} {
		if _, err := g.InviteMember(email, "", enterprise.RoleAdmin, ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := g.CreateAPIKey("k", enterprise.RoleMetering, "ops@op.test"); err != nil {
		t.Fatal(err)
	}
	for _, m := range g.ListMembers() {
		if m.Email == "ops@op.test" {
			if _, err := g.UpdateMemberRole(m.ID, enterprise.RoleDeveloper); err != nil {
				t.Fatal(err)
			}
		}
	}
	if keys := g.ListAPIKeys(); len(keys) != 0 {
		t.Errorf("the key outlived its creator's admin role: %+v", keys)
	}
}

func TestMonthlyUsageLimits(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	p := e.signIn("a@one.test")
	sp := e.tenantAgent("agent_limits", p.home)
	set := func(l map[string]any) {
		t.Helper()
		if resp, out := e.do("PUT", "/v1/organizations/"+p.org()+"/limits", "root", l); resp.StatusCode != 200 {
			t.Fatalf("set limits: %d %v", resp.StatusCode, out)
		}
	}
	check := func(cluster, want string) {
		t.Helper()
		err := e.srv.usageLimitError(p.home, cluster)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("run on %q: %v, want %q", cluster, err, want)
		}
	}
	check("", "")
	set(map[string]any{"monthlyBuiltInMinutes": 1, "monthlyClusterRuns": 2})
	record := func(cluster string, dur, idle int64) {
		e.srv.Governance.RecordUsage(enterprise.UsageRecord{RunID: newRandID("run"), TenantID: p.home, ClusterID: cluster, DurationMs: dur, IdleMs: idle})
	}
	record("local", 90_000, 40_000)
	record("cls-1", 90_000, 0)
	check("local", "")
	check("cls-1", "")
	record("local", 10_000, 0)
	record("cls-1", 1, 0)
	check("local", "used its 1 minutes")
	check("cls-1", "used its 2 runs")
	if err := e.srv.usageLimitError(defaultTenant, ""); err != nil {
		t.Errorf("the operator is limited: %v", err)
	}
	th, err := e.srv.Store.CreateThread(sp.Metadata.ID, "u")
	if err != nil {
		t.Fatal(err)
	}
	p.must(402, "POST", "/v1/threads/"+th.ID+"/messages", map[string]any{"content": "hi"}, "")
	set(map[string]any{"monthlyBuiltInMinutes": -1, "monthlyClusterRuns": 0})
	check("local", "")
	check("cls-1", "can't run agents on connected clusters")
	_, usage := e.do("GET", "/v1/organizations/"+p.org()+"/usage", "root", nil)
	if got := usage["usage"].(map[string]any)["builtIn"].(map[string]any)["activeMs"]; got != 60_000.0 {
		t.Errorf("usage: %v", usage)
	}
}

// Schedules and delegated runs start without the HTTP checks.
func TestLaunchedRunHonoursUsageLimit(t *testing.T) {
	e, d := heldEnv(t)
	none := 0
	openSignup(t, e, enterprise.SSOConfig{})
	p := e.signIn("a@one.test")
	e.srv.DefaultOrgLimits.MonthlyBuiltInMinutes = &none
	run := e.launch(e.tenantAgent("agent_over", p.home))
	d.noStart(t, "the organization has no minutes")
	e.waitStatus(run.ID, "failed")
}

// Runs that wait for a turn must not start once the others have used up the month.
func TestQueuedTurnHonoursUsageLimit(t *testing.T) {
	e, d := heldEnv(t)
	openSignup(t, e, enterprise.SSOConfig{})
	p := e.signIn("a@one.test")
	one := 1
	if _, err := e.srv.Governance.SetOrganizationLimits(p.org(), enterprise.OrgLimits{MaxConcurrentTurns: &one, MonthlyBuiltInMinutes: &one}); err != nil {
		t.Fatal(err)
	}
	sp := e.tenantAgent("agent_queue", p.home)
	first := e.launch(sp)
	d.nextStart(t)
	queued := e.launch(sp)
	d.noStart(t, "one turn at a time")
	e.srv.Governance.RecordUsage(enterprise.UsageRecord{RunID: "other", TenantID: p.home, DurationMs: 60_000})
	close(d.finish)
	e.waitStatus(first.ID, "completed")
	if rec := e.waitStatus(queued.ID, "failed"); !strings.Contains(rec.Error, "used its 1 minutes") {
		t.Errorf("queued turn: %s", rec.Error)
	}
}

func TestConnectedClusterRunsUnderWayCount(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	p := e.signIn("a@one.test")
	limit := 3
	if _, err := e.srv.Governance.SetOrganizationLimits(p.org(), enterprise.OrgLimits{MonthlyClusterRuns: &limit}); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	var running []func()
	for range 30 {
		wg.Go(func() {
			if done, err := e.srv.admitRun(context.Background(), p.home, p.org(), "cls-1"); err == nil {
				mu.Lock()
				running = append(running, done)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(running) != limit {
		t.Fatalf("%d runs started at once, want %d", len(running), limit)
	}
	if e.srv.usageLimitError(p.home, "cls-1") == nil {
		t.Error("a new run isn't refused while others use up the month")
	}
	running[0]()
	if _, err := e.srv.admitRun(context.Background(), p.home, p.org(), "cls-1"); err != nil {
		t.Errorf("a run that never counted holds its place: %v", err)
	}
}

// Neither deleting the workspace nor failing without a word on tokens makes a run free.
func TestRunCountsForItsOrganizationWhateverHappens(t *testing.T) {
	e, d := heldEnv(t)
	openSignup(t, e, enterprise.SSOConfig{})
	p := e.signIn("a@one.test")
	unlimited := enterprise.Unlimited
	if _, err := e.srv.Governance.SetOrganizationLimits(p.org(), enterprise.OrgLimits{MaxConcurrentTurns: &unlimited}); err != nil {
		t.Fatal(err)
	}
	ws, err := e.srv.Governance.CreateWorkspace(enterprise.Workspace{ID: "ws_second", OrgID: p.org(), Name: "second"})
	if err != nil {
		t.Fatal(err)
	}
	gone := e.launch(e.tenantAgent("agent_gone", ws.ID))
	d.nextStart(t)
	if err := e.srv.Governance.DeleteWorkspace(ws.ID); err != nil {
		t.Fatal(err)
	}
	d.finish <- struct{}{}
	e.waitStatus(gone.ID, "completed")

	sp := e.tenantAgent("agent_slow", p.home)
	sp.Policies.Budgets.SandboxTimeoutSec = 1
	slow := e.launch(sp)
	d.nextStart(t)
	e.waitStatus(slow.ID, "failed")
	u := e.srv.orgUsage(p.org(), time.Now().Add(-time.Hour), time.Now().Add(time.Hour)).BuiltIn
	if u.Runs != 2 || u.ActiveMs < 900 {
		t.Errorf("usage: %+v", u)
	}
}

func TestOrganizationSharesItsConcurrentTurns(t *testing.T) {
	e, d := heldEnv(t)
	openSignup(t, e, enterprise.SSOConfig{})
	p, other := e.signIn("a@one.test"), e.signIn("b@two.test")
	ws, err := e.srv.Governance.CreateWorkspace(enterprise.Workspace{ID: "ws_second", OrgID: p.org(), Name: "second"})
	if err != nil {
		t.Fatal(err)
	}
	one, two := 1, 2
	if _, err := e.srv.Governance.SetOrganizationLimits(p.org(), enterprise.OrgLimits{MaxConcurrentTurns: &one}); err != nil {
		t.Fatal(err)
	}
	e.launch(e.tenantAgent("first", p.home))
	d.nextStart(t)
	e.launch(e.tenantAgent("second", ws.ID))
	d.noStart(t, "the organization runs one turn at a time")
	e.launch(e.tenantAgent("elsewhere", other.home))
	d.nextStart(t)
	// A higher limit counts from the next turn, without waiting for a quiet moment.
	if _, err := e.srv.Governance.SetOrganizationLimits(p.org(), enterprise.OrgLimits{MaxConcurrentTurns: &two}); err != nil {
		t.Fatal(err)
	}
	e.launch(e.tenantAgent("third", ws.ID))
	if got := d.nextStart(t); got != "third" {
		t.Errorf("started %s, want third", got)
	}
	close(d.finish)
}

func TestApprovalWaitIsNotActiveTime(t *testing.T) {
	e, d := heldEnv(t)
	openSignup(t, e, enterprise.SSOConfig{})
	p := e.signIn("a@one.test")
	const wait = 300 * time.Millisecond
	d.during = func(ctx context.Context, cmd protocol.StartRunCommand) {
		time.AfterFunc(wait, func() { _ = e.srv.Broker.ResolveApproval(cmd.RunID, "call", true, "") })
		_, _, _ = e.srv.Broker.RequestApproval(ctx, cmd.RunID, "call", "Bash", nil)
	}
	run := e.launch(e.tenantAgent("asks", p.home))
	d.nextStart(t)
	close(d.finish)
	e.waitStatus(run.ID, "completed")
	now := time.Now()
	u := e.srv.orgUsage(p.org(), now.Add(-time.Hour), now.Add(time.Hour)).BuiltIn
	rec, _ := e.srv.getRun(run.ID)
	if u.Runs != 1 || rec.DurationMs < wait.Milliseconds() || u.ActiveMs > rec.DurationMs-wait.Milliseconds()+20 {
		t.Errorf("active %d ms of %d with a %s wait", u.ActiveMs, rec.DurationMs, wait)
	}
}

func TestAccountPage(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	a, b := e.signIn("a@one.test"), e.signIn("b@two.test")
	path := "/v1/organizations/" + a.org() + "/account-token"
	a.must(404, "POST", path, nil, "")
	if me := a.must(200, "GET", "/v1/me", nil, ""); me["accountPage"] != "" {
		t.Errorf("an account page nobody set up: %v", me["accountPage"])
	}
	secret := strings.Repeat("s", 32)
	page, err := NewAccountPage("https://account.example.com/open", "", secret)
	if err != nil {
		t.Fatal(err)
	}
	e.srv.AccountPage = page
	if me := a.must(200, "GET", "/v1/me", nil, ""); me["accountPage"] != "Account" {
		t.Errorf("accountPage = %v", me["accountPage"])
	}
	out := a.must(200, "POST", path, nil, "")
	parts := strings.Split(out["token"].(string), ".")
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatal(err)
	}
	if out["url"] != page.URL || out["token"] != signHS256([]byte(secret), claims) || claims["org"] != a.org() ||
		claims["email"] != "a@one.test" || claims["aud"] != "yaaf-account" {
		t.Errorf("url %v, claims %v", out["url"], claims)
	}
	if _, ok := e.srv.VerifyEndUserJWT(out["token"].(string)); ok {
		t.Error("the token also works as an end user's")
	}
	b.must(403, "POST", path, nil, "")
	a.must(201, "POST", "/v1/members", map[string]any{"email": "b@two.test", "role": "developer"}, "")
	b.accept()
	b.must(403, "POST", path, nil, a.home)
	if resp, _ := e.do("POST", path, "root", nil); resp.StatusCode != 403 {
		t.Errorf("an API key opened the account page: %d", resp.StatusCode)
	}
	for _, c := range [][2]string{{"http://account.example.com", secret}, {"account.example.com", secret}, {"https://a.example.com", "short"}} {
		if _, err := NewAccountPage(c[0], "", c[1]); err == nil {
			t.Errorf("accepted %v", c)
		}
	}
}

func TestNamingAnOrganization(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	a, b := e.signIn("a@one.test"), e.signIn("b@two.test")
	path := "/v1/organizations/" + a.org()
	mine := func(p person, ws string) map[string]any {
		t.Helper()
		org, _ := p.must(200, "GET", "/v1/me", nil, ws)["organization"].(map[string]any)
		return org
	}
	if org := mine(a, ""); org["name"] != "a" || org["namePending"] != true {
		t.Errorf("after signup: %v", org)
	}
	for _, name := range []string{"", "  ", "a\nb", "\u200b", "\u202eelgooG", "a\u2028b", "\u200d", strings.Repeat("é", 81)} {
		a.must(400, "PATCH", path, map[string]any{"name": name}, "")
	}
	b.must(403, "PATCH", path, map[string]any{"name": "Mine"}, "")
	a.must(201, "POST", "/v1/members", map[string]any{"email": "b@two.test", "role": "developer"}, "")
	b.accept()
	b.must(403, "PATCH", path, map[string]any{"name": "Mine"}, a.home)
	if out := a.must(200, "PATCH", path, map[string]any{"name": " Acme "}, ""); out["name"] != "Acme" || out["namePending"] != nil {
		t.Errorf("renamed: %v", out)
	}
	for who, org := range map[string]map[string]any{"admin": mine(a, ""), "member": mine(b, a.home)} {
		if org["name"] != "Acme" || org["namePending"] != false {
			t.Errorf("%s sees %v", who, org)
		}
	}
	if resp, _ := e.do("PATCH", path, "root", map[string]any{"name": "Acme Inc"}); resp.StatusCode != 200 {
		t.Errorf("operator renaming: %d", resp.StatusCode)
	}
	if resp, _ := e.do("PATCH", "/v1/organizations/"+enterprise.DefaultOrgID, "root", map[string]any{"name": "X"}); resp.StatusCode != 400 {
		t.Errorf("renaming the operator's own: %d", resp.StatusCode)
	}
	if resp, me := e.do("GET", "/v1/me", "root", nil); resp.StatusCode != 200 || me["organization"] != nil {
		t.Errorf("the operator's own organization: %v", me["organization"])
	}
	// The limits and the name are saved in one record, and keep each other.
	if resp, out := e.do("PUT", path+"/limits", "root", map[string]any{"maxClusters": 9}); resp.StatusCode != 200 || out["name"] != "Acme Inc" {
		t.Errorf("limits: %d %v", resp.StatusCode, out)
	}
}

func TestAccountStatus(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	a, b := e.signIn("a@one.test"), e.signIn("b@two.test")
	path := "/v1/organizations/" + a.org() + "/account"
	a.must(403, "PUT", path, map[string]any{"status": "Active"}, "")
	put := func(want int, body map[string]any) {
		t.Helper()
		if resp, out := e.do("PUT", path, "root", body); resp.StatusCode != want {
			t.Errorf("PUT %v: %d %v", body, resp.StatusCode, out)
		}
	}
	put(200, map[string]any{"status": "Active", "until": "2031-02-03T00:00:00Z"})
	put(400, map[string]any{"status": strings.Repeat("x", 41)})
	account := func(p person, ws string) any {
		t.Helper()
		return p.must(200, "GET", "/v1/me", nil, ws)["organization"].(map[string]any)["account"]
	}
	if got := account(a, ""); got != nil {
		t.Errorf("shown without an account page: %v", got)
	}
	page, err := NewAccountPage("https://account.example.com/open", "", strings.Repeat("s", 32))
	if err != nil {
		t.Fatal(err)
	}
	e.srv.AccountPage = page
	if got, _ := account(a, "").(map[string]any); got["status"] != "Active" || got["until"] != "2031-02-03T00:00:00Z" {
		t.Errorf("admin sees %v", got)
	}
	a.must(201, "POST", "/v1/members", map[string]any{"email": "b@two.test", "role": "developer"}, "")
	b.accept()
	if got := account(b, a.home); got != nil {
		t.Errorf("a developer sees %v", got)
	}
	put(200, map[string]any{"status": ""})
	if got := account(a, ""); got != nil {
		t.Errorf("after removing it: %v", got)
	}
}

func TestLimitErrorsAreMarked(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	a := e.signIn("a@one.test")
	if resp, _ := e.do("PUT", "/v1/organizations/"+a.org()+"/limits", "root", map[string]any{"maxWorkspaces": 1, "maxMembers": 1}); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	if out := a.must(409, "POST", "/v1/workspaces", map[string]any{"name": "Two"}, ""); out["code"] != limitCode {
		t.Errorf("workspace: %v", out)
	}
	if out := a.must(409, "POST", "/v1/members", map[string]any{"email": "c@one.test", "role": "viewer"}, ""); out["code"] != limitCode {
		t.Errorf("member: %v", out)
	}
	if out := a.must(400, "POST", "/v1/members", map[string]any{"email": "no", "role": "viewer"}, ""); out["code"] != nil {
		t.Errorf("another error: %v", out)
	}
}
