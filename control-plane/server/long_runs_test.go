package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/fleet"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

func longEnv(t *testing.T) (*testEnv, *heldDriver, spec.AgentSpec) {
	t.Helper()
	e, d := heldEnv(t)
	d.name = "local-docker"
	e.persistIn(enterprise.NewMemoryPersistence())
	return e, d, e.longAgent("agt_long", defaultTenant)
}

func (e *testEnv) longAgent(id, tenant string) spec.AgentSpec {
	e.t.Helper()
	rec, err := e.srv.Store.CreateAgent(spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: id, Name: id, Labels: map[string]string{"tenantId": tenant}},
		Instructions: spec.InstructionsSpec{System: "hi"},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6", LongRunning: true},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return rec.ActiveSpec()
}

func (e *testEnv) say(run, id, text string, header ...string) (int, map[string]any) {
	e.t.Helper()
	resp, out := e.do(http.MethodPost, "/v1/runs/"+run+"/messages", "", map[string]any{"content": text, "messageId": id}, header...)
	return resp.StatusCode, out
}

func TestMessageToARun(t *testing.T) {
	e, d, sp := longEnv(t)
	run := e.launch(sp)
	if !run.LongRunning {
		t.Errorf("%+v", run)
	}
	d.nextStart(t)
	for range 2 { // the second is a repeat
		if code, out := e.say(run.ID, "m1", "also this"); code != http.StatusAccepted || out["messageId"] != "m1" {
			t.Fatalf("%d %v", code, out)
		}
	}
	if code, _ := e.say(run.ID, "m2", "  "); code != http.StatusBadRequest {
		t.Errorf("an empty message: %d", code)
	}
	if n := e.countEvents(run.ThreadID, protocol.EventUserMessage); n != 1 {
		t.Errorf("%d events", n)
	}
	said, err := e.srv.Store.ThreadMessages(run.ThreadID)
	if msgs := said[run.ThreadID]; err != nil || len(msgs) != 2 || msgs[1].Role != "user" || msgs[1].Content != "also this" {
		t.Errorf("%v %v", said, err)
	}
	close(d.finish)
	e.waitStatus(run.ID, "completed")
	if code, out := e.say(run.ID, "m3", "too late"); code != http.StatusConflict || out["code"] != codeRunEnded {
		t.Errorf("after the end: %d %v", code, out)
	}
}

func TestOnlyLongRunningRunsTakeMessages(t *testing.T) {
	e, d := heldEnv(t)
	run := e.launch(e.tenantAgent("agt_1", defaultTenant))
	d.nextStart(t)
	if code, out := e.say(run.ID, "", "hello"); code != http.StatusConflict || out["code"] != codeNotLongRunning {
		t.Errorf("%d %v", code, out)
	}
}

// restarted is another server on the same data, as after a restart.
func (e *testEnv) restarted(t *testing.T, p enterprise.Persistence) (*testEnv, *heldDriver) {
	t.Helper()
	next, d := heldInstance(t, e.srv.Store, broker.New(), nil)
	d.name = "local-docker"
	next.persistIn(p)
	return next, d
}

