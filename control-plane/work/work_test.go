package work

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

func newRecord(t *testing.T, l Limits) *Record {
	t.Helper()
	r, err := New(Record{ID: "work_1", AgentID: "agt_lead", Limits: l}, "Fix issue 7\nThe export is empty.", now)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// run has every step that can start get a run, and returns their ids.
func run(t *testing.T, r *Record) (ids []string) {
	t.Helper()
	for _, st := range r.Steps {
		if st.Status == Running && st.RunID == "" {
			if !r.Begin(st.ID, "run_"+st.ID, "thr_"+st.TaskID, 0, now) {
				t.Fatalf("%s can't begin", st.ID)
			}
			ids = append(ids, st.ID)
		}
	}
	return ids
}

func start(t *testing.T, r *Record, step, name string) Task {
	t.Helper()
	task, err := r.StartTask(step, "call-"+name, "agt_worker", name, "Do "+name, now)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func done(text string) Outcome { return Outcome{Status: Completed, Text: text} }

func TestTasksGoOnTogetherAndTheLeadGetsTheResults(t *testing.T) {
	r := newRecord(t, Limits{MaxParallel: 2})
	if r.Title != "Fix issue 7" || r.Status != StatusWorking || strings.Join(run(t, r), " ") != "lead-1" {
		t.Fatalf("%+v", r)
	}
	if p := r.Prompt("lead-1"); p != "Fix issue 7\nThe export is empty." {
		t.Errorf("prompt: %q", p)
	}
	a, b, c := start(t, r, "lead-1", "a"), start(t, r, "lead-1", "b"), start(t, r, "lead-1", "c")
	if again := start(t, r, "lead-1", "a"); again.ID != a.ID || len(r.Tasks) != 3 {
		t.Errorf("a repeated call made another task: %+v", r.Tasks)
	}
	if got := run(t, r); len(got) != 2 || r.Task(c.ID).Status != Queued {
		t.Errorf("started %v, and c is %s", got, r.Task(c.ID).Status)
	}
	r.End("lead-1", done("Started three."), now)
	if r.Status != StatusWorking {
		t.Errorf("%s", r.Status)
	}
	r.End(a.ID+"-1", done("A is done"), now)
	if got := run(t, r); len(got) != 1 || got[0] != c.ID+"-1" {
		t.Errorf("after a: %v", got)
	}
	r.End(b.ID+"-1", Outcome{Status: Failed, Error: "no tests"}, now)
	if got := run(t, r); len(got) != 0 {
		t.Errorf("the lead started before the last task ended: %v", got)
	}
	if r.End(b.ID+"-1", done("late"), now) || r.Task(b.ID).Status != Failed {
		t.Error("a step ended twice")
	}
	r.End(c.ID+"-1", done("C is done"), now)
	if got := run(t, r); len(got) != 1 || got[0] != "lead-2" {
		t.Fatalf("after the last task: %v", got)
	}
	for _, want := range []string{"A is done", "Error: no tests", "C is done", b.ID + ", failed", "No other task is going on"} {
		if !strings.Contains(r.Prompt("lead-2"), want) {
			t.Errorf("the lead isn't told %q:\n%s", want, r.Prompt("lead-2"))
		}
	}
	d := start(t, r, "lead-2", "d")
	run(t, r)
	r.End("lead-2", done("Tried b again."), now)
	r.End(d.ID+"-1", done("B works now"), now)
	run(t, r)
	if p := r.Prompt("lead-3"); strings.Contains(p, "A is done") || !strings.Contains(p, "B works now") {
		t.Errorf("the third turn: %s", p)
	}
	r.End("lead-3", done("All fixed."), now)
	if r.Status != StatusReady || r.Open != "" || r.Summary != "All fixed." {
		t.Errorf("%s %q %q", r.Status, r.Open, r.Summary)
	}
	if _, err := r.StartTask("lead-3", "x", "agt_worker", "", "more", now); !errors.Is(err, ErrRefused) {
		t.Errorf("a task after the turn: %v", err)
	}
}

func TestWhatNeedsAPerson(t *testing.T) {
	t.Run("a task that stays failed", func(t *testing.T) {
		r := newRecord(t, Limits{})
		run(t, r)
		a := start(t, r, "lead-1", "a")
		run(t, r)
		r.End("lead-1", done(""), now)
		r.End(a.ID+"-1", Outcome{Status: Failed, Error: "x"}, now)
		run(t, r)
		r.End("lead-2", done("It can't be done."), now)
		if r.Status != StatusNeedsYou || !strings.Contains(r.Reason, "1 task failed") {
			t.Errorf("%s %q", r.Status, r.Reason)
		}
		if err := r.Say("Try it with Go 1.26", "me", now); err != nil {
			t.Fatal(err)
		}
		if got := run(t, r); len(got) != 1 || r.Prompt(got[0]) != "Try it with Go 1.26" || r.Status != StatusWorking {
			t.Errorf("%v %s", got, r.Status)
		}
	})
	t.Run("a lead agent that can't start is told everything later", func(t *testing.T) {
		r := newRecord(t, Limits{})
		r.End("lead-1", Outcome{Status: Failed, Error: "archived", NotBegun: true}, now)
		if r.Status != StatusNeedsYou || len(run(t, r)) != 0 {
			t.Fatalf("%s", r.Status)
		}
		_ = r.Say("Again", "me", now)
		if p := r.Prompt("lead-2"); p != "Fix issue 7\nThe export is empty.\n\nAgain" {
			t.Errorf("%q", p)
		}
	})
	t.Run("the cost limit", func(t *testing.T) {
		r := newRecord(t, Limits{MaxCostUSD: 1})
		run(t, r)
		a := start(t, r, "lead-1", "a")
		run(t, r)
		r.End("lead-1", done(""), now)
		r.AddCost(a.ID+"-1", 1.5)
		r.End(a.ID+"-1", done("ok"), now)
		if len(run(t, r)) != 0 || r.Status != StatusNeedsYou || r.Reason != "The work reached its cost limit of $1.00." {
			t.Fatalf("%s %q", r.Status, r.Reason)
		}
		if err := r.SetLimits(Limits{MaxCostUSD: 5}, now); err != nil || len(run(t, r)) != 1 || r.CostUSD != 1.5 {
			t.Errorf("%v %+v", err, r)
		}
	})
}

func TestARestartGoesOn(t *testing.T) {
	r := newRecord(t, Limits{})
	run(t, r)
	a := start(t, r, "lead-1", "a")
	run(t, r)
	cut := Outcome{Status: Failed, Error: "restarted", CutOff: true}
	r.End(a.ID+"-1", cut, now)
	if got := run(t, r); len(got) != 1 || got[0] != a.ID+"-2" || r.Task(a.ID).Status != Running || !strings.Contains(r.Prompt(got[0]), "restarted") {
		t.Fatalf("%v %q", got, r.Prompt(a.ID+"-2"))
	}
	cut.NotBegun = true
	r.End("lead-1", cut, now)
	if got := run(t, r); len(got) != 1 || r.Prompt(got[0]) != "Fix issue 7\nThe export is empty." {
		t.Fatalf("%v %q", got, r.Prompt("lead-2"))
	}
	r.End(a.ID+"-2", cut, now)
	if got := run(t, r); len(got) != 1 || !strings.Contains(r.Prompt(got[0]), "restarted") { // it had the prompt before
		t.Fatalf("%v %q", got, r.Prompt(a.ID+"-3"))
	}
	r.End(a.ID+"-3", cut, now)
	if len(run(t, r)) != 0 || r.Task(a.ID).Status != Failed {
		t.Errorf("it is started over and over: %+v", r.Task(a.ID))
	}
	r.End("lead-2", cut, now)
	run(t, r)
	r.End("lead-3", cut, now)
	if len(run(t, r)) != 0 || r.Status != StatusNeedsYou {
		t.Errorf("the lead is started over and over: %s", r.Status)
	}
}

func TestCloseWork(t *testing.T) {
	r := newRecord(t, Limits{MaxParallel: 1})
	run(t, r)
	if err := r.Close(StatusDone, now); !errors.Is(err, ErrRefused) {
		t.Errorf("done while it works: %v", err)
	}
	a, b := start(t, r, "lead-1", "a"), start(t, r, "lead-1", "b")
	run(t, r)
	if err := r.Close(StatusCancelled, now); err != nil {
		t.Fatal(err)
	}
	if r.Task(b.ID).Status != StatusCancelled || r.Task(a.ID).Status != Running || r.Open == "" || r.Status != StatusCancelled {
		t.Errorf("%+v", r)
	}
	r.End("lead-1", Outcome{Status: StatusCancelled}, now)
	r.End(a.ID+"-1", Outcome{Status: Failed, CutOff: true}, now)
	if len(run(t, r)) != 0 || r.Open != "" || r.Status != StatusCancelled {
		t.Errorf("%+v", r)
	}
	if err := r.Say("go on", "me", now); !errors.Is(err, ErrRefused) {
		t.Errorf("%v", err)
	}
}

func TestLimitsAndTexts(t *testing.T) {
	r := newRecord(t, Limits{MaxTasks: 1})
	run(t, r)
	start(t, r, "lead-1", "a")
	if _, err := r.StartTask("lead-1", "b", "agt_worker", "b", "b", now); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "1 tasks") {
		t.Errorf("%v", err)
	}
	for _, l := range []Limits{{MaxTasks: 101}, {MaxParallel: -1}, {MaxCostUSD: -1}} {
		if err := l.Check(); err == nil {
			t.Errorf("%+v is allowed", l)
		}
	}
	if _, err := New(Record{}, " ", now); err == nil {
		t.Error("an empty prompt is allowed")
	}
	if _, err := New(Record{}, strings.Repeat("x", MaxPrompt+1), now); err == nil {
		t.Error("a huge prompt is allowed")
	}
}

func TestFailedChecksSendTheAgentBack(t *testing.T) {
	begin := func(r *Record, step string) {
		t.Helper()
		if !r.Begin(step, "run_"+step, "thr", 2, now) {
			t.Fatalf("%s can't begin", step)
		}
	}
	bad := Outcome{Status: Completed, Text: "Finished", Checks: []Check{{Name: "Tests", Output: "1 test failed"}, {Name: "Types", Passed: true, Output: "fine"}},
		PullRequests: []PullRequest{{URL: "https://github.com/acme/shop/pull/7", Repository: "https://github.com/acme/shop"}}}
	good := Outcome{Status: Completed, Text: "Fixed", Checks: []Check{{Name: "Tests", Passed: true}, {Name: "Types", Passed: true}}}

	r := newRecord(t, Limits{MaxRounds: 1})
	begin(r, "lead-1")
	a := start(t, r, "lead-1", "a")
	r.End("lead-1", Outcome{Status: Completed, Checks: bad.Checks}, now) // its checks don't matter while a task is open
	begin(r, a.ID+"-1")
	r.End(a.ID+"-1", bad, now)
	if r.Task(a.ID).Status != Running || len(r.Steps) != 3 {
		t.Fatalf("after failed checks: %+v", r)
	}
	if p := r.Prompt(a.ID + "-2"); !strings.Contains(p, "1 test failed") || strings.Contains(p, "fine") || strings.Contains(p, "Do a") {
		t.Errorf("the agent is told: %s", p)
	}
	// A restart in between keeps the count.
	begin(r, a.ID+"-2")
	r.End(a.ID+"-2", Outcome{Status: Failed, CutOff: true}, now)
	begin(r, a.ID+"-3")
	if p := r.Prompt(a.ID + "-3"); !strings.Contains(p, "restarted") {
		t.Errorf("after a restart: %s", p)
	}
	r.End(a.ID+"-3", bad, now)
	if task := r.Task(a.ID); task.Status != Failed || !strings.Contains(task.Error, "Checks still fail after 1 more turn: Tests") {
		t.Errorf("%+v", task)
	}
	if len(r.PullRequests) != 1 || r.PullRequests[0].TaskID != a.ID {
		t.Errorf("%+v", r.PullRequests)
	}

	// The lead agent has checks as well.
	begin(r, "lead-2")
	r.End("lead-2", bad, now)
	begin(r, "lead-3")
	r.End("lead-3", good, now)
	if r.Status != StatusNeedsYou || !strings.HasPrefix(r.Reason, "1 task failed") || r.Summary != "Fixed" {
		t.Errorf("the task that failed is forgotten: %s %q", r.Status, r.Reason)
	}
	_ = r.Say("Leave that out", "me", now)
	begin(r, "lead-4")
	r.End("lead-4", good, now)
	if r.Status != StatusReady {
		t.Errorf("%s %q", r.Status, r.Reason)
	}

	r = newRecord(t, Limits{})
	begin(r, "lead-1")
	r.End("lead-1", Outcome{Status: Completed, Checks: good.Checks[:1]}, now)
	if r.Status != StatusNeedsYou || !strings.Contains(r.Reason, "didn't run") {
		t.Errorf("without a check's result: %s %q", r.Status, r.Reason)
	}
}

// A server can stop after a run was to go on with something, and before its agent heard of it.
func TestARunThatIsLostBeforeItBegins(t *testing.T) {
	lost := Outcome{Status: Failed, Error: "restarted", CutOff: true, NotBegun: true}
	cut := Outcome{Status: Failed, Error: "restarted", CutOff: true}
	bad := Outcome{Status: Completed, Checks: []Check{{Name: "Tests", Output: "1 test failed"}}}
	failed := Outcome{Status: Failed, Error: "no tests"}
	begin := func(r *Record, step string) {
		t.Helper()
		if !r.Begin(step, "run_"+step, "thr", 1, now) {
			t.Fatalf("%s can't begin: %+v", step, r.Steps)
		}
	}

	r := newRecord(t, Limits{})
	begin(r, "lead-1")
	a := start(t, r, "lead-1", "a")
	r.End("lead-1", done(""), now)
	for _, agent := range []string{a.ID, "lead"} {
		first := map[string]string{a.ID: "-1", "lead": "-2"}[agent]
		next := map[string][]string{a.ID: {"-2", "-3"}, "lead": {"-3", "-4"}}[agent]
		begin(r, agent+first)
		r.End(agent+first, bad, now)
		begin(r, agent+next[0])
		r.End(agent+next[0], lost, now)
		if p := r.Prompt(agent + next[1]); !strings.Contains(p, "1 test failed") || r.Status != StatusWorking || r.Step(agent+next[1]).Round != 1 {
			t.Errorf("%s: %s %q", agent, r.Status, p)
		}
		begin(r, agent+next[1])
		r.End(agent+next[1], Outcome{Status: Completed, Checks: []Check{{Name: "Tests", Passed: true}}}, now)
	}
	if r.Status != StatusReady {
		t.Errorf("%s %q", r.Status, r.Reason)
	}

	// The lead agent hears of a failed task, and then two restarts come.
	r = newRecord(t, Limits{})
	run(t, r)
	a = start(t, r, "lead-1", "a")
	run(t, r)
	r.End("lead-1", done(""), now)
	r.End(a.ID+"-1", failed, now)
	run(t, r)
	r.End("lead-2", cut, now)
	run(t, r)
	r.End("lead-3", lost, now)
	if got := run(t, r); len(got) != 1 || !strings.Contains(r.Prompt(got[0]), "restarted") {
		t.Fatalf("%v %s", got, r.Status)
	}
	r.End("lead-4", done("ok"), now)
	if r.Status != StatusNeedsYou || !strings.HasPrefix(r.Reason, "1 task failed") {
		t.Errorf("%s %q", r.Status, r.Reason)
	}
}

func TestAHigherCostLimitGoesOnWithFailedChecks(t *testing.T) {
	r := newRecord(t, Limits{MaxCostUSD: 1})
	r.Begin("lead-1", "run_1", "thr", 1, now)
	r.AddCost("lead-1", 2)
	r.End("lead-1", Outcome{Status: Completed, Checks: []Check{{Name: "Tests", Output: "1 test failed"}}}, now)
	if r.Status != StatusNeedsYou || !strings.Contains(r.Reason, "cost limit") {
		t.Fatalf("%s %q", r.Status, r.Reason)
	}
	_ = r.SetLimits(Limits{MaxCostUSD: 1.5}, now)
	if r.Status != StatusNeedsYou || len(r.Steps) != 1 {
		t.Fatalf("still at the limit: %s", r.Status)
	}
	_ = r.SetLimits(Limits{MaxCostUSD: 5}, now)
	if r.Status != StatusWorking || !strings.Contains(r.Prompt("lead-2"), "1 test failed") || r.Step("lead-2").Round != 1 {
		t.Errorf("%s %q", r.Status, r.Prompt("lead-2"))
	}
}

// The message may be the answer to what went wrong.
func TestAMessageDuringATurnThatEndsInTrouble(t *testing.T) {
	bad := Outcome{Status: Completed, Checks: []Check{{Name: "Tests", Output: "1 test failed"}}}
	first := func(r *Record, checks int) string {
		r.Begin("lead-1", "run_1", "thr", checks, now)
		return "lead-1"
	}
	for name, c := range map[string]struct {
		working func(r *Record) string // the step of the lead agent that is running
		end     Outcome
	}{
		"checks still fail": {func(r *Record) string {
			r.End(first(r, 1), bad, now)
			r.Begin("lead-2", "run_2", "thr", 1, now)
			return "lead-2"
		}, bad},
		"a task failed": {func(r *Record) string {
			a := start(t, r, first(r, 0), "a")
			run(t, r)
			r.End("lead-1", done(""), now)
			r.End(a.ID+"-1", Outcome{Status: Failed, Error: "no tests"}, now)
			run(t, r)
			return "lead-2"
		}, done("")},
		"the run failed": {func(r *Record) string { return first(r, 0) }, Outcome{Status: Failed, Error: "no model"}},
		"it can't start": {func(r *Record) string { return "lead-1" }, Outcome{Status: Failed, Error: "archived", NotBegun: true}},
	} {
		r := newRecord(t, Limits{MaxRounds: 1})
		step := c.working(r)
		_ = r.Say("Leave that out", "me", now)
		if !r.End(step, c.end, now) {
			t.Fatalf("%s: %+v", name, r.Steps)
		}
		next := r.Steps[len(r.Steps)-1]
		if p := r.Prompt(next.ID); r.Status != StatusWorking || next.ID == step || !strings.HasSuffix(p, "Leave that out") {
			t.Errorf("%s: %s %q %q", name, r.Status, r.Reason, p)
		}
		if name == "a task failed" {
			// Whoever wrote that may not have known about the task.
			r.End(next.ID, done("ok"), now)
			if r.Status != StatusNeedsYou || !strings.HasPrefix(r.Reason, "1 task failed") {
				t.Errorf("%s: %s %q", name, r.Status, r.Reason)
			}
			_ = r.Say("We don't need it", "me", now)
			run(t, r)
			r.End(r.Steps[len(r.Steps)-1].ID, done("ok"), now)
			if r.Status != StatusReady {
				t.Errorf("%s: %s %q", name, r.Status, r.Reason)
			}
			continue
		}
		// A turn that can't start hands its messages back, which doesn't start it over and over.
		r.End(next.ID, Outcome{Status: Failed, Error: "archived", NotBegun: true}, now)
		if r.Status != StatusNeedsYou || len(run(t, r)) != 0 {
			t.Errorf("%s: %s", name, r.Status)
		}
	}
}

func TestAFailedTaskIsntForgotten(t *testing.T) {
	failed := Outcome{Status: Failed, Error: "no tests"}
	for name, c := range map[string]struct {
		during, replaces bool // b ends while the lead agent hears of a, which it replaces
	}{"b ends later": {}, "b ends during the turn": {during: true}, "a is replaced": {replaces: true}} {
		r := newRecord(t, Limits{})
		run(t, r)
		a, b := start(t, r, "lead-1", "a"), start(t, r, "lead-1", "b")
		run(t, r)
		r.End("lead-1", done(""), now)
		r.End(a.ID+"-1", failed, now)
		_ = r.Say("Also update the README", "me", now)
		run(t, r)
		if !strings.Contains(r.Prompt("lead-2"), "no tests") {
			t.Fatalf("%s: %q", name, r.Prompt("lead-2"))
		}
		if c.replaces {
			again := start(t, r, "lead-2", "a2")
			run(t, r)
			r.End(again.ID+"-1", done("A"), now)
		}
		if c.during {
			r.End(b.ID+"-1", done("B"), now)
			r.End("lead-2", done(""), now)
		} else {
			r.End("lead-2", done(""), now)
			r.End(b.ID+"-1", done("B"), now)
		}
		if got := run(t, r); len(got) != 1 || !strings.Contains(r.Prompt(got[0]), "## b") {
			t.Fatalf("%s: %v %s %q", name, got, r.Status, r.Reason)
		}
		r.End("lead-3", done("ok"), now)
		if want := map[bool]string{true: StatusReady, false: StatusNeedsYou}[c.replaces]; r.Status != want {
			t.Errorf("%s: %s %q", name, r.Status, r.Reason)
		}
	}
}

func TestPullRequests(t *testing.T) {
	const url = "https://github.com/acme/shop/pull/7"
	begin := func(r *Record, step string) {
		t.Helper()
		if !r.Begin(step, "run_"+step, "thr", 0, now) {
			t.Fatalf("%s can't begin", step)
		}
	}
	opened := func(l Limits) (*Record, string) {
		r := newRecord(t, l)
		r.TenantID = "acme"
		begin(r, "lead-1")
		a := start(t, r, "lead-1", "a").ID
		r.End("lead-1", done("Started a"), now)
		begin(r, a+"-1")
		if !r.Opened(a+"-1", PullRequest{URL: url}, now) || r.Opened(a+"-1", PullRequest{URL: url}, now) || r.AwaitsPulls != "acme" {
			t.Fatalf("%+v", r)
		}
		return r, a
	}
	finish := func(r *Record, a string) {
		r.End(a+"-1", Outcome{Status: Completed, Text: "ok", PullRequests: []PullRequest{{URL: url}}}, now)
		begin(r, "lead-2")
		r.End("lead-2", done("All open"), now)
	}

	// A failure waits for the agent to end, unless it pushes something newer first.
	r, a := opened(Limits{MaxRounds: 1})
	if !r.PullFailed(url, "c1", 1, "Tests: 1 failed", now) || r.PullFailed(url, "c1", 1, "Tests: 1 failed", now) || len(r.Steps) != 2 {
		t.Fatalf("%+v", r.Steps)
	}
	if !r.PullChanged(url, "c1", "c2", now) || r.PullFailed("https://github.com/acme/shop/pull/8", "c2", 1, "x", now) {
		t.Error("a newer commit")
	}
	finish(r, a)
	if r.Status != StatusReady || len(r.PullRequests) != 1 {
		t.Fatalf("%s %+v", r.Status, r.PullRequests)
	}
	r.PullFailed(url, "c2", 1, "Tests: 2 failed", now)
	if r.Status != StatusWorking || r.Task(a).Status != Running || !strings.Contains(r.Prompt(a+"-2"), "2 failed") || !strings.Contains(r.Prompt(a+"-2"), url) {
		t.Fatalf("%+v", r)
	}
	// A run that never began passes the report on.
	r.End(a+"-2", Outcome{Status: Failed, CutOff: true, NotBegun: true}, now)
	if !strings.Contains(r.Prompt(a+"-3"), "2 failed") {
		t.Errorf("after a restart: %s", r.Prompt(a+"-3"))
	}
	begin(r, a+"-3")
	r.End(a+"-3", done("fixed"), now)
	begin(r, "lead-3")
	r.End("lead-3", done("Fixed"), now)
	r.PullFailed(url, "c3", 1, "Tests: 3 failed", now)
	if task := r.Task(a); task.Status != Failed || !strings.Contains(task.Error, "still fail after 1 more turn") || len(run(t, r)) != 1 {
		t.Errorf("the lead isn't told: %+v", r)
	}

	// Merged while the lead works: done when that ends, and nothing is sent back any more.
	r.PullIs(url, PullMerged, now)
	if r.Closed != "" || r.PullFailed(url, "c4", 1, "x", now) {
		t.Errorf("%+v", r)
	}
	r.End("lead-4", done("ok"), now)
	if r.Status != StatusDone || r.AwaitsPulls != "" {
		t.Errorf("%s %s %+v", r.Status, r.Reason, r.Steps)
	}

	// The cost limit holds it until there is more.
	r, a = opened(Limits{MaxCostUSD: 1})
	finish(r, a)
	r.AddCost("lead-1", 2)
	r.PullFailed(url, "c1", 1, "Tests: 1 failed", now)
	if r.Status != StatusNeedsYou || !strings.Contains(r.Reason, "cost limit") {
		t.Errorf("%s %s", r.Status, r.Reason)
	}
	if err := r.SetLimits(Limits{MaxCostUSD: 5}, now); err != nil || len(run(t, r)) != 1 {
		t.Errorf("%v %+v", err, r)
	}

	// The lead's own pull request needs a person after its rounds.
	r = newRecord(t, Limits{MaxRounds: 1})
	begin(r, "lead-1")
	r.End("lead-1", Outcome{Status: Completed, PullRequests: []PullRequest{{URL: url}}}, now)
	r.PullFailed(url, "c1", 1, "x", now)
	begin(r, "lead-2")
	r.End("lead-2", done("fixed"), now)
	r.PullFailed(url, "c2", 1, "x", now)
	if r.Status != StatusNeedsYou || !strings.Contains(r.Reason, "still fail") {
		t.Errorf("%s %s", r.Status, r.Reason)
	}
	_ = r.Say("Look again", "me", now)
	begin(r, "lead-3")
	r.PullFailed(url, "c3", 1, "x", now)
	_ = r.Say("Leave the last test out", "me", now)
	r.End("lead-3", done(""), now)
	if r.Prompt("lead-4") != "Leave the last test out" {
		t.Errorf("a message in between waits: %s %s", r.Status, r.Reason)
	}
	begin(r, "lead-4")
	r.End("lead-4", done(""), now)
	r.PullIs(url, PullMerged, now) // which is what a person did about it
	if r.Status != StatusDone {
		t.Errorf("%s %s", r.Status, r.Reason)
	}
}

func TestFailuresOfAPullRequest(t *testing.T) {
	const url = "https://github.com/acme/shop/pull/7"
	// opened has the lead agent open a pull request, and go on working or not.
	opened := func(l Limits, working bool) *Record {
		r := newRecord(t, l)
		run(t, r)
		r.Opened("lead-1", PullRequest{URL: url}, now)
		if !working {
			r.End("lead-1", done("Opened"), now)
		}
		return r
	}

	// Each suite of a commit counts, and all of them are one round.
	r := opened(Limits{MaxRounds: 1}, false)
	r.PullFailed(url, "c1", 1, "Lint failed", now)
	run(t, r)
	if !r.PullFailed(url, "c1", 2, "Tests failed", now) || !r.PullFailed(url, "c1", 3, "Docs failed", now) || r.PullFailed(url, "c1", 2, "Tests failed", now) {
		t.Error("a suite is lost, or counts twice")
	}
	r.End("lead-2", done("Lint is right"), now)
	if p := r.Prompt("lead-3"); !strings.Contains(p, "Tests failed") || !strings.Contains(p, "Docs failed") || strings.Contains(p, "Lint") || r.PullRequests[0].Rounds != 1 {
		t.Errorf("%q %+v", p, r.PullRequests)
	}
	run(t, r)
	r.PullChanged(url, "c1", "c2", now)
	if r.PullFailed(url, "c1", 4, "Late", now) {
		t.Error("a failure of an old commit")
	}
	r.End("lead-3", done("All right"), now)
	r.PullFailed(url, "c2", 5, "Tests failed", now)
	if r.Status != StatusNeedsYou || !strings.Contains(r.Reason, "still fail after 1 more turn") || r.PullFailed(url, "c2", 6, "Lint failed", now) {
		t.Errorf("%s %q", r.Status, r.Reason)
	}

	// Someone stops the agent while a failure waits for it.
	r = opened(Limits{}, true)
	r.PullFailed(url, "c1", 1, "Lint failed", now)
	r.End("lead-1", Outcome{Status: StatusCancelled}, now)
	if r.Status != StatusNeedsYou || !strings.Contains(r.Reason, "stopped the lead agent") || len(r.Steps) != 1 {
		t.Errorf("a stopped agent starts again: %s %q", r.Status, r.Reason)
	}

	// Closed and opened again.
	r = opened(Limits{}, false)
	r.PullIs(url, PullClosed, now)
	if r.Status != StatusDone {
		t.Fatalf("%s", r.Status)
	}
	r.PullIs(url, PullOpen, now)
	r.PullFailed(url, "c1", 1, "Lint failed", now)
	if r.Status != StatusWorking {
		t.Errorf("opened again: %s", r.Status)
	}
	r = opened(Limits{}, false)
	_ = r.Close(StatusDone, now)
	r.PullIs(url, PullClosed, now)
	r.PullIs(url, PullOpen, now)
	if r.Status != StatusDone {
		t.Errorf("a person closed the work: %s", r.Status)
	}
}

func TestTooManyMessages(t *testing.T) {
	r := newRecord(t, Limits{})
	run(t, r)
	for range maxInbox {
		if err := r.Say("more", "me", now); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Say("more", "me", now); !errors.Is(err, ErrFull) || errors.Is(err, ErrLong) || !errors.Is(err, ErrRefused) {
		t.Errorf("%v", err)
	}
	r.End("lead-1", done(""), now)
	for len(r.Messages) < maxKept {
		run(t, r)
		_ = r.Say("more", "me", now)
		r.End(r.Steps[len(r.Steps)-1].ID, done(""), now)
	}
	run(t, r)
	if err := r.Say("more", "me", now); !errors.Is(err, ErrLong) || errors.Is(err, ErrFull) {
		t.Errorf("%v", err)
	}
}

func TestAFailedTaskIsFixedAfterGitHubsChecks(t *testing.T) {
	const url = "https://github.com/acme/shop/pull/7"
	r := newRecord(t, Limits{MaxRounds: 1})
	run(t, r)
	a, err := r.StartTask("lead-1", "a", "agt_1", "CSV", "Write the CSV export", now)
	b, err2 := r.StartTask("lead-1", "b", "agt_1", "PDF", "Write the PDF export", now)
	if err != nil || err2 != nil {
		t.Fatal(err, err2)
	}
	aID, bID := a.ID, b.ID
	run(t, r)
	r.End("lead-1", done("Two tasks"), now)
	for _, st := range r.Steps {
		if st.TaskID == aID {
			r.Opened(st.ID, PullRequest{URL: url}, now)
		}
	}
	for _, st := range slices.Clone(r.Steps) {
		if st.Status == Running {
			r.End(st.ID, Outcome{Status: Failed, Error: "broken"}, now)
		}
	}
	run(t, r)
	r.End(r.Steps[len(r.Steps)-1].ID, done("I leave it"), now)
	if r.Status != StatusNeedsYou || !strings.HasPrefix(r.Reason, "2 tasks failed") {
		t.Fatalf("%s %q", r.Status, r.Reason)
	}

	// The lead agent hears how the task ends, and the other failed task still counts.
	r.PullFailed(url, "c1", 1, "Lint failed", now)
	run(t, r)
	r.End(r.Steps[len(r.Steps)-1].ID, done("Fixed"), now)
	lead := r.Steps[len(r.Steps)-1]
	if r.Task(aID).Status != Completed || lead.TaskID != "" || lead.Status != Running || !strings.Contains(r.Prompt(lead.ID), "Fixed") {
		t.Fatalf("%+v %+v", r.Tasks, lead)
	}
	run(t, r)
	r.End(lead.ID, done("Good"), now)
	if r.Status != StatusNeedsYou || !strings.HasPrefix(r.Reason, "1 task failed") || r.Task(bID).Status != Failed {
		t.Errorf("%s %q", r.Status, r.Reason)
	}

	// It gives up, someone allows more rounds, and a newer commit fails.
	r.PullFailed(url, "c2", 2, "Lint failed", now)
	if r.Pull(url).GaveUp == "" {
		t.Fatalf("%+v", r.PullRequests)
	}
	r.Limits.MaxRounds = 2
	r.PullFailed(url, "c3", 3, "Lint failed", now)
	if r.Pull(url).GaveUp != "" || r.Task(aID).Status != Running {
		t.Errorf("%+v %+v", r.PullRequests, r.Tasks)
	}
}

func TestAMergeAfterTheWorkWasDone(t *testing.T) {
	const url = "https://github.com/acme/shop/pull/7"
	r := newRecord(t, Limits{})
	r.TenantID = "ws_1"
	run(t, r)
	r.Opened("lead-1", PullRequest{URL: url}, now)
	r.End("lead-1", done("Opened"), now)
	if r.Unfinished != r.TenantID {
		t.Error("open work isn't listed")
	}
	if err := r.Close(StatusDone, now); err != nil {
		t.Fatal(err)
	}
	if r.AwaitsPulls == "" || r.Unfinished != "" || r.PullFailed(url, "c1", 1, "Lint failed", now) || !r.PullIs(url, PullMerged, now) || r.AwaitsPulls != "" {
		t.Errorf("%+v", r)
	}
	if err := r.Say("One more thing", "me", now); err != nil {
		t.Fatal(err)
	}
	run(t, r)
	r.End(r.Steps[len(r.Steps)-1].ID, done("Did it"), now)
	if r.Status != StatusDone {
		t.Errorf("%s", r.Status)
	}
}

func TestATaskGoesOnFromAnEarlierOne(t *testing.T) {
	r := newRecord(t, Limits{})
	run(t, r)
	first := start(t, r, "lead-1", "a")
	other, _ := r.StartTask("lead-1", "call-o", "agt_other", "o", "Review", now)
	// Not before the earlier one has ended.
	if _, err := r.StartTaskAfter("lead-1", "call-b", "agt_worker", "b", "Fix the review's points", first.ID, now); !errors.Is(err, ErrRefused) {
		t.Fatalf("from a task that still runs: %v", err)
	}
	run(t, r)
	r.Task(first.ID).Branch = "yaaf/w-a"
	r.End("lead-1", done("Two tasks"), now)
	for _, st := range slices.Clone(r.Steps) {
		if st.TaskID != "" && st.Status == Running {
			r.End(st.ID, done("Done"), now)
		}
	}
	lead := run(t, r)[0]
	for name, bad := range map[string][2]string{"another agent's": {"agt_worker", other.ID}, "unknown": {"agt_worker", "task_none"}} {
		if _, err := r.StartTaskAfter(lead, "call-x", bad[0], "x", "x", bad[1], now); !errors.Is(err, ErrRefused) {
			t.Errorf("%s task: %v", name, err)
		}
	}
	tasks := len(r.Tasks)
	second, err := r.StartTaskAfter(lead, "call-b", "agt_worker", "b", "Fix the review's points", first.ID, now)
	if err != nil || second.ThreadID != r.Task(first.ID).ThreadID || second.Branch != "yaaf/w-a" || second.After != first.ID || len(r.Tasks) != tasks+1 {
		t.Fatalf("the task that goes on: %+v %v", second, err)
	}
	if again, err := r.StartTaskAfter(lead, "call-b", "agt_worker", "b", "Fix the review's points", first.ID, now); err != nil || again.ID != second.ID || len(r.Tasks) != tasks+1 {
		t.Errorf("a repeated call: %+v %v", again, err)
	}
	// Two can't work in one thread at a time.
	if _, err := r.StartTaskAfter(lead, "call-c", "agt_worker", "c", "More", first.ID, now); !errors.Is(err, ErrRefused) {
		t.Errorf("a second task from the same one: %v", err)
	}
	// Its run keeps the thread.
	run(t, r)
}

// A pull request's checks fail while a task that goes on from its task is queued or at work.
// The two share a thread and a branch, so the failure waits until that task has ended.
func TestAFailedCheckWaitsForTheTaskThatGoesOn(t *testing.T) {
	const url = "https://github.com/acme/shop/pull/7"
	for _, when := range []string{"queued", "running"} {
		r := newRecord(t, Limits{MaxParallel: 1})
		run(t, r)
		a := start(t, r, "lead-1", "a")
		other := start(t, r, "lead-1", "other") // keeps the one slot, so the next task queues
		run(t, r)
		r.End("lead-1", done("Started"), now)
		stepOf := func(task string) string {
			for i := len(r.Steps) - 1; i >= 0; i-- {
				if r.Steps[i].TaskID == task {
					return r.Steps[i].ID
				}
			}
			return ""
		}
		r.Opened(stepOf(a.ID), PullRequest{URL: url}, now)
		r.End(stepOf(a.ID), done("Opened"), now)
		run(t, r) // the other task
		if when == "running" {
			r.End(stepOf(other.ID), done("Done"), now)
		}
		lead := run(t, r)
		if when == "queued" {
			// The lead agent isn't back yet, so a message brings it.
			if err := r.Say("Go on", "me", now); err != nil {
				t.Fatal(err)
			}
			lead = run(t, r)
		}
		if len(lead) != 1 {
			t.Fatalf("%s: the lead agent isn't at work: %+v", when, r.Steps)
		}
		b, err := r.StartTaskAfter(lead[0], "call-b", "agt_worker", "b", "Fix the review's points", a.ID, now)
		if err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if when == "running" {
			// Its run begins in the earlier task's thread.
			if st := stepOf(b.ID); st == "" || !r.Begin(st, "run_b", r.Task(a.ID).ThreadID, 0, now) {
				t.Fatalf("the task that goes on didn't start: %+v", r.Tasks)
			}
		} else if r.Task(b.ID).Status != Queued {
			t.Fatalf("queued: the task is %s", r.Task(b.ID).Status)
		}

		r.PullFailed(url, "c1", 1, "Lint failed", now)
		if got := r.Task(a.ID).Status; got != Completed {
			t.Fatalf("%s: the earlier task was sent back to %s while another works in its thread", when, got)
		}
		if r.Pull(url).Failed == "" {
			t.Fatalf("%s: the failure was lost", when)
		}
		// Once the task that goes on has ended, the earlier one hears of it.
		if when == "queued" {
			r.End(stepOf(other.ID), done("Done"), now)
			if st := stepOf(b.ID); st == "" || !r.Begin(st, "run_b", r.Task(a.ID).ThreadID, 0, now) {
				t.Fatalf("queued: the task that goes on didn't start: %+v", r.Tasks)
			}
			if r.Task(a.ID).Status != Completed {
				t.Fatal("queued: both work in the thread")
			}
		}
		r.End(stepOf(b.ID), done("Fixed the points"), now)
		if got := r.Task(a.ID).Status; got != Running {
			t.Errorf("%s: after the task that goes on, the earlier one is %s", when, got)
		}
	}
}

// Whether someone stopped the agent is asked of the last run in its thread, also when that
// run was for a task that goes on from the one with the pull request.
func TestAStopCountsForEveryTaskInTheThread(t *testing.T) {
	const url = "https://github.com/acme/shop/pull/7"
	stepOf := func(r *Record, task string) string {
		for i := len(r.Steps) - 1; i >= 0; i-- {
			if r.Steps[i].TaskID == task {
				return r.Steps[i].ID
			}
		}
		return ""
	}
	// setup ends the first task as first says, with its pull request open, and starts one
	// that goes on from it.
	setup := func(first Outcome) (*Record, Task, Task) {
		r := newRecord(t, Limits{})
		run(t, r)
		a := start(t, r, "lead-1", "a")
		run(t, r)
		r.End("lead-1", done("Started"), now)
		r.Opened(stepOf(r, a.ID), PullRequest{URL: url}, now)
		r.End(stepOf(r, a.ID), first, now)
		lead := run(t, r)
		if len(lead) != 1 {
			t.Fatalf("the lead agent isn't at work: %+v", r.Steps)
		}
		b, err := r.StartTaskAfter(lead[0], "call-b", "agt_worker", "b", "Fix the review's points", a.ID, now)
		if err != nil {
			t.Fatal(err)
		}
		if !r.Begin(stepOf(r, b.ID), "run_b", r.Task(a.ID).ThreadID, 0, now) {
			t.Fatalf("the task that goes on didn't start: %+v", r.Tasks)
		}
		return r, a, b
	}

	// Someone stops the task that goes on while a failed check waits: the agent stays
	// stopped, and the earlier task doesn't start in its place.
	r, a, b := setup(done("Opened"))
	r.PullFailed(url, "c1", 1, "Lint failed", now)
	r.End(stepOf(r, b.ID), Outcome{Status: StatusCancelled}, now)
	if got := r.Task(a.ID).Status; got != Completed || r.Pull(url).Failed != "" {
		t.Errorf("after a stop of the task that goes on, the earlier task is %s and the failure %q", got, r.Pull(url).Failed)
	}

	// Someone stopped the first task, and the one that goes on completes. A check that
	// fails on its commit is heard.
	r, a, b = setup(Outcome{Status: StatusCancelled})
	r.End(stepOf(r, b.ID), done("Fixed the points"), now)
	r.PullFailed(url, "c2", 2, "Lint failed", now)
	if got := r.Task(a.ID).Status; got != Running {
		t.Errorf("a failure after the task that goes on completed: the pull request's task is %s, failure %q", got, r.Pull(url).Failed)
	}
}
