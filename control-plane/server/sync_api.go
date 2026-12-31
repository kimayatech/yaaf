package server

// Studio and API in step: workspace switching and the environment label.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// WorkspaceHeader selects the workspace (tenant) a request acts in. Operators (members
// and keys of the Studio workspace) may select any tenant; other people may select the
// workspaces they have a role in, and API keys only their own. Studio sends it after
// the workspace switcher.
const WorkspaceHeader = "X-Yaaf-Workspace"

var tenantIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ownTenant is the tenant p belongs to.
func (s *Server) ownTenant(p enterprise.Principal) string {
	if p.TenantID == "" {
		return s.Governance.Workspace().ID
	}
	return p.TenantID
}

// selectWorkspace returns the workspace the request selects for p and p's role in it.
// An empty header selects p's own workspace.
func (s *Server) selectWorkspace(r *http.Request, p enterprise.Principal) (string, enterprise.Role, error) {
	want := strings.TrimSpace(r.Header.Get(WorkspaceHeader))
	if want == "" {
		want = s.ownTenant(p)
	}
	if !tenantIDRe.MatchString(want) {
		return "", "", fmt.Errorf("invalid workspace id %q", want)
	}
	role, ok := s.roleInWorkspace(p, want)
	if !ok {
		return "", "", fmt.Errorf("you don't have access to workspace %q", want)
	}
	return want, role, nil
}

// authorizeSelected authenticates the caller and checks its role in the workspace the
// request selects, which it returns. Operators come back as themselves, for handlers
// that show them more than one workspace; everyone else comes back as a principal of
// the selected workspace, with the role they hold there.
func (s *Server) authorizeSelected(w http.ResponseWriter, r *http.Request, minRole enterprise.Role) (enterprise.Principal, string, bool) {
	p, ok := s.Governance.Authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "missing or invalid API key")
		return enterprise.Principal{}, "", false
	}
	ws, role, err := s.selectWorkspace(r, p)
	if err != nil {
		writeErr(w, http.StatusForbidden, err.Error())
		return enterprise.Principal{}, "", false
	}
	if !s.isOperator(p) {
		p.TenantID = ws
	}
	p.Role = role
	if !s.requireRole(w, p, minRole) {
		return enterprise.Principal{}, "", false
	}
	return p, ws, true
}

// workspaceRecord describes a tenant as a Workspace for Studio.
func (s *Server) workspaceRecord(id string) enterprise.Workspace {
	if ws, ok := s.Governance.WorkspaceByID(id); ok {
		return ws
	}
	ws := s.Governance.Workspace()
	ws.ID, ws.Name = id, id
	return ws
}

// checkDefaultCluster rejects a default cluster this control plane doesn't
// know. The workspace's current value is always accepted, because a cluster is
// unknown between a control-plane restart and its reconnect.
func (s *Server) checkDefaultCluster(workspaceID, clusterID string) error {
	clusterID = strings.TrimSpace(clusterID)
	if clusterID == "" {
		return nil
	}
	if workspaceID != "" && s.workspaceRecord(workspaceID).DefaultClusterID == clusterID {
		return nil
	}
	if _, ok := s.Fleet.GetClusterForTenant(workspaceID, clusterID); !ok {
		return fmt.Errorf("cluster %q not found; use \"local\" for the embedded agent plane or a cluster id from GET /v1/fleet/clusters", clusterID)
	}
	return nil
}

