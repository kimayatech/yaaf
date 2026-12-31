package channels

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
)

// slackRecorder is a Slack that keeps what it is sent, and can be slow to take a message.
func slackRecorder(t *testing.T, hold <-chan struct{}) (*httptest.Server, chan map[string]any) {
	t.Helper()
	got := make(chan map[string]any, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{}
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

// Loading a stored config sets the approvals channel it holds, also to none: that is how a
// restarted instance, and every other running one, gets the channel.
func TestStoredConfigCarriesTheApprovalsChannel(t *testing.T) {
	srv, _ := slackRecorder(t, nil)
	first := approvalsGateway(t, srv.URL)
	if err := first.SetApprovalsChannel(DefaultWorkspace, "C0123ABCD"); err != nil {
		t.Fatal(err)
	}
	stored, _ := first.ConfigsFor(DefaultWorkspace)
	raw, _ := json.Marshal(stored)
	load := func(g *Gateway, raw []byte) {
		t.Helper()
		var c SlackConfig
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		if _, err := g.ConfigureSlack(c); err != nil {
			t.Fatal(err)
		}
	}
	channelOf := func(g *Gateway) string {
		c, _ := g.ConfigsFor(DefaultWorkspace)
		return c.ApprovalsChannel
	}

	restarted := NewGateway(nil, nil, nil)
	load(restarted, raw)
	if got := channelOf(restarted); got != "C0123ABCD" {
		t.Fatalf("after a restart the channel is %q", got)
	}
	// Another running instance had another channel, and then the channel is turned off.
	running := approvalsGateway(t, srv.URL)
	_ = running.SetApprovalsChannel(DefaultWorkspace, "C0OLDOLD")
	load(running, raw)
	if got := channelOf(running); got != "C0123ABCD" {
		t.Fatalf("a running instance has %q", got)
	}
	_ = first.SetApprovalsChannel(DefaultWorkspace, "")
	stored, _ = first.ConfigsFor(DefaultWorkspace)
	raw, _ = json.Marshal(stored)
	load(running, raw)
	if got := channelOf(running); got != "" {
		t.Fatalf("turned off, a running instance still has %q", got)
	}
	if _, err := running.ConfigureSlack(SlackConfig{SigningSecret: "s", BotToken: "xoxb", APIBaseURL: srv.URL, ApprovalsChannel: "#approvals"}); err == nil {
		t.Fatal("a config with a channel name was accepted")
	}
}

func TestCheckApprovalsChannelSaysWhySlackRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":false,"error":"not_in_channel"}`))
	}))
	t.Cleanup(srv.Close)
	g := approvalsGateway(t, srv.URL)
	err := g.CheckApprovalsChannel(DefaultWorkspace, "C0123ABCD")
	if err == nil || !strings.Contains(err.Error(), "isn't in that channel") || !strings.Contains(err.Error(), "not_in_channel") {
		t.Fatalf("got %v", err)
	}
	if err := g.CheckApprovalsChannel(DefaultWorkspace, "approvals"); err == nil {
		t.Fatal("a name passed for an id")
	}
}

func TestReservedApprovalReason(t *testing.T) {
	if !ReservedApprovalReason("Resolved in Slack by U123") || !ReservedApprovalReason("  Resolved in Slack by anyone") || ReservedApprovalReason("looks fine") {
		t.Fatal("wrong")
	}
}

// A press on a request that no longer waits never erases what the message says.
func TestALatePressLeavesTheMessageAlone(t *testing.T) {
	srv, got := slackRecorder(t, nil)
	g := NewGateway(nil, broker.New(), noRuns{})
	if _, err := g.ConfigureSlack(SlackConfig{SigningSecret: "s", BotToken: "xoxb", APIBaseURL: srv.URL, DefaultAgentID: "agt_1"}); err != nil {
		t.Fatal(err)
	}
	if err := g.SetApprovalsChannel(DefaultWorkspace, "C0123ABCD"); err != nil {
		t.Fatal(err)
	}
	cfg, _ := g.ConfigsFor(DefaultWorkspace)
	cfg.workspace = DefaultWorkspace
	press := func(run string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"type": "block_actions", "user": map[string]any{"id": "U2"},
			"actions":   []map[string]any{{"action_id": "yaaf_approve", "value": run + "|call_1"}},
			"container": map[string]any{"channel_id": "C0123ABCD", "message_ts": "17.42"},
		})
		if err := g.dispatchSlackInteractionPayload(cfg, raw); err != nil {
			t.Fatal(err)
		}
	}

	// Answered where this instance didn't see it, and the message shows no buttons now (the
	// recorder's history is empty): only the person who pressed is told.
	press("run_elsewhere")
	if m := <-got; m["method"] != "conversations.history" {
		t.Fatalf("Slack got %v", m)
	}
	if m := <-got; m["method"] != "chat.postEphemeral" || m["user"] != "U2" || !strings.Contains(m["text"].(string), "no longer waiting") {
		t.Fatalf("Slack got %v", m)
	}

	// This instance posted the request and the answer is on its way: nothing is sent, and
	// the outcome still reaches the message.
	g.AnnounceApproval(DefaultWorkspace, ApprovalNotice{RunID: "run_1", CallID: "call_1", ToolName: "crm:delete"})
	<-got
	press("run_1")
	select {
	case m := <-got:
		t.Fatalf("Slack got %v", m)
	case <-time.After(50 * time.Millisecond):
	}
	g.ApprovalAnswered("run_1", "call_1", true, slackReasonPrefix+"U1")
	if m := <-got; m["method"] != "chat.update" || !strings.Contains(m["text"].(string), "*Approved* by <@U1>") {
		t.Fatalf("Slack got %v", m)
	}
	// After the answer, a press shows the same outcome again.
	press("run_1")
	if m := <-got; m["method"] != "chat.update" || !strings.Contains(m["text"].(string), "*Approved* by <@U1>") {
		t.Fatalf("Slack got %v", m)
	}
}

