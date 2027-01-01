package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

// Each template that comes with yaaf applies to a workspace as it is.
func TestApplyBundleTemplates(t *testing.T) {
	e := tenantEnv(t)
	resp, out := e.do(http.MethodGet, "/v1/bundle-templates", "acme-dev", nil)
	templates, _ := out["templates"].([]any)
	if resp.StatusCode != http.StatusOK || len(templates) != 8 {
		t.Fatalf("templates: %d %v", resp.StatusCode, out)
	}
	runtime := map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6"}
	agents := 0
	for _, raw := range templates {
		b := raw.(map[string]any)
		if b["name"] == "software-factory" {
			continue // needs a GitHub App: TestApplySoftwareFactoryTemplate
		}
		answers := map[string]string{}
		for _, q := range b["questions"].([]any) {
			q := q.(map[string]any)
			if q["required"] == true {
				answers[q["key"].(string)] = "Acme"
			}
			if strings.HasSuffix(q["key"].(string), "_url") {
				answers[q["key"].(string)] = "https://tools.example.com/mcp"
			}
		}
		resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": b, "answers": answers, "runtime": runtime})
		if resp.StatusCode != http.StatusOK || out["applied"] != true {
			t.Fatalf("%s: %d %v", b["name"], resp.StatusCode, out)
		}
		agents += len(b["agents"].([]any))
		// The same template again changes nothing.
		_, again := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": b, "answers": answers, "runtime": runtime})
		for part, action := range stepsOf(t, again) {
			if action != "unchanged" {
				t.Errorf("%s again: %s is %q", b["name"], part, action)
			}
		}
	}
	if _, list := e.do(http.MethodGet, "/v1/agents", "acme-admin", nil); len(list["agents"].([]any)) != agents {
		t.Errorf("%d agents, want %d", len(list["agents"].([]any)), agents)
	}
	// The reporter's schedule and the IT desk's weekly review are there and switched off.
	_, scheds := e.do(http.MethodGet, "/v1/schedules", "acme-admin", nil)
	crons := []string{}
	for _, raw := range scheds["schedules"].([]any) {
		if sc := raw.(map[string]any); sc["enabled"] == false {
			crons = append(crons, sc["cronExpr"].(string))
		}
	}
	if slices.Sort(crons); !slices.Equal(crons, []string{"0 8 * * 1", "0 9 * * 1"}) || len(scheds["schedules"].([]any)) != 2 {
		t.Errorf("schedules: %v", scheds)
	}
	// GitHub, Linear and Stripe from the list of known servers, and the desks' own five.
	if _, catalog := e.do(http.MethodGet, "/v1/mcp-servers", "acme-admin", nil); len(catalog["servers"].([]any)) != 8 {
		t.Errorf("catalog: %v", catalog)
	}
	// Each desk's first agent hands over to its three others, and the team answers the
	// approvals of all sixteen.
	_, list := e.do(http.MethodGet, "/v1/agents", "acme-admin", nil)
	desk := 0
	for _, raw := range list["agents"].([]any) {
		sp := latestSpec(raw.(map[string]any))
		name, _ := sp["metadata"].(map[string]any)["name"].(string)
		if !strings.HasPrefix(name, "Acme ") || name == "Acme copilot" || name == "Acme reporter" || name == "Acme assistant" {
			continue
		}
		desk++
		policies, _ := sp["policies"].(map[string]any)
		if approvals, _ := policies["approvals"].(map[string]any); approvals["approvers"] != "staff" {
			t.Errorf("%s: approvals are %v", name, policies["approvals"])
		}
		if name == "Acme front desk" || name == "Acme policy desk" {
			d, _ := sp["tools"].(map[string]any)["builtIn"].(map[string]any)["delegateAgents"].([]any)
			if len(d) != 3 {
				t.Errorf("%s hands over to %v", name, d)
			}
		}
	}
	// The HR desk's trigger for a signed offer and the IT desk's for an alert are there,
	// switched off.
	_, trig := e.do(http.MethodGet, "/v1/triggers", "acme-admin", nil)
	if all, _ := trig["triggers"].([]any); len(all) != 2 || all[0].(map[string]any)["enabled"] != false || all[1].(map[string]any)["enabled"] != false {
		t.Errorf("triggers: %v", trig)
	}
	if desk != 16 {
		t.Errorf("%d agents of the four desks, want 16", desk)
	}
}

// The setup assistant's agent is made once for a workspace, moves to another model when
// asked, and has only in-app actions for tools.
func TestSetupAssistantAgent(t *testing.T) {
	e := tenantEnv(t)
	body := map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6"}
	if resp, _ := e.do(http.MethodPost, "/v1/setup-assistant", "", body); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no credentials: %d", resp.StatusCode)
	}
	resp, out := e.do(http.MethodPost, "/v1/setup-assistant", "acme-dev", body)
	if resp.StatusCode != http.StatusOK || out["agentId"] == "" || out["version"] != float64(1) {
		t.Fatalf("first call: %d %v", resp.StatusCode, out)
	}
	id := out["agentId"].(string)
	if _, again := e.do(http.MethodPost, "/v1/setup-assistant", "acme-admin", body); again["agentId"] != id || again["version"] != float64(1) {
		t.Fatalf("second call: %v", again)
	}
	body["model"] = "claude-opus-4-6"
	if _, moved := e.do(http.MethodPost, "/v1/setup-assistant", "acme-dev", body); moved["agentId"] != id || moved["version"] != float64(2) {
		t.Fatalf("another model: %v", moved)
	}
	_, rec := e.do(http.MethodGet, "/v1/agents/"+id, "acme-dev", nil)
	sp := latestSpec(rec)
	tools := sp["tools"].(map[string]any)
	if actions, _ := tools["appActions"].([]any); len(actions) != 5 || tools["mcpServers"] != nil {
		t.Errorf("tools: %v", tools)
	}
	if sp["runtime"].(map[string]any)["model"] != "claude-opus-4-6" {
		t.Errorf("runtime: %v", sp["runtime"])
	}
	// Another workspace gets its own.
	if _, other := e.do(http.MethodPost, "/v1/setup-assistant", "globex-dev", body); other["agentId"] == id || other["agentId"] == nil {
		t.Fatalf("globex: %v", other)
	}
	if resp, out := e.do(http.MethodPost, "/v1/setup-assistant", "acme-dev", map[string]any{"harness": "nope", "model": "m"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a harness that doesn't exist: %d %v", resp.StatusCode, out)
	}
}

