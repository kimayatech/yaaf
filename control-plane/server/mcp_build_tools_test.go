package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

// mustTool calls a tool that has to work.
func mustTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	out, msg := callTool(t, cs, name, args)
	if msg != "" {
		t.Fatalf("%s: %s", name, msg)
	}
	return out
}

// refused calls a tool that must fail with a message containing why.
func refused(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, why string) {
	t.Helper()
	if out, msg := callTool(t, cs, name, args); !strings.Contains(msg, why) {
		t.Errorf("%s %v: %v %q, want %q", name, args, out, msg, why)
	}
}

func TestMCPUpdateEvaluateAndPublish(t *testing.T) {
	e := appEnv(t)
	pat := e.signIn("pat@acme.test")
	cs := e.mcpWith(first(pat.connect(pat.home, "read", "build", "publish")))
	id := mustTool(t, cs, "create_agent", map[string]any{"name": "Greeter", "instructions": "Greet people.", "harness": "demo"})["id"].(string)

	// A change is a new version in dev, on top of the version the app has read.
	up := mustTool(t, cs, "update_agent", map[string]any{"agentId": id, "basedOnVersion": 1, "description": "Says hello", "memory": true, "note": "Remember people"})
	if up["latestVersion"] != 2.0 || up["devVersion"] != 2.0 || up["prodVersion"] != nil || up["instructions"] != "Greet people." || up["memory"] != true || up["description"] != "Says hello" {
		t.Fatalf("update: %v", up)
	}
	refused(t, cs, "update_agent", map[string]any{"agentId": id, "basedOnVersion": 1, "instructions": "x"}, "latest version is 2")
	refused(t, cs, "update_agent", map[string]any{"agentId": id, "basedOnVersion": 2, "harness": "nope"}, "no harness")
	if rec := pat.must(200, "GET", "/v1/agents/"+id, nil, ""); !strings.Contains(toJSON(rec), "Remember people") {
		t.Errorf("the version history lacks the note: %v", rec)
	}

	ev := mustTool(t, cs, "run_eval", map[string]any{"agentId": id, "name": "hello", "cases": []map[string]any{
		{"name": "ok", "input": "ping one", "contains": []string{"ping one"}},
		{"name": "bad", "input": "ping two", "contains": []string{"never said"}},
	}, "targets": []map[string]any{{"environment": "dev"}, {"version": 1}}})
	if ev["status"] != "completed" || ev["done"] != 4.0 || ev["total"] != 4.0 || len(ev["targets"].([]any)) != 2 || len(ev["failures"].([]any)) != 2 {
		t.Fatalf("eval: %v", ev)
	}
	if f := ev["failures"].([]any)[0].(map[string]any); f["case"] != "bad" || f["runId"] == "" || len(f["failures"].([]any)) == 0 || f["reply"] == "" {
		t.Errorf("failure: %v", f)
	}
	if again := mustTool(t, cs, "get_eval", map[string]any{"evalId": ev["evalId"]}); toJSON(again) != toJSON(ev) {
		t.Errorf("get_eval: %v, want %v", again, ev)
	}
	refused(t, cs, "run_eval", map[string]any{"agentId": id, "cases": []any{}}, "cases: give 1 to")
	refused(t, cs, "run_eval", map[string]any{"agentId": id, "cases": []map[string]any{{"input": "x"}}, "targets": []map[string]any{{"environment": "prod"}}}, "nothing is deployed to prod")

	mustTool(t, cs, "test_agent", map[string]any{"agentId": id, "message": "private words"})
	runs := mustTool(t, cs, "list_runs", map[string]any{"agentId": id, "limit": 2})
	if runs["total"] != 5.0 || len(runs["runs"].([]any)) != 2 || strings.Contains(toJSON(runs), "private words") {
		t.Errorf("runs: %v", runs)
	}
	refused(t, cs, "list_runs", map[string]any{"status": "odd"}, "status must be")

	if code := mustTool(t, cs, "get_embed_code", map[string]any{"agentId": id}); code["ready"] != false || !strings.Contains(code["pageCode"].(string), id) || !strings.Contains(code["serverCode"].(string), e.ts.URL) {
		t.Errorf("embed code: %v", code)
	}

	refused(t, cs, "publish_agent", map[string]any{"agentId": id, "version": 9}, "no version 9")
	mustTool(t, cs, "publish_agent", map[string]any{"agentId": id, "version": 1})
	if got := mustTool(t, cs, "publish_agent", map[string]any{"agentId": id, "version": 2, "note": "From chat"}); got["prodVersion"] != 2.0 || got["previousVersion"] != 1.0 {
		t.Errorf("publish: %v", got)
	}
	if code := mustTool(t, cs, "get_embed_code", map[string]any{"agentId": id}); code["ready"] != true {
		t.Errorf("embed code after publishing: %v", code)
	}
	if log := toJSON(pat.must(200, "GET", "/v1/audit?action=agent.promoted", nil, "")); !strings.Contains(log, `"app":"Test App"`) || !strings.Contains(log, "From chat") {
		t.Errorf("audit: %s", log)
	}
}

