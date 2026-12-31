package persist

import (
	"database/sql"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/work"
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

// Work that an earlier version saved has no states of pull requests, and isn't marked as unfinished.
func TestMigrationOfWork(t *testing.T) {
	url := os.Getenv("YAAF_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set YAAF_TEST_DATABASE_URL")
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := store.AutoMigrate(db); err != nil {
		t.Fatal(err)
	}
	p := &Postgres{DB: db}
	tenant := "ws_" + time.Now().Format("150405.000000000")
	const pulls = `"pullRequests": [{"url": "u1", "title": "One"}, {"url": "u2", "state": "merged"}]`
	for id, data := range map[string]string{
		"open": pulls, "done": `"closed": "done", ` + pulls, "cancelled": `"closed": "cancelled", ` + pulls, "none": `"pullRequests": null`, "empty": `"pullRequests": []`,
	} {
		if err := p.SaveState(enterprise.StateWork, tenant+id, []byte(`{"id": "`+id+`", "tenantId": "`+tenant+`", `+data+`}`)); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.DeleteState(enterprise.StateWork, tenant+id) }()
	}
	for range 2 {
		if err := store.AutoMigrate(db); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(field string) string {
		found, err := p.ListStateWhere(enterprise.StateWork, field, tenant)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for id := range found {
			out = append(out, strings.TrimPrefix(id, tenant))
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	if got := ids("unfinished"); got != "empty none open" {
		t.Errorf("unfinished: %s", got)
	}
	if got := ids("awaitsPulls"); got != "done open" {
		t.Errorf("awaitsPulls: %s", got)
	}
	raw, _, err := p.GetState(enterprise.StateWork, tenant+"open")
	var r work.Record
	if err != nil || json.Unmarshal(raw, &r) != nil || len(r.PullRequests) != 2 || r.PullRequests[0].State != work.PullOpen || r.PullRequests[0].Title != "One" || r.PullRequests[1].State != work.PullMerged {
		t.Errorf("%s %v", raw, err)
	}
}
