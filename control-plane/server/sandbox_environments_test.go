package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

const environmentsPath = "/v1/sandbox-environments"

func agentIn(name, environment string) map[string]any {
	b := agentBody(name)
	b["runtime"] = map[string]any{"harness": "claude-agent-sdk", "model": "claude-sonnet-4-6", "sandboxEnvironment": environment}
	return b
}

func TestSandboxEnvironmentLifecycle(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	made := e.want(t, 201, "POST", environmentsPath, map[string]any{
		"name": " Data tools ", "image": "python:3.12-slim", "packages": map[string]any{"pip": []string{"requests==2.32.5"}},
		"resources": map[string]any{"cpu": 2, "memoryMb": 4096}, "network": map[string]any{"allowedHosts": []string{"api.example.com"}},
	})
	id := made["id"].(string)
	if made["name"] != "Data tools" || made["network"].(map[string]any)["access"] != "limited" || len(made["agents"].([]any)) != 0 {
		t.Fatalf("%v", made)
	}
	path := environmentsPath + "/" + id
	for why, body := range map[string]map[string]any{
		"no name":       {"image": "node:22"},
		"a bad image":   {"name": "x", "image": "node 22; rm"},
		"a bad host":    {"name": "x", "network": map[string]any{"allowedHosts": []string{"https://example.com/"}}},
		"a typing slip": {"name": "x", "setupscript2": "true"},
	} {
		if resp, out := e.do("POST", environmentsPath, "", body); resp.StatusCode != 400 {
			t.Errorf("%s: %d %v", why, resp.StatusCode, out)
		}
	}
	e.want(t, 409, "POST", environmentsPath, map[string]any{"name": "data TOOLS"})

	// Agents name it by its id or its name.
	if out := e.want(t, 400, "POST", "/v1/agents", agentIn("lost", "nowhere")); !strings.Contains(out["error"].(string), `"nowhere" not found`) {
		t.Error(out)
	}
	byName := e.want(t, 201, "POST", "/v1/agents", agentIn("by-name", "data tools"))["id"].(string)
	byID := e.want(t, 201, "POST", "/v1/agents", agentIn("by-id", id))["id"].(string)
	other := agentIn("by-id", "nowhere")
	e.want(t, 400, "PUT", "/v1/agents/"+byID, other)
	if got := e.want(t, 200, "GET", path, nil)["agents"].([]any); len(got) != 2 {
		t.Errorf("agents: %v", got)
	}

	if out := e.want(t, 409, "PUT", path, map[string]any{"name": "Renamed"}); !strings.Contains(out["error"].(string), "by-name") || strings.Contains(out["error"].(string), "by-id") {
		t.Error(out)
	}
	if out := e.want(t, 409, "DELETE", path, nil); !strings.Contains(out["error"].(string), "by-id, by-name") {
		t.Error(out)
	}
	e.want(t, 200, "PUT", "/v1/agents/"+byName, agentIn("by-name", id))
	e.want(t, 200, "POST", path+"/rebuild", nil)
	renamed := e.want(t, 200, "PUT", path, map[string]any{"name": "Renamed", "revision": 40})
	if renamed["revision"] != 1.0 || renamed["createdAt"] != made["createdAt"] || renamed["image"] != nil {
		t.Errorf("%v", renamed)
	}

	for _, a := range []string{byName, byID} {
		e.want(t, 200, "PUT", "/v1/agents/"+a, agentIn("free", ""))
	}
	if got := e.want(t, 200, "GET", path, nil)["agents"].([]any); len(got) != 0 {
		t.Errorf("agents: %v", got)
	}
	e.want(t, 204, "DELETE", path, nil)
	e.want(t, 404, "GET", path, nil)
	e.want(t, 404, "DELETE", path, nil)

	log := toJSON(e.want(t, 200, "GET", "/v1/audit", nil))
	for _, action := range []string{"created", "updated", "rebuilt", "deleted"} {
		if n := strings.Count(log, `"sandbox_environment.`+action+`"`); n != 1 {
			t.Errorf("%d audit entries for %s: %s", n, action, log)
		}
	}
}