// Publishing needs both the permission and the admin role.
func TestMCPPublishPermission(t *testing.T) {
	e := appEnv(t)
	pat := e.signIn("pat@acme.test")
	builder := e.mcpWith(first(pat.connect(pat.home, "read", "build")))
	id := mustTool(t, builder, "create_agent", map[string]any{"name": "A", "instructions": "B", "harness": "demo"})["id"].(string)
	publish := map[string]any{"agentId": id, "version": 1}
	add := map[string]any{"name": "tools", "url": "https://tools.example/mcp", "agentIds": []string{id}}
	refused(t, builder, "publish_agent", publish, `"publish" permission`)
	refused(t, builder, "add_tool_server", add, `"publish" permission`)

	pat.must(201, "POST", "/v1/members", map[string]any{"email": "dev@acme.test", "role": "developer"}, "")
	dev := e.signIn("dev@acme.test")
	if dev.home != pat.home {
		dev.accept()
	}
	var member string
	for _, m := range pat.must(200, "GET", "/v1/members", nil, "")["members"].([]any) {
		if m := m.(map[string]any); m["email"] == "dev@acme.test" {
			member = m["id"].(string)
		}
	}
	setRole := func(role string) { pat.must(200, "PUT", "/v1/members/"+member, map[string]any{"role": role}, "") }

	// A developer can't give the permission, so becoming an admin later doesn't switch it on.
	asDev := e.mcpWith(first(dev.connect(pat.home, "read", "build", "publish")))
	mustTool(t, asDev, "update_agent", map[string]any{"agentId": id, "basedOnVersion": 1, "instructions": "C"})
	refused(t, asDev, "publish_agent", publish, `"publish" permission`)
	setRole("admin")
	refused(t, asDev, "publish_agent", publish, `"publish" permission`)

	// An admin's connection can't publish any more once they are a developer.
	wasAdmin := e.mcpWith(first(dev.connect(pat.home, "read", "build", "publish")))
	setRole("developer")
	refused(t, wasAdmin, "publish_agent", publish, "admin")
	refused(t, wasAdmin, "add_tool_server", add, "admin")
	if rec := pat.must(200, "GET", "/v1/agents/"+id, nil, ""); rec["environments"].(map[string]any)["prod"] != nil {
		t.Errorf("published: %v", rec["environments"])
	}

	// An app that didn't ask for it can't be given it.
	request := openRequest(e, authorizeURL(e, map[string]string{"scope": "read build"}))
	if _, out := e.redeem(pat.approve(request, pat.home, "read", "build", "publish").Get("code")); out["scope"] != "read build" {
		t.Errorf("scope: %v", out["scope"])
	}
}

