package persist

import (
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
)

func TestPostgresOrgUsage(t *testing.T) {
	url := os.Getenv("YAAF_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set YAAF_TEST_DATABASE_URL")
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Twice, as every start does.
	for i := 0; i < 2; i++ {
		if err := store.AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
	}
	p := &Postgres{DB: db}
	suffix := time.Now().Format("150405.000000000")
	org, ws, old := "org_"+suffix, "ws_"+suffix, "ws_old_"+suffix
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, u := range []enterprise.UsageRecord{
		{TenantID: ws, OrgID: org, ClusterID: "local", DurationMs: 100, IdleMs: 40, InputTokens: 3, Timestamp: now},
		{TenantID: ws, OrgID: org, ClusterID: "cls-1", DurationMs: 7, Timestamp: now},
		{TenantID: old, ClusterID: "local", DurationMs: 5, Timestamp: now},
		{TenantID: ws, OrgID: org, ClusterID: "local", DurationMs: 1000, Timestamp: now.Add(-2 * time.Hour)},
		{TenantID: ws, OrgID: "org_other", ClusterID: "local", DurationMs: 1000, Timestamp: now},
	} {
		u.RunID, u.AgentID = "run", "agent"
		if err := p.AppendUsage(u); err != nil {
			t.Fatal(err)
		}
	}
	got, err := p.OrgUsage(org, []string{ws, old}, now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if got.BuiltIn.Runs != 2 || got.BuiltIn.ActiveMs != 65 || got.BuiltIn.InputTokens != 3 || got.Connected.Runs != 1 || got.Connected.ActiveMs != 7 {
		t.Errorf("got %+v", got)
	}
	if got, err = p.OrgUsage(org, nil, now.Add(-time.Hour), now.Add(time.Hour)); err != nil || got.BuiltIn.Runs != 1 {
		t.Errorf("without workspaces: %+v %v", got, err)
	}
	recs, err := p.LoadUsage(now.Add(-time.Minute), 1000)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range recs {
		found = found || (r.OrgID == org && r.IdleMs == 40)
	}
	if !found {
		t.Error("LoadUsage lost the organization or the idle time")
	}
}