func TestSandboxEnvironmentsNeedAnAdminAndStayInTheirWorkspace(t *testing.T) {
	e := newTestEnv(t)
	g := e.srv.Governance
	g.SetEnforceAuth(true)
	g.RegisterAPIKey("root", enterprise.Principal{Subject: "root@acme.io", Role: enterprise.RoleAdmin})
	if _, err := g.CreateWorkspace(enterprise.Workspace{ID: "acme", Name: "Acme"}); err != nil {
		t.Fatal(err)
	}
	key := func(tenant string, role enterprise.Role) string {
		t.Helper()
		_, secret, err := g.CreateAPIKeyForTenant(tenant, "k", role, "test")
		if err != nil {
			t.Fatal(err)
		}
		return secret
	}
	want := func(code int, method, path, key string, body any) map[string]any {
		t.Helper()
		resp, out := e.do(method, path, key, body)
		if resp.StatusCode != code {
			t.Fatalf("%s %s: got %d, want %d: %v", method, path, resp.StatusCode, code, out)
		}
		return out
	}
	path := environmentsPath + "/" + want(201, "POST", environmentsPath, "root", map[string]any{"name": "tools"})["id"].(string)
	viewer, dev, acme := key(defaultTenant, enterprise.RoleViewer), key(defaultTenant, enterprise.RoleDeveloper), key("acme", enterprise.RoleAdmin)

	want(200, "GET", path, viewer, nil)
	for _, k := range []string{viewer, dev} {
		want(403, "POST", environmentsPath, k, map[string]any{"name": "x"})
		want(403, "PUT", path, k, map[string]any{"name": "x"})
		want(403, "POST", path+"/rebuild", k, nil)
		want(403, "DELETE", path, k, nil)
	}
	want(401, "GET", environmentsPath, "", nil)

	want(404, "GET", path, acme, nil)
	want(404, "PUT", path, acme, map[string]any{"name": "mine"})
	want(404, "DELETE", path, acme, nil)
	if got := want(200, "GET", environmentsPath, acme, nil)["sandboxEnvironments"].([]any); len(got) != 0 {
		t.Errorf("%v", got)
	}
	want(400, "POST", "/v1/agents", acme, agentIn("thief", "tools"))
	want(201, "POST", environmentsPath, acme, map[string]any{"name": "tools"}) // names are per workspace
}

// A run takes the environment as it is when the run starts, not when the agent was saved.
func TestSandboxEnvironmentReachesTheCluster(t *testing.T) {
	e := newTestEnvWithRuns(t)
	id := e.want(t, 201, "POST", environmentsPath, map[string]any{"name": "tools", "image": "node:20"})["id"].(string)
	body := agentIn("byoc", "tools")
	body["runtime"].(map[string]any)["clusterId"] = "east"
	cmds := connectCluster(t, e, "east", "environments=1")
	agent := e.want(t, 201, "POST", "/v1/agents", body)["id"].(string)
	e.want(t, 200, "PUT", environmentsPath+"/"+id, map[string]any{"name": "tools", "image": "node:22", "setupScript": "true"})
	rec, _ := e.srv.Store.GetAgent(agent)
	run := e.launch(rec.ActiveSpec())
	select {
	case cmd := <-cmds:
		if env := cmd.SandboxEnvironment; env == nil || env.ID != id || env.Image != "node:22" || env.SetupScript != "true" {
			t.Errorf("%+v", cmd.SandboxEnvironment)
		}
		postFleet(t, e, "/v1/fleet/runs/"+cmd.RunID+"/events", protocol.CanonicalEvent{Type: protocol.EventRunCompleted, Payload: map[string]any{"finalText": "hi"}})
		postFleet(t, e, "/v1/fleet/runs/"+cmd.RunID+"/done", map[string]any{})
	case <-time.After(5 * time.Second):
		t.Fatal("no run was dispatched")
	}
	e.waitStatus(run.ID, "completed")
}

