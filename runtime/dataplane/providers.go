package dataplane

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/llmproxy"
	"github.com/kimayatech/yaaf/runtime/netguard"
	"github.com/kimayatech/yaaf/spec"
)

// ProviderInfo describes the model provider behind a harness.
type ProviderInfo struct {
	Provider    string // anthropic | openai | pi | google
	DisplayName string
	EnvKey      string // host env var that supplies the key
}

var harnessProviders = map[string]ProviderInfo{
	spec.HarnessClaudeAgentSDK: {Provider: "anthropic", DisplayName: "Anthropic", EnvKey: "ANTHROPIC_API_KEY"},
	spec.HarnessOpenAIAgents:   {Provider: "openai", DisplayName: "OpenAI", EnvKey: "OPENAI_API_KEY"},
	spec.HarnessPi:             {Provider: "pi", DisplayName: "OSS / OpenAI-compatible (Pi)", EnvKey: "PI_API_KEY"},
	spec.HarnessGoogleADK:      {Provider: "google", DisplayName: "Google Gemini", EnvKey: "GEMINI_API_KEY"},
	spec.HarnessAntigravitySDK: {Provider: "google", DisplayName: "Google Gemini", EnvKey: "GEMINI_API_KEY"},
}

// ProviderForHarness returns the model provider a harness calls, if it calls one.
func ProviderForHarness(harness string) (ProviderInfo, bool) {
	p, ok := harnessProviders[harness]
	return p, ok
}

// ProviderNotConfiguredError means a run was refused before starting a worker
// because the harness's model provider has no key and no local endpoint.
type ProviderNotConfiguredError struct {
	Harness string
	Info    ProviderInfo
	BaseURL string
	// Disabled: an admin switched the provider off in Studio.
	Disabled bool
}

func (e *ProviderNotConfiguredError) Error() string {
	if e.Disabled {
		return fmt.Sprintf("the %s model provider is disabled in Studio (Integrations > Model providers), so the %s harness cannot run. Enable it there, or switch this agent to another harness.", e.Info.DisplayName, e.Harness)
	}
	if isLocalURL(e.BaseURL) {
		return fmt.Sprintf("the %s harness has no reachable model endpoint at %s: start the local server (for example Ollama), or set another base URL in Studio under Integrations > Model providers. To try yaaf without a model, switch this agent to the demo harness.", e.Harness, e.BaseURL)
	}
	return fmt.Sprintf("no API key is configured for %s, which the %s harness needs. Add one in Studio under Integrations > Model providers, or set %s on the control plane. To try yaaf without a key, switch this agent to the demo harness.",
		e.Info.DisplayName, e.Harness, e.Info.EnvKey)
}

// vendorDefaultBase is each provider's public endpoint. A run against it
// needs a key; any other endpoint may be a gateway that adds credentials.
var vendorDefaultBase = map[string]string{
	"anthropic": "https://api.anthropic.com",
	"openai":    "https://api.openai.com/v1",
	"google":    "https://generativelanguage.googleapis.com/v1beta/openai",
}

// ProviderConfigured reports whether runs on this plane can reach the
// provider. The catalog (GET /v1/models) and the run preflight both use it.
func (ap *AgentPlane) ProviderConfigured(ctx context.Context, provider string) bool {
	_, ok := ap.ProviderEndpoint(ctx, provider)
	return ok
}

// ProviderEndpoint is where runs on this plane reach a provider, and with which key. ok is
// false when they can't.
func (ap *AgentPlane) ProviderEndpoint(ctx context.Context, provider string) (target llmproxy.ProviderTarget, ok bool) {
	target = ap.resolveLLMTargets(ctx, spec.AgentSpec{})[provider]
	return target, ap.endpointReady(ctx, provider, target.BaseURL, target.APIKey)
}

// ReadyProviders lists the model providers runs on this plane can reach. known
// is false for drivers that hold their own credentials.
func (ap *AgentPlane) ReadyProviders(ctx context.Context) (providers []string, known bool) {
	if !ap.checksProviderKeys() {
		return nil, false
	}
	for _, p := range []string{"anthropic", "openai", "pi", "google"} {
		if ap.ProviderConfigured(ctx, p) {
			providers = append(providers, p)
		}
	}
	return providers, true
}

