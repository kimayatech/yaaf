package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

// A delegated child's own delegate_to_agent call arrives as a fresh request,
// so the depth limit and cycle check must come from the recorded chain.
func TestDelegationChainLimits(t *testing.T) {
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := New(st, vault.New("test-secret", "http://127.0.0.1"), broker.New(), nil, "jwt")
	t.Cleanup(func() { closeServer(t, s) })

	// A -> B, and now B (in child thread thr_b) tries to delegate back to A.
	s.delegationChains.Store("thr_b", []string{"agent_a", "agent_b"})
	_, err = s.DelegateToAgent(context.Background(), mcpproxy.DelegationRequest{
		ParentThreadID: "thr_b", ParentAgentID: "agent_b", TargetAgentID: "agent_a", Prompt: "hi",
	})
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("want cycle error, got %v", err)
	}

	s.delegationChains.Store("thr_d", []string{"a", "b", "c", "d"})
	_, err = s.DelegateToAgent(context.Background(), mcpproxy.DelegationRequest{
		ParentThreadID: "thr_d", ParentAgentID: "d", TargetAgentID: "e", Prompt: "hi",
	})
	if err == nil || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("want depth error, got %v", err)
	}

	_, err = s.DelegateToAgent(context.Background(), mcpproxy.DelegationRequest{
		ParentThreadID: "thr_top", ParentAgentID: "x", TargetAgentID: "x", Prompt: "hi",
	})
	if err == nil || !strings.Contains(err.Error(), "itself") {
		t.Fatalf("want self-delegation error, got %v", err)
	}
}

func within(t *testing.T, c <-chan error) error {
	t.Helper()
	select {
	case err := <-c:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was delegated")
		return nil
	}
}

// However a customer's turn starts, a helper that was never published doesn't answer it.
func TestUnpublishedHelpersStayOutOfProd(t *testing.T) {
	e, d := heldEnv(t)
	close(d.finish) // turns end once during returns
	helper := e.tenantAgent("agt_helper", defaultTenant)
	parent := e.tenantAgent("agt_parent", defaultTenant)
	delegated := make(chan error, 1)
	d.during = func(ctx context.Context, cmd protocol.StartRunCommand) {
		if cmd.Agent.Metadata.ID != parent.Metadata.ID {
			return
		}
		_, err := e.srv.DelegateToAgent(ctx, mcpproxy.DelegationRequest{
			ParentRunID: cmd.RunID, ParentThreadID: cmd.ThreadID, ParentAgentID: parent.Metadata.ID,
			TargetAgentID: helper.Metadata.ID, EndUserID: "ann", Prompt: "help",
		})
		delegated <- err
	}
	if _, err := e.srv.Store.PromoteAgent(parent.Metadata.ID, "prod", 1); err != nil {
		t.Fatal(err)
	}
	thread := func() string {
		t.Helper()
		tr, err := e.srv.Store.CreateThread(parent.Metadata.ID, "ann")
		if err != nil {
			t.Fatal(err)
		}
		return tr.ID
	}
	post := func(path, auth string, body map[string]any) {
		t.Helper()
		hdr := []string{}
		if auth != "" {
			hdr = []string{"Authorization", auth}
		}
		if resp, out := e.do(http.MethodPost, path, "", body, hdr...); resp.StatusCode != http.StatusAccepted {
			t.Fatalf("%s: %d %v", path, resp.StatusCode, out)
		}
	}
	job := func(env string) {
		t.Helper()
		if err := e.srv.executeBackgroundJob(context.Background(), &jobs.Job{AgentID: parent.Metadata.ID, EndUserID: "ann", Prompt: "hi", Environment: env}); err != nil {
			t.Fatal(err)
		}
	}
	eval := func(env string) {
		e.srv.runEvalCase("evl_1", parent.Metadata.ID, 0, 0, env, parent, enterprise.EvalCase{Input: "hi"})
	}
	token := func(env string) string {
		t.Helper()
		resp, out := e.do(http.MethodPost, "/v1/auth/end-user-token", "", map[string]any{"endUserId": "ann", "agentIds": []string{parent.Metadata.ID}, "environment": env})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mint: %d %v", resp.StatusCode, out)
		}
		return "Bearer " + out["token"].(string)
	}
	ann, tester := token("prod"), token("dev")
	message, runs := map[string]any{"content": "hi"}, "/v1/agents/"+parent.Metadata.ID+"/runs"
	cases := []struct {
		name  string
		prod  bool
		start func()
	}{
		{"end user's message", true, func() { post("/v1/threads/"+thread()+"/messages", ann, message) }},
		{"end user's run", true, func() { post(runs, ann, map[string]any{"prompt": "hi"}) }},
		{"Slack or Teams", true, func() {
			if _, err := e.srv.StartThreadRun(thread(), "hi"); err != nil {
				t.Fatal(err)
			}
		}},
		{"prod schedule", true, func() { job("prod") }},
		{"prod eval", true, func() { eval("prod") }},
		{"Studio test", false, func() { post("/v1/threads/"+thread()+"/messages", "", message) }},
		{"message with a dev token", false, func() { post("/v1/threads/"+thread()+"/messages", tester, message) }},
		{"dev run", false, func() { post(runs, "", map[string]any{"prompt": "hi", "environment": "dev"}) }},
		{"schedule with no environment", false, func() { job("") }},
		{"dev eval", false, func() { eval("dev") }},
	}
	try := func(name string, refused bool, start func()) {
		t.Helper()
		start()
		if got := d.nextStart(t); got != parent.Metadata.ID {
			t.Fatalf("%s: started %s first", name, got)
		}
		err := within(t, delegated)
		if refused {
			if err == nil || !strings.Contains(err.Error(), "no version in prod") {
				t.Errorf("%s: %v, want a refusal", name, err)
			}
			d.noStart(t, name)
			return
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := d.nextStart(t); got != helper.Metadata.ID {
			t.Fatalf("%s: started %s", name, got)
		}
	}
	for _, c := range cases {
		try(c.name, c.prod, c.start)
	}
	if _, err := e.srv.Store.PromoteAgent(helper.Metadata.ID, "prod", 1); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		try(c.name+", once the helper is in prod", false, c.start)
	}
}

