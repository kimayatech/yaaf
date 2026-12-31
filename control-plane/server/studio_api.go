package server

// Studio console API: identity (SSO sessions, /v1/me), workspace settings, members,
// API keys, and the list/filter endpoints that back Studio's tables and dashboards.

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/protocol"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func queryInt(r *http.Request, key string, def, max int) int {
	v, err := strconv.Atoi(r.URL.Query().Get(key))
	if err != nil || v < 0 {
		return def
	}
	if max > 0 && v > max {
		return max
	}
	return v
}

func queryTime(r *http.Request, key string) time.Time {
	v := r.URL.Query().Get(key)
	if v == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t
	}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		return t
	}
	return time.Time{}
}

func paginate[T any](items []T, offset, limit int) []T {
	if offset >= len(items) {
		return []T{}
	}
	items = items[offset:]
	if limit > 0 && limit < len(items) {
		items = items[:limit]
	}
	return items
}

// requestOrigin derives the externally visible scheme://host of the request. The
// X-Forwarded-* headers are honoured only when TrustProxyHeaders is on, because any
// client can send them; trusting them by default lets a caller choose the SSO
// redirect URI.
func (s *Server) requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	host := r.Host
	if s.TrustProxyHeaders {
		if p := firstHeaderValue(r, "X-Forwarded-Proto"); p == "https" || p == "http" {
			scheme = p
		}
		if h := firstHeaderValue(r, "X-Forwarded-Host"); h != "" {
			host = h
		}
	}
	return scheme + "://" + host
}

func (s *Server) isSecure(r *http.Request) bool {
	return r.TLS != nil || (s.TrustProxyHeaders && firstHeaderValue(r, "X-Forwarded-Proto") == "https")
}

// firstHeaderValue returns the first comma-separated value of a header, trimmed.
func firstHeaderValue(r *http.Request, name string) string {
	v, _, _ := strings.Cut(r.Header.Get(name), ",")
	return strings.TrimSpace(v)
}

// ssoStateCookie binds an SSO login to the browser that started it, so an attacker
// can't complete a login in someone else's browser (login CSRF).
const ssoStateCookie = "yaaf_sso_state"

// ---------------------------------------------------------------------------
// Identity
// ---------------------------------------------------------------------------

func (s *Server) ssoPublic() map[string]any {
	c := s.Governance.SSO()
	name := c.DisplayName
	if name == "" && c.Protocol != "saml" && strings.TrimRight(c.Issuer, "/") == "https://accounts.google.com" {
		name = "Google"
	}
	return map[string]any{
		"enabled":     c.Enabled,
		"protocol":    c.Protocol,
		"displayName": name,
		"enforceSso":  c.EnforceSSO,
		"openSignup":  c.OpenSignup,
		// Some organization signs its people in with its own provider.
		"orgSso": s.Governance.AnyOrgSSO(),
	}
}

// GET /v1/me — who is calling, in which workspace, and how they authenticated.
func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, method, ok := s.Governance.AuthenticateMethod(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "sign in required",
			"sso":   s.ssoPublic(),
		})
		return
	}
	name := p.Subject
	email := ""
	if strings.Contains(p.Subject, "@") {
		email = p.Subject
	}
	if sess, ok := s.Governance.SessionFromRequest(r); ok && method == enterprise.AuthMethodSession {
		email = sess.Email
		if sess.Name != "" {
			name = sess.Name
		}
	}
	if method == enterprise.AuthMethodLocal {
		name = "Local developer"
	}
	// An unusable workspace selection falls back to the caller's own workspace here, so
	// Studio can notice and clear a stale choice instead of failing to load.
	isOp := s.isOperator(p)
	current, role, err := s.selectWorkspace(r, p)
	if err != nil {
		current = s.ownTenant(p)
		role, ok = s.roleInWorkspace(p, current)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error": "you no longer have access to this workspace; sign in again",
				"sso":   s.ssoPublic(),
			})
			return
		}
	}
	p.Role = role
	if current != s.ownTenant(p) {
		p.TenantID = current
	}
	invitations := []enterprise.Invitation{}
	if p.Email != "" {
		invitations = s.Governance.ListInvitations(p)
	}
	wsRec := s.workspaceRecord(current)
	accountPage := s.accountPageLabel(p, wsRec.OrgID)
	writeJSON(w, http.StatusOK, map[string]any{
		"principal":    p,
		"name":         name,
		"email":        email,
		"authMethod":   method,
		"isOperator":   isOp,
		"isOrgAdmin":   isOp || s.Governance.IsOrgAdmin(wsRec.OrgID, p),
		"invitations":  invitations,
		"orgId":        wsRec.OrgID,
		"workspace":    wsRec,
		"sso":          s.ssoPublic(),
		"environment":  s.Environment,
		"accountPage":  accountPage,
		"organization": s.myOrganization(wsRec.OrgID, accountPage != ""),
	})
}

