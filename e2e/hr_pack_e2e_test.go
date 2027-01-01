package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/triggers"
	"github.com/kimayatech/yaaf/protocol"
)

// The HR desk template, applied as it comes, with a simulated tool server standing in for
// the HR system and a handbook in a knowledge collection. An employee's lookups and the
// handbook are read at once. A leave request waits, the employee can't approve it with
// their own token, and it goes through when HR does. A signed offer starts onboarding once
// someone switches the trigger on.
func TestE2E_HROpsTemplate(t *testing.T) {
	env := setupTestEnv(t)
	var desk map[string]any
	_, _, raw := doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/bundle-templates", nil, nil)
	var list struct{ Templates []map[string]any }
	_ = json.Unmarshal(raw, &list)
	for _, b := range list.Templates {
		if b["name"] == "hr-ops" {
			desk = b
		}
	}
	if desk == nil {
		t.Fatal("the server has no hr-ops template")
	}

	handbook := env.postJSON("/v1/knowledge", map[string]any{"name": "Handbook", "description": "Acme's policies and letter templates"}, http.StatusCreated)["id"].(string)
	source := env.postJSON("/v1/knowledge/"+handbook+"/sources", map[string]any{"name": "Policies"}, http.StatusCreated)["id"].(string)
	req, _ := http.NewRequest(http.MethodPut, env.cpSrv.URL+"/v1/knowledge/"+handbook+"/sources/"+source+"/documents?name=leave.md",
		strings.NewReader("# Leave\n\n## Annual leave\nEveryone at Acme has 27 days of annual leave. Ask 14 days ahead."))
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the handbook's document: %v %v", resp, err)
	}

	env.postJSON("/v1/secrets", map[string]any{"name": "hr-api-key", "value": "hr-test-key"}, http.StatusCreated)
	applied := env.postJSON("/v1/bundles/apply", map[string]any{
		"bundle":  desk,
		"answers": map[string]string{"company": "Acme", "hr_url": env.sims.NotebookMCPURL(), "handbook": handbook},
		"runtime": map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6"},
	}, http.StatusOK)
	ids, trigger := map[string]string{}, ""
	for _, raw := range applied["steps"].([]any) {
		switch s := raw.(map[string]any); s["kind"] {
		case "agent":
			ids[s["name"].(string)], _ = s["id"].(string)
		case "trigger":
			trigger, _ = s["id"].(string)
		}
	}
	if len(ids) != 4 || ids["leave"] == "" || trigger == "" {
		t.Fatalf("the template's parts: %v", applied["steps"])
	}
	if needs, _ := json.Marshal(applied["needs"]); strings.Contains(string(needs), "hr-api-key") {
		t.Errorf("needs a secret that is there: %s", needs)
	}

	leave := ids["leave"]
	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": leave, "endUserId": "dana"}, http.StatusCreated)["id"].(string)
	token := env.postJSON("/v1/auth/end-user-token", map[string]any{"endUserId": "dana", "agentIds": []string{leave}, "environment": "dev"}, http.StatusOK)["token"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)

	// The HR system's reads and the handbook need nobody.
	for prompt, want := range map[string]string{
		`call tool: hr__list_notes {}`:                                    "",
		`call tool: search_knowledge {"query":"How many days of leave?"}`: "27 days",
	} {
		run := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": prompt}, http.StatusAccepted)
		var out strings.Builder
		for _, ev := range waitForRunCompletion(t, stream, run["runId"].(string), nil) {
			if ev.Type == protocol.EventApprovalRequired {
				t.Fatalf("%s waited for approval: %v", prompt, ev.Payload)
			}
			if ev.Type == "tool.call.result" {
				s, _ := ev.Payload["output"].(string)
				out.WriteString(s)
			}
		}
		if !strings.Contains(out.String(), want) {
			t.Errorf("%s: %q, want %q in it", prompt, out.String(), want)
		}
	}

	// A leave request waits for HR.
	run := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": `call tool: hr__add_note {"text":"leave from 3 to 7 March"}`}, http.StatusAccepted)
	runID := run["runId"].(string)
	var callID string
	for timeout := time.After(30 * time.Second); callID == ""; {
		select {
		case ev := <-stream:
			if ev.RunID == runID && ev.Type == protocol.EventApprovalRequired {
				if ev.Payload["approvers"] != "staff" {
					t.Fatalf("the request doesn't wait for HR: %v", ev.Payload)
				}
				callID, _ = ev.Payload["callId"].(string)
			}
		case <-timeout:
			t.Fatal("the request never asked for approval")
		}
	}
	answer := func(authorization string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"approved": true})
		req, _ := http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/runs/"+runID+"/approvals/"+callID, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := answer("Bearer " + token); code != http.StatusForbidden {
		t.Fatalf("the employee approving their own request: %d, want 403", code)
	}
	if code := answer(""); code != http.StatusOK {
		t.Fatalf("HR approving: %d", code)
	}
	if final := finalTextOf(waitForRunCompletion(t, stream, runID, nil)); !strings.Contains(final, "notes in notebook-") {
		t.Fatalf("the run after the approval: %q", final)
	}

	// A signed offer. The template made the trigger switched off.
	secret := env.postJSON("/v1/triggers/"+trigger+"/secret", nil, http.StatusOK)["secret"].(string)
	deliver := func(eventID string) map[string]any {
		t.Helper()
		event, at := `{"offer":{"name":"Rafa Okoye","role":"Designer","startDate":"2027-03-01","manager":"Mina"}}`, time.Now()
		signature, err := triggers.Sign(secret, eventID, at, []byte(event))
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/triggers/"+trigger+"/events", strings.NewReader(event))
		req.Header.Set("webhook-id", eventID)
		req.Header.Set("webhook-timestamp", strconv.FormatInt(at.Unix(), 10))
		req.Header.Set("webhook-signature", signature)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	if out := deliver("offer_1"); out["jobId"] != nil {
		t.Fatalf("the switched-off trigger started a run: %v", out)
	}
	_, _, raw = doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/triggers/"+trigger, nil, nil)
	var tr map[string]any
	_ = json.Unmarshal(raw, &tr)
	env.putJSON("/v1/triggers/"+trigger, map[string]any{
		"agentId": tr["agentId"], "name": tr["name"], "prompt": tr["prompt"], "environment": tr["environment"], "runsPerDay": tr["runsPerDay"], "enabled": true,
	}, http.StatusOK)
	job, _ := deliver("offer_2")["jobId"].(string)
	if job == "" {
		t.Fatal("the signed offer started nothing")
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
	if got["agentId"] != ids["onboarding"] {
		t.Errorf("the job ran agent %v, want onboarding %s", got["agentId"], ids["onboarding"])
	}
	_, _, raw = doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/threads/"+got["threadId"].(string), nil, nil)
	if !strings.Contains(string(raw), "signed an offer from Acme") || !strings.Contains(string(raw), "Rafa Okoye") {
		t.Errorf("the thread doesn't have the offer: %s", raw)
	}
}
