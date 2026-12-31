package enterprise

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/spec"
)

func mcpRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// State kinds persisted through Governance's Persistence layer.
const (
	StateMCPServer      = "mcp_server"
	StateToolGovernance = "tool_governance"
)

// DiscoveredMCPTool describes a tool advertised by a remote MCP server via tools/list.
type DiscoveredMCPTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

// MCPServerAccessMode controls whether agents must be explicitly opted in ("opt-in", default)
// or whether every agent in the workspace can access the server ("all").
const (
	MCPAccessOptIn = "opt-in"
	MCPAccessAll   = "all"
)

// MCPServerRecord is a workspace-managed MCP server in the Control Plane catalog.
type MCPServerRecord struct {
	ID              string              `json:"id"`
	TenantID        string              `json:"tenantId,omitempty"`
	Name            string              `json:"name"`
	Description     string              `json:"description,omitempty"`
	URL             string              `json:"url"`
	Transport       string              `json:"transport"` // streamable-http | managed-mcp
	Auth            spec.MCPAuthSpec    `json:"auth"`
	Enabled         bool                `json:"enabled"`
	AccessMode      string              `json:"accessMode"`                // opt-in (default) | all
	AllowedAgentIDs []string            `json:"allowedAgentIds,omitempty"` // explicit opt-in list when accessMode == "opt-in"
	DiscoveredTools []DiscoveredMCPTool `json:"discoveredTools,omitempty"`
	LastCheckedAt   *time.Time          `json:"lastCheckedAt,omitempty"`
	LastStatus      string              `json:"lastStatus,omitempty"` // healthy | error | untested
	LastError       string              `json:"lastError,omitempty"`
	LastLatencyMs   int64               `json:"lastLatencyMs,omitempty"`
	CreatedAt       time.Time           `json:"createdAt"`
	UpdatedAt       time.Time           `json:"updatedAt"`
}

// EffectiveAccessMode returns "all" only when explicitly set; everything else defaults to "opt-in".
func (r MCPServerRecord) EffectiveAccessMode() string {
	if strings.EqualFold(strings.TrimSpace(r.AccessMode), MCPAccessAll) {
		return MCPAccessAll
	}
	return MCPAccessOptIn
}

// AllowsAgent reports whether agentID is permitted to use this workspace MCP server.
// Under the default "opt-in" mode, no agent has access unless explicitly listed in AllowedAgentIDs.
func (r MCPServerRecord) AllowsAgent(agentID string) bool {
	if !r.Enabled {
		return false
	}
	if r.EffectiveAccessMode() == MCPAccessAll {
		return true
	}
	if strings.TrimSpace(agentID) == "" {
		return false
	}
	for _, id := range r.AllowedAgentIDs {
		if id == agentID {
			return true
		}
	}
	return false
}

// WorkspaceToolGovernance holds workspace-wide MCP and tool access guardrails enforced across
// every agent and harness. Workspace block/approve rules cannot be weakened by agent rules.
type WorkspaceToolGovernance struct {
	AllowCustomMCPServers bool                  `json:"allowCustomMcpServers"`
	DefaultAction         string                `json:"defaultAction"` // allow | warn | approve | block
	Rules                 []spec.ToolPolicyRule `json:"rules"`
	UpdatedAt             time.Time             `json:"updatedAt"`
}

func defaultToolGovernance() WorkspaceToolGovernance {
	return WorkspaceToolGovernance{
		AllowCustomMCPServers: true,
		DefaultAction:         spec.PolicyActionAllow,
		Rules:                 []spec.ToolPolicyRule{},
		UpdatedAt:             time.Now().UTC(),
	}
}

func mcpServerTenant(r *MCPServerRecord) string {
	if r == nil || strings.TrimSpace(r.TenantID) == "" {
		return "default"
	}
	return r.TenantID
}

func (g *Governance) initMCPGovernance() {
	g.mcpServers = make(map[string]*MCPServerRecord)
	g.toolPolicy = defaultToolGovernance()
	g.toolPolicies = make(map[string]WorkspaceToolGovernance)
}

func cloneMCPServer(r *MCPServerRecord) MCPServerRecord {
	cp := *r
	if r.AllowedAgentIDs != nil {
		cp.AllowedAgentIDs = append([]string(nil), r.AllowedAgentIDs...)
	}
	if r.DiscoveredTools != nil {
		cp.DiscoveredTools = append([]DiscoveredMCPTool(nil), r.DiscoveredTools...)
	}
	if r.Auth.Scopes != nil {
		cp.Auth.Scopes = append([]string(nil), r.Auth.Scopes...)
	}
	return cp
}

