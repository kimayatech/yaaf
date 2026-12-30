package enterprise

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

// SessionCookieName is the HttpOnly cookie that carries a Studio SSO session.
const SessionCookieName = "yaaf_session"

// DefaultSessionTTL bounds how long a Studio session stays valid without re-authenticating.
const DefaultSessionTTL = 12 * time.Hour

// Member is a person with access to a workspace (tenant), provisioned by SSO or invitation.
type Member struct {
	ID         string `json:"id"`
	TenantID   string `json:"tenantId"`
	Email      string `json:"email"`
	Name       string `json:"name,omitempty"`
	Role       Role   `json:"role"`
	Status     string `json:"status"`               // active | invited
	Source     string `json:"source"`               // sso | invite | scim
	ExternalID string `json:"externalId,omitempty"` // IdP issuer + subject, bound at first SSO sign-in
	// SSOExternalID is ExternalID for the organization's own identity provider.
	SSOExternalID string    `json:"ssoExternalId,omitempty"`
	InvitedBy     string    `json:"invitedBy,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	LastActiveAt  time.Time `json:"lastActiveAt,omitempty"`
}

// APIKey is a workspace-scoped programmatic credential. Only a SHA-256 hash of the secret is kept.
type APIKey struct {
	ID         string    `json:"id"`
	TenantID   string    `json:"tenantId"`
	Name       string    `json:"name"`
	Prefix     string    `json:"prefix"`
	Role       Role      `json:"role"`
	CreatedBy  string    `json:"createdBy"`
	CreatedAt  time.Time `json:"createdAt"`
	LastUsedAt time.Time `json:"lastUsedAt,omitempty"`
	hash       [32]byte
}

// Session is an authenticated Studio browser session.
type Session struct {
	ID        string
	Principal Principal
	Email     string
	Name      string
	ExpiresAt time.Time
}

// Organization groups one or more isolated workspaces belonging to the same team or customer.
type Organization struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// PrimaryWorkspaceID is the workspace the organization was created with. Its
	// admins administer the whole organization: they are admins of every workspace
	// in it and may add new ones. Everyone else has only the roles they were given.
	PrimaryWorkspaceID string    `json:"primaryWorkspaceId,omitempty"`
	CreatedAt          time.Time `json:"createdAt"`
	// NamePending is true while the name is still the one signup gave it, after the
	// person who signed up. Studio asks for the real one.
	NamePending bool `json:"namePending,omitempty"`
	// Account is what the operator shows next to its account page.
	Account *AccountStatus `json:"account,omitempty"`
	// Limits are the organization's own, set by the operator. Nil inherits the server's.
	Limits *OrgLimits `json:"limits,omitempty"`
	// DeletingAt is when the organization's deletion began. Its agents stop and nobody
	// can use it from then on, though some of its data may not be deleted yet.
	DeletingAt *time.Time `json:"deletingAt,omitempty"`
}

// DefaultOrgID is the organization owning the operator's default workspace.
const DefaultOrgID = "org_default"

// Workspace holds tenant-level settings shown in Studio.
type Workspace struct {
	ID             string `json:"id"`
	OrgID          string `json:"orgId,omitempty"`
	Name           string `json:"name"`
	DefaultHarness string `json:"defaultHarness"`
	DefaultModel   string `json:"defaultModel"`
	// DefaultClusterID is where Studio points new agents: "local" for the
	// embedded agent plane, or a fleet cluster id. Empty means nobody has
	// chosen yet. Changing it does not move existing agents.
	DefaultClusterID string `json:"defaultClusterId,omitempty"`
	// NameConfirmed is true once an admin has saved a name, even the one the
	// workspace started with. It is read-only: updates ignore it.
	NameConfirmed bool `json:"nameConfirmed,omitempty"`
	// RetentionDays is how long run data is kept; 0 keeps it forever. It is
	// a pointer so an update that omits it leaves the stored value alone.
	RetentionDays *int `json:"retentionDays,omitempty"`
	// EndUserLimits caps how many runs one end user (an end-user JWT subject)
	// may start. Nil or zero values mean no limit.
	EndUserLimits *EndUserLimits `json:"endUserLimits,omitempty"`
	// MonthlyBudgetUSD stops new runs once the tenant's estimated model spend
	// this calendar month (UTC) reaches it. Nil or 0 means no budget. Send 0
	// to clear it.
	MonthlyBudgetUSD *float64 `json:"monthlyBudgetUsd,omitempty"`
	// AccountLimits apply to each customer account that has none of its own.
	AccountLimits *AccountLimits `json:"accountLimits,omitempty"`
}

// DefaultRetentionDays applies to workspaces that never set retention.
const DefaultRetentionDays = 30

// Retention returns the workspace's retention in days (0 keeps data forever).
func (w Workspace) Retention() int {
	if w.RetentionDays == nil {
		return DefaultRetentionDays
	}
	return *w.RetentionDays
}

func intPtr(v int) *int { return &v }

func validateRetention(d *int) error {
	if d != nil && *d < 0 {
		return fmt.Errorf("retentionDays must be 0 (keep forever) or a positive number of days")
	}
	return nil
}

func normalizeBudget(b *float64) *float64 {
	if b == nil || *b <= 0 {
		return nil
	}
	v := *b
	return &v
}

// EndUserLimits are per-end-user run quotas. Each control-plane replica
// counts on its own, so with N replicas the effective limit is up to N times
// the value set.
type EndUserLimits struct {
	RunsPerMinute int `json:"runsPerMinute"`
	RunsPerDay    int `json:"runsPerDay"`
}

func normalizeLimits(l *EndUserLimits) *EndUserLimits {
	if l == nil {
		return nil
	}
	out := *l
	if out.RunsPerMinute < 0 {
		out.RunsPerMinute = 0
	}
	if out.RunsPerDay < 0 {
		out.RunsPerDay = 0
	}
	if out.RunsPerMinute == 0 && out.RunsPerDay == 0 {
		return nil
	}
	return &out
}

// SSOConfig configures workspace single sign-on.
type SSOConfig struct {
	Enabled      bool   `json:"enabled"`
	Protocol     string `json:"protocol"` // oidc | saml
	Issuer       string `json:"issuer,omitempty"`
	ClientID     string `json:"clientId,omitempty"`
	ClientSecret string `json:"clientSecret,omitempty"`
	RedirectURL  string `json:"redirectUrl,omitempty"` // optional override; derived from request host otherwise
	SAMLMetadata string `json:"samlMetadataUrl,omitempty"`
	// SAMLMetadataXML is the IdP metadata pasted in, used instead of SAMLMetadata.
	SAMLMetadataXML string   `json:"samlMetadataXml,omitempty"`
	EnforceSSO      bool     `json:"enforceSso"`           // when true, Studio requires a signed-in session
	Domains         []string `json:"allowedDomains"`       // verified email domains allowed to sign in (empty = invited members only)
	OpenSignup      bool     `json:"openSignup,omitempty"` // when true, any verified SSO user gets their own isolated organization & workspace as admin
	DefaultRole     Role     `json:"defaultRole"`          // role for new users from allowed domains
	DisplayName     string   `json:"displayName,omitempty"`
	// AllowUnverifiedEmail admits IdPs that don't send email_verified (for example
	// Microsoft Entra ID). Leave it off unless your IdP only issues verified emails.
	AllowUnverifiedEmail bool `json:"allowUnverifiedEmail,omitempty"`
	// SCIMTokenHash is the SHA-256 of the SCIM provisioning bearer token (hex). It is
	// set only by RotateSCIMToken and never accepted from a settings update.
	SCIMTokenHash string `json:"scimTokenHash,omitempty"`
	// Org is the organization these settings belong to, "" for the operator's.
	Org string `json:"-"`
}

// Redacted returns the config without the client secret, for API responses.
func (c SSOConfig) Redacted() map[string]any {
	return map[string]any{
		"enabled":              c.Enabled,
		"protocol":             c.Protocol,
		"issuer":               c.Issuer,
		"clientId":             c.ClientID,
		"clientSecretSet":      c.ClientSecret != "",
		"redirectUrl":          c.RedirectURL,
		"samlMetadataUrl":      c.SAMLMetadata,
		"samlMetadataXml":      c.SAMLMetadataXML,
		"enforceSso":           c.EnforceSSO,
		"allowedDomains":       c.Domains,
		"openSignup":           c.OpenSignup,
		"defaultRole":          c.DefaultRole,
		"displayName":          c.DisplayName,
		"allowUnverifiedEmail": c.AllowUnverifiedEmail,
		"scimEnabled":          c.SCIMTokenHash != "",
	}
}

var (
	ErrNotFound         = errors.New("not found")
	ErrLastAdmin        = errors.New("a workspace needs at least one admin")
	ErrMemberNotSaved   = errors.New("couldn't save the member; try again")
	ErrInvalidRole      = errors.New("role must be admin, developer or viewer")
	ErrDomainDenied     = errors.New("your email domain is not allowed to sign in to this workspace")
	ErrWorkspaceLimit   = errors.New("this organization has reached its workspace limit")
	ErrPrimaryWorkspace = errors.New("this is the organization's primary workspace; delete its other workspaces first")
	ErrUnsafeSignup     = errors.New("open signup can't be combined with unverified emails: anyone could sign up as someone else")
	ErrIdentityMismatch = errors.New("this email is linked to a different account at the identity provider; ask an admin to re-invite you")
	ErrNoAdminYet       = errors.New("this workspace has no admin yet; ask the operator to invite an admin or sign in with the bootstrap admin key")
)

// ValidRole reports whether r is one of the RBAC roles.
func ValidRole(r Role) bool {
	return r == RoleAdmin || r == RoleDeveloper || r == RoleViewer
}

func (g *Governance) initIdentity() {
	g.members = make(map[string]*Member)
	g.managedKeys = make(map[string]*APIKey)
	g.sessions = make(map[string]*Session)
	g.organizations = map[string]Organization{
		DefaultOrgID: {ID: DefaultOrgID, Name: "Default organization", CreatedAt: time.Now().UTC()},
	}
	g.workspace = Workspace{
		ID:             "default",
		OrgID:          DefaultOrgID,
		Name:           "Default workspace",
		DefaultHarness: "claude-agent-sdk",
		DefaultModel:   "claude-sonnet-5-5",
		RetentionDays:  intPtr(DefaultRetentionDays),
	}
	g.workspaces = map[string]Workspace{
		g.workspace.ID: g.workspace,
	}
	g.sso = SSOConfig{Protocol: "oidc", DefaultRole: RoleViewer}
	g.orgSSO = make(map[string]OrgSSO)
}

// OrganizationByID returns an organization by ID.
func (g *Governance) OrganizationByID(id string) (Organization, bool) {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	o, ok := g.organizations[id]
	return o, ok
}

// ListWorkspacesForOrg returns workspaces belonging to orgID, sorted by ID.
func (g *Governance) ListWorkspacesForOrg(orgID string) []Workspace {
	if strings.TrimSpace(orgID) == "" {
		return nil
	}
	all := g.ListWorkspaces()
	out := make([]Workspace, 0, len(all))
	for _, ws := range all {
		if ws.OrgID == orgID {
			out = append(out, ws)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Workspace
// ---------------------------------------------------------------------------

func (g *Governance) Workspace() Workspace {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.workspace
}

func (g *Governance) WorkspaceByID(id string) (Workspace, bool) {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	if id == "" || id == g.workspace.ID {
		return g.workspace, true
	}
	ws, ok := g.workspaces[id]
	return ws, ok
}

func (g *Governance) ListWorkspaces() []Workspace {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]Workspace, 0, len(g.workspaces)+1)
	seen := map[string]bool{}
	out = append(out, g.workspace)
	seen[g.workspace.ID] = true
	var rest []Workspace
	for id, ws := range g.workspaces {
		if seen[id] {
			continue
		}
		rest = append(rest, ws)
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i].ID < rest[j].ID })
	return append(out, rest...)
}

func slugifyWorkspaceID(name string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func validWorkspaceID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i, r := range id {
		alnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 && !alnum {
			return false
		}
		if !alnum && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// CreateWorkspace creates and persists a new workspace (tenant) with its own defaults.
func (g *Governance) CreateWorkspace(w Workspace) (Workspace, error) {
	return g.CreateWorkspaceWithLimit(w, Unlimited)
}

// CreateWorkspaceWithLimit is CreateWorkspace that refuses to take the organization
// past maxPerOrg workspaces (Unlimited = no limit). The count and the insert happen under one
// lock, so concurrent requests can't slip past the limit.
func (g *Governance) CreateWorkspaceWithLimit(w Workspace, maxPerOrg int) (Workspace, error) {
	name := strings.TrimSpace(w.Name)
	if name == "" {
		return Workspace{}, fmt.Errorf("workspace name is required")
	}
	id := strings.TrimSpace(w.ID)
	if id == "" {
		id = slugifyWorkspaceID(name)
	}
	if !validWorkspaceID(id) {
		return Workspace{}, fmt.Errorf("invalid workspace id %q (use letters, digits, ., _, -)", id)
	}
	if err := validateRetention(w.RetentionDays); err != nil {
		return Workspace{}, err
	}
	if err := w.AccountLimits.Validate(); err != nil {
		return Workspace{}, err
	}

	g.mu.Lock()
	if id == g.workspace.ID {
		g.mu.Unlock()
		return Workspace{}, fmt.Errorf("workspace %q already exists", id)
	}
	if _, exists := g.workspaces[id]; exists {
		g.mu.Unlock()
		return Workspace{}, fmt.Errorf("workspace %q already exists", id)
	}
	orgID := strings.TrimSpace(w.OrgID)
	if orgID == "" {
		orgID = g.workspace.OrgID
		if orgID == "" {
			orgID = DefaultOrgID
		}
	}
	old, reused := g.deletedWorkspaces[id]
	if reused && (old.OrgID != orgID || old.forgotten()) {
		// Its audit log and usage belong to another organization.
		g.mu.Unlock()
		return Workspace{}, fmt.Errorf("workspace id %q was used before; choose another", id)
	}
	for _, d := range g.deletedWorkspaces {
		if d.OrgID == orgID && d.forgotten() {
			// Late data of the deleted one is still being looked for by this id.
			g.mu.Unlock()
			return Workspace{}, fmt.Errorf("organization id %q was used before; choose another", orgID)
		}
	}
	if maxPerOrg >= 0 {
		n := 0
		for _, other := range g.workspaces {
			if other.OrgID == orgID {
				n++
			}
		}
		if n >= maxPerOrg {
			g.mu.Unlock()
			return Workspace{}, fmt.Errorf("%w (%d)", ErrWorkspaceLimit, maxPerOrg)
		}
	}
	ws := Workspace{
		ID:               id,
		OrgID:            orgID,
		Name:             name,
		DefaultHarness:   strings.TrimSpace(w.DefaultHarness),
		DefaultModel:     strings.TrimSpace(w.DefaultModel),
		NameConfirmed:    true,
		DefaultClusterID: strings.TrimSpace(w.DefaultClusterID),
		RetentionDays:    intPtr(g.workspace.Retention()),
		// Spend caps and end-user quotas given at creation apply from the
		// first run, not only after a later update.
		EndUserLimits:    normalizeLimits(w.EndUserLimits),
		MonthlyBudgetUSD: normalizeBudget(w.MonthlyBudgetUSD),
		AccountLimits:    w.AccountLimits,
	}
	if w.RetentionDays != nil {
		ws.RetentionDays = intPtr(*w.RetentionDays)
	}
	if ws.DefaultHarness == "" {
		ws.DefaultHarness = g.workspace.DefaultHarness
	}
	if ws.DefaultModel == "" {
		ws.DefaultModel = g.workspace.DefaultModel
	}
	// Only the operator's own organization can use the operator's default cluster.
	if ws.DefaultClusterID == "" && (orgID == DefaultOrgID || orgID == g.workspace.OrgID) {
		ws.DefaultClusterID = g.workspace.DefaultClusterID
	}
	if g.workspaces == nil {
		g.workspaces = make(map[string]Workspace)
	}
	g.workspaces[id] = ws
	delete(g.deletedWorkspaces, id)
	g.mu.Unlock()

	g.persistState(StateWorkspace, id, ws)
	if reused {
		g.deleteState(StateDeletedWorkspace, id)
	}
	return ws, nil
}

func (g *Governance) UpdateWorkspace(w Workspace) Workspace {
	ws, _ := g.UpdateWorkspaceByID(g.workspace.ID, w)
	return ws
}

// ForgetCluster clears a removed cluster from every workspace that used it as
// the default, so new agents aren't pointed at it.
func (g *Governance) ForgetCluster(clusterID string) {
	if clusterID == "" {
		return
	}
	g.refresh()
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, ws := range g.workspaces {
		if id == g.workspace.ID || ws.DefaultClusterID != clusterID {
			continue
		}
		ws.DefaultClusterID = ""
		g.workspaces[id] = ws
		g.persistState(StateWorkspace, id, ws)
	}
	if g.workspace.DefaultClusterID == clusterID {
		g.workspace.DefaultClusterID = ""
		g.workspaces[g.workspace.ID] = g.workspace
		g.persistState(StateWorkspace, "current", g.workspace)
	}
}

// UpdateWorkspaceByID applies the fields set in w. Empty strings and nil
// pointers leave the stored values unchanged. A workspace that doesn't exist (any more)
// is ErrNotFound: creating it here would lose which organization it belonged to.
func (g *Governance) UpdateWorkspaceByID(id string, w Workspace) (Workspace, error) {
	if err := validateRetention(w.RetentionDays); err != nil {
		return Workspace{}, err
	}
	if err := w.AccountLimits.Validate(); err != nil {
		return Workspace{}, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if id == "" || id == g.workspace.ID {
		if strings.TrimSpace(w.Name) != "" {
			g.workspace.Name = strings.TrimSpace(w.Name)
			g.workspace.NameConfirmed = true
		}
		if w.DefaultHarness != "" {
			g.workspace.DefaultHarness = w.DefaultHarness
		}
		if w.DefaultModel != "" {
			g.workspace.DefaultModel = w.DefaultModel
		}
		if id := strings.TrimSpace(w.DefaultClusterID); id != "" {
			g.workspace.DefaultClusterID = id
		}
		if w.RetentionDays != nil {
			g.workspace.RetentionDays = intPtr(*w.RetentionDays)
		}
		if w.EndUserLimits != nil {
			g.workspace.EndUserLimits = normalizeLimits(w.EndUserLimits)
		}
		if w.MonthlyBudgetUSD != nil {
			g.workspace.MonthlyBudgetUSD = normalizeBudget(w.MonthlyBudgetUSD)
		}
		if w.AccountLimits != nil {
			g.workspace.AccountLimits = w.AccountLimits
		}
		if g.workspaces == nil {
			g.workspaces = make(map[string]Workspace)
		}
		g.workspaces[g.workspace.ID] = g.workspace
		g.persistState(StateWorkspace, "current", g.workspace)
		return g.workspace, nil
	}
	if !validWorkspaceID(id) {
		return Workspace{}, fmt.Errorf("invalid workspace id %q", id)
	}
	cur, ok := g.workspaces[id]
	if !ok {
		return Workspace{}, ErrNotFound
	}
	if strings.TrimSpace(w.Name) != "" {
		cur.Name = strings.TrimSpace(w.Name)
		cur.NameConfirmed = true
	}
	if w.DefaultHarness != "" {
		cur.DefaultHarness = w.DefaultHarness
	}
	if w.DefaultModel != "" {
		cur.DefaultModel = w.DefaultModel
	}
	if cid := strings.TrimSpace(w.DefaultClusterID); cid != "" {
		cur.DefaultClusterID = cid
	}
	if w.RetentionDays != nil {
		cur.RetentionDays = intPtr(*w.RetentionDays)
	}
	if w.EndUserLimits != nil {
		cur.EndUserLimits = normalizeLimits(w.EndUserLimits)
	}
	if w.MonthlyBudgetUSD != nil {
		cur.MonthlyBudgetUSD = normalizeBudget(w.MonthlyBudgetUSD)
	}
	if w.AccountLimits != nil {
		cur.AccountLimits = w.AccountLimits
	}
	if g.workspaces == nil {
		g.workspaces = make(map[string]Workspace)
	}
	g.workspaces[id] = cur
	g.persistState(StateWorkspace, id, cur)
	return cur, nil
}

func (g *Governance) DeleteWorkspace(id string) error {
	id = strings.TrimSpace(id)
	g.mu.Lock()
	if id == "" || id == g.workspace.ID || id == "default" {
		g.mu.Unlock()
		return fmt.Errorf("cannot delete the default workspace")
	}
	ws, ok := g.workspaces[id]
	if !ok {
		g.mu.Unlock()
		return fmt.Errorf("workspace %q not found", id)
	}
	// The primary workspace's admins administer the organization, so it goes last,
	// and takes the then empty organization with it.
	dropOrg := ""
	if org, ok := g.organizations[ws.OrgID]; ok && org.PrimaryWorkspaceID == id {
		for other, rec := range g.workspaces {
			if other != id && rec.OrgID == ws.OrgID {
				g.mu.Unlock()
				return ErrPrimaryWorkspace
			}
		}
		dropOrg = ws.OrgID
	}
	g.mu.Unlock()
	if err := g.saveDeleted(DeletedWorkspace{ID: id, OrgID: ws.OrgID, At: time.Now().UTC()}); err != nil {
		return err
	}
	if err := g.deleteStateErr(StateWorkspace, id); err != nil {
		return err
	}
	g.mu.Lock()
	delete(g.workspaces, id)
	g.mu.Unlock()
	if dropOrg != "" {
		return g.ForgetOrganization(dropOrg)
	}
	return nil
}

// ---------------------------------------------------------------------------
// SSO configuration
// ---------------------------------------------------------------------------

func (g *Governance) SSO() SSOConfig {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	c := g.sso
	c.Domains = append([]string(nil), g.sso.Domains...)
	return c
}

// UpdateSSO replaces the SSO config. An empty ClientSecret keeps the stored one.
func (g *Governance) UpdateSSO(c SSOConfig) (SSOConfig, error) {
	c, err := normalizeSSO(c)
	if err != nil {
		return SSOConfig{}, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if c.ClientSecret == "" {
		c.ClientSecret = g.sso.ClientSecret
	}
	c.SCIMTokenHash = g.sso.SCIMTokenHash // rotated only through RotateSCIMToken
	g.sso = c
	if c.Enabled && c.EnforceSSO {
		g.EnforceAuth = true
	}
	g.persistState(StateSSO, "current", c)
	return c, nil
}

// normalizeSSO fills in defaults and checks the settings.
func normalizeSSO(c SSOConfig) (SSOConfig, error) {
	if c.Protocol == "" {
		c.Protocol = "oidc"
	}
	if c.Protocol != "oidc" && c.Protocol != "saml" {
		return SSOConfig{}, fmt.Errorf("protocol must be oidc or saml")
	}
	if c.DefaultRole == "" {
		c.DefaultRole = RoleViewer
	}
	if !ValidRole(c.DefaultRole) {
		return SSOConfig{}, ErrInvalidRole
	}
	if c.OpenSignup && c.AllowUnverifiedEmail {
		return SSOConfig{}, ErrUnsafeSignup
	}
	c.Issuer = strings.TrimRight(strings.TrimSpace(c.Issuer), "/")
	doms := make([]string, 0, len(c.Domains))
	for _, d := range c.Domains {
		d = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d), "@"))
		if d != "" {
			doms = append(doms, d)
		}
	}
	c.Domains = doms
	if c.Enabled && c.Protocol == "oidc" && (c.Issuer == "" || c.ClientID == "") {
		return SSOConfig{}, fmt.Errorf("issuer and clientId are required to enable OIDC")
	}
	c.SAMLMetadata = strings.TrimSpace(c.SAMLMetadata)
	c.SAMLMetadataXML = strings.TrimSpace(c.SAMLMetadataXML)
	if c.Enabled && c.Protocol == "saml" {
		if err := validateSAMLConfig(c); err != nil {
			return SSOConfig{}, err
		}
	}
	return c, nil
}

// ---------------------------------------------------------------------------
// Members
// ---------------------------------------------------------------------------

func (g *Governance) ListMembers() []Member {
	return g.ListMembersForTenant("")
}

// ListMembersForTenant returns members of tenantID, or all members when tenantID is empty.
func (g *Governance) ListMembersForTenant(tenantID string) []Member {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]Member, 0, len(g.members))
	for _, m := range g.members {
		if tenantID != "" && m.TenantID != tenantID {
			continue
		}
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// memberInTenantLocked returns email's membership of tenantID. A person has at most
// one per workspace, and may have one in several workspaces.
func (g *Governance) memberInTenantLocked(tenantID, email string) *Member {
	email = strings.ToLower(strings.TrimSpace(email))
	for _, m := range g.members {
		if m.Email == email && m.TenantID == tenantID {
			return m
		}
	}
	return nil
}

// membershipsLocked returns all of email's memberships, oldest first.
func (g *Governance) membershipsLocked(email string) []*Member {
	email = strings.ToLower(strings.TrimSpace(email))
	var out []*Member
	for _, m := range g.members {
		if m.Email == email {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// primaryWorkspaceLocked returns the primary workspace of the customer organization
// that tenantID belongs to, or "" (the operator's organization has none).
func (g *Governance) primaryWorkspaceLocked(tenantID string) string {
	ws, ok := g.workspaces[tenantID]
	if !ok || ws.OrgID == "" || ws.OrgID == DefaultOrgID || ws.OrgID == g.workspace.OrgID {
		return ""
	}
	return g.organizations[ws.OrgID].PrimaryWorkspaceID
}

// roleInTenantLocked is the role a person holds in a workspace: admin when they are an
// admin of the organization's primary workspace, otherwise the role of their own
// active membership there.
func (g *Governance) roleInTenantLocked(tenantID, email string) (Role, bool) {
	if primary := g.primaryWorkspaceLocked(tenantID); primary != "" {
		if m := g.memberInTenantLocked(primary, email); m != nil && m.Status == "active" && m.Role == RoleAdmin {
			return RoleAdmin, true
		}
	}
	if m := g.memberInTenantLocked(tenantID, email); m != nil && m.Status == "active" {
		return m.Role, true
	}
	return "", false
}

// RoleInTenant is the role a signed-in person holds in tenantID, if any.
func (g *Governance) RoleInTenant(tenantID string, p Principal) (Role, bool) {
	if tenantID == "" || p.Email == "" {
		return "", false
	}
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	if !g.sessionReachesLocked(p, tenantID) {
		return "", false
	}
	return g.roleInTenantLocked(tenantID, p.Email)
}

// TenantRoles maps every workspace a signed-in person can use to their role in it.
func (g *Governance) TenantRoles(p Principal) map[string]Role {
	email := p.Email
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := map[string]Role{}
	for _, m := range g.membershipsLocked(email) {
		if role, ok := g.roleInTenantLocked(m.TenantID, email); ok && g.sessionReachesLocked(p, m.TenantID) {
			out[m.TenantID] = role
		}
	}
	for id := range g.workspaces {
		if role, ok := g.roleInTenantLocked(id, email); ok && g.sessionReachesLocked(p, id) {
			out[id] = role
		}
	}
	return out
}

// IsOrgAdmin reports whether a signed-in person administers the organization orgID.
func (g *Governance) IsOrgAdmin(orgID string, p Principal) bool {
	if orgID == "" || orgID == DefaultOrgID || p.Email == "" {
		return false
	}
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	primary := g.organizations[orgID].PrimaryWorkspaceID
	if primary == "" || !g.sessionReachesLocked(p, primary) {
		return false
	}
	role, ok := g.roleInTenantLocked(primary, p.Email)
	return ok && role == RoleAdmin
}

// Invitation is a pending membership as the invited person sees it.
type Invitation struct {
	ID            string    `json:"id"`
	WorkspaceID   string    `json:"workspaceId"`
	WorkspaceName string    `json:"workspaceName"`
	OrgName       string    `json:"orgName,omitempty"`
	Role          Role      `json:"role"`
	InvitedBy     string    `json:"invitedBy,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
}

