package enterprise

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// summingPersistence stands in for Postgres: another replica's spend is in
// the shared total but not in this replica's memory.
type summingPersistence struct {
	*MemoryPersistence
	total float64
	calls atomic.Int32
	err   error
}

func (s *summingPersistence) CostSince(string, time.Time) (float64, error) {
	s.calls.Add(1)
	return s.total, s.err
}

func TestCostSinceUsesSharedStoreWithCache(t *testing.T) {
	g := NewGovernance()
	sp := &summingPersistence{MemoryPersistence: NewMemoryPersistence(), total: 7.5}
	if err := g.UsePersistence(sp); err != nil {
		t.Fatal(err)
	}
	since := time.Now().Add(-time.Hour)
	if got := g.CostSince("acme", since); got != 7.5 {
		t.Fatalf("shared spend: got %v, want 7.5", got)
	}
	g.CostSince("acme", since)
	if sp.calls.Load() != 1 {
		t.Fatalf("store queried %d times within the cache TTL, want 1", sp.calls.Load())
	}
	// Local usage invalidates the cache so this replica sees its own spend.
	sp.total = 9
	g.RecordUsage(UsageRecord{TenantID: "acme", EstimatedCostUSD: 1.5})
	if got := g.CostSince("acme", since); got != 9 {
		t.Fatalf("after local usage: got %v, want 9", got)
	}

	// A failing store falls back to local memory.
	sp.err = errors.New("db down")
	g.costMu.Lock()
	g.costCache = nil
	g.costMu.Unlock()
	if got := g.CostSince("acme", since); got != 1.5 {
		t.Fatalf("fallback to local usage: got %v, want 1.5", got)
	}
}
