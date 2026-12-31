package dataplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/spec"
)

// WorkerProxyPath is where the control plane serves WorkerProxyHandler, for
// workers hosted outside this machine's network.
const WorkerProxyPath = "/v1/worker-proxy"

// vertexAgentEngineConfig completes cfg from the environment and checks that
// the driver has everything it needs, so a bad setup fails at startup instead
// of on the first run.
func vertexAgentEngineConfig(cfg drivers.HyperscalerConfig) (drivers.HyperscalerConfig, error) {
	pick := func(dst *string, env string) {
		if strings.TrimSpace(*dst) == "" {
			*dst = strings.TrimSpace(os.Getenv(env))
		}
	}
	pick(&cfg.GCPReasoningEngineID, "YAAF_VERTEX_AGENT_ENGINE")
	pick(&cfg.GCPProject, "YAAF_VERTEX_PROJECT")
	pick(&cfg.GCPLocation, "YAAF_VERTEX_LOCATION")
	pick(&cfg.WorkerProxyURL, "YAAF_WORKER_PROXY_URL")
	pick(&cfg.GCPEndpointOverride, "YAAF_VERTEX_ENDPOINT") // an emulator; it gets no Google credentials

	// The full resource name Google prints names the project and location too.
	if project, location, id, ok := drivers.ParseEngineName(cfg.GCPReasoningEngineID); ok {
		cfg.GCPProject, cfg.GCPLocation, cfg.GCPReasoningEngineID = project, location, id
	}
	if cfg.GCPReasoningEngineID == "" || strings.Contains(cfg.GCPReasoningEngineID, "/") {
		return cfg, fmt.Errorf("the vertex-agent-engine driver needs YAAF_VERTEX_AGENT_ENGINE, the engine's resource name (projects/<project>/locations/<region>/reasoningEngines/<id>)")
	}
	if cfg.GCPProject == "" {
		return cfg, fmt.Errorf("the vertex-agent-engine driver needs a project: set YAAF_VERTEX_AGENT_ENGINE to the full resource name, or set YAAF_VERTEX_PROJECT")
	}
	// A custom endpoint is a gateway or simulator that needs neither.
	if cfg.GCPEndpointOverride == "" {
		if cfg.WorkerProxyURL == "" {
			return cfg, fmt.Errorf("the vertex-agent-engine driver needs the public URL workers call back on for models and tools: set YAAF_PUBLIC_URL on the control plane, or YAAF_WORKER_PROXY_URL")
		}
		if isLocalURL(cfg.WorkerProxyURL) {
			return cfg, fmt.Errorf("workers on Vertex AI Agent Engine can't reach %s: set YAAF_PUBLIC_URL or YAAF_WORKER_PROXY_URL to an address Google Cloud can reach", cfg.WorkerProxyURL)
		}
		if cfg.GCPAccessToken == "" && cfg.GCPTokenSource == nil {
			var err error
			if cfg.GCPTokenSource, err = drivers.GoogleAccessToken(""); err != nil {
				return cfg, err
			}
		}
	}
	return cfg, nil
}

// WithDriver returns a view of this plane that runs turns on another driver,
// with the same workspaces, proxies and model providers. workerProxyURL is
// where that driver's workers reach WorkerProxyHandler.
func (ap *AgentPlane) WithDriver(drv drivers.RuntimeDriver, workerProxyURL string) *AgentPlane {
	return &AgentPlane{
		wsMgr:                 ap.wsMgr,
		mcpProxy:              ap.mcpProxy,
		llmProxy:              ap.llmProxy,
		driver:                drv,
		providerEnv:           ap.providerEnv,
		modelResolver:         ap.modelResolver,
		allowPrivateOverrides: ap.allowPrivateOverrides,
		workerProxyURL:        workerProxyURL,
		tenantDriver:          true,
		shared:                ap.shared,
		envs:                  ap.envs,
		git:                   ap.git,
		gitBroker:             ap.gitBroker,
	}
}

// ServesRemoteWorkers reports whether workers run on a managed cloud runtime
// and call back over the network for models and tools.
func (ap *AgentPlane) ServesRemoteWorkers() bool {
	return ap.driver.Name() == "gcp-vertex-agent-engine"
}

// WorkerProxyHandler serves the LLM and MCP proxies on one handler, at /llm/
// and /mcp, for workers that can't reach their local listeners. Each request
// needs the session token of a run in progress, here or on another instance.
func (ap *AgentPlane) WorkerProxyHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/llm/", ap.serveLLM)
	mux.HandleFunc("/mcp", ap.serveMCP)
	return mux
}