// ListInvitations returns the invitations waiting for a signed-in person, oldest first.
func (g *Governance) ListInvitations(p Principal) []Invitation {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.invitationsLocked(slices.DeleteFunc(g.membershipsLocked(p.Email), func(m *Member) bool { return !g.mayAnswerLocked(p, m) }))
}

func (g *Governance) invitationsLocked(memberships []*Member) []Invitation {
	out := []Invitation{}
	for _, m := range memberships {
		if m.Status != "invited" {
			continue
		}
		inv := Invitation{ID: m.ID, WorkspaceID: m.TenantID, WorkspaceName: m.TenantID, Role: m.Role, InvitedBy: m.InvitedBy, CreatedAt: m.CreatedAt}
		if ws, ok := g.workspaces[m.TenantID]; ok {
			inv.WorkspaceName = ws.Name
			inv.OrgName = g.organizations[ws.OrgID].Name
		}
		out = append(out, inv)
	}
	return out
}

// AcceptInvitation activates a pending membership of the signed-in person.
func (g *Governance) AcceptInvitation(p Principal, id string) (Member, error) {
	email := p.Email
	g.refresh()
	g.mu.Lock()
	defer g.mu.Unlock()
	m, ok := g.members[id]
	if !ok || m.Email != strings.ToLower(strings.TrimSpace(email)) || m.Status != "invited" || !g.mayAnswerLocked(p, m) {
		return Member{}, ErrNotFound
	}
	now := time.Now().UTC()
	// The identity is the one they already signed in with.
	for _, other := range g.membershipsLocked(email) {
		if m.ExternalID == "" && other.ExternalID != "" {
			m.ExternalID = other.ExternalID
		}
		if m.Name == "" {
			m.Name = other.Name
		}
	}
	m.Status = "active"
	m.LastActiveAt = now
	g.persistState(StateMember, m.ID, m)
	if m.TenantID == g.workspace.ID {
		// Operator members always work from the operator workspace.
		for _, s := range g.sessions {
			if s.Email == m.Email && s.Principal.SSOOrg == "" {
				s.Principal = Principal{TenantID: m.TenantID, Subject: m.Email, Role: m.Role}
				g.persistSessionLocked(s)
			}
		}
	}
	return *m, nil
}

