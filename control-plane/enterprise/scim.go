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

// managesLocked reports whether m is within the scope. Guests on other domains are not
// the business of an organization's identity provider.
func (s SCIMScope) managesLocked(m *Member) bool {
	return m != nil && m.TenantID == s.tenantLocked() && (s.Org == "" || s.g.orgSSO[s.Org].verified(emailDomain(m.Email)))
}

// Member returns a member by id.
func (s SCIMScope) Member(id string) (Member, bool) {
	g := s.g
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	if m := g.members[id]; s.managesLocked(m) {
		return *m, true
	}
	return Member{}, false
}

// FindByUserName returns the member with that email, if any.
func (s SCIMScope) FindByUserName(userName string) (Member, bool) {
	g := s.g
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	if m := g.memberInTenantLocked(s.tenantLocked(), userName); s.managesLocked(m) {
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
	if s.Org != "" && !g.orgSSO[s.Org].verified(emailDomain(email)) {
		return Member{}, false, fmt.Errorf("%s is not on a domain your organization has verified", email)
	}
	var m *Member
	if id != "" {
		if m = g.members[id]; !s.managesLocked(m) {
			return Member{}, false, ErrNotFound
		}
		if other := g.memberInTenantLocked(tenant, email); other != nil && other.ID != m.ID {
			return Member{}, false, fmt.Errorf("userName %s is already used by another member", email)
		}
	} else {
		m = g.memberInTenantLocked(tenant, email)
	}
	created := m == nil
	if created {
		if err := g.roomForLocked(s.Org, email, maxPeople); err != nil {
			return Member{}, false, err
		}
		if defaultRole == "" {
			defaultRole = RoleViewer
		}
		m = &Member{
			ID: newGovID("mem"), TenantID: tenant, Email: email, Name: u.Name,
			Role: defaultRole, Status: "invited", Source: "scim", CreatedAt: time.Now().UTC(),
		}
	}

	// Work on a copy, so that nothing happens unless everything is allowed and saved.
	next := *m
	if u.Name != "" {
		next.Name = u.Name
	}
	if u.Role != "" {
		next.Role = u.Role
	}
	if !u.Active {
		next.Status = "suspended"
	} else if m.Status == "suspended" {
		next.Status = "invited" // becomes active at the next sign-in
	}
	if m.Role == RoleAdmin && m.Status == "active" && (next.Role != RoleAdmin || next.Status == "suspended") &&
		g.adminCountForTenantLocked(tenant) <= 1 {
		return Member{}, false, ErrLastAdmin
	}
	type change struct {
		m    *Member
		next Member
	}
	var changes []change
	if s.Org != "" { // the same person in the organization's other workspaces
		for _, o := range g.membershipsInOrgLocked(s.Org, m.Email) {
			if o.ID == m.ID {
				continue
			}
			on := *o
			if next.Status == "suspended" {
				on.Status = "suspended"
			} else if m.Status == "suspended" && on.Status == "suspended" {
				on.Status = "invited"
			}
			changes = append(changes, change{o, on})
		}
	}
	// This member goes last: until it is saved, a retry does the rest again.
	changes = append(changes, change{m, next})
	for i := range changes {
		c := &changes[i]
		if c.m.Email == email {
			continue
		}
		if c.m != m && g.memberInTenantLocked(c.m.TenantID, email) != nil {
			c.next.Status = "suspended" // the new address is a member there already
		} else {
			c.next.Email = email
			c.next.ExternalID, c.next.SSOExternalID = "", "" // re-bound at the next SSO sign-in
		}
	}
	for _, c := range changes {
		if !created && c.next == *c.m {
			continue
		}
		if err := g.saveMemberLocked(c.next); err != nil {
			return Member{}, false, err
		}
	}
	for _, c := range changes {
		old := *c.m
		*c.m = c.next
		if old.Email != c.next.Email || (c.next.Status == "suspended" && old.Status != "suspended") {
			g.endSessionsLocked(old.TenantID, old.Email)
		}
		if old.Role != c.next.Role {
			g.roleChangedLocked(c.m)
		}
	}
	g.members[m.ID] = m
	return *m, created, nil
}

// List returns members sorted by creation time.
func (s SCIMScope) List() []Member {
	out := s.g.ListMembersForTenant(s.Tenant())
	s.g.mu.RLock()
	out = slices.DeleteFunc(out, func(m Member) bool { return !s.managesLocked(&m) })
	s.g.mu.RUnlock()
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}
