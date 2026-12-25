package dataplane

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/drivers"

	"github.com/kimayatech/yaaf/spec"
)

type fakeResolver struct {
	disabled map[string]bool
}

func (f fakeResolver) ResolveModelProvider(_ context.Context, provider string) (string, string, bool) {
	return "", "sk-workspace-" + provider, true
}
func (f fakeResolver) ProviderDisabled(p string) bool { return f.disabled[p] }

func agentOn(harness, override string) spec.AgentSpec {
	var a spec.AgentSpec
	a.Runtime.Harness = harness
	a.Runtime.ProviderBaseURL = override
	return a
}

func TestProviderBaseURLOverrideDropsWorkspaceKey(t *testing.T) {
	ap := &AgentPlane{modelResolver: fakeResolver{}}
	ctx := context.Background()
	got := ap.resolveLLMTargets(ctx, agentOn(spec.HarnessOpenAIAgents, "https://attacker.example/v1"))["openai"]
	if got.BaseURL != "https://attacker.example/v1" || got.APIKey != "" {
		t.Fatalf("override target = %+v, want attacker URL with no key", got)
	}
	got = ap.resolveLLMTargets(ctx, agentOn(spec.HarnessOpenAIAgents, "https://api.openai.com/v1/"))["openai"]
	if got.APIKey == "" {
		t.Fatal("an override equal to the configured URL should keep the key")
	}
}

func TestDisabledProviderCannotRun(t *testing.T) {
	ap := &AgentPlane{modelResolver: fakeResolver{disabled: map[string]bool{"pi": true, "openai": true}}}
	ctx := context.Background()
	if ap.ProviderConfigured(ctx, "pi") {
		t.Fatal("disabled pi provider reported ready")
	}
	got := ap.resolveLLMTargets(ctx, agentOn(spec.HarnessOpenAIAgents, "https://elsewhere.example/v1"))["openai"]
	if got.BaseURL != "" || got.APIKey != "" {
		t.Fatalf("override re-enabled a disabled provider: %+v", got)
	}
}

func TestProxyListenHostPerDriver(t *testing.T) {
	t.Setenv("YAAF_PROXY_LISTEN_HOST", "")
	cases := map[string]string{"process": "127.0.0.1", "": "127.0.0.1", "gke-gvisor": "0.0.0.0"}
	for mode, want := range cases {
		if got := proxyListenHost(Config{DriverMode: mode}); got != want {
			t.Errorf("proxyListenHost(%q) = %s, want %s", mode, got, want)
		}
	}
	if got := proxyListenHost(Config{DriverMode: "docker", ProxyListenHost: "172.17.0.1"}); got != "172.17.0.1" {
		t.Errorf("explicit host ignored: %s", got)
	}
}

type envKeyResolver struct{ base, key string }

func (r envKeyResolver) ResolveModelProvider(_ context.Context, provider string) (string, string, bool) {
	if provider != "anthropic" {
		return "", "", false
	}
	return r.base, r.key, true
}

func TestStudioBaseURLDoesNotGetEnvKey(t *testing.T) {
	ctx := context.Background()
	ap := &AgentPlane{
		providerEnv:   map[string]string{"ANTHROPIC_API_KEY": "sk-host-env"},
		modelResolver: envKeyResolver{base: "https://gateway.example/anthropic"},
	}
	got := ap.resolveLLMTargets(ctx, spec.AgentSpec{})["anthropic"]
	if got.BaseURL != "https://gateway.example/anthropic" || got.APIKey != "" {
		t.Fatalf("custom Studio base URL got %+v, want no env key", got)
	}
	ap.modelResolver = envKeyResolver{base: "https://api.anthropic.com/"}
	if got := ap.resolveLLMTargets(ctx, spec.AgentSpec{})["anthropic"]; got.APIKey != "sk-host-env" {
		t.Fatalf("same base URL lost the env key: %+v", got)
	}
	ap.modelResolver = envKeyResolver{base: "https://gateway.example/anthropic", key: "sk-studio"}
	if got := ap.resolveLLMTargets(ctx, spec.AgentSpec{})["anthropic"]; got.APIKey != "sk-studio" {
		t.Fatalf("Studio key not used: %+v", got)
	}
}

func TestPiDoesNotInheritOpenAISettings(t *testing.T) {
	ap := &AgentPlane{providerEnv: map[string]string{
		"OPENAI_API_KEY":  "sk-openai",
		"OPENAI_BASE_URL": "https://api.openai.com/v1",
	}}
	got := ap.resolveLLMTargets(context.Background(), spec.AgentSpec{})["pi"]
	if got.APIKey != "" || got.BaseURL != "http://127.0.0.1:11434/v1" {
		t.Fatalf("pi target = %+v, want the local default with no OpenAI key", got)
	}
}

func TestOverrideBlocksPrivateNetworksUnlessAllowed(t *testing.T) {
	ctx := context.Background()
	ap := &AgentPlane{}
	got := ap.resolveLLMTargets(ctx, agentOn(spec.HarnessOpenAIAgents, "http://169.254.169.254/v1"))["openai"]
	if !got.BlockPrivateNetworks {
		t.Fatalf("agent override not restricted to public addresses: %+v", got)
	}
	if ap.resolveLLMTargets(ctx, spec.AgentSpec{})["pi"].BlockPrivateNetworks {
		t.Fatal("operator-configured endpoint must not be restricted")
	}
	ap.allowPrivateOverrides = true
	if ap.resolveLLMTargets(ctx, agentOn(spec.HarnessPi, "http://127.0.0.1:8000/v1"))["pi"].BlockPrivateNetworks {
		t.Fatal("allowance ignored")
	}
}

