package server

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/protocol"
)

func (e *testEnv) persistIn(p enterprise.Persistence) {
	e.t.Helper()
	if err := e.srv.Governance.UsePersistence(p); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) countEvents(threadID, typ string) (n int) {
	for _, ev := range e.srv.Store.ListEvents(threadID, 0) {
		if ev.Type == typ {
			n++
		}
	}
	return n
}

func TestDrainWaitsForTurnsAndRefusesNewOnes(t *testing.T) {
	e, d := heldEnv(t)
	p := enterprise.NewMemoryPersistence()
	e.persistIn(p)
	sp := e.tenantAgent("agt_1", "default")
	run := e.launch(sp)
	d.nextStart(t)

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		e.srv.Drain(ctx)
	}()
	for !e.srv.life.isDraining() {
		time.Sleep(time.Millisecond)
	}
	resp, _ := e.do("POST", "/v1/agents/agt_1/runs", "", map[string]any{"prompt": "p"})
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("new run while shutting down: %d, want 503 with Retry-After", resp.StatusCode)
	}
	if err := e.srv.executeBackgroundJob(context.Background(), &jobs.Job{AgentID: "agt_1", Prompt: "p"}); err != jobs.ErrLater {
		t.Fatalf("job while shutting down: %v", err)
	}
	select {
	case <-drained:
		t.Fatal("did not wait for the running turn")
	case <-time.After(100 * time.Millisecond):
	}
	close(d.finish)
	<-drained
	if rec, _ := e.srv.getRun(run.ID); rec.Status != "completed" {
		t.Fatalf("turn that finished in time: %+v", rec)
	}
	if left, _ := p.ListState(stateActiveRun); len(left) != 0 {
		t.Fatalf("still registered: %v", left)
	}
}

func TestDrainFailsTurnsThatTakeTooLong(t *testing.T) {
	e, d := heldEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	sp := e.tenantAgent("agt_1", "default")
	tr, err := e.srv.Store.CreateThread("agt_1", "u")
	if err != nil {
		t.Fatal(err)
	}
	running := e.srv.launchRun(tr.ID, sp, "", "hello", "")
	d.nextStart(t)
	queued := e.srv.launchRun(tr.ID, sp, "", "and then", "") // waits for the thread

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	e.srv.Drain(ctx)
	for _, run := range []string{running.ID, queued.ID} {
		if rec, _ := e.srv.getRun(run); rec.Status != "failed" || rec.Error != errTurnInterrupted.Error() {
			t.Errorf("interrupted turn: %q %q", rec.Status, rec.Error)
		}
	}
	if n := e.countEvents(tr.ID, protocol.EventRunFailed); n != 2 {
		t.Errorf("%d failures in the thread, want one per turn", n)
	}
}

