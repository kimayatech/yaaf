package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/runtime/dataplane"
)

// ResolveModelProvider implements dataplane.ModelProviderResolver.
// Decrypted API keys stay strictly inside Go Control/Data Plane memory and are injected
// exclusively by the Zero-Secret LLM Proxy at the sandbox boundary.
func (s *Server) ResolveModelProvider(ctx context.Context, provider string) (string, string, bool) {
	tenant := dataplane.TenantFromContext(ctx)
	if tenant == "" {
		tenant = defaultTenant
	}
	rec, ok := s.Governance.GetModelProviderForTenant(tenant, provider)
	if !ok || !rec.Enabled {
		return "", "", false
	}
	var key string
	if rec.HasAPIKey && s.Vault != nil {
		if val, found, err := s.Vault.GetWorkspaceSecret(ctx, enterprise.ModelProviderSecretRef(tenant, rec.Provider)); err == nil && found {
			key = val
		}
	}
	// Only override defaults when a Vault key was configured or a non-default custom baseURL was set.
	if key == "" && !hasCustomBaseURL(rec.Provider, rec.BaseURL) {
		return "", "", false
	}
	return rec.BaseURL, key, true
}

// ProviderDisabled reports a provider an admin switched off in Studio (default tenant).
func (s *Server) ProviderDisabled(provider string) bool {
	return s.ProviderDisabledCtx(context.Background(), provider)
}

// ProviderDisabledCtx reports whether the active tenant switched off provider in Studio.
func (s *Server) ProviderDisabledCtx(ctx context.Context, provider string) bool {
	tenant := dataplane.TenantFromContext(ctx)
	if tenant == "" {
		tenant = defaultTenant
	}
	rec, ok := s.Governance.GetModelProviderForTenant(tenant, provider)
	return ok && !rec.Enabled
}

func hasCustomBaseURL(provider, baseURL string) bool {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if u == "" {
		return false
	}
	switch provider {
	case "anthropic":
		return u != "https://api.anthropic.com"
	case "openai":
		return u != "https://api.openai.com/v1"
	case "pi":
		return u != "http://127.0.0.1:11434/v1"
	case "google":
		return u != "https://generativelanguage.googleapis.com/v1beta/openai"
	default:
		return true
	}
}

// hostEnvBaseURL is the endpoint the host's env key belongs to: the
// provider's *_BASE_URL environment variable, or its built-in default.
func hostEnvBaseURL(provider string) string {
	envVar := map[string]string{
		"anthropic": "ANTHROPIC_BASE_URL",
		"openai":    "OPENAI_BASE_URL",
		"pi":        "PI_BASE_URL",
		"google":    "GOOGLE_ADK_BASE_URL",
	}[provider]
	if v := strings.TrimSpace(os.Getenv(envVar)); envVar != "" && v != "" {
		return v
	}
	return enterprise.DefaultModelProviderBaseURL(provider)
}

// hostEnvKeyAllowed reports whether the host's env key may be sent to
// baseURL: only when baseURL is the env endpoint itself, as the data plane
// decides for runs.
func hostEnvKeyAllowed(provider, baseURL string) bool {
	want := strings.TrimRight(hostEnvBaseURL(provider), "/")
	got := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	return want != "" && (got == "" || got == want)
}

func envHasProviderKey(provider string) bool {
	switch provider {
	case "anthropic":
		return os.Getenv("ANTHROPIC_API_KEY") != ""
	case "openai":
		return os.Getenv("OPENAI_API_KEY") != ""
	case "pi":
		return os.Getenv("PI_API_KEY") != "" || os.Getenv("PI_BASE_URL") != ""
	case "google":
		return os.Getenv("GEMINI_API_KEY") != "" || os.Getenv("GOOGLE_API_KEY") != ""
	default:
		return false
	}
}

func enrichProviderSource(rec enterprise.ModelProviderConfig) enterprise.ModelProviderConfig {
	return enrichProviderSourceForTenant(defaultTenant, rec)
}

func enrichProviderSourceForTenant(tenant string, rec enterprise.ModelProviderConfig) enterprise.ModelProviderConfig {
	useHostEnv := tenant == "" || tenant == defaultTenant
	switch {
	case rec.HasAPIKey:
		rec.Source = "vault"
	case useHostEnv && envHasProviderKey(rec.Provider):
		rec.Source = "env"
	case hasCustomBaseURL(rec.Provider, rec.BaseURL):
		rec.Source = "vault"
	default:
		rec.Source = "unconfigured"
	}
	return rec
}

