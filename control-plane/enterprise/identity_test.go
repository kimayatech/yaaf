package enterprise

import (
	"errors"
	"net/http"
	"testing"

	"github.com/kimayatech/yaaf/spec"
)

func sessionRequest(id string) *http.Request {
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: id})
	return r
}

func ssoGov(t *testing.T, p Persistence) *Governance {
	t.Helper()
	g := NewGovernance()
	if p != nil {
		if err := g.UsePersistence(p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.UpdateSSO(SSOConfig{
		Enabled: true, Protocol: "oidc", Issuer: "https://idp.test", ClientID: "c",
		Domains: []string{"acme.io"}, DefaultRole: RoleDeveloper,
	}); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestPersistenceKeepsSessionsKeysAndAdmin(t *testing.T) {
	p := NewMemoryPersistence()
	g := ssoGov(t, p)
	g.SetEnforceAuth(true)
	sess, err := g.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "1", Email: "pat@acme.io"})
	if err != nil {
		t.Fatal(err)
	}
	if sess.Principal.Role != RoleAdmin {
		t.Fatalf("first user should be admin, got %s", sess.Principal.Role)
	}
	_, secret, err := g.CreateAPIKey("ci", RoleViewer, "pat@acme.io")
	if err != nil {
		t.Fatal(err)
	}

	// "Restart": a fresh Governance on the same store.
	g2 := ssoGov(t, p)
	g2.SetEnforceAuth(true)
	if s, ok := g2.SessionFromRequest(sessionRequest(sess.ID)); !ok || s.Email != "pat@acme.io" {
		t.Fatalf("session should survive a restart, got %v %v", s, ok)
	}
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Yaaf-API-Key", secret)
	if pr, ok := g2.Authenticate(r); !ok || pr.Role != RoleViewer {
		t.Fatalf("managed key should survive a restart, got %v %v", pr, ok)
	}
	// The next new user is not promoted to admin after the restart.
	s2, err := g2.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "2", Email: "sam@acme.io"})
	if err != nil {
		t.Fatal(err)
	}
	if s2.Principal.Role != RoleDeveloper {
		t.Fatalf("second user should get the default role, got %s", s2.Principal.Role)
	}
	if entries, _ := g2.QueryAudit(AuditQuery{Action: "auth.signed_in"}); len(entries) != 2 {
		t.Fatalf("audit log should survive a restart, got %d sign-ins", len(entries))
	}
}

func TestSavedGoogleProviderMovesToAntigravity(t *testing.T) {
	p := NewMemoryPersistence()
	g := ssoGov(t, p)
	// As saved by a release where Gemini defaulted to google-adk.
	if _, err := g.UpdateModelProvider("google", func(m *ModelProviderConfig) {
		m.Harness, m.DisplayName, m.DefaultModel = spec.HarnessGoogleADK, "Google Gemini (ADK)", "gemini-3.8-flash"
	}); err != nil {
		t.Fatal(err)
	}
	got, _ := ssoGov(t, p).GetModelProvider("google")
	if got.Harness != spec.HarnessAntigravitySDK || got.DisplayName != "Google Gemini" {
		t.Fatalf("got harness %q named %q", got.Harness, got.DisplayName)
	}
	if got.DefaultModel != "gemini-3.8-flash" {
		t.Fatalf("the workspace's own default model changed to %q", got.DefaultModel)
	}
}

func TestNoFirstAdminWhenMembersWereLost(t *testing.T) {
	p := NewMemoryPersistence()
	g := ssoGov(t, p)
	if _, err := g.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "1", Email: "pat@acme.io"}); err != nil {
		t.Fatal(err)
	}
	// Member state is wiped but the audit trail remains.
	members, _ := p.ListState(StateMember)
	for id := range members {
		_ = p.DeleteState(StateMember, id)
	}
	g2 := ssoGov(t, p)
	s, err := g2.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "9", Email: "eve@acme.io"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Principal.Role == RoleAdmin {
		t.Fatal("an admin existed before, so nobody should be promoted automatically")
	}
}

func TestBootstrapKeyBlocksFirstAdmin(t *testing.T) {
	g := ssoGov(t, nil)
	g.RegisterAPIKey("root", Principal{Subject: "root", Role: RoleAdmin})
	s, err := g.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "1", Email: "pat@acme.io"})
	if err != nil {
		t.Fatal(err)
	}
	if s.Principal.Role != RoleDeveloper {
		t.Fatalf("with a bootstrap admin key the first SSO user gets the default role, got %s", s.Principal.Role)
	}
}