// A helper's own helper answers customers too, and a run we can't find might be a customer's.
func TestDelegatedRunsStayInProd(t *testing.T) {
	e, d := heldEnv(t)
	close(d.finish)
	for _, id := range []string{"agt_a", "agt_b", "agt_draft"} {
		e.tenantAgent(id, defaultTenant)
	}
	ask := func(ctx context.Context, runID, threadID, from, to string) error {
		_, err := e.srv.DelegateToAgent(ctx, mcpproxy.DelegationRequest{
			ParentRunID: runID, ParentThreadID: threadID, ParentAgentID: from, TargetAgentID: to, Prompt: "help",
		})
		return err
	}
	if err := ask(context.Background(), "run_gone", "", "agt_a", "agt_draft"); err == nil {
		t.Error("an unknown run reached a draft")
	}
	for _, id := range []string{"agt_a", "agt_b"} {
		if _, err := e.srv.Store.PromoteAgent(id, "prod", 1); err != nil {
			t.Fatal(err)
		}
	}
	nested := make(chan error, 1)
	d.during = func(ctx context.Context, cmd protocol.StartRunCommand) {
		switch cmd.Agent.Metadata.ID {
		case "agt_a":
			_ = ask(ctx, cmd.RunID, cmd.ThreadID, "agt_a", "agt_b")
		case "agt_b":
			nested <- ask(ctx, cmd.RunID, cmd.ThreadID, "agt_b", "agt_draft")
		}
	}
	tr, err := e.srv.Store.CreateThread("agt_a", "ann")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.StartThreadRun(tr.ID, "hi"); err != nil {
		t.Fatal(err)
	}
	if err := within(t, nested); err == nil || !strings.Contains(err.Error(), "no version in prod") {
		t.Errorf("the helper's helper: %v, want a refusal", err)
	}
}