// handleModelProviders serves GET /v1/model-providers.
func (s *Server) handleModelProviders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	tenant := s.ownTenant(p)
	raw := s.Governance.ListModelProvidersForTenant(tenant)
	out := make([]enterprise.ModelProviderConfig, 0, len(raw))
	for _, rec := range raw {
		if rec.HasAPIKey && s.Vault != nil {
			if _, found, _ := s.Vault.GetWorkspaceSecret(r.Context(), enterprise.ModelProviderSecretRef(tenant, rec.Provider)); !found {
				rec.LastStatus = "error"
				rec.LastError = "The saved key is missing from the vault. Save the key again."
			}
		}
		out = append(out, enrichProviderSourceForTenant(tenant, rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"providers":       out,
		"zeroSecretProxy": s.DataPlane != nil && s.DataPlane.LLMProxyURL() != "",
	})
}

// handleModelProviderByID serves:
//   - PUT  /v1/model-providers/{provider}       (admin) — save BYOK key (encrypted in Vault) & endpoint
//   - POST /v1/model-providers/{provider}/test  (developer+) — test connectivity & list models
func (s *Server) handleModelProviderByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/model-providers/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeErr(w, http.StatusNotFound, "provider required")
		return
	}
	provider := strings.ToLower(strings.TrimSpace(parts[0]))
	if !enterprise.ValidModelProvider(provider) {
		writeErr(w, http.StatusNotFound, "unknown model provider: "+provider)
		return
	}

	if len(parts) == 2 && parts[1] == "test" && r.Method == http.MethodPost {
		p, ok := s.authorize(w, r, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		tenant := s.ownTenant(p)
		var req struct {
			BaseURL string `json:"baseUrl,omitempty"`
			APIKey  string `json:"apiKey,omitempty"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		existing, _ := s.Governance.GetModelProviderForTenant(tenant, provider)
		baseURL := strings.TrimSpace(req.BaseURL)
		if baseURL == "" {
			baseURL = existing.BaseURL
		}
		// A stored or host key only ever goes to the stored endpoint. Testing
		// another URL needs the caller's own key, so nobody can send the
		// workspace key to a host they control.
		override := strings.TrimRight(baseURL, "/") != strings.TrimRight(existing.BaseURL, "/")
		apiKey := strings.TrimSpace(req.APIKey)
		if override && apiKey == "" {
			writeErr(w, http.StatusBadRequest, "testing a different baseUrl requires apiKey; stored keys are only sent to the saved endpoint")
			return
		}
		if apiKey == "" && existing.HasAPIKey && s.Vault != nil {
			if val, found, err := s.Vault.GetWorkspaceSecret(r.Context(), enterprise.ModelProviderSecretRef(tenant, provider)); err == nil && found {
				apiKey = val
			}
		}
		if apiKey == "" && tenant == defaultTenant && hostEnvKeyAllowed(provider, baseURL) {
			// Fall back to the host env key only for the operator workspace
			// and only for the endpoint it belongs to.
			switch provider {
			case "anthropic":
				apiKey = os.Getenv("ANTHROPIC_API_KEY")
			case "openai":
				apiKey = os.Getenv("OPENAI_API_KEY")
			case "pi":
				apiKey = os.Getenv("PI_API_KEY")
			case "google":
				apiKey = os.Getenv("GEMINI_API_KEY")
				if apiKey == "" {
					apiKey = os.Getenv("GOOGLE_API_KEY")
				}
			}
		}

		// Only the operator's built-in default (Pi's local endpoint, say) may
		// be a loopback address without AllowPrivateProbes.
		builtIn := enterprise.DefaultModelProviderBaseURL(provider)
		isBuiltIn := s.isOperator(p) && builtIn != "" && strings.TrimRight(baseURL, "/") == strings.TrimRight(builtIn, "/")
		models, latencyMs, probeErr := probeModelProvider(r.Context(), s.probeClient(isBuiltIn), provider, baseURL, apiKey)
		now := time.Now().UTC()
		errMsg := ""
		status := "healthy"
		if probeErr != nil {
			errMsg = probeErr.Error()
			status = "error"
		}
		updated := existing
		if !override && strings.TrimSpace(req.APIKey) == "" {
			// Only a test of the saved configuration updates its status.
			updated, _ = s.Governance.UpdateModelProviderForTenant(tenant, provider, func(c *enterprise.ModelProviderConfig) {
				c.LastCheckedAt = &now
				c.LastLatencyMs = latencyMs
				c.LastStatus = status
				c.LastError = errMsg
			})
		}
		s.Governance.RecordAudit(p, "model_provider.tested", provider, map[string]any{
			"status":    status,
			"latencyMs": latencyMs,
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        probeErr == nil,
			"error":     errMsg,
			"latencyMs": latencyMs,
			"models":    models,
			"provider":  enrichProviderSourceForTenant(tenant, updated),
		})
		return
	}

	if len(parts) != 1 || (r.Method != http.MethodPut && r.Method != http.MethodPatch) {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	tenant := s.ownTenant(p)
	var req struct {
		Enabled      *bool  `json:"enabled"`
		BaseURL      string `json:"baseUrl"`
		DefaultModel string `json:"defaultModel"`
		APIKey       string `json:"apiKey"`      // write-only; empty keeps existing key
		ClearAPIKey  bool   `json:"clearApiKey"` // removes stored Vault key
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.BaseURL) != "" {
		if err := validateTenantEndpointURL(req.BaseURL, false, s.isOperator(p) || s.AllowPrivateProbes); err != nil {
			writeErr(w, http.StatusBadRequest, "baseUrl: "+err.Error())
			return
		}
	}

	secretRef := enterprise.ModelProviderSecretRef(tenant, provider)
	var storedKeyPrefix string
	storedNewKey := false
	if req.ClearAPIKey && s.Vault != nil {
		s.Vault.DeleteWorkspaceSecret(secretRef)
	} else if strings.TrimSpace(req.APIKey) != "" {
		if s.Vault == nil {
			writeErr(w, http.StatusInternalServerError, "vault not configured")
			return
		}
		if err := s.Vault.StoreWorkspaceSecret(secretRef, strings.TrimSpace(req.APIKey), "Model provider API key for "+provider); err != nil {
			writeErr(w, http.StatusInternalServerError, "encrypt api key: "+err.Error())
			return
		}
		storedKeyPrefix = enterprise.MaskAPIKey(req.APIKey)
		storedNewKey = true
	}

	updated, err := s.Governance.UpdateModelProviderForTenant(tenant, provider, func(c *enterprise.ModelProviderConfig) {
		if req.Enabled != nil {
			c.Enabled = *req.Enabled
		}
		if strings.TrimSpace(req.BaseURL) != "" {
			c.BaseURL = strings.TrimSpace(req.BaseURL)
		}
		if strings.TrimSpace(req.DefaultModel) != "" {
			c.DefaultModel = strings.TrimSpace(req.DefaultModel)
		}
		if req.ClearAPIKey {
			c.HasAPIKey = false
			c.KeyPrefix = ""
		} else if storedNewKey {
			c.HasAPIKey = true
			c.KeyPrefix = storedKeyPrefix
		}
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	s.Governance.RecordAudit(p, "model_provider.updated", provider, map[string]any{
		"enabled":      updated.Enabled,
		"baseUrl":      updated.BaseURL,
		"defaultModel": updated.DefaultModel,
		"hasApiKey":    updated.HasAPIKey,
	})
	writeJSON(w, http.StatusOK, enrichProviderSourceForTenant(tenant, updated))
}

// probeModelProvider verifies upstream reachability & authentication against the provider's
// models endpoint (never logging or returning the API key).
func probeModelProvider(ctx context.Context, client *http.Client, provider, baseURL, apiKey string) ([]string, int64, error) {
	started := time.Now()
	if strings.TrimSpace(baseURL) == "" {
		return nil, 0, fmt.Errorf("baseUrl is required")
	}
	// The probe path is appended to the base, so the base must be a plain
	// URL: a fragment or query would cut the appended path off.
	u, err := parseProbeURL(baseURL, true)
	if err != nil {
		return nil, 0, fmt.Errorf("baseUrl: %w", err)
	}
	base := strings.TrimRight(u.String(), "/")

	probeURL := base + "/models"
	if provider == "anthropic" {
		if strings.HasSuffix(base, "/v1") {
			probeURL = base + "/models"
		} else {
			probeURL = base + "/v1/models"
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	switch provider {
	case "anthropic":
		if apiKey != "" {
			req.Header.Set("x-api-key", apiKey)
		}
		req.Header.Set("anthropic-version", "2023-06-01")
	case "google":
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("x-goog-api-key", apiKey)
		}
	default:
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
	}

	resp, err := client.Do(req)
	lat := time.Since(started).Milliseconds()
	if err != nil {
		return nil, lat, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, lat, fmt.Errorf("authentication failed (HTTP %d): check your API key", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Not echoing the body keeps this from reading arbitrary URLs.
		return nil, lat, fmt.Errorf("provider answered HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"models"`
	}
	var models []string
	if json.Unmarshal(raw, &parsed) == nil {
		for _, d := range parsed.Data {
			if d.ID != "" {
				models = append(models, d.ID)
			}
		}
		for _, m := range parsed.Models {
			if m.ID != "" {
				models = append(models, m.ID)
			} else if m.Name != "" {
				models = append(models, m.Name)
			}
		}
	}
	if len(models) > 25 {
		models = models[:25]
	}
	if models == nil {
		models = []string{}
	}
	return models, lat, nil
}