func TestSSOIdentityIsBoundToSubject(t *testing.T) {
	g := ssoGov(t, nil)
	if _, err := g.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "1", Email: "pat@acme.io"}); err != nil {
		t.Fatal(err)
	}
	_, err := g.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "other", Email: "pat@acme.io"})
	if !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("a different subject with the same email must be refused, got %v", err)
	}
}

func TestLastAdminCannotBeDemotedOrReinvited(t *testing.T) {
	g := ssoGov(t, nil)
	s, err := g.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "1", Email: "pat@acme.io"})
	if err != nil || s.Principal.Role != RoleAdmin {
		t.Fatalf("setup: %v %v", s, err)
	}
	var id string
	for _, m := range g.ListMembers() {
		id = m.ID
	}
	if _, err := g.UpdateMemberRole(id, RoleViewer); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("demoting the last admin: %v", err)
	}
	if _, err := g.InviteMember("PAT@acme.io", "", RoleViewer, "x"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("re-inviting the last admin with a lower role: %v", err)
	}
	if err := g.RemoveMember(id); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("removing the last admin: %v", err)
	}
}

func TestDemotionCapsKeysAndSessions(t *testing.T) {
	g := ssoGov(t, nil)
	g.SetEnforceAuth(true)
	if _, err := g.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "1", Email: "pat@acme.io"}); err != nil {
		t.Fatal(err)
	}
	dana, err := g.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "2", Email: "dana@acme.io"})
	if err != nil {
		t.Fatal(err)
	}
	_, secret, err := g.CreateAPIKey("dana-ci", RoleDeveloper, "dana@acme.io")
	if err != nil {
		t.Fatal(err)
	}
	var danaID string
	for _, m := range g.ListMembers() {
		if m.Email == "dana@acme.io" {
			danaID = m.ID
		}
	}
	if _, err := g.UpdateMemberRole(danaID, RoleViewer); err != nil {
		t.Fatal(err)
	}
	if s, ok := g.SessionFromRequest(sessionRequest(dana.ID)); !ok || s.Principal.Role != RoleViewer {
		t.Fatalf("live session should follow the demotion, got %v", s)
	}
	r, _ := http.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("X-Yaaf-API-Key", secret)
	if p, ok := g.Authenticate(r); !ok || p.Role != RoleViewer {
		t.Fatalf("a key can't outrank its creator, got %v", p)
	}
	if err := g.RemoveMember(danaID); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.SessionFromRequest(sessionRequest(dana.ID)); ok {
		t.Fatal("removing a member should end their sessions")
	}
	if _, ok := g.Authenticate(r); ok {
		t.Fatal("removing a member should revoke the keys they created")
	}
}

func TestSCIMProvisioning(t *testing.T) {
	g := ssoGov(t, nil)
	if _, ok := g.SCIMForToken("yaaf_scim_nope"); ok {
		t.Fatal("no token is valid before one is minted")
	}
	tok, _ := g.SCIM("").RotateToken()
	if sc, ok := g.SCIMForToken(tok); !ok || sc.Org != "" {
		t.Fatal("minted token should verify")
	}
	if _, err := g.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "1", Email: "pat@acme.io"}); err != nil {
		t.Fatal(err) // pat becomes the admin
	}
	m, created, err := g.SCIM("").Upsert("", SCIMUser{UserName: "Lee@acme.io", Name: "Lee", Active: true})
	if err != nil || !created || m.Status != "invited" || m.Source != "scim" {
		t.Fatalf("create: %+v %v %v", m, created, err)
	}
	s, err := g.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "lee", Email: "lee@acme.io"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := g.SCIM("").Upsert(m.ID, SCIMUser{UserName: "lee@acme.io", Active: false}); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.SessionFromRequest(sessionRequest(s.ID)); ok {
		t.Fatal("deprovisioning should sign the user out")
	}
	if _, err := g.SignInSSOIdentity(SSOIdentity{Issuer: "https://idp.test", Subject: "lee", Email: "lee@acme.io"}); err == nil {
		t.Fatal("a suspended member can't sign in")
	}
	_ = g.SCIM("").RevokeToken()
	if _, ok := g.SCIMForToken(tok); ok {
		t.Fatal("revoked token must not verify")
	}
}

func TestSAMLKeyPairSurvivesRestart(t *testing.T) {
	p := NewMemoryPersistence()
	_, c1, err := ssoGov(t, p).SAMLKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	_, c2, err := ssoGov(t, p).SAMLKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	if !c1.Equal(c2) {
		t.Fatal("a restart must keep the SAML SP certificate the IdP pinned")
	}
}
