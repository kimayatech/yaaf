package e2e_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

// An agent calls a function of the app that sent the message, on every harness, and only
// when that app said it can run it.
func TestE2E_AppActions(t *testing.T) {
	env := setupTestEnv(t)
	for _, h := range []struct{ harness, model string }{
		{"claude-agent-sdk", "claude-sonnet-4-6"}, {"openai-agents-sdk", "gpt-5.4"}, {"pi", "pi-oss-120b"},
	} {
		t.Run(h.harness, func(t *testing.T) {
			agent := env.postJSON("/v1/agents", map[string]any{
				"metadata":     map[string]any{"name": "actions-" + h.harness},
				"instructions": map[string]any{"system": "Use the app."},
				"runtime":      map[string]any{"harness": h.harness, "model": h.model},
				"tools": map[string]any{"appActions": []map[string]any{{
					"name": "open_record", "description": "Open a record in the app",
					"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}}},
				}}},
			}, http.StatusCreated)
			thread := env.postJSON("/v1/threads", map[string]any{"agentId": agent["id"], "endUserId": "u"}, http.StatusCreated)["id"].(string)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			stream := env.openSSE(ctx, thread, 0)

			run := env.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": "open record", "appActions": []string{"open_record"}}, http.StatusAccepted)
			events := waitForRunCompletion(t, stream, run["runId"].(string), func(ev protocol.CanonicalEvent) {
				if ev.Type != protocol.EventActionRequired {
					return
				}
				if args, _ := ev.Payload["args"].(map[string]any); ev.Payload["name"] != "open_record" || args["id"] != "ACME-7" {
					t.Errorf("action: %v", ev.Payload)
				}
				env.postJSON("/v1/runs/"+ev.RunID+"/actions/"+ev.Payload["callId"].(string), map[string]any{"output": map[string]any{"opened": "ACME-7"}}, http.StatusOK)
			})
			assertHasEvent(t, events, protocol.EventActionRequired)
			assertHasEvent(t, events, protocol.EventActionResolved)
			if text := finalTextOf(events); !strings.Contains(text, "opened") {
				t.Fatalf("the agent didn't get the app's answer: %s", text)
			}

			run = env.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": "open record"}, http.StatusAccepted)
			for ev := range stream { // the simulated model asks anyway, which some harnesses fail on
				if ev.RunID != run["runId"] {
					continue
				}
				if ev.Type == protocol.EventActionRequired {
					t.Fatal("an app that can't run the action was asked to")
				}
				if ev.Type == protocol.EventRunCompleted || ev.Type == protocol.EventRunFailed {
					return
				}
			}
			t.Fatal("the stream ended before the run")
		})
	}
}