// DeclineInvitation removes a pending membership of the signed-in person.
func (g *Governance) DeclineInvitation(p Principal, id string) (Member, error) {
	g.refresh()
	g.mu.Lock()
	defer g.mu.Unlock()
	m, ok := g.members[id]
	if !ok || m.Email != strings.ToLower(strings.TrimSpace(p.Email)) || m.Status != "invited" || !g.mayAnswerLocked(p, m) {
		return Member{}, ErrNotFound
	}
	delete(g.members, id)
	g.deleteState(StateMember, id)
	return *m, nil
}

// InviteMember adds (or re-invites) a member by email into the default workspace.
func (g *Governance) InviteMember(email, name string, role Role, invitedBy string) (Member, error) {
	return g.InviteMemberForTenant("", email, name, role, invitedBy)
}

// InviteMemberForTenant adds (or re-invites) a member by email into tenantID.
func (g *Governance) InviteMemberForTenant(tenantID, email, name string, role Role, invitedBy string) (Member, error) {
	return g.InviteMemberWithLimit(tenantID, email, name, role, invitedBy, Unlimited)
}

// InviteMemberWithLimit is InviteMemberForTenant that refuses to take the workspace's
// organization past maxPerOrg people. Someone who already belongs to one of its
// workspaces can always be added to another.
func (g *Governance) InviteMemberWithLimit(tenantID, email, name string, role Role, invitedBy string, maxPerOrg int) (Member, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if a, err := mail.ParseAddress(email); err != nil || a.Address != email || strings.ContainsFunc(email, unicode.IsControl) {
		return Member{}, fmt.Errorf("a valid email is required")
	}
	if role == "" {
		role = RoleViewer
	}
	if !ValidRole(role) {
		return Member{}, ErrInvalidRole
	}
	g.refresh()
	g.mu.Lock()
	defer g.mu.Unlock()
	targetTenant := strings.TrimSpace(tenantID)
	if targetTenant == "" {
		targetTenant = g.workspace.ID
	}
	if m := g.memberInTenantLocked(targetTenant, email); m != nil {
		// Re-inviting changes the role, so it gets the same last-admin check.
		if err := g.setRoleLocked(m, role); err != nil {
			return Member{}, err
		}
		if name != "" {
			m.Name = name
		}
		g.persistState(StateMember, m.ID, m)
		return *m, nil
	}
	if err := g.roomForLocked(g.workspaces[targetTenant].OrgID, email, maxPerOrg); err != nil {
		return Member{}, err
	}
	m := &Member{
		ID:        newGovID("mem"),
		TenantID:  targetTenant,
		Email:     email,
		Name:      name,
		Role:      role,
		Status:    "invited",
		Source:    "invite",
		InvitedBy: invitedBy,
		CreatedAt: time.Now().UTC(),
	}
	g.members[m.ID] = m
	g.persistState(StateMember, m.ID, m)
	return *m, nil
}

