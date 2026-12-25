package e2e_test

import (
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/spec"
)

// An admin deploys to Vertex AI Agent Engine through the Fleet API, an agent
// pinned to that cluster runs there, and deleting the cluster deletes the engine.
func TestE2E_VertexClusterRunsAgents(t *testing.T) {
	env := setupTestEnv(t)
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	vertex := simulators.StartVertex(root)
	defer vertex.Close()

	// Without a Vertex cluster, the callback route isn't there.
	callback := env.cpSrv.URL + "/v1/worker-proxy/llm/openai/v1/chat/completions"
	if code, _, _ := doJSONWithHeaders(t, http.MethodPost, callback, nil, map[string]any{}); code != http.StatusNotFound {
		t.Fatalf("worker proxy before any deployment: %d", code)
	}

	env.server.Fleet.VertexAPIBase = vertex.URL
	out := env.postJSON("/v1/fleet/clusters", map[string]any{
		"name": "Vertex", "clusterId": "vertex", "target": "vertex-agent-engine", "region": "us-central1", "projectId": "p",
		"engineImage": "us-central1-docker.pkg.dev/p/yaaf/yaaf-agent-engine:1",
	}, http.StatusCreated)
	if st := out["cluster"].(map[string]any)["status"]; st != "provisioning" {
		t.Fatalf("status before the engine exists: %v", st)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		if c, _ := env.server.Fleet.GetCluster("vertex"); c.Status == "online" {
			break
		} else if c.Status == "error" || time.Now().After(deadline) {
			t.Fatalf("cluster: %+v, deployments: %+v", c, env.server.Fleet.ListDeployments())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if code, _, _ := doJSONWithHeaders(t, http.MethodPost, callback, map[string]string{"Authorization": "Bearer guess"}, map[string]any{}); code != http.StatusUnauthorized {
		t.Fatalf("worker proxy without a run's token: %d", code)
	}

	agent := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "on-vertex"},
		Instructions: spec.InstructionsSpec{System: "You are helpful."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessOpenAIAgents, Model: "gpt-5", ClusterID: "vertex"},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Memory: true}},
	}, http.StatusCreated)
	thr := env.postJSON("/v1/threads", map[string]any{"agentId": agent["id"], "endUserId": "alice"}, http.StatusCreated)
	msg := env.postJSON("/v1/threads/"+thr["id"].(string)+"/messages", map[string]any{"content": "hello"}, http.StatusAccepted)
	run := waitRunTerminal(t, env, msg["runId"].(string))
	if run["status"] != "completed" || vertex.Turns() != 1 {
		t.Fatalf("run: %v, turns on the engine: %d", run, vertex.Turns())
	}

	if code, _, raw := doJSONWithHeaders(t, http.MethodDelete, env.cpSrv.URL+"/v1/fleet/clusters/vertex", nil, nil); code != http.StatusOK {
		t.Fatalf("delete: %d %s", code, raw)
	}
	if n := vertex.Engines(); n != 0 {
		t.Fatalf("%d engines left", n)
	}
	msg = env.postJSON("/v1/threads/"+thr["id"].(string)+"/messages", map[string]any{"content": "again"}, http.StatusAccepted)
	if run = waitRunTerminal(t, env, msg["runId"].(string)); run["status"] != "failed" {
		t.Fatalf("run on a deleted cluster: %v", run)
	}
}
