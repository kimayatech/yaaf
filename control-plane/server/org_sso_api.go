package server

// Single sign-on and SCIM that an organization's admins set up for their own people.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// ---------------------------------------------------------------------------
// Reaching the identity provider
// ---------------------------------------------------------------------------

// idpTransport calls addresses that an organization's admin chose: public https ones
// only, unless AllowPrivateProbes, and never reading more than an answer needs.
type idpTransport struct {
	s               *Server
	public, private http.RoundTripper
}

const (
	maxIdPAnswer      = 2 << 20
	maxOrgSSOSettings = 512 << 10 // every instance keeps all organizations' settings in memory
)

func (s *Server) idpClient() *http.Client {
	c := newGuardedClient(false, "identity provider", 10*time.Second)
	c.Transport = &idpTransport{s: s, public: c.Transport, private: newGuardedClient(true, "", 0).Transport}
	return c
}

func (t *idpTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rt := t.public
	if t.s.AllowPrivateProbes {
		rt = t.private
	} else if r.URL.Scheme != "https" {
		return nil, errors.New("the identity provider's address must use https")
	}
	resp, err := rt.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.LimitReader(resp.Body, maxIdPAnswer), resp.Body}
	return resp, nil
}

// ---------------------------------------------------------------------------
// Settings
// ---------------------------------------------------------------------------

// authorizeOrg admits the organization's own admins, signed in as people, and
// operator admins. It returns the caller as a principal of the primary workspace, so
// the organization finds the change in its audit log.
func (s *Server) authorizeOrg(w http.ResponseWriter, r *http.Request) (enterprise.Principal, enterprise.Organization, bool) {
	none := func() (enterprise.Principal, enterprise.Organization, bool) {
		return enterprise.Principal{}, enterprise.Organization{}, false
	}
	p, ok := s.Governance.Authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "missing or invalid API key")
		return none()
	}
	id := r.PathValue("org")
	operator := s.isOperator(p)
	if operator {
		if !s.requireRole(w, p, enterprise.RoleAdmin) {
			return none()
		}
	} else if !s.Governance.IsOrgAdmin(id, p) {
		writeErr(w, http.StatusForbidden, "only admins of the organization, signed in to Studio, can change its settings")
		return none()
	}
	org, found := s.Governance.OrganizationByID(id)
	if id == enterprise.DefaultOrgID || (found && org.PrimaryWorkspaceID == "") {
		writeErr(w, http.StatusBadRequest, "the operator's own organization can't be changed here; its single sign-on is at /v1/auth/sso")
		return none()
	}
	if !found {
		writeErr(w, http.StatusNotFound, "organization not found")
		return none()
	}
	if !operator {
		p.Role = enterprise.RoleAdmin
	}
	p.TenantID = org.PrimaryWorkspaceID
	return p, org, true
}

// orgSecretName is under the prefix that Vault.PurgeTenant removes with the primary
// workspace, which goes together with the organization.
func orgSecretName(org enterprise.Organization) string {
	return "__tenant:" + org.PrimaryWorkspaceID + ":sso:client-secret"
}

// editingOrgSSO runs edit alone across instances, on settings that are up to date.
func (s *Server) editingOrgSSO(r *http.Request, edit func() (enterprise.OrgSSO, error)) (enterprise.OrgSSO, error) {
	unlock, err := s.Broker.LockThread(r.Context(), "org-sso")
	if err != nil {
		return enterprise.OrgSSO{}, errOrgSSOStore
	}
	defer unlock()
	if err := s.Governance.Reload(); err != nil {
		log.Printf("organization sso: %v", err)
		return enterprise.OrgSSO{}, errOrgSSOStore
	}
	return edit()
}

var errOrgSSOStore = errors.New("the settings store is unavailable; try again")

func writeOrgSSOErr(w http.ResponseWriter, err error) {
	code := http.StatusBadRequest
	switch {
	case errors.Is(err, errOrgSSOStore):
		code = http.StatusServiceUnavailable
	case errors.Is(err, enterprise.ErrNotFound):
		code = http.StatusNotFound
	case errors.Is(err, enterprise.ErrDomainTaken), errors.Is(err, enterprise.ErrSSOEnforced):
		code = http.StatusConflict
	}
	writeErr(w, code, err.Error())
}