func TestTurnsOfDeadInstancesFail(t *testing.T) {
	e, d := heldEnv(t)
	p := enterprise.NewMemoryPersistence()
	e.persistIn(p)
	sp := e.tenantAgent("agt_1", "default")
	e.srv.SetInstanceTimeout(300 * time.Millisecond)

	// Another instance's turn: registered, reporting in, and then silent.
	tr, err := e.srv.Store.CreateThread("agt_1", "u")
	if err != nil {
		t.Fatal(err)
	}
	save := func(kind, id string, v any) {
		b, _ := json.Marshal(v)
		if err := p.SaveState(kind, id, b); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	e.srv.putRun(&RunRecord{ID: "run_theirs", ThreadID: tr.ID, AgentID: "agt_1", Status: "running", CreatedAt: now, UpdatedAt: now})
	save(stateActiveRun, "run_theirs", activeRun{Instance: "inst_other"})
	save(stateInstance, "inst_other", map[string]any{"at": 0})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.srv.RecoverRuns(ctx, true)
	mine := e.launch(sp)
	d.nextStart(t)
	for i := 1; i < 15; i++ {
		save(stateInstance, "inst_other", map[string]any{"at": i})
		time.Sleep(50 * time.Millisecond)
	}
	if rec, _ := e.srv.getRun("run_theirs"); rec.Status != "running" {
		t.Fatalf("failed the turn of a live instance: %+v", rec)
	}
	if rec := e.waitStatus("run_theirs", "failed"); rec.Error != errTurnInterrupted.Error() {
		t.Fatalf("lost turn: %+v", rec)
	}
	// The event follows the status.
	for i := 0; i < 200 && e.countEvents(tr.ID, protocol.EventRunFailed) == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if n := e.countEvents(tr.ID, protocol.EventRunFailed); n != 1 {
		t.Fatalf("%d failures in the thread, want 1", n)
	}
	if rec, _ := e.srv.getRun(mine.ID); rec.Status != "running" {
		t.Fatalf("our own turn: %+v", rec)
	}
	close(d.finish)
	e.waitStatus(mine.ID, "completed")
}

// An instance taken for dead that wasn't must not overwrite the outcome.
func TestLateFinishKeepsTheRecordedOutcome(t *testing.T) {
	e, d := heldEnv(t)
	p := enterprise.NewMemoryPersistence()
	e.persistIn(p)
	run := e.launch(e.tenantAgent("agt_1", "default"))
	d.nextStart(t)

	// What another instance does when it takes this one for dead.
	if ok, err := p.TakeState(stateActiveRun, run.ID); !ok || err != nil {
		t.Fatalf("the turn was not registered: %v", err)
	}
	rec := *run
	rec.Status, rec.Error = "failed", errTurnInterrupted.Error()
	raw, _ := json.Marshal(rec)
	if err := p.SaveState(enterprise.StateRun, rec.ID, raw); err != nil {
		t.Fatal(err)
	}
	close(d.finish)
	for deadline := time.Now().Add(5 * time.Second); e.srv.life.liveRuns() > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the turn did not end")
		}
	}
	if got, _ := e.srv.getRun(run.ID); got.Status != "failed" {
		t.Fatalf("outcome changed to %q", got.Status)
	}
	if n := e.countEvents(run.ThreadID, protocol.EventRunCompleted); n != 0 {
		t.Fatal("the thread says the turn completed")
	}
}

func TestTurnsLostInARestartFail(t *testing.T) {
	e, _ := heldEnv(t)
	p := enterprise.NewMemoryPersistence()
	e.persistIn(p)
	e.tenantAgent("agt_1", "default")
	tr, _ := e.srv.Store.CreateThread("agt_1", "u")
	now := time.Now().UTC()
	for _, id := range []string{"run_registered", "run_from_an_old_version"} {
		e.srv.putRun(&RunRecord{ID: id, ThreadID: tr.ID, AgentID: "agt_1", Status: "running", CreatedAt: now, UpdatedAt: now})
	}
	if err := p.SaveState(stateActiveRun, "run_registered", []byte(`{"instance":"inst_before"}`)); err != nil {
		t.Fatal(err)
	}
	e.srv.RecoverRuns(context.Background(), false)
	for _, id := range []string{"run_registered", "run_from_an_old_version"} {
		if rec, _ := e.srv.getRun(id); rec.Status != "failed" {
			t.Errorf("%s: %q", id, rec.Status)
		}
	}
}

func TestTurnLimitSpansInstances(t *testing.T) {
	addr := os.Getenv("YAAF_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set YAAF_TEST_REDIS_ADDR")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tenant := "ws_" + newRandID("t")
	a, da := heldEnv(t)
	b, db := heldEnv(t)
	for _, e := range []*testEnv{a, b} {
		if _, err := e.srv.Broker.AttachRedis(ctx, addr); err != nil {
			t.Fatal(err)
		}
	}
	onA, onB := a.tenantAgent("agt_a", tenant), b.tenantAgent("agt_b", tenant)
	a.launch(onA)
	da.nextStart(t)
	b.launch(onB)
	db.nextStart(t)
	b.launch(onB)
	db.noStart(t, "the workspace runs two, one on each instance")
	if !a.srv.turnsBusy(ctx, onA) {
		t.Error("A doesn't know that the workspace is busy")
	}
	da.finish <- struct{}{}
	db.nextStart(t)
	close(db.finish)
}
