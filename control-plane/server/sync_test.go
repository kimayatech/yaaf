package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

func workspaceIDs(t *testing.T, out map[string]any) (ids []string, current string) {
	t.Helper()
	list, _ := out["workspaces"].([]any)
	for _, x := range list {
		m := x.(map[string]any)
		ids = append(ids, m["id"].(string))
		if m["current"] == true {
			current = m["id"].(string)
		}
	}
	return ids, current
}

func TestWorkspaceSwitching(t *testing.T) {
	e := tenantEnv(t)
	resp, acmeAgent := e.do(http.MethodPost, "/v1/agents", "acme-dev", agentBody("acme-bot"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("acme create: %d %v", resp.StatusCode, acmeAgent)
	}
	if resp, _ := e.do(http.MethodPost, "/v1/agents", "root", agentBody("ops-bot")); resp.StatusCode != http.StatusCreated {
		t.Fatalf("operator create: %d", resp.StatusCode)
	}

	// The operator sees every tenant and can switch between them.
	_, out := e.do(http.MethodGet, "/v1/workspaces", "root", nil)
	ids, current := workspaceIDs(t, out)
	if len(ids) != 3 || ids[0] != "default" || current != "default" {
		t.Fatalf("operator workspaces: %v current %q", ids, current)
	}
	_, out = e.do(http.MethodGet, "/v1/workspaces", "root", nil, WorkspaceHeader, "acme")
	if _, current = workspaceIDs(t, out); current != "acme" {
		t.Fatalf("selected workspace not current: %v", out)
	}

	// Switched to acme, lists show only acme's agents, and /v1/me says acme.
	_, list := e.do(http.MethodGet, "/v1/agents", "root", nil, WorkspaceHeader, "acme")
	agents, _ := list["agents"].([]any)
	if len(agents) != 1 || agents[0].(map[string]any)["id"] != acmeAgent["id"] {
		t.Fatalf("scoped agent list: %v", list)
	}
	_, me := e.do(http.MethodGet, "/v1/me", "root", nil, WorkspaceHeader, "acme")
	if me["workspace"].(map[string]any)["id"] != "acme" {
		t.Fatalf("me workspace: %v", me["workspace"])
	}

	// An agent created while switched belongs to that tenant.
	resp, created := e.do(http.MethodPost, "/v1/agents", "root", agentBody("made-in-acme"), WorkspaceHeader, "acme")
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("scoped create: %d %v", resp.StatusCode, created)
	}
	if resp, _ := e.do(http.MethodGet, "/v1/agents/"+created["id"].(string), "acme-dev", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("acme can't see the agent the operator made for it: %d", resp.StatusCode)
	}

	// A tenant key sees only itself and can't switch into another tenant.
	_, out = e.do(http.MethodGet, "/v1/workspaces", "acme-dev", nil)
	if ids, _ := workspaceIDs(t, out); len(ids) != 1 || ids[0] != "acme" {
		t.Fatalf("tenant workspaces: %v", ids)
	}
	if resp, _ := e.do(http.MethodGet, "/v1/agents", "acme-dev", nil, WorkspaceHeader, "globex"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("tenant switched into another tenant: %d", resp.StatusCode)
	}
	if resp, _ := e.do(http.MethodGet, "/v1/agents", "acme-dev", nil, WorkspaceHeader, "default"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("tenant switched into the operator workspace: %d", resp.StatusCode)
	}
	// /v1/me ignores a stale selection so Studio can recover.
	if resp, me := e.do(http.MethodGet, "/v1/me", "acme-dev", nil, WorkspaceHeader, "globex"); resp.StatusCode != 200 || me["workspace"].(map[string]any)["id"] != "acme" {
		t.Fatalf("me with a stale selection: %d %v", resp.StatusCode, me)
	}

	// Workspace settings stay deployment-wide: a switched operator still manages them.
	if resp, _ := e.do(http.MethodGet, "/v1/members", "root", nil, WorkspaceHeader, "acme"); resp.StatusCode != http.StatusOK {
		t.Fatalf("members while switched: %d", resp.StatusCode)
	}
	if resp, _ := e.do(http.MethodGet, "/v1/agents", "root", nil, WorkspaceHeader, "bad id!"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("invalid workspace id accepted: %d", resp.StatusCode)
	}
}

