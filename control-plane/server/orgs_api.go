package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// tenantLimits returns a tenant's organization and its limits in full: the
// organization's own, then DefaultOrgLimits, then the server's. Workspaces of the
// operator's organization, and tenants without a record, have only the server's. orgID
// is "" for a tenant without an organization of its own to count.
//
// MaxWorkspaces and MaxClusters are always set.
func (s *Server) tenantLimits(tenant string) (orgID string, l enterprise.OrgLimits) {
	if tenant == defaultTenant || tenant == "" {
		return "", s.serverLimits()
	}
	ws, ok := s.Governance.WorkspaceByID(tenant)
	if !ok && s.Governance.Reload() == nil { // another instance may have just created it
		ws, ok = s.Governance.WorkspaceByID(tenant)
	}
	if !ok || ws.OrgID == "" || ws.OrgID == enterprise.DefaultOrgID || ws.OrgID == s.Governance.Workspace().OrgID {
		return "", s.serverLimits()
	}
	org, _ := s.Governance.OrganizationByID(ws.OrgID)
	return ws.OrgID, s.orgLimits(org)
}

// addingPeople returns how many people the tenant's organization may have. Where there is
// a limit, callers add people one at a time across instances until unlock, each seeing
// the ones before it.
func (s *Server) addingPeople(ctx context.Context, tenant string) (maxPeople int, unlock func(), err error) {
	orgID, l := s.tenantLimits(tenant)
	if l.MaxMembers == nil || *l.MaxMembers < 0 {
		return enterprise.Unlimited, func() {}, nil
	}
	unlock, err = s.Broker.LockThread(ctx, "members:"+orgID)
	if err != nil {
		return 0, nil, errors.New("try again")
	}
	if err := s.Governance.Reload(); err != nil {
		unlock()
		return 0, nil, errors.New("the workspace store is unavailable; try again")
	}
	return *l.MaxMembers, unlock, nil
}

func (s *Server) orgLimits(org enterprise.Organization) enterprise.OrgLimits {
	var own enterprise.OrgLimits
	if org.Limits != nil {
		own = *org.Limits
	}
	return own.Over(s.DefaultOrgLimits).Over(s.serverLimits())
}

// serverLimits are the limits every customer has, where 0 means none.
func (s *Server) serverLimits() enterprise.OrgLimits {
	limit := func(n int) *int {
		if n <= 0 {
			n = enterprise.Unlimited
		}
		return &n
	}
	return enterprise.OrgLimits{MaxWorkspaces: limit(s.MaxWorkspacesPerOrg), MaxClusters: limit(s.MaxClustersPerOrg)}
}

func (s *Server) orgUsage(orgID string, since, until time.Time) enterprise.OrgUsage {
	var tenants []string
	for _, ws := range s.Governance.ListWorkspacesForOrg(orgID) {
		tenants = append(tenants, ws.ID)
	}
	return s.Governance.OrgUsageBetween(orgID, tenants, since, until)
}

// usageLimitError reports whether the tenant's organization has used what it may this
// month on the kind of cluster a run is for. The time of runs on the built-in cluster is
// known only once they finish, so those under way can take it past the limit.
func (s *Server) usageLimitError(tenant, cluster string) error {
	if s.Governance.TenantClosed(tenant) {
		return errOwnerDeleted
	}
	orgID, l := s.tenantLimits(tenant)
	builtIn := cluster == "" || cluster == "local"
	limit := l.MonthlyClusterRuns
	if builtIn {
		limit = l.MonthlyBuiltInMinutes
	}
	if orgID == "" || limit == nil || *limit < 0 {
		return nil
	}
	if *limit == 0 {
		if builtIn {
			return errors.New("this organization can't run agents on the built-in cluster; connect a cluster of your own under Fleet and select it for this agent")
		}
		return errors.New("this organization can't run agents on connected clusters; select the built-in cluster for this agent")
	}
	start, end := l.Period(time.Now())
	u := s.orgUsage(orgID, start, end)
	resets := end.Format("2 January 2006 15:04 MST")
	if builtIn && u.BuiltIn.ActiveMs >= int64(*limit)*time.Minute.Milliseconds() {
		return fmt.Errorf("this organization has used its %d minutes on the built-in cluster for this month; more are available from %s", *limit, resets)
	}
	if !builtIn && u.Connected.Runs+s.clusterRuns.of(orgID).n.Load() >= int64(*limit) {
		return fmt.Errorf("this organization has used its %d runs on connected clusters for this month; more are available from %s", *limit, resets)
	}
	return nil
}

