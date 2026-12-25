package enterprise

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
)

// SCIM provisioning: an IdP (Okta, Entra ID, ...) creates, updates and deactivates
// workspace members with a bearer token. Provisioned members still sign in through SSO.
//
// The IdP is the operator's, so SCIM reaches only the operator workspace's members.
// Customer organizations manage their own.

// RotateSCIMToken mints a new SCIM bearer token, replacing any previous one, and
// returns it exactly once. Only its hash is kept.
func (g *Governance) RotateSCIMToken() string {
	secret := "yaaf_scim_" + randomToken(24)
	h := sha256.Sum256([]byte(secret))
	g.mu.Lock()
	g.sso.SCIMTokenHash = hex.EncodeToString(h[:])
	c := g.sso
	g.mu.Unlock()
	g.persistState(StateSSO, "current", c)
	return secret
}

// RevokeSCIMToken turns SCIM provisioning off.
func (g *Governance) RevokeSCIMToken() {
	g.mu.Lock()
	g.sso.SCIMTokenHash = ""
	c := g.sso
	g.mu.Unlock()
	g.persistState(StateSSO, "current", c)
}

// VerifySCIMToken reports whether tok is the current SCIM token.
func (g *Governance) VerifySCIMToken(tok string) bool {
	g.refresh()
	g.mu.RLock()
	want := g.sso.SCIMTokenHash
	g.mu.RUnlock()
	if want == "" || !strings.HasPrefix(tok, "yaaf_scim_") {
		return false
	}
	h := sha256.Sum256([]byte(tok))
	return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(h[:])), []byte(want)) == 1
}

// SCIMUser is the provisioning view of a member.
type SCIMUser struct {
	UserName   string
	Name       string
	ExternalID string // the IdP's id for the user (SCIM externalId), informational
	Active     bool
	Role       Role // optional; "" keeps the current role (or the SSO default for new users)
}

// SCIMMember returns a member by id.
func (g *Governance) SCIMMember(id string) (Member, bool) {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	m, ok := g.members[id]
	if !ok || m.TenantID != g.workspace.ID {
		return Member{}, false
	}
	return *m, true
}

// SCIMFindByUserName returns the member with that email, if any.
func (g *Governance) SCIMFindByUserName(userName string) (Member, bool) {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	if m := g.memberInTenantLocked(g.workspace.ID, userName); m != nil {
		return *m, true
	}
	return Member{}, false
}

// SCIMUpsert creates or updates a member from the IdP. id may be empty to create or
// match by userName.
func (g *Governance) SCIMUpsert(id string, u SCIMUser) (Member, bool, error) {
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
	var m *Member
	if id != "" {
		m = g.members[id]
		if m == nil || m.TenantID != g.workspace.ID {
			return Member{}, false, ErrNotFound
		}
		if other := g.memberInTenantLocked(g.workspace.ID, email); other != nil && other.ID != m.ID {
			return Member{}, false, fmt.Errorf("userName %s is already used by another member", email)
		}
	} else {
		m = g.memberInTenantLocked(g.workspace.ID, email)
	}
	created := false
	if m == nil {
		role := u.Role
		if role == "" {
			role = g.sso.DefaultRole
		}
		if role == "" {
			role = RoleViewer
		}
		m = &Member{
			ID: newGovID("mem"), TenantID: g.workspace.ID, Email: email, Name: u.Name,
			Role: role, Status: "invited", Source: "scim", CreatedAt: time.Now().UTC(),
		}
		g.members[m.ID] = m
		created = true
	}
	if m.Email != email {
		g.endSessionsLocked(m.TenantID, m.Email)
		m.Email = email
		m.ExternalID = "" // re-bound at the next SSO sign-in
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
		if m.Role == RoleAdmin && m.Status == "active" && g.adminCountLocked() <= 1 {
			return Member{}, false, ErrLastAdmin
		}
		m.Status = "suspended"
		g.endSessionsLocked(m.TenantID, m.Email)
	} else if u.Active && m.Status == "suspended" {
		m.Status = "invited" // becomes active at the next sign-in
	}
	g.persistState(StateMember, m.ID, m)
	return *m, created, nil
}

// SCIMListMembers returns members sorted by creation time.
func (g *Governance) SCIMListMembers() []Member {
	out := g.ListMembersForTenant(g.Workspace().ID)
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}
