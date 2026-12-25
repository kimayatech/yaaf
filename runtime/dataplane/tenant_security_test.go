package dataplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/spec"
)

// Embedded operator-bound hyperscaler drivers (where !checksProviderKeys())
// must refuse runs for non-default tenants.
func TestPreflightRefusesNonDefaultTenantOnOperatorBoundCloudDriver(t *testing.T) {
	ap, err := New(Config{
		DataDir:    t.TempDir(),
		DriverMode: "bedrock-agentcore",
		HyperscalerCfg: drivers.HyperscalerConfig{
			AWSEndpointOverride: "https://bedrock.example.com",
		},
	})
	if err != nil {
		t.Fatalf("dataplane.New: %v", err)
	}
	defer ap.Close(context.Background())

	agent := spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "agt_1", Name: "bot"},
		Runtime:  spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-5-5"},
	}
	if err := ap.preflight(WithTenant(context.Background(), "default"), agent); err != nil {
		t.Fatalf("default tenant unexpectedly rejected on operator driver: %v", err)
	}
	err = ap.preflight(WithTenant(context.Background(), "ws_alpha"), agent)
	if err == nil || !strings.Contains(err.Error(), "operator cloud credentials") {
		t.Fatalf("expected non-default tenant to be refused on operator-bound driver, got: %v", err)
	}
}

// Non-default tenants never dial loopback/private endpoints in endpointReady
// and always get BlockPrivateNetworks=true in resolveLLMTargets unless explicitly allowed.
func TestTenantEndpointReadyAndLLMTargetsBlockPrivateNetworks(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	ap, err := New(Config{
		DataDir:    t.TempDir(),
		DriverMode: "process",
		ProviderEnv: map[string]string{
			"OPENAI_BASE_URL": ts.URL,
			"OPENAI_API_KEY":  "sk-host",
			"PI_BASE_URL":     ts.URL,
		},
	})
	if err != nil {
		t.Fatalf("dataplane.New: %v", err)
	}
	defer ap.Close(context.Background())

	wsCtx := WithTenant(context.Background(), "ws_alpha")
	if ap.endpointReady(wsCtx, "openai", ts.URL, "sk-tenant") {
		t.Fatal("endpointReady allowed non-default tenant to probe loopback listener")
	}
	if ap.endpointReady(wsCtx, "openai", "http://169.254.169.254/latest", "sk-tenant") {
		t.Fatal("endpointReady allowed non-default tenant to target link-local metadata IP")
	}
	if ap.endpointReady(wsCtx, "openai", "http://metadata.google.internal", "sk-tenant") {
		t.Fatal("endpointReady allowed non-default tenant to target .internal hostname")
	}

	agent := spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "agt_1", Name: "bot"},
		Runtime:  spec.RuntimeSpec{Harness: spec.HarnessOpenAIAgents, Model: "gpt-4.1"},
	}
	targets := ap.resolveLLMTargets(wsCtx, agent)
	for prov, tgt := range targets {
		if !tgt.BlockPrivateNetworks {
			t.Errorf("provider %q target for non-default tenant missing BlockPrivateNetworks=true", prov)
		}
	}
	if targets["pi"].BaseURL != "" {
		t.Errorf("non-default tenant pi target inherited localhost default %q", targets["pi"].BaseURL)
	}
}
