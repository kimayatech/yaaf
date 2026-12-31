package server

import (
	"encoding/json"
	"html"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

// workspaceConnection is the workspace's own account at one OAuth provider: the one an
// admin connected for everyone, which tool servers with auth type workspace-oauth use.
type workspaceConnection struct {
	Provider    string     `json:"provider"`
	Connected   bool       `json:"connected"`
	ConnectedAt *time.Time `json:"connectedAt,omitempty"`
	Scopes      []string   `json:"scopes,omitempty"`
	// ProviderRemoved is true for a connection whose OAuth app was deleted since.
	ProviderRemoved bool `json:"providerRemoved,omitempty"`
}

// handleConnections serves GET /v1/connections: every OAuth provider the workspace can
// use, and whether the workspace has connected an account there.
func (s *Server) handleConnections(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	ws := s.ownTenant(p)
	providers, err := s.Vault.ListProvidersFor(ws)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "listing OAuth providers: "+err.Error())
		return
	}
	connected := map[string]workspaceConnection{}
	for _, c := range s.Vault.ListSignedInConnections(mcpproxy.WorkspaceConnection(ws)) {
		at := c.ConnectedAt
		connected[c.Provider] = workspaceConnection{Provider: c.Provider, Connected: true, ConnectedAt: &at, Scopes: c.Scopes}
	}
	out := make([]workspaceConnection, 0, len(providers))
	for _, prov := range providers {
		if c, ok := connected[prov.Name]; ok {
			out = append(out, c)
			delete(connected, prov.Name)
		} else {
			out = append(out, workspaceConnection{Provider: prov.Name})
		}
	}
	// A connection from a shared OAuth app outlives the app until its token runs out, and one
	// from the workspace's own app until its next use. It is listed, so that
	// an admin can still see and remove it.
	for _, c := range connected {
		c.ProviderRemoved = true
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	writeJSON(w, http.StatusOK, map[string]any{"connections": out})
}

// handleConnection serves POST /v1/connections/{provider}/connect, which starts the
// sign-in and returns the address to open, and DELETE /v1/connections/{provider}. Both
// are for admins: the account acts for every agent of the workspace.
func (s *Server) handleConnection(w http.ResponseWriter, r *http.Request) {
	parts, valid := pathParts(r, "/v1/connections/")
	if !valid || len(parts) == 0 || len(parts) > 2 {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	provider := parts[0]
	switch {
	case len(parts) == 2 && parts[1] == "connect" && r.Method == http.MethodPost:
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		var body struct {
			Scopes []string `json:"scopes"`
		}
		if r.ContentLength != 0 {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		ws := s.ownTenant(p)
		// The wait that BeginConnectAuth offers is for a run. Studio asks the list again.
		connectURL, _, err := s.Vault.BeginConnectAuth(r.Context(), "", mcpproxy.WorkspaceConnection(ws), provider, body.Scopes)
		if err != nil {
			status := http.StatusInternalServerError
			if strings.Contains(err.Error(), "is not registered") {
				status = http.StatusNotFound
			}
			writeErr(w, status, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "workspace_connection.started", provider, nil)
		writeJSON(w, http.StatusOK, map[string]any{"connectUrl": connectURL})
	case len(parts) == 1 && r.Method == http.MethodDelete:
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		if err := s.Vault.DeleteConnection(mcpproxy.WorkspaceConnection(s.ownTenant(p)), provider); err != nil {
			// It may still be connected, so don't say otherwise.
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "workspace_connection.removed", provider, nil)
		writeJSON(w, http.StatusOK, map[string]any{"status": "disconnected"})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// agentUsesWorkspaceAccount reports whether any version of an agent, as its workspace's
// catalog lets it run, has a tool server that signs in with the workspace's own account at
// provider. Connected clusters get the account's token only for such agents.
func (s *Server) agentUsesWorkspaceAccount(agentID, provider string) bool {
	agent, ok := s.Store.GetAgent(agentID)
	if !ok {
		return false
	}
	for _, version := range agent.Versions {
		for _, srv := range s.applyWorkspaceGovernanceForTenant(runTenant(version), agentID, version).Tools.MCPServers {
			if srv.Auth.Type == "workspace-oauth" && srv.Auth.Provider == provider && srv.ID != "" {
				return true
			}
		}
	}
	return false
}

// connectedPage is what the person sees after the provider sent them back.
func connectedPage(provider, scopedUser string) string {
	who := "You can return to the chat. Your agent has resumed."
	if mcpproxy.IsWorkspaceConnection(scopedUser) {
		who = "The workspace's agents can use this account now. You can close this window."
	} else if _, _, endUserID, ok := mcpproxy.SplitScopedEndUser(scopedUser); ok {
		who = "Account linked for <code>" + html.EscapeString(endUserID) + "</code>. " + who
	}
	return `<!doctype html>
<html>
<head><title>Connected to ` + html.EscapeString(provider) + `</title></head>
<body data-provider="` + html.EscapeString(provider) + `" style="font-family: system-ui, sans-serif; padding: 2rem; text-align: center;">
  <h2>Connected ` + html.EscapeString(provider) + `</h2>
  <p>` + who + `</p>
  <script>
    if (window.opener) {
      window.opener.postMessage({ type: 'yaaf:oauth_complete', provider: document.body.dataset.provider }, '*');
      setTimeout(() => window.close(), 300);
    }
  </script>
</body>
</html>`
}
