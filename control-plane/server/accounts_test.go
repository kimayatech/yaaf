package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/control-plane/work"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

func onBothStores(t *testing.T, test func(*testing.T, storage)) {
	for name, open := range map[string]func(*testing.T) storage{"files": fileStorage, "postgres": postgresStorage} {
		t.Run(name, func(t *testing.T) { test(t, open(t)) })
	}
}

func (e *testEnv) accountToken(t *testing.T, account, user string, agents ...string) string {
	t.Helper()
	resp, out := e.do("POST", "/v1/auth/end-user-token", "", map[string]any{"endUserId": user, "accountId": account, "agentIds": agents, "environment": "dev"})
	if resp.StatusCode != 200 {
		t.Fatalf("mint: %d %v", resp.StatusCode, out)
	}
	return "Bearer " + out["token"].(string)
}

func (e *testEnv) want(t *testing.T, code int, method, path string, body any, hdr ...string) map[string]any {
	t.Helper()
	resp, out := e.do(method, path, "", body, hdr...)
	if resp.StatusCode != code {
		t.Fatalf("%s %s: got %d, want %d: %v", method, path, resp.StatusCode, code, out)
	}
	return out
}

// workerTool calls a built-in tool as the worker of a turn does.
func workerTool(ctx context.Context, cmd protocol.StartRunCommand, name string, args map[string]any) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	req, _ := http.NewRequestWithContext(ctx, "POST", cmd.MCPProxyURL, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cmd.SessionToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "error: " + err.Error()
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return string(out)
}