// myOrganization is the active workspace's organization as its people see it: nil for the
// operator's own and those without a record.
func (s *Server) myOrganization(orgID string, seesAccount bool) map[string]any {
	org, ok := s.Governance.OrganizationByID(orgID)
	if !ok || org.PrimaryWorkspaceID == "" || s.operatorOrg(orgID) {
		return nil
	}
	out := map[string]any{"name": org.Name, "namePending": org.NamePending}
	if seesAccount && org.Account != nil {
		out["account"] = org.Account
	}
	return out
}

// GET /v1/auth/sso — public summary (or full redacted config for admins).
// PUT /v1/auth/sso — admin: update SSO settings.
func (s *Server) handleSSOConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if p, ok := s.Governance.Authenticate(r); ok && s.Governance.RequireRole(p, enterprise.RoleAdmin) && s.isOperator(p) {
			out := s.Governance.SSO().Redacted()
			origin := s.requestOrigin(r)
			out["samlServiceProvider"] = map[string]any{
				"entityId":    origin + enterprise.SAMLMetadataPath,
				"acsUrl":      origin + enterprise.SAMLACSPath,
				"metadataUrl": origin + enterprise.SAMLMetadataPath,
			}
			out["oidcRedirectUrl"] = s.ssoRedirectURI(r, s.Governance.SSO())
			writeJSON(w, http.StatusOK, out)
			return
		}
		writeJSON(w, http.StatusOK, s.ssoPublic())
	case http.MethodPut:
		p, ok := s.authorizeWorkspace(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		var cfg enterprise.SSOConfig
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		// Enforcing SSO makes this a production deployment; refuse while the
		// vault encrypts with the public development key, which the startup
		// check would otherwise only catch at the next restart.
		if cfg.Enabled && cfg.EnforceSSO && s.Vault != nil && s.Vault.UsesDevKey() {
			writeErr(w, http.StatusConflict, "cannot enforce SSO while YAAF_VAULT_SECRET is unset: stored keys would be encrypted with the public development key. Set YAAF_VAULT_SECRET to a long random value, restart, then enable enforcement.")
			return
		}
		if cfg.OpenSignup {
			if err := s.OpenSignupError(); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		saved, err := s.Governance.UpdateSSO(cfg)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "sso.updated", "sso", map[string]any{
			"enabled": saved.Enabled, "protocol": saved.Protocol, "issuer": saved.Issuer,
			"enforceSso": saved.EnforceSSO, "openSignup": saved.OpenSignup, "allowedDomains": saved.Domains,
		})
		writeJSON(w, http.StatusOK, saved.Redacted())
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) ssoRedirectURI(r *http.Request, cfg enterprise.SSOConfig) string {
	if cfg.RedirectURL != "" {
		return cfg.RedirectURL
	}
	return s.requestOrigin(r) + "/v1/auth/sso/callback"
}

func signInErrorRedirect(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, "/signin?error="+url.QueryEscape(msg), http.StatusFound)
}

