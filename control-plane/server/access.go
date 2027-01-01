package server

// Access control helpers shared by the API handlers.
//
// Tenancy model:
//   - The Studio workspace (Governance.Workspace().ID, "default") is the operator
//     workspace. Its members, managed keys and SSO settings administer the control
//     plane, and its principals can see every tenant's agents, threads and runs.
//   - Any other tenant sees only resources labelled with its own tenantId, and it
//     can't read or change deployment-wide settings. A tenant is either a static
//     key's (RegisterAPIKey) or a workspace of a customer organization.
//   - A person's role comes from their membership of each workspace. Admins of an
//     organization's primary workspace administer all of its workspaces; nobody else
//     gets anything outside the workspaces they are a member of. API keys work only
//     in their own workspace.
//   - End users authenticate with an end-user JWT minted by POST /v1/auth/end-user-token.
//     A JWT reaches only its own threads, on the agents it was minted for. A workspace
//     can put its end users in customer accounts: the same user id in two accounts, or
//     in one and in none, is two people.

import (
	"net/http"
	"strings"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
)

// defaultTenant is the tenant of resources created without one.
const defaultTenant = "default"

// agentTenant returns the tenant an agent belongs to.
func agentTenant(rec store.AgentRecord) string {
	sp := rec.ActiveSpec()
	if sp.Metadata.Labels != nil {
		if t := sp.Metadata.Labels["tenantId"]; t != "" {
			return t
		}
	}
	return defaultTenant
}

// isOperator reports whether p belongs to the operator (Studio) workspace. An app
// connected to it doesn't: it reaches that one workspace and no server-wide settings.
func (s *Server) isOperator(p enterprise.Principal) bool {
	return p.App == "" && (p.TenantID == "" || p.TenantID == s.Governance.Workspace().ID)
}

// roleInWorkspace returns the role p holds in workspace wsID, and whether p may act
// there at all. Operators hold their role everywhere. A person's session holds the
// role of their membership in wsID; an API key works only in its own workspace.
func (s *Server) roleInWorkspace(p enterprise.Principal, wsID string) (enterprise.Role, bool) {
	if s.isOperator(p) {
		return p.Role, true
	}
	if p.Email != "" {
		return s.Governance.RoleInTenant(wsID, p)
	}
	if wsID == s.ownTenant(p) {
		return p.Role, true
	}
	return "", false
}

// canSeeTenant reports whether p may read resources of the given tenant.
func (s *Server) canSeeTenant(p enterprise.Principal, tenant string) bool {
	if s.isOperator(p) {
		return true
	}
	if tenant == "" {
		tenant = defaultTenant
	}
	return p.TenantID == tenant
}

// tenantFilter returns the tenant a list endpoint must be restricted to, or "" for all.
func (s *Server) tenantFilter(p enterprise.Principal) string {
	if s.isOperator(p) {
		return ""
	}
	return p.TenantID
}

// authorizeWorkspace is authorize plus a check that the caller belongs to the
// Studio workspace, for workspace identity settings (members, keys, SSO).
func (s *Server) authorizeWorkspace(w http.ResponseWriter, r *http.Request, minRole enterprise.Role) (enterprise.Principal, bool) {
	p, ok := s.authorizeUnscoped(w, r, minRole)
	if !ok {
		return enterprise.Principal{}, false
	}
	if !s.isOperator(p) {
		writeErr(w, http.StatusForbidden, "workspace settings are managed by members of the "+s.Governance.Workspace().ID+" workspace")
		return enterprise.Principal{}, false
	}
	return p, true
}

// agentFor authorizes the caller and loads an agent it may see. A missing agent and
// another tenant's agent both answer 404, so ids don't leak across tenants.
func (s *Server) agentFor(w http.ResponseWriter, r *http.Request, id string, minRole enterprise.Role) (store.AgentRecord, enterprise.Principal, bool) {
	p, ok := s.authorize(w, r, minRole)
	if !ok {
		return store.AgentRecord{}, enterprise.Principal{}, false
	}
	rec, found := s.Store.GetAgent(id)
	if !found || !s.canSeeTenant(p, agentTenant(rec)) {
		writeErr(w, http.StatusNotFound, "agent not found")
		return store.AgentRecord{}, enterprise.Principal{}, false
	}
	return rec, p, true
}

