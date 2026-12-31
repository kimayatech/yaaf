package server

import (
	"context"
	"errors"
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

// downCounter is a shared counter that can't be reached for counting up.
type downCounter struct{ fakeCounter }

func (*downCounter) IncrWithTTL(context.Context, string, time.Duration) (int64, error) {
	return 0, errors.New("down")
}

// A run is taken back where it was counted.
func TestGiveBackGoesWhereTheRunWasCounted(t *testing.T) {
	down := &downCounter{fakeCounter{m: map[string]int64{}}}
	l := newEndUserLimiter()
	l.counter = func() distributedCounter { return down }
	ok, _, giveBack := l.take("ann", 2, 2)
	if !ok {
		t.Fatal("refused the first run")
	}
	giveBack()
	if len(down.m) != 0 {
		t.Errorf("took back what the shared counter never counted: %v", down.m)
	}
	admitted := 0
	for range 5 {
		if ok, _ := l.allow("ann", 2, 2); ok {
			admitted++
		}
	}
	if admitted != 2 {
		t.Errorf("%d runs on a limit of 2", admitted)
	}

	up := &fakeCounter{m: map[string]int64{}}
	l.counter = func() distributedCounter { return up }
	_, _, giveBack = l.take("bob", 2, 2)
	giveBack()
	for k, n := range up.m {
		if n != 0 {
			t.Errorf("%s is %d after the run was taken back", k, n)
		}
	}
}
