package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

func (e *testEnv) send(t *testing.T, thread, auth string) string {
	t.Helper()
	resp, out := e.do(http.MethodPost, "/v1/threads/"+thread+"/messages", "", map[string]any{"content": "hi"}, "Authorization", auth)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("send: %d %v", resp.StatusCode, out)
	}
	return out["runId"].(string)
}

func TestStopARun(t *testing.T) {
	e, d := heldEnv(t)
	d.say = "So far"
	p := enterprise.NewMemoryPersistence()
	e.persistIn(p)
	agent := e.newAgent(t, "a")
	auth := e.endUserToken(t, "u", agent)
	thread := e.newThread(t, agent, auth)
	run := e.send(t, thread, auth)
	d.nextStart(t)

	// Someone else's user can't stop it, and neither can a viewer's key.
	other := e.endUserToken(t, "someone-else", agent)
	if resp, out := e.do(http.MethodPost, "/v1/runs/"+run+"/cancel", "", nil, "Authorization", other); resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusNotFound {
		t.Fatalf("another user stopped the run: %d %v", resp.StatusCode, out)
	}
	_, made := e.do(http.MethodPost, "/v1/api-keys", "", map[string]any{"name": "viewer", "role": "viewer"})
	viewer, _ := made["secret"].(string)
	if viewer == "" {
		t.Fatalf("viewer key: %v", made)
	}
	if resp, out := e.do(http.MethodPost, "/v1/runs/"+run+"/cancel", viewer, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a viewer stopped the run: %d %v", resp.StatusCode, out)
	}
	if rec, _ := e.srv.getRun(run); rec.Status != "running" {
		t.Fatalf("run after a refused stop: %+v", rec)
	}

	resp, out := e.do(http.MethodPost, "/v1/runs/"+run+"/cancel", "", nil, "Authorization", auth)
	if resp.StatusCode != http.StatusOK || out["status"] != "cancelled" || out["finalText"] != "So far" {
		t.Fatalf("stop: %d %v", resp.StatusCode, out)
	}
	if out["error"] != nil && out["error"] != "" {
		t.Fatalf("a stopped run has an error: %v", out["error"])
	}
	// The model calls it had finished are counted.
	if rec, _ := e.srv.getRun(run); rec.InputTokens != 120 || rec.OutputTokens != 30 {
		t.Fatalf("tokens of the stopped run: %d in, %d out", rec.InputTokens, rec.OutputTokens)
	}
	if n := e.countEvents(thread, protocol.EventRunCancelled); n != 1 {
		t.Fatalf("%d run.cancelled events, want 1", n)
	}
	if n := e.countEvents(thread, protocol.EventRunFailed) + e.countEvents(thread, protocol.EventRunCompleted); n != 0 {
		t.Fatalf("a stopped run also failed or completed (%d events)", n)
	}
	all, err := e.srv.Store.ThreadMessages(thread)
	if err != nil {
		t.Fatal(err)
	}
	msgs := all[thread]
	if last := msgs[len(msgs)-1]; last.Role != "assistant" || last.Content != "So far" {
		t.Fatalf("the thread ends with %+v, want what the agent had written", last)
	}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		left, _ := p.ListState(stateRunStop)
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the request to stop is still stored: %v", left)
		}
	}

	// Stopping it again changes nothing.
	resp, out = e.do(http.MethodPost, "/v1/runs/"+run+"/cancel", "", nil, "Authorization", auth)
	if resp.StatusCode != http.StatusOK || out["status"] != "cancelled" {
		t.Fatalf("second stop: %d %v", resp.StatusCode, out)
	}
	if n := e.countEvents(thread, protocol.EventRunCancelled); n != 1 {
		t.Fatalf("%d run.cancelled events after a second stop, want 1", n)
	}

	// The thread takes the next message, and a run that finished stays finished.
	next := e.send(t, thread, auth)
	d.nextStart(t)
	close(d.finish)
	e.waitStatus(next, "completed")
	resp, out = e.do(http.MethodPost, "/v1/runs/"+next+"/cancel", "", nil)
	if resp.StatusCode != http.StatusOK || out["status"] != "completed" {
		t.Fatalf("stopping a finished run: %d %v", resp.StatusCode, out)
	}
	if resp, _ := e.do(http.MethodPost, "/v1/runs/run_nope/cancel", "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("stopping a run that doesn't exist: %d", resp.StatusCode)
	}
}