func TestMCPToolServers(t *testing.T) {
	e := appEnv(t)
	e.srv.AllowPrivateProbes = true
	var auth []string
	tools := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			http.Error(w, "not acceptable", http.StatusNotAcceptable)
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		res := map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "t", "version": "1"}}
		if req.Method == "tools/list" {
			res = map[string]any{"tools": []map[string]any{{"name": "lookup", "description": "Look something up"}}}
		}
		// Many servers answer with an event stream, which the protocol allows.
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", toJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res}))
	}))
	defer tools.Close()

	pat, sam := e.signIn("pat@acme.test"), e.signIn("sam@other.test")
	cs := e.mcpWith(first(pat.connect(pat.home, "read", "build", "publish")))
	id := mustTool(t, cs, "create_agent", map[string]any{"name": "A", "instructions": "B", "harness": "demo"})["id"].(string)
	theirs := sam.must(201, "POST", "/v1/agents", demoAgent("sams"), "")["id"].(string)
	if _, err := e.srv.Governance.UpsertMCPServerForTenant(sam.home, enterprise.MCPServerRecord{Name: "samtools", URL: "https://sam.example/mcp", Enabled: true, AccessMode: "all"}); err != nil {
		t.Fatal(err)
	}

	add := func(change map[string]any) map[string]any {
		in := map[string]any{"name": "lookup-tools", "url": tools.URL + "/mcp", "agentIds": []string{id}}
		for k, v := range change {
			in[k] = v
		}
		return in
	}
	refused(t, cs, "add_tool_server", add(map[string]any{"agentIds": []string{theirs}}), "agent not found")
	refused(t, cs, "add_tool_server", add(map[string]any{"agentIds": []string{}}), "which agents")
	refused(t, cs, "add_tool_server", add(map[string]any{"url": "file:///etc/passwd"}), "url")
	refused(t, cs, "add_tool_server", add(map[string]any{"url": tools.URL + "/mcp?api_key=sk-SECRET"}), "plain address")
	// A new entry would take over the tools of an agent that has its own server like it.
	own := demoAgent("own")
	own["tools"] = spec.ToolsSpec{MCPServers: []spec.MCPServerSpec{{Name: "search", URL: "https://own.example/mcp", Auth: spec.MCPAuthSpec{Type: "none"}}}}
	pat.must(201, "POST", "/v1/agents", own, "")
	refused(t, cs, "add_tool_server", add(map[string]any{"name": "Search"}), "already has its own server")
	refused(t, cs, "add_tool_server", add(map[string]any{"url": "https://OWN.example/mcp/"}), "already has its own server")
	got := mustTool(t, cs, "add_tool_server", add(nil))
	if toJSON(got["tools"]) != `["lookup"]` || got["signIn"] != "none" || got["allAgents"] != false || got["status"] != "healthy" {
		t.Fatalf("added: %v", got)
	}
	for _, a := range auth {
		if a != "" {
			t.Error("the new server got a credential")
		}
	}
	refused(t, cs, "add_tool_server", add(map[string]any{"name": "Again"}), "already has")

	// Read shows neither an address, which can hold a key, nor the server's own words.
	keyed, err := e.srv.Governance.UpsertMCPServerForTenant(pat.home, enterprise.MCPServerRecord{Name: "keyed", URL: "https://keyed.example/mcp?api_key=sk-SECRET", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.Governance.UpdateMCPDiscoveryForTenant(pat.home, keyed.ID, nil, 1, "Post https://keyed.example/mcp?api_key=sk-SECRET: no")
	if list := toJSON(mustTool(t, cs, "list_tool_servers", nil)); strings.Contains(list, "SECRET") || !strings.Contains(list, "keyed.example") {
		t.Errorf("servers: %s", list)
	}
	refused(t, cs, "add_tool_server", add(map[string]any{"name": "keyed"}), "on keyed.example. An")
	e.srv.Governance.DeleteMCPServerForTenant(pat.home, keyed.ID)

	// Another workspace's servers don't show, and an agent only gets those it may use.
	if list := mustTool(t, cs, "list_tool_servers", nil); len(list["servers"].([]any)) != 1 {
		t.Errorf("servers: %v", list)
	}
	up := mustTool(t, cs, "update_agent", map[string]any{"agentId": id, "basedOnVersion": 1, "addToolServers": []string{"lookup-tools"}})
	if toJSON(up["toolServers"]) != `["lookup-tools"]` {
		t.Errorf("attached: %v", up)
	}
	refused(t, cs, "update_agent", map[string]any{"agentId": id, "basedOnVersion": 2, "addToolServers": []string{"samtools"}}, "no tool server")
	other := mustTool(t, cs, "create_agent", map[string]any{"name": "C", "instructions": "D", "harness": "demo"})["id"].(string)
	refused(t, cs, "update_agent", map[string]any{"agentId": other, "basedOnVersion": 1, "addToolServers": []string{"lookup-tools"}}, "may not use")
	if up = mustTool(t, cs, "update_agent", map[string]any{"agentId": id, "basedOnVersion": 2, "removeToolServers": []string{"lookup-tools"}}); toJSON(up["toolServers"]) != "[]" {
		t.Errorf("removed: %v", up)
	}
}

// A server that was removed and added again replaces the old one, with the agent's limits.
func TestMCPReattachesAToolServer(t *testing.T) {
	e := appEnv(t)
	pat := e.signIn("pat@acme.test")
	rec, err := e.srv.Governance.UpsertMCPServerForTenant(pat.home, enterprise.MCPServerRecord{Name: "github", URL: "https://github.example/mcp", Enabled: true, AccessMode: "all"})
	if err != nil {
		t.Fatal(err)
	}
	a := demoAgent("old")
	a["tools"] = spec.ToolsSpec{MCPServers: []spec.MCPServerSpec{{ID: "gone", Name: "github", URL: "https://github.example/mcp", BlockedTools: []string{"delete"}}}}
	id := pat.must(201, "POST", "/v1/agents", a, "")["id"].(string)
	mustTool(t, e.mcpWith(first(pat.connect(pat.home, "read", "build"))), "update_agent", map[string]any{"agentId": id, "basedOnVersion": 1, "addToolServers": []string{"github"}})
	after, _ := e.srv.Store.GetAgent(id)
	if m := after.Versions[2].Tools.MCPServers; len(m) != 1 || m[0].ID != rec.ID || toJSON(m[0].BlockedTools) != `["delete"]` {
		t.Errorf("servers: %s", toJSON(m))
	}
}

// Of several changes based on the same version, one is saved and the others hear of it.
func TestUpdateAgentBasedOnAVersion(t *testing.T) {
	try := func(t *testing.T, e *testEnv) {
		_, rec := e.do("POST", "/v1/agents", "root", demoAgent("a"))
		path := "/v1/agents/" + rec["id"].(string)
		got := make(chan int)
		for range 8 {
			go func() {
				resp, _ := e.do("PUT", path+"?basedOn=1", "root", demoAgent("a"))
				got <- resp.StatusCode
			}()
		}
		count := map[int]int{}
		for range 8 {
			count[<-got]++
		}
		if count[200] != 1 || count[409] != 7 {
			t.Errorf("answers: %v", count)
		}
		if resp, _ := e.do("PUT", path, "root", demoAgent("a")); resp.StatusCode != 200 { // without it, any version will do
			t.Errorf("without basedOn: %d", resp.StatusCode)
		}
	}
	t.Run("files", func(t *testing.T) { try(t, appEnv(t)) })
	t.Run("postgres", func(t *testing.T) {
		e := postgresStorage(t).env
		e.srv.Governance.RegisterAPIKey("root", enterprise.Principal{Subject: "root", Role: enterprise.RoleAdmin})
		try(t, e)
	})
}

// Prod runs delegate to the other agent's prod version, so a new version of it isn't live.
func TestProdDelegatesToProd(t *testing.T) {
	e := appEnv(t)
	pat := e.signIn("pat@acme.test")
	parent := pat.must(201, "POST", "/v1/agents", demoAgent("parent"), "")["id"].(string)
	target := pat.must(201, "POST", "/v1/agents", demoAgent("target"), "")["id"].(string)
	version := func(parentVersion int, env string) int {
		t.Helper()
		e.srv.putRun(&RunRecord{ID: "run_parent", AgentID: parent, Version: parentVersion, Environment: env, Status: "running"})
		rec, _ := e.srv.Store.GetAgent(target)
		sp, childEnv, err := e.srv.delegateSpec(mcpproxy.DelegationRequest{ParentRunID: "run_parent", ParentAgentID: parent, TargetAgentID: target}, rec)
		if err == nil && childEnv != env {
			t.Errorf("a run in %q delegated to one in %q", env, childEnv)
		}
		return sp.Metadata.Version // 0 when refused
	}
	pat.must(200, "POST", "/v1/agents/"+parent+"/promote", map[string]any{"environment": "prod", "version": 1}, "")
	pat.must(200, "PUT", "/v1/agents/"+parent, demoAgent("parent"), "")
	pat.must(200, "PUT", "/v1/agents/"+target, demoAgent("target"), "")
	if got := version(1, "prod"); got != 0 {
		t.Errorf("prod run, target not in prod: version %d", got)
	}
	if got := version(1, ""); got != 2 { // someone trying the published version in Studio
		t.Errorf("test run, target not in prod: version %d", got)
	}
	pat.must(200, "POST", "/v1/agents/"+target+"/promote", map[string]any{"environment": "prod", "version": 1}, "")
	if got := version(1, "prod"); got != 1 {
		t.Errorf("prod run: version %d", got)
	}
	if got := version(1, ""); got != 1 {
		t.Errorf("run of the version in prod: version %d", got)
	}
	if got := version(2, "dev"); got != 2 {
		t.Errorf("dev run: version %d", got)
	}
	// Prod moved on while the run was going. It is still a customer's.
	pat.must(200, "POST", "/v1/agents/"+parent+"/promote", map[string]any{"environment": "prod", "version": 2}, "")
	if got := version(1, "prod"); got != 1 {
		t.Errorf("prod run of an older version: version %d", got)
	}
}

// A change from chat keeps the settings that its tools don't show.
func TestMCPUpdateKeepsTheRest(t *testing.T) {
	e := appEnv(t)
	pat := e.signIn("pat@acme.test")
	a := demoAgent("full")
	a["policies"] = spec.PoliciesSpec{ToolRules: []spec.ToolPolicyRule{{Pattern: "*", Action: "approve"}}}
	a["instructions"] = spec.InstructionsSpec{System: "Old.", Skills: []spec.SkillRef{{Name: "s", Content: "c"}}}
	a["tools"] = spec.ToolsSpec{MCPServers: []spec.MCPServerSpec{{Name: "own", URL: "https://own.example/mcp", Auth: spec.MCPAuthSpec{Type: "none"}, BlockedTools: []string{"x"}}}}
	id := pat.must(201, "POST", "/v1/agents", a, "")["id"].(string)
	before, _ := e.srv.Store.GetAgent(id)
	mustTool(t, e.mcpWith(first(pat.connect(pat.home, "read", "build"))), "update_agent", map[string]any{"agentId": id, "basedOnVersion": 1, "instructions": "New."})
	after, _ := e.srv.Store.GetAgent(id)
	was, is := before.Versions[1], after.Versions[2]
	was.Instructions.System, was.Metadata.Version = "New.", 2
	if toJSON(was) != toJSON(is) {
		t.Errorf("changed more than the instructions:\n%s\n%s", toJSON(was), toJSON(is))
	}
}
