package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/triggers"
)

const triggersPath = "/v1/triggers"

// deliver sends a signed event to a trigger.
func (e *testEnv) deliver(t *testing.T, trigger, secret, id string, at time.Time, event string) (int, map[string]any) {
	t.Helper()
	signature, err := triggers.Sign(secret, id, at, []byte(event))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", e.ts.URL+triggersPath+"/"+trigger+"/events", strings.NewReader(event))
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(at.Unix(), 10))
	req.Header.Set("webhook-signature", signature)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestTriggers(t *testing.T) {
	e := newTestEnv(t)
	started := make(chan jobs.Job, 10)
	e.srv.Jobs = jobs.NewQueue(func(_ context.Context, j *jobs.Job) error { started <- *j; return nil }, 0)
	e.srv.PublicURL = "https://yaaf.example.com/"
	agent := e.newAgent(t, "triage")
	body := map[string]any{
		"agentId": agent, "name": "New issues", "prompt": "Triage issue {{issue.number}}: {{issue.title}}",
		"conditions": []map[string]any{{"field": "label.name", "values": []string{"agent", "bot"}}},
	}
	created := e.want(t, 201, "POST", triggersPath, body)
	id, secret := created["id"].(string), created["secret"].(string)
	if created["url"] != "https://yaaf.example.com/v1/triggers/"+id+"/events" || created["environment"] != "prod" || created["runsPerDay"] != 200.0 || created["enabled"] != true || created["endUserId"] != "trigger:"+id {
		t.Errorf("created: %v", created)
	}
	if got := toJSON(e.want(t, 200, "GET", triggersPath+"?agentId="+agent, nil)); !strings.Contains(got, id) || strings.Contains(got, "whsec_") {
		t.Errorf("list: %s", got)
	}
	last := func() map[string]any {
		t.Helper()
		d, _ := e.want(t, 200, "GET", triggersPath+"/"+id, nil)["lastDelivery"].(map[string]any)
		return d
	}
	if last() != nil {
		t.Error("a delivery before the first")
	}

	const event = `{"label":{"name":"agent"},"issue":{"number":7,"title":"It is broken"}}`
	now := time.Now()
	code, out := e.deliver(t, id, secret, "msg_1", now, event)
	if code != 202 || out["status"] != "started" {
		t.Fatalf("%d %v", code, out)
	}
	job := <-started
	if job.ID != out["jobId"] || job.AgentID != agent || job.TriggerID != id || job.Environment != "prod" || job.EndUserID != "trigger:"+id ||
		!strings.HasPrefix(job.Prompt, "Triage issue 7: \n<event-data field=\"issue.title\">\nIt is broken\n") {
		t.Errorf("job: %+v", job)
	}
	if d := last(); d["status"] != "started" || d["jobId"] != job.ID {
		t.Errorf("last delivery: %v", d)
	}
	if code, again := e.deliver(t, id, secret, "msg_1", now.Add(time.Second), event); code != 200 || again["status"] != "duplicate" || again["jobId"] != job.ID {
		t.Errorf("repeated: %d %v", code, again)
	}
	if code, out := e.deliver(t, id, secret, "msg_2", now, `{"label":{"name":"bug"}}`); code != 200 || out["status"] != "ignored" || out["reason"] != "label.name has another value" {
		t.Errorf("filtered: %d %v", code, out)
	}
	for why, c := range map[string]struct {
		trigger, secret string
		at              time.Time
	}{"forged": {id, triggers.NewSecret(), now}, "old": {id, secret, now.Add(-time.Hour)}, "unknown": {"trg_none", secret, now}} {
		if code, out := e.deliver(t, c.trigger, c.secret, "msg_3", c.at, event); code != 401 || !strings.Contains(out["error"].(string), "no such trigger, or the signature") {
			t.Errorf("%s: %d %v", why, code, out)
		}
	}
	if d := last(); d["status"] != "refused" {
		t.Errorf("last delivery: %v", d)
	}
	if code, _ := e.deliver(t, id, secret, "msg_4", now, `{"a":1} {}`); code != 400 {
		t.Errorf("not one JSON value: %d", code)
	}
	if code, _ := e.deliver(t, id, secret, "msg_4", now, `"`+strings.Repeat("x", maxEventBytes)+`"`); code != 413 {
		t.Errorf("too large: %d", code)
	}

	// Trying it out starts nothing.
	if out := e.want(t, 200, "POST", triggersPath+"/"+id+"/test", json.RawMessage(event)); out["starts"] != true || !strings.Contains(out["prompt"].(string), "issue 7") {
		t.Errorf("test: %v", out)
	}
	if out := e.want(t, 200, "POST", triggersPath+"/"+id+"/test", json.RawMessage(`{}`)); out["starts"] != false || out["reason"] != "the event has no label.name" {
		t.Errorf("test: %v", out)
	}

	// A new secret ends the old one.
	fresh := e.want(t, 200, "POST", triggersPath+"/"+id+"/secret", nil)["secret"].(string)
	if code, _ := e.deliver(t, id, secret, "msg_5", now, event); code != 401 {
		t.Errorf("the old secret: %d", code)
	}
	if code, _ := e.deliver(t, id, fresh, "msg_5", now, event); code != 202 {
		t.Errorf("the new secret: %d", code)
	}
	<-started

	body["runsPerDay"] = 3
	e.want(t, 200, "PUT", triggersPath+"/"+id, body)
	if code, _ := e.deliver(t, id, fresh, "msg_6", now, event); code != 202 {
		t.Errorf("the third: %d", code)
	}
	<-started
	if code, out := e.deliver(t, id, fresh, "msg_7", now, event); code != 429 {
		t.Errorf("over the limit: %d %v", code, out)
	}
	if code, out := e.deliver(t, id, fresh, "msg_6", now, event); code != 200 || out["status"] != "duplicate" {
		t.Errorf("repeated at the limit: %d %v", code, out)
	}
	body["enabled"] = false
	if got := e.want(t, 200, "PUT", triggersPath+"/"+id, body); got["enabled"] != false || got["secret"] != nil {
		t.Errorf("paused: %v", got)
	}
	if code, out := e.deliver(t, id, fresh, "msg_8", now, event); code != 200 || out["reason"] != "the trigger is paused" {
		t.Errorf("paused: %d %v", code, out)
	}
	e.want(t, 204, "DELETE", triggersPath+"/"+id, nil)
	if code, _ := e.deliver(t, id, fresh, "msg_9", now, event); code != 401 {
		t.Errorf("deleted: %d", code)
	}
	if len(started) > 0 {
		t.Errorf("another run started: %+v", <-started)
	}
	if _, found, _ := e.srv.Vault.GetWorkspaceSecret(t.Context(), triggerSecretName(enterprise.Trigger{TenantID: defaultTenant, ID: id})); found {
		t.Error("the secret is still there")
	}
}