func (s *Server) writeOrgSSO(w http.ResponseWriter, r *http.Request, status int, org enterprise.Organization, c enterprise.OrgSSO) {
	out := c.Redacted()
	for _, operatorOnly := range []string{"allowedDomains", "openSignup", "redirectUrl"} {
		delete(out, operatorOnly)
	}
	domains := make([]map[string]any, 0, len(c.OwnDomains))
	for _, d := range c.OwnDomains {
		domains = append(domains, map[string]any{
			"domain": d.Domain, "verified": d.VerifiedAt != nil, "verifiedAt": d.VerifiedAt,
			"recordName": d.RecordName(), "recordValue": d.RecordValue(),
		})
	}
	origin := s.requestOrigin(r)
	at := func(endpoint string) string { return origin + enterprise.SSOPath(org.ID, endpoint) }
	out["clientSecretSet"] = c.ClientSecretSet
	out["domains"] = domains
	out["signInUrl"] = at("start")
	out["oidcRedirectUrl"] = at("callback")
	out["samlServiceProvider"] = map[string]any{
		"entityId": at("saml/metadata"), "acsUrl": at("saml/acs"), "metadataUrl": at("saml/metadata"),
	}
	writeJSON(w, status, out)
}

// GET/PUT /v1/organizations/{org}/sso — the organization's identity provider.
func (s *Server) handleOrgSSO(w http.ResponseWriter, r *http.Request) {
	p, org, ok := s.authorizeOrg(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		s.writeOrgSSO(w, r, http.StatusOK, org, s.Governance.OrgSSO(org.ID))
		return
	}
	var in enterprise.SSOConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxOrgSSOSettings)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	for field, addr := range map[string]string{"issuer": in.Issuer, "samlMetadataUrl": in.SAMLMetadata} {
		if addr = strings.TrimSpace(addr); addr == "" || s.AllowPrivateProbes {
			continue
		}
		if err := validateTenantEndpointURL(addr, false, false); err != nil {
			writeErr(w, http.StatusBadRequest, field+": "+err.Error())
			return
		}
		if !strings.HasPrefix(strings.ToLower(addr), "https://") {
			writeErr(w, http.StatusBadRequest, field+" must use https")
			return
		}
	}
	saved, err := s.editingOrgSSO(r, func() (enterprise.OrgSSO, error) {
		cur := s.Governance.OrgSSO(org.ID)
		// Requiring a provider that doesn't work would lock everyone out, so whoever
		// turns it on must have come in through it.
		tried := !cur.EnforceSSO && !s.isOperatorRequest(r)
		if in.EnforceSSO && tried && p.SSOOrg != org.ID {
			return cur, errors.New("sign in with your organization's single sign-on once before you require it, so you know that it works")
		}
		newSecret := in.ClientSecret
		// A stored secret belongs to the client it was entered for.
		if newSecret == "" && cur.ClientSecretSet && cur.SameProvider(trimmedProvider(in)) {
			in.ClientSecret = "(kept)"
		}
		saved, err := s.Governance.UpdateOrgSSO(org.ID, in, newSecret != "", tried)
		if err != nil {
			return saved, err
		}
		if newSecret != "" {
			err = s.Vault.StoreWorkspaceSecret(orgSecretName(org), newSecret, "")
		} else if !saved.ClientSecretSet {
			_, err = s.Vault.RemoveWorkspaceSecret(orgSecretName(org))
		}
		if err != nil {
			log.Printf("organization sso: client secret of %s: %v", org.ID, err)
			return saved, errOrgSSOStore
		}
		return saved, nil
	})
	if err != nil {
		writeOrgSSOErr(w, err)
		return
	}
	s.Governance.RecordAudit(p, "sso.updated", org.ID, map[string]any{
		"enabled": saved.Enabled, "protocol": saved.Protocol, "issuer": saved.Issuer, "enforceSso": saved.EnforceSSO, "defaultRole": saved.DefaultRole,
	})
	s.writeOrgSSO(w, r, http.StatusOK, org, saved)
}

func trimmedProvider(c enterprise.SSOConfig) enterprise.SSOConfig {
	if c.Protocol == "" {
		c.Protocol = "oidc"
	}
	c.Issuer = strings.TrimSpace(c.Issuer)
	c.SAMLMetadata, c.SAMLMetadataXML = strings.TrimSpace(c.SAMLMetadata), strings.TrimSpace(c.SAMLMetadataXML)
	return c
}

func (s *Server) isOperatorRequest(r *http.Request) bool {
	p, ok := s.Governance.Authenticate(r)
	return ok && s.isOperator(p)
}

