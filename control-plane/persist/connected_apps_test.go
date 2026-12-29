package persist

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// A connection made on one instance works on another, and ends everywhere at once.
func TestConnectedAppsAcrossInstances(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		f, err := NewFile(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		testConnectedApps(t, f)
	})
	t.Run("postgres", func(t *testing.T) {
		url := os.Getenv("YAAF_TEST_DATABASE_URL")
		if url == "" {
			t.Skip("set YAAF_TEST_DATABASE_URL")
		}
		// A schema of its own: the test changes the sign-in settings, which other tests share.
		schema := fmt.Sprintf("apps_%d", time.Now().UnixNano())
		admin, err := sql.Open("pgx", url)
		if err != nil {
			t.Fatal(err)
		}
		defer admin.Close()
		if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
			t.Fatal(err)
		}
		defer admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		db, err := sql.Open("pgx", url+"&search_path="+schema)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		migration, err := os.ReadFile("../store/migrations/004_control_plane_state.sql")
		if err != nil {
			t.Fatal(err)
		}
		table, _, _ := strings.Cut(string(migration), ";") // the rest is about other tables
		if _, err := db.Exec(table); err != nil {
			t.Fatal(err)
		}
		testConnectedApps(t, stateInPostgres{&Postgres{DB: db}, enterprise.NewMemoryPersistence()})
	})
}

// stateInPostgres keeps the ledgers, which this test doesn't look at, in memory.
type stateInPostgres struct {
	*Postgres
	ledgers *enterprise.MemoryPersistence
}

func (s stateInPostgres) AppendAudit(e enterprise.AuditEntry) error  { return s.ledgers.AppendAudit(e) }
func (s stateInPostgres) AppendUsage(u enterprise.UsageRecord) error { return s.ledgers.AppendUsage(u) }
func (s stateInPostgres) LoadAudit(since time.Time, n int) ([]enterprise.AuditEntry, error) {
	return s.ledgers.LoadAudit(since, n)
}
func (s stateInPostgres) LoadUsage(since time.Time, n int) ([]enterprise.UsageRecord, error) {
	return s.ledgers.LoadUsage(since, n)
}

func testConnectedApps(t *testing.T, store enterprise.Persistence) {
	instance := func() *enterprise.Governance {
		g := enterprise.NewGovernance()
		if err := g.UsePersistence(store); err != nil {
			t.Fatal(err)
		}
		return g
	}
	a := instance()
	if _, err := a.UpdateSSO(enterprise.SSOConfig{Enabled: true, Protocol: "oidc", Issuer: "https://idp", ClientID: "c", OpenSignup: true}); err != nil {
		t.Fatal(err)
	}
	r, err := a.SignInSSOIdentityWithMeta(enterprise.SSOIdentity{Issuer: "https://idp", Subject: "s", Email: "pat@acme.test"})
	if err != nil {
		t.Fatal(err)
	}
	b := instance()
	p := r.Session.Principal
	p.Email = r.Session.Email
	connect := func() enterprise.AppTokens {
		t.Helper()
		code, err := a.IssueAppCode(p, enterprise.ConnectedApp{TenantID: p.TenantID, ClientID: "https://app.example/c", Name: "App", Permissions: []string{"read"}}, "ch")
		if err != nil {
			t.Fatal(err)
		}
		tok, err := b.RedeemAppCode(code, func(enterprise.AppCode) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	first := connect()
	next, err := b.RefreshApp(first.Refresh, "https://app.example/c")
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := a.AuthenticateApp(next.Access); err != nil || got.Email != "pat@acme.test" || got.Role != enterprise.RoleAdmin || got.App != "App" {
		t.Fatalf("on the other instance: %+v %v", got, err)
	}
	if err := a.RevokeConnectedApp(first.App.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.AuthenticateApp(next.Access); err == nil {
		t.Error("the token outlived its connection")
	}

	// Someone who just signed up on one instance is known on the other.
	r2, err := a.SignInSSOIdentityWithMeta(enterprise.SSOIdentity{Issuer: "https://idp", Subject: "s2", Email: "sam@other.test"})
	if err != nil {
		t.Fatal(err)
	}
	p2 := r2.Session.Principal
	p2.Email = r2.Session.Email
	code, err := a.IssueAppCode(p2, enterprise.ConnectedApp{TenantID: p2.TenantID, ClientID: "https://app.example/c", Name: "App", Permissions: []string{"read"}}, "ch")
	if err != nil {
		t.Fatal(err)
	}
	sams, err := b.RedeemAppCode(code, func(enterprise.AppCode) error { return nil })
	if err != nil {
		t.Errorf("right after signing up elsewhere: %v", err)
	}
	if err := a.PurgeTenant(p2.TenantID); err != nil {
		t.Fatal(err)
	}
	if left, err := store.ListState(enterprise.StateConnectedApp); err != nil || len(left) != 0 {
		t.Errorf("left after purging %s: %d %v", sams.App.TenantID, len(left), err)
	}

	// Deleting the workspace leaves no connection behind.
	connect()
	ws, _ := a.WorkspaceByID(p.TenantID)
	if err := a.RemoveAccess(ws.OrgID, p.TenantID); err != nil {
		t.Fatal(err)
	}
	if left, err := store.ListState(enterprise.StateConnectedApp); err != nil || len(left) != 0 {
		t.Errorf("left after deletion: %d %v", len(left), err)
	}
}
