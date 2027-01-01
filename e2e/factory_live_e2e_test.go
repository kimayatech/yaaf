package e2e_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/work"
)

// The software factory template with Claude on a repository on GitHub. A person labels an
// issue. The planner posts a plan on it and gives the coder a task, the coder opens a pull
// request, and the reviewer comments on it. The test stands in for the team: it approves
// what waits, which is each of the planner's tasks.
//
// GitHub can't reach the server of this test, so the test reads each delivery from GitHub's
// record of them and passes it on, signature and all.
func TestE2E_LiveSoftwareFactory(t *testing.T) {
	requireLive(t)
	app := liveApp{t: t, id: os.Getenv("YAAF_LIVE_GITHUB_APP_ID"), key: os.Getenv("YAAF_LIVE_GITHUB_APP_KEY"), repo: os.Getenv("YAAF_LIVE_GITHUB_REPOSITORY")}
	if app.id == "" || app.key == "" || app.repo == "" || os.Getenv("YAAF_LIVE_GITHUB_FACTORY") != "1" {
		t.Skip("set YAAF_LIVE_GITHUB_FACTORY=1 and the app's variables, and label the issue that the test opens")
	}
	const public, label = "https://yaaf-live-test.invalid", "yaaf-live"
	claude := liveClaude(t)
	in := connectedDocker(t, "ANTHROPIC_API_KEY="+claude.env["ANTHROPIC_API_KEY"], "ANTHROPIC_BASE_URL=", "YAAF_PUBLIC_URL="+public)
	access := in.postJSON("/v1/git-access", map[string]any{
		"kind": "github_app", "appId": app.id, "privateKey": app.key, "repositories": []string{"github.com/" + app.repo}, "pullRequests": true,
	}, http.StatusCreated)["id"].(string)
	address := in.cpSrv.URL + strings.TrimPrefix(in.postJSON("/v1/git-access/"+access+"/events", map[string]any{"replace": true}, http.StatusOK)["url"].(string), public)

	// The template as it comes. Its agents name no runtime: here they get Claude on the
	// connected cluster.
	_, _, raw := doJSONWithHeaders(t, http.MethodGet, in.cpSrv.URL+"/v1/bundle-templates", nil, nil)
	var list struct{ Templates []map[string]any }
	_ = json.Unmarshal(raw, &list)
	var factory map[string]any
	for _, b := range list.Templates {
		if b["name"] == "software-factory" {
			factory = b
		}
	}
	if factory == nil {
		t.Fatal("the server has no software-factory template")
	}
	for _, a := range factory["agents"].([]any) {
		sp := a.(map[string]any)["spec"].(map[string]any)
		runtime, _ := sp["runtime"].(map[string]any) // which names the agent's repository
		if runtime == nil {
			t.Fatalf("%v names no repository", a.(map[string]any)["name"])
		}
		runtime["harness"], runtime["model"], runtime["clusterId"] = "claude-agent-sdk", claude.model, "vpc"
	}
	name := fmt.Sprintf("factory%d", time.Now().Unix())
	// The usual task is one file. YAAF_LIVE_GITHUB_FACTORY_TASK=module asks for code with
	// tests and rules that are easy to get half right, so that the reviewer has work to do.
	title, body, check, files := "Add "+name+".txt", "Add a file "+name+".txt to the main folder, with the one word hello in it. Nothing else should change.", "test -s "+name+".txt", 1.0
	if os.Getenv("YAAF_LIVE_GITHUB_FACTORY_TASK") == "module" {
		title, check, files = "Add a slugify function in "+name+".js", "node --test "+name+".test.js", 2.0
		body = "Add a module " + name + ".js to the main folder. It exports one function, slugify(text), in CommonJS, with no dependencies.\n\n" +
			"Rules:\n- lower case;\n- letters with accents lose them (é becomes e, ü becomes u);\n- every run of other characters becomes one hyphen;\n" +
			"- no hyphen at the start or the end;\n- at most 40 characters, cut at a hyphen where there is one, and never ending in a hyphen;\n" +
			"- a text with nothing left gives \"untitled\";\n- something that isn't a string throws a TypeError.\n\n" +
			"Put tests for every rule in " + name + ".test.js, with node:test. Nothing else should change."
	}
	applied := in.postJSON("/v1/bundles/apply", map[string]any{"bundle": factory, "answers": map[string]string{
		"repository": "github.com/" + app.repo, "git_access": access, "label": label,
		"test_command": check,
	}}, http.StatusOK)
	agents, trigger := map[string]string{}, ""
	for _, raw := range applied["steps"].([]any) {
		switch s := raw.(map[string]any); {
		case s["kind"] == "agent":
			agents[s["id"].(string)] = s["name"].(string)
		case s["kind"] == "trigger" && s["name"] == "labelled-issue":
			trigger, _ = s["id"].(string)
		}
	}
	if len(agents) != 5 || trigger == "" {
		t.Fatalf("the template's parts: %v", applied["steps"])
	}
	// The triggers are made switched off. Only the one for a labelled issue goes on.
	_, _, raw = doJSONWithHeaders(t, http.MethodGet, in.cpSrv.URL+"/v1/triggers/"+trigger, nil, nil)
	var tr map[string]any
	_ = json.Unmarshal(raw, &tr)
	on := map[string]any{"enabled": true}
	for _, k := range []string{"agentId", "name", "source", "prompt", "conditions", "github", "work", "environment", "runsPerDay"} {
		on[k] = tr[k]
	}
	in.putJSON("/v1/triggers/"+trigger, on, http.StatusOK)

	issue := app.api("POST", "/issues", map[string]any{"title": title, "body": body})
	number := issue["number"].(float64)
	defer app.api("PATCH", fmt.Sprintf("/issues/%.0f", number), map[string]any{"state": "closed"})
	fmt.Printf("::notice::Waiting for a person to put the label %s on issue %.0f\n", label, number)
	event := app.labeled(number, false, 12*time.Minute)
	if code, raw := event.passOn(t, address, event.Request.Payload); code != http.StatusAccepted {
		t.Fatalf("the event: %d %s", code, raw)
	}

	// The piece of work that the label started.
	id := ""
	for deadline := time.Now().Add(time.Minute); id == ""; time.Sleep(time.Second) {
		_, _, raw := doJSONWithHeaders(t, http.MethodGet, in.cpSrv.URL+"/v1/work", nil, nil)
		var all map[string]json.RawMessage
		_ = json.Unmarshal(raw, &all)
		for _, part := range all {
			var records []work.Record
			if json.Unmarshal(part, &records) == nil && len(records) > 0 {
				id = records[0].ID
			}
		}
		if id == "" && time.Now().After(deadline) {
			t.Fatalf("the label started no work: %s", raw)
		}
	}

	var r work.Record
	defer func() {
		// A task that goes on from another has the same branch: delete each once.
		for _, p := range r.PullRequests {
			if task := r.Task(p.TaskID); task != nil && task.Branch != "" {
				app.api("DELETE", "/git/refs/heads/"+task.Branch, nil) // which closes the pull request
			}
		}
	}()
	did := func(agent string) bool {
		for _, task := range r.Tasks {
			if agents[task.AgentID] == agent && task.Status == work.Completed {
				return true
			}
		}
		return false
	}
	seen, approved, idle := map[int64]bool{}, 0, 0
	app.deliveries(seen) // those from before
	for deadline := time.Now().Add(22 * time.Minute); ; time.Sleep(10 * time.Second) {
		for _, d := range app.deliveries(seen, "check_suite", "pull_request") {
			d.passOn(t, address, d.Request.Payload)
		}
		// The team: approve whatever waits.
		_, _, raw := doJSONWithHeaders(t, http.MethodGet, in.cpSrv.URL+"/v1/approvals", nil, nil)
		var waiting struct{ Approvals []map[string]any }
		_ = json.Unmarshal(raw, &waiting)
		for _, a := range waiting.Approvals {
			t.Logf("approving %v of %v", a["toolName"], a["agentName"])
			in.postJSON(fmt.Sprintf("/v1/runs/%v/approvals/%v", a["runId"], a["callId"]), map[string]any{"approved": true}, http.StatusOK)
			approved++
		}
		r = in.work(id)
		if did("coder") && did("reviewer") && len(r.PullRequests) > 0 && r.Status != work.StatusWorking {
			break
		}
		// Nothing runs, nothing waits for the team and there is no pull request, three times
		// in a row: the planner gave up, or a run failed. A call that waits for approval
		// also makes the work need someone, so that alone doesn't count.
		if r.Status != work.StatusWorking && len(r.PullRequests) == 0 && len(waiting.Approvals) == 0 {
			idle++
		} else {
			idle = 0
		}
		if idle == 3 || time.Now().After(deadline) {
			b, _ := json.MarshalIndent(r, "", " ")
			t.Fatalf("the factory didn't get to a reviewed pull request: %s", b)
		}
	}
	b, _ := json.MarshalIndent(r, "", " ")
	t.Logf("the work: %s", b)
	if approved == 0 {
		t.Error("nothing waited for the team")
	}

	// On GitHub: the plan on the issue, one changed file in the pull request, and the review.
	if got := app.api("GET", fmt.Sprintf("/issues/%.0f", number), nil); got["comments"] == 0.0 {
		t.Error("no plan on the issue")
	}
	url := r.PullRequests[0].URL
	got := app.api("GET", "/pulls/"+url[strings.LastIndex(url, "/")+1:], nil)
	if got["changed_files"] != files {
		t.Errorf("%s changes %v files", url, got["changed_files"])
	}
	if got["comments"] == 0.0 && got["review_comments"] == 0.0 {
		t.Errorf("no review on %s", url)
	}
}
