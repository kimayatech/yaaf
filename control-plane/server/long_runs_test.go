package server

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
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
	if left, _ := p.ListState(stateLongRun); len(left) != 0 {
		t.Errorf("kept: %v", left)
	}
}

// Someone stops a run that no server has at the moment.
func TestStopARunBetweenServers(t *testing.T) {
	e, d, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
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
	if !a.srv.takeOver(p, run.ID, raw) || !b.srv.takeOver(p, run.ID, raw) {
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