func TestChannelRoutes(t *testing.T) {
	e := newTestEnv(t)
	_, a := e.do(http.MethodPost, "/v1/agents", "", agentBody("support"))
	_, b := e.do(http.MethodPost, "/v1/agents", "", agentBody("sales"))
	support, sales := a["id"].(string), b["id"].(string)

	// Routes on a channel that isn't set up: 409.
	if resp, _ := e.do(http.MethodPut, "/v1/channels/slack/routes", "", map[string]any{"routes": []any{}}); resp.StatusCode != http.StatusConflict {
		t.Fatalf("routes before setup: %d", resp.StatusCode)
	}
	// Unknown agents are refused.
	if resp, _ := e.do(http.MethodPost, "/v1/channels/slack/config", "", map[string]any{
		"signingSecret": "s", "botToken": "xoxb", "defaultAgentId": "agt_missing",
	}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("config with unknown agent: %d", resp.StatusCode)
	}
	if resp, out := e.do(http.MethodPost, "/v1/channels/slack/config", "", map[string]any{
		"signingSecret": "s", "botToken": "xoxb", "defaultAgentId": support,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("slack config: %d %v", resp.StatusCode, out)
	}

	// Link a Slack channel to another agent without resending the secrets.
	resp, st := e.do(http.MethodPut, "/v1/channels/slack/routes", "", map[string]any{
		"routes": []map[string]any{{"match": "C0SALES", "agentId": sales, "label": "#sales"}},
	})
	if resp.StatusCode != http.StatusOK || st["defaultAgentId"] != support {
		t.Fatalf("routes: %d %v", resp.StatusCode, st)
	}
	if resp, _ := e.do(http.MethodPut, "/v1/channels/slack/routes", "", map[string]any{
		"routes": []map[string]any{{"match": "C1", "agentId": sales}, {"match": "C1", "agentId": support}},
	}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate match accepted: %d", resp.StatusCode)
	}
	sc, _ := e.srv.Channels.Configs()
	if sc.SigningSecret != "s" || sc.BotToken != "xoxb" || len(sc.Routes) != 1 || sc.Routes[0].AgentID != sales {
		t.Fatalf("stored config: %+v", sc)
	}

	// Editing the config with empty secrets keeps them and keeps the routes.
	if resp, _ := e.do(http.MethodPost, "/v1/channels/slack/config", "", map[string]any{"defaultAgentId": sales}); resp.StatusCode != http.StatusOK {
		t.Fatalf("edit without secrets: %d", resp.StatusCode)
	}
	sc, _ = e.srv.Channels.Configs()
	if sc.SigningSecret != "s" || sc.DefaultAgentID != sales || len(sc.Routes) != 1 {
		t.Fatalf("after edit: %+v", sc)
	}

	// Status shows the routes, never the secrets.
	_, out := e.do(http.MethodGet, "/v1/channels", "", nil)
	raw, _ := json.Marshal(out)
	if !bytes.Contains(raw, []byte("C0SALES")) || bytes.Contains(raw, []byte("xoxb")) {
		t.Fatalf("channel status: %s", raw)
	}

	// Viewers can't change routing.
	g := e.srv.Governance
	g.SetEnforceAuth(true)
	g.RegisterAPIKey("root", enterprise.Principal{Subject: "root@op.io", Role: enterprise.RoleAdmin})
	g.RegisterAPIKey("viewer", enterprise.Principal{Subject: "v@op.io", Role: enterprise.RoleViewer})
	if resp, _ := e.do(http.MethodPut, "/v1/channels/slack/routes", "viewer", map[string]any{"routes": []any{}}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("viewer changed routes: %d", resp.StatusCode)
	}
}

func TestChannelConfigSurvivesRestart(t *testing.T) {
	p := enterprise.NewMemoryPersistence()
	e := newTestEnv(t)
	if err := e.srv.Governance.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	_, a := e.do(http.MethodPost, "/v1/agents", "", agentBody("support"))
	if resp, _ := e.do(http.MethodPost, "/v1/channels/teams/config", "", map[string]any{
		"appId": "app-1", "appPassword": "pw", "defaultAgentId": a["id"],
		"routes": []map[string]any{{"match": "19:abc@thread.tacv2", "agentId": a["id"]}},
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("teams config: %d", resp.StatusCode)
	}

	e2 := newTestEnv(t)
	if err := e2.srv.Governance.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	e2.srv.RestoreChannels()
	_, tc := e2.srv.Channels.Configs()
	if tc == nil || tc.AppID != "app-1" || tc.AppPassword != "pw" || len(tc.Routes) != 1 {
		t.Fatalf("restored teams config: %+v", tc)
	}
}

func TestEnvironmentLabel(t *testing.T) {
	e := newTestEnv(t)
	e.srv.Environment = "staging"
	if _, me := e.do(http.MethodGet, "/v1/me", "", nil); me["environment"] != "staging" {
		t.Fatalf("me environment: %v", me["environment"])
	}
	if _, h := e.do(http.MethodGet, "/healthz", "", nil); h["environment"] != "staging" {
		t.Fatalf("healthz environment: %v", h["environment"])
	}
	if _, h := e.do(http.MethodGet, "/v1/healthz", "", nil); h["environment"] != "staging" {
		t.Fatalf("v1/healthz environment: %v", h["environment"])
	}
}

func TestSlackEventFollowsChannelRoute(t *testing.T) {
	e := newTestEnv(t)
	_, a := e.do(http.MethodPost, "/v1/agents", "", agentBody("support"))
	_, b := e.do(http.MethodPost, "/v1/agents", "", agentBody("sales"))
	support, sales := a["id"].(string), b["id"].(string)
	e.do(http.MethodPost, "/v1/channels/slack/config", "", map[string]any{
		"signingSecret": "sig", "botToken": "xoxb", "apiBaseUrl": "http://127.0.0.1:1", "defaultAgentId": support,
		"routes": []map[string]any{{"match": "C0SALES", "agentId": sales}},
	})

	send := func(channel, ts string) {
		body, _ := json.Marshal(map[string]any{"type": "event_callback", "event": map[string]any{
			"type": "app_mention", "user": "U1", "text": "<@UBOT> hello", "channel": channel, "ts": ts,
		}})
		now := strconv.FormatInt(time.Now().Unix(), 10)
		mac := hmac.New(sha256.New, []byte("sig"))
		mac.Write([]byte("v0:" + now + ":" + string(body)))
		req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/v1/channels/slack/events", bytes.NewReader(body))
		req.Header.Set("X-Slack-Request-Timestamp", now)
		req.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	send("C0SALES", "1.1")
	send("C0OTHER", "2.2")
	// Let the two runs finish so nothing writes to the store after the test.
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		_, out := e.do(http.MethodGet, "/v1/runs", "", nil)
		runs, _ := out["runs"].([]any)
		busy := len(runs) < 2
		for _, r := range runs {
			if r.(map[string]any)["status"] == "running" {
				busy = true
			}
		}
		if !busy {
			break
		}
	}

	got := map[string]int{}
	for _, th := range e.srv.Store.ListThreads() {
		got[th.AgentID]++
	}
	if got[sales] != 1 || got[support] != 1 {
		t.Fatalf("threads per agent: %v (sales %s, support %s)", got, sales, support)
	}
}

func TestWorkspaceCreateUpdateAndDelete(t *testing.T) {
	e := tenantEnv(t)

	// Non-operator tenant admin cannot create workspaces.
	resp, _ := e.do(http.MethodPost, "/v1/workspaces", "acme-admin", map[string]any{"name": "Sneaky"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-operator create workspace: got %d, want 403", resp.StatusCode)
	}

	// Operator admin creates a named workspace (auto-slugged id).
	resp, created := e.do(http.MethodPost, "/v1/workspaces", "root", map[string]any{
		"name":           "Beta Labs",
		"defaultHarness": "openai-agents-sdk",
		"defaultModel":   "gpt-4.1",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create workspace: status %d body %v", resp.StatusCode, created)
	}
	if created["id"] != "beta-labs" || created["name"] != "Beta Labs" {
		t.Fatalf("unexpected created workspace: %v", created)
	}

	// Duplicate workspace id is rejected.
	resp, _ = e.do(http.MethodPost, "/v1/workspaces", "root", map[string]any{"name": "Beta Labs"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate workspace: got %d, want 400", resp.StatusCode)
	}

	// GET /v1/workspaces returns the created workspace with its real display name.
	resp, list := e.do(http.MethodGet, "/v1/workspaces", "root", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list workspaces: %d", resp.StatusCode)
	}
	found := false
	for _, w := range list["workspaces"].([]any) {
		m := w.(map[string]any)
		if m["id"] == "beta-labs" && m["name"] == "Beta Labs" {
			found = true
		}
	}
	if !found {
		t.Fatalf("beta-labs missing from GET /v1/workspaces: %v", list)
	}

	// PUT /v1/workspace with X-Yaaf-Workspace updates beta-labs without touching default.
	resp, updated := e.do(http.MethodPut, "/v1/workspace", "root", map[string]any{"name": "Beta Platform"}, WorkspaceHeader, "beta-labs")
	if resp.StatusCode != http.StatusOK || updated["name"] != "Beta Platform" {
		t.Fatalf("update scoped workspace: %d %v", resp.StatusCode, updated)
	}
	_, defWs := e.do(http.MethodGet, "/v1/workspace", "root", nil)
	if defWs["name"] == "Beta Platform" {
		t.Fatalf("default workspace should not have been overwritten: %v", defWs)
	}

	// Deleting default workspace is refused; deleting beta-labs succeeds.
	resp, _ = e.do(http.MethodDelete, "/v1/workspaces/default", "root", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("delete default workspace: got %d, want 400", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodDelete, "/v1/workspaces/beta-labs", "root", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete beta-labs: got %d, want 200", resp.StatusCode)
	}
}

func TestWorkspaceUpdateUnknownAndDeleteInUse(t *testing.T) {
	e := tenantEnv(t)
	resp, _ := e.do(http.MethodPut, "/v1/workspaces/never-created", "root", map[string]any{"name": "Ghost"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("PUT unknown workspace: got %d, want 404", resp.StatusCode)
	}
	resp, _ = e.do(http.MethodDelete, "/v1/workspaces/never-created", "root", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("DELETE unknown workspace: got %d, want 404", resp.StatusCode)
	}
	if resp, _ := e.do(http.MethodPost, "/v1/agents", "acme-dev", agentBody("acme-bot")); resp.StatusCode != http.StatusCreated {
		t.Fatalf("acme create: %d", resp.StatusCode)
	}
	resp, out := e.do(http.MethodDelete, "/v1/workspaces/acme", "root", nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("DELETE workspace with agents: got %d %v, want 409", resp.StatusCode, out)
	}
}
