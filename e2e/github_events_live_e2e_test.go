package e2e_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/e2e"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// hookDelivery is what GitHub sent to the app's address, as its API shows it afterwards.
type hookDelivery struct {
	Request struct {
		Headers map[string]string `json:"headers"`
		Payload json.RawMessage   `json:"payload"`
	} `json:"request"`
}

func (a liveApp) read(path string, out any) {
	a.t.Helper()
	req, _ := http.NewRequest("GET", "https://api.github.com"+path, nil)
	req.Header.Set("Authorization", "Bearer "+a.signIn())
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		a.t.Fatalf("GET %s: %d %s", path, resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		a.t.Fatal(err)
	}
}

// passOn sends a delivery to a server that GitHub can't reach.
func (d hookDelivery) passOn(t *testing.T, address string, body []byte) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, address, bytes.NewReader(body))
	for _, name := range []string{"X-GitHub-Event", "X-Hub-Signature-256"} {
		for k, v := range d.Request.Headers { // GitHub doesn't always write them alike
			if strings.EqualFold(k, name) {
				req.Header.Set(name, v)
			}
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	t.Logf("%q: %d %s", req.Header.Get("X-GitHub-Event"), resp.StatusCode, raw)
	return resp.StatusCode, raw
}

// labeled waits until GitHub has sent that someone put a label on an issue.
func (a liveApp) labeled(number float64, byApp bool, within time.Duration) hookDelivery {
	a.t.Helper()
	seen := map[int64]bool{}
	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(5 * time.Second) {
		var all []struct {
			ID     int64  `json:"id"`
			Event  string `json:"event"`
			Action string `json:"action"`
		}
		a.read("/app/hook/deliveries?per_page=30", &all)
		for _, d := range all {
			if seen[d.ID] || d.Event != "issues" || d.Action != "labeled" {
				continue
			}
			seen[d.ID] = true
			var got hookDelivery
			a.read(fmt.Sprintf("/app/hook/deliveries/%d", d.ID), &got)
			var event struct {
				Issue  struct{ Number float64 }
				Sender struct{ Type string }
			}
			_ = json.Unmarshal(got.Request.Payload, &event)
			if event.Issue.Number == number && (event.Sender.Type == "Bot") == byApp {
				return got
			}
		}
	}
	a.t.Fatalf("GitHub sent no label on issue %.0f", number)
	return hookDelivery{}
}

// A person puts a label on an issue on GitHub, and Claude works on it and opens a pull request.
// GitHub can't reach the server of this test. So the test reads each delivery from GitHub's
// API, with the signature that GitHub made, and passes it on.
func TestE2E_LiveGitHubEvent(t *testing.T) {
	requireLive(t)
	app := liveApp{t: t, id: os.Getenv("YAAF_LIVE_GITHUB_APP_ID"), key: os.Getenv("YAAF_LIVE_GITHUB_APP_KEY"), repo: os.Getenv("YAAF_LIVE_GITHUB_REPOSITORY")}
	if app.id == "" || app.key == "" || app.repo == "" || os.Getenv("YAAF_LIVE_GITHUB_EVENTS") != "1" {
		t.Skip("set YAAF_LIVE_GITHUB_EVENTS=1 and the app's variables, and label the issue that the test opens")
	}
	const public = "https://yaaf-live-test.invalid"
	claude := liveClaude(t)
	in := connectedDocker(t, "ANTHROPIC_API_KEY="+claude.env["ANTHROPIC_API_KEY"], "ANTHROPIC_BASE_URL=", "YAAF_PUBLIC_URL="+public)
	access := in.postJSON("/v1/git-access", map[string]any{
		"kind": "github_app", "appId": app.id, "privateKey": app.key, "repositories": []string{"github.com/" + app.repo}, "pullRequests": true,
	}, http.StatusCreated)["id"].(string)
	on := in.postJSON("/v1/git-access/"+access+"/events", map[string]any{"replace": true}, http.StatusOK)
	t.Logf("events: %v", on)
	address := in.cpSrv.URL + strings.TrimPrefix(on["url"].(string), public)

	agent := in.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "worker"},
		Instructions: spec.InstructionsSpec{System: "You are a careful engineer. You do what an issue asks, on a new branch that begins with yaaf/, and open a pull request."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: claude.model, ClusterID: "vpc"},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
		Policies:     spec.PoliciesSpec{DefaultAction: "allow", Budgets: spec.BudgetPolicy{SandboxTimeoutSec: 600, MaxTurnsPerRun: 40}},
	}, http.StatusCreated)["id"].(string)
	trigger := in.postJSON("/v1/triggers", map[string]any{
		"agentId": agent, "name": "issues", "source": "github", "environment": "dev",
		"prompt":     "Work on issue {{issue.number}}: {{issue.title}}\n\n{{issue.body}}",
		"conditions": []map[string]any{{"field": "label.name", "values": []string{"yaaf-live"}}},
		"github":     map[string]any{"gitAccessId": access, "events": []string{"issues.labeled"}, "checkout": true},
	}, http.StatusCreated)["id"].(string)

	name := fmt.Sprintf("event%d", time.Now().Unix())
	issue := app.api("POST", "/issues", map[string]any{"title": "Add " + name + ".txt", "body": "Add a file " + name + ".txt to the main folder, with the word hello in it."})
	number := issue["number"].(float64)
	defer app.api("PATCH", fmt.Sprintf("/issues/%.0f", number), map[string]any{"state": "closed"})

	send := func(d hookDelivery, body []byte) (int, any) {
		code, raw := d.passOn(t, address, body)
		var out struct{ Triggers map[string]map[string]any }
		_ = json.Unmarshal(raw, &out)
		return code, out.Triggers[trigger]["status"]
	}
	// The app's own label starts nothing.
	app.api("POST", fmt.Sprintf("/issues/%.0f/labels", number), map[string]any{"labels": []string{"yaaf-live"}})
	own := app.labeled(number, true, 2*time.Minute)
	if code, status := send(own, own.Request.Payload); code != http.StatusAccepted || status != nil {
		t.Fatalf("the app's own label: %d %v", code, status)
	}
	app.api("DELETE", fmt.Sprintf("/issues/%.0f/labels/yaaf-live", number), nil)

	fmt.Printf("::notice::Waiting for a person to put the label yaaf-live on issue %.0f\n", number)
	event := app.labeled(number, false, 15*time.Minute)
	if code, _ := send(event, []byte(strings.Replace(string(event.Request.Payload), name, "forged", 1))); code != http.StatusUnauthorized {
		t.Errorf("a changed event: %d", code)
	}
	if code, status := send(event, event.Request.Payload); code != http.StatusAccepted || status != "started" {
		t.Fatalf("the event: %d %v", code, status)
	}
	if code, status := send(event, event.Request.Payload); code != http.StatusAccepted || status != "duplicate" {
		t.Errorf("the same event again: %d %v", code, status)
	}

	run := ""
	for deadline := time.Now().Add(2 * time.Minute); run == ""; time.Sleep(time.Second) {
		_, _, raw := doJSONWithHeaders(t, http.MethodGet, in.cpSrv.URL+"/v1/runs?agentId="+agent, nil, nil)
		var runs struct{ Runs []map[string]any }
		_ = json.Unmarshal(raw, &runs)
		if len(runs.Runs) > 1 {
			t.Fatalf("more than one run: %s", raw)
		}
		if len(runs.Runs) == 1 {
			run = runs.Runs[0]["id"].(string)
		} else if time.Now().After(deadline) {
			t.Fatalf("no run: %v", in.jobsOf(agent))
		}
	}
	rec, evs := in.ended(run)
	opened, pushed := e2e.EventsOf(evs, protocol.EventPullRequestOpened), e2e.EventsOf(evs, protocol.EventRepositoryPushed)
	if len(pushed) > 0 {
		defer app.api("DELETE", "/git/refs/heads/"+strings.TrimPrefix(fmt.Sprint(pushed[0]["branch"]), "refs/heads/"), nil)
	}
	if rec["status"] != "completed" || len(opened) != 1 {
		b, _ := json.MarshalIndent(evs, "", " ")
		t.Fatalf("%v\n%s", rec, b)
	}
	url := opened[0]["url"].(string)
	if pull := app.api("GET", "/pulls/"+url[strings.LastIndex(url, "/")+1:], nil); pull["changed_files"] != 1.0 {
		t.Errorf("%s: %v", url, pull["changed_files"])
	}
}
