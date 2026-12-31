package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// An agent leaves its approvals to the workspace's team. The person it works for is told
// the call waits and can't answer it, with their token or with a button in their own Slack
// conversation. The approvals channel hears of it, and a press there lets the run go on.
func TestE2E_StaffOnlyApprovals(t *testing.T) {
	env := setupTestEnv(t)
	type call struct {
		method string
		body   map[string]any
	}
	calls := make(chan call, 16)
	slackMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls <- call{strings.TrimPrefix(r.URL.Path, "/"), body}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"ts":"1700000000.0042"}`))
	}))
	defer slackMock.Close()
	next := func(method string) map[string]any {
		t.Helper()
		select {
		case c := <-calls:
			if c.method != method {
				t.Fatalf("Slack got %s %v, want %s", c.method, c.body, method)
			}
			return c.body
		case <-time.After(15 * time.Second):
			t.Fatalf("Slack got no %s", method)
			return nil
		}
	}

	agentID := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "note-taker"},
		Instructions: spec.InstructionsSpec{System: "Keep notes."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		Tools: spec.ToolsSpec{MCPServers: []spec.MCPServerSpec{{
			Name: "notebook", URL: env.sims.NotebookMCPURL(), Auth: spec.MCPAuthSpec{Type: "none"},
		}}},
		Policies: spec.PoliciesSpec{Approvals: spec.ApprovalPolicy{
			RequireApprovalFor: []string{"notebook:add_note"},
			Approvers:          spec.ApproversStaff,
		}},
	}, http.StatusCreated)["id"].(string)

	const signingSecret = "slack-test-signing-secret"
	env.postJSON("/v1/channels/slack/config", map[string]any{
		"signingSecret": signingSecret, "botToken": "xoxb-test-bot-token", "apiBaseUrl": slackMock.URL, "defaultAgentId": agentID,
	}, http.StatusOK)
	env.putJSON("/v1/channels/slack/approvals", map[string]any{"channel": "C0APPROVALS"}, http.StatusOK)
	next("chat.postMessage") // the line the app posts when the channel is saved

	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "dana"}, http.StatusCreated)["id"].(string)
	token := env.postJSON("/v1/auth/end-user-token", map[string]any{"endUserId": "dana", "agentIds": []string{agentID}, "environment": "dev"}, http.StatusOK)["token"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)
	run := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": `call tool: notebook__add_note {"text":"milk"}`}, http.StatusAccepted)
	runID := run["runId"].(string)

	// The conversation's own event says who answers.
	var callID string
	for timeout := time.After(30 * time.Second); callID == ""; {
		select {
		case ev := <-stream:
			if ev.RunID != runID || ev.Type != protocol.EventApprovalRequired {
				continue
			}
			if ev.Payload["approvers"] != "staff" {
				t.Fatalf("the event doesn't say the team answers: %v", ev.Payload)
			}
			callID, _ = ev.Payload["callId"].(string)
		case <-timeout:
			t.Fatal("the call never asked for approval")
		}
	}

	// Dana can't answer it herself.
	body, _ := json.Marshal(map[string]any{"approved": true})
	req, _ := http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/runs/"+runID+"/approvals/"+callID, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var refusal map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&refusal)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || refusal["code"] != "staff_approval" {
		t.Fatalf("dana's own answer: %d %v, want 403 staff_approval", resp.StatusCode, refusal)
	}

	// The team's channel was asked.
	post := next("chat.postMessage")
	blocks, _ := post["blocks"].([]any)
	if post["channel"] != "C0APPROVALS" || len(blocks) != 2 {
		t.Fatalf("the request in the approvals channel: %v", post)
	}
	value, _ := blocks[1].(map[string]any)["elements"].([]any)[0].(map[string]any)["value"].(string)
	if value != runID+"|"+callID {
		t.Fatalf("approve button value %q", value)
	}

	press := func(channel string) {
		t.Helper()
		interaction, _ := json.Marshal(map[string]any{
			"type":      "block_actions",
			"user":      map[string]any{"id": "U_DANA"},
			"actions":   []map[string]any{{"action_id": "yaaf_approve", "value": value}},
			"container": map[string]any{"channel_id": channel, "message_ts": "1700000000.0042"},
		})
		form := []byte("payload=" + url.QueryEscape(string(interaction)))
		ts, sig := signSlackBody(signingSecret, time.Now().Unix(), form)
		req, _ := http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/channels/slack/interactions", bytes.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Slack-Request-Timestamp", ts)
		req.Header.Set("X-Slack-Signature", sig)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("pressing the button: %v %v", err, resp)
		}
		resp.Body.Close()
	}

	// A button pressed anywhere but the approvals channel doesn't count.
	press("D0DANA")
	told := next("chat.postEphemeral")
	if text, _ := told["text"].(string); told["channel"] != "D0DANA" || told["user"] != "U_DANA" || !strings.Contains(text, "Only the team") {
		t.Fatalf("what the person who pressed was told: %v", told)
	}
	waits, err := http.Get(env.cpSrv.URL + "/v1/approvals")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Approvals []map[string]any `json:"approvals"`
	}
	_ = json.NewDecoder(waits.Body).Decode(&list)
	waits.Body.Close()
	if len(list.Approvals) != 1 || list.Approvals[0]["callId"] != callID {
		t.Fatalf("the call no longer waits after a refused press: %v", list.Approvals)
	}

	// In the approvals channel it does.
	press("C0APPROVALS")
	final := finalTextOf(waitForRunCompletion(t, stream, runID, nil))
	if !strings.Contains(final, "1 notes in notebook-") {
		t.Fatalf("the run after the approval: %q", final)
	}

	// A run that starts in Slack asks the team too. Its own conversation only hears that
	// the call waits, and gets no buttons.
	env.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)
	mention, _ := json.Marshal(map[string]any{
		"type": "event_callback",
		"event": map[string]any{
			"type": "app_mention", "user": "U_DANA", "channel": "C_SUPPORT", "ts": "1700000100.0001",
			"text": `<@U_YAAF_BOT> call tool: notebook__add_note {"text":"eggs"}`,
		},
	})
	ts, sig := signSlackBody(signingSecret, time.Now().Unix(), mention)
	req, _ = http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/channels/slack/events", bytes.NewReader(mention))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", sig)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the Slack message: %v %v", err, resp)
	} else {
		resp.Body.Close()
	}
	var waiting, asked bool
	for deadline := time.After(30 * time.Second); !waiting || !asked; {
		select {
		case c := <-calls:
			if c.method != "chat.postMessage" {
				continue
			}
			text, _ := c.body["text"].(string)
			switch c.body["channel"] {
			case "C_SUPPORT":
				if c.body["blocks"] != nil {
					t.Fatalf("the conversation got buttons: %v", c.body)
				}
				if strings.Contains(text, "Waiting for the team to approve") {
					waiting = true
				}
			case "C0APPROVALS":
				blocks, _ := c.body["blocks"].([]any)
				if len(blocks) != 2 {
					t.Fatalf("the request in the approvals channel: %v", c.body)
				}
				value, _ = blocks[1].(map[string]any)["elements"].([]any)[0].(map[string]any)["value"].(string)
				asked = true
			}
		case <-deadline:
			t.Fatalf("the conversation heard of it: %v, the approvals channel was asked: %v", waiting, asked)
		}
	}
	press("C0APPROVALS")
	for deadline := time.After(30 * time.Second); ; {
		select {
		case c := <-calls:
			if text, _ := c.body["text"].(string); c.method == "chat.postMessage" && c.body["channel"] == "C_SUPPORT" && strings.Contains(text, "notes in notebook-") {
				return
			}
		case <-deadline:
			t.Fatal("the Slack conversation never got the reply after the team approved")
		}
	}
}
