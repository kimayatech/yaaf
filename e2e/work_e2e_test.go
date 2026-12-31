package e2e_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/work"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/spec"
)

func (in *instance) workAgent(name, harness, model, cluster string, helpers ...string) string {
	in.t.Helper()
	return in.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: name},
		Instructions: spec.InstructionsSpec{System: "You are a test agent."},
		Runtime:      spec.RuntimeSpec{Harness: harness, Model: model, ClusterID: cluster},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{DelegateAgents: helpers, Workspace: spec.WorkspacePolicy{Enabled: true}}},
	}, http.StatusCreated)["id"].(string)
}

// splitInto is a prompt for the simulated model to start tasks.
func splitInto(tasks ...map[string]any) string {
	calls := make([]string, len(tasks))
	for i, task := range tasks {
		b, _ := json.Marshal(task)
		calls[i] = "start_task " + string(b)
	}
	return "call tools: " + strings.Join(calls, " ;; ") + " ;; end"
}

func (in *instance) work(id string) (r work.Record) {
	in.t.Helper()
	code, _, raw := doJSONWithHeaders(in.t, http.MethodGet, in.cpSrv.URL+"/v1/work/"+id, nil, nil)
	if err := json.Unmarshal(raw, &r); err != nil || code != http.StatusOK {
		in.t.Fatalf("work %s: %d %s", id, code, raw)
	}
	return r
}

func (in *instance) waitWork(id, what string, ok func(work.Record) bool) work.Record {
	in.t.Helper()
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		r := in.work(id)
		if ok(r) {
			return r
		}
		if time.Now().After(deadline) || r.Status == work.StatusNeedsYou {
			b, _ := json.MarshalIndent(r, "", " ")
			in.t.Fatalf("waiting until %s: %s", what, b)
		}
	}
}

func isReady(r work.Record) bool { return r.Status == work.StatusReady }

// runsOf counts the runs that a server has for a piece of work.
func (in *instance) runsOf(id string) (n int) {
	in.t.Helper()
	_, _, raw := doJSONWithHeaders(in.t, http.MethodGet, in.cpSrv.URL+"/v1/runs?limit=200", nil, nil)
	var all struct{ Runs []map[string]any }
	if err := json.Unmarshal(raw, &all); err != nil {
		in.t.Fatal(err)
	}
	for _, r := range all.Runs {
		if r["workId"] == id {
			n++
		}
	}
	return n
}

// A lead agent gives tasks to agents on other harnesses. The server dies while one works, and
// another one finishes the work.
func TestE2E_WorkSurvivesItsServer(t *testing.T) {
	pgURL, redisAddr := os.Getenv("YAAF_TEST_DATABASE_URL"), os.Getenv("YAAF_TEST_REDIS_ADDR")
	if pgURL == "" || redisAddr == "" {
		t.Skip("set YAAF_TEST_DATABASE_URL (Postgres with pgvector) and YAAF_TEST_REDIS_ADDR")
	}
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	sims := simulators.Start()
	defer sims.Close()
	env := longEnv(sims, "YAAF_DATABASE_URL="+testDatabase(t, pgURL), "YAAF_REDIS_ADDR="+redisAddr)
	a := startInstance(t, bin, freeAddr(t), sims, env...)

	openai := a.workAgent("builder", spec.HarnessOpenAIAgents, "gpt-5.4-mini", "")
	lead := a.workAgent("lead", spec.HarnessClaudeAgentSDK, "claude-sonnet-4-6", "", openai)
	id := a.postJSON("/v1/work", map[string]any{"agentId": lead, "title": "The export", "prompt": splitInto(
		map[string]any{"agentId": openai, "title": "csv", "prompt": "Add the CSV export"},
		map[string]any{"agentId": lead, "title": "excel", "prompt": "Add the Excel export, and take your time"},
		map[string]any{"agentId": openai, "title": "pdf", "prompt": "Add the PDF export"},
	)}, http.StatusCreated)["id"].(string)
	taskOf := func(r work.Record, title string) work.Task {
		i := slices.IndexFunc(r.Tasks, func(t work.Task) bool { return t.Title == title })
		if i < 0 {
			return work.Task{}
		}
		return r.Tasks[i]
	}
	before := a.waitWork(id, "only the slow task is left", func(r work.Record) bool {
		return taskOf(r, "csv").Status == work.Completed && taskOf(r, "pdf").Status == work.Completed && taskOf(r, "excel").ThreadID != "" && len(r.Steps) == 4
	})
	if s := before.Step("lead-1"); s == nil || s.Status != work.Completed {
		t.Fatalf("the lead agent waits: %+v", before.Steps)
	}
	time.Sleep(time.Second) // the model has begun to answer
	a.kill(syscall.SIGKILL, 5*time.Second)

	b := startInstance(t, bin, freeAddr(t), sims, env...)
	r := b.waitWork(id, "it is ready", isReady)
	if len(r.Tasks) != 3 || len(r.Steps) != 6 || b.runsOf(id) != 6 {
		t.Errorf("%d tasks, %d steps, %d runs: %+v", len(r.Tasks), len(r.Steps), b.runsOf(id), r.Steps)
	}
	excel := taskOf(r, "excel")
	if excel.Status != work.Completed || excel.ThreadID != taskOf(before, "excel").ThreadID || !strings.Contains(excel.Result, "restarted") {
		t.Errorf("the task that was cut off: %+v", excel)
	}
	if taskOf(r, "csv").Result != taskOf(before, "csv").Result {
		t.Error("a finished task ran again")
	}
	_, _, raw := doJSONWithHeaders(t, http.MethodGet, b.cpSrv.URL+"/v1/threads/"+r.ThreadID, nil, nil)
	for _, want := range []string{"These tasks that you started have ended", "Acknowledged: Add the CSV export", "Acknowledged: Add the PDF export"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the lead agent wasn't told %q: %s", want, raw)
		}
	}
	if r.CostUSD <= 0 {
		t.Error("the work cost nothing")
	}
}

