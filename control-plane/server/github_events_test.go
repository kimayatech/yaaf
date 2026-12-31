package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/spec"
)

// gitHubSends delivers an event the way GitHub does.
func (e *testEnv) gitHubSends(t *testing.T, access, secret, name, event string, delivery ...string) (int, map[string]any) {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(event))
	req, _ := http.NewRequest("POST", e.ts.URL+gitHubEventsPath+access, strings.NewReader(event))
	req.Header.Set("X-GitHub-Event", name)
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	if len(delivery) > 0 {
		req.Header.Set("X-GitHub-Delivery", delivery[0])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func labeled(number, label, repo, sender, kind string) string {
	return `{"action":"labeled","issue":{"number":` + number + `},"label":{"name":"` + label + `"},"repository":{"full_name":"` + repo + `"},"sender":{"login":"` + sender + `","type":"` + kind + `"}}`
}

func TestGitHubEvents(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	h, key := newGitHub(t, e)
	started := make(chan jobs.Job, 10)
	e.srv.Jobs = jobs.NewQueue(func(_ context.Context, j *jobs.Job) error { started <- *j; return nil }, 0)
	e.srv.PublicURL = "https://yaaf.example.com"
	agent := e.newAgent(t, "triage")
	access := e.want(t, 201, "POST", gitPath, map[string]any{"kind": "github_app", "appId": "42", "privateKey": key, "repositories": []string{"github.com/acme/*"}})["id"].(string)
	hookPath := gitPath + "/" + access + "/events"
	trigger := map[string]any{
		"agentId": agent, "name": "issues", "source": "github", "prompt": "Work on issue {{issue.number}}",
		"conditions": []map[string]any{{"field": "label.name", "values": []string{"agent"}}},
		"github":     map[string]any{"gitAccessId": access, "events": []string{"issues.labeled"}, "repositories": []string{"github.com/acme/shop"}, "checkout": true},
	}
	e.want(t, 409, "POST", triggersPath, trigger) // events aren't on

	// An address that someone else set stays, unless an admin replaces it.
	h.hook = map[string]string{"url": "https://ci.example.com/hook"}
	if got := e.want(t, 200, "GET", hookPath, nil); got["on"] != false || got["otherUrl"] != "https://ci.example.com/hook" || got["app"] != "acme-agents" {
		t.Errorf("before: %v", got)
	}
	e.want(t, 409, "POST", hookPath, nil)
	if h.hook["url"] != "https://ci.example.com/hook" {
		t.Error("replaced without being asked")
	}
	got := e.want(t, 200, "POST", hookPath, map[string]any{"replace": true})
	url := "https://yaaf.example.com" + gitHubEventsPath + access
	if got["on"] != true || got["url"] != url || h.hook["url"] != url || h.hook["content_type"] != "json" || len(h.hook["secret"]) != 64 || strings.Contains(toJSON(got), h.hook["secret"]) {
		t.Errorf("on: %v, %v", got, h.hook)
	}
	old := h.hook["secret"]
	h.hookFails = true
	if out := e.want(t, 502, "POST", hookPath, nil); !strings.Contains(out["error"].(string), "tick Active") {
		t.Errorf("without a webhook: %v", out)
	}
	e.want(t, 502, "POST", hookPath, nil) // and once more: GitHub's secret is now two tries old
	h.hookFails = false
	made := e.want(t, 201, "POST", triggersPath, trigger)
	id := made["id"].(string)
	if made["secret"] != nil || made["path"] != nil {
		t.Errorf("made: %v", made)
	}
	e.want(t, 400, "POST", triggersPath+"/"+id+"/secret", nil)

	event := labeled("7", "agent", "acme/shop", "ann", "User")
	status := func(out map[string]any) any {
		all, _ := out["triggers"].(map[string]any)
		d, _ := all[id].(map[string]any)
		return d["status"]
	}
	// GitHub still has the first secret, since the second try failed.
	if code, out := e.gitHubSends(t, access, old, "issues", event); code != 202 || status(out) != "started" {
		t.Fatalf("%d %v", code, out)
	}
	if job := <-started; job.Prompt != "Work on issue 7" || job.Repository != "https://github.com/acme/shop" || job.TriggerID != id {
		t.Errorf("job: %+v", job)
	}
	if code, out := e.gitHubSends(t, access, old, "issues", event); code != 202 || status(out) != "duplicate" {
		t.Errorf("again: %d %v", code, out)
	}
	e.want(t, 200, "POST", hookPath, nil)
	secret := h.hook["secret"]
	for why, c := range map[string][2]string{"the old secret": {access, old}, "no secret": {access, ""}, "another entry": {"git_none", secret}} {
		if code, _ := e.gitHubSends(t, c[0], c[1], "issues", labeled("8", "agent", "acme/shop", "ann", "User")); code != 401 {
			t.Errorf("%s: %d", why, code)
		}
	}
	for why, c := range map[string][2]string{
		"it has no repository":                  {"installation", `{"action":"created","sender":{"login":"ann","type":"User"}}`},
		"the Git access isn't for stranger/x":   {"issues", labeled("8", "agent", "stranger/x", "ann", "User")},
		"the app itself caused it":              {"issues", labeled("8", "agent", "acme/shop", "acme-agents[bot]", "Bot")},
		"no trigger is for it":                  {"issues", labeled("8", "agent", "acme/other", "ann", "User")},
		"no trigger is for it, another action ": {"issues", strings.Replace(labeled("8", "agent", "acme/shop", "ann", "User"), "labeled", "opened", 1)},
	} {
		want, _, _ := strings.Cut(why, ",")
		if code, out := e.gitHubSends(t, access, secret, c[0], c[1]); code != 202 || out["ignored"] != want {
			t.Errorf("%s: %d %v", why, code, out)
		}
	}
	for why, event := range map[string]string{"bot": labeled("8", "agent", "acme/shop", "other[bot]", "Bot"), "label": labeled("8", "bug", "acme/shop", "ann", "User")} {
		if code, out := e.gitHubSends(t, access, secret, "issues", event); code != 202 || status(out) != "ignored" {
			t.Errorf("%s: %d %v", why, code, out)
		}
	}
	trigger["github"].(map[string]any)["bots"] = true
	e.want(t, 200, "PUT", triggersPath+"/"+id, trigger)
	if _, out := e.gitHubSends(t, access, secret, "issues", labeled("9", "agent", "acme/shop", "other[bot]", "Bot")); status(out) != "started" {
		t.Errorf("a bot that counts: %v", out)
	}
	<-started

	// Trying an event out goes by the same rules.
	e.want(t, 200, "PUT", triggersPath+"/"+id, func() map[string]any {
		trigger["github"].(map[string]any)["bots"] = false
		return trigger
	}())
	for why, event := range map[string]string{
		"": labeled("8", "agent", "acme/shop", "ann", "User"), "the Git access isn't for stranger/x": labeled("8", "agent", "stranger/x", "ann", "User"),
		"it isn't for github.com/acme/other": labeled("8", "agent", "acme/other", "ann", "User"), "a bot caused it": labeled("8", "agent", "acme/shop", "other[bot]", "Bot"),
		"it isn't for issues.opened": strings.Replace(labeled("8", "agent", "acme/shop", "ann", "User"), "labeled", "opened", 1),
	} {
		out := e.want(t, 200, "POST", triggersPath+"/"+id+"/test", json.RawMessage(event))
		if reason, _ := out["reason"].(string); reason != why || out["starts"] != (why == "") {
			t.Errorf("trying it, %q: %v", why, out)
		}
	}
	trigger["enabled"] = false
	e.want(t, 200, "PUT", triggersPath+"/"+id, trigger)
	if out := e.want(t, 200, "POST", triggersPath+"/"+id+"/test", json.RawMessage(labeled("8", "agent", "acme/shop", "ann", "User"))); out["starts"] != false || out["prompt"] != "Work on issue 8" {
		t.Errorf("trying it while it is paused: %v", out)
	}

	// The same dispatch twice is two events, and one that GitHub sends again is not.
	trigger["enabled"], trigger["conditions"] = true, []any{}
	trigger["github"].(map[string]any)["events"] = []string{"repository_dispatch", "issues"}
	e.want(t, 200, "PUT", triggersPath+"/"+id, trigger)
	dispatch := `{"action":"deploy","repository":{"full_name":"acme/shop"},"sender":{"login":"ann","type":"User"}}`
	for _, c := range [][3]string{{"repository_dispatch", "d1", "started"}, {"repository_dispatch", "d1", "duplicate"}, {"repository_dispatch", "d2", "started"}, {"issues", "d3", "started"}, {"issues", "d4", "duplicate"}} {
		if _, out := e.gitHubSends(t, access, secret, c[0], dispatch, c[1]); status(out) != c[2] {
			t.Errorf("%v: %v", c, out)
		}
	}
	for range 3 {
		<-started
	}

	// Under a new name, the app's own events are still its own.
	h.slug = "acme-robots"
	e.want(t, 200, "GET", hookPath, nil)
	if _, out := e.gitHubSends(t, access, secret, "issues", labeled("11", "agent", "acme/shop", "acme-robots[bot]", "Bot")); out["ignored"] != "the app itself caused it" {
		t.Errorf("after a new name: %v", out)
	}

	trigger["source"] = "webhook"
	delete(trigger, "github")
	e.want(t, 400, "PUT", triggersPath+"/"+id, trigger)
	e.want(t, 204, "DELETE", gitPath+"/"+access, nil)
	if code, _ := e.gitHubSends(t, access, secret, "issues", labeled("10", "agent", "acme/shop", "ann", "User")); code != 401 {
		t.Errorf("without its entry: %d", code)
	}
	if len(started) > 0 {
		t.Errorf("another run started: %+v", <-started)
	}
	log := toJSON(e.want(t, 200, "GET", "/v1/audit", nil))
	if !strings.Contains(log, "git_access.events_on") || strings.Contains(log, secret) {
		t.Errorf("audit: %s", log)
	}
}

func TestTheEventsRepositoryKeepsTheAgentsSettings(t *testing.T) {
	sp := spec.AgentSpec{Runtime: spec.RuntimeSpec{Repositories: []spec.Repository{{URL: "https://github.com/acme/shop", Branch: "next", ReadOnly: true}, {URL: "https://github.com/acme/docs"}}}}
	if got := jobRepositories(sp, "https://github.com/Acme/Shop"); len(got) != 1 || got[0].Branch != "next" || !got[0].ReadOnly {
		t.Errorf("%+v", got)
	}
	if got := jobRepositories(sp, "https://github.com/acme/other"); !slices.EqualFunc(got, []spec.Repository{{URL: "https://github.com/acme/other"}}, func(a, b spec.Repository) bool { return a.URL == b.URL && a.Branch == b.Branch }) {
		t.Errorf("%+v", got)
	}
	if jobRepositories(sp, "") != nil {
		t.Error("a job without a repository")
	}
}