// clusterRuns counts the runs under way on connected clusters, by organization. With
// Redis, all instances share one count.
type clusterRuns struct{ orgs sync.Map }

type orgRuns struct {
	admit sync.Mutex
	n     atomic.Int64
}

func (c *clusterRuns) of(orgID string) *orgRuns {
	r, _ := c.orgs.LoadOrStore(orgID, &orgRuns{})
	return r.(*orgRuns)
}

// admitRun checks the monthly limits right before a run starts. A run on a connected
// cluster counts at once, until done, so that many at a time can't pass the limit. owner
// is the organization the run was launched for.
func (s *Server) admitRun(ctx context.Context, tenant, owner, cluster string) (done func(), err error) {
	orgID, l := s.tenantLimits(tenant)
	if orgID != owner {
		return nil, errors.New("the run's workspace no longer exists")
	}
	if cluster == "" || cluster == "local" || orgID == "" || l.MonthlyClusterRuns == nil || *l.MonthlyClusterRuns < 0 {
		return func() {}, s.usageLimitError(tenant, cluster)
	}
	runs := s.clusterRuns.of(orgID)
	runs.admit.Lock()
	defer runs.admit.Unlock()
	if err := s.usageLimitError(tenant, cluster); err != nil {
		return nil, err
	}
	leave := func() {}
	if peers := s.peers(); peers != nil {
		start, end := l.Period(time.Now())
		left := *l.MonthlyClusterRuns - int(s.orgUsage(orgID, start, end).Connected.Runs)
		release, ok, err := peers.TakeSlot(ctx, "yaaf:cluster-runs:"+orgID, left)
		switch {
		case ok:
			leave = release
		case err != nil:
			log.Printf("redis: counting runs on connected clusters: %v", err) // this instance's own count holds
		default:
			return nil, fmt.Errorf("the runs under way use up this organization's %d runs on connected clusters for this month", *l.MonthlyClusterRuns)
		}
	}
	runs.n.Add(1)
	return func() {
		leave()
		runs.n.Add(-1)
	}, nil
}

// organizationView is an organization as GET /v1/organizations shows it.
type organizationView struct {
	enterprise.Organization
	EffectiveLimits enterprise.OrgLimits `json:"effectiveLimits"` // with the defaults filled in
	Workspaces      int                  `json:"workspaces"`
	Members         int                  `json:"members"`
}

func (s *Server) organizationView(org enterprise.Organization) organizationView {
	v := organizationView{
		Organization: org, EffectiveLimits: s.orgLimits(org),
		Workspaces: len(s.Governance.ListWorkspacesForOrg(org.ID)),
		Members:    s.Governance.OrgMemberCount(org.ID),
	}
	if s.operatorOrg(org.ID) {
		v.EffectiveLimits = enterprise.OrgLimits{}
	}
	return v
}

func (s *Server) operatorOrg(id string) bool {
	return id == enterprise.DefaultOrgID || id == s.Governance.Workspace().OrgID
}

// authorizeMetering admits operator admins and the operator's metering keys. With an
// orgID, that organization's admins may read too.
func (s *Server) authorizeMetering(w http.ResponseWriter, r *http.Request, orgID string) (enterprise.Principal, bool) {
	p, ok := s.Governance.Authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "missing or invalid API key")
		return p, false
	}
	if s.isOperator(p) && (p.Role == enterprise.RoleAdmin || p.Role == enterprise.RoleMetering) {
		return p, true
	}
	if orgID != "" && r.Method == http.MethodGet && p.Email != "" && s.Governance.IsOrgAdmin(orgID, p) {
		return p, true
	}
	writeErr(w, http.StatusForbidden, "organizations are managed by admins of the operator's workspace")
	return p, false
}