// What the review of the first version found: each case is an upgrade or a dry run that
// used to say one thing and do another.
func TestApplyBundleUpgradeEdges(t *testing.T) {
	e := tenantEnv(t)
	answers := map[string]string{"company": "Acme"}
	apply := func(body map[string]any, dry bool) (*http.Response, map[string]any) {
		return e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body, "answers": answers, "dryRun": dry})
	}
	schedules := func() []any {
		_, out := e.do(http.MethodGet, "/v1/schedules", "acme-admin", nil)
		list, _ := out["schedules"].([]any)
		return list
	}
	v1 := bundleBody("1.0.0", "Be kind.")
	resp, first := apply(v1, false)
	if got := stepsOf(t, first); resp.StatusCode != http.StatusOK || got["access/billing uses stripe"] != "create" || got["evals/1 sets"] != "create" {
		t.Fatalf("first apply: %d %v", resp.StatusCode, first)
	}
	// Applying the same again finds nothing left to do, access included.
	_, again := apply(v1, true)
	for what, action := range stepsOf(t, again) {
		if action != "unchanged" {
			t.Errorf("second apply: %s is %s", what, action)
		}
	}

	// A cron the workspace may not have is refused by the dry run and by the apply, and
	// the schedule that was there stays.
	fast := bundleBody("1.1.0", "Be kind.")
	fast["schedules"].([]map[string]any)[0]["cron"] = "*/5 * * * *"
	for _, dry := range []bool{true, false} {
		if resp, out := apply(fast, dry); resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "every 15 minutes") {
			t.Errorf("too frequent, dry %v: %d %v", dry, resp.StatusCode, out)
		}
	}
	if list := schedules(); len(list) != 1 || list[0].(map[string]any)["cronExpr"] != "0 9 * * *" {
		t.Fatalf("the schedule after a refused change: %v", list)
	}

	// A new agent that an existing one hands work to: the dry run shows the existing
	// one as an update, as the apply then does.
	more := bundleBody("1.2.0", "Be kind.")
	agents := more["agents"].([]map[string]any)
	more["agents"] = append(agents, map[string]any{"name": "refunds", "spec": agentBodyWith("{{company}} refunds", "Handle refunds.")})
	more["agents"].([]map[string]any)[0]["delegates"] = []string{"billing", "refunds"}
	_, plan := apply(more, true)
	if got := stepsOf(t, plan); got["agent/refunds"] != "create" || got["agent/lead"] != "update" || got["agent/billing"] != "unchanged" {
		t.Errorf("plan with a new delegate: %v", got)
	}
	resp, done := apply(more, false)
	if got := stepsOf(t, done); resp.StatusCode != http.StatusOK || got["agent/lead"] != "update" {
		t.Errorf("apply with a new delegate: %d %v", resp.StatusCode, got)
	}

	// Changed eval cases are a step, so that an apply without a new version isn't
	// taken for nothing to do.
	more["evals"].([]map[string]any)[0]["cases"] = []map[string]any{{"input": "hi"}, {"input": "hello"}}
	_, plan = apply(more, true)
	if got := stepsOf(t, plan); got["evals/1 sets"] != "update" {
		t.Errorf("changed evals: %v", got)
	}

	// Switching a schedule off in a new version leaves it as the workspace has it, and says so.
	off := false
	more["schedules"].([]map[string]any)[0]["enabled"] = off
	_, plan = apply(more, true)
	said := false
	for _, raw := range plan["steps"].([]any) {
		if st := raw.(map[string]any); st["kind"] == "schedule" {
			said = st["action"] == "unchanged" && strings.Contains(fmt.Sprint(st["detail"]), "stays switched on; a bundle doesn't change this")
		}
	}
	if !said {
		t.Errorf("a changed enabled: %v", plan["steps"])
	}
}

// A new tool server gets the catalog's checks before anything is made.
func TestApplyBundleChecksNewToolServers(t *testing.T) {
	e := tenantEnv(t)
	apply := func(servers []map[string]any, dry bool) (*http.Response, map[string]any) {
		body := bundleBody("1.0.0", "Be kind.")
		body["toolServers"] = append([]map[string]any{{"name": "stripe", "gallery": "stripe"}}, servers...)
		return e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body, "answers": map[string]string{"company": "Acme"}, "dryRun": dry})
	}
	for name, server := range map[string]map[string]any{
		"private address": {"name": "crm", "url": "http://10.0.0.8/mcp"},
		"unknown sign-in": {"name": "crm", "url": "https://crm.example.com/mcp", "auth": map[string]any{"type": "magic"}},
		"no provider":     {"name": "crm", "url": "https://crm.example.com/mcp", "auth": map[string]any{"type": "workspace-oauth"}},
	} {
		for _, dry := range []bool{true, false} {
			if resp, out := apply([]map[string]any{server}, dry); resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "tool server crm") {
				t.Errorf("%s, dry %v: %d %v", name, dry, resp.StatusCode, out)
			}
		}
	}
	// The refused server came second: the first was not made.
	if _, out := e.do(http.MethodGet, "/v1/mcp-servers", "acme-admin", nil); len(out["servers"].([]any)) != 0 {
		t.Errorf("a refused apply left tool servers behind: %v", out["servers"])
	}
	// A name that differs only in case from one in the catalog is that server.
	if resp, out := e.do(http.MethodPost, "/v1/mcp-servers", "acme-admin", map[string]any{"name": "CRM", "url": "https://crm.example.com/mcp"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("add a server: %d %v", resp.StatusCode, out)
	}
	resp, out := apply([]map[string]any{{"name": "crm", "url": "https://crm.example.com/mcp"}}, true)
	if got := stepsOf(t, out); resp.StatusCode != http.StatusOK || got["toolServer/crm"] != "unchanged" {
		t.Errorf("same server in another case: %d %v", resp.StatusCode, out)
	}
	resp, out = apply([]map[string]any{{"name": "crm", "url": "https://other.example.com/mcp"}}, true)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "another address") {
		t.Errorf("same name in another case, other address: %d %v", resp.StatusCode, out)
	}
}

// The limit on the number of schedules, at upgrades.
func TestApplyBundleScheduleLimit(t *testing.T) {
	e := tenantEnv(t)
	e.srv.MaxSchedulesPerWorkspace = 2
	answers := map[string]string{"company": "Acme"}
	apply := func(body map[string]any, dry bool) (*http.Response, map[string]any) {
		return e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body, "answers": answers, "dryRun": dry})
	}
	schedules := func() []map[string]any {
		_, out := e.do(http.MethodGet, "/v1/schedules", "acme-admin", nil)
		var list []map[string]any
		for _, raw := range out["schedules"].([]any) {
			list = append(list, raw.(map[string]any))
		}
		return list
	}
	version := func() (string, bool) {
		_, out := e.do(http.MethodGet, "/v1/bundles", "acme-admin", nil)
		rec := out["bundles"].([]any)[0].(map[string]any)
		incomplete, _ := rec["incomplete"].(bool)
		return rec["version"].(string), incomplete
	}
	_, first := apply(bundleBody("1.0.0", "Be kind."), false)
	var leadID string
	for _, raw := range first["steps"].([]any) {
		if st := raw.(map[string]any); st["kind"] == "agent" && st["name"] == "lead" {
			leadID = st["id"].(string)
		}
	}
	own := func(name string) {
		if resp, out := e.do(http.MethodPost, "/v1/schedules", "acme-admin", map[string]any{"agentId": leadID, "name": name, "cronExpr": "0 8 * * *", "prompt": "hello"}); resp.StatusCode != http.StatusCreated {
			t.Fatalf("own schedule: %d %v", resp.StatusCode, out)
		}
	}
	own("mine")

	// The workspace is full. A version that changes the bundle's schedule replaces it,
	// which adds none.
	v11 := bundleBody("1.1.0", "Be kind.")
	v11["schedules"].([]map[string]any)[0]["prompt"] = "Sum up the week for {{company}}."
	for _, dry := range []bool{true, false} {
		if resp, out := apply(v11, dry); resp.StatusCode != http.StatusOK || stepsOf(t, out)["schedule/daily"] != "update" {
			t.Fatalf("a replacement in a full workspace, dry %v: %d %v", dry, resp.StatusCode, out)
		}
	}
	list := schedules()
	if len(list) != 2 {
		t.Fatalf("schedules after the replacement: %v", list)
	}
	// It also works when the workspace is over a limit that was lowered since.
	e.srv.MaxSchedulesPerWorkspace = 1
	v12 := bundleBody("1.2.0", "Be kind.")
	v12["schedules"].([]map[string]any)[0]["prompt"] = "Sum up the month for {{company}}."
	if resp, out := apply(v12, false); resp.StatusCode != http.StatusOK {
		t.Fatalf("a replacement over the limit: %d %v", resp.StatusCode, out)
	}
	found := false
	for _, sc := range schedules() {
		found = found || sc["prompt"] == "Sum up the month for Acme."
	}
	if !found || len(schedules()) != 2 {
		t.Fatalf("schedules after the second replacement: %v", schedules())
	}
	e.srv.MaxSchedulesPerWorkspace = 2

	// Someone deletes the bundle's schedule and fills the workspace. Making it again
	// would be one too many: the dry run and the apply both say so, nothing changes,
	// and the record keeps its version.
	for _, sc := range schedules() {
		if sc["name"] == "daily" {
			e.do(http.MethodDelete, "/v1/schedules/"+sc["id"].(string), "acme-admin", nil)
		}
	}
	own("mine too")
	v13 := bundleBody("1.3.0", "Be kinder.")
	for _, dry := range []bool{true, false} {
		if resp, out := apply(v13, dry); resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "adds 1 schedules") {
			t.Fatalf("a deleted schedule in a full workspace, dry %v: %d %v", dry, resp.StatusCode, out)
		}
	}
	if v, incomplete := version(); v != "1.2.0" || incomplete {
		t.Errorf("the record after a refused apply: %s, incomplete %v", v, incomplete)
	}
}