func TestTriggerForAUserWhoWasDeleted(t *testing.T) {
	e := newTestEnv(t)
	started := make(chan jobs.Job, 10)
	e.srv.Jobs = jobs.NewQueue(func(_ context.Context, j *jobs.Job) error { started <- *j; return nil }, 0)
	body := map[string]any{"agentId": e.newAgent(t, "triage"), "name": "Issues", "prompt": "An issue", "endUserId": "ann"}
	old := e.want(t, 201, "POST", triggersPath, body)
	body["endUserId"] = "bob"
	moved := e.want(t, 201, "POST", triggersPath, body)
	done := time.Now().UTC()
	mark := userDeletion{TenantID: defaultTenant, UserID: "ann", DoneAt: &done}
	if err := e.srv.saveUserDeletion(mark); err != nil {
		t.Fatal(err)
	}

	// One that gets the user after the deletion is new data of theirs. Another change isn't.
	body["endUserId"] = "ann"
	for _, tr := range []map[string]any{old, moved} {
		if got := e.want(t, 200, "PUT", triggersPath+"/"+tr["id"].(string), body); got["userSince"] != nil {
			t.Errorf("a client sees %v", got)
		}
	}
	for want, tr := range map[string]map[string]any{"ignored": old, "started": moved} {
		if _, out := e.deliver(t, tr["id"].(string), tr["secret"].(string), "msg_1", time.Now(), `{}`); out["status"] != want {
			t.Errorf("%s: %v", want, out)
		}
	}
	if err := e.srv.deleteUserJobs(mark, done); err != nil {
		t.Fatal(err)
	}
	e.want(t, 404, "GET", triggersPath+"/"+old["id"].(string), nil)
	e.want(t, 200, "GET", triggersPath+"/"+moved["id"].(string), nil)
}