func TestCustomersNeedTheirOwnClusterForASandboxEnvironment(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	e, _ := heldInstance(t, st, broker.New(), nil)
	g := e.srv.Governance
	if _, err := g.SaveSandboxEnvironment(enterprise.SandboxEnvironment{SandboxEnvironment: spec.SandboxEnvironment{Name: "tools"}, TenantID: "acme"}); err != nil {
		t.Fatal(err)
	}
	sp := e.longAgent("agt_1", "acme")
	sp.Runtime.SandboxEnvironment = "tools"
	if env, err := e.srv.sandboxEnvironmentForRun(sp, true); err != nil || env.Name != "tools" {
		t.Errorf("without sign-in there are no customers: %v", err)
	}
	g.SetEnforceAuth(true)
	if _, err := e.srv.sandboxEnvironmentForRun(sp, true); err == nil || !strings.Contains(err.Error(), "cluster of your own") {
		t.Error(err)
	}
	if env, err := e.srv.sandboxEnvironmentForRun(sp, false); err != nil || env.Name != "tools" {
		t.Error(err)
	}
}

// An environment can be deleted between saving an agent and running it, for example by
// another server. The run then fails at once.
func TestRunWithoutItsSandboxEnvironmentFails(t *testing.T) {
	e, _, sp := longEnv(t)
	sp.Runtime.SandboxEnvironment = "gone"
	run := e.waitStatus(e.launch(sp).ID, "failed")
	if !strings.Contains(run.Error, `sandbox environment "gone" not found`) {
		t.Error(run.Error)
	}
}

func (d *heldDriver) SetupEnvironment(context.Context, protocol.StartRunCommand, func(string)) error {
	return nil
}

// Its environment was changed and deleted while it worked, after its agent got another one.
func TestALongRunKeepsItsSandboxEnvironment(t *testing.T) {
	e, d, sp := longEnv(t)
	p := e.srv.Governance.Persistence()
	id := e.want(t, 201, "POST", environmentsPath, map[string]any{"name": "tools", "image": "node:20"})["id"].(string)
	sp.Runtime.SandboxEnvironment = "tools"
	d.say = "One. "
	run := e.launch(sp)
	d.nextStart(t)
	if code, out := e.say(run.ID, "m1", "also this"); code != 202 { // it is under way
		t.Fatalf("%d %v", code, out)
	}
	e.want(t, 204, "DELETE", environmentsPath+"/"+id, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e.srv.Drain(ctx)

	next, nd := e.restarted(t, p)
	image := make(chan string, 1)
	nd.during = func(_ context.Context, cmd protocol.StartRunCommand) {
		if cmd.Environment != nil {
			image <- cmd.Environment.Image
		}
	}
	next.srv.RecoverRuns(ctx, false)
	nd.nextStart(t)
	close(nd.finish)
	next.waitStatus(run.ID, "completed")
	if len(image) != 1 || <-image != "node:20" {
		t.Error("it didn't go on in the environment it began with")
	}
}

func TestPromotingWithoutTheSandboxEnvironmentWarns(t *testing.T) {
	e := newTestEnv(t)
	e.persistIn(enterprise.NewMemoryPersistence())
	id := e.want(t, 201, "POST", environmentsPath, map[string]any{"name": "tools"})["id"].(string)
	agent := e.want(t, 201, "POST", "/v1/agents", agentIn("a", "tools"))["id"].(string)
	e.want(t, 200, "PUT", "/v1/agents/"+agent, agentIn("a", ""))
	rec, _ := e.srv.Store.GetAgent(agent)
	for env := range rec.Environments {
		e.want(t, 200, "POST", "/v1/agents/"+agent+"/promote", map[string]any{"environment": env, "version": 2})
	}
	e.want(t, 204, "DELETE", environmentsPath+"/"+id, nil)
	out := e.want(t, 200, "POST", "/v1/agents/"+agent+"/promote", map[string]any{"environment": "prod", "version": 1})
	if w := toJSON(out["warnings"]); !strings.Contains(w, `\"tools\" not found`) {
		t.Errorf("warnings: %s", w)
	}
}