func TestFollowingARun(t *testing.T) {
	g := NewGateway(nil, nil, nil)
	stop1, stop2 := g.followRun("run_1"), g.followRun("run_1")
	stop1()
	if !g.Following("run_1") || g.Following("run_2") {
		t.Fatal("wrong while one conversation still follows")
	}
	stop2()
	if g.Following("run_1") {
		t.Fatal("still followed")
	}
}

// After a restart no instance tracks a message. A press on a request that has ended takes
// the buttons off it and keeps what it said.
func TestALatePressAfterARestartClearsTheButtons(t *testing.T) {
	updates := make(chan map[string]any, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/conversations.history") {
			if r.URL.Query().Get("latest") != "17.42" || r.URL.Query().Get("channel") != "C0123ABCD" {
				t.Errorf("history asked for %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"ok":true,"messages":[{"ts":"17.42","blocks":[
				{"type":"section","text":{"type":"mrkdwn","text":"*Approval needed:* ` + "`crm:delete`" + `"}},
				{"type":"actions","elements":[{"action_id":"yaaf_approve"},{"action_id":"yaaf_reject"}]}]}]}`))
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		body["method"] = strings.TrimPrefix(r.URL.Path, "/")
		updates <- body
		_, _ = w.Write([]byte(`{"ok":true,"ts":"17.42"}`))
	}))
	t.Cleanup(srv.Close)
	g := NewGateway(nil, broker.New(), noRuns{})
	if _, err := g.ConfigureSlack(SlackConfig{SigningSecret: "s", BotToken: "xoxb", APIBaseURL: srv.URL, ApprovalsChannel: "C0123ABCD"}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := g.ConfigsFor(DefaultWorkspace)
	cfg.workspace = DefaultWorkspace
	raw, _ := json.Marshal(map[string]any{
		"type": "block_actions", "user": map[string]any{"id": "U2"},
		"actions":   []map[string]any{{"action_id": "yaaf_approve", "value": "run_old|call_1"}},
		"container": map[string]any{"channel_id": "C0123ABCD", "message_ts": "17.42"},
	})
	if err := g.dispatchSlackInteractionPayload(cfg, raw); err != nil {
		t.Fatal(err)
	}
	m := <-updates
	text, _ := m["text"].(string)
	if m["method"] != "chat.update" || !strings.Contains(text, "*Approval needed:* `crm:delete`") || !strings.Contains(text, "no longer waiting") {
		t.Fatalf("Slack got %v", m)
	}
	if blocks, _ := m["blocks"].([]any); len(blocks) != 1 {
		t.Fatalf("the buttons are still there: %v", m)
	}
}

func init() { latePressWait = 50 * time.Millisecond }

// Two people press at almost the same moment and reach two instances. The second
// instance tracks nothing, and the first shows the outcome a moment later. The
// second waits before it reads the message, so it finds the outcome and leaves it.
func TestALatePressWaitsForAnOutcomeOnItsWay(t *testing.T) {
	var answered atomic.Bool
	calls := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/")
		if method == "conversations.history" {
			if answered.Load() {
				_, _ = w.Write([]byte(`{"ok":true,"messages":[{"ts":"17.42","blocks":[
					{"type":"section","text":{"type":"mrkdwn","text":"Approved by <@U1>"}}]}]}`))
			} else {
				_, _ = w.Write([]byte(`{"ok":true,"messages":[{"ts":"17.42","blocks":[
					{"type":"section","text":{"type":"mrkdwn","text":"*Approval needed:*"}},
					{"type":"actions","elements":[{"action_id":"yaaf_approve"}]}]}]}`))
			}
			return
		}
		calls <- method
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	g := NewGateway(nil, broker.New(), noRuns{})
	if _, err := g.ConfigureSlack(SlackConfig{SigningSecret: "s", BotToken: "xoxb", APIBaseURL: srv.URL, ApprovalsChannel: "C0123ABCD"}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := g.ConfigsFor(DefaultWorkspace)
	cfg.workspace = DefaultWorkspace
	raw, _ := json.Marshal(map[string]any{
		"type": "block_actions", "user": map[string]any{"id": "U2"},
		"actions":   []map[string]any{{"action_id": "yaaf_approve", "value": "run_old|call_1"}},
		"container": map[string]any{"channel_id": "C0123ABCD", "message_ts": "17.42"},
	})
	start := time.Now()
	if err := g.dispatchSlackInteractionPayload(cfg, raw); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 40*time.Millisecond {
		t.Errorf("the press was answered after %s; Slack must not wait for the check", time.Since(start))
	}
	answered.Store(true) // the other instance shows the outcome during the wait
	select {
	case method := <-calls:
		if method != "chat.postEphemeral" {
			t.Fatalf("Slack got %s; the outcome must stay as it is", method)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the person who pressed was told nothing")
	}
}

func TestApprovalsShowTheWholeCall(t *testing.T) {
	command := map[string]any{"command": "echo `rm -rf .` <x &\n```\u202e\r", "timeoutSec": 5}
	const tick = "\u200b`\u200b"
	if got, want := slackArgs("workspace_bash", command), "\n```echo "+tick+"rm -rf ."+tick+" &lt;x &amp;\n"+tick+tick+tick+"\\u{202e}\\u{d}```"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if got := slackArgs("crm__run", command); !strings.Contains(got, `"timeoutSec":5`) || !strings.Contains(got, "rm -rf") {
		t.Errorf("another tool: %q", got)
	}
	long := map[string]any{"command": strings.Repeat("&", 5000) + "rm"}
	if got := slackArgs("Bash", long); len(got) > 2900 || !strings.Contains(got, "cut off") {
		t.Errorf("%d bytes: %q", len(got), got)
	}
	for n := range 7 {
		got := slackArgs("Bash", map[string]any{"command": strings.Repeat("`", n) + "x" + strings.Repeat("`", n)})
		if strings.Count(got, "``") != 2 {
			t.Errorf("%d backquotes end the block: %q", n, got)
		}
	}
	if got := slackArgs("Bash", map[string]any{"command": strings.Repeat("`", 5000)}); len(got) > 2900 {
		t.Errorf("%d bytes", len(got))
	}
	if got := slackArgs("Bash", nil); got != "" {
		t.Errorf("without arguments: %q", got)
	}
	card, _ := json.Marshal(teamsArgs("Bash", long))
	if blocks := teamsArgs("Bash", map[string]any{"command": "ls [a](b)"}); len(blocks) != 1 || !strings.Contains(string(card), "cut off") {
		t.Errorf("%v\n%s", blocks, card)
	}
}