func (g *Governance) adminCountLocked() int {
	return g.adminCountForTenantLocked(g.workspace.ID)
}

func (g *Governance) adminCountForTenantLocked(tenantID string) int {
	n := 0
	for _, m := range g.members {
		if (tenantID == "" || m.TenantID == tenantID) && m.Role == RoleAdmin && m.Status == "active" {
			n++
		}
	}
	return n
}

func (g *Governance) UpdateMemberRole(id string, role Role) (Member, error) {
	return g.UpdateMemberRoleForTenant("", id, role)
}

func (g *Governance) UpdateMemberRoleForTenant(tenantID, id string, role Role) (Member, error) {
	if !ValidRole(role) {
		return Member{}, ErrInvalidRole
	}
	_ = g.Reload() // what they lose with the role depends on their other memberships
	g.mu.Lock()
	defer g.mu.Unlock()
	m, ok := g.members[id]
	if !ok || (tenantID != "" && m.TenantID != tenantID) {
		return Member{}, ErrNotFound
	}
	if err := g.setRoleLocked(m, role); err != nil {
		return Member{}, err
	}
	g.persistState(StateMember, m.ID, m)
	return *m, nil
}

var roleRank = map[Role]int{RoleViewer: 1, RoleDeveloper: 2, RoleAdmin: 3}

