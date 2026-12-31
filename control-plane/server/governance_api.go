package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

// handleMCPServers serves GET/POST /v1/mcp-servers.
func (s *Server) handleMCPServers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		p, ok := s.authorize(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"servers": s.Governance.ListMCPServersForTenant(s.ownTenant(p))})

	case http.MethodPost:
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		tenant := s.ownTenant(p)
		var req struct {
			Name            string           `json:"name"`
			Description     string           `json:"description,omitempty"`
			URL             string           `json:"url"`
			Transport       string           `json:"transport,omitempty"`
			Auth            spec.MCPAuthSpec `json:"auth"`
			Enabled         *bool            `json:"enabled,omitempty"`
			AccessMode      string           `json:"accessMode,omitempty"`
			AllowedAgentIDs []string         `json:"allowedAgentIds,omitempty"`
			Discover        bool             `json:"discover,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := validateTenantEndpointURL(req.URL, false, s.isOperator(p) || s.AllowPrivateProbes); err != nil {
			writeErr(w, http.StatusBadRequest, "url: "+err.Error())
			return
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		rec, err := s.Governance.UpsertMCPServerForTenant(tenant, enterprise.MCPServerRecord{
			Name:            req.Name,
			Description:     req.Description,
			URL:             req.URL,
			Transport:       req.Transport,
			Auth:            req.Auth,
			Enabled:         enabled,
			AccessMode:      req.AccessMode,
			AllowedAgentIDs: req.AllowedAgentIDs,
		})
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.Discover {
			tools, lat, derr := s.probeMCPServerForTenant(r.Context(), tenant, rec.URL, rec.Auth)
			errMsg := ""
			if derr != nil {
				errMsg = derr.Error()
			}
			if updated, ok := s.Governance.UpdateMCPDiscoveryForTenant(tenant, rec.ID, tools, lat, errMsg); ok {
				rec = updated
			}
		}
		s.Governance.RecordAudit(p, "mcp_server.created", rec.ID, map[string]any{
			"name":    rec.Name,
			"host":    appHost(rec.URL),
			"enabled": rec.Enabled,
		})
		writeJSON(w, http.StatusCreated, rec)

	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleMCPServerByID serves:
//   - POST /v1/mcp-servers/test
//   - GET /v1/mcp-servers/{id}
//   - PUT /v1/mcp-servers/{id}
//   - DELETE /v1/mcp-servers/{id}
//   - POST /v1/mcp-servers/{id}/discover
func (s *Server) handleMCPServerByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/mcp-servers/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeErr(w, http.StatusNotFound, "mcp server id required")
		return
	}

	if parts[0] == "test" && len(parts) == 1 && r.Method == http.MethodPost {
		caller, ok := s.authorize(w, r, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		var req struct {
			URL  string           `json:"url"`
			Auth spec.MCPAuthSpec `json:"auth"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.Auth.Type == "workspace-secret" {
			// Testing with a stored secret sends it to the given URL: only
			// admins, and never a platform credential.
			if spec.IsReservedSecretRef(req.Auth.SecretRef) {
				writeErr(w, http.StatusBadRequest, "secretRef is reserved")
				return
			}
			if !s.Governance.RequireRole(caller, enterprise.RoleAdmin) {
				writeErr(w, http.StatusForbidden, "only admins can test with a workspace secret")
				return
			}
		}
		if req.Auth.Type == "workspace-oauth" && !s.Governance.RequireRole(caller, enterprise.RoleAdmin) {
			// The same goes for the workspace's connected account.
			writeErr(w, http.StatusForbidden, "only admins can test with the workspace's connected account")
			return
		}
		tools, lat, err := s.probeMCPServerForTenant(r.Context(), s.ownTenant(caller), req.URL, req.Auth)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":        false,
				"error":     err.Error(),
				"latencyMs": lat,
				"tools":     []enterprise.DiscoveredMCPTool{},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"latencyMs": lat,
			"tools":     tools,
		})
		return
	}

	id := parts[0]

	if len(parts) == 2 && parts[1] == "discover" && r.Method == http.MethodPost {
		p, ok := s.authorize(w, r, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		tenant := s.ownTenant(p)
		rec, exists := s.Governance.GetMCPServerForTenant(tenant, id)
		if !exists {
			writeErr(w, http.StatusNotFound, "mcp server not found")
			return
		}
		tools, lat, derr := s.probeMCPServerForTenant(r.Context(), tenant, rec.URL, rec.Auth)
		errMsg := ""
		if derr != nil {
			errMsg = derr.Error()
		}
		updated, _ := s.Governance.UpdateMCPDiscoveryForTenant(tenant, id, tools, lat, errMsg)
		s.Governance.RecordAudit(p, "mcp_server.discovered", id, map[string]any{
			"status":    updated.LastStatus,
			"toolCount": len(updated.DiscoveredTools),
			"latencyMs": lat,
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"server":    updated,
			"ok":        derr == nil,
			"error":     errMsg,
			"latencyMs": lat,
			"tools":     updated.DiscoveredTools,
		})
		return
	}

	if len(parts) == 2 && parts[1] == "grant" && r.Method == http.MethodPost {
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		tenant := s.ownTenant(p)
		var req struct {
			AgentID string `json:"agentId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.AgentID) == "" {
			writeErr(w, http.StatusBadRequest, "agentId is required")
			return
		}
		updated, exists := s.Governance.GrantMCPServerAgentAccessForTenant(tenant, id, req.AgentID)
		if !exists {
			writeErr(w, http.StatusNotFound, "mcp server not found")
			return
		}
		s.Governance.RecordAudit(p, "mcp_server.agent_opted_in", id, map[string]any{
			"agentId": req.AgentID,
		})
		writeJSON(w, http.StatusOK, updated)
		return
	}

	if len(parts) != 1 {
		writeErr(w, http.StatusNotFound, "unknown mcp server route")
		return
	}

	switch r.Method {
	case http.MethodGet:
		p, ok := s.authorize(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		rec, ok := s.Governance.GetMCPServerForTenant(s.ownTenant(p), id)
		if !ok {
			writeErr(w, http.StatusNotFound, "mcp server not found")
			return
		}
		writeJSON(w, http.StatusOK, rec)

	case http.MethodPut:
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		tenant := s.ownTenant(p)
		existing, exists := s.Governance.GetMCPServerForTenant(tenant, id)
		if !exists {
			writeErr(w, http.StatusNotFound, "mcp server not found")
			return
		}
		var patch struct {
			Name            string            `json:"name"`
			Description     *string           `json:"description"`
			URL             string            `json:"url"`
			Transport       string            `json:"transport"`
			Auth            *spec.MCPAuthSpec `json:"auth"`
			Enabled         *bool             `json:"enabled"`
			AccessMode      string            `json:"accessMode"`
			AllowedAgentIDs *[]string         `json:"allowedAgentIds"`
		}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		next := existing
		if strings.TrimSpace(patch.Name) != "" {
			next.Name = patch.Name
		}
		if patch.Description != nil {
			next.Description = *patch.Description
		}
		if strings.TrimSpace(patch.URL) != "" {
			if err := validateTenantEndpointURL(patch.URL, false, s.isOperator(p) || s.AllowPrivateProbes); err != nil {
				writeErr(w, http.StatusBadRequest, "url: "+err.Error())
				return
			}
			next.URL = patch.URL
		}
		if strings.TrimSpace(patch.Transport) != "" {
			next.Transport = patch.Transport
		}
		if patch.Auth != nil && patch.Auth.Type != "" {
			next.Auth = *patch.Auth
		}
		if patch.Enabled != nil {
			next.Enabled = *patch.Enabled
		}
		if patch.AccessMode != "" {
			next.AccessMode = patch.AccessMode
		}
		if patch.AllowedAgentIDs != nil {
			next.AllowedAgentIDs = append([]string(nil), (*patch.AllowedAgentIDs)...)
		}
		updated, err := s.Governance.UpsertMCPServerForTenant(tenant, next)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "mcp_server.updated", id, map[string]any{
			"name":       updated.Name,
			"enabled":    updated.Enabled,
			"accessMode": updated.AccessMode,
		})
		writeJSON(w, http.StatusOK, updated)

	case http.MethodDelete:
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		if !s.Governance.DeleteMCPServerForTenant(s.ownTenant(p), id) {
			writeErr(w, http.StatusNotFound, "mcp server not found")
			return
		}
		s.Governance.RecordAudit(p, "mcp_server.deleted", id, nil)
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})

	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// probeMCPServer dials an external MCP Streamable HTTP server with initialize + tools/list
// and returns discovered tools plus elapsed latency in milliseconds.
func (s *Server) probeMCPServer(ctx context.Context, rawURL string, auth spec.MCPAuthSpec) ([]enterprise.DiscoveredMCPTool, int64, error) {
	return s.probeMCPServerForTenant(ctx, defaultTenant, rawURL, auth)
}

func (s *Server) probeMCPServerForTenant(ctx context.Context, tenant, rawURL string, auth spec.MCPAuthSpec) ([]enterprise.DiscoveredMCPTool, int64, error) {
	started := time.Now()
	target, err := parseProbeURL(rawURL, false)
	if err != nil {
		return nil, 0, err
	}
	rawURL = target.String()
	var bearer string
	if auth.Type == "workspace-secret" && auth.SecretRef != "" && !spec.IsReservedSecretRef(auth.SecretRef) && s.Vault != nil {
		if tok, ok, err := s.Vault.GetWorkspaceSecretForTenant(ctx, tenant, auth.SecretRef); err == nil && ok {
			bearer = tok
		}
	}
	if auth.Type == "workspace-oauth" && auth.Provider != "" && s.Vault != nil {
		if tok, _, err := s.Vault.ConnectionAccessToken(ctx, tenant, auth.Provider); err == nil {
			bearer = tok
		}
	}

	// Guarded: no private or loopback addresses (unless AllowPrivateProbes)
	// and no redirects, so this endpoint cannot be used to reach internal
	// services.
	client := s.probeClient(false)
	// initialize comes first: a server that keeps sessions answers nothing else without one.
	remote := &mcpproxy.Remote{Client: client, URL: rawURL}
	defer remote.Close()
	postRPC := func(method string) ([]byte, error) {
		raw, status, err := remote.Call(ctx, method, nil, mcpproxy.MaxToolListBytes, func(req *http.Request) {
			if bearer != "" {
				req.Header.Set("Authorization", "Bearer "+bearer)
			}
		})
		if err != nil {
			var ue *url.Error // its text has the whole address, which can hold a key
			if errors.As(err, &ue) {
				err = ue.Err
			}
			return nil, err
		}
		if status < 200 || status >= 300 {
			// The body is not echoed: this endpoint must not read arbitrary URLs.
			return nil, fmt.Errorf("MCP server answered HTTP %d", status)
		}
		return raw, nil
	}

	raw, err := postRPC("tools/list")
	lat := time.Since(started).Milliseconds()
	if err != nil {
		return nil, lat, err
	}

	var rpcResp struct {
		Result struct {
			Tools []enterprise.DiscoveredMCPTool `json:"tools"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return nil, lat, fmt.Errorf("invalid JSON-RPC response from MCP server: %w", err)
	}
	if rpcResp.Error != nil {
		return nil, lat, fmt.Errorf("MCP error (%d): %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	tools := rpcResp.Result.Tools
	if tools == nil {
		tools = []enterprise.DiscoveredMCPTool{}
	}
	return tools, lat, nil
}

// handleToolGovernance serves GET/PUT /v1/governance/tool-policies.
func (s *Server) handleToolGovernance(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		p, ok := s.authorize(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, s.Governance.GetToolGovernanceForTenant(s.ownTenant(p)))

	case http.MethodPut:
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		tenant := s.ownTenant(p)
		var req enterprise.WorkspaceToolGovernance
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		updated, err := s.Governance.UpdateToolGovernanceForTenant(tenant, req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "tool_governance.updated", tenant, map[string]any{
			"allowCustomMcpServers": updated.AllowCustomMCPServers,
			"defaultAction":         updated.DefaultAction,
			"ruleCount":             len(updated.Rules),
		})
		writeJSON(w, http.StatusOK, updated)

	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleToolGovernanceSimulate serves POST /v1/governance/tool-policies/simulate.
func (s *Server) handleToolGovernanceSimulate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	tenant := s.ownTenant(p)
	var req struct {
		ToolName   string                `json:"toolName"`
		Command    string                `json:"command,omitempty"`
		AgentID    string                `json:"agentId,omitempty"`
		AgentRules []spec.ToolPolicyRule `json:"agentRules,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.ToolName) == "" {
		writeErr(w, http.StatusBadRequest, "toolName is required")
		return
	}

	var agentSpec spec.AgentSpec
	if req.AgentID != "" {
		if rec, ok := s.Store.GetAgent(req.AgentID); ok && s.canSeeTenant(p, agentTenant(rec)) {
			agentSpec = rec.ActiveSpec()
		}
	}
	if len(req.AgentRules) > 0 {
		agentSpec.Policies.ToolRules = append(agentSpec.Policies.ToolRules, req.AgentRules...)
	}
	// Evaluate exactly as a run does: workspace governance applied to the
	// spec, then the MCP proxy's check.
	effective := s.applyWorkspaceGovernanceForTenant(tenant, req.AgentID, agentSpec)
	names := []string{req.ToolName}
	if strings.TrimSpace(req.ToolName) == "Bash" {
		names = append(names, "workspace_bash") // Claude Code's shell has both names
	}
	decision := spec.EvaluateToolCall(names, map[string]any{"command": req.Command}, effective, effective.Policies.DefaultAction)
	writeJSON(w, http.StatusOK, map[string]any{
		"toolName":          req.ToolName,
		"canonicalToolName": spec.CanonicalToolName(req.ToolName),
		"decision":          decision,
	})
}

// handleSecrets serves GET/POST /v1/secrets. Values are encrypted at rest and never returned.
func (s *Server) handleSecrets(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		p, ok := s.authorize(w, r, enterprise.RoleDeveloper)
		if !ok {
			return
		}
		list := s.Vault.ListWorkspaceSecretsForTenant(s.ownTenant(p))
		sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		writeJSON(w, http.StatusOK, map[string]any{"secrets": list})

	case http.MethodPost:
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		var req struct {
			Name        string `json:"name"`
			Value       string `json:"value"`
			Description string `json:"description,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if spec.IsReservedSecretRef(strings.TrimSpace(req.Name)) {
			writeErr(w, http.StatusBadRequest, "secret names starting with __ are reserved for yaaf")
			return
		}
		if err := s.Vault.StoreWorkspaceSecretForTenant(s.ownTenant(p), req.Name, req.Value, req.Description); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "secret.stored", req.Name, nil)
		writeJSON(w, http.StatusCreated, map[string]any{
			"name":        strings.TrimSpace(req.Name),
			"description": strings.TrimSpace(req.Description),
			"stored":      true,
		})

	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handleSecretByName serves DELETE /v1/secrets/{name}.
func (s *Server) handleSecretByName(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/secrets/"), "/")
	if name == "" || spec.IsReservedSecretRef(name) || !s.Vault.DeleteWorkspaceSecretForTenant(s.ownTenant(p), name) {
		writeErr(w, http.StatusNotFound, "secret not found")
		return
	}
	s.Governance.RecordAudit(p, "secret.deleted", name, nil)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "name": name})
}

// handleOAuthProviderByName serves DELETE /v1/oauth/providers/{name}, for the selected
// workspace's own OAuth apps.
func (s *Server) handleOAuthProviderByName(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	name := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/oauth/providers/"), "/")
	deleted, err := s.Vault.DeleteProviderFor(s.ownTenant(p), name)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if name == "" || !deleted {
		writeErr(w, http.StatusNotFound, "oauth provider not found")
		return
	}
	s.Governance.RecordAudit(p, "oauth_provider.deleted", name, nil)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "name": name})
}