// GET /v1/auth/sso/start?returnTo=/agents — begins an SSO login. With ?email= it goes
// to the provider of the organization that has verified the address's domain.
func (s *Server) handleSSOStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	cfg := s.Governance.SSO()
	if email := r.URL.Query().Get("email"); email != "" {
		if org := s.Governance.OrgForEmail(email); org != "" {
			http.Redirect(w, r, enterprise.SSOPath(org, "start")+"?returnTo="+url.QueryEscape(r.URL.Query().Get("returnTo")), http.StatusFound)
			return
		}
		signInErrorRedirect(w, r, "No organization uses single sign-on for that email address.")
		return
	}
	if !cfg.Enabled {
		signInErrorRedirect(w, r, "Single sign-on is not enabled for this workspace.")
		return
	}
	var authURL, state string
	var err error
	if cfg.Protocol == "saml" {
		authURL, state, err = s.SAML.Start(r.Context(), cfg, s.requestOrigin(r), r.URL.Query().Get("returnTo"))
	} else {
		authURL, state, err = s.OIDC.AuthURL(r.Context(), cfg, s.ssoRedirectURI(r, cfg), r.URL.Query().Get("returnTo"))
	}
	if err != nil {
		signInErrorRedirect(w, r, "Couldn't reach the identity provider: "+err.Error())
		return
	}
	s.redirectToIdP(w, r, authURL, state)
}

// redirectToIdP binds the login to this browser and sends it to the provider.
func (s *Server) redirectToIdP(w http.ResponseWriter, r *http.Request, authURL, state string) {
	http.SetCookie(w, &http.Cookie{
		Name:     ssoStateCookie,
		Value:    state,
		Path:     "/v1/auth/sso",
		HttpOnly: true,
		Secure:   s.isSecure(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   600,
	})
	http.Redirect(w, r, authURL, http.StatusFound)
}

// GET /v1/auth/sso/callback?code=&state= — completes the login and sets the session cookie.
func (s *Server) handleSSOCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		msg := e
		if d := q.Get("error_description"); d != "" {
			msg = d
		}
		signInErrorRedirect(w, r, "The identity provider returned an error: "+msg)
		return
	}
	cfg := s.Governance.SSO()
	if !cfg.Enabled || cfg.Protocol != "oidc" {
		signInErrorRedirect(w, r, "Single sign-on is not enabled for this workspace.")
		return
	}
	browserState := s.clearSSOStateCookie(w, r)
	ident, returnTo, err := s.OIDC.Exchange(r.Context(), cfg, q.Get("state"), browserState, q.Get("code"))
	if err != nil {
		signInErrorRedirect(w, r, err.Error())
		return
	}
	s.completeSSOLogin(w, r, enterprise.SSOIdentity{
		Issuer: ident.Issuer, Subject: ident.Subject, Email: ident.Email, Name: ident.Name,
	}, returnTo)
}

// completeSSOLogin signs in a verified IdP identity and sets the session cookie.
func (s *Server) completeSSOLogin(w http.ResponseWriter, r *http.Request, ident enterprise.SSOIdentity, returnTo string) {
	res, err := s.Governance.SignInSSOIdentityWithMeta(ident)
	var own *enterprise.OrgSSORequiredError
	if errors.As(err, &own) {
		http.Redirect(w, r, enterprise.SSOPath(own.OrgID, "start")+"?returnTo="+url.QueryEscape(returnTo), http.StatusFound)
		return
	}
	if errors.Is(err, enterprise.ErrChooseInvitation) {
		s.askToJoin(w, r, ident, returnTo)
		return
	}
	if err != nil {
		signInErrorRedirect(w, r, err.Error())
		return
	}
	s.announceSignup(res)
	s.openBrowserSession(w, r, res.Session, returnTo)
}

func (s *Server) announceSignup(res enterprise.SignInResult) {
	if res.SignedUp {
		s.emitWebhook(enterprise.WebhookMemberSignedUp, defaultTenant, map[string]any{
			"memberId":      res.Member.ID,
			"email":         res.Member.Email,
			"name":          res.Member.Name,
			"workspaceId":   res.Workspace.ID,
			"workspaceName": res.Workspace.Name,
			"orgId":         res.Workspace.OrgID,
			"role":          res.Member.Role,
			"source":        res.Member.Source,
			"signedUpAt":    res.Member.CreatedAt,
		})
	}
}