// setRoleLocked changes a member's role, keeping at least one active admin in
// their workspace, and carries the change to their live sessions and keys.
func (g *Governance) setRoleLocked(m *Member, role Role) error {
	if m.Role == role {
		return nil
	}
	if m.Role == RoleAdmin && m.Status == "active" && g.adminCountForTenantLocked(m.TenantID) <= 1 {
		return ErrLastAdmin
	}
	m.Role = role
	g.roleChangedLocked(m)
	return nil
}

// roleChangedLocked brings sessions and keys in line with m's new role.
func (g *Governance) roleChangedLocked(m *Member) {
	for _, s := range g.sessions {
		if s.Email == m.Email && s.Principal.TenantID == m.TenantID {
			s.Principal.Role = m.Role
			g.persistSessionLocked(s)
		}
	}
	g.capKeysLocked(m)
	g.endDerivedAppsLocked(m.TenantID, m.Email)
}

// capKeysLocked keeps keys from outranking the member who created them, after m's
// membership changed or was removed. Admins of a primary workspace can create keys
// across the organization, so a change there reaches all of its workspaces.
func (g *Governance) capKeysLocked(m *Member) {
	orgWide := ""
	if g.primaryWorkspaceLocked(m.TenantID) == m.TenantID {
		orgWide = g.workspaces[m.TenantID].OrgID
	}
	for kid, k := range g.managedKeys {
		if k.CreatedBy != m.Email {
			continue
		}
		if k.TenantID != m.TenantID && (orgWide == "" || g.workspaces[k.TenantID].OrgID != orgWide) {
			continue
		}
		role, ok := g.roleInTenantLocked(k.TenantID, m.Email)
		if cur := g.members[m.ID]; !ok && cur != nil && k.TenantID == m.TenantID {
			role, ok = cur.Role, true // invited or suspended: the role they'd have
		}
		switch {
		case !ok, k.Role == RoleMetering && role != RoleAdmin:
			delete(g.managedKeys, kid)
			g.deleteState(StateAPIKey, kid)
		case roleRank[k.Role] > roleRank[role]:
			k.Role = role
			g.persistKeyLocked(k)
		}
	}
}

func (g *Governance) RemoveMember(id string) error {
	return g.RemoveMemberForTenant("", id)
}