// GET  /v1/workspaces — the workspaces the caller can switch between.
// POST /v1/workspaces — operator or organization admin: create a new workspace.
func (s *Server) handleWorkspaces(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		p, current, ok := s.authorizeSelected(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		ids := []string{s.ownTenant(p)}
		roles := map[string]enterprise.Role{}
		if s.isOperator(p) {
			set := map[string]bool{}
			for _, ws := range s.Governance.ListWorkspaces() {
				set[ws.ID] = true
			}
			for _, t := range s.Governance.TenantIDs() {
				set[t] = true
			}
			for _, a := range s.Store.ListAgents() {
				set[agentTenant(a)] = true
			}
			set[current] = true
			delete(set, s.ownTenant(p))
			rest := make([]string, 0, len(set))
			for t := range set {
				rest = append(rest, t)
			}
			sort.Strings(rest)
			ids = append(ids, rest...)
		} else if p.Email != "" {
			// Home first, so the list doesn't reorder when they switch.
			home := current
			if sess, ok := s.Governance.SessionFromRequest(r); ok {
				home = sess.Principal.TenantID
			}
			roles = s.Governance.TenantRoles(p)
			ids = make([]string, 0, len(roles))
			for t := range roles {
				ids = append(ids, t)
			}
			sort.Slice(ids, func(i, j int) bool {
				if (ids[i] == home) != (ids[j] == home) {
					return ids[i] == home
				}
				return ids[i] < ids[j]
			})
		}
		out := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			rec := s.workspaceRecord(id)
			role := p.Role
			if own, ok := roles[id]; ok {
				role = own
			}
			out = append(out, map[string]any{
				"id":             id,
				"orgId":          rec.OrgID,
				"name":           rec.Name,
				"defaultHarness": rec.DefaultHarness,
				"defaultModel":   rec.DefaultModel,
				"retentionDays":  rec.RetentionDays,
				"role":           role,
				"current":        id == current,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"workspaces": out})

	case http.MethodPost:
		p, current, ok := s.authorizeSelected(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		var body enterprise.Workspace
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		maxPerOrg := enterprise.Unlimited
		clusterScope := ""
		if s.isOperator(p) {
			if body.OrgID == "" {
				body.OrgID = enterprise.DefaultOrgID
			}
		} else {
			orgID := s.workspaceRecord(current).OrgID
			if !s.Governance.IsOrgAdmin(orgID, p) {
				writeErr(w, http.StatusForbidden, "only organization admins can create new workspaces")
				return
			}
			body.OrgID = orgID
			// Non-operator organizations get generated workspace IDs so tenants
			// cannot collide with or probe other organizations' workspace slugs.
			body.ID = newRandID("ws")
			clusterScope = current
			_, limits := s.tenantLimits(current)
			maxPerOrg = *limits.MaxWorkspaces
		}
		if err := s.checkDefaultCluster(clusterScope, body.DefaultClusterID); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		// One at a time across instances, each seeing the ones before it.
		unlock, err := s.Broker.LockThread(r.Context(), "workspaces")
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "try again")
			return
		}
		defer unlock()
		if err := s.Governance.Reload(); err != nil {
			log.Printf("workspaces: %v", err)
			writeErr(w, http.StatusServiceUnavailable, "the workspace store is unavailable; try again")
			return
		}
		ws, err := s.Governance.CreateWorkspaceWithLimit(body, maxPerOrg)
		if errors.Is(err, enterprise.ErrWorkspaceLimit) {
			writeLimitErr(w, http.StatusConflict, err)
			return
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "workspace.created", ws.ID, map[string]any{
			"name": ws.Name, "orgId": ws.OrgID, "defaultHarness": ws.DefaultHarness, "defaultModel": ws.DefaultModel,
		})
		writeJSON(w, http.StatusCreated, ws)

	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// GET/PUT/DELETE /v1/workspaces/{id} — inspect, update, or remove a workspace.
func (s *Server) handleWorkspaceByID(w http.ResponseWriter, r *http.Request) {
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/workspaces/"), "/")
	if id == "" || strings.Contains(id, "/") {
		writeErr(w, http.StatusNotFound, "workspace id required")
		return
	}
	switch r.Method {
	case http.MethodGet:
		if _, ok := s.authorizeWorkspaceID(w, r, id, enterprise.RoleViewer); !ok {
			return
		}
		writeJSON(w, http.StatusOK, s.workspaceRecord(id))

	case http.MethodPut, http.MethodPatch:
		p, ok := s.authorizeWorkspaceID(w, r, id, enterprise.RoleAdmin)
		if !ok {
			return
		}
		var body enterprise.Workspace
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		if !s.workspaceExists(id) {
			writeErr(w, http.StatusNotFound, "workspace "+id+" not found")
			return
		}
		body.ID = id
		body.OrgID = s.workspaceRecord(id).OrgID
		if err := s.checkDefaultCluster(id, body.DefaultClusterID); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		ws, err := s.Governance.UpdateWorkspaceByID(id, body)
		if errors.Is(err, enterprise.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "workspace "+id+" not found")
			return
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "workspace.updated", ws.ID, map[string]any{
			"name": ws.Name, "defaultHarness": ws.DefaultHarness, "defaultModel": ws.DefaultModel, "retentionDays": ws.RetentionDays, "defaultClusterId": ws.DefaultClusterID,
		})
		writeJSON(w, http.StatusOK, ws)

	case http.MethodDelete:
		p, ok := s.authorizeWorkspaceID(w, r, id, enterprise.RoleAdmin)
		if !ok {
			return
		}
		if !s.workspaceExists(id) {
			writeErr(w, http.StatusNotFound, "workspace "+id+" not found")
			return
		}
		if id == "default" || id == s.Governance.Workspace().ID {
			writeErr(w, http.StatusBadRequest, "cannot delete the default workspace")
			return
		}
		if org, ok := s.Governance.OrganizationByID(s.workspaceRecord(id).OrgID); ok && org.PrimaryWorkspaceID == id && !s.isOperator(p) {
			writeErr(w, http.StatusBadRequest, "cannot delete your primary workspace")
			return
		}
		in, err := s.workspaceInUse(id)
		if err != nil {
			writeFleetErr(w, http.StatusInternalServerError, err)
			return
		}
		if in != "" {
			writeErr(w, http.StatusConflict, "workspace "+id+" still has "+in+". Remove them first, then delete the workspace.")
			return
		}
		// Data goes before the record: if a step fails the workspace is still there to
		// delete again, and a later workspace with this id can never inherit anything.
		if err := s.purgeWorkspace(r.Context(), id); err != nil {
			log.Printf("deleting workspace %s: %v", id, err)
			writeErr(w, http.StatusInternalServerError, "couldn't remove all of the workspace's data, so it was kept; try again")
			return
		}
		if err := s.Governance.DeleteWorkspace(id); err != nil {
			if errors.Is(err, enterprise.ErrPrimaryWorkspace) { // it has other workspaces
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			log.Printf("deleting workspace %s: %v", id, err)
			writeErr(w, http.StatusInternalServerError, "couldn't delete the workspace; try again")
			return
		}
		s.Governance.RecordAudit(p, "workspace.deleted", id, nil)
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})

	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// authorizeWorkspaceID authorizes the caller by its role in workspace id, whatever
// workspace the request selects.
func (s *Server) authorizeWorkspaceID(w http.ResponseWriter, r *http.Request, id string, minRole enterprise.Role) (enterprise.Principal, bool) {
	p, ok := s.Governance.Authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "missing or invalid API key")
		return enterprise.Principal{}, false
	}
	role, ok := s.roleInWorkspace(p, id)
	if !ok {
		writeErr(w, http.StatusForbidden, "you don't have access to workspace "+id)
		return enterprise.Principal{}, false
	}
	p.Role = role
	if !s.isOperator(p) {
		p.TenantID = id
	}
	return p, s.requireRole(w, p, minRole)
}