// openBrowserSession sets the session cookie and sends the browser to returnTo.
func (s *Server) openBrowserSession(w http.ResponseWriter, r *http.Request, sess *enterprise.Session, returnTo string) {
	s.setSessionCookie(w, r, sess)
	http.Redirect(w, r, returnTo, http.StatusFound)
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, sess *enterprise.Session) {
	http.SetCookie(w, &http.Cookie{
		Name:     enterprise.SessionCookieName,
		Value:    sess.ID,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.isSecure(r),
		SameSite: http.SameSiteLaxMode,
		Expires:  sess.ExpiresAt,
	})
}

func (s *Server) clearSSOStateCookie(w http.ResponseWriter, r *http.Request) string {
	browserState := ""
	if c, err := r.Cookie(ssoStateCookie); err == nil {
		browserState = c.Value
	}
	http.SetCookie(w, &http.Cookie{
		Name: ssoStateCookie, Value: "", Path: "/v1/auth/sso", HttpOnly: true,
		Secure: s.isSecure(r), SameSite: http.SameSiteLaxMode, MaxAge: -1,
	})
	return browserState
}

// GET /v1/auth/sso/saml/metadata — the SP metadata to register with the IdP.
func (s *Server) handleSAMLMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	s.writeSAMLMetadata(w, r, s.SAML, "")
}

func (s *Server) writeSAMLMetadata(w http.ResponseWriter, r *http.Request, sp *enterprise.SAMLProvider, org string) {
	b, err := sp.Metadata(s.requestOrigin(r), org)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/samlmetadata+xml")
	if r.URL.Query().Get("download") != "" {
		w.Header().Set("Content-Disposition", `attachment; filename="yaaf-saml-metadata.xml"`)
	}
	_, _ = w.Write(b)
}

// POST /v1/auth/sso/saml/acs — the IdP posts the signed SAML response here.
func (s *Server) handleSAMLACS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	cfg := s.Governance.SSO()
	if !cfg.Enabled || cfg.Protocol != "saml" {
		signInErrorRedirect(w, r, "Single sign-on is not enabled for this workspace.")
		return
	}
	s.answerSAML(w, r, s.SAML, cfg)
}

// answerSAML checks the provider's response and moves on to the finish address.
func (s *Server) answerSAML(w http.ResponseWriter, r *http.Request, sp *enterprise.SAMLProvider, cfg enterprise.SSOConfig) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		signInErrorRedirect(w, r, "The identity provider's response could not be read.")
		return
	}
	token, err := sp.ACS(r, cfg, s.requestOrigin(r))
	if err != nil {
		signInErrorRedirect(w, r, err.Error())
		return
	}
	http.Redirect(w, r, enterprise.SSOPath(cfg.Org, "saml/finish")+"?t="+url.QueryEscape(token), http.StatusSeeOther)
}

// GET /v1/auth/sso/saml/finish?t= — binds the verified response to this browser and signs in.
func (s *Server) handleSAMLFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	browserState := s.clearSSOStateCookie(w, r)
	ident, returnTo, err := s.SAML.Finish("", r.URL.Query().Get("t"), browserState)
	if err != nil {
		signInErrorRedirect(w, r, err.Error())
		return
	}
	s.completeSSOLogin(w, r, ident, returnTo)
}

// POST /v1/auth/logout — ends the browser session.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if c, err := r.Cookie(enterprise.SessionCookieName); err == nil && c.Value != "" {
		if sess, ok := s.Governance.SessionFromRequest(r); ok {
			s.Governance.RecordAudit(sess.Principal, "auth.signed_out", sess.Email, nil)
		}
		s.Governance.EndSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     enterprise.SessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.isSecure(r),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"status": "signed_out"})
}