func (g *Governance) RemoveMemberForTenant(tenantID, id string) error {
	g.refresh()
	g.mu.Lock()
	defer g.mu.Unlock()
	m, ok := g.members[id]
	if !ok || (tenantID != "" && m.TenantID != tenantID) {
		return ErrNotFound
	}
	if m.Role == RoleAdmin && m.Status == "active" && g.adminCountForTenantLocked(m.TenantID) <= 1 {
		return ErrLastAdmin
	}
	delete(g.members, id)
	g.deleteState(StateMember, id)
	if len(g.membershipsLocked(m.Email)) == 0 {
		g.deleteState(StateSignupEmail, m.Email)
	}
	g.endSessionsLocked(m.TenantID, m.Email)
	// Keys the member created stop working with them.
	g.capKeysLocked(m)
	return nil
}

// endSessionsLocked ends email's sessions that were opened in tenantID, and the apps
// connected to it for them. The person's
// sessions in other workspaces are none of that workspace's business.
func (g *Governance) endSessionsLocked(tenantID, email string) {
	g.endAppsLocked(tenantID, email)
	for sid, s := range g.sessions {
		if s.Email == email && s.Principal.TenantID == tenantID {
			delete(g.sessions, sid)
			g.deleteState(StateSession, sid)
		}
	}
	// And persisted ones this replica hasn't loaded.
	if g.persist == nil {
		return
	}
	all, err := g.persist.ListState(StateSession)
	if err != nil {
		log.Printf("governance: listing sessions: %v", err)
		return
	}
	for sid, raw := range all {
		var ps persistedSession
		if json.Unmarshal(raw, &ps) == nil && ps.Email == email && ps.Principal.TenantID == tenantID {
			g.deleteState(StateSession, sid)
		}
	}
}

func (g *Governance) persistSessionLocked(s *Session) {
	g.persistState(StateSession, s.ID, persistedSession{
		ID: s.ID, Principal: s.Principal, Email: s.Email, Name: s.Name, ExpiresAt: s.ExpiresAt,
	})
}

func (g *Governance) persistKeyLocked(k *APIKey) {
	g.persistState(StateAPIKey, k.ID, persistedAPIKey{APIKey: *k, Hash: k.hash[:]})
}

// ---------------------------------------------------------------------------
// Sessions (SSO sign-in)
// ---------------------------------------------------------------------------

// SSOIdentity is a verified identity asserted by the IdP.
type SSOIdentity struct {
	Issuer  string
	Subject string
	Email   string
	Name    string
	// Join is what someone chose at their first sign-in with open signup: the id of an
	// invitation, JoinNone for an organization of their own, or "" if they weren't asked.
	Join string
}

// SignInSSOUser signs in by email alone. Prefer SignInSSOIdentity, which also binds
// the member to the IdP's stable subject.
func (g *Governance) SignInSSOUser(email, name string) (*Session, error) {
	return g.SignInSSOIdentity(SSOIdentity{Email: email, Name: name})
}

// SignInResult describes a completed SSO sign-in and whether it provisioned a new member.
type SignInResult struct {
	Session   *Session
	Member    Member
	Workspace Workspace
	SignedUp  bool
}

// SignInSSOIdentity resolves an identity asserted by the IdP to a member and opens a
// session. Invited members are activated and bound to the IdP subject on first sign-in;
// later sign-ins must present the same subject. Unknown users are admitted from allowed
// domains into the operator workspace, or into their own isolated organization & workspace
// when OpenSignup is enabled.
func (g *Governance) SignInSSOIdentity(id SSOIdentity) (*Session, error) {
	res, err := g.SignInSSOIdentityWithMeta(id)
	if err != nil {
		return nil, err
	}
	return res.Session, nil
}