// purgeWorkspace deletes everything stored for a workspace apart from what
// workspaceInUse already made the caller remove, and the workspace record itself.
func (s *Server) purgeWorkspace(ctx context.Context, id string) error {
	if err := s.purgeChannels(ctx, id); err != nil {
		return fmt.Errorf("channels: %w", err)
	}
	if s.Vault != nil {
		if err := s.Vault.PurgeTenant(id); err != nil {
			return fmt.Errorf("secrets and connections: %w", err)
		}
	}
	if err := s.Store.DeleteMemories("tenant:"+id+":", time.Time{}); err != nil {
		return fmt.Errorf("memories: %w", err)
	}
	if err := s.Knowledge.DeleteTenant(ctx, id); err != nil {
		return fmt.Errorf("documents: %w", err)
	}
	if err := s.Fleet.PurgeTenant(id); err != nil {
		return fmt.Errorf("deployments: %w", err)
	}
	if err := s.Scheduler.DeleteTenant(id); err != nil {
		return fmt.Errorf("schedules: %w", err)
	}
	if err := s.deleteTriggers(func(t enterprise.Trigger) bool { return t.TenantID == id }); err != nil {
		return err
	}
	if err := s.Governance.DeleteWork(map[string]string{"tenantId": id}, time.Time{}); err != nil {
		return err
	}
	if err := s.Jobs.Delete(id, ""); err != nil {
		return fmt.Errorf("jobs: %w", err)
	}
	if err := s.deleteRuns("tenantId", id); err != nil {
		return fmt.Errorf("runs: %w", err)
	}
	if err := s.forgetTraceExportTry(id); err != nil {
		return fmt.Errorf("trace export: %w", err)
	}
	return s.Governance.PurgeTenant(id)
}

