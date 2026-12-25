package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The cloud-deploy endpoint preflight is a request to a URL the caller typed:
// it goes through the guarded client, so it can't reach private addresses.
func TestCloudDeployPreflightIsGuarded(t *testing.T) {
	var hits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer internal.Close()

	e := newTestEnv(t)
	deploy := func(name string) map[string]any {
		resp, out := e.do(http.MethodPost, "/v1/fleet/clusters", "", map[string]any{
			"name": name, "target": "azure-foundry", "mode": "control-plane",
			"region": "eastus", "endpoint": internal.URL,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("deploy: %d %v", resp.StatusCode, out)
		}
		return out
	}
	out := deploy("guarded")
	if hits.Load() != 0 {
		t.Fatal("preflight reached a loopback endpoint")
	}
	job := out["deployment"].(map[string]any)
	if job["status"] != "failed" || !strings.Contains(fmt.Sprint(job["error"]), "not allowed") {
		t.Fatalf("deployment: %v", job)
	}

	e.srv.AllowPrivateProbes = true
	deploy("allowed")
	if hits.Load() != 1 {
		t.Fatalf("preflight with AllowPrivateProbes: %d hits, want 1", hits.Load())
	}
}
