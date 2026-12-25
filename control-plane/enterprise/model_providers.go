package enterprise

import (
	"fmt"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/spec"
)

const StateModelProvider = "model_provider"

// ModelProviderConfig holds workspace-level configuration for a model provider.
// Raw API keys are NEVER stored here; they live encrypted in the Control Plane Vault
// under SecretRef ("__llm:<provider>") and are decrypted only inside the Go LLM Proxy.
type ModelProviderConfig struct {
	Provider      string     `json:"provider"` // anthropic | openai | pi | google
	DisplayName   string     `json:"displayName"`
	Harness       string     `json:"harness"`
	Enabled       bool       `json:"enabled"`
	BaseURL       string     `json:"baseUrl,omitempty"`
	DefaultModel  string     `json:"defaultModel,omitempty"`
	SecretRef     string     `json:"secretRef,omitempty"`
	HasAPIKey     bool       `json:"hasApiKey"`
	KeyPrefix     string     `json:"keyPrefix,omitempty"`
	Source        string     `json:"source,omitempty"` // vault | env | unconfigured
	LastCheckedAt *time.Time `json:"lastCheckedAt,omitempty"`
	LastStatus    string     `json:"lastStatus,omitempty"` // healthy | error | untested
	LastError     string     `json:"lastError,omitempty"`
	LastLatencyMs int64      `json:"lastLatencyMs,omitempty"`
	UpdatedAt     time.Time  `json:"updatedAt"`
}

var modelProviderOrder = []string{"anthropic", "openai", "pi", "google"}

// DefaultModelProviderBaseURL returns the built-in base URL of a provider, or
// "" for an unknown one.
func DefaultModelProviderBaseURL(provider string) string {
	if c, ok := defaultModelProviders()[provider]; ok {
		return c.BaseURL
	}
	return ""
}

func defaultModelProviders() map[string]*ModelProviderConfig {
	now := time.Now().UTC()
	return map[string]*ModelProviderConfig{
		"anthropic": {
			Provider:     "anthropic",
			DisplayName:  "Anthropic (Claude)",
			Harness:      spec.HarnessClaudeAgentSDK,
			Enabled:      true,
			BaseURL:      "https://api.anthropic.com",
			DefaultModel: "claude-sonnet-5-5",
			SecretRef:    "__llm:anthropic",
			LastStatus:   "untested",
			UpdatedAt:    now,
		},
		"openai": {
			Provider:     "openai",
			DisplayName:  "OpenAI",
			Harness:      spec.HarnessOpenAIAgents,
			Enabled:      true,
			BaseURL:      "https://api.openai.com/v1",
			DefaultModel: "gpt-6.2-sol",
			SecretRef:    "__llm:openai",
			LastStatus:   "untested",
			UpdatedAt:    now,
		},
		"pi": {
			Provider:     "pi",
			DisplayName:  "OSS / OpenAI-Compatible (Pi)",
			Harness:      spec.HarnessPi,
			Enabled:      true,
			BaseURL:      "http://127.0.0.1:11434/v1",
			DefaultModel: "qwen2.5-coder:32b",
			SecretRef:    "__llm:pi",
			LastStatus:   "untested",
			UpdatedAt:    now,
		},
		"google": {
			Provider:     "google",
			DisplayName:  "Google Gemini",
			Harness:      spec.HarnessAntigravitySDK,
			Enabled:      true,
			BaseURL:      "https://generativelanguage.googleapis.com/v1beta/openai",
			DefaultModel: "gemini-4-neon",
			SecretRef:    "__llm:google",
			LastStatus:   "untested",
			UpdatedAt:    now,
		},
	}
}

func (g *Governance) initModelProviders() {
	g.modelProviders = defaultModelProviders()
	g.tenantModelProviders = make(map[string]map[string]*ModelProviderConfig)
}

// ModelProviderSecretRef returns the Vault secret name for a tenant's model provider key.
// The default workspace keeps "__llm:<provider>" for backwards compatibility.
func ModelProviderSecretRef(tenantID, provider string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	t := strings.TrimSpace(tenantID)
	if t == "" || t == "default" {
		return "__llm:" + p
	}
	return "__llm:" + t + ":" + p
}

func modelProviderStateKey(tenantID, provider string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	t := strings.TrimSpace(tenantID)
	if t == "" || t == "default" {
		return p
	}
	return t + ":" + p
}