func TestTriggersThatAreRefused(t *testing.T) {
	e := newTestEnv(t)
	agent := e.newAgent(t, "a")
	for why, change := range map[string]map[string]any{
		"name is required":       {"name": " "},
		"prompt is required":     {"prompt": ""},
		"must name a field":      {"prompt": "{{a b}}"},
		"isn't a field":          {"conditions": []map[string]any{{"field": "a b", "values": []string{"x"}}}},
		"needs 1 to":             {"conditions": []map[string]any{{"field": "a", "values": []string{}}}},
		"unknown environment":    {"environment": "staging"},
		"runsPerDay":             {"runsPerDay": -1},
		"endUserId is required":  {"accountId": "acme"},
		"unknown field \"cond\"": {"cond": 1},
	} {
		body := map[string]any{"agentId": agent, "name": "x", "prompt": "y"}
		for k, v := range change {
			body[k] = v
		}
		if out := e.want(t, 400, "POST", triggersPath, body); !strings.Contains(out["error"].(string), why) {
			t.Errorf("%s: %v", why, out)
		}
	}
	e.want(t, 404, "POST", triggersPath, map[string]any{"agentId": "agt_none", "name": "x", "prompt": "y"})
}

func TestTriggersStayInTheirWorkspace(t *testing.T) {
	e := newTestEnv(t)
	g := e.srv.Governance
	g.SetEnforceAuth(true)
	g.RegisterAPIKey("root", enterprise.Principal{Subject: "root@acme.io", Role: enterprise.RoleAdmin})
	keys := map[string]string{}
	for _, tenant := range []string{"acme", "other"} {
		if _, err := g.CreateWorkspace(enterprise.Workspace{ID: tenant, Name: tenant}); err != nil {
			t.Fatal(err)
		}
		for _, role := range []enterprise.Role{enterprise.RoleAdmin, enterprise.RoleViewer} {
			_, secret, err := g.CreateAPIKeyForTenant(tenant, "k", role, "test")
			if err != nil {
				t.Fatal(err)
			}
			keys[tenant+" "+string(role)] = secret
		}
	}
	agent := e.must(201, "POST", "/v1/agents", keys["acme admin"], agentBody("a"))["id"].(string)
	body := map[string]any{"agentId": agent, "name": "x", "prompt": "y"}
	e.must(403, "POST", triggersPath, keys["acme viewer"], body)
	e.must(404, "POST", triggersPath, keys["other admin"], body)
	e.must(401, "POST", triggersPath, "", body)
	created := e.must(201, "POST", triggersPath, keys["acme admin"], body)
	path := triggersPath + "/" + created["id"].(string)
	for _, m := range []string{"GET", "PUT", "DELETE"} {
		e.must(404, m, path, keys["other admin"], body)
	}
	e.must(404, "POST", path+"/secret", keys["other admin"], nil)
	e.must(404, "POST", path+"/test", keys["other admin"], map[string]any{})
	if got := e.must(200, "GET", triggersPath, keys["other admin"], nil)["triggers"].([]any); len(got) != 0 {
		t.Errorf("%v", got)
	}
	e.must(200, "GET", path, keys["acme viewer"], nil)
	e.must(403, "POST", path+"/secret", keys["acme viewer"], nil)

	e.srv.MaxSchedulesPerWorkspace = 1
	e.must(409, "POST", triggersPath, keys["acme admin"], body)

	// Its deliveries need no key, and end with the agent.
	if code, _ := e.deliver(t, created["id"].(string), created["secret"].(string), "msg_1", time.Now(), `{}`); code != http.StatusAccepted {
		t.Errorf("%d", code)
	}
	e.must(200, "DELETE", "/v1/agents/"+agent, keys["acme admin"], nil)
	for range 100 {
		if resp, _ := e.do("GET", path, keys["acme admin"], nil); resp.StatusCode == 404 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("the trigger outlived its agent")
}

// newTestTrigger saves a trigger with a secret and a delivery.
func (s *Server) newTestTrigger(t *testing.T, tr enterprise.Trigger) {
	t.Helper()
	tr.Name = tr.Prompt
	err := s.Governance.NewTrigger(&tr, 0)
	if err == nil {
		err = s.Vault.StoreWorkspaceSecret(triggerSecretName(tr), triggers.NewSecret(), "")
	}
	if err == nil {
		_, err = s.Governance.SaveTrigger(tr, false)
	}
	if err == nil {
		err = s.Governance.SaveTriggerDelivery(tr.ID, enterprise.TriggerDelivery{Status: "ignored", Reason: tr.Prompt})
	}
	if err != nil {
		t.Fatal(err)
	}
}