// ---------------------------------------------------------------------------
// Workspace
// ---------------------------------------------------------------------------

func (s *Server) handleWorkspace(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		_, current, ok := s.authorizeSelected(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, s.workspaceRecord(current))
	case http.MethodPut, http.MethodPatch:
		p, current, ok := s.authorizeSelected(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		// Settings can only be saved for a workspace that exists; otherwise a
		// stray X-Yaaf-Workspace header would create a ghost workspace.
		if !s.workspaceExists(current) {
			writeErr(w, http.StatusNotFound, "workspace "+current+" not found")
			return
		}
		var body enterprise.Workspace
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		// Fields left out of the body (nil pointers, empty strings) keep their
		// stored values, so saving limits never resets retention.
		body.ID = current
		body.OrgID = s.workspaceRecord(current).OrgID
		if err := s.checkDefaultCluster(current, body.DefaultClusterID); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		ws, err := s.Governance.UpdateWorkspaceByID(current, body)
		if errors.Is(err, enterprise.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "workspace "+current+" not found")
			return
		}
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "workspace.updated", ws.ID, map[string]any{
			"name": ws.Name, "defaultHarness": ws.DefaultHarness, "defaultModel": ws.DefaultModel, "retentionDays": ws.RetentionDays, "defaultClusterId": ws.DefaultClusterID, "endUserLimits": ws.EndUserLimits, "monthlyBudgetUsd": ws.MonthlyBudgetUSD, "accountLimits": ws.AccountLimits,
		})
		writeJSON(w, http.StatusOK, ws)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// GET /v1/workspaces — workspaces the caller can switch to.
// ---------------------------------------------------------------------------
// Members
// ---------------------------------------------------------------------------

func (s *Server) handleMembers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		p, ok := s.authorize(w, r, enterprise.RoleViewer)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"members": s.Governance.ListMembersForTenant(s.ownTenant(p))})
	case http.MethodPost:
		p, ok := s.authorize(w, r, enterprise.RoleAdmin)
		if !ok {
			return
		}
		var body struct {
			Email string          `json:"email"`
			Name  string          `json:"name"`
			Role  enterprise.Role `json:"role"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		tenant := s.ownTenant(p)
		maxPeople, unlock, err := s.addingPeople(r.Context(), tenant)
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		defer unlock()
		m, err := s.Governance.InviteMemberWithLimit(tenant, body.Email, body.Name, body.Role, p.Subject, maxPeople)
		if errors.Is(err, enterprise.ErrMemberLimit) {
			writeLimitErr(w, memberErrStatus(err), err)
			return
		}
		if err != nil {
			writeErr(w, memberErrStatus(err), err.Error())
			return
		}
		s.Governance.RecordAudit(p, "member.invited", m.ID, map[string]any{"email": m.Email, "role": m.Role})
		if m.Status == "invited" {
			s.announceInvitation(p, m)
		}
		writeJSON(w, http.StatusCreated, m)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleMemberByID(w http.ResponseWriter, r *http.Request) {
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/members/"), "/")
	if id == "" || strings.Contains(id, "/") {
		writeErr(w, http.StatusNotFound, "member id required")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	tenant := s.ownTenant(p)
	switch r.Method {
	case http.MethodPatch, http.MethodPut:
		var body struct {
			Role enterprise.Role `json:"role"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		m, err := s.Governance.UpdateMemberRoleForTenant(tenant, id, body.Role)
		if err != nil {
			writeErr(w, memberErrStatus(err), err.Error())
			return
		}
		s.Governance.RecordAudit(p, "member.role_changed", m.ID, map[string]any{"email": m.Email, "role": m.Role})
		writeJSON(w, http.StatusOK, m)
	case http.MethodDelete:
		if err := s.Governance.RemoveMemberForTenant(tenant, id); err != nil {
			writeErr(w, memberErrStatus(err), err.Error())
			return
		}
		s.Governance.RecordAudit(p, "member.removed", id, nil)
		writeJSON(w, http.StatusOK, map[string]any{"status": "removed"})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// GET  /v1/invitations — workspaces the signed-in person has been invited to.
// POST /v1/invitations/{id}/accept — join one.
// POST /v1/invitations/{id}/decline — turn one down.
//
// Anyone with a workspace can invite any email address, so an invitation gives the
// person nothing, and moves them nowhere, until they accept it.
func (s *Server) handleInvitations(w http.ResponseWriter, r *http.Request) {
	p, ok := s.Governance.Authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "sign in required")
		return
	}
	if p.Email == "" {
		writeErr(w, http.StatusForbidden, "invitations belong to people: sign in to Studio to answer them")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/invitations"), "/")
	if rest == "" {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"invitations": s.Governance.ListInvitations(p)})
		return
	}
	id, action, _ := strings.Cut(rest, "/")
	if action != "accept" && action != "decline" {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	answer, past := s.Governance.AcceptInvitation, "accepted"
	if action == "decline" {
		answer, past = s.Governance.DeclineInvitation, "declined"
	}
	m, err := answer(p, id)
	if err != nil {
		writeErr(w, memberErrStatus(err), "invitation not found")
		return
	}
	// The workspace that invited them sees the answer in its own audit log.
	s.Governance.RecordAudit(enterprise.Principal{TenantID: m.TenantID, Subject: m.Email, Role: m.Role},
		"member.invitation_"+past, m.ID, map[string]any{"email": m.Email, "role": m.Role})
	writeJSON(w, http.StatusOK, map[string]any{"status": past, "workspaceId": m.TenantID, "role": m.Role})
}