// ListMCPServers returns all default-workspace catalog MCP servers sorted by name.
func (g *Governance) ListMCPServers() []MCPServerRecord {
	return g.ListMCPServersForTenant("default")
}

// ListMCPServersForTenant returns catalog MCP servers belonging to tenantID.
func (g *Governance) ListMCPServersForTenant(tenantID string) []MCPServerRecord {
	g.refresh()
	t := strings.TrimSpace(tenantID)
	if t == "" {
		t = "default"
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]MCPServerRecord, 0, len(g.mcpServers))
	for _, r := range g.mcpServers {
		if mcpServerTenant(r) != t {
			continue
		}
		out = append(out, cloneMCPServer(r))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (g *Governance) GetMCPServer(id string) (MCPServerRecord, bool) {
	return g.GetMCPServerForTenant("default", id)
}

func (g *Governance) GetMCPServerForTenant(tenantID, id string) (MCPServerRecord, bool) {
	g.refresh()
	t := strings.TrimSpace(tenantID)
	if t == "" {
		t = "default"
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	r, ok := g.mcpServers[id]
	if !ok || mcpServerTenant(r) != t {
		return MCPServerRecord{}, false
	}
	return cloneMCPServer(r), true
}

func (g *Governance) UpsertMCPServer(rec MCPServerRecord) (MCPServerRecord, error) {
	return g.UpsertMCPServerForTenant(rec.TenantID, rec)
}

// CheckMCPServer applies the catalog's rules for a tool server and fills in its
// defaults. The catalog runs it on every save; a caller can run it to learn beforehand
// whether a save would be refused.
func CheckMCPServer(rec MCPServerRecord) (MCPServerRecord, error) {
	rec.Name = strings.TrimSpace(rec.Name)
	rec.URL = strings.TrimSpace(rec.URL)
	if err := spec.ValidMCPServerName(rec.Name); err != nil {
		return MCPServerRecord{}, fmt.Errorf("mcp server %w", err)
	}
	if rec.Auth.Type == "workspace-secret" && spec.IsReservedSecretRef(rec.Auth.SecretRef) {
		return MCPServerRecord{}, fmt.Errorf("mcp server secretRef %q is reserved", rec.Auth.SecretRef)
	}
	if rec.URL == "" || (!strings.HasPrefix(rec.URL, "http://") && !strings.HasPrefix(rec.URL, "https://")) {
		return MCPServerRecord{}, fmt.Errorf("mcp server url must start with http:// or https://")
	}
	if rec.Transport == "" {
		rec.Transport = "streamable-http"
	}
	if rec.AccessMode == "" {
		rec.AccessMode = MCPAccessOptIn
	} else {
		rec.AccessMode = rec.EffectiveAccessMode()
	}
	if rec.Auth.Type == "" {
		rec.Auth.Type = "none"
	}
	switch rec.Auth.Type {
	case "none", "workspace-secret":
	case "end-user-oauth", "workspace-oauth":
		if strings.TrimSpace(rec.Auth.Provider) == "" {
			return MCPServerRecord{}, fmt.Errorf("auth.provider is required for %s", rec.Auth.Type)
		}
	default:
		return MCPServerRecord{}, fmt.Errorf("invalid auth.type %q", rec.Auth.Type)
	}
	if err := rec.Auth.CheckIdentity(); err != nil {
		return MCPServerRecord{}, err
	}
	return rec, nil
}

func (g *Governance) UpsertMCPServerForTenant(tenantID string, rec MCPServerRecord) (MCPServerRecord, error) {
	t := strings.TrimSpace(tenantID)
	if t == "" {
		t = "default"
	}
	rec.TenantID = t
	rec.Name = strings.TrimSpace(rec.Name)
	rec.URL = strings.TrimSpace(rec.URL)
	rec, err := CheckMCPServer(rec)
	if err != nil {
		return MCPServerRecord{}, err
	}

	now := time.Now().UTC()
	g.mu.Lock()
	if rec.ID == "" {
		rec.ID = "mcp_" + mcpRandHex(6)
		rec.CreatedAt = now
		if rec.LastStatus == "" {
			rec.LastStatus = "untested"
		}
	} else if existing, ok := g.mcpServers[rec.ID]; ok {
		if mcpServerTenant(existing) != t {
			g.mu.Unlock()
			return MCPServerRecord{}, fmt.Errorf("mcp server %q not found", rec.ID)
		}
		rec.CreatedAt = existing.CreatedAt
		if rec.DiscoveredTools == nil {
			rec.DiscoveredTools = existing.DiscoveredTools
		}
		if rec.LastCheckedAt == nil {
			rec.LastCheckedAt = existing.LastCheckedAt
			rec.LastStatus = existing.LastStatus
			rec.LastError = existing.LastError
			rec.LastLatencyMs = existing.LastLatencyMs
		}
	} else {
		rec.CreatedAt = now
		if rec.LastStatus == "" {
			rec.LastStatus = "untested"
		}
	}
	// Prevent duplicate names across distinct IDs within the same workspace.
	for id, existing := range g.mcpServers {
		if id != rec.ID && mcpServerTenant(existing) == t && strings.EqualFold(existing.Name, rec.Name) {
			g.mu.Unlock()
			return MCPServerRecord{}, fmt.Errorf("an MCP server named %q already exists", rec.Name)
		}
	}
	rec.UpdatedAt = now
	cp := cloneMCPServer(&rec)
	g.mcpServers[rec.ID] = &cp
	g.mu.Unlock()

	g.persistState(StateMCPServer, rec.ID, cp)
	return cloneMCPServer(&cp), nil
}

// GrantMCPServerAgentAccess opts an agent into a workspace MCP server's AllowedAgentIDs.
func (g *Governance) GrantMCPServerAgentAccess(serverID, agentID string) (MCPServerRecord, bool) {
	return g.GrantMCPServerAgentAccessForTenant("default", serverID, agentID)
}

func (g *Governance) GrantMCPServerAgentAccessForTenant(tenantID, serverID, agentID string) (MCPServerRecord, bool) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return MCPServerRecord{}, false
	}
	t := strings.TrimSpace(tenantID)
	if t == "" {
		t = "default"
	}
	g.mu.Lock()
	rec, ok := g.mcpServers[serverID]
	if !ok || mcpServerTenant(rec) != t {
		g.mu.Unlock()
		return MCPServerRecord{}, false
	}
	found := false
	for _, id := range rec.AllowedAgentIDs {
		if id == agentID {
			found = true
			break
		}
	}
	if !found {
		rec.AllowedAgentIDs = append(rec.AllowedAgentIDs, agentID)
		rec.UpdatedAt = time.Now().UTC()
	}
	cp := cloneMCPServer(rec)
	g.mu.Unlock()
	g.persistState(StateMCPServer, serverID, cp)
	return cp, true
}

