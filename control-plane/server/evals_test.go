package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/runtime/dataplane"
)

// newTestEnvWithDemo runs a real agent plane, so demo-harness runs complete.
func newTestEnvWithDemo(t *testing.T) *testEnv {
	t.Helper()
	dir, err := os.MkdirTemp("", "yaaf-eval-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("test-secret", "http://127.0.0.1")
	br := broker.New()
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	dp, err := dataplane.New(dataplane.Config{
		DataDir: filepath.Join(dir, "dp"), RepoRoot: root, DriverMode: "process",
		MemoryStore: st, AuthBroker: v, ApprovalBroker: br,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dp.Close(context.Background()) })
	s := New(st, v, br, dp, "jwt")
	t.Cleanup(func() { closeServer(t, s) })
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &testEnv{t: t, srv: s, ts: ts}
}

func demoAgent(name string) map[string]any {
	b := agentBody(name)
	b["runtime"] = map[string]any{"harness": "demo", "model": "demo"}
	return b
}

func waitEval(t *testing.T, e *testEnv, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		_, ev := e.do(http.MethodGet, "/v1/evals/"+id, "", nil)
		if ev["status"] == "completed" {
			return ev
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("eval did not complete")
	return nil
}

func TestEvalComparesTargets(t *testing.T) {
	e := newTestEnvWithDemo(t)
	evalRunPoll = 20 * time.Millisecond
	_, a := e.do(http.MethodPost, "/v1/agents", "", demoAgent("eval-bot"))
	id := a["id"].(string)
	resp, ev := e.do(http.MethodPost, "/v1/evals", "", map[string]any{
		"agentId": id,
		"name":    "smoke",
		"cases": []map[string]any{
			{"name": "echo", "input": "refund order 42", "expect": map[string]any{"contains": []string{"refund order 42"}}},
			{"name": "never", "input": "hello", "expect": map[string]any{"contains": []string{"banana"}, "regex": "^Hi"}},
		},
		"targets": []map[string]any{{"label": "dev", "environment": "dev"}, {"version": 1}},
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start: %d %v", resp.StatusCode, ev)
	}
	done := waitEval(t, e, ev["id"].(string))
	results := done["results"].([]any)
	if len(results) != 4 {
		t.Fatalf("results: %d", len(results))
	}
	for _, sm := range done["summary"].([]any) {
		m := sm.(map[string]any)
		if m["passed"] != float64(1) || m["failed"] != float64(1) || m["passRate"] != 0.5 {
			t.Fatalf("summary %v", m)
		}
	}
	first := results[0].(map[string]any)
	if first["status"] != "passed" || first["runId"] == "" {
		t.Fatalf("first result %v", first)
	}
	second := results[1].(map[string]any)
	if fails := second["failures"].([]any); len(fails) != 1 || fails[0] != `missing "banana"` {
		t.Fatalf("second result failures %v", second["failures"])
	}
	_, list := e.do(http.MethodGet, "/v1/evals?agentId="+id, "", nil)
	if evs := list["evals"].([]any); len(evs) != 1 || evs[0].(map[string]any)["results"] != nil {
		t.Fatalf("list %v", list)
	}
}

func TestEvalValidation(t *testing.T) {
	e := newTestEnv(t)
	_, a := e.do(http.MethodPost, "/v1/agents", "", demoAgent("v"))
	id := a["id"].(string)
	for _, body := range []map[string]any{
		{"agentId": id},
		{"agentId": id, "cases": []map[string]any{{"input": ""}}},
		{"agentId": id, "cases": []map[string]any{{"input": "x", "expect": map[string]any{"regex": "("}}}},
		{"agentId": id, "cases": []map[string]any{{"input": "x"}}, "targets": []map[string]any{{"environment": "prod"}}},
		{"agentId": id, "cases": []map[string]any{{"input": "x"}}, "targets": []map[string]any{{"version": 9}}},
	} {
		if resp, out := e.do(http.MethodPost, "/v1/evals", "", body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%v: %d %v", body, resp.StatusCode, out)
		}
	}
	if resp, _ := e.do(http.MethodPost, "/v1/evals", "", map[string]any{"agentId": "agt_nope", "cases": []map[string]any{{"input": "x"}}}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown agent: %d", resp.StatusCode)
	}
}

func TestGradeEval(t *testing.T) {
	x := enterprise.EvalExpect{Contains: []string{"Paris"}, NotContains: []string{"London"}, Regex: `\d+`, MaxLatencyMs: 100}
	if f := gradeEval(x, "paris has 2 airports", 50); len(f) != 0 {
		t.Fatalf("expected pass, got %v", f)
	}
	if f := gradeEval(x, "London", 500); len(f) != 4 {
		t.Fatalf("expected 4 failures, got %v", f)
	}
}

func TestBudgetBlocksRuns(t *testing.T) {
	e := newTestEnv(t)
	_, a := e.do(http.MethodPost, "/v1/agents", "", demoAgent("b"))
	id := a["id"].(string)
	if resp, out := e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"monthlyBudgetUsd": 1.0}); resp.StatusCode != 200 {
		t.Fatalf("set budget: %d %v", resp.StatusCode, out)
	}
	e.srv.Governance.RecordUsage(enterprise.UsageRecord{RunID: "r", TenantID: defaultTenant, Model: "x", EstimatedCostUSD: 1.5})
	_, spend := e.do(http.MethodGet, "/v1/spend", "", nil)
	if spend["monthlyBudgetUsd"] != 1.0 || spend["spentThisMonthUsd"] != 1.5 {
		t.Fatalf("spend: %v", spend)
	}
	resp, out := e.do(http.MethodPost, "/v1/agents/"+id+"/runs", "", map[string]any{"prompt": "hi"})
	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("over budget: %d %v", resp.StatusCode, out)
	}
	if _, err := e.srv.StartThreadRun("thr_missing", "hi"); err == nil {
		t.Fatal("expected error")
	}
	// Clearing the budget lets runs through again.
	e.do(http.MethodPut, "/v1/workspace", "", map[string]any{"monthlyBudgetUsd": 0})
	if e.srv.budgetError(defaultTenant) != nil {
		t.Fatal("budget not cleared")
	}
}

