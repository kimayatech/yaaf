package server

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/spec"
)

// hookStore runs hook before creating a thread, to make eval cases panic or
// block.
type hookStore struct {
	store.Repository
	hook func()
}

func (h hookStore) CreateThread(agentID, endUserID string) (store.ThreadRecord, error) {
	h.hook()
	return h.Repository.CreateThread(agentID, endUserID)
}

func TestEvalWorkerPanicFailsOnlyThatCase(t *testing.T) {
	e := newTestEnvWithRuns(t)
	e.srv.Store = hookStore{Repository: e.srv.Store, hook: func() { panic("boom") }}
	sp := spec.AgentSpec{Runtime: spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"}}
	ev := enterprise.Eval{
		ID: enterprise.NewEvalID(), TenantID: "default", AgentID: "agt_x", Status: "running",
		Targets: []enterprise.EvalTarget{{Label: "t"}}, CreatedAt: time.Now().UTC(),
	}
	for range 6 {
		ev.Cases = append(ev.Cases, enterprise.EvalCase{Input: "hi"})
	}
	e.srv.Governance.SaveEval(ev)

	done := make(chan struct{})
	go func() {
		defer close(done)
		e.srv.runEval(context.Background(), ev, []spec.AgentSpec{sp})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runEval did not finish after worker panics")
	}
	got, _ := e.srv.Governance.GetEval(ev.ID)
	if got.Status != "completed" || len(got.Results) != len(ev.Cases) {
		t.Fatalf("eval after panics: status %q with %d results", got.Status, len(got.Results))
	}
	for _, r := range got.Results {
		if r.Status != "error" || len(r.Failures) == 0 {
			t.Fatalf("panicking case not recorded as an error: %+v", r)
		}
	}
}

func TestEvalAdmissionIsAtomic(t *testing.T) {
	e := newTestEnvWithRuns(t)
	release := make(chan struct{})
	t.Cleanup(func() {
		// Let the admitted evals finish before the next test starts, so
		// none outlives this one.
		close(release)
		deadline := time.Now().Add(30 * time.Second)
		for e.srv.runningEvals(defaultTenant) > 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
	})
	e.srv.Store = hookStore{Repository: e.srv.Store, hook: func() { <-release }}
	_, a := e.do(http.MethodPost, "/v1/agents", "", agentBody("evalbot"))
	id := a["id"].(string)

	const n = 10
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, _ := e.do(http.MethodPost, "/v1/evals", "", map[string]any{
				"agentId": id, "cases": []map[string]any{{"input": "hi"}},
			})
			codes[i] = resp.StatusCode
		}()
	}
	wg.Wait()
	accepted := 0
	for _, c := range codes {
		if c == http.StatusAccepted {
			accepted++
		} else if c != http.StatusTooManyRequests {
			t.Fatalf("unexpected status %d in %v", c, codes)
		}
	}
	if accepted != evalRunningMax {
		t.Fatalf("%d evals admitted concurrently, want %d (%v)", accepted, evalRunningMax, codes)
	}
}