// Promoting still works, and says which helpers customers won't reach.
func TestPromoteWarnsAboutUnpublishedHelpers(t *testing.T) {
	e := appEnv(t)
	pat, other := e.signIn("pat@acme.test"), e.signIn("sam@other.test")
	create := func(p person, name string, helpers ...string) string {
		t.Helper()
		a := demoAgent(name)
		a["tools"] = spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{DelegateAgents: helpers}}
		return p.must(201, "POST", "/v1/agents", a, "")["id"].(string)
	}
	draft, live, foreign := create(pat, "draft-helper"), create(pat, "live-helper"), create(other, "not-yours")
	parent, second := create(pat, "parent", draft, live, foreign, "agt_missing"), create(pat, "second", draft)
	promote := func(id, env string) any {
		t.Helper()
		return pat.must(200, "POST", "/v1/agents/"+id+"/promote", map[string]any{"environment": env, "version": 1}, "")["warnings"]
	}
	if got := promote(live, "prod"); got != nil {
		t.Errorf("no helpers: %v", got)
	}
	if got := promote(parent, "dev"); got != nil {
		t.Errorf("dev: %v", got)
	}
	got := toJSON(promote(parent, "prod"))
	if !strings.Contains(got, "draft-helper ("+draft+")") || strings.Contains(got, "live-helper") || strings.Contains(got, "not-yours") || strings.Contains(got, "agt_missing") {
		t.Errorf("prod: %s", got)
	}
	pat.must(200, "POST", "/v1/agents/"+live+"/archive", map[string]any{"archived": true}, "")
	if got := toJSON(promote(parent, "prod")); !strings.Contains(got, "live-helper ("+live+") is archived") {
		t.Errorf("archived helper: %s", got)
	}
	chat := e.mcpWith(first(pat.connect(pat.home, "read", "build", "publish")))
	for _, when := range []string{"first time", "already in prod"} {
		if got := toJSON(mustTool(t, chat, "publish_agent", map[string]any{"agentId": second, "version": 1})["warnings"]); !strings.Contains(got, "draft-helper") {
			t.Errorf("publish_agent, %s: %s", when, got)
		}
	}
}

// A schedule set to prod waits for a version in prod. It doesn't run a draft until then.
func TestSchedulesRunOnlyTheirEnvironment(t *testing.T) {
	e, d := heldEnv(t)
	close(d.finish)
	agent := e.tenantAgent("agt_1", defaultTenant).Metadata.ID
	job := func(env string) error {
		return e.srv.executeBackgroundJob(context.Background(), &jobs.Job{AgentID: agent, Prompt: "hi", Environment: env})
	}
	for env, why := range map[string]string{"prod": "no version in prod", "production": "unknown environment"} { // older schedules can hold any name
		if err := job(env); err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v, want a refusal", env, err)
		}
	}
	d.noStart(t, "nothing is in prod")
	for _, env := range []string{"dev", ""} {
		if err := job(env); err != nil {
			t.Errorf("environment %q: %v", env, err)
		}
		d.nextStart(t)
	}
	if _, err := e.srv.Store.PromoteAgent(agent, "prod", 1); err != nil {
		t.Fatal(err)
	}
	rec, _ := e.srv.Store.GetAgent(agent)
	if _, err := e.srv.Store.UpdateAgent(agent, rec.ActiveSpec(), 0); err != nil {
		t.Fatal(err)
	}
	version := 0
	d.during = func(_ context.Context, cmd protocol.StartRunCommand) { version = cmd.Agent.Metadata.Version }
	if err := job("prod"); err != nil {
		t.Errorf("once in prod: %v", err)
	}
	if d.nextStart(t); version != 1 {
		t.Errorf("prod schedule ran version %d, want 1", version)
	}

	for env, want := range map[string]int{"prod": http.StatusCreated, "": http.StatusCreated, "production": http.StatusBadRequest} {
		resp, out := e.do(http.MethodPost, "/v1/schedules", "", map[string]any{"agentId": agent, "cronExpr": "@daily", "prompt": "hi", "environment": env})
		if resp.StatusCode != want {
			t.Errorf("schedule for %q: %d %v, want %d", env, resp.StatusCode, out, want)
		}
	}
}