// endpointReady: a local endpoint (Ollama, a simulator) must accept
// connections, key or not; a remote one needs a key unless it is not the
// vendor's own endpoint, in which case it may be a gateway that adds one.
// Non-default tenants never dial loopback/private endpoints (preventing SSRF
// and localhost port-scanning oracles) unless AllowPrivateProviderOverrides is set.
func (ap *AgentPlane) endpointReady(ctx context.Context, provider, base, key string) bool {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return false
	}
	if !isDefaultTenantCtx(ctx) && !ap.allowPrivateOverrides {
		if isLocalURL(base) {
			return false
		}
		if u, err := url.Parse(base); err == nil {
			host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
			if strings.HasSuffix(host, ".internal") {
				return false
			}
			if ip := net.ParseIP(host); ip != nil && !netguard.IsPublicIP(ip) {
				return false
			}
		}
	}
	if isLocalURL(base) {
		return ap.reachable(ctx, base)
	}
	if strings.TrimSpace(key) != "" {
		return true
	}
	def, hasDefault := vendorDefaultBase[provider]
	if !hasDefault {
		// OSS / OpenAI-compatible servers (Pi) often need no key.
		return base != ""
	}
	return base != "" && base != def
}

type reachEntry struct {
	ok bool
	at time.Time
}

const (
	reachTTL      = 5 * time.Second
	maxReachCache = 256
)

// reachable dials a local endpoint briefly, caching the answer for a few
// seconds so catalog requests don't dial on every call. The cache is bounded,
// and a dial cut short by the caller's context is not cached.
func (ap *AgentPlane) reachable(ctx context.Context, raw string) bool {
	ap.reachMu.Lock()
	if e, ok := ap.reachCache[raw]; ok && time.Since(e.at) < reachTTL {
		ap.reachMu.Unlock()
		return e.ok
	}
	ap.reachMu.Unlock()

	ok := dialable(ctx, raw)
	if ctx.Err() != nil {
		return ok
	}

	ap.reachMu.Lock()
	defer ap.reachMu.Unlock()
	if ap.reachCache == nil {
		ap.reachCache = map[string]reachEntry{}
	}
	if _, exists := ap.reachCache[raw]; !exists && len(ap.reachCache) >= maxReachCache {
		now := time.Now()
		for k, e := range ap.reachCache {
			if now.Sub(e.at) >= reachTTL {
				delete(ap.reachCache, k)
			}
		}
		// Still full of fresh entries: drop the oldest.
		for len(ap.reachCache) >= maxReachCache {
			var oldest string
			var at time.Time
			for k, e := range ap.reachCache {
				if oldest == "" || e.at.Before(at) {
					oldest, at = k, e.at
				}
			}
			delete(ap.reachCache, oldest)
		}
	}
	ap.reachCache[raw] = reachEntry{ok: ok, at: time.Now()}
	return ok
}

