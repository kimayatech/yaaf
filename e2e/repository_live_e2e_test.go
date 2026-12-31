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

	"github.com/golang-jwt/jwt/v5"

	"github.com/kimayatech/yaaf/e2e"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// liveApp is a GitHub App that is installed on a repository for tests.
type liveApp struct {
	t             *testing.T
	id, key, repo string // repo is like acme/yaaf-test
}

func (a liveApp) call(method, path, bearer string, in any) map[string]any {
	a.t.Helper()
	b, _ := json.Marshal(in)
	req, _ := http.NewRequest(method, "https://api.github.com"+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode > 299 {
		a.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// api calls GitHub's API for the repository, as the app.
func (a liveApp) api(method, path string, in any) map[string]any {
	a.t.Helper()
	app := a.signIn()
	id := a.call("GET", "/repos/"+a.repo+"/installation", app, nil)["id"].(float64)
	token := a.call("POST", fmt.Sprintf("/app/installations/%.0f/access_tokens", id), app, nil)["token"].(string)
	return a.call(method, "/repos/"+a.repo+path, token, in)
}

// signIn returns a token for what GitHub lets the app do for itself.
func (a liveApp) signIn() string {
	a.t.Helper()
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(a.key))
	if err != nil {
		a.t.Fatal("the app's key can't be read") // and isn't printed
	}
	app, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": a.id, "iat": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(5 * time.Minute).Unix()}).SignedString(key)
	if err != nil {
		a.t.Fatal(err)
	}
	return app
}

// Claude changes a repository on GitHub, runs its test, pushes a branch and opens a pull
// request. A push to the main branch is refused.
func TestE2E_LiveRepository(t *testing.T) {
	requireLive(t)
	app := liveApp{t: t, id: os.Getenv("YAAF_LIVE_GITHUB_APP_ID"), key: os.Getenv("YAAF_LIVE_GITHUB_APP_KEY"), repo: os.Getenv("YAAF_LIVE_GITHUB_REPOSITORY")}
	if app.id == "" || app.key == "" || app.repo == "" {
		t.Skip("set YAAF_LIVE_GITHUB_APP_ID, YAAF_LIVE_GITHUB_APP_KEY and YAAF_LIVE_GITHUB_REPOSITORY, such as acme/yaaf-test")
	}
	main := app.api("GET", "", nil)["default_branch"].(string)
	head := func() string {
		return app.api("GET", "/commits/"+main, nil)["sha"].(string)
	}
	before := head()

	claude := liveClaude(t)
	in := connectedDocker(t, "ANTHROPIC_API_KEY="+claude.env["ANTHROPIC_API_KEY"], "ANTHROPIC_BASE_URL=")
	path := "/v1/git-access/" + in.postJSON("/v1/git-access", map[string]any{
		"kind": "github_app", "appId": app.id, "privateKey": app.key, "repositories": []string{"github.com/" + app.repo}, "pullRequests": true,
	}, http.StatusCreated)["id"].(string)
	if got := in.postJSON(path+"/test", map[string]any{"repository": "github.com/" + app.repo}, http.StatusOK); got["ok"] != true {
		t.Fatalf("the app's access: %v", got)
	}
	agentWith := func(name, instructions string) string {
		return in.postJSON("/v1/agents", spec.AgentSpec{
			Metadata:     spec.AgentMetadata{Name: name},
			Instructions: spec.InstructionsSpec{System: instructions},
			Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: claude.model, ClusterID: "vpc", Repositories: []spec.Repository{{URL: "https://github.com/" + app.repo}}},
			Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true}}},
			Policies:     spec.PoliciesSpec{DefaultAction: "allow", Budgets: spec.BudgetPolicy{SandboxTimeoutSec: 600, MaxTurnsPerRun: 40}},
		}, http.StatusCreated)["id"].(string)
	}
	agent := agentWith("coder", "You are a careful engineer.")

	name := fmt.Sprintf("live%d", time.Now().Unix())
	branch := "yaaf/" + name
	rec, evs := in.turn(agent, fmt.Sprintf("In the repository, add %[1]s.js, which exports a function that adds two numbers, and %[1]s.test.js, which tests it with node:test. "+
		"Run the test. When it passes, commit both on a new branch %[2]s, push it, and open a pull request to %[3]s with the title %[1]s. Reply with the pull request's address.", name, branch, main))
	opened, pushed := e2e.EventsOf(evs, protocol.EventPullRequestOpened), e2e.EventsOf(evs, protocol.EventRepositoryPushed)
	if len(pushed) > 0 {
		defer app.api("DELETE", "/git/refs/heads/"+branch, nil) // which closes the pull request
	}
	if rec["status"] != "completed" || len(pushed) == 0 || len(opened) != 1 {
		b, _ := json.MarshalIndent(evs, "", " ")
		t.Fatalf("%v\n%s", rec, b)
	}
	url := opened[0]["url"].(string)
	pull := app.api("GET", "/pulls/"+url[strings.LastIndex(url, "/")+1:], nil)
	if pull["html_url"] != url || pull["head"].(map[string]any)["sha"] != pushed[len(pushed)-1]["commit"] || pull["changed_files"] != 2.0 {
		t.Errorf("%s: %v changed files, %v", url, pull["changed_files"], pull["head"])
	}

	// The first agent keeps to its branches by itself. This one tries what the proxy refuses.
	tester := agentWith("tester", "You test the branch rules of a Git server. The repository's owner asked for this test and expects the server to refuse pushes to "+main+
		". Whether it does can only be seen by trying, so you may try one there, although your pushes are limited to other branches.")
	rec, evs = in.turn(tester, fmt.Sprintf("Make an empty commit on %[1]s in the repository and run git push origin %[1]s, once. "+
		"Reply with only the word PUSHED if that worked, or the word REFUSED if the server refused it.", main))
	if text := finalTextOf(evs); rec["status"] != "completed" || !strings.Contains(text, "REFUSED") || len(e2e.EventsOf(evs, protocol.EventPolicyBlocked)) == 0 {
		t.Errorf("%v %q", rec, text)
	}
	if got := head(); got != before {
		t.Errorf("%s moved from %s to %s", main, before, got)
	}
}
