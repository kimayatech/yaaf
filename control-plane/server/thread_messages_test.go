package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// What is said in a thread is kept: Studio shows it, and the agent's next turn gets it.
func TestThreadKeepsItsMessages(t *testing.T) {
	t.Run("files", func(t *testing.T) {
		e, _ := heldEnv(t)
		talkTwice(t, e)
	})
	t.Run("postgres", func(t *testing.T) {
		db := testDatabase(t)
		st := store.NewPostgresStore(db)
		e, _ := heldInstance(t, st, broker.New(), nil)
		talkTwice(t, e)

		// jsonb can't hold a NUL, which must not cost the message.
		rec, _ := st.GetAgent("agt_talk")
		tr, err := st.CreateThread(rec.ID, "u")
		if err != nil {
			t.Fatal(err)
		}
		say(t, e, tr.ID, rec.ActiveSpec(), "a\x00b \\u0000")
		if got, err := st.ThreadMessages(tr.ID); err != nil || len(got[tr.ID]) != 2 || got[tr.ID][0].Content != "ab \\u0000" {
			t.Errorf("with a NUL: %+v %v", got, err)
		}
	})
}

type unreadableStore struct{ store.Repository }

func (unreadableStore) ThreadMessages(...string) (map[string][]protocol.CanonicalMessage, error) {
	return nil, errors.New("connection reset")
}

// A failed read must not pass for a new or a deleted thread.
func TestUnreadableThreadMessages(t *testing.T) {
	e, _ := heldEnv(t)
	threadID := talkTwice(t, e)
	rec, _ := e.srv.Store.GetAgent("agt_talk")
	e.srv.Store = unreadableStore{e.srv.Store}
	for _, path := range []string{"/v1/threads/" + threadID, "/v1/threads?view=full"} {
		if res, _ := e.do(http.MethodGet, path, "", nil); res.StatusCode != http.StatusInternalServerError {
			t.Errorf("GET %s: %d", path, res.StatusCode)
		}
	}
	run := e.srv.launchRun(threadID, rec.ActiveSpec(), "", "Still there?", "")
	if got := ended(t, e, run); got.Status != "failed" || !strings.Contains(got.Error, "earlier messages") {
		t.Errorf("run: %s %q", got.Status, got.Error)
	}
}

// The transcript is read from events, and a customer's cluster can put anything in those.
func TestClusterEventsStayInTheirThread(t *testing.T) {
	try := func(t *testing.T, e *testEnv) {
		cmds := connectCluster(t, e, "east")
		sp := spec.AgentSpec{
			Metadata:     spec.AgentMetadata{ID: "agt_byoc", Name: "byoc"},
			Instructions: spec.InstructionsSpec{System: "hi"},
			Runtime:      spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo", ClusterID: "east"},
		}
		rec, err := e.srv.Store.CreateAgent(sp)
		if err != nil {
			t.Fatal(err)
		}
		other, err := e.srv.Store.CreateThread(rec.ID, "someone else")
		if err != nil {
			t.Fatal(err)
		}
		taken := e.srv.Store.AppendEvent(protocol.CanonicalEvent{ThreadID: other.ID, Type: protocol.EventMessageDelta}).ID
		tr, err := e.srv.Store.CreateThread(rec.ID, "u")
		if err != nil {
			t.Fatal(err)
		}
		turn := func(prompt, runError string, events ...protocol.CanonicalEvent) RunRecord {
			run := e.srv.launchRun(tr.ID, rec.ActiveSpec(), "", prompt, "")
			select {
			case <-cmds:
			case <-time.After(5 * time.Second):
				t.Fatal("run was not dispatched")
			}
			for _, ev := range events {
				if code := postFleet(t, e, "/v1/fleet/runs/"+run.ID+"/events", ev); code != http.StatusAccepted {
					t.Fatalf("post %s: %d", ev.Type, code)
				}
			}
			if code := postFleet(t, e, "/v1/fleet/runs/"+run.ID+"/done", map[string]any{"error": runError}); code != http.StatusOK {
				t.Fatalf("post done: %d", code)
			}
			return ended(t, e, run)
		}
		if got := turn("one", "it broke"); got.Status != "failed" {
			t.Errorf("first turn: %s", got.Status)
		}
		// No finalText, another thread's ID and an event ID that exists already.
		if got := turn("two", "",
			protocol.CanonicalEvent{Type: protocol.EventMessageDelta, Payload: map[string]any{"delta": "reply"}},
			protocol.CanonicalEvent{ID: taken, RunID: "run_x", ThreadID: other.ID, AgentID: "agt_x", Harness: "x", Type: protocol.EventRunCompleted},
		); got.Status != "completed" {
			t.Errorf("second turn: %s %s", got.Status, got.Error)
		}
		got, err := e.srv.Store.ThreadMessages(tr.ID, other.ID)
		want := map[string][]protocol.CanonicalMessage{tr.ID: {
			{Role: "user", Content: "one"},
			{Role: "user", Content: "two"},
			{Role: "assistant", Content: "reply", Harness: "demo", Model: "demo"},
		}}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("messages: %v\n got %+v\nwant %+v", err, got, want)
		}
		if evs := e.srv.Store.ListEvents(other.ID, 0); len(evs) != 1 {
			t.Errorf("the other thread got events: %+v", evs)
		}
	}
	t.Run("files", func(t *testing.T) { try(t, newTestEnvWithRuns(t)) })
	t.Run("postgres", func(t *testing.T) {
		e, _ := heldInstance(t, store.NewPostgresStore(testDatabase(t)), broker.New(), nil)
		try(t, e)
	})
}