// handleOrganizations serves GET /v1/organizations.
func (s *Server) handleOrganizations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := s.authorizeMetering(w, r, ""); !ok {
		return
	}
	out := []organizationView{}
	for _, org := range s.Governance.ListOrganizations() {
		out = append(out, s.organizationView(org))
	}
	writeJSON(w, http.StatusOK, map[string]any{"organizations": out})
}

// handleOrganizationByID serves:
//   - GET /v1/organizations/{id}
//   - PUT /v1/organizations/{id}/limits
//   - PUT /v1/organizations/{id}/account
//   - GET /v1/organizations/{id}/usage?since=&until=
//   - POST /v1/organizations/{id}/account-token
//   - POST /v1/organizations/{id}/delete
func (s *Server) handleOrganizationByID(w http.ResponseWriter, r *http.Request) {
	id, action, _ := strings.Cut(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/organizations/"), "/"), "/")
	if action == "account-token" {
		s.handleAccountToken(w, r, id)
		return
	}
	if action == "delete" {
		s.handleDeleteOrganization(w, r, id)
		return
	}
	p, ok := s.authorizeMetering(w, r, id)
	if !ok {
		return
	}
	org, found := s.Governance.OrganizationByID(id)
	switch action {
	case "", "usage", "limits", "account":
	default:
		writeErr(w, http.StatusNotFound, "unknown organization route")
		return
	}
	if !found {
		writeErr(w, http.StatusNotFound, "organization not found")
		return
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, s.organizationView(org))
	case action == "usage" && r.Method == http.MethodGet:
		s.handleOrganizationUsage(w, r, org)
	case action == "limits" && r.Method == http.MethodPut:
		s.handleOrganizationLimits(w, r, p, org)
	case action == "account" && r.Method == http.MethodPut:
		s.handleOrganizationAccount(w, r, p, org)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleOrganizationUsage(w http.ResponseWriter, r *http.Request, org enterprise.Organization) {
	since, until := s.orgLimits(org).Period(time.Now())
	for name, t := range map[string]*time.Time{"since": &since, "until": &until} {
		if v := r.URL.Query().Get(name); v != "" {
			at, err := time.Parse(time.RFC3339, v)
			if err != nil {
				writeErr(w, http.StatusBadRequest, name+" must be a time like 2026-01-31T00:00:00Z")
				return
			}
			*t = at.UTC()
		}
	}
	if !since.Before(until) {
		writeErr(w, http.StatusBadRequest, "since must be before until")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"organizationId": org.ID, "since": since, "until": until,
		"usage": s.orgUsage(org.ID, since, until),
	})
}

func (s *Server) handleOrganizationLimits(w http.ResponseWriter, r *http.Request, p enterprise.Principal, org enterprise.Organization) {
	if s.operatorOrg(org.ID) {
		writeErr(w, http.StatusBadRequest, "the operator's own organization has no limits")
		return
	}
	var l enterprise.OrgLimits
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields() // a misspelled limit must not pass for no limit
	if err := dec.Decode(&l); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if err := l.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	unlock, ok := s.changingOrganization(w, r, org.ID)
	if !ok {
		return
	}
	defer unlock()
	updated, err := s.Governance.SetOrganizationLimits(org.ID, l)
	if errors.Is(err, enterprise.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "organization not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "the limits were not saved: "+err.Error())
		return
	}
	s.Governance.RecordAudit(p, "organization.limits_updated", org.ID, map[string]any{"limits": l})
	writeJSON(w, http.StatusOK, s.organizationView(updated))
}

// changingOrganization makes changes to an organization's record wait for each other
// across instances: each saves the whole record.
func (s *Server) changingOrganization(w http.ResponseWriter, r *http.Request, orgID string) (unlock func(), ok bool) {
	unlock, err := s.Broker.LockThread(r.Context(), organizationLock(orgID))
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "try again")
		return nil, false
	}
	return unlock, true
}

func organizationLock(orgID string) string { return "organization:" + orgID }

// writeOrganizationErr answers for a change to an organization that failed.
func writeOrganizationErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, enterprise.ErrNotFound):
		writeErr(w, http.StatusNotFound, "organization not found")
	case errors.Is(err, enterprise.ErrInvalidLabel):
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		log.Printf("organizations: %v", err)
		writeErr(w, http.StatusServiceUnavailable, "the change was not saved; try again")
	}
}