// An apply that stops halfway keeps the version that was complete, and says so. The
// checks before an apply leave few ways to stop halfway, so this writes the record as
// such an apply would.
func TestApplyBundleStoppedHalfway(t *testing.T) {
	e := tenantEnv(t)
	if resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": bundleBody("1.0.0", "Be kind."), "answers": map[string]string{"company": "Acme"}}); resp.StatusCode != http.StatusOK {
		t.Fatalf("first apply: %d %v", resp.StatusCode, out)
	}
	prev, _, err := e.srv.Governance.AppliedBundle("acme", "support-desk")
	if err != nil {
		t.Fatal(err)
	}
	a := &bundleApply{
		s: e.srv, tenant: "acme", prev: prev, incomplete: true,
		p:         enterprise.Principal{TenantID: "acme", Subject: "admin@acme.io"},
		b:         enterprise.Bundle{Name: "support-desk", Version: "2.0.0", Title: "New title"},
		agents:    map[string]enterprise.AppliedAgent{"lead": {ID: prev.Agents["lead"].ID, Version: 2, SpecHash: "new"}},
		schedules: map[string]string{},
	}
	if err := a.record(map[string]string{"company": "Other"}); err != nil {
		t.Fatal(err)
	}
	_, list := e.do(http.MethodGet, "/v1/bundles", "acme-admin", nil)
	rec := list["bundles"].([]any)[0].(map[string]any)
	// The version is the last that finished; the answers are those of the apply that
	// stopped, because the agents it reached were written with them.
	if rec["version"] != "1.0.0" || rec["attempted"] != "2.0.0" || rec["incomplete"] != true || rec["title"] != "Support desk" || rec["answers"].(map[string]any)["company"] != "Other" {
		t.Errorf("the record after an apply that stopped: %v", rec)
	}
	agents := rec["agents"].(map[string]any)
	if agents["lead"].(map[string]any)["specHash"] != "new" || agents["billing"] == nil {
		t.Errorf("what the stopped apply made isn't kept: %v", agents)
	}
	// The next apply says so, and clears the mark when it finishes.
	resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": bundleBody("2.0.0", "Be kind."), "answers": map[string]string{"company": "Acme"}})
	if resp.StatusCode != http.StatusOK || out["incomplete"] != true || out["attempted"] != "2.0.0" || out["previous"] != "1.0.0" {
		t.Fatalf("next apply: %d %v", resp.StatusCode, out)
	}
	_, list = e.do(http.MethodGet, "/v1/bundles", "acme-admin", nil)
	if rec := list["bundles"].([]any)[0].(map[string]any); rec["version"] != "2.0.0" || rec["incomplete"] != nil {
		t.Errorf("the record after the next apply: %v %v", rec["version"], rec["incomplete"])
	}
}

// A bundle's agents are checked in the caller's workspace, whatever the bundle says.
func TestApplyBundleChecksInItsOwnWorkspace(t *testing.T) {
	e := tenantEnv(t)
	if resp, out := e.do(http.MethodPost, environmentsPath, "acme-admin", map[string]any{"name": "acme-env", "image": "python:3.12-slim"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("acme's environment: %d %v", resp.StatusCode, out)
	}
	if resp, out := e.do(http.MethodPost, environmentsPath, "globex-admin", map[string]any{"name": "globex-env", "image": "python:3.12-slim"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("globex's environment: %d %v", resp.StatusCode, out)
	}
	bundle := func(environment string, labels map[string]string) map[string]any {
		sp := agentIn("Worker", environment)
		sp["instructions"] = map[string]any{"system": "Work."}
		if labels != nil {
			sp["metadata"].(map[string]any)["labels"] = labels
		}
		return map[string]any{"name": "workers", "version": "1.0.0", "agents": []map[string]any{{"name": "worker", "spec": sp}}}
	}
	apply := func(body map[string]any, dry bool) (*http.Response, map[string]any) {
		return e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body, "dryRun": dry})
	}
	// Another workspace's environment is not found, also when the bundle claims to be
	// of that workspace.
	for _, labels := range []map[string]string{nil, {"tenantId": "globex"}} {
		if resp, out := apply(bundle("globex-env", labels), true); resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "not found") {
			t.Errorf("globex's environment from acme, labels %v: %d %v", labels, resp.StatusCode, out)
		}
	}
	// Its own is found, in the dry run and the apply.
	for _, dry := range []bool{true, false} {
		if resp, out := apply(bundle("acme-env", nil), dry); resp.StatusCode != http.StatusOK {
			t.Fatalf("acme's own environment, dry %v: %d %v", dry, resp.StatusCode, out)
		}
	}
}

// refusingDeletes is a store that can refuse to delete schedules.
type refusingDeletes struct {
	enterprise.Persistence
	refuse atomic.Bool
	// refuseSaves refuses to save schedules, refuseRecords to save bundle records, and
	// refuseLastRecord only the record of an apply that finished.
	refuseSaves, refuseRecords, refuseLastRecord atomic.Bool
	// With limitRecords, recordsLeft bundle records are saved and the rest refused.
	limitRecords atomic.Bool
	recordsLeft  atomic.Int32
}

func (p *refusingDeletes) SaveState(kind, id string, data []byte) error {
	if (kind == jobs.StateSchedule && p.refuseSaves.Load()) || (kind == enterprise.StateBundle && p.refuseRecords.Load()) {
		return errors.New("the store is away")
	}
	if kind == enterprise.StateBundle && p.limitRecords.Load() && p.recordsLeft.Add(-1) < 0 {
		return errors.New("the store went away")
	}
	if kind == enterprise.StateBundle && p.refuseLastRecord.Load() && !strings.Contains(string(data), `"incomplete":true`) {
		return errors.New("the store went away")
	}
	return p.Persistence.SaveState(kind, id, data)
}

func (p *refusingDeletes) DeleteState(kind, id string) error {
	if kind == jobs.StateSchedule && p.refuse.Load() {
		return errors.New("the store is away")
	}
	return p.Persistence.DeleteState(kind, id)
}

func storedSchedules(t *testing.T, p enterprise.Persistence) []jobs.Schedule {
	t.Helper()
	all, err := p.ListState(jobs.StateSchedule)
	if err != nil {
		t.Fatal(err)
	}
	var list []jobs.Schedule
	for _, raw := range all {
		var sc jobs.Schedule
		if err := json.Unmarshal(raw, &sc); err != nil {
			t.Fatal(err)
		}
		list = append(list, sc)
	}
	return list
}

