package channels

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// slackRecorder is a Slack that keeps what it is sent, and can be slow to take a message.
func slackRecorder(t *testing.T, hold <-chan struct{}) (*httptest.Server, chan map[string]any) {
	t.Helper()
	got := make(chan map[string]any, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["method"] = strings.TrimPrefix(r.URL.Path, "/")
		if body["method"] == "chat.postMessage" && hold != nil {
			<-hold
		}
		got <- body
		_, _ = w.Write([]byte(`{"ok":true,"ts":"17.42"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func approvalsGateway(t *testing.T, api string) *Gateway {
	t.Helper()
	g := NewGateway(nil, nil, nil)
	if _, err := g.ConfigureSlack(SlackConfig{SigningSecret: "s", BotToken: "xoxb", APIBaseURL: api, DefaultAgentID: "agt_1"}); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestApprovalsChannelIsAnID(t *testing.T) {
	g := approvalsGateway(t, "http://slack.invalid")
	for _, bad := range []string{"#approvals", "approvals", "U0123ABCD", "C01 23", "c0123abcd"} {
		if err := g.SetApprovalsChannel(DefaultWorkspace, bad); err == nil {
			t.Errorf("%q was taken as a channel id", bad)
		}
	}
	for _, good := range []string{"C0123ABCD", " G0PRIVATE1 ", ""} {
		if err := g.SetApprovalsChannel(DefaultWorkspace, good); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
	if err := g.SetApprovalsChannel("ws_none", "C0123ABCD"); err != ErrNotConfigured {
		t.Errorf("a workspace without Slack: %v", err)
	}
}

// Without a channel nothing is posted, and another workspace's channel hears nothing.
func TestApprovalsGoToTheirOwnWorkspacesChannel(t *testing.T) {
	srv, got := slackRecorder(t, nil)
	g := approvalsGateway(t, srv.URL)
	n := ApprovalNotice{RunID: "run_1", CallID: "call_1", ToolName: "crm:delete"}
	g.AnnounceApproval(DefaultWorkspace, n)
	if err := g.SetApprovalsChannel(DefaultWorkspace, "C0123ABCD"); err != nil {
		t.Fatal(err)
	}
	g.AnnounceApproval("ws_other", n)
	select {
	case m := <-got:
		t.Fatalf("Slack got %v", m)
	case <-time.After(50 * time.Millisecond):
	}
	g.AnnounceApproval(DefaultWorkspace, n)
	if m := <-got; m["method"] != "chat.postMessage" || m["channel"] != "C0123ABCD" {
		t.Fatalf("Slack got %v", m)
	}
	g.ApprovalAnswered("run_1", "call_1", false, "timed out waiting for approval")
	if m := <-got; m["method"] != "chat.update" || m["ts"] != "17.42" || !strings.Contains(m["text"].(string), "*Rejected* (timed out waiting for approval)") {
		t.Fatalf("Slack got %v", m)
	}
	// One answer, one update.
	g.ApprovalAnswered("run_1", "call_1", true, "")
	select {
	case m := <-got:
		t.Fatalf("Slack got %v", m)
	case <-time.After(50 * time.Millisecond):
	}
}

// An answer that comes while Slack is still taking the message isn't lost: the message
// shows the outcome as soon as it is there.
func TestAnswerBeforeSlackTookTheMessage(t *testing.T) {
	hold := make(chan struct{})
	srv, got := slackRecorder(t, hold)
	g := approvalsGateway(t, srv.URL)
	if err := g.SetApprovalsChannel(DefaultWorkspace, "C0123ABCD"); err != nil {
		t.Fatal(err)
	}
	posted := make(chan struct{})
	go func() {
		g.AnnounceApproval(DefaultWorkspace, ApprovalNotice{RunID: "run_1", CallID: "call_1", ToolName: "crm:delete", AgentName: "ops"})
		close(posted)
	}()
	for {
		g.mu.RLock()
		_, on := g.approvalPosts["run_1|call_1"]
		g.mu.RUnlock()
		if on {
			break
		}
		time.Sleep(time.Millisecond)
	}
	g.ApprovalAnswered("run_1", "call_1", true, slackReasonPrefix+"U1")
	close(hold)
	<-posted
	if m := <-got; m["method"] != "chat.postMessage" {
		t.Fatalf("Slack got %v", m)
	}
	if m := <-got; m["method"] != "chat.update" || !strings.Contains(m["text"].(string), "*Approved* by <@U1>: `crm:delete` for agent `ops`") {
		t.Fatalf("Slack got %v", m)
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if len(g.approvalPosts) != 0 {
		t.Errorf("kept %v", g.approvalPosts)
	}
}