func defaultModelProvidersForTenant(tenantID string) map[string]*ModelProviderConfig {
	defs := defaultModelProviders()
	for p, rec := range defs {
		rec.SecretRef = ModelProviderSecretRef(tenantID, p)
	}
	return defs
}

func ValidModelProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "anthropic", "openai", "pi", "google":
		return true
	default:
		return false
	}
}

// MaskAPIKey returns a safe preview (e.g. "sk-ant-…9f2a") without leaking the secret.
func MaskAPIKey(key string) string {
	k := strings.TrimSpace(key)
	if len(k) == 0 {
		return ""
	}
	if len(k) <= 10 {
		return "••••"
	}
	return k[:6] + "…" + k[len(k)-4:]
}

func (g *Governance) ListModelProviders() []ModelProviderConfig {
	return g.ListModelProvidersForTenant("default")
}

func (g *Governance) ListModelProvidersForTenant(tenantID string) []ModelProviderConfig {
	g.refresh()
	t := strings.TrimSpace(tenantID)
	if t == "" {
		t = "default"
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	var m map[string]*ModelProviderConfig
	if t == "default" {
		m = g.modelProviders
	} else {
		m = g.tenantModelProviders[t]
	}
	defs := defaultModelProvidersForTenant(t)
	out := make([]ModelProviderConfig, 0, len(modelProviderOrder))
	for _, key := range modelProviderOrder {
		if m != nil {
			if rec, ok := m[key]; ok {
				cp := *rec
				cp.SecretRef = ModelProviderSecretRef(t, key)
				out = append(out, cp)
				continue
			}
		}
		if def, ok := defs[key]; ok {
			out = append(out, *def)
		}
	}
	return out
}

func (g *Governance) GetModelProvider(provider string) (ModelProviderConfig, bool) {
	return g.GetModelProviderForTenant("default", provider)
}

func (g *Governance) GetModelProviderForTenant(tenantID, provider string) (ModelProviderConfig, bool) {
	g.refresh()
	p := strings.ToLower(strings.TrimSpace(provider))
	if !ValidModelProvider(p) {
		return ModelProviderConfig{}, false
	}
	t := strings.TrimSpace(tenantID)
	if t == "" {
		t = "default"
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if t == "default" {
		if rec, ok := g.modelProviders[p]; ok {
			cp := *rec
			cp.SecretRef = ModelProviderSecretRef(t, p)
			return cp, true
		}
	} else if m := g.tenantModelProviders[t]; m != nil {
		if rec, ok := m[p]; ok {
			cp := *rec
			cp.SecretRef = ModelProviderSecretRef(t, p)
			return cp, true
		}
	}
	if def, ok := defaultModelProvidersForTenant(t)[p]; ok {
		return *def, true
	}
	return ModelProviderConfig{}, false
}

func (g *Governance) UpdateModelProvider(provider string, patch func(*ModelProviderConfig)) (ModelProviderConfig, error) {
	return g.UpdateModelProviderForTenant("default", provider, patch)
}

func (g *Governance) UpdateModelProviderForTenant(tenantID, provider string, patch func(*ModelProviderConfig)) (ModelProviderConfig, error) {
	p := strings.ToLower(strings.TrimSpace(provider))
	if !ValidModelProvider(p) {
		return ModelProviderConfig{}, fmt.Errorf("unsupported model provider %q", provider)
	}
	t := strings.TrimSpace(tenantID)
	if t == "" {
		t = "default"
	}
	g.mu.Lock()
	var m map[string]*ModelProviderConfig
	if t == "default" {
		if g.modelProviders == nil {
			g.modelProviders = defaultModelProviders()
		}
		m = g.modelProviders
	} else {
		if g.tenantModelProviders == nil {
			g.tenantModelProviders = make(map[string]map[string]*ModelProviderConfig)
		}
		if g.tenantModelProviders[t] == nil {
			g.tenantModelProviders[t] = defaultModelProvidersForTenant(t)
		}
		m = g.tenantModelProviders[t]
	}
	rec, ok := m[p]
	if !ok {
		def := defaultModelProvidersForTenant(t)[p]
		rec = def
		m[p] = rec
	}
	patch(rec)
	rec.Provider = p
	rec.SecretRef = ModelProviderSecretRef(t, p)
	rec.UpdatedAt = time.Now().UTC()
	cp := *rec
	g.mu.Unlock()

	g.persistState(StateModelProvider, modelProviderStateKey(t, p), cp)
	return cp, nil
}