func TestALongRunGoesOnAfterARestart(t *testing.T) {
	e, d, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
	d.say = "One. "
	run := e.launch(sp)
	d.nextStart(t)
	if code, out := e.say(run.ID, "m1", "also this"); code != http.StatusAccepted {
		t.Fatalf("%d %v", code, out)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	e.srv.Drain(ctx) // doesn't wait for the run
	if time.Since(start) > 5*time.Second {
		t.Errorf("shutting down took %s", time.Since(start))
	}

	next, nd := e.restarted(t, p)
	nd.say = "Two. "
	nd.during = func(_ context.Context, cmd protocol.StartRunCommand) {
		if cmd.RunID != run.ID || !cmd.Restarted || cmd.Prompt != "hello" {
			t.Errorf("%+v", cmd)
		}
	}
	next.srv.RecoverRuns(ctx, false)
	nd.nextStart(t)
	// The same message again, whose answer was lost.
	if code, out := next.say(run.ID, "m1", "also this"); code != http.StatusAccepted {
		t.Fatalf("%d %v", code, out)
	}
	close(nd.finish)
	rec := next.waitStatus(run.ID, "completed")
	if rec.InputTokens != 240 || rec.OutputTokens != 60 {
		t.Errorf("both parts count: %+v", rec)
	}
	for typ, n := range map[string]int{protocol.EventRunStarted: 1, protocol.EventUserMessage: 1, protocol.EventRunFailed: 0, protocol.EventRunResumed: 1} {
		if got := next.countEvents(run.ThreadID, typ); got != n {
			t.Errorf("%d %s, want %d", got, typ, n)
		}
	}
	for _, ev := range next.srv.Store.ListRunEvents(run.ThreadID, run.ID) {
		if ev.Type == protocol.EventRunResumed && ev.Payload[newServer] != true {
			t.Errorf("%v", ev.Payload)
		}
	}
	if left, _ := p.ListState(stateLongRun); len(left) != 0 {
		t.Errorf("kept: %v", left)
	}
}

// Someone stops a run that no server has at the moment.
func TestStopARunBetweenServers(t *testing.T) {
	e, d, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
	d.say = "So far"
	run := e.launch(sp)
	d.nextStart(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.srv.Drain(ctx)
	if err := p.SaveState(stateRunStop, run.ID, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	next, _ := e.restarted(t, p)
	next.srv.RecoverRuns(ctx, false)
	next.waitStatus(run.ID, "cancelled")
	if rec, _ := next.srv.getRun(run.ID); rec.InputTokens != 120 || rec.FinalText != "So far" {
		t.Errorf("what it had done is lost: %+v", rec)
	}
}

// Two instances look for lost runs. One of them gets the run.
func TestOnlyOneInstanceTakesARun(t *testing.T) {
	e, d, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
	run := e.launch(sp)
	d.nextStart(t)
	raw, _, _ := p.GetState(stateActiveRun, run.ID)
	a, _ := e.restarted(t, p)
	b, _ := e.restarted(t, p)
	if !a.srv.takeOver(p, run.ID, raw, map[string]*longRun{}) || !b.srv.takeOver(p, run.ID, raw, map[string]*longRun{}) {
		t.Fatal("the run would be failed")
	}
	if (a.srv.longRunOf(run.ID) != nil) == (b.srv.longRunOf(run.ID) != nil) {
		t.Error("not exactly one instance has the run")
	}
	// The first one wasn't dead. It notices, and doesn't record an outcome.
	e.srv.recheckOwners()
	for deadline := time.Now().Add(5 * time.Second); e.srv.life.liveRuns() > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first instance still works on the run")
		}
	}
	if rec, _ := a.srv.getRun(run.ID); rec.Status != "running" {
		t.Errorf("%+v", rec)
	}
}

func TestALongRunEndsWithItsBudget(t *testing.T) {
	old := budgetCheck
	budgetCheck = 20 * time.Millisecond
	t.Cleanup(func() { budgetCheck = old })
	e, d, sp := longEnv(t)
	run := e.launch(sp)
	d.nextStart(t)
	d.say = "with usage, from the next run on"
	if resp, out := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"name": "w", "monthlyBudgetUsd": 0.0001}); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %v", resp.StatusCode, out)
	}
	time.Sleep(100 * time.Millisecond)
	if rec, _ := e.srv.getRun(run.ID); rec.Status != "running" {
		t.Fatalf("it cost nothing yet: %+v", rec)
	}
	if code, _ := e.do(http.MethodPost, "/v1/runs/"+run.ID+"/cancel", "", nil); code.StatusCode != http.StatusOK {
		t.Fatal("stop")
	}
	run = e.launch(sp)
	d.nextStart(t)
	if rec := e.waitStatus(run.ID, "failed"); !strings.Contains(rec.Error, "budget") {
		t.Errorf("%+v", rec)
	}
}

// Whoever waits for these runs would not outlive the server.
func TestEvalsAndHelpersAreNotLongRunning(t *testing.T) {
	e, d, sp := longEnv(t)
	tr, err := e.srv.Store.CreateThread(sp.Metadata.ID, "u")
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range []*RunRecord{
		e.srv.launchRunCtx(context.Background(), tr.ID, sp, "p", "", true),
		e.srv.launchRunCtx(context.WithValue(context.Background(), parentRunKey{}, "run_parent"), tr.ID, sp, "p", "", false),
	} {
		if run.LongRunning {
			t.Errorf("%+v", run)
		}
	}
	d.nextStart(t)
	close(d.finish)
}