// Two instances share the store but each has its own copy of the schedules. An apply on
// the second, before its next tick, must see the schedule the first one made.
func TestApplyBundleOnAnotherInstance(t *testing.T) {
	e := tenantEnv(t)
	p := enterprise.NewMemoryPersistence()
	e.persistIn(p)
	if err := e.srv.Scheduler.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	other := jobs.NewScheduler(func(jobs.Schedule) (string, error) { return "", nil })
	if err := other.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"bundle": bundleBody("1.0.0", "Be kind."), "answers": map[string]string{"company": "Acme"}}
	if resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", body); resp.StatusCode != http.StatusOK {
		t.Fatalf("first apply: %d %v", resp.StatusCode, out)
	}
	e.srv.Scheduler = other // the second instance: it has not ticked since
	resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", body)
	if got := stepsOf(t, out); resp.StatusCode != http.StatusOK || got["schedule/daily"] != "unchanged" {
		t.Errorf("the same bundle on the other instance: %d %v", resp.StatusCode, got)
	}
	if list := storedSchedules(t, p); len(list) != 1 {
		t.Errorf("the store holds %d schedules: %v", len(list), list)
	}
}

// The same for the catalog of tool servers: an instance whose copy is old must not add
// a server that another instance added a moment ago.
func TestApplyBundleSeesAnotherInstancesToolServers(t *testing.T) {
	p := enterprise.NewMemoryPersistence()
	a, b := tenantEnv(t), tenantEnv(t)
	a.persistIn(p)
	b.persistIn(p)
	// The first instance adds the server the bundle names. The second has not read
	// the store since.
	if resp, out := a.do(http.MethodPost, "/v1/mcp-servers", "acme-admin", map[string]any{"name": "crm", "url": "https://crm.example.com/mcp"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("add a server: %d %v", resp.StatusCode, out)
	}
	body := map[string]any{"name": "desk", "version": "1.0.0",
		"toolServers": []map[string]any{{"name": "crm", "url": "https://crm.example.com/mcp"}},
		"agents":      []map[string]any{{"name": "helper", "spec": agentBodyWith("Helper", "Help."), "toolServers": []string{"crm"}}}}
	resp, out := b.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body})
	if got := stepsOf(t, out); resp.StatusCode != http.StatusOK || got["toolServer/crm"] != "unchanged" {
		t.Fatalf("the apply on the other instance: %d %v", resp.StatusCode, out)
	}
	all, err := p.ListState(enterprise.StateMCPServer)
	if err != nil || len(all) != 1 {
		t.Errorf("the store holds %d tool servers (%v)", len(all), err)
	}
}

// A changed schedule whose save fails leaves the old one in place.
func TestApplyBundleKeepsTheScheduleWhenTheNewOneIsNotSaved(t *testing.T) {
	e := tenantEnv(t)
	p := &refusingDeletes{Persistence: enterprise.NewMemoryPersistence()}
	e.persistIn(p)
	if err := e.srv.Scheduler.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	apply := func(body map[string]any) (*http.Response, map[string]any) {
		return e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body, "answers": map[string]string{"company": "Acme"}})
	}
	if resp, out := apply(bundleBody("1.0.0", "Be kind.")); resp.StatusCode != http.StatusOK {
		t.Fatalf("first apply: %d %v", resp.StatusCode, out)
	}
	oldID := storedSchedules(t, p)[0].ID
	v2 := bundleBody("1.1.0", "Be kind.")
	v2["schedules"].([]map[string]any)[0]["prompt"] = "Sum up the week for {{company}}."
	p.refuseSaves.Store(true)
	if resp, out := apply(v2); resp.StatusCode == http.StatusOK {
		t.Fatalf("an apply whose schedule can't be saved: %d %v", resp.StatusCode, out)
	}
	if list := storedSchedules(t, p); len(list) != 1 || list[0].ID != oldID {
		t.Fatalf("schedules after it: %v", list)
	}
	p.refuseSaves.Store(false)

	// A store that can't save the record stops the apply before it makes anything.
	p.refuseRecords.Store(true)
	v3 := bundleBody("1.2.0", "Be kinder.")
	resp, out := apply(v3)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("an apply whose record can't be saved: %d %v", resp.StatusCode, out)
	}
	p.refuseRecords.Store(false)
	_, plan := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": v3, "answers": map[string]string{"company": "Acme"}, "dryRun": true})
	if got := stepsOf(t, plan); got["agent/lead"] != "update" {
		t.Errorf("the agent was changed although the record could not be saved: %v", got)
	}
}

// Every step works and only the last save of the record fails: the answer names what
// was made, and the next apply goes on from it instead of making it all again.
func TestApplyBundleWhenTheLastSaveFails(t *testing.T) {
	e := tenantEnv(t)
	p := &refusingDeletes{Persistence: enterprise.NewMemoryPersistence()}
	e.persistIn(p)
	if err := e.srv.Scheduler.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"bundle": bundleBody("1.0.0", "Be kind."), "answers": map[string]string{"company": "Acme"}}
	p.refuseLastRecord.Store(true)
	resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", body)
	// Everything it made was recorded as it went, so the answer asks for nothing but
	// another apply, and names nothing to delete.
	if resp.StatusCode != http.StatusInternalServerError || out["made"] != nil || len(out["steps"].([]any)) == 0 || !strings.Contains(fmt.Sprint(out["error"]), "apply again to finish") {
		t.Fatalf("an apply whose last save fails: %d %v", resp.StatusCode, out)
	}
	p.refuseLastRecord.Store(false)
	resp, out = e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", body)
	if resp.StatusCode != http.StatusOK || out["incomplete"] != true {
		t.Fatalf("the next apply: %d %v", resp.StatusCode, out)
	}
	// The eval cases go with the record of an apply that finished, so they are new.
	for what, action := range stepsOf(t, out) {
		if action != "unchanged" && !strings.HasPrefix(what, "evals/") {
			t.Errorf("the next apply: %s is %s", what, action)
		}
	}
	_, agents := e.do(http.MethodGet, "/v1/agents", "acme-admin", nil)
	if n := len(agents["agents"].([]any)); n != 2 {
		t.Errorf("%d agents after both applies", n)
	}
	if n := len(storedSchedules(t, p)); n != 1 {
		t.Errorf("%d schedules after both applies", n)
	}
}

// An apply that is refused before it makes anything leaves no record behind.
func TestApplyBundleRefusedLeavesNoRecord(t *testing.T) {
	e := tenantEnv(t)
	// A developer can't add the tool server, which is found out after the checks.
	resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-dev", map[string]any{"bundle": bundleBody("1.0.0", "Be kind."), "answers": map[string]string{"company": "Acme"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a developer adding a tool server: %d %v", resp.StatusCode, out)
	}
	if _, list := e.do(http.MethodGet, "/v1/bundles", "acme-admin", nil); len(list["bundles"].([]any)) != 0 {
		t.Errorf("a refused apply left a record: %v", list)
	}
}

// Two names that become one once the answers are in are refused.
func TestApplyBundleNamesThatBecomeOne(t *testing.T) {
	e := tenantEnv(t)
	body := bundleBody("1.0.0", "Be kind.")
	body["schedules"] = []map[string]any{
		{"name": "for {{company}}", "agent": "lead", "cron": "0 9 * * *", "prompt": "One."},
		{"name": "for {{tone}}", "agent": "lead", "cron": "0 10 * * *", "prompt": "Two."},
	}
	resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body, "answers": map[string]string{"company": "x", "tone": "x"}, "dryRun": true})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "with the answers filled in") {
		t.Errorf("two schedules of one name: %d %v", resp.StatusCode, out)
	}
}