// SignInSSOIdentityWithMeta is SignInSSOIdentity plus signup metadata for notifications.
func (g *Governance) SignInSSOIdentityWithMeta(id SSOIdentity) (SignInResult, error) {
	email := strings.ToLower(strings.TrimSpace(id.Email))
	if !strings.Contains(email, "@") {
		return SignInResult{}, fmt.Errorf("identity provider did not return an email address")
	}
	externalID := ""
	if id.Subject != "" {
		externalID = strings.TrimRight(id.Issuer, "/") + "|" + id.Subject
	}
	domain := email[strings.LastIndex(email, "@")+1:]
	// Force a fresh reload from shared persistence so a recent invite or
	// concurrent signup on another replica is always observed.
	_ = g.reloadState(true)
	g.mu.Lock()
	locked := true
	defer func() {
		if locked {
			g.mu.Unlock()
		}
	}()
	now := time.Now().UTC()
	firstAdmin := g.adminCountLocked() == 0 && !g.staticAdmin && !g.anyAdminEverLocked()
	memberships := g.membershipsLocked(email)
	for _, rec := range memberships {
		if rec.ExternalID != "" && externalID != "" && rec.ExternalID != externalID {
			return SignInResult{}, ErrIdentityMismatch
		}
	}
	enforced := g.enforcedOrgLocked(email)
	memberships = g.outsideOrgLocked(memberships, enforced)
	m := g.homeMembershipLocked(memberships)
	signedUp := false
	if m == nil && enforced != "" && !slices.Contains(g.sso.Domains, domain) {
		return SignInResult{}, &OrgSSORequiredError{OrgID: enforced}
	}
	if m == nil {
		allowedDomain := false
		for _, d := range g.sso.Domains {
			if d == domain {
				allowedDomain = true
				break
			}
		}
		var chosen *Member
		// A choice someone made holds even if open signup was turned off meanwhile.
		if id.Join != "" || (!allowedDomain && g.sso.OpenSignup && !g.sso.AllowUnverifiedEmail) {
			var err error
			if chosen, err = chosenInvitation(memberships, id.Join); err != nil {
				return SignInResult{}, err
			}
		}
		willAutoSignup := chosen == nil && (allowedDomain || (g.sso.OpenSignup && !g.sso.AllowUnverifiedEmail))
		claimedEmail := false
		if willAutoSignup && g.persist != nil {
			if sc, ok := g.persist.(StateCreator); ok {
				claimBytes, _ := json.Marshal(map[string]string{"email": email, "at": now.Format(time.RFC3339Nano)})
				created, err := sc.CreateState(StateSignupEmail, email, claimBytes)
				if err != nil {
					return SignInResult{}, fmt.Errorf("reserve account email: %w", err)
				}
				if !created {
					// Another replica claimed this email first; wait briefly for its
					// organization/workspace/member writes to commit and reuse its member.
					// Never fall through to create a duplicate org/workspace.
					for attempt := 0; attempt < 50; attempt++ {
						g.mu.Unlock()
						locked = false
						if attempt > 0 {
							time.Sleep(10 * time.Millisecond)
						}
						reloadErr := g.reloadState(true)
						g.mu.Lock()
						locked = true
						reloaded := g.membershipsLocked(email)
						for _, rec := range reloaded {
							if rec.ExternalID != "" && externalID != "" && rec.ExternalID != externalID {
								return SignInResult{}, ErrIdentityMismatch
							}
						}
						cand := g.homeMembershipLocked(g.outsideOrgLocked(reloaded, enforced))
						if cand != nil {
							wsReady := cand.TenantID == "" || cand.TenantID == g.workspace.ID
							if !wsReady {
								_, wsReady = g.workspaces[cand.TenantID]
							}
							if wsReady {
								m = cand
								break
							}
						}
						// Whoever reserved the email a while ago and has no member to
						// show for it died in between: take over.
						if cand == nil && reloadErr == nil {
							if claimedEmail, err = takeOverSignup(g.persist, sc, email, now, claimBytes); err != nil {
								return SignInResult{}, fmt.Errorf("reserve account email: %w", err)
							}
							if claimedEmail {
								break
							}
						}
					}
					if m == nil && !claimedEmail {
						return SignInResult{}, fmt.Errorf("account provisioning in progress; please try signing in again")
					}
				} else {
					claimedEmail = true
				}
			}
		}
		if m == nil {
			switch {
			case chosen != nil:
				m = chosen
			case allowedDomain:
				role := g.sso.DefaultRole
				if firstAdmin {
					role = RoleAdmin
				}
				cand := &Member{
					ID:        newGovID("mem"),
					TenantID:  g.workspace.ID,
					Email:     email,
					Name:      id.Name,
					Role:      role,
					Status:    "active",
					Source:    "sso",
					CreatedAt: now,
				}
				if g.persist != nil {
					b, _ := json.Marshal(cand)
					if err := g.persist.SaveState(StateMember, cand.ID, b); err != nil {
						if claimedEmail {
							_ = g.persist.DeleteState(StateSignupEmail, email)
						}
						return SignInResult{}, fmt.Errorf("save member: %w", err)
					}
				}
				m = cand
				g.members[m.ID] = m
				signedUp = true
			case g.sso.OpenSignup && !g.sso.AllowUnverifiedEmail:
				orgName := strings.TrimSpace(id.Name)
				if orgName == "" {
					orgName = email[:strings.Index(email, "@")]
				}
				wsID := newGovID("ws")
				org := Organization{
					ID:                 newGovID("org"),
					Name:               orgName,
					NamePending:        true,
					PrimaryWorkspaceID: wsID,
					CreatedAt:          now,
				}
				ws := Workspace{
					ID:             wsID,
					OrgID:          org.ID,
					Name:           "Default workspace",
					DefaultHarness: g.workspace.DefaultHarness,
					DefaultModel:   g.workspace.DefaultModel,
					RetentionDays:  intPtr(DefaultRetentionDays),
				}
				cand := &Member{
					ID:        newGovID("mem"),
					TenantID:  ws.ID,
					Email:     email,
					Name:      id.Name,
					Role:      RoleAdmin,
					Status:    "active",
					Source:    "signup",
					CreatedAt: now,
				}
				if g.persist != nil {
					orgB, _ := json.Marshal(org)
					wsB, _ := json.Marshal(ws)
					memB, _ := json.Marshal(cand)
					if err := g.persist.SaveState(StateOrganization, org.ID, orgB); err != nil {
						if claimedEmail {
							_ = g.persist.DeleteState(StateSignupEmail, email)
						}
						return SignInResult{}, fmt.Errorf("save organization: %w", err)
					}
					if err := g.persist.SaveState(StateWorkspace, ws.ID, wsB); err != nil {
						_ = g.persist.DeleteState(StateOrganization, org.ID)
						if claimedEmail {
							_ = g.persist.DeleteState(StateSignupEmail, email)
						}
						return SignInResult{}, fmt.Errorf("save workspace: %w", err)
					}
					if err := g.persist.SaveState(StateMember, cand.ID, memB); err != nil {
						_ = g.persist.DeleteState(StateWorkspace, ws.ID)
						_ = g.persist.DeleteState(StateOrganization, org.ID)
						if claimedEmail {
							_ = g.persist.DeleteState(StateSignupEmail, email)
						}
						return SignInResult{}, fmt.Errorf("save member: %w", err)
					}
				}
				if g.organizations == nil {
					g.organizations = make(map[string]Organization)
				}
				g.organizations[org.ID] = org
				if g.workspaces == nil {
					g.workspaces = make(map[string]Workspace)
				}
				g.workspaces[ws.ID] = ws
				m = cand
				g.members[m.ID] = m
				signedUp = true
			case id.Join == "" && len(memberships) > 0 && memberships[0].Status == "invited":
				// Without open signup, an invitation is the only way in: take the oldest.
				m = memberships[0]
			default:
				return SignInResult{}, ErrDomainDenied
			}
		}
	}
	if m.Status == "invited" && firstAdmin && m.TenantID == g.workspace.ID && m.Role != RoleAdmin {
		m.Role = RoleAdmin
	}
	if m.Status == "suspended" {
		return SignInResult{}, errors.New("your access to this workspace is suspended")
	}
	m.Status = "active"
	if m.ExternalID == "" {
		m.ExternalID = externalID
	}
	if id.Name != "" && m.Name == "" {
		m.Name = id.Name
	}
	m.LastActiveAt = now
	g.persistState(StateMember, m.ID, m)
	return g.openSessionLocked(m, "", "", signedUp, now), nil
}

// openSessionLocked opens a session for m and records it. ssoOrg is the organization
// whose own identity provider vouched for them, if one did.
func (g *Governance) openSessionLocked(m *Member, ssoOrg, ssoRev string, signedUp bool, now time.Time) SignInResult {
	g.pruneSessionsLocked(now)
	s := &Session{
		ID:        randomToken(32),
		Principal: Principal{TenantID: m.TenantID, Subject: m.Email, Role: m.Role, SSOOrg: ssoOrg, SSORev: ssoRev},
		Email:     m.Email,
		Name:      m.Name,
		ExpiresAt: now.Add(DefaultSessionTTL),
	}
	g.sessions[s.ID] = s
	g.persistSessionLocked(s)
	appendAuditLocked := func(entry AuditEntry) {
		g.audit = append(g.audit, entry)
		if over := len(g.audit) - maxAuditInMemory; over > 0 {
			g.audit = append([]AuditEntry(nil), g.audit[over:]...)
		}
		if g.persist != nil {
			if err := g.persist.AppendAudit(entry); err != nil {
				log.Printf("governance: persisting audit entry %s: %v", entry.ID, err)
			}
		}
	}
	if signedUp {
		appendAuditLocked(AuditEntry{
			ID: newGovID("aud"), Timestamp: now, TenantID: m.TenantID, Actor: m.Email, Role: m.Role,
			Action: "member.signed_up", ResourceID: m.ID, Details: map[string]any{"method": "sso", "source": m.Source},
		})
	}
	appendAuditLocked(AuditEntry{
		ID: newGovID("aud"), Timestamp: now, TenantID: m.TenantID, Actor: m.Email, Role: m.Role,
		Action: "auth.signed_in", ResourceID: m.ID, Details: map[string]any{"method": "sso"},
	})
	ws := g.workspace
	if found, ok := g.workspaces[m.TenantID]; ok {
		ws = found
	}
	return SignInResult{
		Session:   s,
		Member:    *m,
		Workspace: ws,
		SignedUp:  signedUp,
	}
}

// signupClaimTTL is how long a first sign-in may take to create its account. It takes
// milliseconds, so an older reservation without a member belongs to a process that died.
const signupClaimTTL = time.Minute

// takeOverSignup replaces an expired reservation of email with claim.
func takeOverSignup(p Persistence, sc StateCreator, email string, now time.Time, claim []byte) (bool, error) {
	raw, ok, err := p.GetState(StateSignupEmail, email)
	if err != nil {
		return false, err
	}
	if !ok {
		// The other sign-in failed and gave the reservation back.
		return sc.CreateState(StateSignupEmail, email, claim)
	}
	var cur struct {
		At time.Time `json:"at"`
	}
	if json.Unmarshal(raw, &cur) == nil && now.Sub(cur.At) < signupClaimTTL {
		return false, nil
	}
	return sc.ReplaceState(StateSignupEmail, email, raw, claim)
}

