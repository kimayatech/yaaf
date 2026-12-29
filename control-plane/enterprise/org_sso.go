package enterprise

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Single sign-on that an organization sets up for itself, next to the operator's.
//
// The organization's admins control its identity provider, so what the provider says
// is believed only about addresses on domains the organization has proven to own, and
// a session it opens works only in that organization (Principal.SSOOrg).

// OrgSSO is an organization's own single sign-on.
type OrgSSO struct {
	// SSOConfig without ClientSecret, which is kept in the vault, and without the
	// settings that make sense only for the operator.
	SSOConfig
	ClientSecretSet bool `json:"clientSecretSet,omitempty"`
	// ProviderRev changes with every setting that sign-ins depend on, and when single
	// sign-on is turned off. Sessions opened before that end.
	ProviderRev string      `json:"providerRev,omitempty"`
	OwnDomains  []OrgDomain `json:"ownDomains,omitempty"`
}

// OrgDomain is an email domain an organization says it owns.
type OrgDomain struct {
	Domain     string     `json:"domain"`
	Token      string     `json:"token"`
	VerifiedAt *time.Time `json:"verifiedAt,omitempty"`
}

// RecordName is the DNS name that must have a TXT record with RecordValue.
func (d OrgDomain) RecordName() string  { return "_yaaf-verify." + d.Domain }
func (d OrgDomain) RecordValue() string { return "yaaf-verify=" + d.Token }

// maxOrgDomains bounds the domains of one organization.
const maxOrgDomains = 20