// RevokeAgentMCPAccess removes a deleted agent's ID from every MCP server's AllowedAgentIDs.
func (g *Governance) RevokeAgentMCPAccess(agentID string) {
	if strings.TrimSpace(agentID) == "" {
		return
	}
	var updated []MCPServerRecord
	g.mu.Lock()
	for _, rec := range g.mcpServers {
		if len(rec.AllowedAgentIDs) == 0 {
			continue
		}
		filtered := rec.AllowedAgentIDs[:0]
		changed := false
		for _, id := range rec.AllowedAgentIDs {
			if id == agentID {
				changed = true
				continue
			}
			filtered = append(filtered, id)
		}
		if changed {
			rec.AllowedAgentIDs = append([]string(nil), filtered...)
			rec.UpdatedAt = time.Now().UTC()
			updated = append(updated, cloneMCPServer(rec))
		}
	}
	g.mu.Unlock()
	for _, cp := range updated {
		g.persistState(StateMCPServer, cp.ID, cp)
	}
}

func (g *Governance) UpdateMCPDiscovery(id string, tools []DiscoveredMCPTool, latencyMs int64, checkErr string) (MCPServerRecord, bool) {
	return g.UpdateMCPDiscoveryForTenant("default", id, tools, latencyMs, checkErr)
}

