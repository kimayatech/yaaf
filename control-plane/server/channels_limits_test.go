package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/channels"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

func TestChannelRunsHonourEndUserLimits(t *testing.T) {
	e := newTestEnvWithRuns(t)
	_, a := e.do(http.MethodPost, "/v1/agents", "", agentBody("slack-bot"))
	id := a["id"].(string)
	if _, err := e.srv.Store.PromoteAgent(id, "prod", 1); err != nil {
		t.Fatal(err)
	}
	e.srv.Governance.UpdateWorkspace(enterprise.Workspace{EndUserLimits: &enterprise.EndUserLimits{RunsPerMinute: 1}})
	tr, err := e.srv.Store.CreateThread(id, "slack:U123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.StartThreadRun(tr.ID, "hi"); err != nil {
		t.Fatalf("first channel run: %v", err)
	}
	_, err = e.srv.StartThreadRun(tr.ID, "again")
	if !errors.Is(err, channels.ErrRateLimited) {
		t.Fatalf("second channel run within a minute: %v, want ErrRateLimited", err)
	}
}

// A run that a Slack or Teams message started is marked, and only such a run is left out of
// the approvals channel: a run started through the API in a thread that began in Slack has
// nobody in that conversation following it.
func TestOnlyRunsFromAChannelSkipTheApprovalsChannel(t *testing.T) {
	e := newTestEnv(t)
	posts := make(chan string, 4)
	slack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts <- r.URL.Path
		_, _ = w.Write([]byte(`{"ok":true,"ts":"17.42"}`))
	}))
	defer slack.Close()
	if _, err := e.srv.Channels.ConfigureSlack(channels.SlackConfig{SigningSecret: "s", BotToken: "xoxb", APIBaseURL: slack.URL}); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Channels.SetApprovalsChannel(channels.DefaultWorkspace, "C0123ABCD"); err != nil {
		t.Fatal(err)
	}
	pa := broker.PendingApproval{RunID: "run_1", CallID: "call_1", ToolName: "crm:delete"}
	stop := e.srv.Channels.FollowRunForTest("run_1")
	e.srv.announceApproval(RunRecord{ID: "run_1", ThreadID: "thr_1", FromChannel: true}, pa)
	select {
	case p := <-posts:
		t.Fatalf("a run its conversation follows was posted: %s", p)
	case <-time.After(200 * time.Millisecond):
	}
	// No conversation follows the run any more, as after a restart: the channel hears of it.
	stop()
	e.srv.announceApproval(RunRecord{ID: "run_1", ThreadID: "thr_1", FromChannel: true}, pa)
	select {
	case <-posts:
	case <-time.After(5 * time.Second):
		t.Fatal("a run no conversation follows any more was not posted")
	}
	e.srv.announceApproval(RunRecord{ID: "run_1", ThreadID: "thr_1"}, pa)
	select {
	case <-posts:
	case <-time.After(5 * time.Second):
		t.Fatal("a run from the API was not posted")
	}

	// StartThreadRun is how Slack and Teams start runs.
	r := newTestEnvWithRuns(t)
	_, a := r.do(http.MethodPost, "/v1/agents", "", agentBody("slack-bot"))
	agent := a["id"].(string)
	if _, err := r.srv.Store.PromoteAgent(agent, "prod", 1); err != nil {
		t.Fatal(err)
	}
	tr, err := r.srv.Store.CreateThread(agent, "slack:U1")
	if err != nil {
		t.Fatal(err)
	}
	e = r
	id, err := e.srv.StartThreadRun(tr.ID, "hi")
	if err != nil {
		t.Fatal(err)
	}
	if rec, ok := e.srv.getRun(id); !ok || !rec.FromChannel {
		t.Fatalf("the run a channel started isn't marked: %+v", rec)
	}
}