func memberErrStatus(err error) int {
	switch {
	case errors.Is(err, enterprise.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, enterprise.ErrLastAdmin), errors.Is(err, enterprise.ErrMemberLimit):
		return http.StatusConflict
	default:
		return http.StatusBadRequest
	}
}

// ---------------------------------------------------------------------------
// API keys
// ---------------------------------------------------------------------------

func (s *Server) handleAPIKeys(w http.ResponseWriter, r *http.Request) {
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	tenant := s.ownTenant(p)
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"keys": s.Governance.ListAPIKeysForTenant(tenant)})
	case http.MethodPost:
		var body struct {
			Name string          `json:"name"`
			Role enterprise.Role `json:"role"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		k, secret, err := s.Governance.CreateAPIKeyForTenant(tenant, body.Name, body.Role, p.Subject)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.Governance.RecordAudit(p, "api_key.created", k.ID, map[string]any{"name": k.Name, "role": k.Role, "prefix": k.Prefix})
		writeJSON(w, http.StatusCreated, map[string]any{"key": k, "secret": secret})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleAPIKeyByID(w http.ResponseWriter, r *http.Request) {
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/api-keys/"), "/")
	if r.Method != http.MethodDelete {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	if err := s.Governance.RevokeAPIKeyForTenant(s.ownTenant(p), id); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	s.Governance.RecordAudit(p, "api_key.revoked", id, nil)
	writeJSON(w, http.StatusOK, map[string]any{"status": "revoked"})
}

// ---------------------------------------------------------------------------
// Threads, runs, audit, usage, channels
// ---------------------------------------------------------------------------

// ThreadSummary is the list view of a thread (messages omitted unless view=full).
type ThreadSummary struct {
	store.ThreadRecord
	Channel      string `json:"channel"`
	MessageCount int    `json:"messageCount"`
	LastMessage  string `json:"lastMessage,omitempty"`
}

// GET /v1/threads?agentId=&endUserId=&accountId=&channel=&q=&limit=&offset=&view=full
func (s *Server) listThreads(w http.ResponseWriter, r *http.Request, p enterprise.Principal) {
	q := r.URL.Query()
	tenants := map[string]string{}
	agentID := q.Get("agentId")
	endUser := strings.ToLower(q.Get("endUserId"))
	account := q.Get("accountId")
	channel := q.Get("channel")
	search := strings.ToLower(strings.TrimSpace(q.Get("q")))
	full := q.Get("view") == "full"

	all := s.Store.ListThreads()
	matches := make([]ThreadSummary, 0, len(all))
	for i := len(all) - 1; i >= 0; i-- { // newest first
		t := all[i]
		if (agentID != "" && t.AgentID != agentID) || (account != "" && t.AccountID != account) {
			continue
		}
		if !s.threadVisible(p, t, tenants) {
			continue
		}
		if endUser != "" && !strings.Contains(strings.ToLower(t.EndUserID), endUser) {
			continue
		}
		ch := "web"
		if s.Channels != nil {
			if c := s.Channels.ChannelForThread(t.ID); c != "" {
				ch = c
			}
		}
		if channel != "" && ch != channel {
			continue
		}
		if search != "" && !strings.Contains(strings.ToLower(t.ID), search) && !strings.Contains(strings.ToLower(t.EndUserID), search) {
			continue
		}
		t.Messages = nil
		matches = append(matches, ThreadSummary{ThreadRecord: t, Channel: ch})
	}
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].UpdatedAt.After(matches[j].UpdatedAt) })
	total := len(matches)
	limit := queryInt(r, "limit", 0, 500)
	offset := queryInt(r, "offset", 0, 0)
	page := paginate(matches, offset, limit)
	ids := make([]string, len(page))
	for i := range page {
		ids[i] = page[i].ID
	}
	previews, err := s.Store.ThreadPreviews(ids)
	if err != nil {
		log.Printf("threads: reading previews: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not read the threads' messages; try again")
		return
	}
	var messages map[string][]protocol.CanonicalMessage
	if full {
		if messages, err = s.Store.ThreadMessages(ids...); err != nil {
			log.Printf("threads: reading messages: %v", err)
			writeErr(w, http.StatusInternalServerError, "could not read the threads' messages; try again")
			return
		}
	}
	for i := range page {
		page[i].Messages = messages[page[i].ID]
		tp := previews[page[i].ID]
		page[i].MessageCount, page[i].LastMessage = tp.MessageCount, truncate(tp.LastMessage, 160)
	}
	writeJSON(w, http.StatusOK, map[string]any{"threads": page, "total": total})
}

// GET /v1/runs?agentId=&accountId=&threadId=&clusterId=&status=&harness=&sort=newest|oldest|cost|duration&limit=&offset=
func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	q := r.URL.Query()
	switch q.Get("status") {
	case "", "running", "completed", "failed", "cancelled":
	default:
		writeErr(w, http.StatusBadRequest, "status must be running, completed, failed or cancelled")
		return
	}
	sortBy := q.Get("sort")
	switch sortBy {
	case "", "newest", "oldest", "cost", "duration":
	default:
		writeErr(w, http.StatusBadRequest, "sort must be newest, oldest, cost or duration")
		return
	}
	all := s.listRuns()
	runs := make([]RunRecord, 0, len(all))
	for _, rec := range all {
		if !s.runVisible(p, rec) {
			continue
		}
		if v := q.Get("agentId"); v != "" && rec.AgentID != v {
			continue
		}
		if v := q.Get("accountId"); v != "" && rec.AccountID != v {
			continue
		}
		if v := q.Get("threadId"); v != "" && rec.ThreadID != v {
			continue
		}
		if v := q.Get("clusterId"); v != "" && rec.ClusterID != v {
			continue
		}
		if v := q.Get("status"); v != "" && rec.Status != v {
			continue
		}
		if v := q.Get("harness"); v != "" && rec.Harness != v {
			continue
		}
		runs = append(runs, rec)
	}
	sort.SliceStable(runs, func(i, j int) bool {
		switch sortBy {
		case "oldest":
			return runs[i].CreatedAt.Before(runs[j].CreatedAt)
		case "cost":
			return runs[i].CostUSD > runs[j].CostUSD
		case "duration":
			return runs[i].DurationMs > runs[j].DurationMs
		}
		return runs[i].CreatedAt.After(runs[j].CreatedAt)
	})
	total := len(runs)
	writeJSON(w, http.StatusOK, map[string]any{
		"runs":  paginate(runs, queryInt(r, "offset", 0, 0), queryInt(r, "limit", 100, 1000)),
		"total": total,
	})
}

// GET /v1/audit?actor=&action=&resource=&since=&until=&limit=&offset=&format=csv
func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleAdmin)
	if !ok {
		return
	}
	q := r.URL.Query()
	role := enterprise.Role(q.Get("role"))
	switch role {
	case "", enterprise.RoleAdmin, enterprise.RoleDeveloper, enterprise.RoleViewer, enterprise.RoleMetering:
	default:
		writeErr(w, http.StatusBadRequest, "role must be admin, developer, viewer or metering")
		return
	}
	csvOut := q.Get("format") == "csv"
	limit := queryInt(r, "limit", 50, 1000)
	if csvOut {
		limit = queryInt(r, "limit", 0, 0)
	}
	entries, total := s.Governance.QueryAudit(enterprise.AuditQuery{
		Tenant:   s.tenantFilter(p),
		Role:     role,
		Actor:    q.Get("actor"),
		Action:   q.Get("action"),
		Resource: q.Get("resource"),
		Since:    queryTime(r, "since"),
		Until:    queryTime(r, "until"),
		Limit:    limit,
		Offset:   queryInt(r, "offset", 0, 0),
	})
	if csvOut {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="yaaf-audit-%s.csv"`, time.Now().UTC().Format("20060102-150405")))
		cw := csv.NewWriter(w)
		_ = cw.Write([]string{"timestamp", "actor", "role", "action", "resource", "tenant", "details"})
		for _, e := range entries {
			details := ""
			if len(e.Details) > 0 {
				b, _ := json.Marshal(e.Details)
				details = string(b)
			}
			_ = cw.Write([]string{e.Timestamp.Format(time.RFC3339), csvSafe(e.Actor), string(e.Role), e.Action, csvSafe(e.ResourceID), e.TenantID, csvSafe(details)})
		}
		cw.Flush()
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "total": total})
}

