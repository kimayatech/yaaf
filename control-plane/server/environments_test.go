package server

import (
	"net/http"
	"testing"
	"time"
)

// waitRuns lets launched runs finish so the test's temp dir can be removed.
func waitRuns(e *testEnv, ids ...string) {
	deadline := time.Now().Add(10 * time.Second)
	for _, id := range ids {
		for time.Now().Before(deadline) {
			if rec, ok := e.srv.getRun(id); !ok || rec.Status != "running" {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// End users run the production deployment unless their token was minted for
// dev; developers keep testing the latest version.
func TestEndUserRunsDeployedEnvironment(t *testing.T) {
	e := newTestEnvWithRuns(t)
	resp, created := e.do(http.MethodPost, "/v1/agents", "", agentBody("support"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d %v", resp.StatusCode, created)
	}
	id := created["id"].(string)

	mint := func(env string) string {
		body := map[string]any{"endUserId": "u1", "agentIds": []string{id}}
		if env != "" {
			body["environment"] = env
		}
		resp, out := e.do(http.MethodPost, "/v1/auth/end-user-token", "", body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mint %q: %d %v", env, resp.StatusCode, out)
		}
		return out["token"].(string)
	}
	prodTok, devTok := mint(""), mint("dev")
	if resp, _ := e.do(http.MethodPost, "/v1/auth/end-user-token", "", map[string]any{"endUserId": "u1", "agentIds": []string{id}, "environment": "staging"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown environment minted: %d", resp.StatusCode)
	}

	thread := func(tok string) string {
		resp, out := e.do(http.MethodPost, "/v1/threads", "", map[string]any{"agentId": id}, "Authorization", "Bearer "+tok)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("thread: %d %v", resp.StatusCode, out)
		}
		return out["id"].(string)
	}
	var runs []string
	t.Cleanup(func() { waitRuns(e, runs...) })
	send := func(threadID, tok string) (int, map[string]any) {
		resp, out := e.do(http.MethodPost, "/v1/threads/"+threadID+"/messages", "", map[string]any{"content": "hi"}, "Authorization", "Bearer "+tok)
		if id, ok := out["runId"].(string); ok {
			runs = append(runs, id)
		}
		return resp.StatusCode, out
	}

	// Nothing is in prod yet: the end user's prod token is refused with a clear 409.
	if code, out := send(thread(prodTok), prodTok); code != http.StatusConflict {
		t.Fatalf("prod token before promotion: %d %v, want 409", code, out)
	}
	// A dev token runs the dev deployment (v1).
	if code, out := send(thread(devTok), devTok); code != http.StatusAccepted || out["version"] != float64(1) {
		t.Fatalf("dev token: %d %v", code, out)
	}

	// Publish v2 (dev moves), promote v1 to prod: end users stay on v1.
	if resp, out := e.do(http.MethodPut, "/v1/agents/"+id, "", agentBody("support")); resp.StatusCode != http.StatusOK {
		t.Fatalf("publish v2: %d %v", resp.StatusCode, out)
	}
	if resp, out := e.do(http.MethodPost, "/v1/agents/"+id+"/promote", "", map[string]any{"environment": "prod", "version": 1}); resp.StatusCode != http.StatusOK {
		t.Fatalf("promote: %d %v", resp.StatusCode, out)
	}
	if code, out := send(thread(prodTok), prodTok); code != http.StatusAccepted || out["version"] != float64(1) {
		t.Fatalf("prod token after promotion: %d %v, want v1", code, out)
	}

	// A developer without an environment tests the latest version.
	resp, th := e.do(http.MethodPost, "/v1/threads", "", map[string]any{"agentId": id})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("dev thread: %d", resp.StatusCode)
	}
	resp, out := e.do(http.MethodPost, "/v1/threads/"+th["id"].(string)+"/messages", "", map[string]any{"content": "hi"})
	if id, ok := out["runId"].(string); ok {
		runs = append(runs, id)
	}
	if resp.StatusCode != http.StatusAccepted || out["version"] != float64(2) {
		t.Fatalf("developer send: %d %v, want latest v2", resp.StatusCode, out)
	}

	// An end user cannot ask /runs for another environment than their token's.
	resp, _ = e.do(http.MethodPost, "/v1/agents/"+id+"/runs", "", map[string]any{"prompt": "hi", "environment": "dev"}, "Authorization", "Bearer "+prodTok)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("prod token asking for dev on /runs: %d, want 403", resp.StatusCode)
	}
}
