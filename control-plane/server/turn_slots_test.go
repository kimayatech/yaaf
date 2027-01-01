package server

import (
	"cmp"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/channels"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/runtime/workspace"
	"github.com/kimayatech/yaaf/spec"
)

// heldDriver keeps every turn running until the test lets one go.
type heldDriver struct {
	started chan string // agent ids
	finish  chan struct{}
	// during, when set, runs inside each turn before it waits.
	during func(ctx context.Context, cmd protocol.StartRunCommand)
	// say, when set, is written as the start of the reply before the turn waits.
	say string
	// emits is what else comes before the turn waits.
	emits []protocol.CanonicalEvent
	// name, when set, is that of a real driver, for what only some can do.
	name string
}

func (d *heldDriver) Name() string { return cmp.Or(d.name, "held") }

func (d *heldDriver) ExecuteTurn(ctx context.Context, cmd protocol.StartRunCommand, onEvent func(protocol.CanonicalEvent)) error {
	if d.say != "" {
		onEvent(protocol.CanonicalEvent{Type: protocol.EventMessageDelta, Payload: map[string]any{"delta": d.say}})
		// As a worker reports after each model call.
		onEvent(protocol.CanonicalEvent{Type: protocol.EventUsageMetrics, Payload: map[string]any{"inputTokens": float64(120), "outputTokens": float64(30)}})
	}
	for _, ev := range d.emits {
		onEvent(ev)
	}
	d.started <- cmd.Agent.Metadata.ID
	if d.during != nil {
		d.during(ctx, cmd)
	}
	select {
	case <-d.finish:
	case <-ctx.Done():
		return ctx.Err()
	}
	onEvent(protocol.CanonicalEvent{Type: protocol.EventRunCompleted, Payload: map[string]any{"finalText": "done"}})
	return nil
}

func (d *heldDriver) nextStart(t *testing.T) string {
	t.Helper()
	select {
	case id := <-d.started:
		return id
	case <-time.After(5 * time.Second):
		t.Fatal("no turn started")
		return ""
	}
}

func (d *heldDriver) noStart(t *testing.T, why string) {
	t.Helper()
	select {
	case id := <-d.started:
		t.Fatalf("a turn of %s started: %s", id, why)
	case <-time.After(150 * time.Millisecond):
	}
}

// lateDir is t.TempDir for what turns finish writing in the background. t.TempDir fails the
// test on a late write.
func lateDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "yaaf-server-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func heldEnv(t *testing.T) (*testEnv, *heldDriver) {
	t.Helper()
	st, err := store.New(filepath.Join(lateDir(t), "store"))
	if err != nil {
		t.Fatal(err)
	}
	return heldInstance(t, st, broker.New(), nil)
}

// heldInstance is heldEnv for one of several instances.
func heldInstance(t *testing.T, st store.Repository, br *broker.Broker, objects workspace.ObjectStore) (*testEnv, *heldDriver) {
	t.Helper()
	dp, err := dataplane.New(dataplane.Config{DataDir: lateDir(t), RepoRoot: "../..", ObjectStore: objects, ProviderEnv: map[string]string{"ANTHROPIC_API_KEY": "k"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dp.Close(context.Background()) })
	return heldServer(t, st, br, dp, vault.New("test-secret", "http://127.0.0.1"))
}

func heldServer(t *testing.T, st store.Repository, br *broker.Broker, dp *dataplane.AgentPlane, v *vault.Vault) (*testEnv, *heldDriver) {
	t.Helper()
	d := &heldDriver{started: make(chan string, 100), finish: make(chan struct{})}
	s := New(st, v, br, dp.WithDriver(d, ""), "jwt")
	t.Cleanup(func() { closeServer(t, s) })
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() {
		// Turns still write to the directories that go away next.
		s.life.stop(errTurnInterrupted)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.life.waitIdle(ctx)
	})
	return &testEnv{t: t, srv: s, ts: ts}, d
}

func (e *testEnv) tenantAgent(id, tenant string) spec.AgentSpec {
	e.t.Helper()
	sp := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: id, Name: id, Labels: map[string]string{"tenantId": tenant}},
		Instructions: spec.InstructionsSpec{System: "hi"},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "m"},
	}
	rec, err := e.srv.Store.CreateAgent(sp)
	if err != nil {
		e.t.Fatal(err)
	}
	return rec.ActiveSpec()
}

func (e *testEnv) launch(sp spec.AgentSpec) *RunRecord {
	e.t.Helper()
	tr, err := e.srv.Store.CreateThread(sp.Metadata.ID, "u")
	if err != nil {
		e.t.Fatal(err)
	}
	return e.srv.launchRun(tr.ID, sp, "", "hello", "")
}

func (e *testEnv) waitStatus(runID, want string) RunRecord {
	e.t.Helper()
	var rec RunRecord
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if rec, _ = e.srv.getRun(runID); rec.Status == want {
			return rec
		}
	}
	e.t.Fatalf("run %s is %q (%s), want %q", runID, rec.Status, rec.Error, want)
	return rec
}

