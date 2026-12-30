package server

import (
	"net/http"
	"slices"
	"strings"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/models"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/spec"
)

// HarnessCatalogEntry is one harness as Studio and clients offer it: its
// models, its default, and whether runs on it can work right now.
type HarnessCatalogEntry struct {
	Harness      string   `json:"harness"`
	Label        string   `json:"label"`
	Provider     string   `json:"provider,omitempty"`
	ProviderName string   `json:"providerName,omitempty"`
	Models       []string `json:"models"`
	DefaultModel string   `json:"defaultModel"`
	// Ready is true when a run can start: the provider has a key or a local
	// endpoint, or the harness needs no provider (demo).
	Ready bool `json:"ready"`
	// Keyless marks harnesses that never need a key.
	Keyless bool `json:"keyless,omitempty"`
}

// harnessLabels are the harnesses in the order they are offered. Their models are in
// control-plane/models/catalog.json. Any id the provider accepts also works; those are
// the suggestions.
var harnessLabels = []struct{ harness, label string }{
	{spec.HarnessClaudeAgentSDK, "Claude Agent SDK"},
	{spec.HarnessOpenAIAgents, "OpenAI Agents SDK"},
	{spec.HarnessPi, "Pi (OSS models)"},
	{spec.HarnessAntigravitySDK, "Antigravity SDK (Gemini)"},
	{spec.HarnessGoogleADK, "Gemini on yaaf's loop"},
	{spec.HarnessDemo, "Demo (no API key)"},
}

// HarnessCatalog lists every harness with its models and readiness for the default tenant.
func (s *Server) HarnessCatalog(r *http.Request) []HarnessCatalogEntry {
	return s.HarnessCatalogForTenant(r, defaultTenant)
}

// HarnessCatalogForTenant lists every harness with its models and readiness for tenantID.
func (s *Server) HarnessCatalogForTenant(r *http.Request, tenantID string) []HarnessCatalogEntry {
	out := make([]HarnessCatalogEntry, 0, len(harnessLabels))
	suggested := models.Current().Models
	served := s.servedModels(r.Context(), tenantID)
	for _, c := range harnessLabels {
		e := HarnessCatalogEntry{
			Harness:      c.harness,
			Label:        c.label,
			Models:       slices.Clone(suggested[c.harness]),
			DefaultModel: suggested[c.harness][0],
		}
		info, needsProvider := dataplane.ProviderForHarness(c.harness)
		if !needsProvider {
			e.Ready = true
			e.Keyless = true
			out = append(out, e)
			continue
		}
		e.Provider = info.Provider
		e.ProviderName = info.DisplayName
		if rec, ok := s.Governance.GetModelProviderForTenant(tenantID, info.Provider); ok && rec.Harness == c.harness {
			e.Models = addServed(e.Models, served[info.Provider])
			if dm := strings.TrimSpace(rec.DefaultModel); dm != "" {
				e.DefaultModel = dm
				if !contains(e.Models, dm) {
					e.Models = append([]string{dm}, e.Models...)
				}
			}
		}
		e.Ready = s.providerReadyForTenant(r, tenantID, info.Provider)
		out = append(out, e)
	}
	return out
}

func (s *Server) providerReady(r *http.Request, provider string) bool {
	return s.providerReadyForTenant(r, defaultTenant, provider)
}

func (s *Server) providerReadyForTenant(r *http.Request, tenantID, provider string) bool {
	if s.DataPlane != nil {
		return s.DataPlane.ProviderConfigured(dataplane.WithTenant(r.Context(), tenantID), provider)
	}
	// No embedded plane: runs go to fleet clusters, which bring their own
	// credentials. Report what this control plane knows: a disabled provider
	// is never ready, and a saved key counts only if the vault still has it.
	rec, ok := s.Governance.GetModelProviderForTenant(tenantID, provider)
	if !ok || !rec.Enabled {
		return false
	}
	if rec.HasAPIKey {
		found := false
		if s.Vault != nil {
			_, found, _ = s.Vault.GetWorkspaceSecret(r.Context(), enterprise.ModelProviderSecretRef(tenantID, provider))
		}
		rec.HasAPIKey = found
	}
	return enrichProviderSourceForTenant(tenantID, rec).Source != "unconfigured"
}

// handleModels serves GET /v1/models.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"harnesses": s.HarnessCatalogForTenant(r, s.ownTenant(p))})
}

// runFailureHint turns a raw failure into one next step for the person
// reading it in Studio or a chat widget.
func runFailureHint(harness, msg string) string {
	m := strings.ToLower(msg)
	info, hasProvider := dataplane.ProviderForHarness(harness)
	switch {
	case strings.Contains(m, "no api key is configured") || strings.Contains(m, "no reachable model endpoint"):
		return "" // the message already says what to do
	case hasProvider && (strings.Contains(m, "401") || strings.Contains(m, "authentication") ||
		strings.Contains(m, "invalid x-api-key") || strings.Contains(m, "invalid_api_key") || strings.Contains(m, "api key")):
		return "The " + info.DisplayName + " API rejected the key. Check it under Integrations > Model providers."
	case strings.Contains(m, "root/sudo"):
		return "The Claude worker cannot skip permission prompts as root. Run the control plane as a non-root user."
	case strings.Contains(m, "deadline exceeded") || strings.Contains(m, "signal: killed"):
		return "The run hit the sandbox time limit. Raise Budgets > Sandbox timeout on the Build tab."
	}
	return ""
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