func TestCustomersRunLongOnTheirOwnClusters(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	e, _ := heldInstance(t, st, broker.New(), nil)
	sp := e.longAgent("agt_1", "acme")
	if err := e.srv.longRunError(sp, true); err != nil {
		t.Errorf("without sign-in there are no customers: %v", err)
	}
	e.srv.Governance.SetEnforceAuth(true)
	if err := e.srv.longRunError(sp, true); err == nil || !strings.Contains(err.Error(), "cluster of your own") {
		t.Error(err)
	}
	if err := e.srv.longRunError(sp, false); err != nil {
		t.Error(err)
	}
}

func TestRequestsLeftOpenAreClosed(t *testing.T) {
	ev := func(typ, call string) protocol.CanonicalEvent {
		return protocol.CanonicalEvent{Type: typ, Payload: map[string]any{"callId": call, "toolName": "t", "name": "n"}}
	}
	var got []protocol.CanonicalEvent
	closeOpenRequests([]protocol.CanonicalEvent{
		ev(protocol.EventApprovalRequired, "a"), ev(protocol.EventApprovalResolved, "a"),
		ev(protocol.EventApprovalRequired, "b"), ev(protocol.EventActionRequired, "c"),
	}, func(ev protocol.CanonicalEvent) { got = append(got, ev) })
	b, _ := json.Marshal(got)
	if len(got) != 2 || strings.Contains(string(b), `"callId":"a"`) {
		t.Errorf("%s", b)
	}
}

