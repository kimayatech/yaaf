package e2e_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/triggers"
)

// A bundle brings its own trigger. Once the workspace has switched it on and made a secret,
// a signed event starts the bundle's agent with the event's fields and the bundle's answer
// in its prompt.
func TestE2E_BundleTrigger(t *testing.T) {
	env := setupTestEnv(t)
	bundle := map[string]any{
		"name": "ticket-desk", "version": "1.0.0",
		"questions": []map[string]any{{"key": "company", "prompt": "What is your company called?", "required": true}},
		"agents": []map[string]any{{"name": "triage", "spec": map[string]any{
			"metadata":     map[string]any{"name": "{{company}} triage"},
			"instructions": map[string]any{"system": "You triage tickets."},
			"runtime":      map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6"},
		}}},
		"triggers": []map[string]any{{
			"name": "new-ticket", "agent": "triage", "enabled": false,
			"prompt":     "Triage this ticket for {{company}}: {{ticket.title}}",
			"conditions": []map[string]any{{"field": "ticket.priority", "values": []string{"high"}}},
		}},
	}
	applied := env.postJSON("/v1/bundles/apply", map[string]any{"bundle": bundle, "answers": map[string]string{"company": "Acme"}}, http.StatusOK)
	var id, agent string
	for _, raw := range applied["steps"].([]any) {
		switch s := raw.(map[string]any); s["kind"] {
		case "trigger":
			id, _ = s["id"].(string)
		case "agent":
			agent, _ = s["id"].(string)
		}
	}
	if id == "" || agent == "" {
		t.Fatalf("the apply: %v", applied)
	}
	secret := env.postJSON("/v1/triggers/"+id+"/secret", nil, http.StatusOK)["secret"].(string)
	deliver := func(eventID, event string) (int, map[string]any) {
		t.Helper()
		at := time.Now()
		signature, err := triggers.Sign(secret, eventID, at, []byte(event))
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/triggers/"+id+"/events", strings.NewReader(event))
		req.Header.Set("webhook-id", eventID)
		req.Header.Set("webhook-timestamp", strconv.FormatInt(at.Unix(), 10))
		req.Header.Set("webhook-signature", signature)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out
	}
	event := `{"ticket":{"title":"The export is empty","priority":"high"}}`

	// The bundle made it switched off, so it starts nothing yet.
	if code, out := deliver("evt_1", event); out["jobId"] != nil {
		t.Fatalf("a switched-off trigger started a run: %d %v", code, out)
	}
	_, _, raw := doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/triggers/"+id, nil, nil)
	var tr map[string]any
	_ = json.Unmarshal(raw, &tr)
	tr["enabled"] = true
	env.putJSON("/v1/triggers/"+id, map[string]any{
		"agentId": tr["agentId"], "name": tr["name"], "prompt": tr["prompt"], "conditions": tr["conditions"], "environment": tr["environment"], "enabled": true,
	}, http.StatusOK)

	if code, out := deliver("evt_2", `{"ticket":{"title":"A typo","priority":"low"}}`); out["jobId"] != nil {
		t.Fatalf("an event the conditions leave out started a run: %d %v", code, out)
	}
	code, out := deliver("evt_3", event)
	job, _ := out["jobId"].(string)
	if code != http.StatusAccepted || job == "" {
		t.Fatalf("the delivery: %d %v", code, out)
	}
	var got map[string]any
	for deadline := time.Now().Add(60 * time.Second); got["status"] != "completed"; time.Sleep(100 * time.Millisecond) {
		_, _, raw := doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/jobs/"+job, nil, nil)
		got = nil
		_ = json.Unmarshal(raw, &got)
		if got["status"] == "dead_letter" || time.Now().After(deadline) {
			t.Fatalf("the job: %s", raw)
		}
	}
	if got["agentId"] != agent {
		t.Errorf("the job ran agent %v, want the bundle's %s", got["agentId"], agent)
	}
	_, _, raw = doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/threads/"+got["threadId"].(string), nil, nil)
	if !strings.Contains(string(raw), "Triage this ticket for Acme:") || !strings.Contains(string(raw), "The export is empty") {
		t.Errorf("the thread doesn't have the event and the answer: %s", raw)
	}
}
