package server

import (
	"encoding/json"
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
		threadID, want := talkTwice(t, e)

		// A database from before thread_messages gets the same messages from its events.
		if _, err := db.Exec(`DROP TABLE thread_messages`); err != nil {
			t.Fatal(err)
		}
		// Twice, as every start does.
		for range 2 {
			if err := store.AutoMigrate(db); err != nil {
				t.Fatal(err)
			}
		}
		if tr, ok := st.GetThread(threadID); !ok || !reflect.DeepEqual(tr.Messages, want) {
			t.Errorf("after the migration: %v\n got %+v\nwant %+v", ok, tr.Messages, want)
		}
	})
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

func talkTwice(t *testing.T, e *testEnv) (threadID string, messages []protocol.CanonicalMessage) {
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
	say := func(prompt string) string {
		run := e.srv.launchRun(tr.ID, rec.ActiveSpec(), prompt, "")
		deadline := time.Now().Add(20 * time.Second)
		for {
			// The thread is free again once everything about the turn is written.
			if got, _ := e.srv.getRun(run.ID); got.Status == "completed" {
				for _, ev := range e.srv.Store.ListRunEvents(tr.ID, run.ID) {
					if ev.Type == protocol.EventRunCompleted {
						return got.FinalText
					}
				}
			} else if got.Status == "failed" {
				t.Fatalf("the run failed: %s", got.Error)
			}
			if time.Now().After(deadline) {
				t.Fatal("the run didn't finish")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	first := say("Are you open on Sunday?")
	second := say("And on Monday?")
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
	return tr.ID, want
}