var (
	ErrDomainTaken = errors.New("another organization already uses this domain")
	ErrSSOEnforced = errors.New("turn off \"Require SSO\" before you change or turn off the identity provider, so nobody gets locked out")

	domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])$`)
)

// OrgSSORequiredError refuses a sign-in through the operator's provider, because the
// person's organization requires its own.
type OrgSSORequiredError struct{ OrgID string }

func (e *OrgSSORequiredError) Error() string {
	return "your organization requires you to sign in with its own single sign-on"
}

func (c OrgSSO) verified(domain string) bool {
	return slices.ContainsFunc(c.OwnDomains, func(d OrgDomain) bool { return d.Domain == domain && d.VerifiedAt != nil })
}

func (c OrgSSO) clone() OrgSSO {
	c.OwnDomains = slices.Clone(c.OwnDomains)
	return c
}

func emailDomain(email string) string {
	email = strings.ToLower(strings.TrimSpace(email))
	return email[strings.LastIndex(email, "@")+1:]
}

// orgSSOLocked returns the settings of org, or the defaults.
func (g *Governance) orgSSOLocked(org string) OrgSSO {
	if c, ok := g.orgSSO[org]; ok {
		return c.clone()
	}
	return OrgSSO{SSOConfig: SSOConfig{Protocol: "oidc", DefaultRole: RoleViewer, Org: org}}
}

// OrgSSO returns the single sign-on settings of a customer organization.
func (g *Governance) OrgSSO(org string) OrgSSO {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.orgSSOLocked(org)
}

// AnyOrgSSO reports whether some organization has its own single sign-on.
func (g *Governance) AnyOrgSSO() bool {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, c := range g.orgSSO {
		if c.Enabled {
			return true
		}
	}
	return false
}

// OrgForEmail returns the organization whose single sign-on covers email, or "".
func (g *Governance) OrgForEmail(email string) string {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.orgForDomainLocked(emailDomain(email))
}

func (g *Governance) orgForDomainLocked(domain string) string {
	for org, c := range g.orgSSO {
		if c.Enabled && c.verified(domain) {
			return org
		}
	}
	return ""
}

// enforcedOrgLocked returns the organization that requires its own single sign-on for
// email, or "".
func (g *Governance) enforcedOrgLocked(email string) string {
	if org := g.orgForDomainLocked(emailDomain(email)); org != "" && g.orgSSO[org].EnforceSSO {
		return org
	}
	return ""
}

// sessionReachesLocked reports whether the way p signed in is good for tenantID. A
// session of an organization's own provider works only there, and one of the operator's
// provider doesn't work in an organization that requires its own.
func (g *Governance) sessionReachesLocked(p Principal, tenantID string) bool {
	org := g.workspaces[tenantID].OrgID
	if p.SSOOrg != "" {
		return org == p.SSOOrg
	}
	enforced := g.enforcedOrgLocked(p.Email)
	return enforced == "" || enforced != org
}

// mayAnswerLocked reports whether p may see and answer the invitation m.
func (g *Governance) mayAnswerLocked(p Principal, m *Member) bool {
	return p.SSOOrg == "" || g.workspaces[m.TenantID].OrgID == p.SSOOrg
}

// outsideOrgLocked leaves out the memberships in org.
func (g *Governance) outsideOrgLocked(ms []*Member, org string) []*Member {
	if org == "" {
		return ms
	}
	return slices.DeleteFunc(slices.Clone(ms), func(m *Member) bool { return g.workspaces[m.TenantID].OrgID == org })
}

// orgSessionValid reports whether a session opened by an organization's own provider
// is still good: changing or turning off the provider, or removing the domain, ends it.
func (g *Governance) orgSessionValid(s *Session) bool {
	if s.Principal.SSOOrg == "" {
		return true
	}
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	c, ok := g.orgSSO[s.Principal.SSOOrg]
	return ok && c.Enabled && c.ProviderRev == s.Principal.SSORev && c.verified(emailDomain(s.Email))
}

// ---------------------------------------------------------------------------
// Settings. Callers hold a lock across instances and have called Reload.
// ---------------------------------------------------------------------------

// editOrgSSO changes and saves the settings of org.
func (g *Governance) editOrgSSO(org string, edit func(c *OrgSSO) error) (OrgSSO, error) {
	g.mu.RLock()
	o, ok := g.organizations[org]
	c := g.orgSSOLocked(org)
	var err error
	if ok && o.DeletingAt == nil && org != DefaultOrgID && org != g.workspace.OrgID {
		err = edit(&c)
	} else {
		err = ErrNotFound
	}
	g.mu.RUnlock()
	if err != nil {
		return OrgSSO{}, err
	}
	if err := g.saveStateErr(StateOrgSSO, org, c); err != nil {
		return OrgSSO{}, fmt.Errorf("saving the single sign-on settings: %w", err)
	}
	g.mu.Lock()
	g.orgSSO[org] = c
	g.mu.Unlock()
	// Connections made through settings that no longer hold. Changing them back, or
	// verifying a domain again, doesn't bring these back.
	g.mu.RLock()
	g.endAppsWhereLocked(func(a storedApp) bool {
		return a.SSOOrg == org && !(c.Enabled && c.ProviderRev == a.SSORev && c.verified(emailDomain(a.Email)))
	})
	g.mu.RUnlock()
	return c.clone(), nil
}

// UpdateOrgSSO replaces the provider settings of org. in.ClientSecret says only whether
// there is one now; the caller stores it, and says with newSecret whether it is another.
// With tried, single sign-on can only be made required for the provider as it is, which
// the caller has signed in with.
func (g *Governance) UpdateOrgSSO(org string, in SSOConfig, newSecret, tried bool) (OrgSSO, error) {
	in.Domains, in.OpenSignup, in.RedirectURL = nil, false, ""
	in, err := normalizeSSO(in)
	if err != nil {
		return OrgSSO{}, err
	}
	return g.editOrgSSO(org, func(c *OrgSSO) error {
		same := in.Enabled == c.Enabled && !newSecret && c.SameProvider(in) &&
			c.AllowUnverifiedEmail == in.AllowUnverifiedEmail && c.ClientSecretSet == (in.ClientSecret != "")
		if c.Enabled && c.EnforceSSO && in.EnforceSSO && !same {
			return ErrSSOEnforced
		}
		if in.EnforceSSO && !in.Enabled {
			return errors.New("turn single sign-on on before requiring it")
		}
		if in.EnforceSSO && !slices.ContainsFunc(c.OwnDomains, func(d OrgDomain) bool { return d.VerifiedAt != nil }) {
			return errors.New("verify a domain before requiring single sign-on")
		}
		if in.EnforceSSO && tried && !same {
			return errors.New("save the changes to the identity provider and sign in with it before you require it, so you know that it works")
		}
		if !same {
			c.ProviderRev = randomToken(8)
		}
		c.ClientSecretSet = in.ClientSecret != ""
		in.ClientSecret, in.SCIMTokenHash, in.Org = "", c.SCIMTokenHash, org
		c.SSOConfig = in
		return nil
	})
}

// SameProvider reports whether o signs people in at the same place as c.
func (c SSOConfig) SameProvider(o SSOConfig) bool {
	return c.Protocol == o.Protocol && strings.TrimRight(c.Issuer, "/") == strings.TrimRight(o.Issuer, "/") && c.ClientID == o.ClientID &&
		c.SAMLMetadata == o.SAMLMetadata && c.SAMLMetadataXML == o.SAMLMetadataXML
}

// AddOrgDomain starts verifying a domain. Adding one again returns the same record.
func (g *Governance) AddOrgDomain(org, domain string) (OrgSSO, error) {
	domain = strings.TrimSuffix(strings.ToLower(strings.TrimPrefix(strings.TrimSpace(domain), "@")), ".")
	if len(domain) > 240 || !domainRe.MatchString(domain) || net.ParseIP(domain) != nil {
		return OrgSSO{}, errors.New("enter a domain like example.com")
	}
	return g.editOrgSSO(org, func(c *OrgSSO) error {
		if slices.ContainsFunc(c.OwnDomains, func(d OrgDomain) bool { return d.Domain == domain }) {
			return nil
		}
		if len(c.OwnDomains) >= maxOrgDomains {
			return fmt.Errorf("an organization can have at most %d domains", maxOrgDomains)
		}
		c.OwnDomains = append(c.OwnDomains, OrgDomain{Domain: domain, Token: randomToken(16)})
		return nil
	})
}

// Covers reports whether the organization has verified the domain of email.
func (c OrgSSO) Covers(email string) bool { return c.verified(emailDomain(email)) }

// VerifyOrgDomain marks a domain as proven. The caller has seen its DNS record.
func (g *Governance) VerifyOrgDomain(org, domain string) (OrgSSO, error) {
	return g.editOrgSSO(org, func(c *OrgSSO) error {
		for other, oc := range g.orgSSO {
			if other != org && oc.verified(domain) {
				return ErrDomainTaken
			}
		}
		for i := range c.OwnDomains {
			if c.OwnDomains[i].Domain == domain {
				if c.OwnDomains[i].VerifiedAt == nil {
					now := time.Now().UTC()
					c.OwnDomains[i].VerifiedAt = &now
				}
				return nil
			}
		}
		return ErrNotFound
	})
}

// RemoveOrgDomain forgets a domain. People on it can no longer use the organization's
// single sign-on.
func (g *Governance) RemoveOrgDomain(org, domain string) (OrgSSO, error) {
	return g.editOrgSSO(org, func(c *OrgSSO) error {
		n := len(c.OwnDomains)
		c.OwnDomains = slices.DeleteFunc(c.OwnDomains, func(d OrgDomain) bool { return d.Domain == domain })
		if len(c.OwnDomains) == n {
			return ErrNotFound
		}
		return nil
	})
}

// ---------------------------------------------------------------------------
// Sign-in
// ---------------------------------------------------------------------------

// membershipsInOrgLocked returns email's memberships in org, the primary workspace's
// first.
func (g *Governance) membershipsInOrgLocked(org, email string) []*Member {
	primary := g.organizations[org].PrimaryWorkspaceID
	out := slices.DeleteFunc(g.membershipsLocked(email), func(m *Member) bool { return g.workspaces[m.TenantID].OrgID != org })
	slices.SortStableFunc(out, func(a, b *Member) int {
		switch {
		case a.TenantID == b.TenantID:
			return 0
		case a.TenantID == primary:
			return -1
		case b.TenantID == primary:
			return 1
		}
		return 0
	})
	return out
}

// SignInOrgSSO opens a session for someone the organization's own provider vouched
// for. People it doesn't know yet join the primary workspace with the default role, while
// the organization has fewer than maxPeople.
func (g *Governance) SignInOrgSSO(org string, id SSOIdentity, maxPeople int) (SignInResult, error) {
	email := strings.ToLower(strings.TrimSpace(id.Email))
	if at := strings.LastIndex(email, "@"); at <= 0 {
		return SignInResult{}, errors.New("identity provider did not return an email address")
	}
	if err := g.reloadState(true); err != nil {
		return SignInResult{}, errors.New("couldn't load your account; please try again")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	c, ok := g.orgSSO[org]
	primary := g.organizations[org].PrimaryWorkspaceID
	if !ok || !c.Enabled || primary == "" {
		return SignInResult{}, errors.New("single sign-on is not enabled for this organization")
	}
	if !c.verified(emailDomain(email)) {
		return SignInResult{}, fmt.Errorf("%s is not on a domain your organization has verified", email)
	}
	// Some providers, such as Entra ID, give a person another subject for each client.
	issuer := strings.TrimRight(id.Issuer, "/") + "|" + c.ClientID + "|"
	externalID := ""
	if id.Subject != "" {
		externalID = issuer + id.Subject
	}
	now := time.Now().UTC()
	members := g.membershipsInOrgLocked(org, email)
	for _, m := range members {
		if m.Status == "suspended" {
			return SignInResult{}, errors.New("your access to this organization is suspended")
		}
		// Another subject at the same provider is another person with a reused address.
		if externalID != "" && m.SSOExternalID != externalID && strings.HasPrefix(m.SSOExternalID, issuer) {
			return SignInResult{}, ErrIdentityMismatch
		}
	}
	signedUp := len(members) == 0
	if signedUp {
		if err := g.roomForLocked(org, email, maxPeople); err != nil {
			return SignInResult{}, err
		}
		// The id follows from the person, so two instances create the same member.
		sum := sha256.Sum256([]byte(org + "\x00" + email))
		memberID := "mem_" + hex.EncodeToString(sum[:12])
		if g.members[memberID] != nil { // someone who has since changed address
			memberID = newGovID("mem")
		}
		members = []*Member{{
			ID: memberID, TenantID: primary, Email: email,
			Role: c.DefaultRole, Source: "sso", CreatedAt: now,
		}}
	}
	for i, m := range members {
		next := *m
		next.Status = "active"
		if externalID != "" {
			next.SSOExternalID = externalID
		}
		if next.Name == "" {
			next.Name = id.Name
		}
		if i == 0 {
			next.LastActiveAt = now
		}
		if err := g.saveMemberLocked(next); err != nil {
			return SignInResult{}, err
		}
		*m = next
		g.members[m.ID] = m
	}
	return g.openSessionLocked(members[0], org, c.ProviderRev, signedUp, now), nil
}