// csvSafe neutralises spreadsheet formula injection in exported cells.
func csvSafe(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		return "'" + v
	}
	return v
}

// GET /v1/metering/timeseries?groupBy=agent|harness|model|cluster|account&bucket=hour|day&since=&agentId=&accountId=
func (s *Server) handleMeteringTimeseries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	q := r.URL.Query()
	bucket := time.Hour
	switch q.Get("bucket") {
	case "minute":
		bucket = time.Minute
	case "day":
		bucket = 24 * time.Hour
	}
	groupBy := q.Get("groupBy")
	switch groupBy {
	case "", "agent", "harness", "model", "cluster", "account":
	default:
		writeErr(w, http.StatusBadRequest, "groupBy must be agent, harness, model, cluster or account")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"groupBy": groupBy,
		"bucket":  bucket.String(),
		"points": s.Governance.UsageTimeseries(enterprise.UsageQuery{
			GroupBy: groupBy,
			Bucket:  bucket,
			Since:   queryTime(r, "since"),
			AgentID: q.Get("agentId"),
			Account: q.Get("accountId"),
			Tenant:  s.tenantFilter(p),
		}),
	})
}

// GET /v1/channels — the Slack and Teams integrations of the selected workspace.
func (s *Server) handleChannelsStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.authorize(w, r, enterprise.RoleViewer)
	if !ok {
		return
	}
	web := 0
	tenants := map[string]string{}
	for _, t := range s.Store.ListThreads() {
		if s.Channels.ChannelForThread(t.ID) == "" && s.threadVisible(p, t, tenants) {
			web++
		}
	}
	s.RestoreChannels()
	status := s.Channels.Status(s.ownTenant(p))
	writeJSON(w, http.StatusOK, map[string]any{
		"channels": append([]any{map[string]any{"channel": "web", "configured": true, "threads": web}}, toAny(status)...),
	})
}

func toAny[T any](in []T) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}