func dialable(ctx context.Context, raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return false
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	d := net.Dialer{Timeout: 300 * time.Millisecond}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// checksProviderKeys is true for drivers whose workers call providers through
// this plane's LLM proxy. Other hyperscaler drivers hold their own credentials, so
// a missing key here says nothing about them.
func (ap *AgentPlane) checksProviderKeys() bool {
	switch ap.driver.Name() {
	case "local-process", "local-docker", "gke-gvisor":
		return true
	case "gcp-vertex-agent-engine":
		// These workers use this plane's proxy, unless the operator pointed the
		// driver at an endpoint of their own.
		return ap.workerProxyURL != ""
	}
	return false
}

// isOperatorBoundCloudDriver reports whether the embedded driver authenticates
// directly with the operator's cloud credentials (without routing model calls
// through this plane's per-tenant LLM proxy).
func (ap *AgentPlane) isOperatorBoundCloudDriver() bool {
	switch ap.driver.Name() {
	case "aws-bedrock-agentcore", "azure-ai-foundry":
		return true
	case "gcp-vertex-agent-engine":
		return ap.workerProxyURL == ""
	}
	return false
}

func (ap *AgentPlane) preflight(ctx context.Context, agent spec.AgentSpec) error {
	if !ap.checksProviderKeys() {
		if ap.isOperatorBoundCloudDriver() && !isDefaultTenantCtx(ctx) {
			return fmt.Errorf("the embedded %s driver uses operator cloud credentials and cannot run non-default workspace agents; connect a BYOC or tenant cloud cluster under Fleet", ap.driver.Name())
		}
		return nil
	}
	info, ok := ProviderForHarness(agent.Runtime.Harness)
	if !ok {
		return nil
	}
	// Disabled provider governance always wins, even for Vertex ADC.
	if ap.providerDisabled(ctx, info.Provider) {
		t := ap.resolveLLMTargets(ctx, agent)[info.Provider]
		return &ProviderNotConfiguredError{Harness: agent.Runtime.Harness, Info: info, BaseURL: t.BaseURL, Disabled: true}
	}
	// Antigravity SDK in Vertex Standard Mode authenticates via GCP Service Account / ADC
	// (GOOGLE_APPLICATION_CREDENTIALS or GKE Workload Identity) rather than a Gemini API key.
	// Require explicit operator opt-in (YAAF_ALLOW_VERTEX_ADC=1) and restrict to the operator
	// (default) tenant so multi-tenant workspaces cannot consume ambient host ADC credentials.
	if isDefaultTenantCtx(ctx) && agent.Runtime.Harness == spec.HarnessAntigravitySDK && usesVertexADC(agent) && envTrue("YAAF_ALLOW_VERTEX_ADC") {
		return nil
	}
	// Express Mode: the worker calls Vertex AI with the operator's VERTEX_API_KEY (default tenant only).
	if isDefaultTenantCtx(ctx) && agent.Runtime.Harness == spec.HarnessAntigravitySDK && usesVertexExpress(agent) && ap.vertexModelEnv(ctx, agent)["VERTEX_API_KEY"] != "" {
		return nil
	}
	t := ap.resolveLLMTargets(ctx, agent)[info.Provider]
	if ap.endpointReady(ctx, info.Provider, t.BaseURL, t.APIKey) {
		return nil
	}
	return &ProviderNotConfiguredError{Harness: agent.Runtime.Harness, Info: info, BaseURL: t.BaseURL, Disabled: false}
}

// runDemo answers with scripted text, with no worker or model, so a new user
// can see threads, traces and the chat UI working before adding a key.
func runDemo(ctx context.Context, runID, threadID string, agent spec.AgentSpec, prompt string, handoff *protocol.HandoffContext, onEvent func(protocol.CanonicalEvent)) error {
	if onEvent == nil {
		onEvent = func(protocol.CanonicalEvent) {}
	}
	emit := func(typ string, payload map[string]any) {
		onEvent(protocol.CanonicalEvent{
			Type:      typ,
			RunID:     runID,
			ThreadID:  threadID,
			AgentID:   agent.Metadata.ID,
			Harness:   spec.HarnessDemo,
			Model:     agent.Runtime.Model,
			Timestamp: time.Now().UTC(),
			Payload:   payload,
		})
	}

	turns := 0
	if handoff != nil {
		for _, m := range handoff.Messages {
			if m.Role == "user" {
				turns++
			}
		}
	}

	callID := "demo_" + runID
	emit(protocol.EventToolCallStarted, map[string]any{
		"callId":   callID,
		"toolName": "demo:echo",
		"args":     map[string]any{"text": prompt},
	})
	emit(protocol.EventToolCallResult, map[string]any{
		"callId":   callID,
		"toolName": "demo:echo",
		"output":   prompt,
		"isError":  false,
	})

	name := agent.Metadata.Name
	if name == "" {
		name = "this agent"
	}
	reply := fmt.Sprintf("Hi, I'm %s, running on yaaf's demo harness. It needs no model or API key, so these replies are scripted.\n\n", name) +
		fmt.Sprintf("You said: \"%s\"\n\n", strings.TrimSpace(prompt))
	switch {
	case turns == 1:
		reply += "This thread already has 1 earlier message from you, and yaaf keeps it when you switch harness.\n\n"
	case turns > 1:
		reply += fmt.Sprintf("This thread already has %d earlier messages from you, and yaaf keeps them when you switch harness.\n\n", turns)
	}
	reply += "To get real answers, add a model key under Integrations > Model providers, then change the harness on the Build tab. The thread, its trace and your embed code stay the same."

	words := strings.SplitAfter(reply, " ")
	for _, w := range words {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(15 * time.Millisecond):
		}
		emit(protocol.EventMessageDelta, map[string]any{"delta": w})
	}
	emit(protocol.EventUsageMetrics, map[string]any{"inputTokens": 0, "outputTokens": 0, "harness": spec.HarnessDemo, "model": agent.Runtime.Model})
	emit(protocol.EventMessageCompleted, map[string]any{"text": reply})
	emit(protocol.EventRunCompleted, map[string]any{"finalText": reply})
	return nil
}
