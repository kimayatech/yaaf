package jobs

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

func TestDurableQueueRestartAndRetry(t *testing.T) {
	persist := enterprise.NewMemoryPersistence()
	store := NewPersistenceJobStore(persist)

	// Enqueue a job into queue #1 before workers start (simulating crash before execution).
	q1 := NewQueue(func(ctx context.Context, j *Job) error { return nil }, 20*time.Millisecond)
	q1.AttachStore(store)
	// Directly save a queued job to persistence (as if process #1 enqueued and exited).
	j := Job{
		ID:          "job_survive_restart",
		TenantID:    "default",
		AgentID:     "agt_1",
		ThreadID:    "thr_1",
		EndUserID:   "usr_1",
		Prompt:      "Nightly summary",
		Status:      StatusQueued,
		MaxAttempts: 3,
		RunAfter:    time.Now().UTC().Add(-time.Second),
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	if err := store.SaveJob(j); err != nil {
		t.Fatal(err)
	}

	// Process #2 boots with the same Persistence store, fails attempt 1, succeeds attempt 2.
	var attempts atomic.Int32
	q2 := NewQueue(func(ctx context.Context, job *Job) error {
		n := attempts.Add(1)
		if n == 1 {
			return errors.New("transient failure")
		}
		return nil
	}, 25*time.Millisecond)
	q2.AttachStore(store)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q2.Start(ctx, 2)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, ok := q2.Get(j.ID)
		if ok && got.Status == StatusCompleted {
			if got.Attempts != 2 {
				t.Fatalf("expected 2 attempts, got %d", got.Attempts)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	got, _ := q2.Get(j.ID)
	t.Fatalf("job did not complete after restart/retry: %+v", got)
}

func TestCronParsingAndSchedulerTick(t *testing.T) {
	spec, err := ParseCron("*/15 9-17 * * 1-5")
	if err != nil {
		t.Fatalf("parse cron: %v", err)
	}
	// Monday 2026-12-14 08:50 UTC -> next should be 09:00 UTC.
	base := time.Date(2026, 12, 14, 8, 50, 0, 0, time.UTC)
	next := spec.Next(base)
	want := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Fatalf("Next(%v) = %v, want %v", base, next, want)
	}

	persist := enterprise.NewMemoryPersistence()
	var fired []Schedule
	sched := NewScheduler(func(sc Schedule) (string, error) {
		fired = append(fired, sc)
		return "job_cron_1", nil
	})
	if err := sched.UsePersistence(persist); err != nil {
		t.Fatal(err)
	}
	created, err := sched.Create(Schedule{
		AgentID:  "agt_ops",
		Name:     "Every minute health check",
		CronExpr: "@every 1s",
		Prompt:   "Check health",
		Enabled:  true,
	})
	if err != nil {
		t.Fatal(err)
	}

	n := sched.Tick(created.NextRunAt.Add(time.Millisecond))
	if n != 1 || len(fired) != 1 {
		t.Fatalf("expected 1 fired schedule, got n=%d len=%d", n, len(fired))
	}
	updated, ok := sched.Get(created.ID)
	if !ok || updated.LastJobID != "job_cron_1" {
		t.Fatalf("expected LastJobID=job_cron_1, got %+v", updated)
	}

	// Verify reload from Persistence preserves the schedule.
	sched2 := NewScheduler(nil)
	if err := sched2.UsePersistence(persist); err != nil {
		t.Fatal(err)
	}
	if _, ok := sched2.Get(created.ID); !ok {
		t.Fatalf("schedule %s did not reload from persistence", created.ID)
	}
}

func TestCronDayOfMonthOrDayOfWeek(t *testing.T) {
	spec, err := ParseCron("0 9 1,15 * 1") // 1st and 15th, plus every Monday
	if err != nil {
		t.Fatal(err)
	}
	// 2026-12-01 is a Tuesday: fires on the 1st although it is not a Monday.
	got := spec.Next(time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC))
	if want := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("next = %v, want %v", got, want)
	}
	// Then Monday 2026-12-07, which is neither the 1st nor the 15th.
	got = spec.Next(got)
	if want := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("next = %v, want %v", got, want)
	}
	// With a wildcard day-of-month the fields are ANDed: Mondays only.
	mon, _ := ParseCron("0 9 * * 1")
	if got := mon.Next(time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)); got.Weekday() != time.Monday {
		t.Fatalf("expected a Monday, got %v", got)
	}
}