// workspaceExists reports whether id names a workspace that was created or that
// an identity already belongs to.
func (s *Server) workspaceExists(id string) bool {
	if _, ok := s.Governance.WorkspaceByID(id); ok {
		return true
	}
	for _, t := range s.Governance.TenantIDs() {
		if t == id {
			return true
		}
	}
	return false
}

// workspaceInUse describes what still belongs to workspace id, or "" when nothing
// does. Deleting a workspace with agents, members, keys, clusters or webhooks would
// orphan them.
func (s *Server) workspaceInUse(id string) (string, error) {
	var parts []string
	agents := 0
	for _, rec := range s.Store.ListAgents() {
		if agentTenant(rec) == id {
			agents++
		}
	}
	if agents > 0 {
		parts = append(parts, fmt.Sprintf("%d agent(s)", agents))
	}
	members := 0
	for _, m := range s.Governance.ListMembers() {
		if m.TenantID == id {
			members++
		}
	}
	if members > 0 {
		parts = append(parts, fmt.Sprintf("%d member(s)", members))
	}
	keys := 0
	for _, k := range s.Governance.ListAPIKeys() {
		if k.TenantID == id {
			keys++
		}
	}
	if keys > 0 {
		parts = append(parts, fmt.Sprintf("%d API key(s)", keys))
	}
	if n := s.Governance.StaticKeyCount(id); n > 0 {
		parts = append(parts, fmt.Sprintf("%d startup-configured API key(s)", n))
	}
	// A webhook left behind would keep its URL and signing secret, and start
	// receiving events again if the workspace id is ever reused.
	if n := len(s.Governance.ListWebhooks(id)); n > 0 {
		parts = append(parts, fmt.Sprintf("%d webhook(s)", n))
	}
	envs, err := s.Governance.SandboxEnvironments(id)
	if err != nil {
		return "", err
	}
	if len(envs) > 0 {
		parts = append(parts, fmt.Sprintf("%d sandbox environment(s)", len(envs)))
	}
	git, err := s.Governance.GitAccesses(id)
	if err != nil {
		return "", err
	}
	if len(git) > 0 {
		parts = append(parts, fmt.Sprintf("%d Git access credential(s)", len(git)))
	}
	// A cluster's join token would keep working for a workspace that is gone.
	clusters, err := s.Fleet.CountClustersOwnedBy(id)
	if err != nil {
		return "", err
	}
	if clusters > 0 {
		parts = append(parts, fmt.Sprintf("%d cluster(s)", clusters))
	}
	return strings.Join(parts, ", "), nil
}