func TestEvalLimitsAndExpiry(t *testing.T) {
	e := newTestEnv(t)
	_, a := e.do(http.MethodPost, "/v1/agents", "", demoAgent("lim"))
	id := a["id"].(string)
	big := make([]byte, evalInputMaxLen+1)
	for i := range big {
		big[i] = 'x'
	}
	if resp, _ := e.do(http.MethodPost, "/v1/evals", "", map[string]any{"agentId": id, "cases": []map[string]any{{"input": string(big)}}}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized input: %d", resp.StatusCode)
	}
	// An eval left running past its deadline (e.g. by a restart) reads as failed.
	old := enterprise.Eval{ID: "evl_old", TenantID: defaultTenant, AgentID: id, Status: "running",
		Cases: []enterprise.EvalCase{{Input: "x"}}, Targets: []enterprise.EvalTarget{{}},
		CreatedAt: time.Now().Add(-24 * time.Hour)}
	e.srv.Governance.SaveEval(old)
	_, got := e.do(http.MethodGet, "/v1/evals/evl_old", "", nil)
	if got["status"] != "failed" || got["error"] == "" {
		t.Fatalf("orphaned eval: %v", got)
	}
	// At most evalRunningMax live evals per tenant.
	for i := 0; i < evalRunningMax; i++ {
		e.srv.Governance.SaveEval(enterprise.Eval{ID: fmt.Sprintf("evl_live%d", i), TenantID: defaultTenant, AgentID: id, Status: "running",
			Cases: []enterprise.EvalCase{{Input: "x"}}, Targets: []enterprise.EvalTarget{{}}, CreatedAt: time.Now()})
	}
	if resp, _ := e.do(http.MethodPost, "/v1/evals", "", map[string]any{"agentId": id, "cases": []map[string]any{{"input": "x"}}}); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("too many evals: %d", resp.StatusCode)
	}
}

func TestEvalRunApprovalsAreDenied(t *testing.T) {
	e := newTestEnv(t)
	e.srv.putRun(&RunRecord{ID: "run_ev", TenantID: defaultTenant, EndUserID: "eval:evl_1:0:0", Status: "running", IsEval: true})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ok, reason, err := e.srv.Broker.RequestApproval(ctx, "run_ev", "call_1", "deploy", nil)
	if ok || err != nil || reason == "" {
		t.Fatalf("eval approval: ok=%v reason=%q err=%v", ok, reason, err)
	}
}

// An end user who picks an eval-looking id does not get eval treatment
// (auto-denied approvals, no approval webhooks).
func TestEvalLookingEndUserIsNotAnEval(t *testing.T) {
	e := newTestEnv(t)
	e.srv.putRun(&RunRecord{ID: "run_fake", TenantID: defaultTenant, EndUserID: "eval:evl_1:0:0", Status: "running"})
	if e.srv.isEvalRun("run_fake") {
		t.Fatal("end-user id prefix made a normal run an eval run")
	}
}
