package channels

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// oneRun starts run_1, which goes on until over is set.
type oneRun struct {
	thread chan string
	over   atomic.Bool
}

func (r *oneRun) StartThreadRun(threadID, _ string) (string, error) {
	r.thread <- threadID
	return "run_1", nil
}
func (r *oneRun) RunTenant(string) string       { return "ws" }
func (r *oneRun) RunOver(string) bool           { return r.over.Load() }
func (r *oneRun) RunStaffApprovals(string) bool { return false }

type relayEnv struct {
	*testing.T
	g      *Gateway
	st     *store.Store
	br     *broker.Broker
	run    *oneRun
	posts  chan string
	thread string
}

// startRelay sends a message in Slack or Teams, whose run then goes on.
func startRelay(t *testing.T, channel string, slot, check time.Duration) *relayEnv {
	t.Helper()
	e := &relayEnv{T: t, br: broker.New(), run: &oneRun{thread: make(chan string, 1)}, posts: make(chan string, 20)}
	platform := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		e.posts <- r.Header.Get("Authorization") + " " + string(b)
		_, _ = w.Write([]byte(`{"ok":true,"ts":"1.1"}`))
	}))
	t.Cleanup(platform.Close)
	var err error
	if e.st, err = store.New(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.CreateAgent(spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "agt_1", Name: "a"}, Instructions: spec.InstructionsSpec{System: "hi"},
		Runtime: spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"},
	}); err != nil {
		t.Fatal(err)
	}
	g := NewGateway(e.st, e.br, e.run)
	e.g = g
	g.SetAllowPrivateURLs(true)
	g.slotTime, g.relayCheckEvery = slot, check
	if channel == "slack" {
		cfg, err := g.ConfigureSlackFor("ws", SlackConfig{SigningSecret: "s", BotToken: "xoxb-old", APIBaseURL: platform.URL, DefaultAgentID: "agt_1"})
		if err != nil {
			t.Fatal(err)
		}
		if err := g.dispatchSlackEventPayload(&cfg, []byte(`{"type":"event_callback","event":{"type":"message","user":"U1","text":"hi","channel":"C1","ts":"1.0"}}`)); err != nil {
			t.Fatal(err)
		}
	} else {
		if _, err := g.ConfigureTeams(TeamsConfig{AppID: "app", DefaultAgentID: "agt_1"}); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(map[string]any{"type": "message", "text": "hi", "serviceUrl": platform.URL, "conversation": map[string]any{"id": "c"}, "from": map[string]any{"id": "u"}})
		w := httptest.NewRecorder()
		g.HandleTeamsMessages(w, httptest.NewRequest("POST", "/v1/channels/teams/messages", bytes.NewReader(b)))
		if w.Code != http.StatusAccepted {
			t.Fatalf("teams message: %d %s", w.Code, w.Body)
		}
	}
	e.thread = <-e.run.thread
	return e
}

func (e *relayEnv) store(typ string, payload map[string]any) protocol.CanonicalEvent {
	return e.st.AppendEvent(protocol.CanonicalEvent{RunID: "run_1", ThreadID: e.thread, Type: typ, Payload: payload})
}

func (e *relayEnv) wantPost(part string) {
	e.Helper()
	select {
	case p := <-e.posts:
		if !strings.Contains(p, part) {
			e.Fatalf("posted %s, want %q", p, part)
		}
	case <-time.After(5 * time.Second):
		e.Fatalf("nothing was posted, want %q", part)
	}
}

func (e *relayEnv) wantDone() {
	e.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	e.g.WaitRelays(ctx)
	if e.g.Relaying() || len(e.posts) > 0 {
		e.Fatalf("still relaying: %v, unexpected posts: %d", e.g.Relaying(), len(e.posts))
	}
}

// The conversation hears of requests and of the answer however long the run takes, and
// the message gives its slot back before that.
func TestConversationsFollowLongRuns(t *testing.T) {
	for _, channel := range []string{"slack", "teams"} {
		t.Run(channel, func(t *testing.T) {
			e := startRelay(t, channel, 20*time.Millisecond, 20*time.Millisecond)
			time.Sleep(200 * time.Millisecond)
			e.g.mu.Lock()
			slots := len(e.g.relaySlots)
			e.g.mu.Unlock()
			if slots != 0 {
				t.Error("a run that takes long still counts toward the limit on messages")
			}
			if !e.g.Following("run_1") {
				t.Error("the conversation stopped following its run")
			}
			e.br.Publish(e.store(protocol.EventApprovalRequired, map[string]any{"callId": "c1", "toolName": "crm:delete"}))
			e.wantPost("crm:delete")
			time.Sleep(200 * time.Millisecond) // the checks must not show it again
			e.br.Publish(e.store(protocol.EventRunCompleted, map[string]any{"finalText": "all done"}))
			e.wantPost("all done")
			e.wantDone()
		})
	}
}

func TestConversationsGetWhatTheSubscriptionMissed(t *testing.T) {
	e := startRelay(t, "slack", time.Minute, 20*time.Millisecond)
	e.store(protocol.EventApprovalRequired, map[string]any{"callId": "c1", "toolName": "crm:delete"})
	e.wantPost("crm:delete")
	e.store(protocol.EventRunFailed, map[string]any{"error": "out of time"})
	e.wantPost("Agent run failed: out of time")
	e.wantDone()
}