// applyWorkspaceGovernance hydrates workspace MCP catalog definitions, filters disallowed MCP
// servers, and merges non-overridable workspace tool rules into the effective runtime AgentSpec
// before execution on either the local Data Plane or a remote BYOC cluster.
func (s *Server) applyWorkspaceGovernance(agentID string, in spec.AgentSpec) spec.AgentSpec {
	return s.applyWorkspaceGovernanceForTenant(defaultTenant, agentID, in)
}

func (s *Server) applyWorkspaceGovernanceForTenant(tenantID, agentID string, in spec.AgentSpec) spec.AgentSpec {
	out := in
	wsGov := s.Governance.GetToolGovernanceForTenant(tenantID)
	catalog := s.Governance.ListMCPServersForTenant(tenantID)

	byID := make(map[string]enterprise.MCPServerRecord, len(catalog))
	byName := make(map[string]enterprise.MCPServerRecord, len(catalog))
	for _, rec := range catalog {
		byID[rec.ID] = rec
		byName[strings.ToLower(rec.Name)] = rec
	}

	// Several catalog records may share one endpoint; a custom server at that
	// endpoint is treated as whichever of them admits the agent, or dropped.
	byURL := make(map[string][]enterprise.MCPServerRecord, len(catalog))
	for _, rec := range catalog {
		k := normalizeMCPURL(rec.URL)
		byURL[k] = append(byURL[k], rec)
	}
	if len(in.Tools.MCPServers) > 0 {
		filtered := make([]spec.MCPServerSpec, 0, len(in.Tools.MCPServers))
		for _, srv := range in.Tools.MCPServers {
			var cat *enterprise.MCPServerRecord
			if srv.ID != "" {
				r, ok := byID[srv.ID]
				if !ok {
					// Removed from the catalog: removing it revokes it.
					continue
				}
				cat = &r
			}
			if cat == nil {
				if r, ok := byName[strings.ToLower(srv.Name)]; ok {
					cat = &r
				} else if recs := byURL[normalizeMCPURL(srv.URL)]; len(recs) > 0 && srv.URL != "" {
					// A catalog server under another name (or a spelling of
					// its URL) still needs opt-in.
					cat = &recs[0]
					for i := range recs {
						if recs[i].AllowsAgent(agentID) {
							cat = &recs[i]
							break
						}
					}
				}
			}
			if cat != nil {
				if !cat.AllowsAgent(agentID) {
					continue
				}
				// Catalog servers always use the catalog's URL and credentials.
				hydrated := srv
				hydrated.ID = cat.ID
				hydrated.Name = cat.Name
				hydrated.URL = cat.URL
				hydrated.Transport = cat.Transport
				hydrated.Auth = cat.Auth
				filtered = append(filtered, hydrated)
				continue
			}
			// Custom ad-hoc MCP server not in workspace catalog.
			if !wsGov.AllowCustomMCPServers {
				continue
			}
			// Vault secrets belong to catalog servers that an admin set up;
			// an agent-defined server cannot borrow one.
			if srv.Auth.Type == "workspace-secret" || srv.Auth.Type == "workspace-oauth" {
				continue
			}
			filtered = append(filtered, srv)
		}
		out.Tools.MCPServers = filtered
	}

	// Merge workspace rules (tagged scope="workspace") ahead of agent rules.
	mergedRules := make([]spec.ToolPolicyRule, 0, len(wsGov.Rules)+len(in.Policies.ToolRules))
	for _, r := range wsGov.Rules {
		r.Scope = "workspace"
		mergedRules = append(mergedRules, r)
	}
	for _, r := range in.Policies.ToolRules {
		if r.Scope != "legacy" {
			r.Scope = "agent" // an agent cannot claim workspace authority
		}
		mergedRules = append(mergedRules, r)
	}
	out.Policies.ToolRules = mergedRules
	out.Policies.DefaultAction = moreRestrictiveAction(wsGov.DefaultAction, in.Policies.DefaultAction)
	out.Policies.WorkspaceDefaultAction = strings.ToLower(strings.TrimSpace(wsGov.DefaultAction))
	return out
}

