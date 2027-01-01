package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

// applyTemplate applies a template that comes with yaaf and returns the ids of its agents
// and triggers by name.
func applyTemplate(t *testing.T, env *testEnv, name string, answers map[string]string) (agents, triggers map[string]string) {
	t.Helper()
	_, _, raw := doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/bundle-templates", nil, nil)
	var list struct{ Templates []map[string]any }
	_ = json.Unmarshal(raw, &list)
	var bundle map[string]any
	for _, b := range list.Templates {
		if b["name"] == name {
			bundle = b
		}
	}
	if bundle == nil {
		t.Fatalf("the server has no %s template", name)
	}
	applied := env.postJSON("/v1/bundles/apply", map[string]any{
		"bundle": bundle, "answers": answers,
		"runtime": map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6"},
	}, http.StatusOK)
	agents, triggers = map[string]string{}, map[string]string{}
	for _, raw := range applied["steps"].([]any) {
		switch s := raw.(map[string]any); s["kind"] {
		case "agent":
			agents[s["name"].(string)], _ = s["id"].(string)
		case "trigger":
			triggers[s["name"].(string)], _ = s["id"].(string)
		}
	}
	return agents, triggers
}

// askOnce sends one message to an agent as a user. It returns the tools' output with the
// final answer, and whether a call waited for the team. The team approves a waiting call when
// approve is set, and turns it down otherwise.
func askOnce(t *testing.T, env *testEnv, agent, prompt string, approve bool) (out string, waited bool) {
	t.Helper()
	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agent, "endUserId": "dana"}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)
	runID := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": prompt}, http.StatusAccepted)["runId"].(string)
	var text strings.Builder
	for timeout := time.After(60 * time.Second); ; {
		select {
		case ev := <-stream:
			if ev.RunID != runID {
				continue
			}
			switch ev.Type {
			case protocol.EventApprovalRequired:
				if ev.Payload["approvers"] != "staff" {
					t.Fatalf("%s: the call waits for %v, not for the team", prompt, ev.Payload["approvers"])
				}
				waited = true
				callID, _ := ev.Payload["callId"].(string)
				env.postJSON("/v1/runs/"+runID+"/approvals/"+callID, map[string]any{"approved": approve}, http.StatusOK)
			case "tool.call.result":
				s, _ := ev.Payload["output"].(string)
				text.WriteString(s + "\n")
			case protocol.EventRunCompleted, protocol.EventRunFailed:
				s, _ := ev.Payload["text"].(string)
				return text.String() + s, waited
			}
		case <-timeout:
			t.Fatalf("%s: the run didn't end", prompt)
		}
	}
}

// newCollection makes a knowledge collection with one document.
func newCollection(t *testing.T, env *testEnv, name, document string) string {
	t.Helper()
	id := env.postJSON("/v1/knowledge", map[string]any{"name": name, "description": name}, http.StatusCreated)["id"].(string)
	source := env.postJSON("/v1/knowledge/"+id+"/sources", map[string]any{"name": "All"}, http.StatusCreated)["id"].(string)
	req, _ := http.NewRequest(http.MethodPut, env.cpSrv.URL+"/v1/knowledge/"+id+"/sources/"+source+"/documents?name=guide.md", strings.NewReader(document))
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the document: %v %v", resp, err)
	}
	return id
}