// A replaced schedule that could not be deleted is deleted by the next apply.
func TestApplyBundleDeletesWhatItCouldNot(t *testing.T) {
	e := tenantEnv(t)
	p := &refusingDeletes{Persistence: enterprise.NewMemoryPersistence()}
	e.persistIn(p)
	if err := e.srv.Scheduler.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	apply := func(body map[string]any, dry bool) (*http.Response, map[string]any) {
		return e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body, "answers": map[string]string{"company": "Acme"}, "dryRun": dry})
	}
	if resp, out := apply(bundleBody("1.0.0", "Be kind."), false); resp.StatusCode != http.StatusOK {
		t.Fatalf("first apply: %d %v", resp.StatusCode, out)
	}
	oldID := storedSchedules(t, p)[0].ID
	v2 := bundleBody("1.1.0", "Be kind.")
	v2["schedules"].([]map[string]any)[0]["prompt"] = "Sum up the week for {{company}}."
	p.refuse.Store(true)
	resp, out := apply(v2, false)
	if resp.StatusCode == http.StatusOK || !strings.Contains(fmt.Sprint(out["error"]), oldID) {
		t.Fatalf("an apply that can't delete: %d %v", resp.StatusCode, out)
	}
	if n := len(storedSchedules(t, p)); n != 2 {
		t.Fatalf("%d schedules while the old one can't be deleted", n)
	}
	p.refuse.Store(false)
	// The leftover doesn't count against the limit: the apply deletes it first.
	e.srv.MaxSchedulesPerWorkspace = 2
	v2["schedules"] = append(v2["schedules"].([]map[string]any), map[string]any{"name": "weekly", "agent": "lead", "cron": "0 9 * * 1", "prompt": "Sum up the week."})
	// The plan shows the delete, and the apply does it.
	_, plan := apply(v2, true)
	if plan["incomplete"] != true || stepsOf(t, plan)["schedule/daily (replaced)"] != "delete" {
		t.Errorf("the plan after it: %v", plan)
	}
	if resp, out := apply(v2, false); resp.StatusCode != http.StatusOK {
		t.Fatalf("the next apply: %d %v", resp.StatusCode, out)
	}
	list := storedSchedules(t, p)
	if len(list) != 2 || slices.ContainsFunc(list, func(sc jobs.Schedule) bool { return sc.ID == oldID }) {
		t.Errorf("schedules after the next apply: %v", list)
	}
	_, plan = apply(v2, true)
	for what, action := range stepsOf(t, plan) {
		if action != "unchanged" {
			t.Errorf("after that, %s is %s", what, action)
		}
	}
}

// The store goes away in the middle of an apply: the answer is a server error, and it
// names only what is not on record.
func TestApplyBundleWhenTheStoreGoesAwayHalfway(t *testing.T) {
	e := tenantEnv(t)
	p := &refusingDeletes{Persistence: enterprise.NewMemoryPersistence()}
	e.persistIn(p)
	if err := e.srv.Scheduler.UsePersistence(p); err != nil {
		t.Fatal(err)
	}
	// The record is opened and the first agent recorded. The save after the second fails.
	p.recordsLeft.Store(2)
	p.limitRecords.Store(true)
	resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": bundleBody("1.0.0", "Be kind."), "answers": map[string]string{"company": "Acme"}})
	made, _ := out["made"].(map[string]any)
	if resp.StatusCode != http.StatusInternalServerError || made == nil {
		t.Fatalf("an apply whose store goes away: %d %v", resp.StatusCode, out)
	}
	agents := made["agents"].(map[string]any)
	if len(agents) != 1 {
		t.Fatalf("it should name the one agent that is not on record: %v", agents)
	}
	for _, raw := range agents {
		if id := raw.(map[string]any)["id"].(string); !strings.Contains(fmt.Sprint(out["error"]), id) {
			t.Errorf("the error doesn't name %s: %v", id, out["error"])
		}
	}
}

// An upgrade that is refused before it makes anything leaves the record as it was.
func TestApplyBundleRefusedUpgradeKeepsTheRecord(t *testing.T) {
	e := tenantEnv(t)
	if resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": bundleBody("1.0.0", "Be kind."), "answers": map[string]string{"company": "Acme"}}); resp.StatusCode != http.StatusOK {
		t.Fatalf("first apply: %d %v", resp.StatusCode, out)
	}
	v2 := bundleBody("1.1.0", "Be kind.")
	v2["toolServers"] = append(v2["toolServers"].([]map[string]any), map[string]any{"name": "crm", "url": "https://crm.example.com/mcp"})
	resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-dev", map[string]any{"bundle": v2, "answers": map[string]string{"company": "Wrong"}})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a developer adding a tool server: %d %v", resp.StatusCode, out)
	}
	_, list := e.do(http.MethodGet, "/v1/bundles", "acme-admin", nil)
	rec := list["bundles"].([]any)[0].(map[string]any)
	if rec["version"] != "1.0.0" || rec["incomplete"] != nil || rec["attempted"] != nil || rec["answers"].(map[string]any)["company"] != "Acme" || rec["appliedBy"] != "admin@acme.io" {
		t.Errorf("the record after a refused upgrade: %v", rec)
	}
}

// A name the catalog has at another address is refused before anything is made, also
// when another new server stands before it in the bundle.
func TestApplyBundleNameTakenIsFoundFirst(t *testing.T) {
	e := tenantEnv(t)
	if resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": bundleBody("1.0.0", "Be kind."), "answers": map[string]string{"company": "Acme"}}); resp.StatusCode != http.StatusOK {
		t.Fatalf("first apply: %d %v", resp.StatusCode, out)
	}
	v2 := bundleBody("1.1.0", "Be kind.")
	v2["toolServers"] = []map[string]any{{"name": "crm", "url": "https://crm.example.com/mcp"}, {"name": "stripe", "url": "https://other.example.com/mcp"}}
	resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": v2, "answers": map[string]string{"company": "Wrong"}})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "another address") {
		t.Fatalf("a taken name: %d %v", resp.StatusCode, out)
	}
	if _, servers := e.do(http.MethodGet, "/v1/mcp-servers", "acme-admin", nil); len(servers["servers"].([]any)) != 1 {
		t.Errorf("the refused apply added a tool server: %v", servers["servers"])
	}
	_, list := e.do(http.MethodGet, "/v1/bundles", "acme-admin", nil)
	if rec := list["bundles"].([]any)[0].(map[string]any); rec["incomplete"] != nil || rec["answers"].(map[string]any)["company"] != "Acme" {
		t.Errorf("the record after it: %v", rec)
	}
}

// An updated agent is on record at once, so an apply after a failed last save doesn't
// update it a second time.
func TestApplyBundleRecordsAnUpdateAtOnce(t *testing.T) {
	e := tenantEnv(t)
	p := &refusingDeletes{Persistence: enterprise.NewMemoryPersistence()}
	e.persistIn(p)
	apply := func(body map[string]any) (*http.Response, map[string]any) {
		return e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body, "answers": map[string]string{"company": "Acme"}})
	}
	if resp, out := apply(bundleBody("1.0.0", "Be kind.")); resp.StatusCode != http.StatusOK {
		t.Fatalf("first apply: %d %v", resp.StatusCode, out)
	}
	v2 := bundleBody("1.1.0", "Be kinder.")
	p.refuseLastRecord.Store(true)
	if resp, out := apply(v2); resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("an upgrade whose last save fails: %d %v", resp.StatusCode, out)
	}
	p.refuseLastRecord.Store(false)
	resp, out := apply(v2)
	if got := stepsOf(t, out); resp.StatusCode != http.StatusOK || got["agent/lead"] != "unchanged" {
		t.Errorf("the next apply: %d %v", resp.StatusCode, out)
	}
}