func TestStopARunThatWaitsForItsThread(t *testing.T) {
	e, d := heldEnv(t)
	agent := e.newAgent(t, "a")
	auth := e.endUserToken(t, "u", agent)
	thread := e.newThread(t, agent, auth)
	first := e.send(t, thread, auth)
	d.nextStart(t)
	second := e.send(t, thread, auth)

	resp, out := e.do(http.MethodPost, "/v1/runs/"+second+"/cancel", "", nil)
	if resp.StatusCode != http.StatusOK || out["status"] != "cancelled" {
		t.Fatalf("stop: %d %v", resp.StatusCode, out)
	}
	d.noStart(t, "it was stopped before its turn")
	if rec, _ := e.srv.getRun(first); rec.Status != "running" {
		t.Fatalf("the run before it: %+v", rec)
	}
	close(d.finish)
	e.waitStatus(first, "completed")
}

func TestStopWithoutSharedState(t *testing.T) {
	e, d := heldEnv(t)
	sp := e.tenantAgent("agt_1", "default")
	run := e.launch(sp)
	d.nextStart(t)
	if rec := e.waitStatus(run.ID, "running"); rec.ID == "" {
		t.Fatal("no run")
	}
	e.srv.stops.Store(run.ID, true)
	e.srv.recheckOwners()
	rec := e.waitStatus(run.ID, "cancelled")
	if rec.Error != "" {
		t.Fatalf("stopped run: %+v", rec)
	}
}

func TestStopOnAnotherInstance(t *testing.T) {
	a, b, onA, _ := twoInstances(t)
	onA.say = "So far"
	sp := a.tenantAgent("agt_1", "default")
	run := a.launch(sp)
	onA.nextStart(t)

	began := time.Now()
	resp, out := b.do(http.MethodPost, "/v1/runs/"+run.ID+"/cancel", "", nil)
	if resp.StatusCode != http.StatusOK || out["status"] != "cancelled" || out["finalText"] != "So far" {
		t.Fatalf("stop on the other instance: %d %v", resp.StatusCode, out)
	}
	if took := time.Since(began); took > ownerCheck/2 {
		t.Fatalf("it took %s: the instance with the run was not told", took)
	}
	if rec := a.waitStatus(run.ID, "cancelled"); rec.FinalText != "So far" {
		t.Fatalf("on the instance that ran it: %+v", rec)
	}
}

// A helper of a stopped run ends with its parent's worker. It is stopped too, not failed.
func TestStopEndsHelpersAsCancelled(t *testing.T) {
	e, d := heldEnv(t)
	helper := e.tenantAgent("agt_helper", defaultTenant)
	parent := e.tenantAgent("agt_parent", defaultTenant)
	d.during = func(ctx context.Context, cmd protocol.StartRunCommand) {
		if cmd.Agent.Metadata.ID != parent.Metadata.ID {
			return
		}
		// As from a worker's tool call: the request ends when the worker does, and says
		// nothing of why.
		call, end := context.WithCancel(context.Background())
		defer end()
		go func() {
			select {
			case <-ctx.Done():
				end()
			case <-call.Done():
			}
		}()
		_, _ = e.srv.DelegateToAgent(call, mcpproxy.DelegationRequest{
			ParentRunID: cmd.RunID, ParentThreadID: cmd.ThreadID, ParentAgentID: parent.Metadata.ID,
			TargetAgentID: helper.Metadata.ID, EndUserID: "u", Prompt: "help",
		})
	}
	run := e.launch(parent)
	d.nextStart(t)
	d.nextStart(t)
	var child string
	for _, rec := range e.srv.listRuns() {
		if rec.AgentID == helper.Metadata.ID {
			child = rec.ID
		}
	}
	if child == "" {
		t.Fatal("no helper run")
	}
	resp, out := e.do(http.MethodPost, "/v1/runs/"+run.ID+"/cancel", "", nil)
	if resp.StatusCode != http.StatusOK || out["status"] != "cancelled" {
		t.Fatalf("stop: %d %v", resp.StatusCode, out)
	}
	if rec := e.waitStatus(child, "cancelled"); rec.Error != "" {
		t.Fatalf("the helper's run: %+v", rec)
	}
	e.srv.childMu.Lock()
	left := len(e.srv.children)
	e.srv.childMu.Unlock()
	if left != 0 {
		t.Fatalf("%d parents still remembered", left)
	}
}