// Two servers share several pieces of work. Each step runs once.
func TestE2E_WorkOnSeveralInstances(t *testing.T) {
	pgURL, redisAddr := os.Getenv("YAAF_TEST_DATABASE_URL"), os.Getenv("YAAF_TEST_REDIS_ADDR")
	if pgURL == "" || redisAddr == "" {
		t.Skip("set YAAF_TEST_DATABASE_URL (Postgres with pgvector) and YAAF_TEST_REDIS_ADDR")
	}
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	sims := simulators.Start()
	defer sims.Close()
	env := longEnv(sims, "YAAF_DATABASE_URL="+testDatabase(t, pgURL), "YAAF_REDIS_ADDR="+redisAddr)
	a, b := startInstance(t, bin, freeAddr(t), sims, env...), startInstance(t, bin, freeAddr(t), sims, env...)
	lead := a.workAgent("lead", spec.HarnessOpenAIAgents, "gpt-5.4-mini", "")
	var tasks []map[string]any
	for i := range 4 {
		tasks = append(tasks, map[string]any{"agentId": lead, "title": fmt.Sprint("part ", i), "prompt": fmt.Sprint("Do part ", i)})
	}
	var ids []string
	for i := range 3 {
		in := a
		if i%2 == 1 {
			in = b
		}
		ids = append(ids, in.postJSON("/v1/work", map[string]any{"agentId": lead, "prompt": splitInto(tasks...), "limits": map[string]any{"maxParallel": 2}}, http.StatusCreated)["id"].(string))
	}
	for _, id := range ids {
		r := b.waitWork(id, "it is ready", isReady)
		if len(r.Tasks) != 4 || len(r.Steps) != 6 || a.runsOf(id) != 6 {
			t.Errorf("%d tasks, %d steps, %d runs: %+v", len(r.Tasks), len(r.Steps), a.runsOf(id), r.Steps)
		}
		for i, task := range r.Tasks {
			if task.Status != work.Completed || !strings.Contains(task.Result, fmt.Sprint("Do part ", i)) {
				t.Errorf("%+v", task)
			}
		}
	}

	// Someone cancels work on the server that doesn't run it.
	claude := a.workAgent("slow", spec.HarnessClaudeAgentSDK, "claude-sonnet-4-6", "")
	slow := a.postJSON("/v1/work", map[string]any{"agentId": claude, "prompt": "Take your time"}, http.StatusCreated)["id"].(string)
	b.waitWork(slow, "its run began", func(r work.Record) bool { return r.ThreadID != "" })
	time.Sleep(time.Second)
	b.postJSON("/v1/work/"+slow+"/cancel", nil, http.StatusOK)
	r := a.waitWork(slow, "it is cancelled", func(r work.Record) bool { return r.Status == work.StatusCancelled && r.Open == "" })
	if run := a.record(r.Steps[0].RunID); run["status"] != "cancelled" {
		t.Errorf("its run: %v", run)
	}
}

// The lead agent and one of its tasks run on a connected cluster.
func TestE2E_WorkOnAConnectedCluster(t *testing.T) {
	bin := buildBinary(t, "../control-plane/cmd/yaaf-controlplane")
	sims := simulators.Start()
	defer sims.Close()
	addr := freeAddr(t)
	in := startInstance(t, bin, addr, sims)
	p := newPlane(t, "http://"+addr, in.join("http://"+addr), sims)
	p.start()
	in.waitCluster("online")
	helper := in.workAgent("helper", spec.HarnessOpenAIAgents, "gpt-5.4-mini", "")
	lead := in.workAgent("lead", spec.HarnessClaudeAgentSDK, "claude-sonnet-4-6", "vpc", helper)
	id := in.postJSON("/v1/work", map[string]any{"agentId": lead, "prompt": splitInto(
		map[string]any{"agentId": helper, "title": "here", "prompt": "Do it here"},
		map[string]any{"agentId": lead, "title": "there", "prompt": "Do it there"},
	)}, http.StatusCreated)["id"].(string)
	r := in.waitWork(id, "it is ready", isReady)
	if len(r.Tasks) != 2 || len(r.Steps) != 4 {
		t.Fatalf("%+v", r)
	}
	for i, want := range []string{"", "vpc"} {
		task := r.Tasks[i]
		step := r.Step(task.ID + "-1")
		if run := in.record(step.RunID); task.Status != work.Completed || (want != "" && run["clusterId"] != want) {
			t.Errorf("%+v ran as %v", task, run)
		}
	}
}