func (g *Governance) UpdateMCPDiscoveryForTenant(tenantID, id string, tools []DiscoveredMCPTool, latencyMs int64, checkErr string) (MCPServerRecord, bool) {
	now := time.Now().UTC()
	t := strings.TrimSpace(tenantID)
	if t == "" {
		t = "default"
	}
	g.mu.Lock()
	rec, ok := g.mcpServers[id]
	if !ok || mcpServerTenant(rec) != t {
		g.mu.Unlock()
		return MCPServerRecord{}, false
	}
	rec.LastCheckedAt = &now
	rec.LastLatencyMs = latencyMs
	if checkErr != "" {
		rec.LastStatus = "error"
		rec.LastError = checkErr
	} else {
		rec.LastStatus = "healthy"
		rec.LastError = ""
		rec.DiscoveredTools = append([]DiscoveredMCPTool(nil), tools...)
	}
	rec.UpdatedAt = now
	cp := cloneMCPServer(rec)
	g.mu.Unlock()

	g.persistState(StateMCPServer, id, cp)
	return cp, true
}

func (g *Governance) DeleteMCPServer(id string) bool {
	return g.DeleteMCPServerForTenant("default", id)
}

func (g *Governance) DeleteMCPServerForTenant(tenantID, id string) bool {
	t := strings.TrimSpace(tenantID)
	if t == "" {
		t = "default"
	}
	g.mu.Lock()
	rec, ok := g.mcpServers[id]
	if !ok || mcpServerTenant(rec) != t {
		g.mu.Unlock()
		return false
	}
	delete(g.mcpServers, id)
	g.mu.Unlock()
	g.deleteState(StateMCPServer, id)
	return true
}

// GetToolGovernance returns the default workspace's tool governance policy.
func (g *Governance) GetToolGovernance() WorkspaceToolGovernance {
	return g.GetToolGovernanceForTenant("default")
}

// GetToolGovernanceForTenant returns tenantID's tool governance policy.
func (g *Governance) GetToolGovernanceForTenant(tenantID string) WorkspaceToolGovernance {
	g.refresh()
	t := strings.TrimSpace(tenantID)
	if t == "" {
		t = "default"
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	var tp WorkspaceToolGovernance
	if t == "default" {
		tp = g.toolPolicy
	} else if found, ok := g.toolPolicies[t]; ok {
		tp = found
	} else {
		tp = defaultToolGovernance()
	}
	cp := tp
	cp.Rules = append([]spec.ToolPolicyRule(nil), tp.Rules...)
	return cp
}

// UpdateToolGovernance validates and persists workspace-wide MCP & tool governance settings.
func (g *Governance) UpdateToolGovernance(next WorkspaceToolGovernance) (WorkspaceToolGovernance, error) {
	return g.UpdateToolGovernanceForTenant("default", next)
}

func (g *Governance) UpdateToolGovernanceForTenant(tenantID string, next WorkspaceToolGovernance) (WorkspaceToolGovernance, error) {
	if next.DefaultAction == "" {
		next.DefaultAction = spec.PolicyActionAllow
	}
	if !spec.ValidPolicyAction(next.DefaultAction) {
		return WorkspaceToolGovernance{}, fmt.Errorf("invalid defaultAction %q", next.DefaultAction)
	}
	if err := spec.ValidateToolRules(next.Rules); err != nil {
		return WorkspaceToolGovernance{}, err
	}
	cleanRules := make([]spec.ToolPolicyRule, 0, len(next.Rules))
	for _, r := range next.Rules {
		r.Pattern = strings.TrimSpace(r.Pattern)
		r.Command = strings.TrimSpace(r.Command)
		r.Action = strings.ToLower(strings.TrimSpace(r.Action))
		r.Reason = strings.TrimSpace(r.Reason)
		r.Scope = "workspace"
		if r.ID == "" {
			r.ID = "rule_" + mcpRandHex(5)
		}
		cleanRules = append(cleanRules, r)
	}
	next.Rules = cleanRules
	next.UpdatedAt = time.Now().UTC()

	t := strings.TrimSpace(tenantID)
	if t == "" {
		t = "default"
	}
	g.mu.Lock()
	if t == "default" {
		g.toolPolicy = next
	} else {
		if g.toolPolicies == nil {
			g.toolPolicies = make(map[string]WorkspaceToolGovernance)
		}
		g.toolPolicies[t] = next
	}
	g.mu.Unlock()
	stateKey := "current"
	if t != "default" {
		stateKey = t
	}
	g.persistState(StateToolGovernance, stateKey, next)
	return g.GetToolGovernanceForTenant(t), nil
}