// normalizeMCPURL canonicalizes an MCP endpoint so different spellings of
// one URL compare equal, for matching agents' servers to catalog entries:
// host lowercased, a trailing dot dropped, the port read as a number (so
// ":0443" is 443), the path cleaned and lowercased, and credentials, query and
// fragment removed. The scheme is not part of the key, and the default ports
// of http and https (80 and 443) count as no port, so swapping the scheme
// can't make a catalog server look like a custom one and dodge its opt-in or
// enabled:false. Matching more spellings to a catalog entry is the safe
// direction: a match only ever adds the catalog's restrictions.
func normalizeMCPURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.TrimRight(strings.ToLower(raw), "/")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	port := strings.ToLower(u.Port())
	if n, err := strconv.ParseUint(port, 10, 64); err == nil {
		port = strconv.FormatUint(n, 10)
	}
	if port == "80" || port == "443" {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	p := strings.ToLower(u.Path)
	if p != "" {
		p = path.Clean("/" + p)
	}
	p = strings.TrimRight(p, "/")
	return "//" + host + p
}

func containsString(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func moreRestrictiveAction(a, b string) string {
	rank := func(v string) int {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case spec.PolicyActionBlock:
			return 4
		case spec.PolicyActionApprove:
			return 3
		case spec.PolicyActionWarn:
			return 2
		case spec.PolicyActionAllow:
			return 1
		default:
			return 0
		}
	}
	if rank(a) >= rank(b) {
		if rank(a) == 0 {
			return spec.PolicyActionAllow
		}
		return strings.ToLower(strings.TrimSpace(a))
	}
	return strings.ToLower(strings.TrimSpace(b))
}

// handleMCPGallery lists the tool servers yaaf knows the address and sign-in of. The list is
// the same for every workspace.
func (s *Server) handleMCPGallery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := s.authorizeUnscoped(w, r, enterprise.RoleViewer); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": enterprise.MCPGallery()})
}
