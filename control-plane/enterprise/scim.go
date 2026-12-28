package enterprise

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// SCIM provisioning: an IdP (Okta, Entra ID, ...) creates, updates and deactivates
// workspace members with a bearer token. Provisioned members still sign in through SSO.
//
// The operator's IdP reaches the members of the operator workspace. An organization's
// own IdP reaches the members of its primary workspace, may only name people on the
// domains the organization has verified, and deactivates them in all its workspaces.

// SCIMScope is what one SCIM token may manage.
type SCIMScope struct {
	g   *Governance
	Org string // "" for the operator's
}

// SCIM returns the provisioning view of an organization, or of the operator for "".
func (g *Governance) SCIM(org string) SCIMScope { return SCIMScope{g: g, Org: org} }

// SCIMForToken returns what a SCIM token may manage.
func (g *Governance) SCIMForToken(tok string) (SCIMScope, bool) {
	if !strings.HasPrefix(tok, "yaaf_scim_") {
		return SCIMScope{}, false
	}
	g.refresh()
	h := sha256.Sum256([]byte(tok))
	got := hex.EncodeToString(h[:])
	is := func(want string) bool {
		return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if is(g.sso.SCIMTokenHash) {
		return g.SCIM(""), true
	}
	for org, c := range g.orgSSO {
		if is(c.SCIMTokenHash) && g.organizations[org].PrimaryWorkspaceID != "" {
			return g.SCIM(org), true
		}
	}
	return SCIMScope{}, false
}

// RotateToken mints a new SCIM bearer token, replacing any previous one, and returns it
// exactly once. Only its hash is kept.
func (s SCIMScope) RotateToken() (string, error) {
	secret := "yaaf_scim_" + randomToken(24)
	h := sha256.Sum256([]byte(secret))
	return secret, s.setTokenHash(hex.EncodeToString(h[:]))
}

// RevokeToken turns SCIM provisioning off.
func (s SCIMScope) RevokeToken() error { return s.setTokenHash("") }

func (s SCIMScope) setTokenHash(hash string) error {
	g := s.g
	if s.Org != "" {
		_, err := g.editOrgSSO(s.Org, func(c *OrgSSO) error { c.SCIMTokenHash = hash; return nil })
		return err
	}
	g.mu.Lock()
	g.sso.SCIMTokenHash = hash
	c := g.sso
	g.mu.Unlock()
	g.persistState(StateSSO, "current", c)
	return nil
}

func (s SCIMScope) tenantLocked() string {
	if s.Org != "" {
		return s.g.organizations[s.Org].PrimaryWorkspaceID
	}
	return s.g.workspace.ID
}

// Tenant is the workspace whose members the scope manages.
func (s SCIMScope) Tenant() string {
	s.g.mu.RLock()
	defer s.g.mu.RUnlock()
	return s.tenantLocked()
}

// SCIMUser is the provisioning view of a member.
type SCIMUser struct {
	UserName   string
	Name       string
	ExternalID string // the IdP's id for the user (SCIM externalId), informational
	Active     bool
	Role       Role // optional; "" keeps the current role (or the SSO default for new users)
}

// Member returns a member by id.
func (s SCIMScope) Member(id string) (Member, bool) {
	g := s.g
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	m, ok := g.members[id]
	if !ok || m.TenantID != s.tenantLocked() {
		return Member{}, false
	}
	return *m, true
}

// FindByUserName returns the member with that email, if any.
func (s SCIMScope) FindByUserName(userName string) (Member, bool) {
	g := s.g
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	if m := g.memberInTenantLocked(s.tenantLocked(), userName); m != nil {
		return *m, true
	}
	return Member{}, false
}

// Upsert creates or updates a member from the IdP. id may be empty to create or
// match by userName.
func (s SCIMScope) Upsert(id string, u SCIMUser) (Member, bool, error) {
	return s.UpsertWithLimit(id, u, Unlimited)
}

// UpsertWithLimit is Upsert that adds nobody once the organization has maxPeople.
func (s SCIMScope) UpsertWithLimit(id string, u SCIMUser, maxPeople int) (Member, bool, error) {
	g := s.g
	email := strings.ToLower(strings.TrimSpace(u.UserName))
	if !strings.Contains(email, "@") {
		return Member{}, false, fmt.Errorf("userName must be an email address")
	}
	if u.Role != "" && !ValidRole(u.Role) {
		return Member{}, false, ErrInvalidRole
	}
	g.refresh()
	g.mu.Lock()
	defer g.mu.Unlock()
	tenant, defaultRole := s.tenantLocked(), g.sso.DefaultRole
	if s.Org != "" {
		defaultRole = g.orgSSO[s.Org].DefaultRole
	}
	var m *Member
	if id != "" {
		m = g.members[id]
		if m == nil || m.TenantID != tenant {
			return Member{}, false, ErrNotFound
		}
		if other := g.memberInTenantLocked(tenant, email); other != nil && other.ID != m.ID {
			return Member{}, false, fmt.Errorf("userName %s is already used by another member", email)
		}
	} else {
		m = g.memberInTenantLocked(tenant, email)
	}
	if s.Org != "" && (m == nil || m.Email != email) && !g.orgSSO[s.Org].verified(emailDomain(email)) {
		return Member{}, false, fmt.Errorf("%s is not on a domain your organization has verified", email)
	}
	created := false
	if m == nil {
		if err := g.roomForLocked(s.Org, email, maxPeople); err != nil {
			return Member{}, false, err
		}
		role := u.Role
		if role == "" {
			role = defaultRole
		}
		if role == "" {
			role = RoleViewer
		}
		m = &Member{
			ID: newGovID("mem"), TenantID: tenant, Email: email, Name: u.Name,
			Role: role, Status: "invited", Source: "scim", CreatedAt: time.Now().UTC(),
		}
		g.members[m.ID] = m
		created = true
	}
	// The same person's memberships in the organization's other workspaces.
	var others []*Member
	if s.Org != "" {
		others = slices.DeleteFunc(g.membershipsInOrgLocked(s.Org, m.Email), func(o *Member) bool { return o.ID == m.ID })
	}
	if m.Email != email {
		for _, o := range append([]*Member{m}, others...) {
			if o != m && g.memberInTenantLocked(o.TenantID, email) != nil {
				continue // the new address is a member there already
			}
			g.endSessionsLocked(o.TenantID, o.Email)
			o.Email = email
			o.ExternalID, o.SSOExternalID = "", "" // re-bound at the next SSO sign-in
		}
	}
	if u.Name != "" {
		m.Name = u.Name
	}
	if u.Role != "" && u.Role != m.Role {
		if err := g.setRoleLocked(m, u.Role); err != nil {
			return Member{}, false, err
		}
	}
	if !u.Active && m.Status != "suspended" {
		if m.Role == RoleAdmin && m.Status == "active" && g.adminCountForTenantLocked(tenant) <= 1 {
			return Member{}, false, ErrLastAdmin
		}
		for _, o := range append([]*Member{m}, others...) {
			o.Status = "suspended"
			g.endSessionsLocked(o.TenantID, o.Email)
		}
	} else if u.Active && m.Status == "suspended" {
		for _, o := range append([]*Member{m}, others...) {
			if o.Status == "suspended" {
				o.Status = "invited" // becomes active at the next sign-in
			}
		}
	}
	for _, o := range append([]*Member{m}, others...) {
		g.persistState(StateMember, o.ID, o)
	}
	return *m, created, nil
}

// List returns members sorted by creation time.
func (s SCIMScope) List() []Member {
	out := s.g.ListMembersForTenant(s.Tenant())
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}