func TestSameUserIDInTwoAccountsIsTwoPeople(t *testing.T) {
	onBothStores(t, func(t *testing.T, st storage) {
		e := st.env
		seen := make(chan string, 1)
		st.turn.during = func(ctx context.Context, cmd protocol.StartRunCommand) {
			before := workerTool(ctx, cmd, "memory_search", map[string]any{"query": ""})
			workerTool(ctx, cmd, "memory_store", map[string]any{"key": "note", "value": "note of " + cmd.Prompt})
			seen <- before + workerTool(ctx, cmd, "memory_search", map[string]any{"query": ""})
		}
		agent := e.newAgent(t, "support")
		accounts := []string{"globex", "initech", ""}
		auth, thread := map[string]string{}, map[string]string{}
		for _, a := range accounts {
			if a == "" {
				auth[a] = e.endUserToken(t, "ann", agent)
			} else {
				auth[a] = e.accountToken(t, a, "ann", agent)
			}
			thread[a] = e.newThread(t, agent, auth[a])
			if err := e.srv.Vault.StoreToken(mcpproxy.ScopedEndUser(defaultTenant, a, "ann"), "app-"+a+"-end", vault.TokenRecord{AccessToken: "x"}); err != nil {
				t.Fatal(err)
			}
		}
		for _, a := range accounts {
			ths := e.want(t, 200, "GET", "/v1/threads", nil, "Authorization", auth[a])["threads"].([]any)
			if len(ths) != 1 || ths[0].(map[string]any)["id"] != thread[a] {
				t.Errorf("%q lists %v", a, ths)
			}
			for _, b := range accounts {
				if a == b {
					continue
				}
				for path, method := range map[string]string{"": "GET", "/events": "GET", "/messages": "POST"} {
					if resp, _ := e.do(method, "/v1/threads/"+thread[b]+path, "", map[string]any{"prompt": "hi"}, "Authorization", auth[a]); resp.StatusCode != 404 {
						t.Errorf("%q reaches %q's thread%s: %d", a, b, path, resp.StatusCode)
					}
				}
				e.want(t, 404, "POST", "/v1/agents/"+agent+"/runs", map[string]any{"threadId": thread[b], "prompt": "hi"}, "Authorization", auth[a])
			}
			resp, err := http.NewRequest("GET", e.ts.URL+"/v1/users/ann/connections?accountId=initech", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp.Header.Set("Authorization", auth[a])
			got, err := http.DefaultClient.Do(resp)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(got.Body)
			got.Body.Close()
			for _, b := range accounts {
				if strings.Contains(string(raw), "app-"+b+"-end") != (a == b) {
					t.Errorf("%q sees the connections %s", a, raw)
				}
			}

			run := e.want(t, 202, "POST", "/v1/agents/"+agent+"/runs", map[string]any{"threadId": thread[a], "prompt": "(" + a + ")"}, "Authorization", auth[a])["id"].(string)
			st.turn.nextStart(t)
			memories := <-seen
			st.turn.finish <- struct{}{}
			if rec := e.waitStatus(run, "completed"); rec.AccountID != a || rec.EndUserID != "ann" {
				t.Errorf("run of %q: %+v", a, rec.user())
			}
			for _, b := range accounts {
				if strings.Contains(memories, "note of ("+b+")") != (a == b) {
					t.Errorf("%q remembers %s", a, memories)
				}
			}
		}
		// The workspace sees all of them, or one account's.
		if out := e.want(t, 200, "GET", "/v1/threads?endUserId=ann", nil); out["total"] != 3.0 {
			t.Errorf("all: %v", out["total"])
		}
		if out := e.want(t, 200, "GET", "/v1/threads?accountId=globex", nil); out["total"] != 1.0 {
			t.Errorf("globex's threads: %v", out["total"])
		}
		if out := e.want(t, 200, "GET", "/v1/runs?accountId=globex", nil); out["total"] != 1.0 {
			t.Errorf("globex's runs: %v", out["total"])
		}
	})
}

func TestAccountsAreRecordedAndValidated(t *testing.T) {
	onBothStores(t, func(t *testing.T, st storage) {
		e := st.env
		agent := e.newAgent(t, "support")
		for _, bad := range []map[string]any{
			{"endUserId": "ann", "accountId": "a/b"}, {"endUserId": "ann", "accountId": "a:b"},
			{"endUserId": "ann", "accountId": "-a"}, {"endUserId": "ann", "accountId": strings.Repeat("a", 129)},
			{"accountId": "globex"},
		} {
			bad["agentIds"], bad["agentId"] = []string{agent}, agent
			e.want(t, 400, "POST", "/v1/auth/end-user-token", bad)
			e.want(t, 400, "POST", "/v1/threads", bad)
			bad["prompt"] = "hi"
			e.want(t, 400, "POST", "/v1/agents/"+agent+"/runs", bad)
		}
		if out := e.want(t, 200, "GET", "/v1/accounts", nil); out["total"] != 0.0 {
			t.Fatalf("a refused request left %v", out)
		}
		e.accountToken(t, "globex", "ann", agent)
		e.want(t, 201, "POST", "/v1/threads", map[string]any{"agentId": agent, "endUserId": "bob", "accountId": "initech"})
		e.want(t, 200, "PUT", "/v1/accounts/globex", map[string]any{"name": " Globex Corp ", "limits": map[string]any{"runsPerDay": 5}})
		e.accountToken(t, "globex", "ann", agent) // leaves the settings alone
		e.want(t, 200, "PUT", "/v1/workspace", map[string]any{"accountLimits": map[string]any{"runsPerMinute": 2, "runsPerDay": 50}})
		out := e.want(t, 200, "GET", "/v1/accounts?q=corp", nil)
		if out["total"] != 1.0 {
			t.Fatalf("search: %v", out)
		}
		a := out["accounts"].([]any)[0].(map[string]any)
		if a["name"] != "Globex Corp" || fmt.Sprint(a["limits"]) != "map[runsPerDay:5]" || fmt.Sprint(a["effectiveLimits"]) != "map[runsPerDay:5 runsPerMinute:2]" {
			t.Errorf("account: %v", a)
		}
		e.want(t, 200, "PUT", "/v1/accounts/globex", map[string]any{"limits": map[string]any{}})
		if a := e.want(t, 200, "GET", "/v1/accounts/globex", nil); a["name"] != "Globex Corp" || fmt.Sprint(a["effectiveLimits"]) != "map[runsPerDay:50 runsPerMinute:2]" {
			t.Errorf("without limits of its own: %v", a)
		}
		e.want(t, 404, "GET", "/v1/accounts/hooli", nil)
		e.want(t, 400, "PUT", "/v1/accounts/globex", map[string]any{"limits": map[string]any{"runsPerDay": -1}})
		e.want(t, 400, "PUT", "/v1/workspace", map[string]any{"accountLimits": map[string]any{"monthlyBudgetUsd": -1}})
	})
}

func TestAccountsStayInTheirWorkspace(t *testing.T) {
	e := signupEnv(t, enterprise.SSOConfig{})
	one, two := e.signIn("a@one.test"), e.signIn("b@two.test")
	one.must(200, "PUT", "/v1/accounts/globex", map[string]any{"name": "One's client"}, "")
	two.must(404, "GET", "/v1/accounts/globex", nil, "")
	two.must(200, "PUT", "/v1/accounts/globex", map[string]any{"name": "Two's client"}, "")
	if out := two.must(200, "GET", "/v1/accounts", nil, ""); out["total"] != 1.0 {
		t.Errorf("two lists %v", out)
	}
	two.must(200, "DELETE", "/v1/accounts/globex", nil, "")
	if out := one.must(200, "GET", "/v1/accounts/globex", nil, ""); out["name"] != "One's client" {
		t.Errorf("one's account: %v", out)
	}
	if code, _ := two.do("GET", "/v1/accounts", nil, one.home); code != 403 && code != 404 {
		t.Errorf("two reads one's accounts: %d", code)
	}
	if resp, _ := e.do("GET", "/v1/accounts", "", nil); resp.StatusCode != 401 {
		t.Errorf("signed out: %d", resp.StatusCode)
	}

	// Who may do what.
	for role, want := range map[string][4]int{"viewer": {200, 403, 403, 403}, "developer": {200, 200, 403, 200}, "admin": {200, 200, 200, 200}} {
		key := one.must(201, "POST", "/v1/api-keys", map[string]any{"name": role, "role": role}, "")["secret"].(string)
		for i, c := range [][2]string{{"GET", "/v1/accounts/globex"}, {"PUT", "/v1/accounts/globex"}, {"DELETE", "/v1/accounts/hooli"}, {"DELETE", "/v1/users/ann"}} {
			if resp, out := e.do(c[0], c[1], key, map[string]any{}); resp.StatusCode != want[i] {
				t.Errorf("%s: %s %s: %d, want %d: %v", role, c[0], c[1], resp.StatusCode, want[i], out)
			}
		}
	}
}

func TestAccountRunLimits(t *testing.T) {
	e := newTestEnvWithRuns(t)
	agent := e.newAgent(t, "support")
	e.want(t, 200, "PUT", "/v1/workspace", map[string]any{"accountLimits": map[string]any{"runsPerDay": 2}, "endUserLimits": map[string]any{"runsPerDay": 2}})
	var runs []string
	t.Cleanup(func() { waitRuns(e, runs...) })
	run := func(auth string, body map[string]any) (int, map[string]any) {
		body["prompt"] = "hi"
		hdr := []string{}
		if auth != "" {
			hdr = []string{"Authorization", auth}
		}
		resp, out := e.do("POST", "/v1/agents/"+agent+"/runs", "", body, hdr...)
		if id, ok := out["id"].(string); ok {
			runs = append(runs, id)
		}
		return resp.StatusCode, out
	}
	ann, bob := e.accountToken(t, "globex", "ann", agent), e.accountToken(t, "globex", "bob", agent)
	if code, out := run(ann, map[string]any{}); code != 202 {
		t.Fatal(code, out)
	}
	// What the workspace's backend starts for the account counts too.
	if code, out := run("", map[string]any{"endUserId": "carol", "accountId": "globex"}); code != 202 {
		t.Fatal(code, out)
	}
	for _, auth := range []string{bob, bob, bob} {
		if code, out := run(auth, map[string]any{}); code != 429 || out["code"] != codeRunLimit || out["scope"] != scopeAccount {
			t.Fatalf("over the account's limit: %d %v", code, out)
		}
	}
	if code, out := run("", map[string]any{"endUserId": "carol", "accountId": "globex"}); code != 429 || out["scope"] != scopeAccount {
		t.Fatalf("over it with an API key: %d %v", code, out)
	}
	// Refused runs didn't count toward bob's own limit.
	e.want(t, 200, "PUT", "/v1/accounts/globex", map[string]any{"limits": map[string]any{"runsPerDay": 0}})
	for range 2 {
		if code, out := run(bob, map[string]any{}); code != 202 {
			t.Fatal(code, out)
		}
	}
	if code, out := run(bob, map[string]any{}); code != 429 || out["scope"] != scopeUser {
		t.Fatalf("over the user's limit: %d %v", code, out)
	}
	// Others, and users of no account, aren't limited by globex.
	for _, auth := range []string{e.accountToken(t, "initech", "bob", agent), e.endUserToken(t, "bob", agent)} {
		if code, out := run(auth, map[string]any{}); code != 202 {
			t.Fatal(code, out)
		}
	}
}

func TestAccountBudgetAndUsage(t *testing.T) {
	onBothStores(t, func(t *testing.T, st storage) {
		e := st.env
		agent := e.newAgent(t, "support")
		use := func(account string, cost float64, at time.Time) {
			e.srv.Governance.RecordUsage(enterprise.UsageRecord{TenantID: defaultTenant, AccountID: account, AgentID: agent, RunID: fmt.Sprint(account, cost), Model: "m", InputTokens: 10, EstimatedCostUSD: cost, Timestamp: at})
		}
		now := time.Now().UTC()
		use("globex", 3, now)
		use("globex", 100, now.AddDate(0, -2, 0)) // another month
		use("initech", 1, now)
		use("", 50, now)
		e.want(t, 200, "PUT", "/v1/accounts/initech", map[string]any{"limits": map[string]any{"monthlyBudgetUsd": 10}})
		e.want(t, 200, "PUT", "/v1/workspace", map[string]any{"accountLimits": map[string]any{"monthlyBudgetUsd": 4}})
		start := func(account string) (int, map[string]any) {
			resp, out := e.do("POST", "/v1/agents/"+agent+"/runs", "", map[string]any{"prompt": "hi"}, "Authorization", e.accountToken(t, account, "ann", agent))
			if resp.StatusCode == 202 {
				st.turn.nextStart(t)
				st.turn.finish <- struct{}{}
				e.waitStatus(out["id"].(string), "completed")
			}
			return resp.StatusCode, out
		}
		if code, out := start("globex"); code != 202 {
			t.Fatal(code, out)
		}
		use("globex", 1.5, now)
		use("initech", 5, now)
		code, out := start("globex")
		if code != 402 || out["code"] != codeBudgetReached || out["scope"] != scopeAccount || strings.ContainsAny(out["error"].(string), "$0123456789") {
			t.Fatalf("over the budget: %d %v", code, out)
		}
		if code, out := start("initech"); code != 202 {
			t.Fatalf("its own budget is larger: %d %v", code, out)
		}
		// A schedule meets the budget too.
		sp, _ := e.srv.Store.GetAgent(agent)
		tr, err := e.srv.Store.CreateUserThread(agent, store.EndUser{AccountID: "globex", ID: "ann"}, true)
		if err != nil {
			t.Fatal(err)
		}
		if rec := e.waitStatus(e.srv.launchRun(tr.ID, sp.ActiveSpec(), "", "hi", "").ID, "failed"); rec.Error != errAccountBudget.Error() {
			t.Errorf("a run without a request: %q", rec.Error)
		}

		list := e.want(t, 200, "GET", "/v1/accounts", nil)["accounts"].([]any)
		cost := func(v any) float64 { return v.(map[string]any)["usage"].(map[string]any)["estimatedCostUsd"].(float64) }
		if len(list) != 2 || list[0].(map[string]any)["id"] != "initech" || cost(list[0]) != 6 || cost(list[1]) != 4.5 {
			t.Errorf("accounts, those that spent most first: %v", list)
		}
		if a := e.want(t, 200, "GET", "/v1/accounts/globex", nil); cost(a) != 4.5 {
			t.Errorf("globex: %v", a["usage"])
		}
		if out := e.want(t, 200, "GET", "/v1/metering/summary?accountId=globex", nil); out["totalCostUsd"] != 104.5 {
			t.Errorf("summary: %v", out)
		}
		series := e.want(t, 200, "GET", "/v1/metering/timeseries?groupBy=account&bucket=day", nil)
		if b, _ := json.Marshal(series); !strings.Contains(string(b), `"globex"`) || !strings.Contains(string(b), `"initech"`) {
			t.Errorf("series: %s", b)
		}
		// Usage read back from storage still names the account.
		g := enterprise.NewGovernance()
		if err := g.UsePersistence(e.srv.runPersistence()); err != nil {
			t.Fatal(err)
		}
		if u := g.AccountUsage(defaultTenant, "initech", now.AddDate(0, 0, -1)); u["initech"].EstimatedCostUSD != 6 || len(u) != 1 {
			t.Errorf("after a restart: %v", u)
		}
	})
}

// fill stores one of everything for an end user, with ids and texts to look for later.
func (st storage) fill(t *testing.T, agent string, u store.EndUser, name string) (marks []string) {
	t.Helper()
	e, s := st.env, st.env.srv
	tr, err := s.Store.CreateUserThread(agent, u, false)
	if err != nil {
		t.Fatal(err)
	}
	dir := s.DataPlane.WorkspaceDir(tr.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("file of "+name), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.DataPlane.SaveFiles(tr.ID); err != nil {
		t.Fatal(err)
	}
	rec, _ := s.Store.GetAgent(agent)
	run := s.launchRun(tr.ID, rec.ActiveSpec(), "", "question of "+name, "")
	st.turn.nextStart(t)
	st.turn.finish <- struct{}{}
	e.waitStatus(run.ID, "completed")
	if err := s.Store.PutMemory(mcpproxy.MemoryEntry{ID: "mem_" + name, Scope: mcpproxy.MemoryScope(defaultTenant, u.AccountID, u.ID), Key: "k", Value: "memory of " + name, UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := s.Vault.StoreToken(mcpproxy.ScopedEndUser(defaultTenant, u.AccountID, u.ID), "github", vault.TokenRecord{AccessToken: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Scheduler.Create(jobs.Schedule{TenantID: defaultTenant, AgentID: agent, AccountID: u.AccountID, EndUserID: u.ID, Prompt: "schedule of " + name, CronExpr: "0 9 * * *", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	s.newTestTrigger(t, enterprise.Trigger{TenantID: defaultTenant, AgentID: agent, AccountID: u.AccountID, EndUserID: u.ID, Prompt: "event for " + name})
	if err := s.Governance.NewWork(&work.Record{TenantID: defaultTenant, AgentID: agent, AccountID: u.AccountID, EndUserID: u.ID, Title: "work for " + name, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	s.Jobs.Enqueue(jobs.Job{TenantID: defaultTenant, AgentID: "agt_missing", AccountID: u.AccountID, EndUserID: u.ID, ThreadID: "none", Prompt: "job of " + name, MaxAttempts: 1})
	return []string{tr.ID, "question of " + name, "memory of " + name, "schedule of " + name, "event for " + name, "work for " + name, "job of " + name}
}

func TestDeleteUserAndAccount(t *testing.T) {
	onBothStores(t, func(t *testing.T, st storage) {
		e := st.env
		agent := e.newAgent(t, "support")
		people := []store.EndUser{{AccountID: "globex", ID: "ann"}, {AccountID: "globex", ID: "bob"}, {AccountID: "globex-eu", ID: "ann"}, {ID: "ann"}, {ID: "annabel"}}
		names := []string{"G-ANN", "G-BOB", "EU-ANN", "PLAIN-ANN", "PLAIN-BEL"}
		marks := map[string][]string{}
		for i, u := range people {
			marks[names[i]] = st.fill(t, agent, u, names[i])
		}
		connections := func(u store.EndUser) int {
			return len(e.srv.Vault.ListConnections(mcpproxy.ScopedEndUser(defaultTenant, u.AccountID, u.ID)))
		}
		check := func(when string, gone ...string) {
			t.Helper()
			for i, name := range names {
				left := !strings.Contains(strings.Join(gone, " "), name)
				for _, m := range marks[name] {
					where := st.find(m)
					if left && len(where) == 0 {
						t.Errorf("%s: %q of %s is gone too", when, m, name)
					} else if !left && !onlyLedger(where) && !onlyLedgerTables(where) {
						t.Errorf("%s: %q of %s is still in %v", when, m, name, where)
					}
				}
				if n := connections(people[i]); (n == 1) != left {
					t.Errorf("%s: %s has %d connections", when, name, n)
				}
			}
			for _, r := range e.srv.listRuns() {
				for i, name := range names {
					if strings.Contains(strings.Join(gone, " "), name) && r.user() == people[i] {
						t.Errorf("%s: run of %s is still listed", when, name)
					}
				}
			}
		}
		check("before")

		old := e.accountToken(t, "globex", "ann", agent)
		bob := e.accountToken(t, "globex", "bob", agent)
		plain := e.endUserToken(t, "ann", agent)
		if out := e.want(t, 200, "DELETE", "/v1/users/ann?accountId=globex", nil); out["threads"] != 1.0 {
			t.Errorf("deleted: %v", out)
		}
		check("ann of globex", "G-ANN")
		// Tokens from before are no good any more. A new one starts afresh.
		if out := e.want(t, 401, "GET", "/v1/threads", nil, "Authorization", old); out["code"] != codeTokenInvalid {
			t.Errorf("old token: %v", out)
		}
		e.want(t, 401, "POST", "/v1/threads", map[string]any{"agentId": agent}, "Authorization", old)
		e.want(t, 401, "POST", "/v1/agents/"+agent+"/runs", map[string]any{"prompt": "x"}, "Authorization", old)
		e.want(t, 401, "GET", "/v1/users/ann/connections", nil, "Authorization", old)
		for _, tok := range []string{bob, plain} {
			e.want(t, 200, "GET", "/v1/threads", nil, "Authorization", tok)
		}
		again := e.accountToken(t, "globex", "ann", agent)
		if ths := e.want(t, 200, "GET", "/v1/threads", nil, "Authorization", again)["threads"].([]any); len(ths) != 0 {
			t.Errorf("ann finds %v", ths)
		}
		fresh := e.newThread(t, agent, again)

		// A turn that is under way stops.
		tr, err := e.srv.Store.CreateUserThread(agent, people[1], false)
		if err != nil {
			t.Fatal(err)
		}
		rec, _ := e.srv.Store.GetAgent(agent)
		run := e.srv.launchRun(tr.ID, rec.ActiveSpec(), "", "still working", "")
		st.turn.nextStart(t)
		e.want(t, 200, "DELETE", "/v1/accounts/globex", nil)
		check("globex", "G-ANN", "G-BOB")
		for _, id := range []string{fresh, tr.ID, run.ID} {
			if where := st.find(id); !onlyLedger(where) && !onlyLedgerTables(where) {
				t.Errorf("%s is still in %v", id, where)
			}
		}
		e.want(t, 404, "GET", "/v1/accounts/globex", nil)
		e.want(t, 401, "GET", "/v1/threads", nil, "Authorization", bob)
		e.want(t, 401, "GET", "/v1/threads", nil, "Authorization", again)

		e.want(t, 200, "DELETE", "/v1/users/ann", nil)
		check("ann of no account", "G-ANN", "G-BOB", "PLAIN-ANN")
		e.want(t, 400, "DELETE", "/v1/users/ann?accountId=a:b", nil)
		e.want(t, 400, "DELETE", "/v1/users/annabel?accountId=", nil)

		// The audit log says who was deleted, and usage is still counted.
		audit, _ := e.srv.Governance.QueryAudit(enterprise.AuditQuery{})
		told := map[string]int{}
		for _, a := range audit {
			told[a.Action]++
		}
		if told["end_user.deleted"] != 2 || told["account.deleted"] != 1 {
			t.Errorf("audit: %v", told)
		}

		// What a request that was past its checks stored a moment too late is swept away.
		d, _, _ := e.srv.userDeletion(userKey(defaultTenant, people[0]))
		if d.DoneAt == nil {
			t.Fatal("ann's deletion isn't marked done")
		}
		late, err := e.srv.Store.CreateUserThread(agent, people[3], false)
		if err != nil {
			t.Fatal(err)
		}
		past := time.Now().UTC().Add(time.Second)
		mark := userDeletion{TenantID: defaultTenant, UserID: "ann", DoneAt: &past}
		if err := e.srv.sweepUserAt(t.Context(), mark); err != nil {
			t.Fatal(err)
		}
		if where := st.find(late.ID); len(where) > 0 {
			t.Errorf("came in late and is still in %v", where)
		}
		// The mark goes once no old token can be valid.
		longAgo := time.Now().Add(-endUserTokenLife - 2*deletionRetry).UTC()
		mark.DoneAt, mark.Swept = &longAgo, true
		if err := e.srv.saveUserDeletion(mark); err != nil {
			t.Fatal(err)
		}
		e.srv.finishUserDeletions(t.Context())
		if _, found, _ := e.srv.userDeletion(userKey(defaultTenant, people[3])); found {
			t.Error("the mark stays for good")
		}
	})
}

// sweepUserAt saves the mark and sweeps what is older.
func (s *Server) sweepUserAt(ctx context.Context, d userDeletion) error {
	if err := s.saveUserDeletion(d); err != nil {
		return err
	}
	return s.sweepUser(ctx, d)
}

// onlyLedgerTables is onlyLedger for Postgres.
func onlyLedgerTables(where []string) bool {
	for _, w := range where {
		if !strings.HasSuffix(w, "usage_metering") && !strings.HasSuffix(w, "audit_log") {
			return false
		}
	}
	return true
}

func TestInterruptedUserDeletionGoesOn(t *testing.T) {
	st := fileStorage(t)
	e := st.env
	agent := e.newAgent(t, "support")
	u := store.EndUser{AccountID: "globex", ID: "ann"}
	st.fill(t, agent, u, "ANN")
	e.accountToken(t, "globex", "ann", agent)
	// As if the instance died right after it began.
	if err := e.srv.saveUserDeletion(userDeletion{TenantID: defaultTenant, AccountID: "globex"}); err != nil {
		t.Fatal(err)
	}
	e.want(t, 409, "POST", "/v1/auth/end-user-token", map[string]any{"endUserId": "ann", "accountId": "globex", "agentIds": []string{agent}})
	e.want(t, 409, "POST", "/v1/agents/"+agent+"/runs", map[string]any{"endUserId": "ann", "accountId": "globex", "prompt": "hi"})
	e.want(t, 409, "PUT", "/v1/accounts/globex", map[string]any{"name": "x"})
	e.srv.finishUserDeletions(t.Context())
	if where := st.find("question of ANN"); len(where) > 0 {
		t.Errorf("still in %v", where)
	}
	e.want(t, 404, "GET", "/v1/accounts/globex", nil)
	e.accountToken(t, "globex", "ann", agent)
}

// An instance that picks up a deletion may find that another one has just finished it.
func TestResumedDeletionLeavesNewDataAlone(t *testing.T) {
	onBothStores(t, func(t *testing.T, st storage) {
		e := st.env
		agent := e.newAgent(t, "support")
		u := store.EndUser{AccountID: "globex", ID: "ann"}
		key := userKey(defaultTenant, u)
		pending := userDeletion{TenantID: defaultTenant, AccountID: u.AccountID, UserID: u.ID}
		// meanwhile resumes from the mark before, while change happens under the lock.
		meanwhile := func(before userDeletion, change func()) {
			t.Helper()
			if err := e.srv.saveUserDeletion(before); err != nil {
				t.Fatal(err)
			}
			unlock, err := e.srv.lockDeletion(t.Context(), "user:"+key)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				e.srv.finishUserDeletions(t.Context())
			}()
			select {
			case <-done:
				t.Error("it didn't wait for the lock")
			case <-time.After(300 * time.Millisecond):
			}
			change()
			unlock()
			<-done
		}

		var auth, thread string
		meanwhile(pending, func() {
			now := time.Now().UTC()
			finished := pending
			finished.DoneAt = &now
			if err := e.srv.saveUserDeletion(finished); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Millisecond)
			auth = e.accountToken(t, "globex", "ann", agent)
			thread = e.newThread(t, agent, auth)
		})
		if ths := e.want(t, 200, "GET", "/v1/threads", nil, "Authorization", auth)["threads"].([]any); len(ths) != 1 || ths[0].(map[string]any)["id"] != thread {
			t.Errorf("the new conversation is gone: %v", ths)
		}

		// Nor does it drop the mark of a deletion that has begun since.
		longAgo := time.Now().Add(-endUserTokenLife - 2*deletionRetry).UTC()
		old := pending
		old.DoneAt, old.Swept = &longAgo, true
		meanwhile(old, func() {
			if err := e.srv.saveUserDeletion(pending); err != nil {
				t.Fatal(err)
			}
		})
		if d, found, err := e.srv.userDeletion(key); err != nil || !found || d.DoneAt != nil {
			t.Errorf("the newer mark: %+v %v %v", d, found, err)
		}
	})
}

func TestLateDataOfADeletedUserIsSwept(t *testing.T) {
	onBothStores(t, func(t *testing.T, st storage) {
		e := st.env
		agent := e.newAgent(t, "support")
		for _, u := range []store.EndUser{{ID: "ann"}, {AccountID: "globex", ID: "bob"}} {
			d := userDeletion{TenantID: defaultTenant, UserID: u.ID}
			if u.AccountID != "" {
				d = userDeletion{TenantID: defaultTenant, AccountID: u.AccountID} // all of it
			}
			marks := st.fill(t, agent, u, u.ID)
			connections := func() int {
				return len(e.srv.Vault.ListConnections(mcpproxy.ScopedEndUser(defaultTenant, u.AccountID, u.ID)))
			}
			before := time.Now().Add(-time.Hour).UTC()
			d.DoneAt = &before
			if err := e.srv.sweepUserAt(t.Context(), d); err != nil {
				t.Fatal(err)
			}
			for _, m := range marks {
				if len(st.find(m)) == 0 {
					t.Errorf("%q is newer than the deletion and gone", m)
				}
			}
			if connections() != 1 {
				t.Error("the newer connection is gone")
			}

			after := time.Now().Add(time.Second).UTC()
			d.DoneAt, d.Swept = &after, false
			if err := e.srv.saveUserDeletion(d); err != nil {
				t.Fatal(err)
			}
			// Until it is swept away, a late schedule starts nothing.
			for _, sc := range e.srv.Scheduler.List(defaultTenant, agent) {
				if fired := e.srv.Scheduler.Tick(sc.NextRunAt); fired != 0 {
					t.Errorf("a schedule of %s fired", u.ID)
				}
			}
			if err := e.srv.sweepUser(t.Context(), d); err != nil {
				t.Fatal(err)
			}
			for _, m := range marks {
				if where := st.find(m); !onlyLedger(where) && !onlyLedgerTables(where) {
					t.Errorf("%q came in late and is still in %v", m, where)
				}
			}
			if connections() != 0 {
				t.Error("the late connection stays")
			}
			if left := e.srv.Scheduler.List(defaultTenant, agent); len(left) != 0 {
				t.Errorf("the late schedule stays: %+v", left)
			}
		}
	})
}

func TestAccountMustMatchTheThread(t *testing.T) {
	st := fileStorage(t)
	e := st.env
	agent := e.newAgent(t, "support")
	tr, err := e.srv.Store.CreateUserThread(agent, store.EndUser{AccountID: "globex", ID: "ann"}, false)
	if err != nil {
		t.Fatal(err)
	}
	run := func(want int, who map[string]any) {
		t.Helper()
		who["threadId"], who["prompt"] = tr.ID, "hi"
		out := e.want(t, want, "POST", "/v1/agents/"+agent+"/runs", who)
		if want == 202 {
			st.turn.nextStart(t)
			st.turn.finish <- struct{}{}
			e.waitStatus(out["id"].(string), "completed")
		}
	}
	run(404, map[string]any{"endUserId": "ann"})
	run(404, map[string]any{"endUserId": "ann", "accountId": "initech"})
	run(404, map[string]any{"accountId": "initech"})
	run(202, map[string]any{"endUserId": "ann", "accountId": "globex"})
	run(202, map[string]any{"accountId": "globex"})
	run(202, map[string]any{}) // the thread says who it is
}

// Runs that wait for a turn must not start once the others have spent the account's budget.
func TestQueuedTurnHonoursAccountBudget(t *testing.T) {
	e, d := heldEnv(t)
	openSignup(t, e, enterprise.SSOConfig{})
	p := e.signIn("a@one.test")
	one := 1
	if _, err := e.srv.Governance.SetOrganizationLimits(p.org(), enterprise.OrgLimits{MaxConcurrentTurns: &one}); err != nil {
		t.Fatal(err)
	}
	budget := 5.0
	if _, err := e.srv.Governance.UpdateAccount(p.home, "globex", nil, &enterprise.AccountLimits{MonthlyBudgetUSD: &budget}); err != nil {
		t.Fatal(err)
	}
	sp := e.tenantAgent("agent_queue", p.home)
	launch := func() *RunRecord {
		tr, err := e.srv.Store.CreateUserThread(sp.Metadata.ID, store.EndUser{AccountID: "globex", ID: "ann"}, false)
		if err != nil {
			t.Fatal(err)
		}
		return e.srv.launchRun(tr.ID, sp, "", "hi", "")
	}
	first := launch()
	d.nextStart(t)
	queued := launch()
	d.noStart(t, "one turn at a time")
	e.srv.Governance.RecordUsage(enterprise.UsageRecord{RunID: "other", TenantID: p.home, AccountID: "globex", EstimatedCostUSD: 6})
	close(d.finish)
	e.waitStatus(first.ID, "completed")
	if rec := e.waitStatus(queued.ID, "failed"); rec.Error != errAccountBudget.Error() {
		t.Errorf("queued turn: %s", rec.Error)
	}
}

// While a sign-in or a token refresh waits for the provider, the user may be deleted.
func TestConnectionOfADeletedUserIsNotStored(t *testing.T) {
	onBothStores(t, func(t *testing.T, st storage) {
		e := st.env
		asked, answer := make(chan struct{}), make(chan struct{})
		provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			asked <- struct{}{}
			<-answer
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"new","refresh_token":"r","expires_in":1}`)
		}))
		defer provider.Close()
		e.srv.Vault.RegisterProvider(vault.ProviderConfig{Name: "crm", ClientID: "c", ClientSecret: "s", AuthURL: provider.URL, TokenURL: provider.URL})
		scoped := mcpproxy.ScopedEndUser(defaultTenant, "globex", "ann")
		signIn := func() (finish func() error) {
			link, _, err := e.srv.Vault.BeginConnectAuth(t.Context(), "run", scoped, "crm", nil)
			if err != nil {
				t.Fatal(err)
			}
			state := link[strings.LastIndex(link, "=")+1:]
			if _, err := e.srv.Vault.ConfirmSignIn(t.Context(), state, "browser"); err != nil {
				t.Fatal(err)
			}
			return func() error {
				_, _, err := e.srv.Vault.ExchangeCallback(t.Context(), "", state, "code", "browser")
				return err
			}
		}
		refresh := func() error {
			_, _, err := e.srv.Vault.GetAccessToken(t.Context(), scoped, "crm")
			return err
		}
		during := func(f func() error, change func()) error {
			done := make(chan error, 1)
			go func() { done <- f() }()
			<-asked
			change()
			answer <- struct{}{}
			return <-done
		}
		remove := func() { e.want(t, 200, "DELETE", "/v1/users/ann?accountId=globex", nil) }
		connected := func(want int, when string) {
			t.Helper()
			if got := len(e.srv.Vault.ListConnections(scoped)); got != want {
				t.Errorf("%s: %d connections, want %d", when, got, want)
			}
		}

		if during(signIn(), remove) == nil {
			t.Error("the sign-in went through")
		}
		connected(0, "deleted during the sign-in")
		time.Sleep(2 * time.Millisecond)
		if err := during(signIn(), func() {}); err != nil {
			t.Error(err)
		}
		connected(1, "a new sign-in")
		if err := during(refresh, func() {}); err != nil {
			t.Error(err)
		}
		connected(1, "refreshed")
		if during(refresh, remove) == nil {
			t.Error("the refresh went through")
		}
		connected(0, "deleted during the refresh")
	})
}

func TestMessageToADeletedThreadIsNotKept(t *testing.T) {
	onBothStores(t, func(t *testing.T, st storage) {
		e := st.env
		agent := e.newAgent(t, "support")
		auth := e.accountToken(t, "globex", "ann", agent)
		thread := e.newThread(t, agent, auth)
		body, send := io.Pipe()
		req, err := http.NewRequest("POST", e.ts.URL+"/v1/threads/"+thread+"/messages", body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", auth)
		got := make(chan int, 1)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				got <- 0
				return
			}
			resp.Body.Close()
			got <- resp.StatusCode
		}()
		if _, err := io.WriteString(send, `{"content":`); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond) // it is past the token by now
		e.want(t, 200, "DELETE", "/v1/users/ann?accountId=globex", nil)
		_, _ = io.WriteString(send, `"a late secret"}`)
		send.Close()
		if code := <-got; code != 404 {
			t.Errorf("answered %d", code)
		}
		// Nor is it when the thread goes in the last moment.
		rec, _ := e.srv.Store.GetAgent(agent)
		e.waitStatus(e.srv.launchRun(thread, rec.ActiveSpec(), "", "a late secret", "").ID, "failed")
		if where := st.find("a late secret"); len(where) > 0 {
			t.Errorf("kept in %v", where)
		}
	})
}

func TestUploadToADeletedThreadIsNotStored(t *testing.T) {
	onBothStores(t, func(t *testing.T, st storage) {
		e := st.env
		agent := e.newAgent(t, "support")
		u := store.EndUser{AccountID: "globex", ID: "ann"}
		thread := e.newThread(t, agent, e.accountToken(t, "globex", "ann", agent))
		write := func() int {
			return e.srv.threadFiles(t.Context(), fileRequest{ThreadID: thread, Op: "write", Name: "n.txt", Data: []byte("a late secret")}).Status
		}
		// While the deletion is under way, and when it is done.
		if err := e.srv.saveUserDeletion(userDeletion{TenantID: defaultTenant, AccountID: u.AccountID, UserID: u.ID}); err != nil {
			t.Fatal(err)
		}
		if got := write(); got != 404 {
			t.Errorf("during the deletion: %d", got)
		}
		e.want(t, 200, "DELETE", "/v1/users/ann?accountId=globex", nil)
		if got := write(); got != 404 {
			t.Errorf("after the deletion: %d", got)
		}
		if where := st.find("a late secret"); len(where) > 0 {
			t.Errorf("kept in %v", where)
		}
	})
}

// One conversation that can't be deleted yet doesn't hold up the others.
func TestUserDeletionGetsAsFarAsItCan(t *testing.T) {
	defer func(d time.Duration) { threadFilesWait = d }(threadFilesWait)
	threadFilesWait = 50 * time.Millisecond
	onBothStores(t, func(t *testing.T, st storage) {
		e := st.env
		agent := e.newAgent(t, "support")
		u := store.EndUser{AccountID: "globex", ID: "ann"}
		var busy string
		for i := range userThreadBatch + 20 {
			tr, err := e.srv.Store.CreateUserThread(agent, u, false)
			if err != nil {
				t.Fatal(err)
			}
			if i == 60 {
				busy = tr.ID
			}
		}
		unlock, err := e.srv.Broker.LockThread(t.Context(), busy)
		if err != nil {
			t.Fatal(err)
		}
		e.want(t, 503, "DELETE", "/v1/accounts/globex", nil)
		left, err := e.srv.Store.UserThreads(u)
		if err != nil || len(left) != 1 || left[0].ID != busy {
			t.Errorf("%d conversations are left, %v", len(left), err)
		}
		unlock()
		// It is finished without another request, and still says who asked for it.
		e.srv.finishUserDeletions(t.Context())
		e.srv.finishUserDeletions(t.Context())
		audit, _ := e.srv.Governance.QueryAudit(enterprise.AuditQuery{})
		var told []enterprise.AuditEntry
		for _, a := range audit {
			if a.Action == "account.deleted" {
				told = append(told, a)
			}
		}
		if len(told) != 1 || told[0].Actor == "" || told[0].ResourceID != "globex" || fmt.Sprint(told[0].Details["threads"]) != fmt.Sprint(userThreadBatch+20) {
			t.Errorf("audit: %+v", told)
		}
		if left, _ := e.srv.Store.UserThreads(u); len(left) != 0 {
			t.Errorf("%d conversations are left at the end", len(left))
		}
	})
}

func TestRedactedTracesNameNoAccount(t *testing.T) {
	rec := RunRecord{ID: "run_1", EndUserID: "ann", AccountID: "globex"}
	for redact, want := range map[bool]bool{false: true, true: false} {
		b, err := json.Marshal(runSpans(rec, "support", nil, redact))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(b), "globex"); got != want {
			t.Errorf("redact %v: names the account: %v", redact, got)
		}
	}
}
