package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

// The customer support template, applied as it comes, with a simulated tool server standing
// in for the order system. A read runs at once. A change waits, the customer can't approve
// it with their own token, and it goes through when the team does.
func TestE2E_CustomerSupportTemplate(t *testing.T) {
	env := setupTestEnv(t)
	get := func(path string) map[string]any {
		t.Helper()
		resp, err := http.Get(env.cpSrv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	var desk map[string]any
	for _, raw := range get("/v1/bundle-templates")["templates"].([]any) {
		if b := raw.(map[string]any); b["name"] == "customer-support" {
			desk = b
		}
	}
	if desk == nil {
		t.Fatal("the server has no customer-support template")
	}
	env.postJSON("/v1/secrets", map[string]any{"name": "orders-api-key", "value": "orders-test-key"}, http.StatusCreated)
	applied := env.postJSON("/v1/bundles/apply", map[string]any{
		"bundle":  desk,
		"answers": map[string]string{"company": "Acme", "orders_url": env.sims.NotebookMCPURL()},
		"runtime": map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6"},
	}, http.StatusOK)
	ids := map[string]string{}
	for _, raw := range applied["steps"].([]any) {
		if s := raw.(map[string]any); s["kind"] == "agent" {
			ids[s["name"].(string)], _ = s["id"].(string)
		}
	}
	if len(ids) != 4 || ids["orders"] == "" {
		t.Fatalf("the template's agents: %v", applied["steps"])
	}
	// Still to set up: Stripe's key and Linear's account. The order system's key is there.
	needs, _ := json.Marshal(applied["needs"])
	if !strings.Contains(string(needs), "stripe-api-key") || !strings.Contains(string(needs), "linear") || strings.Contains(string(needs), "orders-api-key") {
		t.Errorf("needs: %s", needs)
	}

	orders := ids["orders"]
	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": orders, "endUserId": "dana"}, http.StatusCreated)["id"].(string)
	token := env.postJSON("/v1/auth/end-user-token", map[string]any{"endUserId": "dana", "agentIds": []string{orders}, "environment": "dev"}, http.StatusOK)["token"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)

	// The template allows the order system's reads: orders__list_* runs without a person.
	run := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": `call tool: orders__list_notes {}`}, http.StatusAccepted)
	for _, ev := range waitForRunCompletion(t, stream, run["runId"].(string), nil) {
		if ev.Type == protocol.EventApprovalRequired {
			t.Fatalf("a read waited for approval: %v", ev.Payload)
		}
	}

	// A change waits for the team.
	run = env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": `call tool: orders__add_note {"text":"cancel order 42"}`}, http.StatusAccepted)
	runID := run["runId"].(string)
	var callID string
	for timeout := time.After(30 * time.Second); callID == ""; {
		select {
		case ev := <-stream:
			if ev.RunID == runID && ev.Type == protocol.EventApprovalRequired {
				if ev.Payload["approvers"] != "staff" {
					t.Fatalf("the change doesn't wait for the team: %v", ev.Payload)
				}
				callID, _ = ev.Payload["callId"].(string)
			}
		case <-timeout:
			t.Fatal("the change never asked for approval")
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
		t.Fatalf("the customer approving their own change: %d, want 403", code)
	}
	if code := answer(""); code != http.StatusOK {
		t.Fatalf("the team approving: %d", code)
	}
	if final := finalTextOf(waitForRunCompletion(t, stream, runID, nil)); !strings.Contains(final, "notes in notebook-") {
		t.Fatalf("the run after the approval: %q", final)
	}

	// The same through the front desk, with a team that takes its time. The front desk
	// waits for the orders agent for as long as the template gives it, which is more than
	// the usual wait for a helper.
	env.server.HelperTimeout = time.Second
	desk1 := ids["front-desk"]
	deskThread := env.postJSON("/v1/threads", map[string]any{"agentId": desk1, "endUserId": "dana"}, http.StatusCreated)["id"].(string)
	deskStream := env.openSSE(ctx, deskThread, 0)
	inner, _ := json.Marshal(map[string]any{"targetAgentId": orders, "prompt": `call tool: orders__add_note {"text":"change the address of order 42"}`})
	run = env.postJSON("/v1/threads/"+deskThread+"/messages", map[string]any{"content": "call tool: delegate_to_agent " + string(inner)}, http.StatusAccepted)
	var waiting map[string]any
	for deadline := time.Now().Add(30 * time.Second); waiting == nil; time.Sleep(100 * time.Millisecond) {
		for _, raw := range get("/v1/approvals")["approvals"].([]any) {
			waiting = raw.(map[string]any)
		}
		if time.Now().After(deadline) {
			t.Fatal("the orders agent never asked the team")
		}
	}
	time.Sleep(3 * time.Second)
	runID, callID = waiting["runId"].(string), waiting["callId"].(string)
	if code := answer(""); code != http.StatusOK {
		t.Fatalf("the team approving late: %d", code)
	}
	if final := finalTextOf(waitForRunCompletion(t, deskStream, run["runId"].(string), nil)); !strings.Contains(final, "notes in notebook-") {
		t.Fatalf("the front desk after a late approval: %q", final)
	}
}

// Nobody on the team answers. The helper's time runs out before that of the agent that
// handed over, which hears of it and can still answer its user.
func TestE2E_HelperWaitsForAnApprovalNobodyGives(t *testing.T) {
	env := setupTestEnv(t)
	agent := func(name, action string, seconds int) map[string]any {
		return map[string]any{
			"metadata":     map[string]any{"name": name},
			"instructions": map[string]any{"system": "You help."},
			"runtime":      map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6"},
			"policies": map[string]any{
				"defaultAction": action, "approvals": map[string]any{"approvers": "staff"},
				"budgets": map[string]any{"sandboxTimeoutSec": seconds},
			},
		}
	}
	applied := env.postJSON("/v1/bundles/apply", map[string]any{"bundle": map[string]any{
		"name": "desk", "version": "1.0.0",
		"toolServers": []map[string]any{{"name": "orders", "url": env.sims.NotebookMCPURL()}},
		"agents": []map[string]any{
			{"name": "lead", "spec": agent("Lead", "allow", 60), "delegates": []string{"helper"}},
			{"name": "helper", "spec": agent("Helper", "approve", 4), "toolServers": []string{"orders"}},
		},
	}}, http.StatusOK)
	ids := map[string]string{}
	for _, raw := range applied["steps"].([]any) {
		if s := raw.(map[string]any); s["kind"] == "agent" {
			ids[s["name"].(string)], _ = s["id"].(string)
		}
	}
	env.server.HelperTimeout = time.Second
	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": ids["lead"], "endUserId": "dana"}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)
	inner, _ := json.Marshal(map[string]any{"targetAgentId": ids["helper"], "prompt": `call tool: orders__add_note {"text":"cancel order 42"}`})
	run := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": "call tool: delegate_to_agent " + string(inner)}, http.StatusAccepted)
	events := waitForRunCompletion(t, stream, run["runId"].(string), nil)
	if final := finalTextOf(events); strings.Contains(final, "notes in notebook-") {
		t.Fatalf("the change went through without an approval: %q", final)
	}
	if last := events[len(events)-1]; last.Type != protocol.EventRunCompleted {
		t.Fatalf("the lead's run ended as %s, not with an answer: %v", last.Type, last.Payload)
	}
}