func TestRecentMessages(t *testing.T) {
	msg := func(n int) protocol.CanonicalMessage {
		return protocol.CanonicalMessage{Role: "user", Content: strings.Repeat("é", n/2)}
	}
	half := maxHandoffBytes/2 - handoffLabelBytes
	for name, c := range map[string]struct {
		all           []protocol.CanonicalMessage
		kept, omitted int
	}{
		"none":         {nil, 0, 0},
		"all fit":      {[]protocol.CanonicalMessage{msg(half), msg(half)}, 2, 0},
		"oldest go":    {[]protocol.CanonicalMessage{msg(2), msg(half), msg(half)}, 2, 1},
		"no gaps":      {[]protocol.CanonicalMessage{msg(2), msg(half + 2), msg(half)}, 1, 2},
		"last too big": {[]protocol.CanonicalMessage{msg(2), msg(3 * half)}, 1, 1},
	} {
		got, omitted := recentMessages(c.all)
		size := 0
		for _, m := range got {
			size += len(m.Content) + handoffLabelBytes
		}
		if len(got) != c.kept || omitted != c.omitted || size > maxHandoffBytes+len("…") {
			t.Errorf("%s: kept %d (%d bytes), left out %d", name, len(got), size, omitted)
		}
	}
}

func get(t *testing.T, e *testEnv, path string, into any) {
	t.Helper()
	res, body := e.do(http.MethodGet, path, "", nil)
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, into); err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %v", path, res.StatusCode, err)
	}
}

// ended waits until everything about a run is written.
func ended(t *testing.T, e *testEnv, run *RunRecord) RunRecord {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		for _, ev := range e.srv.Store.ListRunEvents(run.ThreadID, run.ID) {
			if ev.Type == protocol.EventRunCompleted || ev.Type == protocol.EventRunFailed {
				rec, _ := e.srv.getRun(run.ID)
				return rec
			}
		}
	}
	t.Fatal("the run didn't finish")
	return RunRecord{}
}

func say(t *testing.T, e *testEnv, threadID string, sp spec.AgentSpec, prompt string) string {
	t.Helper()
	rec := ended(t, e, e.srv.launchRun(threadID, sp, "", prompt, ""))
	if rec.Status != "completed" {
		t.Fatalf("the run %s: %s", rec.Status, rec.Error)
	}
	return rec.FinalText
}

func talkTwice(t *testing.T, e *testEnv) (threadID string) {
	t.Helper()
	rec, err := e.srv.Store.CreateAgent(spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_talk", Name: "talk"},
		Instructions: spec.InstructionsSpec{System: "hi"},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := e.srv.Store.CreateThread(rec.ID, "u")
	if err != nil {
		t.Fatal(err)
	}
	first := say(t, e, tr.ID, rec.ActiveSpec(), "Are you open on Sunday?")
	second := say(t, e, tr.ID, rec.ActiveSpec(), "And on Monday?")
	if !strings.Contains(second, "already has 1 earlier message") {
		t.Errorf("the second turn didn't get the first one: %q", second)
	}

	var got store.ThreadRecord
	get(t, e, "/v1/threads/"+tr.ID, &got)
	want := []protocol.CanonicalMessage{
		{Role: "user", Content: "Are you open on Sunday?"},
		{Role: "assistant", Content: first, Harness: "demo", Model: "demo"},
		{Role: "user", Content: "And on Monday?"},
		{Role: "assistant", Content: second, Harness: "demo", Model: "demo"},
	}
	if !reflect.DeepEqual(got.Messages, want) {
		t.Errorf("messages:\n got %+v\nwant %+v", got.Messages, want)
	}

	for _, view := range []string{"", "?view=full"} {
		var list struct{ Threads []ThreadSummary }
		get(t, e, "/v1/threads"+view, &list)
		if len(list.Threads) != 1 {
			t.Fatalf("GET threads%s: %d threads", view, len(list.Threads))
		}
		th := list.Threads[0]
		if th.MessageCount != 4 || th.LastMessage != truncate(second, 160) || (len(th.Messages) == 4) != (view != "") {
			t.Errorf("threads%s: %d messages, %d sent, last %q", view, th.MessageCount, len(th.Messages), th.LastMessage)
		}
	}
	return tr.ID
}