// vertexModelEnv is the extra environment a worker on this machine needs to
// call Gemini on Vertex AI itself. Only operator (default tenant) Antigravity runs
// that ask for Vertex get it; Application Default Credentials also need YAAF_ALLOW_VERTEX_ADC=1.
func (ap *AgentPlane) vertexModelEnv(ctx context.Context, agent spec.AgentSpec) map[string]string {
	if !isDefaultTenantCtx(ctx) {
		return nil
	}
	if name := ap.driver.Name(); name != "local-process" && name != "local-docker" {
		return nil
	}
	if agent.Runtime.Harness != spec.HarnessAntigravitySDK {
		return nil
	}
	env := map[string]string{}
	pass := func(keys ...string) {
		for _, k := range keys {
			if v := os.Getenv(k); v != "" {
				env[k] = v
			}
		}
	}
	switch {
	case usesVertexADC(agent) && envTrue("YAAF_ALLOW_VERTEX_ADC"):
		if f := googleCredentialsFile(); f != "" {
			env["GOOGLE_APPLICATION_CREDENTIALS"] = f
		}
		if ap.driver.Name() == "local-process" {
			pass("GCE_METADATA_HOST")
		}
	case usesVertexExpress(agent):
		pass("VERTEX_API_KEY")
	default:
		return nil
	}
	if ap.driver.Name() == "local-process" {
		// These calls go straight to Google, so they need this host's egress proxy.
		pass("HTTPS_PROXY", "SSL_CERT_FILE")
		if env["HTTPS_PROXY"] != "" {
			env["NO_PROXY"] = strings.Trim(os.Getenv("NO_PROXY")+",127.0.0.1,localhost,metadata.google.internal,169.254.169.254", ",")
		}
	}
	return env
}

// googleCredentialsFile is the host's credentials file for Application
// Default Credentials: GOOGLE_APPLICATION_CREDENTIALS, or the one written by
// `gcloud auth application-default login`. Workers get a HOME of their own,
// so they can't find the second by themselves.
func googleCredentialsFile() string {
	if f := strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")); f != "" {
		if abs, err := filepath.Abs(f); err == nil {
			return abs
		}
		return f
	}
	dir := os.Getenv("CLOUDSDK_CONFIG")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".config", "gcloud")
	}
	f := filepath.Join(dir, "application_default_credentials.json")
	if _, err := os.Stat(f); err != nil {
		return ""
	}
	return f
}

// antigravityOverrides reads the Vertex settings the way the worker does.
func antigravityOverrides(agent spec.AgentSpec) (vertex bool, authMode, project string) {
	ov := agent.Runtime.HarnessOverrides[spec.HarnessAntigravitySDK]
	str := func(k string) string {
		s, _ := ov[k].(string)
		return strings.TrimSpace(s)
	}
	vertex, _ = ov["vertex"].(bool)
	authMode = strings.ToLower(str("authMode"))
	if project = str("project"); project == "" {
		project = str("vertexProject")
	}
	return vertex || authMode == "vertex-adc" || authMode == "vertex-express", authMode, project
}

// refuseHostGoogleAccount stops a customer workspace's agent from calling Gemini through
// Vertex AI on a runtime the operator shares with it, where it would act as the
// operator's Google account and on their bill. A customer's own cluster has their account.
func (ap *AgentPlane) refuseHostGoogleAccount(ctx context.Context, agent spec.AgentSpec) error {
	if isDefaultTenantCtx(ctx) || ap.tenantDriver || !requestsVertex(agent) {
		return nil
	}
	return errors.New("agents on the shared cluster can't call Gemini through Vertex AI: add a Gemini API key under Integrations and remove the agent's vertex setting, or run the agent on your own cluster")
}

// requestsVertex reports whether the worker would call Vertex AI. It is as lenient as
// worker.py, which takes any truthy "vertex", so no spelling gets past it.
func requestsVertex(agent spec.AgentSpec) bool {
	if agent.Runtime.Harness != spec.HarnessAntigravitySDK {
		return false
	}
	ov := agent.Runtime.HarnessOverrides[spec.HarnessAntigravitySDK]
	switch v := ov["vertex"].(type) {
	case nil:
	case bool:
		if v {
			return true
		}
	default:
		return true
	}
	mode, _ := ov["authMode"].(string)
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(mode)), "vertex")
}

// usesVertexADC reports whether the agent calls Vertex AI with Application
// Default Credentials.
func usesVertexADC(agent spec.AgentSpec) bool {
	vertex, authMode, project := antigravityOverrides(agent)
	return vertex && authMode != "vertex-express" && project != ""
}

// usesVertexExpress reports whether the agent calls Vertex AI with an API key.
func usesVertexExpress(agent spec.AgentSpec) bool {
	vertex, authMode, project := antigravityOverrides(agent)
	return vertex && (authMode == "vertex-express" || project == "")
}

// IsLocalURL reports whether raw points at the machine it is used on.
func IsLocalURL(raw string) bool { return isLocalURL(raw) }
