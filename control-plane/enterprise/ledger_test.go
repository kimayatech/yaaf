package enterprise

import (
	"testing"
	"time"
)

// sharedMemory is a MemoryPersistence that several instances use.
type sharedMemory struct{ *MemoryPersistence }

func (sharedMemory) CostSince(string, time.Time) (float64, error) { return 0, nil }

func TestLedgersIncludeOtherInstances(t *testing.T) {
	p := sharedMemory{NewMemoryPersistence()}
	a, b := NewGovernance(), NewGovernance()
	for _, g := range []*Governance{a, b} {
		if err := g.UsePersistence(p); err != nil {
			t.Fatal(err)
		}
	}
	who := Principal{TenantID: "default", Subject: "me", Role: RoleAdmin}
	for range 3 {
		a.RecordAudit(who, "on.a", "x", nil)
		b.RecordAudit(who, "on.b", "x", nil)
		a.RecordUsage(UsageRecord{RunID: "run_a", Model: "m", InputTokens: 1})
		b.RecordUsage(UsageRecord{RunID: "run_b", Model: "m", InputTokens: 1})
	}
	for range 2 {
		for _, g := range []*Governance{a, b} {
			g.ledgerMu.Lock()
			g.ledgerRead = time.Now().Add(-time.Minute) // due
			g.ledgerMu.Unlock()
			entries, n := g.QueryAudit(AuditQuery{})
			if n != 6 {
				t.Fatalf("%d audit entries, want 6", n)
			}
			for i := 1; i < len(entries); i++ {
				if entries[i].Timestamp.After(entries[i-1].Timestamp) {
					t.Fatal("not newest first")
				}
			}
			if sum := g.MeteringSummary(); sum.TotalRuns != 6 {
				t.Fatalf("%d runs in the usage, want 6", sum.TotalRuns)
			}
		}
	}
}