// Two replicas sharing one store fire the same slot once.
func TestSchedulerReplicasFireSlotOnce(t *testing.T) {
	persist := enterprise.NewMemoryPersistence()
	store := NewPersistenceJobStore(persist)
	var runs atomic.Int32
	newReplica := func() (*Queue, *Scheduler) {
		q := NewQueue(func(ctx context.Context, j *Job) error { runs.Add(1); return nil }, 10*time.Millisecond)
		q.AttachStore(store)
		sch := NewScheduler(func(sc Schedule) (string, error) {
			j := Job{AgentID: sc.AgentID, Prompt: sc.Prompt, ScheduleID: sc.ID, ID: SlotJobID(sc.ID, sc.FireAt)}
			_, _, err := q.EnqueueOnce(j)
			return j.ID, err
		})
		if err := sch.UsePersistence(persist); err != nil {
			t.Fatal(err)
		}
		return q, sch
	}
	q1, s1 := newReplica()
	q2, s2 := newReplica()
	start := time.Date(2026, 12, 17, 8, 59, 30, 0, time.UTC)
	s1.now = func() time.Time { return start }
	sc, err := s1.Create(Schedule{AgentID: "agt", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	// Replica 2 never saw Create; it must pick the schedule up from the store.
	fireAt := time.Date(2026, 12, 17, 9, 0, 10, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q1.Start(ctx, 1)
	q2.Start(ctx, 1)
	s1.Tick(fireAt)
	s2.Tick(fireAt)
	time.Sleep(400 * time.Millisecond)
	if n := runs.Load(); n != 1 {
		t.Fatalf("slot ran %d times, want 1", n)
	}
	all, _ := store.ListJobs("")
	if len(all) != 1 || all[0].ID != SlotJobID(sc.ID, time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("jobs = %+v", all)
	}
}

// "*/2" restricts the day, so with a restricted weekday the two are ORed.
func TestCronStepDayIsARestriction(t *testing.T) {
	spec, err := ParseCron("0 9 */10 * 1") // days 1,11,21,31, or any Monday
	if err != nil {
		t.Fatal(err)
	}
	// 2026-12-07 is a Monday but not day 1/11/21/31: must fire.
	got := spec.Next(time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC))
	if want := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("next = %v, want %v", got, want)
	}
}

// A schedule deleted while its trigger runs stays deleted in persistence.
func TestSchedulerDeleteDuringTriggerStaysDeleted(t *testing.T) {
	persist := enterprise.NewMemoryPersistence()
	var sch *Scheduler
	sch = NewScheduler(func(sc Schedule) (string, error) {
		sch.Delete(sc.ID)
		return "job_x", nil
	})
	if err := sch.UsePersistence(persist); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 17, 8, 59, 30, 0, time.UTC)
	sch.now = func() time.Time { return start }
	sc, err := sch.Create(Schedule{AgentID: "agt", Prompt: "p", CronExpr: "0 9 * * *", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	sch.Tick(time.Date(2026, 12, 17, 9, 0, 5, 0, time.UTC))
	if _, ok, _ := persist.GetState(StateSchedule, sc.ID); ok {
		t.Fatal("deleted schedule was written back to persistence")
	}
}

// A retry continues in the thread the first attempt created.
func TestJobRetryKeepsThread(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	q := NewQueue(func(ctx context.Context, j *Job) error {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, j.ThreadID)
		if j.ThreadID == "" {
			j.ThreadID = "thr_created"
			return errors.New("fail first")
		}
		return nil
	}, 5*time.Millisecond)
	j := q.Enqueue(Job{AgentID: "a", Prompt: "p", MaxAttempts: 3})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if g, _ := q.Get(j.ID); g.Status == StatusCompleted {
			if g.ThreadID != "thr_created" {
				t.Fatalf("thread = %q", g.ThreadID)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(seen) != 2 || seen[1] != "thr_created" {
				t.Fatalf("attempt threads = %v", seen)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job did not complete")
}

// A job that can't start yet goes back in the queue without using up its attempts.
func TestJobThatCannotStartYetKeepsItsAttempts(t *testing.T) {
	old := laterDelay
	laterDelay = 10 * time.Millisecond
	defer func() { laterDelay = old }()
	for name, workers := range map[string]bool{"workers": true, "no workers": false} {
		var calls atomic.Int32
		q := NewQueue(func(context.Context, *Job) error {
			if calls.Add(1) <= 5 {
				return ErrLater
			}
			return nil
		}, time.Millisecond)
		ctx, cancel := context.WithCancel(context.Background())
		if workers {
			q.AttachStore(NewPersistenceJobStore(enterprise.NewMemoryPersistence()))
			q.Start(ctx, 1)
		}
		id := q.Enqueue(Job{AgentID: "a", MaxAttempts: 2}).ID
		var got *Job
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if got, _ = q.Get(id); got.Status == StatusCompleted {
				break
			}
		}
		cancel()
		if got.Status != StatusCompleted || got.Attempts != 1 {
			t.Errorf("%s: job is %s after %d attempts, want completed after 1", name, got.Status, got.Attempts)
		}
	}
}