// A job whose run was stopped is done. Trying it again would start what someone stopped.
func TestAStoppedJobIsNotTriedAgain(t *testing.T) {
	e, d := heldEnv(t)
	sp := e.tenantAgent("agt_1", defaultTenant)
	done := make(chan error, 1)
	go func() {
		done <- e.srv.executeBackgroundJob(context.Background(), &jobs.Job{AgentID: sp.Metadata.ID, Prompt: "p"})
	}()
	d.nextStart(t)
	var run string
	for _, rec := range e.srv.listRuns() {
		run = rec.ID
	}
	if resp, out := e.do(http.MethodPost, "/v1/runs/"+run+"/cancel", "", nil); resp.StatusCode != http.StatusOK || out["status"] != "cancelled" {
		t.Fatalf("stop: %d %v", resp.StatusCode, out)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the job reports %v, which the queue would try again", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the job did not end")
	}
}

// A stop that could not be recorded would never reach the run, so the caller is told to
// try again instead of that the run is stopping.
func TestAStopThatCannotBeRecordedSaysSo(t *testing.T) {
	e, d := heldEnv(t)
	p := enterprise.NewMemoryPersistence()
	e.persistIn(unsavedKind{p, stateRunStop})
	agent := e.newAgent(t, "a")
	auth := e.endUserToken(t, "u", agent)
	run := e.send(t, e.newThread(t, agent, auth), auth)
	d.nextStart(t)
	resp, out := e.do(http.MethodPost, "/v1/runs/"+run+"/cancel", "", nil, "Authorization", auth)
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("stop with the store down: %d %v", resp.StatusCode, out)
	}
	if rec, _ := e.srv.getRun(run); rec.Status != "running" {
		t.Fatalf("run after a stop that was not recorded: %+v", rec)
	}
	e.persistIn(p)
	if resp, out := e.do(http.MethodPost, "/v1/runs/"+run+"/cancel", "", nil, "Authorization", auth); resp.StatusCode != http.StatusOK || out["status"] != "cancelled" {
		t.Fatalf("stop once the store is back: %d %v", resp.StatusCode, out)
	}
}

// A long-running run can outlast any wait for it, and a job that failed is tried again.
func TestAJobOnlyStartsALongRunningRun(t *testing.T) {
	e, _ := heldEnv(t)
	rec, err := e.srv.Store.CreateAgent(spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_1", Name: "a", Labels: map[string]string{"tenantId": defaultTenant}},
		Instructions: spec.InstructionsSpec{System: "hi"},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "m", LongRunning: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	job := &jobs.Job{AgentID: rec.ID, Prompt: "p"}
	if err := e.srv.executeBackgroundJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	runs := e.srv.listRuns()
	if len(runs) != 1 || runs[0].ThreadID != job.ThreadID {
		t.Fatalf("%+v", runs)
	}
	// This driver refuses it, and that is the run's failure, not the job's.
	e.waitStatus(runs[0].ID, "failed")
}
