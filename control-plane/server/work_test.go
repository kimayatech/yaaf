package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/work"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

func (e *testEnv) getWork(t *testing.T, id string) (v workView) {
	t.Helper()
	b, _ := json.Marshal(e.want(t, http.StatusOK, http.MethodGet, "/v1/work/"+id, nil))
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func (e *testEnv) waitWork(t *testing.T, id, status string) workView {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		v := e.getWork(t, id)
		if v.Status == status && v.Open == "" {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("the work is %s (%s), want %s: %+v", v.Status, v.Reason, status, v)
		}
	}
}

func startTask(t *testing.T, e *testEnv, run, call string, args map[string]any) string {
	t.Helper()
	res, err := e.srv.WorkTool(context.Background(), run, call, mcpproxy.StartTaskTool, args)
	if err != nil {
		t.Error(err)
	}
	text, _ := res.Output.(string)
	if res.IsError {
		return "error: " + text
	}
	return text
}

func TestWorkWithTasks(t *testing.T) {
	e, d := heldEnv(t)
	d.say = "So far"
	e.persistIn(enterprise.NewMemoryPersistence())
	helper := e.tenantAgent("agt_helper", defaultTenant)
	stranger := e.tenantAgent("agt_stranger", defaultTenant)
	rec, err := e.srv.Store.CreateAgent(spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "agt_lead", Name: "lead", Labels: map[string]string{"tenantId": defaultTenant}},
		Runtime:  spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		// Only the control plane says whom a run can give tasks to.
		Tools: spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{DelegateAgents: []string{helper.Metadata.ID, "agt_gone"}, TaskAgents: []spec.TaskAgent{{ID: stranger.Metadata.ID}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	lead := rec.ActiveSpec()
	prompts := make(chan protocol.StartRunCommand, 20)
	d.during = func(ctx context.Context, cmd protocol.StartRunCommand) {
		prompts <- cmd
		agents := cmd.Agent.Tools.BuiltIn.TaskAgents
		if strings.HasPrefix(cmd.Prompt, "Do ") {
			if len(agents) != 0 {
				t.Errorf("the agent of a task can start tasks: %+v", agents)
			}
			if got := startTask(t, e, cmd.RunID, "wrk_x", map[string]any{"agentId": helper.Metadata.ID, "prompt": "more"}); !strings.HasPrefix(got, "error: ") {
				t.Errorf("it started one: %s", got)
			}
			return
		}
		if len(agents) != 2 || agents[0].ID != lead.Metadata.ID || agents[1].ID != helper.Metadata.ID {
			t.Errorf("agents: %+v", agents)
		}
		if cmd.Prompt != "Split it" {
			return
		}
		for i, agent := range []string{helper.Metadata.ID, helper.Metadata.ID, lead.Metadata.ID} {
			args := map[string]any{"agentId": agent, "title": fmt.Sprint("part ", i), "prompt": fmt.Sprint("Do ", i)}
			first := startTask(t, e, cmd.RunID, fmt.Sprint("wrk_", i), args)
			if again := startTask(t, e, cmd.RunID, fmt.Sprint("wrk_", i), args); strings.HasPrefix(first, "error") || again[:22] != first[:22] {
				t.Errorf("%s, then %s", first, again)
			}
		}
		if got := startTask(t, e, cmd.RunID, "wrk_9", map[string]any{"agentId": stranger.Metadata.ID, "prompt": "x"}); !strings.Contains(got, "can't give tasks") {
			t.Errorf("an agent that isn't allowed: %s", got)
		}
	}
	made := e.want(t, http.StatusCreated, http.MethodPost, "/v1/work", map[string]any{"agentId": lead.Metadata.ID, "prompt": "Split it", "title": "The export"})
	id := made["id"].(string)
	for range 4 { // the lead and its three tasks, all at the same time
		d.nextStart(t)
	}
	if v := e.getWork(t, id); v.Status != work.StatusWorking || len(v.Tasks) != 3 || v.EndUserID != "work:"+id {
		t.Errorf("%+v", v)
	}
	if got := e.want(t, http.StatusConflict, http.MethodPost, "/v1/work/"+id+"/done", nil); !strings.Contains(fmt.Sprint(got["error"]), "still working") {
		t.Errorf("%v", got)
	}
	close(d.finish)
	v := e.waitWork(t, id, work.StatusReady)
	if len(v.Steps) != 5 || v.Summary != "done" || v.ThreadID == "" {
		t.Errorf("%+v", v)
	}
	cost := 0.0
	for _, st := range v.Steps {
		run, ok := e.srv.getRun(st.RunID)
		if !ok || run.WorkID != id || run.WorkStep != st.ID || run.EndUserID != v.EndUserID || (run.AgentID == lead.Metadata.ID && run.CostUSD <= 0) {
			t.Errorf("the run of %s: %+v", st.ID, run)
		}
		cost += run.CostUSD
	}
	if diff := v.CostUSD - cost; diff > 1e-9 || diff < -1e-9 {
		t.Errorf("cost %f, its runs %f", v.CostUSD, cost)
	}
	threads := map[string]bool{v.ThreadID: true}
	for _, task := range v.Tasks {
		if task.Status != work.Completed || task.Result != "done" || threads[task.ThreadID] {
			t.Errorf("%+v", task)
		}
		threads[task.ThreadID] = true
	}
	last := ""
	for range 5 {
		if cmd := <-prompts; !strings.HasPrefix(cmd.Prompt, "Do ") {
			last = cmd.Prompt
		}
	}
	if !strings.Contains(last, "part 0") || !strings.Contains(last, "part 2") {
		t.Errorf("the lead's second prompt: %s", last)
	}

	e.want(t, http.StatusOK, http.MethodPost, "/v1/work/"+id+"/messages", map[string]any{"text": "One more thing"})
	if v = e.waitWork(t, id, work.StatusReady); len(v.Steps) != 6 {
		t.Errorf("after a message: %+v", v.Steps)
	}
	e.want(t, http.StatusOK, http.MethodPost, "/v1/work/"+id+"/done", nil)
	list := e.want(t, http.StatusOK, http.MethodGet, "/v1/work?status=done&agentId="+lead.Metadata.ID, nil)["work"].([]any)
	if len(list) != 1 || len(list[0].(map[string]any)["tasks"].([]any)) != 3 {
		t.Errorf("%v", list)
	}
	for closed, want := range map[string]int{"true": 1, "false": 0} {
		if n := len(e.want(t, http.StatusOK, http.MethodGet, "/v1/work?closed="+closed, nil)["work"].([]any)); n != want {
			t.Errorf("closed %s: %d", closed, n)
		}
	}
	if n := len(e.want(t, http.StatusOK, http.MethodGet, "/v1/work?status=ready", nil)["work"].([]any)); n != 0 {
		t.Errorf("%d are ready", n)
	}

	// A user's or an agent's deletion takes the work along.
	if err := e.srv.Governance.DeleteWork(map[string]string{"tenantId": defaultTenant, "accountId": "", "endUserId": "someone"}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	e.getWork(t, id)
	e.want(t, http.StatusOK, http.MethodDelete, "/v1/agents/"+lead.Metadata.ID, nil)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if resp, _ := e.do(http.MethodGet, "/v1/work/"+id, "", nil); resp.StatusCode == http.StatusNotFound {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("the work of a deleted agent is still there")
		}
	}
}

func TestTasksLeaveApprovalsToTheTeamLikeTheirLead(t *testing.T) {
	for _, staff := range []bool{true, false} {
		e, d := heldEnv(t)
		e.persistIn(enterprise.NewMemoryPersistence())
		helper := e.tenantAgent("agt_helper", defaultTenant)
		lead := spec.AgentSpec{
			Metadata: spec.AgentMetadata{ID: "agt_lead", Name: "lead", Labels: map[string]string{"tenantId": defaultTenant}},
			Runtime:  spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
			Tools:    spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{DelegateAgents: []string{helper.Metadata.ID}}},
		}
		if staff {
			lead.Policies.Approvals.Approvers = spec.ApproversStaff
		}
		if _, err := e.srv.Store.CreateAgent(lead); err != nil {
			t.Fatal(err)
		}
		d.during = func(_ context.Context, cmd protocol.StartRunCommand) {
			if cmd.Prompt == "Split it" {
				startTask(t, e, cmd.RunID, "wrk_1", map[string]any{"agentId": helper.Metadata.ID, "prompt": "Do it"})
			}
		}
		close(d.finish)
		id := e.want(t, http.StatusCreated, http.MethodPost, "/v1/work", map[string]any{"agentId": "agt_lead", "prompt": "Split it", "endUserId": "alice"})["id"].(string)
		for _, st := range e.waitWork(t, id, work.StatusReady).Steps {
			if run, ok := e.srv.getRun(st.RunID); !ok || run.StaffApprovals != staff {
				t.Errorf("lead %v: the run of %s: %v", staff, st.ID, run.StaffApprovals)
			}
		}
	}
}

func TestCancelWork(t *testing.T) {
	e, d := heldEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	lead := e.tenantAgent("agt_lead", defaultTenant)
	d.during = func(ctx context.Context, cmd protocol.StartRunCommand) {
		if cmd.Prompt == "Split it" {
			for i := range 3 {
				startTask(t, e, cmd.RunID, fmt.Sprint("wrk_", i), map[string]any{"agentId": lead.Metadata.ID, "prompt": "Do it"})
			}
		}
	}
	id := e.want(t, http.StatusCreated, http.MethodPost, "/v1/work", map[string]any{
		"agentId": lead.Metadata.ID, "prompt": "Split it", "limits": map[string]any{"maxParallel": 2},
	})["id"].(string)
	for range 3 {
		d.nextStart(t)
	}
	d.noStart(t, "two tasks go on already")
	e.want(t, http.StatusOK, http.MethodPost, "/v1/work/"+id+"/cancel", nil)
	v := e.waitWork(t, id, work.StatusCancelled)
	for _, st := range v.Steps {
		if run, _ := e.srv.getRun(st.RunID); run.Status != "cancelled" {
			t.Errorf("%s: %+v", st.ID, run)
		}
	}
	for _, task := range v.Tasks {
		if task.Status != work.StatusCancelled {
			t.Errorf("%+v", task)
		}
	}
	d.noStart(t, "the work is cancelled")
	e.want(t, http.StatusConflict, http.MethodPost, "/v1/work/"+id+"/messages", map[string]any{"text": "go on"})
}

func TestWorkGoesOnAfterItsInstanceDied(t *testing.T) {
	e, d := heldEnv(t)
	p := enterprise.NewMemoryPersistence()
	e.persistIn(p)
	lead := e.tenantAgent("agt_lead", defaultTenant)
	id := e.want(t, http.StatusCreated, http.MethodPost, "/v1/work", map[string]any{"agentId": lead.Metadata.ID, "prompt": "Fix it"})["id"].(string)
	d.nextStart(t)

	next, d2 := e.restarted(t, p)
	next.srv.RecoverRuns(t.Context(), false)
	if got := d2.nextStart(t); got != lead.Metadata.ID {
		t.Fatalf("%s started", got)
	}
	close(d2.finish)
	v := next.waitWork(t, id, work.StatusReady)
	if len(v.Steps) != 2 || v.Steps[0].Status != work.Failed || v.Steps[1].Restarts != 1 || v.Tasks == nil {
		t.Errorf("%+v", v.Steps)
	}

	// One died after it saved the step, another after it named the run.
	begin := func(prompt string, begun bool) string {
		r, err := work.New(work.Record{TenantID: defaultTenant, AgentID: lead.Metadata.ID}, prompt, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		if begun {
			r.Begin("lead-1", "run_lost", "", 0, time.Now().UTC())
		}
		if err := next.srv.Governance.NewWork(r); err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	for _, begun := range []bool{false, true} {
		id := begin("Fix it", begun)
		next.srv.sweepWork()
		v := next.waitWork(t, id, work.StatusReady)
		if msgs, _ := next.srv.Store.ThreadMessages(v.ThreadID); msgs[v.ThreadID][0].Content != "Fix it" {
			t.Errorf("begun %v: %+v", begun, msgs)
		}
	}
}

func TestAJobThatEndedWithoutARun(t *testing.T) {
	e, d := heldEnv(t)
	p := enterprise.NewMemoryPersistence()
	e.persistIn(p)
	js := jobs.NewPersistenceJobStore(p)
	e.srv.Jobs.AttachStore(js)
	lead := e.tenantAgent("agt_lead", defaultTenant)
	close(d.finish)
	for why, c := range map[string]struct {
		status jobs.Status
		since  time.Duration
		steps  int
	}{
		"an instance that knows no work ran it": {jobs.StatusCompleted, 0, 2},
		"its instance died":                     {jobs.StatusRunning, time.Hour, 2},
		"it is running":                         {jobs.StatusRunning, 0, 1},
	} {
		now := time.Now().UTC()
		r, err := work.New(work.Record{TenantID: defaultTenant, AgentID: lead.Metadata.ID}, "Fix it", now)
		if err == nil {
			err = e.srv.Governance.NewWork(r)
		}
		if err == nil {
			err = js.SaveJob(jobs.Job{ID: workJobID(r.ID, "lead-1"), TenantID: defaultTenant, AgentID: r.AgentID, WorkID: r.ID, WorkStep: "lead-1", Status: c.status, CreatedAt: now, UpdatedAt: now.Add(-c.since)})
		}
		if err != nil {
			t.Fatal(err)
		}
		e.srv.sweepWork()
		if c.steps == 2 {
			e.waitWork(t, r.ID, work.StatusReady)
		}
		if v := e.getWork(t, r.ID); len(v.Steps) != c.steps {
			t.Errorf("%s: %+v", why, v.Steps)
		}
	}
}

func TestOlderInstancesLeaveWorkJobsAlone(t *testing.T) {
	db := testDatabase(t)
	js := jobs.NewPostgresJobStore(db)
	now := time.Now().UTC()
	job := jobs.Job{ID: "work_1:lead-1", TenantID: defaultTenant, AgentID: "agt_1", WorkID: "work_1", WorkStep: "lead-1", Status: jobs.StatusQueued, RunAfter: now, CreatedAt: now, UpdatedAt: now}
	if _, err := js.InsertJobIfAbsent(job); err != nil {
		t.Fatal(err)
	}
	for _, what := range []string{"new", "stale"} {
		var claimable int
		if err := db.QueryRow(`SELECT count(*) FROM background_jobs WHERE status = 'queued'`).Scan(&claimable); err != nil || claimable != 0 {
			t.Errorf("%s: an older instance finds %d, %v", what, claimable, err)
		}
		if got, _, err := js.GetJob(job.ID); err != nil || got.Status != jobs.StatusQueued {
			t.Errorf("%s: %+v %v", what, got, err)
		}
		if got, err := js.ClaimNextJob(t.Context(), time.Now().Add(time.Minute)); err != nil || got == nil || got.ID != job.ID {
			t.Fatalf("%s: %+v %v", what, got, err)
		}
		if n, err := js.RequeueStaleRunning(t.Context(), time.Now().Add(time.Hour)); err != nil || n != 1 {
			t.Fatalf("%s: %d %v", what, n, err)
		}
	}
}

func TestWorkThatCantStart(t *testing.T) {
	e, d := heldEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	close(d.finish)
	lead := e.tenantAgent("agt_lead", defaultTenant)
	if got := e.want(t, http.StatusConflict, http.MethodPost, "/v1/work", map[string]any{"agentId": lead.Metadata.ID, "prompt": "x", "environment": "prod"}); !strings.Contains(fmt.Sprint(got["error"]), "no version in prod") {
		t.Errorf("%v", got)
	}
	for _, bad := range []map[string]any{
		{"agentId": lead.Metadata.ID},
		{"agentId": lead.Metadata.ID, "prompt": "x", "limits": map[string]any{"maxTasks": 1000}},
		{"agentId": lead.Metadata.ID, "prompt": "x", "tasks": 3},
		{"agentId": lead.Metadata.ID, "prompt": "x", "environment": "staging"},
	} {
		e.want(t, http.StatusBadRequest, http.MethodPost, "/v1/work", bad)
	}
	r, err := work.New(work.Record{TenantID: defaultTenant, AgentID: lead.Metadata.ID, Environment: "prod"}, "x", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Governance.NewWork(r); err != nil {
		t.Fatal(err)
	}
	e.srv.sweepWork()
	if v := e.waitWork(t, r.ID, work.StatusNeedsYou); !strings.Contains(v.Reason, "no version in prod") {
		t.Errorf("%q", v.Reason)
	}

	// Others don't see it.
	_, made := e.do(http.MethodPost, "/v1/api-keys", "", map[string]any{"name": "viewer", "role": "viewer"})
	viewer, _ := made["secret"].(string)
	if resp, _ := e.do(http.MethodPost, "/v1/work", viewer, map[string]any{"agentId": lead.Metadata.ID, "prompt": "x"}); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a viewer started work: %d", resp.StatusCode)
	}
	if resp, _ := e.do(http.MethodPost, "/v1/work/"+r.ID+"/cancel", viewer, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a viewer cancelled work: %d", resp.StatusCode)
	}
	if e.getWork(t, r.ID).Status != work.StatusNeedsYou {
		t.Error("it changed")
	}
}

func TestEachTaskHasABranch(t *testing.T) {
	e, _ := heldEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	for _, a := range []enterprise.GitAccess{
		{ID: "git_1", Kind: "token", TenantID: defaultTenant, Repositories: []string{"github.com/acme/*"}, Push: []string{"release", "yaaf/*", "*-fix"}},
		{ID: "git_2", Kind: "token", TenantID: defaultTenant, Repositories: []string{"gitlab.com/acme/*"}, Push: []string{"agents"}},
	} {
		if _, err := e.srv.Governance.SaveGitAccess(a); err != nil {
			t.Fatal(err)
		}
	}
	rec := work.Record{ID: "work_0123456789abcdef", TenantID: defaultTenant, Repositories: []spec.Repository{
		{URL: "https://github.com/acme/shop"},
		{URL: "https://github.com/acme/web", Push: []string{"yaaf/web-*"}},
		{URL: "https://github.com/acme/docs", ReadOnly: true},
		{URL: "https://gitlab.com/acme/api"},
		{URL: "https://example.com/public/lib"},
	}}
	repos, branch, err := e.srv.taskRepositories(rec, "task_fedcba9876543210", spec.AgentSpec{})
	if err != nil || branch != "yaaf/01234567-fedcba98" {
		t.Fatalf("%q %v", branch, err)
	}
	may, err := e.srv.withPushBranches(defaultTenant, repos)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"yaaf/01234567-fedcba98", "yaaf/web-01234567-fedcba98", "", "agents", ""} {
		if got := strings.Join(may[i].Push, " "); got != want {
			t.Errorf("%s: may push %q, want %q", repos[i].URL, got, want)
		}
	}
	if len(rec.Repositories[0].Push) != 0 {
		t.Error("the record changed")
	}

	// An agent that is asked for help gets the same, if it works in repositories.
	r, err := work.New(work.Record{TenantID: defaultTenant, AgentID: "agt_lead", Repositories: rec.Repositories[:1]}, "Fix it", time.Now().UTC())
	if err == nil {
		err = e.srv.Governance.NewWork(r)
	}
	var task work.Task
	if err == nil {
		_, err = e.srv.Governance.ChangeWork(r.ID, func(r *work.Record) (err error) {
			task, err = r.StartTask("lead-1", "wrk_1", "agt_1", "", "Do it", time.Now().UTC())
			return err
		})
	}
	if err != nil {
		t.Fatal(err)
	}
	works := spec.AgentSpec{Runtime: spec.RuntimeSpec{Repositories: []spec.Repository{{URL: "https://github.com/acme/other"}}}}
	want, _, _ := e.srv.taskRepositories(*r, task.ID, works)
	e.srv.putRun(&RunRecord{ID: "run_lead", WorkID: r.ID, WorkStep: "lead-1"})
	e.srv.putRun(&RunRecord{ID: "run_task", WorkID: r.ID, WorkStep: task.ID + "-1"})
	e.srv.putRun(&RunRecord{ID: "run_other"})
	for _, c := range []struct {
		run  string
		sp   spec.AgentSpec
		want []spec.Repository
	}{{"run_lead", works, r.Repositories}, {"run_task", works, want}, {"run_task", spec.AgentSpec{}, nil}, {"run_other", works, nil}} {
		if got, err := e.srv.helperRepositories(c.run, c.sp); err != nil || toJSON(got) != toJSON(c.want) {
			t.Errorf("%s: %s %v", c.run, toJSON(got), err)
		}
	}
	if len(want) != 1 || len(want[0].Push) != 1 || !strings.HasPrefix(want[0].Push[0], "yaaf/") {
		t.Errorf("%+v", want)
	}
	// A helper of a task that goes on from that one gets the first task's branch, which is
	// the one the pull request is on.
	if _, err := e.srv.Governance.ChangeWork(r.ID, func(r *work.Record) error {
		r.Tasks = append(r.Tasks, work.Task{ID: "task_next", AgentID: "agt_1", After: task.ID, Status: work.Running})
		r.Steps = append(r.Steps, work.Step{ID: "task_next-1", TaskID: "task_next", Status: work.Running})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.srv.putRun(&RunRecord{ID: "run_next", WorkID: r.ID, WorkStep: "task_next-1"})
	if got, err := e.srv.helperRepositories("run_next", works); err != nil || toJSON(got) != toJSON(want) {
		t.Errorf("a helper of the task that goes on: %s %v, want %s", toJSON(got), err, toJSON(want))
	}

	rec.Repositories = []spec.Repository{{URL: "https://github.com/acme/shop", Push: []string{"main"}}}
	if _, _, err := e.srv.taskRepositories(rec, "task_1", spec.AgentSpec{}); err == nil {
		t.Error("a branch that the workspace doesn't allow")
	}
}

func TestEventsAboutOneThingGoToOnePieceOfWork(t *testing.T) {
	e, d := heldEnv(t)
	d.say = "On it"
	e.persistIn(enterprise.NewMemoryPersistence())
	lead := e.tenantAgent("agt_lead", defaultTenant)
	trigger := func(name string) enterprise.Trigger {
		t.Helper()
		id := e.want(t, http.StatusCreated, http.MethodPost, triggersPath, map[string]any{"agentId": lead.Metadata.ID, "name": name, "environment": "dev", "prompt": name + " {{ticket.id}}: {{ticket.text}}",
			"work": map[string]any{"about": "ticket.id", "title": "ticket.title", "limits": map[string]any{"maxCostUsd": 5}}})["id"].(string)
		tr, err := e.srv.Governance.TriggerByID(id)
		if err != nil {
			t.Fatal(err)
		}
		return tr
	}
	opened, commented := trigger("opened"), trigger("commented")
	e.want(t, http.StatusBadRequest, http.MethodPost, triggersPath, map[string]any{"agentId": lead.Metadata.ID, "name": "x", "prompt": "x", "work": map[string]any{"about": "{{ticket}}"}})
	send := func(tr enterprise.Trigger, delivery, ticket, text string) {
		t.Helper()
		got, _, err := e.srv.fireTrigger(tr, delivery, map[string]any{"ticket": map[string]any{"id": ticket, "title": "The  export\nis empty", "text": text}}, "")
		if err != nil || got.Status != "started" {
			t.Fatalf("%+v %v", got, err)
		}
	}
	all := func(n int) []work.Record {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			recs, err := e.srv.Governance.Work(defaultTenant)
			if err != nil {
				t.Fatal(err)
			}
			said := 0
			for _, r := range recs {
				said += len(r.Messages)
			}
			if said == n {
				return recs
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d messages, want %d: %+v", said, n, recs)
			}
		}
	}
	send(opened, "1", "T-1", strings.Repeat("long ", 40<<10))
	r := all(1)[0]
	if r.Title != "The export is empty" || r.About != "T-1" || r.TriggerID != opened.ID || r.Limits.MaxCostUSD != 5 || r.EndUserID != "trigger:"+opened.ID || !strings.Contains(r.Messages[0].Text, "[cut off]") {
		t.Fatalf("%.500v", r)
	}
	send(commented, "2", "T-1", "It is the CSV one")
	send(opened, "3", "T-2", "Another")
	for _, rec := range all(3) {
		if rec.ID == r.ID && (len(rec.Messages) != 2 || !strings.Contains(rec.Messages[1].Text, "It is the CSV one")) {
			t.Errorf("%.500v", rec)
		}
	}

	// A job that runs again changes nothing.
	job, _ := e.srv.Jobs.Get(triggerJobID(commented, "2"))
	if err := e.srv.executeBackgroundJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	all(3)

	e.want(t, http.StatusOK, http.MethodPost, "/v1/work/"+r.ID+"/cancel", nil)
	send(commented, "4", "T-1", "Please go on")
	if recs := all(4); len(recs) != 3 {
		t.Errorf("after it was cancelled: %d pieces of work", len(recs))
	}
	if err := e.srv.executeBackgroundJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	all(4) // the old event was heard already

	// While the lead agent has too many messages to read, an event waits. Once the record is
	// full, the event starts another piece of work.
	about, _ := e.srv.Jobs.Get(triggerJobID(opened, "3"))
	next := *about
	next.ID, next.CreatedAt = "job_next", time.Now()
	for i := range 200 {
		if _, err := e.srv.Governance.ChangeWork(about.WorkID, func(r *work.Record) error { return r.Say("more", "me", time.Now()) }); errors.Is(err, work.ErrFull) {
			break
		} else if err != nil || i > 50 {
			t.Fatal(i, err)
		}
	}
	if err := e.srv.executeBackgroundJob(context.Background(), &next); !errors.Is(err, jobs.ErrLater) {
		t.Errorf("a full inbox: %v", err)
	}
	if _, err := e.srv.Governance.ChangeWork(about.WorkID, func(r *work.Record) error {
		for len(r.Messages) < 200 {
			r.Messages = append(r.Messages, r.Messages[0])
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.executeBackgroundJob(context.Background(), &next); err != nil {
		t.Errorf("a full record: %v", err)
	}
	if r, err := e.srv.Governance.WorkByID(about.WorkID + "-1"); err != nil || len(r.Messages) != 1 {
		t.Errorf("%+v %v", r, err)
	}

	// It also waits while the workspace has too much work going on.
	for i := 0; ; i++ {
		err := e.srv.Governance.NewWork(&work.Record{TenantID: defaultTenant, Open: "true"})
		if errors.Is(err, enterprise.ErrConflict) {
			break
		} else if err != nil || i > 300 {
			t.Fatal(i, err)
		}
	}
	next.ID, next.WorkID = "job_another", "work_another"
	if err := e.srv.executeBackgroundJob(context.Background(), &next); !errors.Is(err, jobs.ErrLater) {
		t.Errorf("too much work: %v", err)
	}
	next.CreatedAt = time.Now().Add(-25 * time.Hour)
	if err := e.srv.executeBackgroundJob(context.Background(), &next); !errors.Is(err, enterprise.ErrConflict) {
		t.Errorf("after a day: %v", err)
	}
}

// A task that names an earlier one in "after" runs in that task's thread, so its agent has
// the same files, history and branch.
func TestATaskGoesOnInTheEarlierTasksThread(t *testing.T) {
	e, d := heldEnv(t)
	d.say = "done"
	close(d.finish)
	e.persistIn(enterprise.NewMemoryPersistence())
	helper := e.tenantAgent("agt_helper", defaultTenant)
	rec, err := e.srv.Store.CreateAgent(spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "agt_lead", Name: "lead", Labels: map[string]string{"tenantId": defaultTenant}},
		Runtime:  spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		Tools:    spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{DelegateAgents: []string{helper.Metadata.ID}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	threads := make(chan string, 10)
	var work string
	d.during = func(ctx context.Context, cmd protocol.StartRunCommand) {
		switch {
		case cmd.Prompt == "Build it":
			if got := startTask(t, e, cmd.RunID, "wrk_1", map[string]any{"agentId": helper.Metadata.ID, "title": "build", "prompt": "Do the change"}); strings.HasPrefix(got, "error") {
				t.Error(got)
			}
		case strings.HasPrefix(cmd.Prompt, "Do "):
			threads <- cmd.ThreadID
		case len(e.getWork(t, work).Tasks) == 1:
			first := e.getWork(t, work).Tasks[0].ID
			if got := startTask(t, e, cmd.RunID, "wrk_2", map[string]any{"agentId": helper.Metadata.ID, "title": "fix", "prompt": "Do the review's points", "after": first}); strings.HasPrefix(got, "error") {
				t.Error(got)
			}
		}
	}
	work = e.want(t, http.StatusCreated, http.MethodPost, "/v1/work", map[string]any{"agentId": rec.ActiveSpec().Metadata.ID, "prompt": "Build it"})["id"].(string)
	v := e.waitWork(t, work, "ready")
	if len(v.Tasks) != 2 || v.Tasks[1].After != v.Tasks[0].ID || v.Tasks[1].ThreadID != v.Tasks[0].ThreadID || v.Tasks[1].Status != "completed" {
		t.Fatalf("tasks: %+v", v.Tasks)
	}
	if a, b := <-threads, <-threads; a != b || a != v.Tasks[0].ThreadID {
		t.Errorf("the two runs were in threads %s and %s", a, b)
	}
}