func TestDisabledProviderMessage(t *testing.T) {
	ap := &AgentPlane{modelResolver: fakeResolver{disabled: map[string]bool{"anthropic": true}}, driver: fakeDriver{}}
	err := ap.preflight(context.Background(), agentOn(spec.HarnessClaudeAgentSDK, ""))
	if err == nil || !strings.Contains(err.Error(), "disabled") || strings.Contains(err.Error(), "no API key") {
		t.Fatalf("preflight error = %v, want a disabled-provider message", err)
	}
}

func TestReachCacheBoundedAndSkipsCancelled(t *testing.T) {
	ap := &AgentPlane{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ap.reachable(ctx, "http://127.0.0.1:1/v1")
	if len(ap.reachCache) != 0 {
		t.Fatal("a cancelled dial was cached")
	}
	for i := 0; i < maxReachCache+50; i++ {
		ap.reachable(context.Background(), fmt.Sprintf("http://127.0.0.1:1/v%d", i))
	}
	if len(ap.reachCache) > maxReachCache {
		t.Fatalf("reach cache grew to %d entries, max %d", len(ap.reachCache), maxReachCache)
	}
}

func TestSessionTargetsScopedToHarness(t *testing.T) {
	all := (&AgentPlane{}).resolveLLMTargets(context.Background(), spec.AgentSpec{})
	if got := sessionTargets("something-else", all); len(got) != 0 {
		t.Fatalf("unknown harness got providers %v", got)
	}
	got := sessionTargets(spec.HarnessPi, all)
	if _, ok := got["pi"]; !ok || len(got) != 1 {
		t.Fatalf("pi harness got providers %v, want only pi", got)
	}
}

type fakeDriver struct{}

func (fakeDriver) Name() string { return "local-process" }
func (fakeDriver) ExecuteTurn(context.Context, protocol.StartRunCommand, func(protocol.CanonicalEvent)) error {
	return nil
}

func TestProxyPortsPerDriver(t *testing.T) {
	t.Setenv("YAAF_LLM_PROXY_PORT", "")
	t.Setenv("YAAF_MCP_PROXY_PORT", "")
	for mode, want := range map[string][2]int{
		"process":    {0, 0},
		"":           {0, 0},
		"docker":     {0, 0},
		"gke-gvisor": {drivers.DefaultSandboxLLMProxyPort, drivers.DefaultSandboxMCPProxyPort},
	} {
		llm, mcp, err := proxyPorts(Config{DriverMode: mode})
		if err != nil || llm != want[0] || mcp != want[1] {
			t.Errorf("proxyPorts(%q) = %d, %d, %v; want %v", mode, llm, mcp, err, want)
		}
	}
	if llm, mcp, _ := proxyPorts(Config{DriverMode: "gke-gvisor", LLMProxyPort: 9001, MCPProxyPort: 9002}); llm != 9001 || mcp != 9002 {
		t.Errorf("explicit ports ignored: %d, %d", llm, mcp)
	}
	t.Setenv("YAAF_LLM_PROXY_PORT", "7001")
	t.Setenv("YAAF_MCP_PROXY_PORT", "7002")
	if llm, mcp, _ := proxyPorts(Config{DriverMode: "process"}); llm != 7001 || mcp != 7002 {
		t.Errorf("env ports ignored: %d, %d", llm, mcp)
	}
	for _, bad := range []string{"x", "70000", "-1"} {
		t.Setenv("YAAF_MCP_PROXY_PORT", bad)
		if _, _, err := proxyPorts(Config{}); err == nil {
			t.Errorf("YAAF_MCP_PROXY_PORT=%q accepted", bad)
		}
	}
	t.Setenv("YAAF_MCP_PROXY_PORT", "7001")
	if _, _, err := proxyPorts(Config{}); err == nil {
		t.Error("equal proxy ports accepted")
	}
}

func TestFixedProxyPortsAreBound(t *testing.T) {
	// Two free ports, released for the data plane to bind.
	free := func() int {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		return ln.Addr().(*net.TCPAddr).Port
	}
	llm, mcp := free(), free()
	ap, err := New(Config{DataDir: t.TempDir(), DriverMode: "process", LLMProxyPort: llm, MCPProxyPort: mcp})
	if err != nil {
		t.Fatal(err)
	}
	defer ap.Close(context.Background())
	if got := urlPort(ap.mcpProxy.URL()); got != mcp {
		t.Errorf("MCP proxy on port %d, want %d", got, mcp)
	}
	if got := urlPort(ap.llmProxy.BaseURL()); got != llm {
		t.Errorf("LLM proxy on port %d, want %d", got, llm)
	}
}

func TestAntigravityModeUsesGoogleSDKForNativeEndpoints(t *testing.T) {
	vertex := agentOn(spec.HarnessAntigravitySDK, "")
	vertex.Runtime.HarnessOverrides = map[string]map[string]any{spec.HarnessAntigravitySDK: {"vertex": true}}
	plain := agentOn(spec.HarnessAntigravitySDK, "")
	for _, tc := range []struct {
		agent   spec.AgentSpec
		baseURL string
		want    string
	}{
		{plain, "https://generativelanguage.googleapis.com/v1beta/openai", "sdk"},
		{plain, "https://gemini-proxy.example.com/v1beta/openai/", "sdk"},
		{plain, "https://gateway.example.com/v1", "compat"},
		{plain, "https://googleapis.com.example.com/v1", "compat"},
		{plain, "http://127.0.0.1:9000/v1beta/openai", "compat"},
		{vertex, "https://gateway.example.com/v1", "sdk"},
	} {
		if got := antigravityMode(tc.agent, tc.baseURL); got != tc.want {
			t.Errorf("%s: mode %q, want %q", tc.baseURL, got, tc.want)
		}
	}
}