func TestConversationsHearOfDroppedEventsAtOnce(t *testing.T) {
	e := startRelay(t, "slack", time.Minute, time.Hour)
	for i := range 2000 {
		e.br.Publish(protocol.CanonicalEvent{RunID: "run_1", ThreadID: e.thread, Type: protocol.EventMessageDelta, Payload: map[string]any{"delta": fmt.Sprint(i)}})
	}
	e.br.Publish(e.store(protocol.EventRunCompleted, map[string]any{"finalText": "all done"}))
	e.wantPost("all done")
	e.wantDone()
}

func TestConversationsHearThatNoAnswerWillCome(t *testing.T) {
	e := startRelay(t, "slack", time.Minute, 20*time.Millisecond)
	e.run.over.Store(true)
	e.wantPost("couldn't get its answer")
	e.wantDone()

	e = startRelay(t, "slack", time.Minute, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.g.WaitRelays(ctx)
	e.wantPost("yaaf restarted")
	e.wantDone()
}

// The answer goes out with the token of that moment, not the one the run started with.
func TestAnswersUseTheCurrentToken(t *testing.T) {
	e := startRelay(t, "slack", time.Minute, 20*time.Millisecond)
	if _, err := e.g.ConfigureSlackFor("ws", SlackConfig{BotToken: "xoxb-new", APIBaseURL: e.g.slack["ws"].APIBaseURL, DefaultAgentID: "agt_1"}); err != nil {
		t.Fatal(err)
	}
	e.br.Publish(e.store(protocol.EventRunCompleted, map[string]any{"finalText": "all done"}))
	e.wantPost("Bearer xoxb-new")
	e.wantDone()
}

// A request missed before the first event that arrived is still shown.
func TestConversationsHearOfARequestMissedAtTheStart(t *testing.T) {
	e := startRelay(t, "slack", time.Minute, 50*time.Millisecond)
	e.store(protocol.EventApprovalRequired, map[string]any{"callId": "c1", "toolName": "crm:delete"})
	e.br.Publish(e.store(protocol.EventMessageDelta, map[string]any{"delta": "x"}))
	e.wantPost("crm:delete")
	e.br.Publish(e.store(protocol.EventRunCompleted, map[string]any{"finalText": "all done"}))
	e.wantPost("all done")
	e.wantDone()
}

// A request the conversation can't be shown is handed on, so that someone hears of it.
func TestRequestsThatCannotBeShownAreHandedOn(t *testing.T) {
	e := startRelay(t, "slack", time.Minute, time.Hour)
	failed := make(chan ApprovalNotice, 1)
	e.g.OnAskFailed = func(_ string, n ApprovalNotice) { failed <- n }
	e.g.mu.Lock()
	delete(e.g.slack, "ws")
	e.g.mu.Unlock()
	e.br.Publish(e.store(protocol.EventApprovalRequired, map[string]any{"callId": "c1", "toolName": "crm:delete"}))
	select {
	case n := <-failed:
		if n.RunID != "run_1" || n.CallID != "c1" || n.ToolName != "crm:delete" {
			t.Fatalf("handed on %+v", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nobody hears of the request")
	}
	e.br.Publish(e.store(protocol.EventRunCompleted, nil))
	e.wantDone()
}

// The address of a Teams conversation was vouched for by the signer of that time. The
// password that comes with another signer must not go there; a new password alone may.
func TestNewTeamsCredentialsStayAwayFromOldAddresses(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateAgent(spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "agt_1", Name: "a"}, Instructions: spec.InstructionsSpec{System: "hi"},
		Runtime: spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"},
	}); err != nil {
		t.Fatal(err)
	}
	ms := newFakeTeams(t)
	for name, c := range map[string]struct {
		cfg     TeamsConfig
		replies int
	}{
		"new password": {TeamsConfig{AppID: "app", AppPassword: "new", OpenIDMetadataURL: ms.URL + "/openid"}, 1},
		"new signer":   {TeamsConfig{AppID: "app", AppPassword: "new", OpenIDMetadataURL: ms.URL + "/other"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			run := &oneRun{thread: make(chan string, 1)}
			br := broker.New()
			g := NewGateway(st, br, run)
			g.TeamsLoginURL = ms.URL
			g.SetAllowPrivateURLs(true)
			if _, err := g.ConfigureTeams(TeamsConfig{AppID: "app", AppPassword: "old", OpenIDMetadataURL: ms.URL + "/openid", DefaultAgentID: "agt_1"}); err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(map[string]any{"type": "message", "text": "hi", "serviceUrl": ms.URL, "conversation": map[string]any{"id": "conv1"}, "from": map[string]any{"id": "u"}})
			r := httptest.NewRequest("POST", "/v1/channels/teams/messages", bytes.NewReader(b))
			r.Header.Set("Authorization", ms.token("app", ms.URL))
			w := httptest.NewRecorder()
			g.HandleTeamsMessages(w, r)
			if w.Code != http.StatusAccepted {
				t.Fatalf("teams message: %d %s", w.Code, w.Body)
			}
			thread := <-run.thread
			if _, err := g.ConfigureTeams(c.cfg); err != nil {
				t.Fatal(err)
			}
			br.Publish(st.AppendEvent(protocol.CanonicalEvent{RunID: "run_1", ThreadID: thread, Type: protocol.EventRunCompleted, Payload: map[string]any{"finalText": "done"}}))
			g.relays.Wait()
			if len(ms.logins) != c.replies || len(ms.replies) != c.replies {
				t.Fatalf("%d sign-ins and %d replies, want %d", len(ms.logins), len(ms.replies), c.replies)
			}
			for range c.replies {
				if login := <-ms.logins; !strings.HasSuffix(login, " new") {
					t.Fatalf("signed in with %q", login)
				}
				<-ms.replies
			}
		})
	}
}