func TestCustomersShareTheBuiltInCluster(t *testing.T) {
	e, d := heldEnv(t)
	busy, other, mine := e.tenantAgent("agt_busy", "ws_busy"), e.tenantAgent("agt_other", "ws_other"), e.tenantAgent("agt_mine", "default")

	for i := 0; i < 5; i++ {
		e.launch(busy)
	}
	d.nextStart(t)
	d.nextStart(t)
	d.noStart(t, "its workspace already runs two")

	// Nobody else waits for them, and the operator has no limit.
	e.launch(other)
	if got := d.nextStart(t); got != "agt_other" {
		t.Fatalf("started %s, want the other customer's turn", got)
	}
	for i := 0; i < 4; i++ {
		e.launch(mine)
		if got := d.nextStart(t); got != "agt_mine" {
			t.Fatalf("started %s, want the operator's turn", got)
		}
	}

	close(d.finish) // every turn can end, so the waiting ones get their slot
	for i := 0; i < 3; i++ {
		if got := d.nextStart(t); got != "agt_busy" {
			t.Fatalf("started %s, want a waiting turn", got)
		}
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		e.srv.turns.mu.Lock()
		left := len(e.srv.turns.tenants) + len(e.srv.turns.families)
		e.srv.turns.mu.Unlock()
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d slot records left after every turn ended", left)
		}
	}
}

func TestWaitingTurnsAreBounded(t *testing.T) {
	e, d := heldEnv(t)
	setWait := func(d time.Duration) {
		e.srv.turns.mu.Lock()
		defer e.srv.turns.mu.Unlock()
		e.srv.turns.wait = d
	}
	setWait(300 * time.Millisecond)
	sp := e.tenantAgent("agt_busy", "ws_busy")
	e.launch(sp)
	e.launch(sp)
	d.nextStart(t)
	d.nextStart(t)

	job := &jobs.Job{AgentID: "agt_busy", Prompt: "p"}
	if err := e.srv.executeBackgroundJob(context.Background(), job); !errors.Is(err, jobs.ErrLater) || job.ThreadID != "" {
		t.Fatalf("job with no free turn: %v (thread %q), want it to be tried later", err, job.ThreadID)
	}

	waiting := e.launch(sp)
	if rec := e.waitStatus(waiting.ID, "failed"); rec.Error != errTurnSlotTimeout.Error() {
		t.Fatalf("turn that never got a slot failed with %q", rec.Error)
	}

	setWait(time.Minute)
	for i := 0; i < maxWaitingTurns; i++ {
		e.launch(sp)
	}
	resp, _ := e.do("POST", "/v1/agents/agt_busy/runs", "", map[string]any{"prompt": "p"})
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("run with a full queue: %d, want 429 with Retry-After", resp.StatusCode)
	}
	tr, _ := e.srv.Store.CreateThread("agt_busy", "u")
	if resp, _ := e.do("POST", "/v1/threads/"+tr.ID+"/messages", "", map[string]any{"content": "p"}); resp.StatusCode != 429 {
		t.Fatalf("message with a full queue: %d, want 429", resp.StatusCode)
	}
	if err := e.srv.channelTurnError(sp); !errors.Is(err, channels.ErrRateLimited) {
		t.Fatalf("Slack message with a full queue: %v", err)
	}
	close(d.finish)
	for deadline := time.Now().Add(5 * time.Second); e.srv.pendingTurns(sp) > 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
}

// Parents that hold every slot must not wait forever for the agents they delegate to,
// and delegating must not be a way around the limit.
func TestDelegatedTurnsShareTheirParentsSlot(t *testing.T) {
	e, d := heldEnv(t)
	e.srv.MaxTurnsPerWorkspace = 1
	parent := e.tenantAgent("agt_parent", "ws_a")
	e.tenantAgent("agt_child", "ws_a")

	var wg sync.WaitGroup
	d.during = func(ctx context.Context, cmd protocol.StartRunCommand) {
		if cmd.Agent.Metadata.ID != "agt_parent" {
			return
		}
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := e.srv.DelegateToAgent(ctx, mcpproxy.DelegationRequest{
					ParentRunID: cmd.RunID, ParentThreadID: cmd.ThreadID, ParentAgentID: "agt_parent",
					TenantID: "ws_a", TargetAgentID: "agt_child", Prompt: "help",
				}); err != nil {
					t.Errorf("delegate: %v", err)
				}
			}()
		}
		wg.Wait()
	}
	run := e.launch(parent)
	d.nextStart(t)
	if got := d.nextStart(t); got != "agt_child" {
		t.Fatalf("started %s, want the delegated turn", got)
	}
	d.noStart(t, "its parent already has a delegated turn running")
	d.finish <- struct{}{}
	d.nextStart(t)
	d.finish <- struct{}{}
	d.finish <- struct{}{}
	e.waitStatus(run.ID, "completed")
}