// homeMembershipLocked picks the membership a sign-in opens, or nil when none settles
// it. The operator workspace always wins, whatever other workspaces invited the
// person. Next come workspaces they already joined, their own first. Invitations to
// other workspaces don't count: anyone with a workspace can send one, so they wait
// until the person accepts (see AcceptInvitation).
func (g *Governance) homeMembershipLocked(memberships []*Member) *Member {
	var home *Member
	for _, m := range memberships {
		if m.TenantID == g.workspace.ID {
			return m
		}
		if m.Status == "active" && (home == nil || (m.Source == "signup" && home.Source != "signup")) {
			home = m
		}
	}
	return home
}

// anyAdminEverLocked reports whether the audit trail shows an admin of the operator
// workspace ever acting (other workspaces' admins don't count), which guards first-admin promotion when member state was lost.
func (g *Governance) anyAdminEverLocked() bool {
	for i := len(g.audit) - 1; i >= 0; i-- {
		e := g.audit[i]
		if e.Role == RoleAdmin && e.Actor != "local-studio" && (e.TenantID == "" || e.TenantID == g.workspace.ID) {
			return true
		}
	}
	return false
}

// maxSessions bounds live sessions kept in memory.
const maxSessions = 50_000

func (g *Governance) pruneSessionsLocked(now time.Time) {
	for id, s := range g.sessions {
		if now.After(s.ExpiresAt) {
			delete(g.sessions, id)
			g.deleteState(StateSession, id)
		}
	}
	if len(g.sessions) < maxSessions {
		return
	}
	// Still full: drop the sessions closest to expiry.
	ids := make([]string, 0, len(g.sessions))
	for id := range g.sessions {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return g.sessions[ids[i]].ExpiresAt.Before(g.sessions[ids[j]].ExpiresAt) })
	for _, id := range ids[:len(ids)-maxSessions+1] {
		delete(g.sessions, id)
		g.deleteState(StateSession, id)
	}
}

func (g *Governance) sessionLocked(id string) (*Session, bool) {
	s, ok := g.sessions[id]
	if !ok {
		return nil, false
	}
	if time.Now().After(s.ExpiresAt) {
		return nil, false
	}
	return s, true
}

// SessionFromRequest returns the live session carried by the request cookie, if any.
func (g *Governance) SessionFromRequest(r *http.Request) (*Session, bool) {
	s, ok := g.storedSession(r)
	if ok && !g.orgSessionValid(s) {
		return nil, false
	}
	return s, ok
}

func (g *Governance) storedSession(r *http.Request) (*Session, bool) {
	c, err := r.Cookie(SessionCookieName)
	if err != nil || c.Value == "" {
		return nil, false
	}
	g.mu.RLock()
	s, ok := g.sessionLocked(c.Value)
	var cp Session
	if ok {
		cp = *s
	}
	p := g.persist
	g.mu.RUnlock()
	if ok {
		return &cp, true
	}
	if p == nil {
		return nil, false
	}
	// The session may have been opened on another replica.
	raw, found, err := p.GetState(StateSession, c.Value)
	if err != nil || !found {
		return nil, false
	}
	var ps persistedSession
	if json.Unmarshal(raw, &ps) != nil || ps.ID != c.Value || time.Now().After(ps.ExpiresAt) {
		return nil, false
	}
	loaded := &Session{ID: ps.ID, Principal: ps.Principal, Email: ps.Email, Name: ps.Name, ExpiresAt: ps.ExpiresAt}
	g.mu.Lock()
	g.sessions[loaded.ID] = loaded
	g.mu.Unlock()
	out := *loaded
	return &out, true
}

func (g *Governance) EndSession(id string) {
	g.mu.Lock()
	delete(g.sessions, id)
	g.mu.Unlock()
	g.deleteState(StateSession, id)
}

// ---------------------------------------------------------------------------
// Managed API keys
// ---------------------------------------------------------------------------

// CreateAPIKey mints a key for the default workspace and returns its secret once.
func (g *Governance) CreateAPIKey(name string, role Role, createdBy string) (APIKey, string, error) {
	return g.CreateAPIKeyForTenant("", name, role, createdBy)
}

// CreateAPIKeyForTenant mints a key scoped to tenantID and returns its secret once.
func (g *Governance) CreateAPIKeyForTenant(tenantID, name string, role Role, createdBy string) (APIKey, string, error) {
	if strings.TrimSpace(name) == "" {
		return APIKey{}, "", fmt.Errorf("name is required")
	}
	if role == "" {
		role = RoleDeveloper
	}
	if !ValidRole(role) && role != RoleMetering {
		return APIKey{}, "", ErrInvalidRole
	}
	secret := "yaaf_sk_" + randomToken(24)
	k := &APIKey{
		ID:        newGovID("key"),
		Name:      strings.TrimSpace(name),
		Prefix:    secret[:12],
		Role:      role,
		CreatedBy: createdBy,
		CreatedAt: time.Now().UTC(),
		hash:      sha256.Sum256([]byte(secret)),
	}
	g.mu.Lock()
	tid := strings.TrimSpace(tenantID)
	if tid == "" {
		tid = g.workspace.ID
	}
	if role == RoleMetering && tid != g.workspace.ID {
		g.mu.Unlock()
		return APIKey{}, "", ErrInvalidRole
	}
	if _, ok := g.workspaces[tid]; !ok && tid != g.workspace.ID {
		g.mu.Unlock()
		return APIKey{}, "", fmt.Errorf("workspace %q: %w", tid, ErrNotFound)
	}
	k.TenantID = tid
	g.managedKeys[k.ID] = k
	g.persistKeyLocked(k)
	g.mu.Unlock()
	return *k, secret, nil
}

func (g *Governance) ListAPIKeys() []APIKey {
	return g.ListAPIKeysForTenant("")
}

// ListAPIKeysForTenant returns managed API keys for tenantID, or all when tenantID is empty.
func (g *Governance) ListAPIKeysForTenant(tenantID string) []APIKey {
	g.refresh()
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]APIKey, 0, len(g.managedKeys))
	for _, k := range g.managedKeys {
		if tenantID != "" && k.TenantID != tenantID {
			continue
		}
		out = append(out, *k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (g *Governance) RevokeAPIKey(id string) error {
	return g.RevokeAPIKeyForTenant("", id)
}

func (g *Governance) RevokeAPIKeyForTenant(tenantID, id string) error {
	g.refresh()
	g.mu.Lock()
	defer g.mu.Unlock()
	k, ok := g.managedKeys[id]
	if !ok || (tenantID != "" && k.TenantID != tenantID) {
		return ErrNotFound
	}
	delete(g.managedKeys, id)
	g.deleteState(StateAPIKey, id)
	return nil
}

// managedKeyPrincipalLocked looks up a managed key by secret in constant time per key.
// Caller must hold g.mu for writing (LastUsedAt is updated).
func (g *Governance) managedKeyPrincipalLocked(secret string) (Principal, bool) {
	if !strings.HasPrefix(secret, "yaaf_sk_") {
		return Principal{}, false
	}
	h := sha256.Sum256([]byte(secret))
	for _, k := range g.managedKeys {
		if subtle.ConstantTimeCompare(h[:], k.hash[:]) == 1 {
			k.LastUsedAt = time.Now().UTC()
			return Principal{TenantID: k.TenantID, Subject: "apikey:" + k.Name, Role: k.Role}, true
		}
	}
	return Principal{}, false
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