// handleRenameOrganization serves PATCH /v1/organizations/{org}, for the organization's
// admins and operator admins.
func (s *Server) handleRenameOrganization(w http.ResponseWriter, r *http.Request) {
	p, org, ok := s.authorizeOrg(w, r)
	if !ok {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	unlock, ok := s.changingOrganization(w, r, org.ID)
	if !ok {
		return
	}
	defer unlock()
	updated, err := s.Governance.RenameOrganization(org.ID, body.Name)
	if err != nil {
		writeOrganizationErr(w, err)
		return
	}
	s.Governance.RecordAudit(p, "organization.renamed", org.ID, map[string]any{"name": updated.Name, "from": org.Name})
	writeJSON(w, http.StatusOK, s.organizationView(updated))
}

// handleOrganizationAccount serves PUT /v1/organizations/{id}/account: the note Studio
// shows an organization's admins next to the account page.
func (s *Server) handleOrganizationAccount(w http.ResponseWriter, r *http.Request, p enterprise.Principal, org enterprise.Organization) {
	if s.operatorOrg(org.ID) {
		writeErr(w, http.StatusBadRequest, "the operator's own organization has no account page")
		return
	}
	var a enterprise.AccountStatus
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	unlock, ok := s.changingOrganization(w, r, org.ID)
	if !ok {
		return
	}
	defer unlock()
	updated, err := s.Governance.SetOrganizationAccount(org.ID, a)
	if err != nil {
		writeOrganizationErr(w, err)
		return
	}
	s.Governance.RecordAudit(p, "organization.account_updated", org.ID, map[string]any{"account": updated.Account})
	writeJSON(w, http.StatusOK, s.organizationView(updated))
}

// AccountPage is a page of the operator's own where customers manage their account.
type AccountPage struct {
	URL    string
	Label  string
	Secret []byte // signs the token that tells the page who opened it
}

// NewAccountPage checks an account page's settings.
func NewAccountPage(rawURL, label, secret string) (*AccountPage, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && (u.Scheme != "http" || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1"))) {
		return nil, fmt.Errorf("YAAF_ACCOUNT_URL %q must be an https URL", rawURL)
	}
	if len(secret) < 32 {
		return nil, errors.New("YAAF_ACCOUNT_URL needs a YAAF_ACCOUNT_SECRET of at least 32 characters")
	}
	if label = strings.TrimSpace(label); label == "" {
		label = "Account"
	}
	return &AccountPage{URL: rawURL, Label: label, Secret: []byte(secret)}, nil
}

// accountPageLabel names the account page if p may open it for orgID, else "".
func (s *Server) accountPageLabel(p enterprise.Principal, orgID string) string {
	if s.AccountPage == nil || orgID == "" || s.operatorOrg(orgID) || p.Email == "" || !s.Governance.IsOrgAdmin(orgID, p) {
		return ""
	}
	return s.AccountPage.Label
}

const accountTokenTTL = 2 * time.Minute

func (s *Server) handleAccountToken(w http.ResponseWriter, r *http.Request, orgID string) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, ok := s.Governance.Authenticate(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "sign in required")
		return
	}
	if s.AccountPage == nil {
		writeErr(w, http.StatusNotFound, "this server has no account page")
		return
	}
	if s.accountPageLabel(p, orgID) == "" {
		writeErr(w, http.StatusForbidden, "only signed-in admins of the organization can open its account page")
		return
	}
	org, _ := s.Governance.OrganizationByID(orgID)
	name := ""
	if sess, ok := s.Governance.SessionFromRequest(r); ok {
		name = sess.Name
	}
	now := time.Now()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"url": s.AccountPage.URL,
		"token": signHS256(s.AccountPage.Secret, map[string]any{
			"aud": "yaaf-account", "org": orgID, "orgName": org.Name, "email": p.Email, "name": name,
			"iat": now.Unix(), "exp": now.Add(accountTokenTTL).Unix(), "jti": newRandID("acct"),
		}),
	})
}
