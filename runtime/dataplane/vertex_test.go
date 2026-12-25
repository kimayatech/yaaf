package dataplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/spec"
)

func vertexAgent(settings map[string]any) spec.AgentSpec {
	a := agentOn(spec.HarnessAntigravitySDK, "")
	a.Runtime.HarnessOverrides = map[string]map[string]any{spec.HarnessAntigravitySDK: settings}
	return a
}

// cleanGoogleEnv hides the test machine's own Google credentials.
func cleanGoogleEnv(t *testing.T) (gcloudDir string) {
	t.Helper()
	for _, k := range []string{"GOOGLE_APPLICATION_CREDENTIALS", "VERTEX_API_KEY", "YAAF_ALLOW_VERTEX_ADC", "HTTPS_PROXY",
		"YAAF_VERTEX_AGENT_ENGINE", "YAAF_VERTEX_PROJECT", "YAAF_VERTEX_LOCATION", "YAAF_WORKER_PROXY_URL", "YAAF_VERTEX_ENDPOINT"} {
		t.Setenv(k, "")
	}
	gcloudDir = t.TempDir()
	t.Setenv("CLOUDSDK_CONFIG", gcloudDir)
	return gcloudDir
}

func TestVertexCredentialsReachOnlyVertexRuns(t *testing.T) {
	gcloudDir := cleanGoogleEnv(t)
	ap := &AgentPlane{driver: &drivers.ProcessDriver{}}
	adc := vertexAgent(map[string]any{"vertex": true, "project": "p"})
	express := vertexAgent(map[string]any{"vertex": true})
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/keys/sa.json")
	t.Setenv("VERTEX_API_KEY", "vk")

	ctx := context.Background()
	if env := ap.vertexModelEnv(ctx, adc); len(env) != 0 {
		t.Errorf("credentials given without YAAF_ALLOW_VERTEX_ADC=1: %v", env)
	}
	t.Setenv("YAAF_ALLOW_VERTEX_ADC", "1")
	if env := ap.vertexModelEnv(ctx, adc); env["GOOGLE_APPLICATION_CREDENTIALS"] != "/keys/sa.json" || env["VERTEX_API_KEY"] != "" {
		t.Errorf("service account run got %v", env)
	}
	if env := ap.vertexModelEnv(ctx, express); env["VERTEX_API_KEY"] != "vk" || env["GOOGLE_APPLICATION_CREDENTIALS"] != "" {
		t.Errorf("Express Mode run got %v", env)
	}
	// Non-default tenants must never inherit host Vertex ADC or VERTEX_API_KEY.
	tenantCtx := WithTenant(ctx, "ws_other")
	if env := ap.vertexModelEnv(tenantCtx, adc); len(env) != 0 {
		t.Errorf("non-default tenant got host Vertex ADC env: %v", env)
	}
	if env := ap.vertexModelEnv(tenantCtx, express); len(env) != 0 {
		t.Errorf("non-default tenant got host VERTEX_API_KEY: %v", env)
	}
	if err := ap.preflight(ctx, express); err != nil {
		t.Errorf("Express Mode needs no Gemini key: %v", err)
	}
	if err := ap.preflight(tenantCtx, express); err == nil {
		t.Errorf("non-default tenant should not pass preflight via host VERTEX_API_KEY")
	}
	other := adc
	other.Runtime.Harness = spec.HarnessClaudeAgentSDK
	for _, a := range []spec.AgentSpec{vertexAgent(nil), other} {
		if env := ap.vertexModelEnv(ctx, a); len(env) != 0 {
			t.Errorf("%s run without Vertex got %v", a.Runtime.Harness, env)
		}
	}

	// `gcloud auth application-default login` on the host.
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	login := filepath.Join(gcloudDir, "application_default_credentials.json")
	if err := os.WriteFile(login, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if env := ap.vertexModelEnv(ctx, adc); env["GOOGLE_APPLICATION_CREDENTIALS"] != login {
		t.Errorf("gcloud login not used: %v", env)
	}
}

func TestVertexAgentEngineConfig(t *testing.T) {
	cleanGoogleEnv(t)
	const engine = "projects/p/locations/europe-west4/reasoningEngines/42"
	const public = "https://yaaf.example.com/v1/worker-proxy"
	for name, tc := range map[string]struct{ engine, project, proxy, wantErr string }{
		"complete":     {engine, "", public, ""},
		"id only":      {"42", "p", public, ""},
		"no engine":    {"", "p", public, "YAAF_VERTEX_AGENT_ENGINE"},
		"no project":   {"42", "", public, "YAAF_VERTEX_PROJECT"},
		"no proxy URL": {engine, "", "", "YAAF_PUBLIC_URL"},
		"local proxy":  {engine, "", "http://localhost:8080/v1/worker-proxy", "can't reach"},
	} {
		t.Setenv("YAAF_VERTEX_AGENT_ENGINE", tc.engine)
		t.Setenv("YAAF_VERTEX_PROJECT", tc.project)
		t.Setenv("YAAF_WORKER_PROXY_URL", tc.proxy)
		cfg, err := vertexAgentEngineConfig(drivers.HyperscalerConfig{})
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: error %v, want one naming %s", name, err, tc.wantErr)
			}
			continue
		}
		if err != nil || cfg.GCPProject != "p" || cfg.GCPReasoningEngineID != "42" || cfg.GCPTokenSource == nil {
			t.Errorf("%s: %+v, %v", name, cfg, err)
		}
		if tc.engine == engine && cfg.GCPLocation != "europe-west4" {
			t.Errorf("%s: location %q", name, cfg.GCPLocation)
		}
	}
}

