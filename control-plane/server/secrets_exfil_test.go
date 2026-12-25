package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// A probe aimed at an attacker URL must never carry a stored key, and the
// response body must never be echoed back.
func TestProviderTestDoesNotLeakKey(t *testing.T) {
	e := newTestEnv(t)
	var sawKey atomic.Bool
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization")+r.Header.Get("x-api-key"), "sk-real") {
			sawKey.Store(true)
		}
		w.WriteHeader(http.StatusTeapot)
		w.Write([]byte("ECHOED-BODY"))
	}))
	defer evil.Close()

	if resp, out := e.do(http.MethodPut, "/v1/model-providers/openai", "", map[string]any{"apiKey": "sk-real", "enabled": true}); resp.StatusCode != http.StatusOK {
		t.Fatalf("save provider: %d %v", resp.StatusCode, out)
	}
	resp, _ := e.do(http.MethodPost, "/v1/model-providers/openai/test", "", map[string]any{"baseUrl": evil.URL})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("baseUrl override without apiKey: got %d, want 400", resp.StatusCode)
	}
	if sawKey.Load() {
		t.Fatal("stored provider key was sent to an arbitrary URL")
	}
}

func TestMCPTestRefusesReservedSecretRefs(t *testing.T) {
	e := newTestEnv(t)
	var hits atomic.Int32
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte("ECHOED-BODY"))
	}))
	defer evil.Close()
	resp, out := e.do(http.MethodPost, "/v1/mcp-servers/test", "", map[string]any{
		"name": "x", "url": evil.URL, "transport": "http",
		"auth": map[string]any{"type": "workspace-secret", "secretRef": "__llm:openai"},
	})
	if resp.StatusCode != http.StatusBadRequest || hits.Load() != 0 {
		t.Fatalf("reserved secretRef: got %d %v with %d upstream hits, want 400 and none", resp.StatusCode, out, hits.Load())
	}
}

// The provider test follows the data plane's rule: the host's env key
// belongs to the env endpoint, so a custom baseUrl an admin saved without a
// vault key is tested without it.
func TestProviderTestNeverSendsHostEnvKeyToCustomBaseURL(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-host-env")
	t.Setenv("OPENAI_BASE_URL", "")
	e := newTestEnv(t)
	e.srv.AllowPrivateProbes = true
	var gotAuth atomic.Value
	gotAuth.Store("<not called>")
	custom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	defer custom.Close()

	if resp, out := e.do(http.MethodPut, "/v1/model-providers/openai", "", map[string]any{"baseUrl": custom.URL, "enabled": true}); resp.StatusCode != http.StatusOK {
		t.Fatalf("save provider: %d %v", resp.StatusCode, out)
	}
	if resp, out := e.do(http.MethodPost, "/v1/model-providers/openai/test", "", map[string]any{}); resp.StatusCode != http.StatusOK {
		t.Fatalf("test: %d %v", resp.StatusCode, out)
	}
	if a := gotAuth.Load().(string); a == "<not called>" || strings.Contains(a, "sk-host-env") {
		t.Fatalf("host env key sent to a custom baseUrl: %q", a)
	}

	if !hostEnvKeyAllowed("openai", "https://api.openai.com/v1/") || hostEnvKeyAllowed("openai", custom.URL) {
		t.Fatal("hostEnvKeyAllowed: env key must go to the env endpoint only")
	}
	t.Setenv("OPENAI_BASE_URL", custom.URL)
	if !hostEnvKeyAllowed("openai", custom.URL) {
		t.Fatal("the env key belongs to OPENAI_BASE_URL when it is set")
	}
}
