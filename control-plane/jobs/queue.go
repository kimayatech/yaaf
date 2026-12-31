package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

type Status string

const (
	StatusQueued     Status = "queued"
	StatusRunning    Status = "running"
	StatusCompleted  Status = "completed"
	StatusDeadLetter Status = "dead_letter"
)

// StateJob and StateSchedule are Persistence state kinds for file/SQL-backed durability.
const (
	StateJob      = "background_job"
	StateSchedule = "agent_schedule"
)

type Job struct {
	ID          string `json:"id"`
	TenantID    string `json:"tenantId,omitempty"`
	AgentID     string `json:"agentId"`
	ThreadID    string `json:"threadId"`
	EndUserID   string `json:"endUserId"`
	AccountID   string `json:"accountId,omitempty"` // the end user's customer account
	Prompt      string `json:"prompt"`
	Environment string `json:"environment,omitempty"`
	WebhookURL  string `json:"webhookUrl,omitempty"`
	ScheduleID  string `json:"scheduleId,omitempty"`
	TriggerID   string `json:"triggerId,omitempty"`
	Repository  string `json:"repository,omitempty"` // what the run works in, in place of the agent's
	WorkID      string `json:"workId,omitempty"`     // the piece of work that the run is for
	WorkStep    string `json:"workStep,omitempty"`
	// WorkAbout and WorkTitle say what an event is about that a piece of work takes in. Its job
	// has no step.
	WorkAbout   string    `json:"workAbout,omitempty"`
	WorkTitle   string    `json:"workTitle,omitempty"`
	Status      Status    `json:"status"`
	Attempts    int       `json:"attempts"`
	MaxAttempts int       `json:"maxAttempts"`
	RunAfter    time.Time `json:"runAfter"`
	LastError   string    `json:"lastError,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type Handler func(ctx context.Context, job *Job) error

// StaleRunningAfter is how long a job may stay "running" before Start presumes
// the replica that claimed it died and requeues it.
var StaleRunningAfter = 35 * time.Minute

// JobStore abstracts durable persistence for background jobs (Postgres SKIP LOCKED
// or enterprise.Persistence file/SQL backing).
type JobStore interface {
	SaveJob(job Job) error
	GetJob(id string) (*Job, bool, error)
	ListJobs(tenantID string) ([]Job, error)
	ClaimNextJob(ctx context.Context, now time.Time) (*Job, error)
	RequeueStaleRunning(ctx context.Context, olderThan time.Time) (int, error)
}

// Queue runs background agent jobs asynchronously with configurable retry backoff,
// dead-letter tracking, and optional durable storage (Postgres SKIP LOCKED or Persistence).
type Queue struct {
	mu           sync.RWMutex
	jobs         map[string]*Job
	store        JobStore
	handler      Handler
	retryBackoff time.Duration
	notify       chan struct{}
	workersRun   bool
	expected     map[string]time.Time // jobs this queue will soon run, and from when
	running      int
}

func NewQueue(handler Handler, retryBackoff time.Duration) *Queue {
	if retryBackoff <= 0 {
		retryBackoff = 250 * time.Millisecond
	}
	return &Queue{
		jobs:         make(map[string]*Job),
		handler:      handler,
		retryBackoff: retryBackoff,
		notify:       make(chan struct{}, 64),
		expected:     map[string]time.Time{},
	}
}

// AttachStore binds a durable JobStore (PostgresJobStore or PersistenceJobStore).
func (q *Queue) AttachStore(st JobStore) {
	q.mu.Lock()
	q.store = st
	q.mu.Unlock()
}

// Start launches durable worker goroutines that poll/claim queued jobs from the
// attached JobStore and recover any stale running jobs left over from a crash.
func (q *Queue) Start(ctx context.Context, concurrency int) {
	if concurrency <= 0 {
		concurrency = 2
	}
	q.mu.Lock()
	st := q.store
	if st == nil || q.workersRun {
		q.mu.Unlock()
		return
	}
	q.workersRun = true
	q.mu.Unlock()

	// A handler waits for its run to finish (up to ~30 minutes), so only jobs
	// claimed longer ago than that are presumed orphaned by a crashed replica;
	// a shorter window would re-run jobs another live replica is still running.
	_, _ = st.RequeueStaleRunning(ctx, time.Now().UTC().Add(-StaleRunningAfter))

	for i := 0; i < concurrency; i++ {
		go q.workerLoop(ctx, st)
	}
}

// ErrLater is returned by a handler that can't start the job yet. The job goes back in
// the queue without using up an attempt, which frees the worker for other jobs.
var ErrLater = errors.New("job can't start yet")

// laterDelay is how long a job that returned ErrLater waits before it is tried again.
var laterDelay = 10 * time.Second

func (q *Queue) workerLoop(ctx context.Context, st JobStore) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		for {
			if ctx.Err() != nil {
				return
			}
			job, err := st.ClaimNextJob(ctx, time.Now().UTC())
			if err != nil || job == nil {
				break
			}
			q.executeClaimed(ctx, st, job)
		}
		select {
		case <-ctx.Done():
			return
		case <-q.notify:
		case <-ticker.C:
		}
	}
}

// expectedFor is how long a queued job counts as about to run. Another replica may have
// run it, which this queue isn't told.
const expectedFor = time.Minute

// Busy reports whether this queue is running a job or is about to.
func (q *Queue) Busy() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for id, from := range q.expected {
		if time.Since(from) > expectedFor {
			delete(q.expected, id)
		}
	}
	return q.running > 0 || len(q.expected) > 0
}

func (q *Queue) executeClaimed(ctx context.Context, st JobStore, job *Job) {
	q.mu.Lock()
	q.running++
	delete(q.expected, job.ID)
	cp := *job
	q.jobs[cp.ID] = &cp
	q.mu.Unlock()

	snapshot := *job
	err := q.handler(ctx, &snapshot)
	// Keep the thread the handler created, so a retry continues in it.
	if job.ThreadID == "" {
		job.ThreadID = snapshot.ThreadID
	}
	now := time.Now().UTC()
	job.UpdatedAt = now
	if err == nil {
		job.Status = StatusCompleted
		job.LastError = ""
	} else if errors.Is(err, ErrLater) {
		job.Status = StatusQueued
		job.Attempts--
		job.RunAfter = now.Add(laterDelay)
	} else {
		job.LastError = err.Error()
		if job.Attempts >= job.MaxAttempts {
			job.Status = StatusDeadLetter
		} else {
			job.Status = StatusQueued
			job.RunAfter = now.Add(q.retryBackoff * time.Duration(job.Attempts))
		}
	}
	if _, found, err := st.GetJob(job.ID); err == nil && !found {
		// Deleted while it ran: saving it would bring it back.
		q.mu.Lock()
		delete(q.jobs, job.ID)
		q.running--
		q.mu.Unlock()
		return
	}
	_ = st.SaveJob(*job)
	q.mu.Lock()
	saved := *job
	q.jobs[saved.ID] = &saved
	q.running--
	if saved.Status == StatusQueued {
		q.expected[saved.ID] = saved.RunAfter
	}
	q.mu.Unlock()
}

func (q *Queue) Enqueue(job Job) *Job {
	cp := q.prepare(job)
	return q.track(cp, false)
}

// prepare fills a new job's defaults.
func (q *Queue) prepare(job Job) Job {
	if job.ID == "" {
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		job.ID = "job_" + hex.EncodeToString(b)
	}
	if job.TenantID == "" {
		job.TenantID = "default"
	}
	if job.MaxAttempts <= 0 {
		job.MaxAttempts = 3
	}
	now := time.Now().UTC()
	job.Status = StatusQueued
	if job.RunAfter.IsZero() {
		job.RunAfter = now
	}
	job.CreatedAt = now
	job.UpdatedAt = now
	return job
}

// track records a prepared job and starts it: through the store's workers when
// a store is attached, else in its own goroutine. alreadySaved skips the save.
func (q *Queue) track(job Job, alreadySaved bool) *Job {
	// out is returned to the caller; stored is shared with the map and the
	// processing goroutine (which mutates it under q.mu). Keep them separate
	// so the caller's copy is never read while process writes.
	out := new(Job)
	*out = job
	stored := new(Job)
	*stored = job

	q.mu.Lock()
	st := q.store
	workers := q.workersRun
	q.jobs[job.ID] = stored
	if st != nil && workers {
		q.expected[job.ID] = job.RunAfter
	}
	q.mu.Unlock()

	if st != nil {
		if !alreadySaved {
			_ = st.SaveJob(job)
		}
		if workers {
			select {
			case q.notify <- struct{}{}:
			default:
			}
			return out
		}
	}

	go q.process(stored)
	return out
}

// JobInserter is implemented by stores that can insert a job only when its ID
// is new, atomically across replicas.
type JobInserter interface {
	InsertJobIfAbsent(job Job) (inserted bool, err error)
}

// EnqueueOnce enqueues job under its (required) ID unless a job with that ID
// already exists in the store or this queue. It returns the job and whether
// this call created it. Schedulers use it with SlotJobID so several replicas
// firing the same slot produce one job.
func (q *Queue) EnqueueOnce(job Job) (*Job, bool, error) {
	if job.ID == "" {
		return nil, false, fmt.Errorf("EnqueueOnce needs a job ID")
	}
	q.mu.RLock()
	st := q.store
	_, local := q.jobs[job.ID]
	q.mu.RUnlock()
	if local {
		j, _ := q.Get(job.ID)
		return j, false, nil
	}
	if st != nil {
		ins, ok := st.(JobInserter)
		if !ok {
			if _, found, err := st.GetJob(job.ID); err == nil && found {
				j, _ := q.Get(job.ID)
				return j, false, nil
			}
		} else {
			prepared := q.prepare(job)
			inserted, err := ins.InsertJobIfAbsent(prepared)
			if err != nil {
				return nil, false, err
			}
			if !inserted {
				j, _ := q.Get(job.ID)
				return j, false, nil
			}
			return q.track(prepared, true), true, nil
		}
	}
	return q.Enqueue(job), true, nil
}

func (q *Queue) Get(id string) (*Job, bool) {
	// Copy under the lock: process mutates the stored job while holding q.mu.
	q.mu.RLock()
	st := q.store
	j, ok := q.jobs[id]
	var cp Job
	if ok {
		cp = *j
	}
	q.mu.RUnlock()
	if st != nil {
		if persisted, found, err := st.GetJob(id); err == nil && found {
			return persisted, true
		}
	}
	if !ok {
		return nil, false
	}
	return &cp, true
}

func (q *Queue) List(tenantID string) []Job {
	q.mu.RLock()
	st := q.store
	q.mu.RUnlock()
	if st != nil {
		if list, err := st.ListJobs(tenantID); err == nil {
			return list
		}
	}
	q.mu.RLock()
	defer q.mu.RUnlock()
	out := make([]Job, 0, len(q.jobs))
	for _, j := range q.jobs {
		if tenantID == "" || j.TenantID == tenantID || (tenantID == "default" && j.TenantID == "") {
			out = append(out, *j)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// JobDeleter is implemented by stores that can delete jobs.
type JobDeleter interface {
	// DeleteJobs deletes the jobs of a workspace or of an agent; one of the two is "".
	DeleteJobs(tenantID, agentID string) error
	// DeleteUserJobs deletes an end user's jobs, those created up to until if it is set.
	DeleteUserJobs(u User, until time.Time) error
}

// User is an end user of a workspace, in one of its customer accounts or in none. Without
// an ID it is everyone in the account.
type User struct{ TenantID, AccountID, ID string }

func (u User) has(tenant, account, id string) bool {
	if tenant == "" {
		tenant = "default"
	}
	return tenant == u.TenantID && account == u.AccountID && (u.ID == "" || id == u.ID)
}

func (u User) fields() map[string]string {
	f := map[string]string{"tenantId": u.TenantID, "accountId": u.AccountID}
	if u.ID != "" {
		f["endUserId"] = u.ID
	}
	return f
}

// DeleteUser deletes the jobs for an end user, like Delete. If until is set, those created
// later stay.
func (q *Queue) DeleteUser(u User, until time.Time) error {
	q.mu.Lock()
	st := q.store
	for id, j := range q.jobs {
		if u.has(j.TenantID, j.AccountID, j.EndUserID) && (until.IsZero() || !j.CreatedAt.After(until)) {
			delete(q.jobs, id)
			delete(q.expected, id)
		}
	}
	q.mu.Unlock()
	if st == nil {
		return nil
	}
	d, ok := st.(JobDeleter)
	if !ok {
		return errors.New("this job store can't delete jobs")
	}
	return d.DeleteUserJobs(u, until)
}

func (s *PersistenceJobStore) DeleteUserJobs(u User, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return enterprise.DeleteStateCreatedUntil(s.persist, StateJob, u.fields(), until)
}

// Delete deletes the jobs of a workspace or of an agent; one of the two is "". Runs that
// jobs already started go on.
func (q *Queue) Delete(tenantID, agentID string) error {
	if (tenantID == "") == (agentID == "") {
		return errors.New("give a workspace or an agent")
	}
	q.mu.Lock()
	st := q.store
	for id, j := range q.jobs {
		if (tenantID != "" && j.TenantID == tenantID) || (agentID != "" && j.AgentID == agentID) {
			delete(q.jobs, id)
			delete(q.expected, id)
		}
	}
	q.mu.Unlock()
	if st == nil {
		return nil
	}
	d, ok := st.(JobDeleter)
	if !ok {
		return errors.New("this job store can't delete jobs")
	}
	return d.DeleteJobs(tenantID, agentID)
}

// Forget drops jobs from memory. The store keeps them.
func (q *Queue) Forget(gone func(tenantID string) bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for id, j := range q.jobs {
		if gone(j.TenantID) {
			delete(q.jobs, id)
			delete(q.expected, id)
		}
	}
}

func (s *PersistenceJobStore) DeleteJobs(tenantID, agentID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tenantID != "" {
		return enterprise.DeleteStateWhere(s.persist, StateJob, "tenantId", tenantID)
	}
	return enterprise.DeleteStateWhere(s.persist, StateJob, "agentId", agentID)
}

func (q *Queue) process(job *Job) {
	deleted := func() bool {
		q.mu.RLock()
		defer q.mu.RUnlock()
		return q.jobs[job.ID] != job
	}
	for attempt := 1; attempt <= job.MaxAttempts; attempt++ {
		if deleted() {
			return
		}
		q.mu.Lock()
		st := q.store
		job.Status = StatusRunning
		job.Attempts = attempt
		job.UpdatedAt = time.Now().UTC()
		snapshot := *job
		q.mu.Unlock()
		if st != nil {
			_ = st.SaveJob(snapshot)
		}

		// The handler gets its own copy; the queue keeps mutating job.
		err := q.handler(context.Background(), &snapshot)
		if snapshot.ThreadID != "" {
			// Keep the thread the handler created, so a retry continues in it.
			q.mu.Lock()
			if job.ThreadID == "" {
				job.ThreadID = snapshot.ThreadID
			}
			q.mu.Unlock()
		}
		if deleted() {
			return
		}
		if errors.Is(err, ErrLater) {
			attempt--
			time.Sleep(laterDelay)
			continue
		}
		if err == nil {
			q.mu.Lock()
			job.Status = StatusCompleted
			job.LastError = ""
			job.UpdatedAt = time.Now().UTC()
			done := *job
			q.mu.Unlock()
			if st != nil {
				_ = st.SaveJob(done)
			}
			return
		}

		q.mu.Lock()
		job.LastError = err.Error()
		job.UpdatedAt = time.Now().UTC()
		if attempt >= job.MaxAttempts {
			job.Status = StatusDeadLetter
			dead := *job
			q.mu.Unlock()
			if st != nil {
				_ = st.SaveJob(dead)
			}
			return
		}
		job.Status = StatusQueued
		job.RunAfter = time.Now().UTC().Add(q.retryBackoff * time.Duration(attempt))
		retrySnap := *job
		q.mu.Unlock()
		if st != nil {
			_ = st.SaveJob(retrySnap)
		}
		time.Sleep(q.retryBackoff * time.Duration(attempt))
	}
}

// PersistenceJobStore implements JobStore on top of enterprise.Persistence
// (file-backed single node or shared KV persistence).
type PersistenceJobStore struct {
	mu      sync.Mutex
	persist enterprise.Persistence
}

func NewPersistenceJobStore(p enterprise.Persistence) *PersistenceJobStore {
	return &PersistenceJobStore{persist: p}
}

func (s *PersistenceJobStore) SaveJob(job Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := json.Marshal(job)
	if err != nil {
		return err
	}
	return s.persist.SaveState(StateJob, job.ID, b)
}

// InsertJobIfAbsent saves job unless its ID exists. It is atomic within one
// process; multi-replica deployments use PostgresJobStore.
func (s *PersistenceJobStore) InsertJobIfAbsent(job Job) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok, err := s.persist.GetState(StateJob, job.ID); err != nil {
		return false, err
	} else if ok {
		return false, nil
	}
	b, err := json.Marshal(job)
	if err != nil {
		return false, err
	}
	return true, s.persist.SaveState(StateJob, job.ID, b)
}

func (s *PersistenceJobStore) GetJob(id string) (*Job, bool, error) {
	b, ok, err := s.persist.GetState(StateJob, id)
	if err != nil || !ok {
		return nil, false, err
	}
	var j Job
	if err := json.Unmarshal(b, &j); err != nil {
		return nil, false, err
	}
	return &j, true, nil
}

func (s *PersistenceJobStore) ListJobs(tenantID string) ([]Job, error) {
	all, err := s.persist.ListState(StateJob)
	if err != nil {
		return nil, err
	}
	out := make([]Job, 0, len(all))
	for _, raw := range all {
		var j Job
		if json.Unmarshal(raw, &j) == nil {
			if tenantID == "" || j.TenantID == tenantID || (tenantID == "default" && j.TenantID == "") {
				out = append(out, j)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s *PersistenceJobStore) ClaimNextJob(_ context.Context, now time.Time) (*Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.persist.ListState(StateJob)
	if err != nil {
		return nil, err
	}
	var best *Job
	for _, raw := range all {
		var j Job
		if json.Unmarshal(raw, &j) != nil {
			continue
		}
		if j.Status != StatusQueued {
			continue
		}
		if !j.RunAfter.IsZero() && j.RunAfter.After(now) {
			continue
		}
		if best == nil || j.RunAfter.Before(best.RunAfter) || (j.RunAfter.Equal(best.RunAfter) && j.CreatedAt.Before(best.CreatedAt)) {
			cp := j
			best = &cp
		}
	}
	if best == nil {
		return nil, nil
	}
	best.Status = StatusRunning
	best.Attempts++
	best.UpdatedAt = now
	b, err := json.Marshal(best)
	if err != nil {
		return nil, err
	}
	if err := s.persist.SaveState(StateJob, best.ID, b); err != nil {
		return nil, err
	}
	return best, nil
}

func (s *PersistenceJobStore) RequeueStaleRunning(_ context.Context, olderThan time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all, err := s.persist.ListState(StateJob)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, raw := range all {
		var j Job
		if json.Unmarshal(raw, &j) != nil {
			continue
		}
		if j.Status == StatusRunning && j.UpdatedAt.Before(olderThan) {
			j.Status = StatusQueued
			j.RunAfter = time.Now().UTC()
			j.UpdatedAt = time.Now().UTC()
			if b, err := json.Marshal(j); err == nil {
				if s.persist.SaveState(StateJob, j.ID, b) == nil {
					count++
				}
			}
		}
	}
	return count, nil
}
