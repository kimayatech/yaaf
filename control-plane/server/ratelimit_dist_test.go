package server

import (
	"context"
	"sync"
	"testing"
	"time"
)

type fakeCounter struct {
	mu sync.Mutex
	m  map[string]int64
}

func (f *fakeCounter) IncrWithTTL(_ context.Context, key string, _ time.Duration) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[key]++
	return f.m[key], nil
}

func (f *fakeCounter) Decr(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[key]--
	return nil
}

// Rejected requests must not use up the daily quota.
func TestDistributedLimiterRejectsDoNotCount(t *testing.T) {
	fc := &fakeCounter{m: map[string]int64{}}
	l := newEndUserLimiter()
	l.counter = func() distributedCounter { return fc }
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }

	admitted := 0
	for minute := 0; minute < 3; minute++ {
		now = time.Date(2026, 12, 17, 10, minute, 0, 0, time.UTC)
		for i := 0; i < 50; i++ { // 5 allowed per minute, 45 rejected retries
			if ok, _ := l.allow("u", 5, 12); ok {
				admitted++
			}
		}
	}
	if admitted != 12 {
		t.Fatalf("admitted %d runs, want 12 (5+5+2)", admitted)
	}
}
