package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/work"
	"github.com/kimayatech/yaaf/protocol"
)

// asApp answers what a token for checks may read.
func (h *gitHub) asApp(w http.ResponseWriter, r *http.Request) bool {
	const token = "Bearer ghs_acme/shop_"
	switch r.URL.Path {
	case "/repos/acme/shop/check-suites/31/check-runs":
		if r.Header.Get("Authorization") != token {
			w.WriteHeader(403)
			return true
		}
		actions := map[string]any{"slug": "github-actions"}
		_ = json.NewEncoder(w).Encode(map[string]any{"check_runs": []map[string]any{
			{"id": 1, "name": "Lint", "conclusion": "success", "app": actions},
			{"id": 2, "name": "Tests", "conclusion": "failure", "details_url": "https://github.com/acme/shop/actions/runs/5/job/2", "app": actions, "output": map[string]any{"title": "2 failed"}},
			{"id": 3, "name": "Docs", "conclusion": "failure", "app": actions, "output": map[string]any{"annotations_count": 1}},
		}})
	case "/repos/acme/shop/actions/jobs/3/logs":
		w.WriteHeader(404) // GitHub didn't start it
	case "/repos/acme/shop/check-runs/3/annotations":
		_ = json.NewEncoder(w).Encode([]map[string]any{{"path": ".github", "start_line": 1, "message": "The job was not started."}})
	case "/repos/acme/shop/actions/jobs/2/logs":
		if r.Header.Get("Authorization") != token {
			w.WriteHeader(403)
			return true
		}
		http.Redirect(w, r, "/stored?signature=abc", http.StatusFound)
	case "/stored":
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(400) // what the storage service does
			return true
		}
		fmt.Fprint(w, "2026-12-31T12:00:00.1234567Z total is 3, want 4\n2026-12-31T12:00:01.1234567Z ##[error]Process completed with exit code 1.\n2026-12-31T12:00:02.1234567Z Cleaning up\n")
	default:
		return false
	}
	return true
}

func TestGitHubResultsReachTheWork(t *testing.T) {
	const pull = "https://github.com/acme/shop/pull/7"
	e, d := heldEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	h, key := newGitHub(t, e)
	e.srv.PublicURL = "https://yaaf.example.com"
	lead := e.tenantAgent("agt_lead", defaultTenant)
	access := e.want(t, 201, "POST", gitPath, map[string]any{"kind": "github_app", "appId": "42", "privateKey": key, "repositories": []string{"github.com/acme/*"}})["id"].(string)
	e.want(t, 200, "POST", gitPath+"/"+access+"/events", nil)
	secret := h.hook["secret"]
	send := func(name, event, id string) {
		t.Helper()
		code, out := e.gitHubSends(t, access, secret, name, event)
		if got, _ := out["work"].(string); code != 202 || got != id {
			t.Fatalf("%s: %d %v", name, code, out)
		}
	}
	suite := func(number int, sha, head string) string {
		return fmt.Sprintf(`{"action":"completed","check_suite":{"id":31,"head_sha":"%s","conclusion":"failure","pull_requests":[{"number":%d,"head":{"sha":"%s"}}]},"repository":{"full_name":"acme/shop","html_url":"https://github.com/acme/shop"},"sender":{"login":"acme-agents[bot]","type":"Bot"}}`, sha, number, head)
	}
	pr := func(action string, merged bool) string {
		return fmt.Sprintf(`{"action":"%s","pull_request":{"html_url":"%s","merged":%v,"head":{"sha":"c2"}},"repository":{"full_name":"acme/shop","html_url":"https://github.com/acme/shop"},"sender":{"login":"ann","type":"User"}}`, action, pull, merged)
	}

	prompts := make(chan string, 5)
	d.during = func(_ context.Context, cmd protocol.StartRunCommand) { prompts <- cmd.Prompt }
	d.emits = []protocol.CanonicalEvent{{Type: protocol.EventPullRequestOpened, Payload: map[string]any{"url": pull, "repository": "https://github.com/acme/shop", "title": "Fix the total"}}}
	id := e.want(t, http.StatusCreated, http.MethodPost, "/v1/work", map[string]any{"agentId": lead.Metadata.ID, "prompt": "Fix the total"})["id"].(string)
	d.nextStart(t)
	<-prompts
	// The work knows of it while the run goes on.
	for deadline := time.Now().Add(5 * time.Second); len(e.getWork(t, id).PullRequests) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the pull request isn't noted")
		}
	}
	close(d.finish)
	e.waitWork(t, id, work.StatusReady)

	send("check_suite", suite(8, "c1", "c1"), "")
	send("check_suite", suite(7, "c0", "c1"), "") // not its newest commit
	send("check_suite", suite(7, "c1", "c1"), id)
	select {
	case p := <-prompts:
		for _, want := range []string{pull, "## Tests", "2 failed", "\ntotal is 3, want 4\n##[error]Process completed", "## Docs\nfailure: \n.github:1: The job was not started."} {
			if !strings.Contains(p, want) {
				t.Errorf("%q isn't in the prompt: %s", want, p)
			}
		}
		if strings.Contains(p, "Lint") || strings.Contains(p, "Cleaning") {
			t.Errorf("too much: %s", p)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent isn't sent back")
	}
	send("check_suite", suite(7, "c1", "c1"), id) // delivered again
	if v := e.waitWork(t, id, work.StatusReady); len(v.Steps) != 2 || v.PullRequests[0].Rounds != 1 {
		t.Errorf("%+v", v)
	}
	send("pull_request", pr("closed", true), id)
	if v := e.waitWork(t, id, work.StatusDone); v.PullRequests[0].State != work.PullMerged {
		t.Errorf("%+v", v.PullRequests)
	}
	send("pull_request", pr("reopened", false), id)
	if v := e.waitWork(t, id, work.StatusReady); v.PullRequests[0].State != work.PullOpen {
		t.Errorf("opened again: %+v", v.PullRequests)
	}
}

func TestGitHubResultsWithoutPermissions(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	_, key := newGitHub(t, e)
	id := e.want(t, 201, "POST", gitPath, map[string]any{"kind": "github_app", "appId": "42", "privateKey": key, "repositories": []string{"github.com/acme/*"}})["id"].(string)
	a := enterprise.GitAccess{ID: id, TenantID: defaultTenant, Kind: enterprise.GitAccessGitHubApp, AppID: "42"}
	if got := e.srv.failedChecks(context.Background(), a, "https://github.com/acme/none", 31); !strings.Contains(got, "couldn't read") {
		t.Error(got)
	}
	if got, err := readTail(iotest.HalfReader(strings.NewReader(strings.Repeat("a", 300<<10)+"the end")), 10); err != nil || string(got) != "aaathe end" {
		t.Errorf("%q %v", got, err)
	}
	if got := lastError("\ufeff2026-12-31T12:00:00.1Z " + strings.Repeat("x", 9000) + "\nend"); len(got) > logPart || !strings.HasSuffix(got, "x\nend") {
		t.Errorf("%d", len(got))
	}
}
