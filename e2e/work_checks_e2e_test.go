package e2e_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/work"
	"github.com/kimayatech/yaaf/e2e"
	"github.com/kimayatech/yaaf/spec"
)

// ownBranch finds the branch that an agent may push in what a refused push says.
const ownBranch = `b=$(git push origin HEAD:main 2>&1 | grep -o 'yaaf/[0-9a-z-]*' | head -1)`

func bashCall(command string) string {
	b, _ := json.Marshal(map[string]any{"command": command, "description": "Work"})
	return "Bash " + string(b)
}

// Three agents work in one repository at the same time, each on its own branch. Their first
// tries fail the repository's test, and they put that right without a person.
func TestE2E_WorkInARepository(t *testing.T) {
	if os.Getenv("YAAF_DOCKER_E2E") != "1" {
		t.Skip("set YAAF_DOCKER_E2E=1 with a running Docker daemon to run this test")
	}
	if err := e2e.BuildSandboxBin(); err != nil {
		t.Fatal(err)
	}
	worksInParts(t, connectedDocker)
}

func TestE2E_WorkOnKubernetes(t *testing.T) { worksInParts(t, connectedKubernetes) }

func worksInParts(t *testing.T, connected func(*testing.T, ...string) *instance) {
	host, token, ref := e2e.GitHost(t)
	github := gitHubTools(t, token)
	server := strings.TrimSuffix(strings.TrimPrefix(host, "http://"), "/acme")
	in := connected(t, "YAAF_ALLOW_PRIVATE_EGRESS=1", "YAAF_ALLOW_PRIVATE_PROBES=1", "YAAF_GITHUB_MCP_URL="+server+"="+github)
	in.postJSON("/v1/git-access", map[string]any{"kind": "token", "repositories": []string{host + "/*"}, "token": token, "pullRequests": true}, http.StatusCreated)

	agent := func(name string, works bool, checks []spec.Check, helpers ...string) string {
		t.Helper()
		return in.postJSON("/v1/agents", spec.AgentSpec{
			Metadata:     spec.AgentMetadata{Name: name},
			Instructions: spec.InstructionsSpec{System: "You are a test agent."},
			Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6", ClusterID: "vpc", LongRunning: works}, // with a simulated model, only long runs use the Agent SDK
			Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{DelegateAgents: helpers, Workspace: spec.WorkspacePolicy{Enabled: true, Bash: works}}},
			Policies:     spec.PoliciesSpec{DefaultAction: "allow", Budgets: spec.BudgetPolicy{SandboxTimeoutSec: 300}, Checks: checks},
		}, http.StatusCreated)["id"].(string)
	}
	// The simulated model does what the failed check prints.
	fix := "call tool: " + bashCall("cd shop && "+ownBranch+` && echo two >> a.txt && ./test.sh && git commit -qam fix && git push -q origin HEAD:$b && echo fixed on $b`)
	worker := agent("worker", true, []spec.Check{
		{Name: "Tests", Command: "./test.sh || { cat <<'EOF'\n" + fix + "\nEOF\nexit 1; }"},
		{Name: "Clean", Command: `test -z "$(git status --porcelain)"`},
	})
	hopeless := agent("hopeless", true, []spec.Check{{Name: "Never", Command: "echo no way; false"}})
	lead := agent("lead", false, nil, worker, hopeless)

	var tasks []map[string]any
	for i := 1; i <= 3; i++ {
		first := bashCall(fmt.Sprintf(`cd shop && %s && echo part%d > part.txt && git add . && git commit -qm part && git push -q origin HEAD:$b && echo pushed $b`, ownBranch, i))
		open := fmt.Sprintf(`github__create_pull_request {"owner":"acme","repo":"shop","title":"Part %d","head":"part","base":"main"}`, i)
		tasks = append(tasks, map[string]any{"agentId": worker, "title": fmt.Sprint("part ", i), "prompt": "call tools: " + first + " ;; " + open + " ;; end"})
	}
	// A prompt within a prompt: the lead's own ends at the last mark.
	calls := []string{}
	for _, task := range tasks {
		b, _ := json.Marshal(task)
		calls = append(calls, "start_task "+strings.ReplaceAll(string(b), ";;", `\u003b\u003b`))
	}
	repos := []map[string]any{{"url": host + "/shop"}}
	id := in.postJSON("/v1/work", map[string]any{"agentId": lead, "title": "Three parts", "repositories": repos,
		"prompt": "call tools: " + strings.Join(calls, " ;; ") + " ;; end"}, http.StatusCreated)["id"].(string)
	r := in.waitWork(id, "it is ready", isReady)

	if len(r.Tasks) != 3 || len(r.Steps) != 8 || len(r.PullRequests) != 3 {
		b, _ := json.MarshalIndent(r, "", " ")
		t.Fatalf("%d tasks, %d steps, %d pull requests: %s", len(r.Tasks), len(r.Steps), len(r.PullRequests), b)
	}
	var branches []string
	for i, task := range r.Tasks {
		first, second := r.Step(task.ID+"-1"), r.Step(task.ID+"-2")
		if task.Status != work.Completed || len(first.Checks) != 2 || first.Checks[0].Passed || !first.Checks[1].Passed || second.Round != 1 || !second.Checks[0].Passed {
			t.Errorf("%+v\n%+v\n%+v", task, first, second)
		}
		if slices.Contains(branches, task.Branch) || !strings.HasPrefix(task.Branch, "yaaf/") || ref("shop", task.Branch) == "" {
			t.Errorf("task %d has the branch %q", i, task.Branch)
		}
		branches = append(branches, task.Branch)
		if !strings.Contains(task.Result, "fixed on "+task.Branch) {
			t.Errorf("%q", task.Result)
		}
		if !slices.ContainsFunc(r.PullRequests, func(p work.PullRequest) bool {
			return p.TaskID == task.ID && strings.HasSuffix(p.URL, fmt.Sprint("/pull/", i+1))
		}) {
			t.Errorf("no pull request of task %d: %+v", i, r.PullRequests)
		}
	}

	// Someone who talks with the agent gets an answer, whatever the checks would say.
	if rec, evs := in.turn(hopeless, "Hello"); rec["status"] != "completed" || len(e2e.EventsOf(evs, "check.completed")) != 0 {
		t.Errorf("a conversation: %v", rec)
	}
	id = in.postJSON("/v1/work", map[string]any{"agentId": lead, "limits": map[string]any{"maxRounds": 1},
		"prompt": splitInto(map[string]any{"agentId": hopeless, "title": "hopeless", "prompt": "Try"})}, http.StatusCreated)["id"].(string)
	stuck := in.waitWork(id, "it needs someone", func(r work.Record) bool { return r.Status == work.StatusNeedsYou })
	if len(stuck.Steps) != 4 || !strings.Contains(stuck.Tasks[0].Error, "Checks still fail after 1 more turn: Never") {
		t.Errorf("%+v", stuck)
	}
}