// POST   /v1/organizations/{org}/sso/domains                  {"domain": "example.com"}
// POST   /v1/organizations/{org}/sso/domains/{domain}/verify
// DELETE /v1/organizations/{org}/sso/domains/{domain}
func (s *Server) handleOrgDomains(w http.ResponseWriter, r *http.Request) {
	p, org, ok := s.authorizeOrg(w, r)
	if !ok {
		return
	}
	domain, status := strings.ToLower(r.PathValue("domain")), http.StatusOK
	var action string
	var edit func() (enterprise.OrgSSO, error)
	switch {
	case r.Method == http.MethodDelete:
		action = "sso.domain_removed"
		edit = func() (enterprise.OrgSSO, error) { return s.Governance.RemoveOrgDomain(org.ID, domain) }
	case domain == "":
		var body struct {
			Domain string `json:"domain"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return
		}
		domain, action, status = body.Domain, "sso.domain_added", http.StatusCreated
		edit = func() (enterprise.OrgSSO, error) { return s.Governance.AddOrgDomain(org.ID, domain) }
	default:
		if err := s.checkDomainRecord(r.Context(), org.ID, domain); err != nil {
			writeOrgSSOErr(w, err)
			return
		}
		action = "sso.domain_verified"
		edit = func() (enterprise.OrgSSO, error) { return s.Governance.VerifyOrgDomain(org.ID, domain) }
	}
	saved, err := s.editingOrgSSO(r, edit)
	if err != nil {
		writeOrgSSOErr(w, err)
		return
	}
	s.Governance.RecordAudit(p, action, org.ID, map[string]any{"domain": domain})
	s.writeOrgSSO(w, r, status, org, saved)
}

// checkDomainRecord looks for the TXT record that proves the organization owns domain.
func (s *Server) checkDomainRecord(ctx context.Context, org, domain string) error {
	c := s.Governance.OrgSSO(org)
	i := slices.IndexFunc(c.OwnDomains, func(d enterprise.OrgDomain) bool { return d.Domain == domain })
	if i < 0 {
		return enterprise.ErrNotFound
	}
	d := c.OwnDomains[i]
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	records, err := s.LookupTXT(ctx, d.RecordName()+".")
	var dnsErr *net.DNSError
	if err != nil && !(errors.As(err, &dnsErr) && dnsErr.IsNotFound) {
		log.Printf("organization sso: looking up %s: %v", d.RecordName(), err)
		return errors.New("couldn't look up the DNS record; try again in a few minutes")
	}
	for _, rec := range records {
		if strings.TrimSpace(rec) == d.RecordValue() {
			return nil
		}
	}
	return errors.New("no TXT record with that value at " + d.RecordName() + " yet; DNS changes can take a while to show up")
}

// POST   /v1/organizations/{org}/sso/scim-token — mint (or rotate) the SCIM token, shown once.
// DELETE /v1/organizations/{org}/sso/scim-token — turn SCIM provisioning off.
func (s *Server) handleOrgSCIMToken(w http.ResponseWriter, r *http.Request) {
	p, org, ok := s.authorizeOrg(w, r)
	if !ok {
		return
	}
	tok, action := "", "scim.token_revoked"
	if _, err := s.editingOrgSSO(r, func() (c enterprise.OrgSSO, err error) {
		if r.Method == http.MethodDelete {
			return c, s.Governance.SCIM(org.ID).RevokeToken()
		}
		action = "scim.token_rotated"
		tok, err = s.Governance.SCIM(org.ID).RotateToken()
		return c, err
	}); err != nil {
		writeOrgSSOErr(w, err)
		return
	}
	s.Governance.RecordAudit(p, action, org.ID, nil)
	if tok == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"token": tok, "baseUrl": s.requestOrigin(r) + "/scim/v2"})
}

// ---------------------------------------------------------------------------
// Sign-in
// ---------------------------------------------------------------------------

// orgSSO returns the settings of the organization in the path, ready to sign in with,
// or sends the browser back to the sign-in page.
func (s *Server) orgSSO(w http.ResponseWriter, r *http.Request, protocol string) (enterprise.SSOConfig, bool) {
	org, found := s.Governance.OrganizationByID(r.PathValue("org"))
	c := s.Governance.OrgSSO(org.ID)
	if !found || !c.Enabled || (protocol != "" && c.Protocol != protocol) {
		signInErrorRedirect(w, r, "Single sign-on is not enabled for this organization.")
		return enterprise.SSOConfig{}, false
	}
	if c.ClientSecretSet {
		secret, ok, err := s.Vault.GetWorkspaceSecret(r.Context(), orgSecretName(org))
		if err != nil || !ok {
			log.Printf("organization sso: client secret of %s: found %v, %v", org.ID, ok, err)
			signInErrorRedirect(w, r, "Couldn't read your organization's single sign-on settings. Try again.")
			return enterprise.SSOConfig{}, false
		}
		c.ClientSecret = secret
	}
	return c.SSOConfig, true
}

// keepsOtherSession answers the request of a browser that is signed in as someone org
// has no say over. Whoever runs an organization can sign a browser in as its people, so
// a link must not swap the account of somebody else.
func (s *Server) keepsOtherSession(w http.ResponseWriter, r *http.Request, org string) bool {
	sess, ok := s.Governance.SessionFromRequest(r)
	if !ok || s.Governance.OrgSSO(org).Covers(sess.Email) {
		return false
	}
	signInErrorRedirect(w, r, "You're signed in as "+sess.Email+". Sign out before you use another organization's single sign-on.")
	return true
}

// GET /v1/auth/sso/org/{org}/start?returnTo=/agents
func (s *Server) handleOrgSSOStart(w http.ResponseWriter, r *http.Request) {
	cfg, ok := s.orgSSO(w, r, "")
	if !ok {
		return
	}
	if s.keepsOtherSession(w, r, cfg.Org) {
		return
	}
	var authURL, state string
	var err error
	origin, returnTo := s.requestOrigin(r), r.URL.Query().Get("returnTo")
	if cfg.Protocol == "saml" {
		authURL, state, err = s.OrgSAML.Start(r.Context(), cfg, origin, returnTo)
	} else {
		authURL, state, err = s.OrgOIDC.AuthURL(r.Context(), cfg, origin+enterprise.SSOPath(cfg.Org, "callback"), returnTo)
	}
	if err != nil {
		signInErrorRedirect(w, r, "Couldn't reach the identity provider: "+err.Error())
		return
	}
	s.redirectToIdP(w, r, authURL, state)
}

// GET /v1/auth/sso/org/{org}/callback?code=&state=
func (s *Server) handleOrgSSOCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		if d := q.Get("error_description"); d != "" {
			e = d
		}
		signInErrorRedirect(w, r, "The identity provider returned an error: "+e)
		return
	}
	cfg, ok := s.orgSSO(w, r, "oidc")
	if !ok {
		return
	}
	browserState := s.clearSSOStateCookie(w, r)
	ident, returnTo, err := s.OrgOIDC.Exchange(r.Context(), cfg, q.Get("state"), browserState, q.Get("code"))
	if err != nil {
		signInErrorRedirect(w, r, err.Error())
		return
	}
	s.completeOrgSSOLogin(w, r, cfg.Org, enterprise.SSOIdentity{Issuer: ident.Issuer, Subject: ident.Subject, Email: ident.Email, Name: ident.Name}, returnTo)
}

func (s *Server) completeOrgSSOLogin(w http.ResponseWriter, r *http.Request, org string, ident enterprise.SSOIdentity, returnTo string) {
	if s.keepsOtherSession(w, r, org) { // signed in since the start
		return
	}
	rec, _ := s.Governance.OrganizationByID(org)
	maxPeople, unlock, err := s.addingPeople(r.Context(), rec.PrimaryWorkspaceID)
	if err != nil {
		signInErrorRedirect(w, r, "Couldn't sign you in: "+err.Error())
		return
	}
	defer unlock()
	res, err := s.Governance.SignInOrgSSO(org, ident, maxPeople)
	if err != nil {
		signInErrorRedirect(w, r, err.Error())
		return
	}
	s.openBrowserSession(w, r, res.Session, returnTo)
}

// GET /v1/auth/sso/org/{org}/saml/metadata — what to register with the provider.
func (s *Server) handleOrgSAMLMetadata(w http.ResponseWriter, r *http.Request) {
	org, ok := s.Governance.OrganizationByID(r.PathValue("org"))
	if !ok || org.PrimaryWorkspaceID == "" {
		writeErr(w, http.StatusNotFound, "organization not found")
		return
	}
	s.writeSAMLMetadata(w, r, s.OrgSAML, org.ID)
}

// POST /v1/auth/sso/org/{org}/saml/acs
func (s *Server) handleOrgSAMLACS(w http.ResponseWriter, r *http.Request) {
	cfg, ok := s.orgSSO(w, r, "saml")
	if !ok {
		return
	}
	s.answerSAML(w, r, s.OrgSAML, cfg)
}

// GET /v1/auth/sso/org/{org}/saml/finish?t=
func (s *Server) handleOrgSAMLFinish(w http.ResponseWriter, r *http.Request) {
	org := r.PathValue("org")
	browserState := s.clearSSOStateCookie(w, r)
	ident, returnTo, err := s.OrgSAML.Finish(org, r.URL.Query().Get("t"), browserState)
	if err != nil {
		signInErrorRedirect(w, r, err.Error())
		return
	}
	s.completeOrgSSOLogin(w, r, org, ident, returnTo)
}