// A plan says what a person agrees to, read from the bundle as it is applied: defaults and
// answers are filled in, keys are matched as the server matches them, and a tool server in
// an agent's own spec is named too.
func TestBundlePlanStatesTheFacts(t *testing.T) {
	e := tenantEnv(t)
	lead := agentBodyWith("lead", "Lead.")
	lead["policies"] = map[string]any{"approvals": map[string]any{}, "defaultAction": "approve", "toolRules": []map[string]any{
		{"pattern": "*", "action": "allow"},
		{"pattern": "orders__refund", "action": "approve"},
		{"pattern": "orders__old_*", "action": "allow", "enabled": false},
	}}
	lead["tools"] = map[string]any{"mcpServers": []map[string]any{{"name": "own", "url": "https://own.example.com/mcp", "auth": map[string]any{"type": "none"}}}}
	body := map[string]any{
		"name": "facts", "version": "1.0.0",
		"questions": []map[string]any{
			{"key": "when", "prompt": "When?", "default": "0 9 * * 1"},
			{"key": "sec", "prompt": "Which secret?", "required": true},
		},
		// The server reads keys without regard to case.
		"toolservers": []map[string]any{
			{"name": "orders", "url": "https://tools.example.com/mcp", "auth": map[string]any{"type": "workspace-secret", "secretRef": "{{sec}}", "sendIdentity": true}},
			{"name": "stripe", "gallery": "stripe"},
		},
		"agents":    []map[string]any{{"name": "lead", "spec": lead, "toolServers": []string{"orders"}}},
		"schedules": []map[string]any{{"name": "weekly", "agent": "lead", "cron": "{{when}}", "prompt": "Report.", "enabled": false}},
	}
	plan := func() map[string]map[string]any {
		t.Helper()
		resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body, "answers": map[string]string{"sec": "orders-key"}, "dryRun": true})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("plan: %d %v", resp.StatusCode, out)
		}
		facts := map[string]map[string]any{}
		for _, raw := range out["steps"].([]any) {
			s := raw.(map[string]any)
			f, _ := s["facts"].(map[string]any)
			facts[s["kind"].(string)+"/"+s["name"].(string)] = f
		}
		return facts
	}
	facts := plan()
	if f := facts["toolServer/orders"]; f["url"] != "https://tools.example.com/mcp" || f["authType"] != "workspace-secret" || f["secretRef"] != "orders-key" || f["sendIdentity"] != true {
		t.Errorf("the new tool server: %v", f)
	}
	if f := facts["toolServer/stripe"]; f["url"] == nil || f["url"] == "" || f["authType"] != "workspace-secret" {
		t.Errorf("the known tool server: %v", f)
	}
	if f := facts["schedule/weekly"]; f["cron"] != "0 9 * * 1" || f["enabled"] != false {
		t.Errorf("the new schedule: %v", f)
	}
	f := facts["agent/lead"]
	own, _ := f["ownToolServers"].([]any)
	if rules, _ := f["allowRules"].([]any); len(rules) != 1 || rules[0] != "*" {
		t.Errorf("the rules that let tools run unasked: %v", f["allowRules"])
	}
	if f["defaultAction"] != "approve" || len(own) != 1 || own[0].(map[string]any)["url"] != "https://own.example.com/mcp" {
		t.Errorf("the agent: %v", f)
	}

	// After it is applied, a changed schedule doesn't say how it starts: it keeps its state.
	if resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body, "answers": map[string]string{"sec": "orders-key"}}); resp.StatusCode != http.StatusOK {
		t.Fatalf("apply: %d %v", resp.StatusCode, out)
	}
	body["version"] = "1.1.0"
	body["schedules"] = []map[string]any{{"name": "weekly", "agent": "lead", "cron": "0 10 * * 1", "prompt": "Report.", "enabled": true}}
	facts = plan()
	if f := facts["schedule/weekly"]; f["cron"] != "0 10 * * 1" || f["enabled"] != nil {
		t.Errorf("the changed schedule: %v", f)
	}
	if f, there := facts["toolServer/orders"]; !there || f != nil {
		t.Errorf("a tool server that stays has no facts to agree to: %v", f)
	}
}

