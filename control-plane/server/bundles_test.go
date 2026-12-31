package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func bundleBody(version, leadPrompt string) map[string]any {
	return map[string]any{
		"name": "support-desk", "version": version, "title": "Support desk",
		"questions": []map[string]any{
			{"key": "company", "prompt": "What is your company called?", "required": true},
			{"key": "tone", "prompt": "How should the agents sound?", "default": "friendly"},
		},
		"toolServers": []map[string]any{{"name": "stripe", "gallery": "stripe"}},
		"agents": []map[string]any{
			{"name": "lead", "spec": agentBodyWith("{{company}} lead", leadPrompt), "delegates": []string{"billing"}},
			{"name": "billing", "spec": agentBodyWith("{{company}} billing", "Answer billing questions."), "toolServers": []string{"stripe"}},
		},
		"schedules": []map[string]any{{"name": "daily", "agent": "lead", "cron": "0 9 * * *", "prompt": "Sum up yesterday for {{company}}."}},
		"evals":     []map[string]any{{"name": "greets", "agent": "lead", "cases": []map[string]any{{"input": "hi"}}}},
	}
}

func agentBodyWith(name, system string) map[string]any {
	a := agentBody(name)
	a["instructions"] = map[string]any{"system": system}
	return a
}

// latestSpec is the newest version's spec in an agent record.
func latestSpec(rec map[string]any) map[string]any {
	v := fmt.Sprint(int(rec["latestVersion"].(float64)))
	return rec["versions"].(map[string]any)[v].(map[string]any)
}

func stepsOf(t *testing.T, out map[string]any) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, raw := range out["steps"].([]any) {
		s := raw.(map[string]any)
		got[s["kind"].(string)+"/"+s["name"].(string)] = s["action"].(string)
	}
	return got
}

