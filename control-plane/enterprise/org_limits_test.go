package enterprise

import (
	"testing"
	"time"
)

func TestOrgLimitsPeriod(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, c := range []struct{ anchor, now, start, end string }{
		{"", "2026-02-10T12:00:00Z", "2026-02-01T00:00:00Z", "2026-03-01T00:00:00Z"},
		{"2025-11-14T09:30:00Z", "2026-02-10T12:00:00Z", "2026-01-14T09:30:00Z", "2026-02-14T09:30:00Z"},
		{"2025-11-14T09:30:00Z", "2026-02-14T09:30:00Z", "2026-02-14T09:30:00Z", "2026-03-14T09:30:00Z"},
		// A month without the anchor's day starts on its last day.
		{"2026-01-31T00:00:00Z", "2026-02-27T00:00:00Z", "2026-01-31T00:00:00Z", "2026-02-28T00:00:00Z"},
		{"2026-01-31T00:00:00Z", "2026-03-01T00:00:00Z", "2026-02-28T00:00:00Z", "2026-03-31T00:00:00Z"},
		{"2026-01-31T00:00:00Z", "2027-01-05T00:00:00Z", "2026-12-31T00:00:00Z", "2027-01-31T00:00:00Z"},
	} {
		var l OrgLimits
		if c.anchor != "" {
			a := at(c.anchor)
			l.PeriodAnchor = &a
		}
		start, end := l.Period(at(c.now))
		if !start.Equal(at(c.start)) || !end.Equal(at(c.end)) {
			t.Errorf("anchor %q at %s: %s to %s, want %s to %s", c.anchor, c.now, start, end, c.start, c.end)
		}
	}
}

func TestOrgUsageCountsDeletedWorkspacesAndOldRecords(t *testing.T) {
	g := NewGovernance()
	g.organizations["org_a"] = Organization{ID: "org_a"}
	for _, id := range []string{"ws_1", "ws_2"} {
		if _, err := g.CreateWorkspace(Workspace{ID: id, OrgID: "org_a", Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	g.usage = append(g.usage, UsageRecord{RunID: "old", TenantID: "ws_1", ClusterID: "local", DurationMs: 5, Timestamp: now}) // saved before OrgID
	g.RecordUsage(UsageRecord{RunID: "a", TenantID: "ws_2", ClusterID: "local", DurationMs: 100, IdleMs: 40})
	g.RecordUsage(UsageRecord{RunID: "b", TenantID: "ws_2", ClusterID: "cls-1", DurationMs: 7})
	g.RecordUsage(UsageRecord{RunID: "c", TenantID: "default", ClusterID: "local", DurationMs: 1000})
	if err := g.DeleteWorkspace("ws_2"); err != nil {
		t.Fatal(err)
	}
	u := g.OrgUsageBetween("org_a", []string{"ws_1"}, now.Add(-time.Hour), now.Add(time.Hour))
	if u.BuiltIn.Runs != 2 || u.BuiltIn.ActiveMs != 65 || u.Connected.Runs != 1 || u.Connected.ActiveMs != 7 {
		t.Errorf("got %+v", u)
	}
	if u := g.OrgUsageBetween("org_a", []string{"ws_1"}, now.Add(time.Minute), now.Add(time.Hour)); u.BuiltIn.Runs != 0 {
		t.Errorf("counted usage outside the period: %+v", u)
	}
}