// The thread's next message waited for the run when the server stopped, and still does.
func TestAThreadsRunsGoOnInOrder(t *testing.T) {
	for range 6 {
		e, d, sp := longEnv(t)
		p := e.srv.Governance.Persistence()
		first := e.launch(sp)
		d.nextStart(t)
		var rest []string
		for range 3 {
			rest = append(rest, e.srv.launchRun(first.ThreadID, sp, "", "next", "").ID)
			time.Sleep(2 * time.Millisecond)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		e.srv.Drain(ctx)
		next, nd := e.restarted(t, p)
		order := make(chan string, 10)
		nd.during = func(_ context.Context, cmd protocol.StartRunCommand) { order <- cmd.RunID }
		next.srv.RecoverRuns(ctx, false)
		if got := <-order; got != first.ID {
			t.Fatalf("%s went first", got)
		}
		nd.nextStart(t)
		nd.noStart(t, "two of one thread")
		close(nd.finish)
		for _, id := range rest {
			if got := <-order; got != id {
				t.Fatalf("got %s, want %s", got, id)
			}
		}
		for _, id := range append(rest, first.ID) {
			next.waitStatus(id, "completed")
		}
		for _, kind := range []string{stateLongRun, stateLongThread, stateActiveRun} {
			if left, _ := p.ListState(kind); len(left) != 0 {
				t.Errorf("%s kept: %v", kind, left)
			}
		}
		cancel()
	}
}

// Another instance waits with the thread's next message while the run changes hands.
func TestNoRunOvertakesALongRunBetweenServers(t *testing.T) {
	defer func(d time.Duration) { threadCheck = d }(threadCheck)
	threadCheck = 10 * time.Millisecond
	e, d, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
	run := e.launch(sp)
	d.nextStart(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.srv.Drain(ctx)

	other, od := e.restarted(t, p)
	sp.Runtime.LongRunning = false
	later := other.srv.launchRun(run.ThreadID, sp, "", "next", "")
	od.noStart(t, "the thread's long-running run has not ended")
	next, nd := e.restarted(t, p)
	next.srv.failLostRuns(p, func(string) bool { return false })
	nd.nextStart(t)
	od.noStart(t, "the thread's long-running run has not ended")
	close(nd.finish)
	next.waitStatus(run.ID, "completed")
	od.nextStart(t)
	close(od.finish)
	other.waitStatus(later.ID, "completed")
}

// unwritable fails to write a kind of state for a while.
type unwritable struct {
	*enterprise.MemoryPersistence
	kind string
	down atomic.Bool
}

func (f *unwritable) SaveState(kind, id string, data []byte) error {
	if kind == f.kind && f.down.Load() {
		return errors.New("the database is away")
	}
	return f.MemoryPersistence.SaveState(kind, id, data)
}

func TestALongRunThatCouldNotBeRegistered(t *testing.T) {
	for _, back := range []bool{false, true} {
		e, d := heldEnv(t)
		d.name = "local-docker"
		p := &unwritable{MemoryPersistence: enterprise.NewMemoryPersistence(), kind: stateActiveRun}
		e.persistIn(p)
		sp := e.longAgent("agt_long", defaultTenant)
		p.down.Store(true)
		run := e.launch(sp)
		d.nextStart(t)
		if !e.srv.ownsRun(run.ID) {
			t.Fatal("it is this instance's run")
		}
		if back {
			p.down.Store(false)
			e.srv.recheckOwners()
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if _, ok, _ := p.GetState(stateActiveRun, run.ID); ok {
					break
				} else if time.Now().After(deadline) {
					t.Fatal("not registered later")
				}
			}
		}
		close(d.finish)
		e.waitStatus(run.ID, "completed")
		for _, kind := range []string{stateLongRun, stateActiveRun} {
			if left, _ := p.ListState(kind); len(left) != 0 {
				t.Errorf("%s kept: %v", kind, left)
			}
		}
	}
}

func TestLeftoverRecordsAreRemoved(t *testing.T) {
	e, d, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
	run := e.launch(sp)
	d.nextStart(t)
	_ = p.SaveState(stateLongRun, "run_gone", []byte("{}"))
	e.srv.sweepLongRuns()
	if left, _ := p.ListState(stateLongRun); len(left) != 1 || left[run.ID] == nil {
		t.Errorf("%v", left)
	}
	lr := e.srv.longRunOf(run.ID)
	close(d.finish)
	e.waitStatus(run.ID, "completed")
	e.srv.setPlane(lr, "late")
	_ = e.srv.saveLongRun(lr)
	if left, _ := p.ListState(stateLongRun); len(left) != 0 {
		t.Errorf("written after its end: %v", left)
	}
}

// A run that starts while its instance shuts down is handed over like the others.
func TestALongRunStartedWhileShuttingDown(t *testing.T) {
	e, _, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.srv.life.mu.Lock()
	e.srv.life.draining = true
	e.srv.life.mu.Unlock()
	run := e.launch(sp)
	e.srv.life.waitIdle(ctx)
	next, nd := e.restarted(t, p)
	next.srv.RecoverRuns(ctx, false)
	nd.nextStart(t)
	close(nd.finish)
	next.waitStatus(run.ID, "completed")
}

// The database is away while the run ends. The thread is free again afterwards.
func TestAThreadIsFreeAfterAnOutage(t *testing.T) {
	defer func(d time.Duration) { threadCheck = d }(threadCheck)
	threadCheck = 10 * time.Millisecond
	e, d, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
	run := e.launch(sp)
	d.nextStart(t)
	registered, _, _ := p.GetState(stateActiveRun, run.ID)
	close(d.finish)
	e.waitStatus(run.ID, "completed")
	// What an outage leaves behind.
	leave := func() {
		_ = p.SaveState(stateActiveRun, run.ID, registered)
		_ = p.SaveState(stateLongRun, run.ID, []byte("{}"))
		e.srv.takeThread(run.ThreadID, run.ID)
	}
	leave()
	next := e.srv.launchRun(run.ThreadID, sp, "", "next", "")
	e.waitStatus(next.ID, "completed")
	leave()
	e.srv.sweepLongRuns()
	for _, kind := range []string{stateActiveRun, stateLongRun, stateLongThread} {
		if left, _ := p.ListState(kind); len(left) != 0 {
			t.Errorf("%s kept: %v", kind, left)
		}
	}
}

func TestWaitingMessagesKeepTheirOrder(t *testing.T) {
	defer func(d time.Duration) { threadCheck = d }(threadCheck)
	threadCheck = 20 * time.Millisecond
	e, d, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
	run := e.launch(sp)
	d.nextStart(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.srv.Drain(ctx)

	next, nd := e.restarted(t, p)
	order := make(chan string, 10)
	nd.during = func(_ context.Context, cmd protocol.StartRunCommand) { order <- cmd.RunID }
	close(nd.finish)
	sp.Runtime.LongRunning = false
	want := []string{run.ID}
	for range 4 {
		want = append(want, next.srv.launchRun(run.ThreadID, sp, "", "next", "").ID)
		time.Sleep(10 * time.Millisecond)
	}
	next.srv.failLostRuns(p, func(string) bool { return false })
	for i, id := range want {
		select {
		case got := <-order:
			if got != id {
				t.Fatalf("number %d is %s, want %s", i, got, id)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("number %d never started", i)
		}
	}
}

// All messages to a run have to fit in one command to the agent plane.
func TestMessagesToARunAreBounded(t *testing.T) {
	e, d, sp := longEnv(t)
	run := e.launch(sp)
	d.nextStart(t)
	text := strings.Repeat("<", maxRunMessage) // six bytes each in JSON
	if code, out := e.say(run.ID, "m1", text); code != http.StatusAccepted {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := e.say(run.ID, "m2", text); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("%d %v", code, out)
	}
	if code, out := e.say(run.ID, "m3", "short"); code != http.StatusAccepted {
		t.Fatalf("%d %v", code, out)
	}
}

// Messages that are on their way at the same time count too.
func TestParallelMessagesToARunAreBounded(t *testing.T) {
	e, d, sp := longEnv(t)
	run := e.launch(sp)
	d.nextStart(t)
	lr := e.srv.longRunOf(run.ID)
	lr.mu.Lock()
	send := lr.send
	lr.send = func(ctx context.Context, m protocol.UserMessage) error {
		time.Sleep(100 * time.Millisecond)
		return send(ctx, m)
	}
	lr.mu.Unlock()
	text := strings.Repeat("<", maxRunMessage)
	var accepted atomic.Int32
	var all sync.WaitGroup
	for i := range 6 {
		all.Go(func() {
			if e.srv.deliverMessage(t.Context(), runMessage{RunID: run.ID, Message: protocol.UserMessage{ID: string(rune('a' + i)), Text: text}}).Taken {
				accepted.Add(1)
			}
		})
	}
	all.Wait()
	if accepted.Load() != 1 {
		t.Errorf("%d were taken", accepted.Load())
	}
}

// The first instance died, or could not write, between taking the thread and noting that
// the run had begun. The thread's next message already waits on the second one.
func TestATakenOverRunDoesNotQueueBehindItsThread(t *testing.T) {
	defer func(d time.Duration) { threadCheck = d }(threadCheck)
	threadCheck = 10 * time.Millisecond
	e, d, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
	run := e.launch(sp)
	d.nextStart(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.srv.Drain(ctx)
	raw, _, _ := p.GetState(stateLongRun, run.ID)
	var rec longRunRecord
	if err := json.Unmarshal(raw, &rec); err != nil || !rec.Begun {
		t.Fatalf("%v %s", err, raw)
	}
	rec.Begun = false
	raw, _ = json.Marshal(rec)
	_ = p.SaveState(stateLongRun, run.ID, raw)

	next, nd := e.restarted(t, p)
	got := make(chan protocol.StartRunCommand, 5)
	nd.during = func(_ context.Context, cmd protocol.StartRunCommand) { got <- cmd }
	later := next.srv.launchRun(run.ThreadID, sp, "", "next", "")
	nd.noStart(t, "the thread is taken")
	next.srv.failLostRuns(p, func(string) bool { return false })
	nd.nextStart(t)
	select {
	case cmd := <-got:
		if cmd.RunID != run.ID || cmd.Handoff != nil {
			t.Errorf("its own prompt is history: %+v", cmd.Handoff)
		}
	case <-time.After(5 * time.Second):
		t.Error("nothing to look at")
	}
	close(nd.finish)
	next.waitStatus(run.ID, "completed")
	next.waitStatus(later.ID, "completed")
	if n := next.countEvents(run.ThreadID, protocol.EventRunStarted); n != 2 {
		t.Errorf("%d starts of two runs", n)
	}
}

func TestTimesOfARun(t *testing.T) {
	start := time.Now()
	at := func(m int, typ, call string) protocol.CanonicalEvent {
		return protocol.CanonicalEvent{Type: typ, Timestamp: start.Add(time.Duration(m) * time.Minute), Payload: map[string]any{"callId": call}}
	}
	total, idle := timesOf([]protocol.CanonicalEvent{
		at(0, protocol.EventRunStarted, ""), at(1, protocol.EventApprovalRequired, "a"), at(2, protocol.EventActionRequired, "b"),
		at(5, protocol.EventApprovalResolved, "a"), at(6, protocol.EventActionResolved, "b"), at(8, protocol.EventApprovalRequired, "c"), at(9, protocol.EventMessageDelta, ""),
	}, true)
	if total != 9*time.Minute || idle != 6*time.Minute {
		t.Errorf("%s, idle %s", total, idle)
	}
}

// Between two instances nobody works on the built-in cluster.
func TestTimeWithoutAServerIsIdle(t *testing.T) {
	start := time.Now()
	at := func(m int, typ string) protocol.CanonicalEvent {
		return protocol.CanonicalEvent{Type: typ, Timestamp: start.Add(time.Duration(m) * time.Minute)}
	}
	evs := []protocol.CanonicalEvent{at(0, protocol.EventRunStarted), at(5, protocol.EventMessageDelta), at(605, protocol.EventRunResumed), at(608, protocol.EventRunResumed), at(610, protocol.EventMessageDelta)}
	evs[2].Payload = map[string]any{newServer: true}
	evs[3].Payload = map[string]any{"sandbox": 3} // after a crash, while it worked
	for onBuiltIn, want := range map[bool]time.Duration{true: 600 * time.Minute, false: 0} {
		if total, idle := timesOf(evs, onBuiltIn); total != 610*time.Minute || idle != want {
			t.Errorf("%s, idle %s", total, idle)
		}
	}
}

func TestPromptIndex(t *testing.T) {
	user := func(s string) protocol.CanonicalMessage { return protocol.CanonicalMessage{Role: "user", Content: s} }
	reply := protocol.CanonicalMessage{Role: "assistant", Content: "ok"}
	said := protocol.CanonicalEvent{Type: protocol.EventUserMessage}
	for name, c := range map[string]struct {
		msgs   []protocol.CanonicalMessage
		events []protocol.CanonicalEvent
		want   int
	}{
		"last":                {[]protocol.CanonicalMessage{user("go on"), reply, user("go on")}, nil, 2},
		"said again":          {[]protocol.CanonicalMessage{user("go on"), reply, user("go on"), user("go on")}, []protocol.CanonicalEvent{said}, 2},
		"said something else": {[]protocol.CanonicalMessage{user("a"), reply, user("go on"), user("b")}, []protocol.CanonicalEvent{said}, 2},
		"not there":           {[]protocol.CanonicalMessage{user("go on"), reply, user("a")}, nil, 3},
	} {
		if got := promptIndex(c.msgs, "go on", c.events); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}

// Messages that never arrived don't use up what a run may get.
func TestLostMessagesDoNotCount(t *testing.T) {
	e, d, sp := longEnv(t)
	run := e.launch(sp)
	d.nextStart(t)
	lr := e.srv.longRunOf(run.ID)
	lr.mu.Lock()
	send := lr.send
	lr.send = func(context.Context, protocol.UserMessage) error {
		return fmt.Errorf("cluster is %w", fleet.ErrNotConnected)
	}
	lr.mu.Unlock()
	text := strings.Repeat("<", maxRunMessage)
	for range 4 {
		if code, out := e.say(run.ID, "", text); code != http.StatusServiceUnavailable || out["messageId"] == "" {
			t.Fatalf("%d %v", code, out)
		}
	}
	lr.mu.Lock()
	lr.send = send
	lr.mu.Unlock()
	if code, out := e.say(run.ID, "m1", text); code != http.StatusAccepted {
		t.Errorf("%d %v", code, out)
	}
}