func TestApplyBundle(t *testing.T) {
	e := tenantEnv(t)
	apply := func(key string, body map[string]any, answers map[string]string, dry bool) (*http.Response, map[string]any) {
		return e.do(http.MethodPost, "/v1/bundles/apply", key, map[string]any{"bundle": body, "answers": answers, "dryRun": dry})
	}
	answers := map[string]string{"company": "Acme"}
	v1 := bundleBody("1.0.0", "Be {{tone}}. Hand billing questions to the billing agent.")

	// A required answer is asked for by its key.
	resp, out := apply("acme-admin", v1, nil, false)
	if resp.StatusCode != http.StatusBadRequest || len(out["missingAnswers"].([]any)) != 1 || out["missingAnswers"].([]any)[0] != "company" {
		t.Fatalf("no answers: %d %v", resp.StatusCode, out)
	}

	// A dry run says what would be made and makes nothing.
	resp, out = apply("acme-admin", v1, answers, true)
	if resp.StatusCode != http.StatusOK || out["applied"] != false {
		t.Fatalf("dry run: %d %v", resp.StatusCode, out)
	}
	for part, action := range stepsOf(t, out) {
		if action != "create" {
			t.Errorf("dry run: %s is %q, want create", part, action)
		}
	}
	if _, list := e.do(http.MethodGet, "/v1/agents", "acme-admin", nil); len(list["agents"].([]any)) != 0 {
		t.Fatalf("the dry run made agents: %v", list)
	}

	// Adding a tool server needs an admin; a developer is told before anything is made.
	resp, out = apply("acme-dev", v1, answers, false)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("developer adding a tool server: %d %v", resp.StatusCode, out)
	}
	if _, list := e.do(http.MethodGet, "/v1/agents", "acme-admin", nil); len(list["agents"].([]any)) != 0 {
		t.Fatalf("the refused apply made agents: %v", list)
	}

	resp, out = apply("acme-admin", v1, answers, false)
	if resp.StatusCode != http.StatusOK || out["applied"] != true {
		t.Fatalf("apply: %d %v", resp.StatusCode, out)
	}
	steps := stepsOf(t, out)
	for _, part := range []string{"toolServer/stripe", "agent/lead", "agent/billing", "schedule/daily"} {
		if steps[part] != "create" {
			t.Errorf("apply: %s is %q, want create", part, steps[part])
		}
	}
	// The Stripe server signs in with a secret the workspace doesn't have yet.
	needs, _ := out["needs"].([]any)
	if len(needs) != 1 || needs[0].(map[string]any)["kind"] != "secret" || needs[0].(map[string]any)["name"] != "stripe-api-key" {
		t.Errorf("needs: %v", out["needs"])
	}

	_, list := e.do(http.MethodGet, "/v1/bundles", "acme-admin", nil)
	applied := list["bundles"].([]any)
	if len(applied) != 1 {
		t.Fatalf("applied bundles: %v", list)
	}
	rec := applied[0].(map[string]any)
	agents := rec["agents"].(map[string]any)
	leadID := agents["lead"].(map[string]any)["id"].(string)
	billingID := agents["billing"].(map[string]any)["id"].(string)
	if rec["version"] != "1.0.0" || leadID == "" || billingID == "" {
		t.Fatalf("record: %v", rec)
	}

	// The lead got the answers, and the billing agent by its id; the billing agent got the
	// tool server and the catalog lets it use it.
	_, lead := e.do(http.MethodGet, "/v1/agents/"+leadID, "acme-admin", nil)
	leadSpec := latestSpec(lead)
	if got := leadSpec["instructions"].(map[string]any)["system"]; got != "Be friendly. Hand billing questions to the billing agent." {
		t.Errorf("lead's instructions: %v", got)
	}
	if got := leadSpec["metadata"].(map[string]any)["name"]; got != "Acme lead" {
		t.Errorf("lead's name: %v", got)
	}
	delegates, _ := leadSpec["tools"].(map[string]any)["builtIn"].(map[string]any)["delegateAgents"].([]any)
	if len(delegates) != 1 || delegates[0] != billingID {
		t.Errorf("lead's delegates: %v, want %s", delegates, billingID)
	}
	_, billing := e.do(http.MethodGet, "/v1/agents/"+billingID, "acme-admin", nil)
	servers, _ := latestSpec(billing)["tools"].(map[string]any)["mcpServers"].([]any)
	if len(servers) != 1 || servers[0].(map[string]any)["name"] != "stripe" {
		t.Errorf("billing's tool servers: %v", servers)
	}
	_, catalog := e.do(http.MethodGet, "/v1/mcp-servers", "acme-admin", nil)
	srv := catalog["servers"].([]any)[0].(map[string]any)
	if allowed, _ := srv["allowedAgentIds"].([]any); srv["accessMode"] != "all" && (len(allowed) != 1 || allowed[0] != billingID) {
		t.Errorf("catalog access: %v", srv)
	}
	_, scheds := e.do(http.MethodGet, "/v1/schedules", "acme-admin", nil)
	if all := scheds["schedules"].([]any); len(all) != 1 || all[0].(map[string]any)["prompt"] != "Sum up yesterday for Acme." || all[0].(map[string]any)["agentId"] != leadID {
		t.Errorf("schedules: %v", scheds)
	}

	// The same bundle again changes nothing, and a developer may do that.
	resp, out = apply("acme-dev", v1, answers, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second apply: %d %v", resp.StatusCode, out)
	}
	for part, action := range stepsOf(t, out) {
		if action != "unchanged" {
			t.Errorf("second apply: %s is %q, want unchanged", part, action)
		}
	}

	// Someone edits the lead by hand; then a new version of the bundle changes it too.
	edited := agentBodyWith("Acme lead", "Edited by hand.")
	if resp, out := e.do(http.MethodPut, "/v1/agents/"+leadID, "acme-dev", edited); resp.StatusCode != http.StatusOK {
		t.Fatalf("editing the lead: %d %v", resp.StatusCode, out)
	}
	v2 := bundleBody("1.1.0", "Be {{tone}} and brief.")
	resp, out = apply("acme-dev", v2, answers, true)
	if resp.StatusCode != http.StatusOK || out["previous"] != "1.0.0" {
		t.Fatalf("upgrade dry run: %d %v", resp.StatusCode, out)
	}
	steps = stepsOf(t, out)
	if steps["agent/lead"] != "update" || steps["agent/billing"] != "unchanged" || steps["schedule/daily"] != "unchanged" || steps["toolServer/stripe"] != "unchanged" {
		t.Errorf("upgrade steps: %v", steps)
	}
	for _, raw := range out["steps"].([]any) {
		s := raw.(map[string]any)
		if s["name"] != "lead" {
			continue
		}
		if !strings.Contains(s["detail"].(string), "changed after the bundle") {
			t.Errorf("the upgrade doesn't say the lead was edited: %v", s)
		}
		if changes, _ := s["changes"].([]any); len(changes) != 1 || changes[0] != "instructions.system" {
			t.Errorf("the upgrade's changes to the lead: %v", s["changes"])
		}
	}
	resp, out = apply("acme-dev", v2, answers, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upgrade: %d %v", resp.StatusCode, out)
	}
	_, lead = e.do(http.MethodGet, "/v1/agents/"+leadID, "acme-admin", nil)
	if got := latestSpec(lead)["instructions"].(map[string]any)["system"]; got != "Be friendly and brief." {
		t.Errorf("lead after the upgrade: %v", got)
	}
	_, all := e.do(http.MethodGet, "/v1/agents", "acme-admin", nil)
	if n := len(all["agents"].([]any)); n != 2 {
		t.Errorf("%d agents after the upgrade, want 2", n)
	}

	// Another workspace sees none of it, and its own apply makes its own agents.
	if _, list := e.do(http.MethodGet, "/v1/bundles", "globex-admin", nil); len(list["bundles"].([]any)) != 0 {
		t.Errorf("globex sees acme's bundles: %v", list)
	}
}