func TestWorkerProxyHandlerNeedsASessionToken(t *testing.T) {
	ap, err := New(Config{DataDir: t.TempDir(), DriverMode: "process"})
	if err != nil {
		t.Fatal(err)
	}
	defer ap.Close(context.Background())
	for path, want := range map[string]int{
		"/mcp": http.StatusUnauthorized,
		"/llm/gemini/v1beta/models/m:countTokens": http.StatusUnauthorized,
		"/v1/agents": http.StatusNotFound,
	} {
		w := httptest.NewRecorder()
		ap.WorkerProxyHandler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}")))
		if w.Code != want {
			t.Errorf("%s: %d, want %d", path, w.Code, want)
		}
	}
}

// On a shared runtime the worker would reach Vertex AI as the operator's Google account,
// so a customer's agent may not ask for it there, whatever key its workspace has.
func TestCustomersCannotUseTheHostsGoogleAccount(t *testing.T) {
	cleanGoogleEnv(t)
	t.Setenv("YAAF_ALLOW_VERTEX_ADC", "1")
	shared := &AgentPlane{driver: drivers.NewVertexAgentEngineDriver(drivers.HyperscalerConfig{}), modelResolver: fakeResolver{}, workerProxyURL: "https://yaaf.example.com"}
	customer, operator := WithTenant(context.Background(), "ws_a"), WithTenant(context.Background(), "default")
	for name, settings := range map[string]map[string]any{
		"adc":          {"vertex": true, "project": "operators-project"},
		"text":         {"vertex": "true", "project": "operators-project"},
		"number":       {"vertex": 1.0, "project": "operators-project"},
		"auth mode":    {"authMode": " Vertex-ADC ", "project": "operators-project"},
		"express mode": {"vertex": true},
	} {
		agent := vertexAgent(settings)
		if err := shared.RunTurn(customer, "r", "t", "u", agent, "p", nil, nil); err == nil || !strings.Contains(err.Error(), "shared cluster") {
			t.Errorf("%s: customer's run on the shared cluster: %v, want it refused", name, err)
		}
		if err := shared.refuseHostGoogleAccount(operator, agent); err != nil {
			t.Errorf("%s: operator's run refused: %v", name, err)
		}
		if err := shared.WithDriver(shared.driver, "").refuseHostGoogleAccount(customer, agent); err != nil {
			t.Errorf("%s: customer's run on their own cluster refused: %v", name, err)
		}
	}
	for _, settings := range []map[string]any{nil, {"vertex": false, "project": "p"}, {"authMode": "api-key"}} {
		if err := shared.refuseHostGoogleAccount(customer, vertexAgent(settings)); err != nil {
			t.Errorf("%v: run without Vertex refused: %v", settings, err)
		}
	}
}