type staffRuns struct{ noRuns }

func (staffRuns) RunStaffApprovals(string) bool { return true }

// A run whose approvals belong to the team is answered only in the approvals channel:
// a press in the conversation with the agent is refused and the call keeps waiting.
func TestStaffApprovalsAreAnsweredOnlyInTheApprovalsChannel(t *testing.T) {
	srv, got := slackRecorder(t, nil)
	b := broker.New()
	g := NewGateway(nil, b, staffRuns{})
	if _, err := g.ConfigureSlack(SlackConfig{SigningSecret: "s", BotToken: "xoxb", APIBaseURL: srv.URL, DefaultAgentID: "agt_1"}); err != nil {
		t.Fatal(err)
	}
	if err := g.SetApprovalsChannel(DefaultWorkspace, "C0123ABCD"); err != nil {
		t.Fatal(err)
	}
	cfg, _ := g.ConfigsFor(DefaultWorkspace)
	cfg.workspace = DefaultWorkspace
	press := func(channel string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"type": "block_actions", "user": map[string]any{"id": "U2"},
			"actions":   []map[string]any{{"action_id": "yaaf_approve", "value": "run_1|call_1"}},
			"container": map[string]any{"channel_id": channel, "message_ts": "17.42"},
		})
		if err := g.dispatchSlackInteractionPayload(cfg, raw); err != nil {
			t.Fatal(err)
		}
	}
	type answer struct {
		approved bool
		err      error
	}
	asked := make(chan answer, 1)
	go func() {
		ok, _, err := b.RequestApproval(context.Background(), "run_1", "call_1", "crm:delete", nil)
		asked <- answer{ok, err}
	}()

	// In the conversation, until the call waits and the press is refused.
	deadline := time.Now().Add(5 * time.Second)
	for refused := false; !refused; {
		press("D0DIRECT")
		select {
		case m := <-got:
			if m["method"] != "chat.postEphemeral" || m["user"] != "U2" || !strings.Contains(m["text"].(string), "Only the team") {
				t.Fatalf("Slack got %v", m)
			}
			refused = true
		case a := <-asked:
			t.Fatalf("a press in the conversation answered the call: %+v", a)
		case <-time.After(20 * time.Millisecond):
			if time.Now().After(deadline) {
				t.Fatal("the press was never refused")
			}
		}
	}
	select {
	case a := <-asked:
		t.Fatalf("a refused press answered the call: %+v", a)
	case <-time.After(50 * time.Millisecond):
	}

	// In the approvals channel it counts.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		press("C0123ABCD")
		select {
		case a := <-asked:
			if a.err != nil || !a.approved {
				t.Fatalf("the team's answer: %+v", a)
			}
			return
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the team's press never answered the call")
		}
	}
}