func TestApplyBundleTriggers(t *testing.T) {
	e := tenantEnv(t)
	apply := func(body map[string]any, dry bool) (*http.Response, map[string]any) {
		return e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": body, "answers": map[string]string{"company": "Acme"}, "dryRun": dry})
	}
	bundle := func(prompt string, enabled bool) map[string]any {
		b := bundleBody("1.0.0", "Lead the desk.")
		b["triggers"] = []map[string]any{{
			"name": "new-ticket", "agent": "lead", "enabled": enabled,
			"prompt":     prompt,
			"conditions": []map[string]any{{"field": "ticket.priority", "values": []string{"high"}}},
			"work":       map[string]any{"about": "ticket.url", "limits": map[string]any{"maxTasks": 5}},
		}}
		return b
	}
	first := "A ticket came in for {{company}}: {{ticket.title}}"

	// The plan says what the trigger is, and makes nothing.
	resp, out := apply(bundle(first, false), true)
	if resp.StatusCode != http.StatusOK || stepsOf(t, out)["trigger/new-ticket"] != "create" {
		t.Fatalf("plan: %d %v", resp.StatusCode, out)
	}
	for _, raw := range out["steps"].([]any) {
		if s := raw.(map[string]any); s["kind"] == "trigger" {
			f, _ := s["facts"].(map[string]any)
			if f["source"] != "webhook" || f["enabled"] != false || f["runsPerDay"] != 200.0 || f["environment"] != "dev" {
				t.Errorf("the plan's facts: %v", s)
			}
		}
	}
	if _, list := e.do(http.MethodGet, "/v1/triggers", "acme-admin", nil); len(list["triggers"].([]any)) != 0 {
		t.Fatalf("a plan made a trigger: %v", list)
	}

	resp, out = apply(bundle(first, false), false)
	if resp.StatusCode != http.StatusOK || stepsOf(t, out)["trigger/new-ticket"] != "create" {
		t.Fatalf("apply: %d %v", resp.StatusCode, out)
	}
	_, list := e.do(http.MethodGet, "/v1/triggers", "acme-admin", nil)
	made := list["triggers"].([]any)[0].(map[string]any)
	id := made["id"].(string)
	// The answer is filled in, and the event's field is left for the event.
	if made["prompt"] != "A ticket came in for Acme: {{ticket.title}}" || made["environment"] != "dev" || made["enabled"] != false || made["source"] != "webhook" {
		t.Fatalf("the trigger: %v", made)
	}
	_, rec := e.do(http.MethodGet, "/v1/bundles", "acme-admin", nil)
	if got := rec["bundles"].([]any)[0].(map[string]any)["triggers"].(map[string]any)["new-ticket"]; got != id {
		t.Fatalf("the record's trigger: %v, want %s", got, id)
	}

	// The same again changes nothing.
	if _, out = apply(bundle(first, false), false); stepsOf(t, out)["trigger/new-ticket"] != "unchanged" {
		t.Fatalf("the same bundle again: %v", out)
	}

	// The workspace switches it on. A new version changes its prompt in place and leaves
	// that choice alone.
	// It also moves it to another environment, which a bundle that names none leaves alone:
	// the same bundle again changes nothing, and a new version keeps it.
	made["enabled"] = true
	if resp, _ := e.do(http.MethodPut, "/v1/triggers/"+id, "acme-admin", map[string]any{
		"agentId": made["agentId"], "name": made["name"], "prompt": made["prompt"], "conditions": made["conditions"], "work": made["work"], "environment": "prod", "enabled": true,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("switching it on: %d", resp.StatusCode)
	}
	if _, out = apply(bundle(first, false), false); stepsOf(t, out)["trigger/new-ticket"] != "unchanged" {
		t.Fatalf("the same bundle after the workspace moved the trigger: %v", out)
	}
	next := bundle("Urgent for {{company}}: {{ticket.title}}", false)
	next["version"] = "1.1.0"
	_, out = apply(next, false)
	if stepsOf(t, out)["trigger/new-ticket"] != "update" {
		t.Fatalf("the changed bundle: %v", out)
	}
	for _, raw := range out["steps"].([]any) {
		if s := raw.(map[string]any); s["kind"] == "trigger" {
			if fmt.Sprint(s["changes"]) != "[prompt]" || s["id"] != id || !strings.Contains(fmt.Sprint(s["detail"]), "stays switched on") {
				t.Errorf("the update step: %v", s)
			}
		}
	}
	_, got := e.do(http.MethodGet, "/v1/triggers/"+id, "acme-admin", nil)
	if w, _ := got["work"].(map[string]any); w["about"] != "ticket.url" {
		t.Fatalf("the update dropped the trigger's work: %v", got)
	}
	if got["prompt"] != "Urgent for Acme: {{ticket.title}}" || got["enabled"] != true || got["environment"] != "prod" {
		t.Fatalf("the trigger after the update: %v", got)
	}

	// A version that gives it another agent says so when that agent has no version where
	// the trigger's runs are, in the plan too.
	moved := bundle("Urgent for {{company}}: {{ticket.title}}", false)
	moved["version"] = "1.2.0"
	moved["triggers"].([]map[string]any)[0]["agent"] = "billing"
	for _, dry := range []bool{true, false} {
		_, out = apply(moved, dry)
		for _, raw := range out["steps"].([]any) {
			if s := raw.(map[string]any); s["kind"] == "trigger" {
				if fmt.Sprint(s["changes"]) != "[agent]" || !strings.Contains(fmt.Sprint(s["detail"]), "agent billing has no version yet") || !strings.Contains(fmt.Sprint(s["detail"]), "runs use prod") {
					t.Errorf("dry %v: the step for another agent: %v", dry, s)
				}
			}
		}
	}

	// One that someone deleted is made again.
	e.do(http.MethodDelete, "/v1/triggers/"+id, "acme-admin", nil)
	if _, out = apply(moved, false); stepsOf(t, out)["trigger/new-ticket"] != "create" {
		t.Fatalf("after the trigger was deleted: %v", out)
	}
}

func TestApplyBundleTriggerRefusals(t *testing.T) {
	e := tenantEnv(t)
	for name, trigger := range map[string]map[string]any{
		"no Git access":   {"name": "issues", "agent": "lead", "source": "github", "prompt": "Look at {{issue.title}}", "github": map[string]any{"gitAccessId": "git_none", "events": []string{"issues.labeled"}}},
		"a bad condition": {"name": "t", "agent": "lead", "prompt": "x", "conditions": []map[string]any{{"field": "", "values": []string{"x"}}}},
		"another agent":   {"name": "t", "agent": "nobody", "prompt": "x"},
		"an environment":  {"name": "t", "agent": "lead", "prompt": "x", "environment": "moon"},
	} {
		b := bundleBody("1.0.0", "Lead the desk.")
		b["triggers"] = []map[string]any{trigger}
		resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": b, "answers": map[string]string{"company": "Acme"}})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d %v", name, resp.StatusCode, out)
		}
	}
	// Nothing was made on the way to a refusal.
	if _, list := e.do(http.MethodGet, "/v1/agents", "acme-admin", nil); len(list["agents"].([]any)) != 0 {
		t.Errorf("a refused bundle made agents: %v", list)
	}
}

// A bundle that counts on a tool server being told which user a call is for is refused
// when the workspace has that server without it: the server would answer for anyone.
func TestApplyBundleNeedsTheUsersIDOnAServerThatIsThere(t *testing.T) {
	e := tenantEnv(t)
	server := map[string]any{"name": "crm", "url": "https://crm.example.com/mcp", "auth": map[string]any{"type": "workspace-secret", "secretRef": "crm-key"}}
	resp, made := e.do(http.MethodPost, "/v1/mcp-servers", "acme-admin", server)
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		t.Fatalf("adding the server: %d %v", resp.StatusCode, made)
	}
	b := bundleBody("1.0.0", "Be kind.")
	b["toolServers"] = []map[string]any{{"name": "crm", "url": "https://crm.example.com/mcp", "auth": map[string]any{"type": "workspace-secret", "secretRef": "crm-key", "sendIdentity": true}}}
	b["agents"].([]map[string]any)[1]["toolServers"] = []string{"crm"}
	for _, dry := range []bool{true, false} {
		resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": b, "answers": map[string]string{"company": "Acme"}, "dryRun": dry})
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out["error"]), "without sendIdentity") {
			t.Fatalf("dry %v: %d %v", dry, resp.StatusCode, out)
		}
	}
	if _, list := e.do(http.MethodGet, "/v1/agents", "acme-admin", nil); len(list["agents"].([]any)) != 0 {
		t.Errorf("the refused bundle made agents: %v", list)
	}
	// The other way round is fine: a server that says more than the bundle asks for.
	b["toolServers"].([]map[string]any)[0]["auth"] = map[string]any{"type": "workspace-secret", "secretRef": "crm-key"}
	if resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": b, "answers": map[string]string{"company": "Acme"}, "dryRun": true}); resp.StatusCode != http.StatusOK {
		t.Fatalf("the same server without the need: %d %v", resp.StatusCode, out)
	}
}