func TestApplyBundleRefusals(t *testing.T) {
	e := tenantEnv(t)
	apply := func(key string, body map[string]any) (*http.Response, map[string]any) {
		return e.do(http.MethodPost, "/v1/bundles/apply", key, map[string]any{"bundle": body, "answers": map[string]string{"company": "Acme"}})
	}
	if resp, _ := e.do(http.MethodPost, "/v1/bundles/apply", "", map[string]any{}); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no credentials: %d", resp.StatusCode)
	}
	bad := bundleBody("1.0.0", "x")
	bad["agents"].([]map[string]any)[0]["delegates"] = []string{"nobody"}
	if resp, out := apply("acme-admin", bad); resp.StatusCode != http.StatusBadRequest || !strings.Contains(out["error"].(string), "nobody") {
		t.Errorf("unknown delegate: %d %v", resp.StatusCode, out)
	}
	bad = bundleBody("1.0.0", "Tell {{nobody}}.")
	if resp, out := apply("acme-admin", bad); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown blank: %d %v", resp.StatusCode, out)
	}

	// An agent the single call would refuse stops the whole bundle, in a dry run too.
	bad = bundleBody("1.0.0", "x")
	bad["agents"].([]map[string]any)[1]["spec"].(map[string]any)["runtime"] = map[string]any{"harness": "no-such-harness", "model": "m"}
	if resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": bad, "answers": map[string]string{"company": "Acme"}, "dryRun": true}); resp.StatusCode != http.StatusBadRequest || !strings.Contains(out["error"].(string), "agent billing") {
		t.Errorf("a bad agent in a dry run: %d %v", resp.StatusCode, out)
	}
	bad = bundleBody("1.0.0", "x")
	bad["schedules"].([]map[string]any)[0]["cron"] = "every day"
	if resp, out := apply("acme-admin", bad); resp.StatusCode != http.StatusBadRequest || !strings.Contains(out["error"].(string), "schedule daily") {
		t.Errorf("a bad schedule: %d %v", resp.StatusCode, out)
	}
	// An agent without a harness and model takes the ones given beside the bundle.
	bare := bundleBody("1.0.0", "x")
	delete(bare["agents"].([]map[string]any)[0]["spec"].(map[string]any), "runtime")
	if resp, out := apply("acme-admin", bare); resp.StatusCode != http.StatusBadRequest || !strings.Contains(out["error"].(string), "harness and model") {
		t.Errorf("no runtime: %d %v", resp.StatusCode, out)
	}
	if resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": bare, "answers": map[string]string{"company": "Acme"}, "dryRun": true,
		"runtime": map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6"}}); resp.StatusCode != http.StatusOK {
		t.Errorf("runtime beside the bundle: %d %v", resp.StatusCode, out)
	}
	if _, list := e.do(http.MethodGet, "/v1/agents", "acme-admin", nil); len(list["agents"].([]any)) != 0 {
		t.Errorf("a refused apply made agents: %v", list)
	}

	// A tool server of that name at another address stops the apply before it makes anything.
	if resp, out := e.do(http.MethodPost, "/v1/mcp-servers", "acme-admin", map[string]any{"name": "stripe", "url": "https://tools.example.com/mcp", "auth": map[string]any{"type": "none"}}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("adding a server: %d %v", resp.StatusCode, out)
	}
	if resp, out := apply("acme-admin", bundleBody("1.0.0", "x")); resp.StatusCode != http.StatusBadRequest || !strings.Contains(out["error"].(string), "another address") {
		t.Errorf("name taken: %d %v", resp.StatusCode, out)
	}
	if _, list := e.do(http.MethodGet, "/v1/agents", "acme-admin", nil); len(list["agents"].([]any)) != 0 {
		t.Errorf("the refused apply made agents: %v", list)
	}
}
