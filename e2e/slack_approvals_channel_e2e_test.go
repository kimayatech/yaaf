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

	"github.com/kimayatech/yaaf/spec"
)

// A run that wasn't started from Slack waits for a person. The workspace's approvals
// channel hears of it, someone there approves it with the button, the run goes on, and the
// message says who answered.
func TestE2E_ApprovalsInASlackChannel(t *testing.T) {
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
		if body["channel"] == "C0NOTINVITED" {
			_, _ = w.Write([]byte(`{"ok":false,"error":"not_in_channel"}`))
			return
		}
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
		Policies: spec.PoliciesSpec{Approvals: spec.ApprovalPolicy{RequireApprovalFor: []string{"notebook:add_note"}}},
	}, http.StatusCreated)["id"].(string)

	const signingSecret = "slack-test-signing-secret"
	env.postJSON("/v1/channels/slack/config", map[string]any{
		"signingSecret": signingSecret, "botToken": "xoxb-test-bot-token", "apiBaseUrl": slackMock.URL, "defaultAgentId": agentID,
	}, http.StatusOK)
	// A channel's name is not its id.
	env.putJSON("/v1/channels/slack/approvals", map[string]any{"channel": "#approvals"}, http.StatusBadRequest)
	if got := env.putJSON("/v1/channels/slack/approvals", map[string]any{"channel": "C0APPROVALS"}, http.StatusOK); got["approvalsChannel"] != "C0APPROVALS" {
		t.Fatalf("status after setting the channel: %v", got)
	}
	// The app posts a line there first, so a channel it can't post to is found out now.
	if hello := next("chat.postMessage"); hello["channel"] != "C0APPROVALS" || hello["blocks"] != nil {
		t.Fatalf("the first message: %v", hello)
	}
	refused := env.putJSON("/v1/channels/slack/approvals", map[string]any{"channel": "C0NOTINVITED"}, http.StatusBadRequest)
	if msg, _ := refused["error"].(string); !strings.Contains(msg, "isn't in that channel") || !strings.Contains(msg, "not_in_channel") {
		t.Fatalf("a channel the app isn't in: %v", refused)
	}
	next("chat.postMessage")
	// Saving the credentials again keeps it.
	env.postJSON("/v1/channels/slack/config", map[string]any{
		"signingSecret": signingSecret, "botToken": "xoxb-test-bot-token", "apiBaseUrl": slackMock.URL, "defaultAgentId": agentID,
	}, http.StatusOK)

	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "dana"}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)
	run := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": `call tool: notebook__add_note {"text":"<milk> & eggs"}`}, http.StatusAccepted)
	runID := run["runId"].(string)

	post := next("chat.postMessage")
	if post["channel"] != "C0APPROVALS" {
		t.Fatalf("posted to %v", post["channel"])
	}
	blocks, _ := post["blocks"].([]any)
	if len(blocks) != 2 {
		t.Fatalf("message: %v", post)
	}
	asked, _ := blocks[0].(map[string]any)["text"].(map[string]any)["text"].(string)
	for _, want := range []string{"Approval needed", "add_note", "note-taker", `{"text":"&lt;milk&gt; &amp; eggs"}`} {
		if !strings.Contains(asked, want) {
			t.Errorf("the message doesn't say %q: %s", want, asked)
		}
	}
	approve := blocks[1].(map[string]any)["elements"].([]any)[0].(map[string]any)
	if approve["action_id"] != "yaaf_approve" || !strings.HasPrefix(approve["value"].(string), runID+"|") {
		t.Fatalf("approve button: %v", approve)
	}

	press := func(value string) {
		t.Helper()
		interaction, _ := json.Marshal(map[string]any{
			"type":      "block_actions",
			"user":      map[string]any{"id": "U_LEAD"},
			"actions":   []map[string]any{{"action_id": "yaaf_approve", "value": value}},
			"container": map[string]any{"channel_id": "C0APPROVALS", "message_ts": "1700000000.0042"},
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
	press(approve["value"].(string))

	// The run goes on, and the message loses its buttons and names who answered.
	final := finalTextOf(waitForRunCompletion(t, stream, runID, nil))
	if !strings.Contains(final, "1 notes in notebook-") {
		t.Fatalf("the run after the approval: %q", final)
	}
	update := next("chat.update")
	if text, _ := update["text"].(string); update["ts"] != "1700000000.0042" || !strings.Contains(text, "Approved") || !strings.Contains(text, "<@U_LEAD>") {
		t.Fatalf("the message after the answer: %v", update)
	}
	if b, _ := update["blocks"].([]any); len(b) != 1 {
		t.Fatalf("the buttons are still there: %v", update)
	}

	// The audit log names the Slack user who pressed the button.
	audit, err := http.Get(env.cpSrv.URL + "/v1/audit")
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	_, _ = log.ReadFrom(audit.Body)
	audit.Body.Close()
	if !strings.Contains(log.String(), "slack:U_LEAD") || !strings.Contains(log.String(), runID+"/") {
		t.Errorf("the audit log doesn't name who approved run %s: %.600s", runID, log.String())
	}

	// A second press finds nothing waiting. The message still says who answered.
	press(approve["value"].(string))
	if text, _ := next("chat.update")["text"].(string); !strings.Contains(text, "Approved") || !strings.Contains(text, "<@U_LEAD>") {
		t.Fatalf("after a second press: %q", text)
	}

	// With the channel turned off, the next approval is asked for in Studio only.
	env.putJSON("/v1/channels/slack/approvals", map[string]any{"channel": ""}, http.StatusOK)
	run = env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": `call tool: notebook__add_note {"text":"tea"}`}, http.StatusAccepted)
	var callID string
	for deadline := time.Now().Add(15 * time.Second); callID == "" && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		var listed struct {
			Approvals []map[string]any `json:"approvals"`
		}
		if resp, err := http.Get(env.cpSrv.URL + "/v1/approvals"); err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&listed)
			resp.Body.Close()
		}
		for _, a := range listed.Approvals {
			if a["runId"] == run["runId"] {
				callID, _ = a["callId"].(string)
			}
		}
	}
	if callID == "" {
		t.Fatal("the second run never waited for an approval")
	}
	// An answer through the API can't word its reason like a press in Slack, which would
	// put someone else's name on the message.
	env.postJSON("/v1/runs/"+run["runId"].(string)+"/approvals/"+callID, map[string]any{"approved": true, "reason": "Resolved in Slack by U_OTHER"}, http.StatusBadRequest)
	env.postJSON("/v1/runs/"+run["runId"].(string)+"/approvals/"+callID, map[string]any{"approved": false, "reason": "not today"}, http.StatusOK)
	waitForRunCompletion(t, stream, run["runId"].(string), nil)
	select {
	case c := <-calls:
		t.Fatalf("Slack heard of an approval after the channel was turned off: %s %v", c.method, c.body)
	case <-time.After(300 * time.Millisecond):
	}
}