// The IT desk template, applied as it comes, with a simulated tool server standing in for
// the directory and the monitoring. Reads and the guides run at once, an access change
// waits for an admin, the weekly review can't change anything, and its schedule and the
// alert trigger are made switched off.
func TestE2E_ITOpsTemplate(t *testing.T) {
	env := setupTestEnv(t)
	guides := newCollection(t, env, "IT guides", "# VPN\n\n## It won't connect\nQuit the VPN app, wait 40 seconds and open it again.")
	env.postJSON("/v1/secrets", map[string]any{"name": "directory-api-key", "value": "directory-test-key"}, http.StatusCreated)
	env.postJSON("/v1/secrets", map[string]any{"name": "monitoring-api-key", "value": "monitoring-test-key"}, http.StatusCreated)
	agents, triggers := applyTemplate(t, env, "it-ops", map[string]string{
		"company": "Acme", "directory_url": env.sims.NotebookMCPURL(), "monitoring_url": env.sims.NotebookMCPURL(), "guides": guides,
	})
	if len(agents) != 4 || triggers["alert"] == "" {
		t.Fatalf("the template's parts: %v %v", agents, triggers)
	}

	if out, waited := askOnce(t, env, agents["help-desk"], `call tool: search_knowledge {"query":"The VPN won't connect"}`, false); waited || !strings.Contains(out, "40 seconds") {
		t.Errorf("the help desk and the guides: waited %v, %q", waited, out)
	}
	if _, waited := askOnce(t, env, agents["access"], `call tool: directory__list_notes {}`, false); waited {
		t.Error("a lookup in the directory waited for an admin")
	}
	if out, waited := askOnce(t, env, agents["access"], `call tool: directory__add_note {"text":"add dana to the design group"}`, true); !waited || !strings.Contains(out, "notes in notebook-") {
		t.Errorf("an access change: waited %v, %q", waited, out)
	}
	if _, waited := askOnce(t, env, agents["on-call"], `call tool: monitoring__list_notes {}`, false); waited {
		t.Error("reading the monitoring waited for an admin")
	}
	if _, waited := askOnce(t, env, agents["on-call"], `call tool: monitoring__add_note {"text":"roll back deploy 812"}`, false); !waited {
		t.Error("a rollback didn't wait for an admin")
	}
	// The weekly review reads and does nothing else: a change is refused, not asked about.
	if out, waited := askOnce(t, env, agents["weekly-review"], `call tool: directory__add_note {"text":"remove a seat"}`, false); waited || strings.Contains(out, "notes in notebook-") {
		t.Errorf("the weekly review changing something: waited %v, %q", waited, out)
	}

	_, _, raw := doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/schedules", nil, nil)
	var scheds struct{ Schedules []map[string]any }
	_ = json.Unmarshal(raw, &scheds)
	if len(scheds.Schedules) != 1 || scheds.Schedules[0]["agentId"] != agents["weekly-review"] || scheds.Schedules[0]["enabled"] != false {
		t.Errorf("the weekly review's schedule: %s", raw)
	}
	_, _, raw = doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/triggers/"+triggers["alert"], nil, nil)
	var tr map[string]any
	_ = json.Unmarshal(raw, &tr)
	if tr["agentId"] != agents["on-call"] || tr["enabled"] != false || !strings.Contains(tr["prompt"].(string), "An alert fired at Acme") {
		t.Errorf("the alert trigger: %s", raw)
	}
}

// The field service desk template, applied as it comes, with a simulated tool server
// standing in for the job system. Searching and the manuals run at once, a change to the
// day waits for a dispatcher, and the job guide hands a parts question over.
func TestE2E_FieldOpsTemplate(t *testing.T) {
	env := setupTestEnv(t)
	manuals := newCollection(t, env, "Manuals", "# Boiler B200\n\n## Pressure\nFill the B200 to 1.3 bar when it is cold.")
	env.postJSON("/v1/secrets", map[string]any{"name": "jobs-api-key", "value": "jobs-test-key"}, http.StatusCreated)
	agents, _ := applyTemplate(t, env, "field-ops", map[string]string{"company": "Acme", "jobs_url": env.sims.NotebookMCPURL(), "manuals": manuals})
	if len(agents) != 4 {
		t.Fatalf("the template's agents: %v", agents)
	}

	if out, waited := askOnce(t, env, agents["job-guide"], `call tool: search_knowledge {"query":"What pressure for the B200?"}`, false); waited || !strings.Contains(out, "1.3 bar") {
		t.Errorf("the job guide and the manuals: waited %v, %q", waited, out)
	}
	if _, waited := askOnce(t, env, agents["dispatcher"], `call tool: jobs__list_notes {}`, false); waited {
		t.Error("a search in the job system waited for a dispatcher")
	}
	if out, waited := askOnce(t, env, agents["dispatcher"], `call tool: jobs__add_note {"text":"move job 77 to Priya at 11:00"}`, true); !waited || !strings.Contains(out, "notes in notebook-") {
		t.Errorf("a change to the day: waited %v, %q", waited, out)
	}
	// The job guide hands over to the parts agent, which reads the stock without asking.
	inner, _ := json.Marshal(map[string]any{"targetAgentId": agents["parts"], "prompt": `call tool: jobs__list_notes {}`})
	if out, waited := askOnce(t, env, agents["job-guide"], "call tool: delegate_to_agent "+string(inner), false); waited || !strings.Contains(out, "notes") {
		t.Errorf("the job guide handing over: waited %v, %q", waited, out)
	}
}