// endUserToken returns an end-user JWT carried by the request, if any. JWTs have
// two dots; API keys never do. allowQuery admits ?access_token= for EventSource,
// which can't set headers.
func endUserToken(r *http.Request, allowQuery bool) string {
	for _, v := range []string{
		strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")),
		strings.TrimSpace(r.Header.Get("X-Yaaf-API-Key")),
	} {
		if v != "" && strings.Count(v, ".") == 2 {
			return v
		}
	}
	if allowQuery {
		if v := strings.TrimSpace(r.URL.Query().Get("access_token")); strings.Count(v, ".") == 2 {
			return v
		}
	}
	return ""
}

// claimsAllowAgent reports whether end-user claims cover agentID.
func claimsAllowAgent(c endUserClaims, agentID string) bool {
	if len(c.AgentIDs) == 0 {
		return true
	}
	for _, a := range c.AgentIDs {
		if a == agentID {
			return true
		}
	}
	return false
}

// threadAccess describes who is acting on a thread.
type threadAccess struct {
	Principal enterprise.Principal // zero for end users
	EndUser   string               // set when an end-user JWT authorized the call
	Env       string               // environment an end-user JWT runs against
}

// authorizeThread lets an end user (by JWT) reach their own thread, or a principal
// with minRole reach a thread on an agent of a tenant it can see.
func (s *Server) authorizeThread(w http.ResponseWriter, r *http.Request, threadID string, minRole enterprise.Role, allowQueryToken bool) (store.ThreadRecord, threadAccess, bool) {
	if tok := endUserToken(r, allowQueryToken); tok != "" {
		claims, ok := s.endUser(w, tok)
		if !ok {
			return store.ThreadRecord{}, threadAccess{}, false
		}
		tr, found := s.Store.GetThread(threadID)
		if !found || tr.User() != claims.user() || !claimsAllowAgent(claims, tr.AgentID) {
			writeErrCode(w, http.StatusNotFound, codeNotFound, "thread not found")
			return store.ThreadRecord{}, threadAccess{}, false
		}
		return tr, threadAccess{EndUser: claims.Sub, Env: claims.environment()}, true
	}
	p, ok := s.authorize(w, r, minRole)
	if !ok {
		return store.ThreadRecord{}, threadAccess{}, false
	}
	tr, found := s.Store.GetThread(threadID)
	if !found {
		writeErrCode(w, http.StatusNotFound, codeNotFound, "thread not found")
		return store.ThreadRecord{}, threadAccess{}, false
	}
	if rec, ok := s.Store.GetAgent(tr.AgentID); ok && !s.canSeeTenant(p, agentTenant(rec)) {
		writeErrCode(w, http.StatusNotFound, codeNotFound, "thread not found")
		return store.ThreadRecord{}, threadAccess{}, false
	} else if !ok && !s.isOperator(p) {
		writeErrCode(w, http.StatusNotFound, codeNotFound, "thread not found")
		return store.ThreadRecord{}, threadAccess{}, false
	}
	return tr, threadAccess{Principal: p}, true
}

// authorizeRun is authorizeThread for a run record.
func (s *Server) authorizeRun(w http.ResponseWriter, r *http.Request, runID string, minRole enterprise.Role) (RunRecord, bool) {
	rec, ok := s.getRun(runID)
	if !ok {
		// Authenticate first so unauthenticated callers get 401, not a run-id oracle.
		if endUserToken(r, false) == "" {
			if _, ok := s.authorize(w, r, minRole); !ok {
				return RunRecord{}, false
			}
		}
		writeErrCode(w, http.StatusNotFound, codeNotFound, "run not found")
		return RunRecord{}, false
	}
	if _, _, ok := s.authorizeThread(w, r, rec.ThreadID, minRole, false); !ok {
		return RunRecord{}, false
	}
	return rec, true
}

// runFor leaves out what is only for the team, where an agent looks, if an end user asks.
func runFor(r *http.Request, rec RunRecord) RunRecord {
	if endUserToken(r, false) != "" {
		rec.Knowledge, rec.Repositories = nil, nil
	}
	return rec
}

// runVisible reports whether p may see a run.
func (s *Server) runVisible(p enterprise.Principal, rec RunRecord) bool {
	if s.isOperator(p) {
		return true
	}
	t := rec.TenantID
	if t == "" {
		t = defaultTenant
	}
	return t == p.TenantID
}

// threadVisible reports whether p may see a thread.
func (s *Server) threadVisible(p enterprise.Principal, tr store.ThreadRecord, tenants map[string]string) bool {
	if s.isOperator(p) {
		return true
	}
	t, ok := tenants[tr.AgentID]
	if !ok {
		if rec, found := s.Store.GetAgent(tr.AgentID); found {
			t = agentTenant(rec)
		}
		tenants[tr.AgentID] = t
	}
	return t == p.TenantID
}
