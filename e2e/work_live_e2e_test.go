package e2e_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/work"
	"github.com/kimayatech/yaaf/spec"
)

// deliveries returns what GitHub sent since the last call.
func (a liveApp) deliveries(seen map[int64]bool, events ...string) (out []hookDelivery) {
	a.t.Helper()
	var all []struct {
		ID    int64  `json:"id"`
		Event string `json:"event"`
	}
	a.read("/app/hook/deliveries?per_page=100", &all)
	slices.Reverse(all) // the oldest first
	for _, d := range all {
		if seen[d.ID] {
			continue
		}
		seen[d.ID] = true
		if slices.Contains(events, d.Event) {
			var got hookDelivery
			a.read(fmt.Sprintf("/app/hook/deliveries/%d", d.ID), &got)
			out = append(out, got)
		}
	}
	return out
}

// Claude splits work into three tasks. Three other agents open a pull request each, the
// repository's check fails on GitHub, and they put that right without a person.
//
// The repository needs a branch whose pull requests get a check that fails at first. In
// kimayatech/yaaf-agent-test, it wants the pull request's number in the first line of each
// .js file. The app needs Checks and Actions (read) and the events Check suite and Pull request.
func TestE2E_LiveWork(t *testing.T) {
	requireLive(t)
	app := liveApp{t: t, id: os.Getenv("YAAF_LIVE_GITHUB_APP_ID"), key: os.Getenv("YAAF_LIVE_GITHUB_APP_KEY"), repo: os.Getenv("YAAF_LIVE_GITHUB_REPOSITORY")}
	base := os.Getenv("YAAF_LIVE_GITHUB_WORK_BRANCH")
	if app.id == "" || app.key == "" || app.repo == "" || base == "" {
		t.Skip("set YAAF_LIVE_GITHUB_WORK_BRANCH to a branch with a check, and the app's variables")
	}
	const public = "https://yaaf-live-test.invalid"
	claude := liveClaude(t)
	in := connectedDocker(t, "ANTHROPIC_API_KEY="+claude.env["ANTHROPIC_API_KEY"], "ANTHROPIC_BASE_URL=", "YAAF_PUBLIC_URL="+public)
	access := in.postJSON("/v1/git-access", map[string]any{
		"kind": "github_app", "appId": app.id, "privateKey": app.key, "repositories": []string{"github.com/" + app.repo}, "pullRequests": true,
	}, http.StatusCreated)["id"].(string)
	address := in.cpSrv.URL + strings.TrimPrefix(in.postJSON("/v1/git-access/"+access+"/events", map[string]any{"replace": true}, http.StatusOK)["url"].(string), public)
	seen := map[int64]bool{}
	app.deliveries(seen) // those from before

	agent := func(name, instructions string, checks []spec.Check, helpers ...string) string {
		return in.postJSON("/v1/agents", spec.AgentSpec{
			Metadata:     spec.AgentMetadata{Name: name},
			Instructions: spec.InstructionsSpec{System: instructions},
			Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: claude.model, ClusterID: "vpc"},
			Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{DelegateAgents: helpers, Workspace: spec.WorkspacePolicy{Enabled: true, Bash: len(helpers) == 0}}},
			Policies:     spec.PoliciesSpec{DefaultAction: "allow", Budgets: spec.BudgetPolicy{SandboxTimeoutSec: 600, MaxTurnsPerRun: 40}, Checks: checks},
		}, http.StatusCreated)["id"].(string)
	}
	worker := agent("engineer", "You are a careful engineer. You commit your work, push it, and open one pull request for a task. If a check fails later, you push the fix to the same branch. "+
		// Else a good model sees the check coming, and there is no failure to send back.
		"Don't look at the repository's workflows, and don't wait for GitHub's checks: if one fails, you are told.",
		[]spec.Check{{Name: "Tests", Command: "node --test"}})
	lead := agent("lead", "You lead a team. You split work into tasks for the engineer, one for each separate part, and don't write code yourself.", nil, worker)

	name := fmt.Sprintf("part%d", time.Now().Unix())
	id := in.postJSON("/v1/work", map[string]any{"agentId": lead, "title": "Three functions", "limits": map[string]any{"maxCostUsd": 5},
		"repositories": []map[string]any{{"url": "https://github.com/" + app.repo, "branch": base}},
		"prompt": fmt.Sprintf("Add three small modules to the repository's main folder, each in a pull request of its own: %[1]sadd.js, which exports a function add(a, b), %[1]smul.js, which exports mul(a, b), "+
			"and %[1]sneg.js, which exports neg(a). Each has a test next to it, such as %[1]sadd.test.js, with node:test. The pull requests go to the branch %[2]s.", name, base),
	}, http.StatusCreated)["id"].(string)

	var r work.Record
	defer func() {
		for _, task := range r.Tasks {
			if task.Branch != "" && slices.ContainsFunc(r.PullRequests, func(p work.PullRequest) bool { return p.TaskID == task.ID }) {
				app.api("DELETE", "/git/refs/heads/"+task.Branch, nil) // which closes the pull request
			}
		}
	}()
	wait := func(what string, minutes time.Duration, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(minutes * time.Minute); ; time.Sleep(10 * time.Second) {
			for _, d := range app.deliveries(seen, "check_suite", "pull_request") {
				if code, raw := d.passOn(t, address, d.Request.Payload); code != http.StatusAccepted {
					t.Errorf("an event: %d %s", code, raw)
				}
			}
			if r = in.work(id); ok() {
				return
			}
			if time.Now().After(deadline) || r.Status == work.StatusNeedsYou {
				b, _ := json.MarshalIndent(r, "", " ")
				t.Fatalf("waiting until %s: %s", what, b)
			}
		}
	}
	number := func(p work.PullRequest) string { return p.URL[strings.LastIndex(p.URL, "/")+1:] }
	wait("the checks on GitHub pass", 20, func() bool {
		if r.Status != work.StatusReady || len(r.PullRequests) < 3 {
			return false
		}
		for _, p := range r.PullRequests {
			sha := app.api("GET", "/pulls/"+number(p), nil)["head"].(map[string]any)["sha"].(string)
			runs, _ := app.api("GET", "/commits/"+sha+"/check-runs", nil)["check_runs"].([]any)
			if len(runs) == 0 || runs[0].(map[string]any)["conclusion"] != "success" {
				return false
			}
		}
		return true
	})
	if len(r.Tasks) != 3 || len(r.PullRequests) != 3 {
		t.Errorf("%d tasks and %d pull requests", len(r.Tasks), len(r.PullRequests))
	}
	for _, p := range r.PullRequests {
		if p.Rounds == 0 || p.GaveUp != "" || p.State != work.PullOpen {
			t.Errorf("%+v", p)
		}
		app.api("PATCH", "/pulls/"+number(p), map[string]any{"state": "closed"})
	}
	wait("it is done", 3, func() bool { return r.Status == work.StatusDone })
	t.Logf("%d runs, $%.2f, %q", len(r.Steps), r.CostUSD, r.Summary)
}