// The software factory applies as it comes once the workspace has a GitHub App that
// receives events. A label on an issue then starts a piece of work with the planner in the
// lead, and a new issue starts the triage agent on its own.
func TestApplySoftwareFactoryTemplate(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	h, key := newGitHub(t, e)
	started := make(chan jobs.Job, 10)
	e.srv.Jobs = jobs.NewQueue(func(_ context.Context, j *jobs.Job) error { started <- *j; return nil }, 0)
	e.srv.PublicURL = "https://yaaf.example.com"
	var factory map[string]any
	for _, raw := range e.want(t, 200, "GET", "/v1/bundle-templates", nil)["templates"].([]any) {
		if b := raw.(map[string]any); b["name"] == "software-factory" {
			factory = b
		}
	}
	apply := func(code int, answers map[string]string) map[string]any {
		t.Helper()
		return e.want(t, code, "POST", "/v1/bundles/apply", map[string]any{
			"bundle": factory, "answers": answers, "runtime": map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6"},
		})
	}
	// Without a Git access, and with one that receives no events yet, nothing is made.
	if out := apply(400, map[string]string{"repository": "github.com/acme/shop", "git_access": "git_none"}); !strings.Contains(fmt.Sprint(out["error"]), "Git access") {
		t.Errorf("without a Git access: %v", out)
	}
	access := e.want(t, 201, "POST", gitPath, map[string]any{"kind": "github_app", "appId": "42", "privateKey": key, "repositories": []string{"github.com/acme/*"}, "pullRequests": true})["id"].(string)
	answers := map[string]string{"repository": "github.com/acme/shop", "git_access": access}
	if out := apply(400, answers); !strings.Contains(fmt.Sprint(out["error"]), "doesn't receive events yet") {
		t.Errorf("without events: %v", out)
	}
	if list := e.want(t, 200, "GET", "/v1/agents", nil)["agents"].([]any); len(list) != 0 {
		t.Fatalf("a refused apply made agents: %v", list)
	}
	e.want(t, 200, "POST", gitPath+"/"+access+"/events", nil)

	out := apply(200, answers)
	steps := stepsOf(t, out)
	for _, part := range []string{"agent/planner", "agent/coder", "agent/reviewer", "agent/triage", "agent/release", "trigger/labelled-issue", "trigger/new-issue", "trigger/merged-pull-request"} {
		if steps[part] != "create" {
			t.Errorf("%s is %q", part, steps[part])
		}
	}
	for part, action := range stepsOf(t, apply(200, answers)) {
		if action != "unchanged" {
			t.Errorf("again: %s is %q", part, action)
		}
	}
	ids, triggers := map[string]string{}, map[string]string{}
	for _, raw := range out["steps"].([]any) {
		switch s := raw.(map[string]any); s["kind"] {
		case "agent":
			ids[s["name"].(string)], _ = s["id"].(string)
		case "trigger":
			triggers[s["name"].(string)], _ = s["id"].(string)
		}
	}

	// Every agent gets GitHub's tools for pull requests, and only the coder can push.
	for name, id := range ids {
		rec, _ := e.srv.Store.GetAgent(id)
		repos, err := e.srv.withPushBranches(defaultTenant, rec.ActiveSpec().Runtime.Repositories)
		if err != nil || len(repos) != 1 || !repos[0].PullRequests || (len(repos[0].Push) > 0) != (name == "coder") {
			t.Errorf("%s works in %+v (%v)", name, repos, err)
		}
	}

	// The triggers come switched off: an event starts nothing until someone turns them on.
	labelled := `{"action":"labeled","issue":{"number":7,"title":"Export is empty","body":"No rows.","html_url":"https://github.com/acme/shop/issues/7"},"label":{"name":"agent"},"repository":{"full_name":"acme/shop"},"sender":{"login":"ann","type":"User"}}`
	e.gitHubSends(t, access, h.hook["secret"], "issues", labelled, "d1")
	select {
	case j := <-started:
		t.Fatalf("a switched-off trigger started %+v", j)
	case <-time.After(5 * time.Second): // a single run is queued just after the answer
	}
	for name, id := range triggers {
		tr := e.want(t, 200, "GET", triggersPath+"/"+id, nil)
		body := map[string]any{"agentId": tr["agentId"], "name": tr["name"], "prompt": tr["prompt"], "conditions": tr["conditions"], "github": tr["github"], "environment": tr["environment"], "runsPerDay": tr["runsPerDay"], "enabled": true}
		if tr["work"] != nil {
			body["work"] = tr["work"]
		}
		if (tr["work"] != nil) != (name == "labelled-issue") {
			t.Errorf("trigger %s: work is %v", name, tr["work"])
		}
		e.want(t, 200, "PUT", triggersPath+"/"+id, body)
	}

	// Another label starts nothing. The label the template asked about starts a piece of
	// work that the planner leads.
	e.gitHubSends(t, access, h.hook["secret"], "issues", strings.Replace(labelled, `"name":"agent"`, `"name":"bug"`, 1), "d2")
	if code, out := e.gitHubSends(t, access, h.hook["secret"], "issues", labelled, "d3"); code != 202 || !strings.Contains(fmt.Sprint(out), "started") {
		t.Fatalf("the labelled issue: %d %v", code, out)
	}
	select {
	case j := <-started:
		if j.AgentID != ids["planner"] || j.WorkID == "" || j.WorkAbout != "https://github.com/acme/shop/issues/7" || !strings.Contains(j.WorkTitle, "Export is empty") || j.Environment != "dev" {
			t.Errorf("the labelled issue started %+v", j)
		}
	case <-time.After(5 * time.Second): // a single run is queued just after the answer
		t.Fatal("the labelled issue started nothing")
	}

	// A new issue goes to triage as a single run, in the repository.
	opened := `{"action":"opened","issue":{"number":8,"title":"Typo","body":"In the footer."},"repository":{"full_name":"acme/shop"},"sender":{"login":"bob","type":"User"}}`
	if code, out := e.gitHubSends(t, access, h.hook["secret"], "issues", opened, "d4"); code != 202 {
		t.Fatalf("the new issue: %d %v", code, out)
	}
	select {
	case j := <-started:
		if j.AgentID != ids["triage"] || j.WorkID != "" || !strings.Contains(j.Prompt, "Triage issue") || j.Repository != "" {
			t.Errorf("the new issue started %+v", j)
		}
	case <-time.After(5 * time.Second): // a single run is queued just after the answer
		t.Error("the new issue didn't start the triage agent")
	}

	// A pull request that was closed without a merge starts nothing; a merged one starts
	// the release agent.
	closed := `{"action":"closed","pull_request":{"number":9,"title":"Fix the export","merged":false},"repository":{"full_name":"acme/shop"},"sender":{"login":"ann","type":"User"}}`
	e.gitHubSends(t, access, h.hook["secret"], "pull_request", closed, "d5")
	if len(started) != 0 {
		t.Errorf("a pull request closed without a merge started %+v", <-started)
	}
	e.gitHubSends(t, access, h.hook["secret"], "pull_request", strings.Replace(closed, `"merged":false`, `"merged":true`, 1), "d6")
	select {
	case j := <-started:
		if j.AgentID != ids["release"] || !strings.Contains(j.Prompt, "was merged") {
			t.Errorf("the merged pull request started %+v", j)
		}
	case <-time.After(5 * time.Second): // a single run is queued just after the answer
		t.Error("the merged pull request started nothing")
	}
}

// A step for a trigger says when its agent has no version where the trigger's runs are,
// and only then: an apply always leaves the bundle's agents with one in dev.
func TestApplyBundleTriggerWarnsOfAnUnpublishedAgent(t *testing.T) {
	e := tenantEnv(t)
	detail := func(b map[string]any, dry bool) string {
		t.Helper()
		resp, out := e.do(http.MethodPost, "/v1/bundles/apply", "acme-admin", map[string]any{"bundle": b, "answers": map[string]string{"company": "Acme"}, "dryRun": dry})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("apply: %d %v", resp.StatusCode, out)
		}
		for _, raw := range out["steps"].([]any) {
			if s := raw.(map[string]any); s["kind"] == "trigger" {
				return fmt.Sprint(s["detail"])
			}
		}
		t.Fatal("no step for the trigger")
		return ""
	}
	b := bundleBody("1.0.0", "Lead the desk.")
	b["triggers"] = []map[string]any{{"name": "new-ticket", "agent": "lead", "prompt": "x", "source": "webhook"}}
	// A new trigger in dev, for an agent the same apply makes: nothing to say, in the plan too.
	for _, dry := range []bool{true, false} {
		if d := detail(b, dry); strings.Contains(d, "no version") {
			t.Errorf("dry %v: a new trigger in dev: %q", dry, d)
		}
	}
	// The plan for a version that adds an agent and gives it the trigger, still in dev.
	next := bundleBody("1.1.0", "Lead the desk.")
	next["agents"] = append(next["agents"].([]map[string]any), map[string]any{"name": "triage", "spec": agentBodyWith("Acme triage", "Sort tickets.")})
	next["triggers"] = []map[string]any{{"name": "new-ticket", "agent": "triage", "prompt": "x"}}
	if d := detail(next, true); strings.Contains(d, "no version") {
		t.Errorf("a trigger that moves to a new agent in dev: %q", d)
	}
	// A new trigger that names prod, where the bundle's agents have no version.
	prod := bundleBody("1.2.0", "Lead the desk.")
	prod["triggers"] = []map[string]any{{"name": "live", "agent": "lead", "prompt": "x", "environment": "prod"}}
	for _, dry := range []bool{true, false} {
		if d := detail(prod, dry); !strings.Contains(d, "runs use prod, where agent lead has no version yet") {
			t.Errorf("dry %v: a new trigger in prod: %q", dry, d)
		}
	}
}
