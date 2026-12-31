package jobs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// Schedule defines a recurring cron or interval trigger for an agent.
type Schedule struct {
	ID          string    `json:"id"`
	TenantID    string    `json:"tenantId"`
	AgentID     string    `json:"agentId"`
	Name        string    `json:"name"`
	CronExpr    string    `json:"cronExpr"` // 5-field cron ("*/5 * * * *"), "@hourly", "@daily", or "@every 10m"
	Prompt      string    `json:"prompt"`
	EndUserID   string    `json:"endUserId,omitempty"`
	AccountID   string    `json:"accountId,omitempty"` // the end user's customer account
	Environment string    `json:"environment,omitempty"`
	WebhookURL  string    `json:"webhookUrl,omitempty"`
	Enabled     bool      `json:"enabled"`
	LastRunAt   time.Time `json:"lastRunAt,omitempty"`
	NextRunAt   time.Time `json:"nextRunAt"`
	LastJobID   string    `json:"lastJobId,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`

	// FireAt is the slot being fired, set on the copy passed to TriggerFunc.
	// Replicas firing the same slot derive the same job ID from it, so the
	// job store keeps only one.
	FireAt time.Time `json:"-"`
}

// SlotJobID is the deterministic job ID for one firing of a schedule.
func SlotJobID(scheduleID string, fireAt time.Time) string {
	return fmt.Sprintf("job_%s_%d", strings.TrimPrefix(scheduleID, "sch_"), fireAt.UTC().Unix())
}

// CronSpec represents a parsed schedule expression.
type CronSpec struct {
	every  time.Duration // non-zero for @every <duration>
	minute map[int]bool
	hour   map[int]bool
	dom    map[int]bool
	month  map[int]bool
	dow    map[int]bool
	// domStar/dowStar record a "*" day field. Standard cron fires when either
	// day field matches if both are restricted, and ANDs them otherwise.
	domStar bool
	dowStar bool
}

// ParseCron parses a 5-field standard cron expression (minute hour dom month dow),
// or shortcuts (@hourly, @daily, @weekly, @every <duration>).
func ParseCron(expr string) (*CronSpec, error) {
	s := strings.TrimSpace(expr)
	if s == "" {
		return nil, fmt.Errorf("cron expression is required")
	}
	switch strings.ToLower(s) {
	case "@hourly":
		s = "0 * * * *"
	case "@daily", "@midnight":
		s = "0 0 * * *"
	case "@weekly":
		s = "0 0 * * 0"
	}
	if strings.HasPrefix(strings.ToLower(s), "@every ") {
		raw := strings.TrimSpace(s[len("@every "):])
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Second {
			return nil, fmt.Errorf("invalid @every duration %q (must be >= 1s)", raw)
		}
		return &CronSpec{every: d}, nil
	}

	fields := strings.Fields(s)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression must have 5 fields (minute hour dom month dow), got %d", len(fields))
	}
	minSet, err := parseCronField(fields[0], 0, 59)
	if err != nil {
		return nil, fmt.Errorf("minute field: %w", err)
	}
	hourSet, err := parseCronField(fields[1], 0, 23)
	if err != nil {
		return nil, fmt.Errorf("hour field: %w", err)
	}
	domSet, err := parseCronField(fields[2], 1, 31)
	if err != nil {
		return nil, fmt.Errorf("day-of-month field: %w", err)
	}
	monthSet, err := parseCronField(fields[3], 1, 12)
	if err != nil {
		return nil, fmt.Errorf("month field: %w", err)
	}
	dowSet, err := parseCronField(fields[4], 0, 7)
	if err != nil {
		return nil, fmt.Errorf("day-of-week field: %w", err)
	}
	if dowSet[7] {
		dowSet[0] = true
		delete(dowSet, 7)
	}
	return &CronSpec{
		minute: minSet,
		hour:   hourSet,
		dom:    domSet,
		month:  monthSet,
		dow:    dowSet,
		// Only a bare "*" (or "?") is a wildcard; a step such as "*/2" is a
		// restriction, so it takes part in the day-of-month OR day-of-week rule.
		domStar: fields[2] == "*" || fields[2] == "?",
		dowStar: fields[4] == "*" || fields[4] == "?",
	}, nil
}

func parseCronField(field string, minVal, maxVal int) (map[int]bool, error) {
	out := map[int]bool{}
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("empty cron segment in %q", field)
		}
		step := 1
		rangePart := part
		if strings.Contains(part, "/") {
			pieces := strings.SplitN(part, "/", 2)
			rangePart = pieces[0]
			n, err := strconv.Atoi(pieces[1])
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("invalid step %q", pieces[1])
			}
			step = n
		}
		var lo, hi int
		if rangePart == "*" {
			lo, hi = minVal, maxVal
		} else if strings.Contains(rangePart, "-") {
			bounds := strings.SplitN(rangePart, "-", 2)
			var err error
			lo, err = strconv.Atoi(bounds[0])
			if err != nil {
				return nil, fmt.Errorf("invalid range start %q", bounds[0])
			}
			hi, err = strconv.Atoi(bounds[1])
			if err != nil {
				return nil, fmt.Errorf("invalid range end %q", bounds[1])
			}
		} else {
			v, err := strconv.Atoi(rangePart)
			if err != nil {
				return nil, fmt.Errorf("invalid value %q", rangePart)
			}
			lo, hi = v, v
			if strings.Contains(part, "/") {
				hi = maxVal
			}
		}
		if lo < minVal || hi > maxVal || lo > hi {
			return nil, fmt.Errorf("value out of range [%d..%d]: %q", minVal, maxVal, part)
		}
		for v := lo; v <= hi; v += step {
			out[v] = true
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no matching values for %q", field)
	}
	return out, nil
}

// Next returns the next UTC timestamp strictly after from that satisfies the cron spec.
func (c *CronSpec) Next(from time.Time) time.Time {
	t := from.UTC()
	if c.every > 0 {
		return t.Add(c.every)
	}
	t = t.Truncate(time.Minute).Add(time.Minute)
	// Search up to 4 years ahead (covers leap days).
	limit := t.Add(4 * 366 * 24 * time.Hour)
	for t.Before(limit) {
		if !c.month[int(t.Month())] {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !c.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, time.UTC)
			continue
		}
		if !c.hour[t.Hour()] {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, time.UTC)
			continue
		}
		if !c.minute[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

func (c *CronSpec) dayMatches(t time.Time) bool {
	domOK, dowOK := c.dom[t.Day()], c.dow[int(t.Weekday())]
	if !c.domStar && !c.dowStar {
		return domOK || dowOK
	}
	return domOK && dowOK
}

// MinInterval returns the shortest time between two runs.
func (c *CronSpec) MinInterval() time.Duration {
	if c.every > 0 {
		return c.every
	}
	// 1000 runs cover the gaps within an hour, between hours and between days.
	var shortest time.Duration
	last := c.Next(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC))
	for i := 0; i < 1000 && !last.IsZero(); i++ {
		next := c.Next(last)
		if next.IsZero() {
			break
		}
		if d := next.Sub(last); shortest == 0 || d < shortest {
			shortest = d
		}
		last = next
	}
	return shortest
}

// nextAfterSlot returns the first slot after the one that just fired that is
// later than now. For @every it steps from the previous slot (not from now), so
// every replica computes the same slots.
func (c *CronSpec) nextAfterSlot(slot, now time.Time) time.Time {
	if c.every > 0 {
		next := slot.Add(c.every)
		if !next.After(now) {
			skip := now.Sub(next)/c.every + 1
			next = next.Add(skip * c.every)
		}
		return next
	}
	return c.Next(now)
}

// TriggerFunc is called by the Scheduler whenever a schedule fires; it returns the enqueued job ID.
type TriggerFunc func(sc Schedule) (jobID string, err error)

// Scheduler manages recurring agent schedules with optional persistence.
type Scheduler struct {
	mu        sync.RWMutex
	schedules map[string]*Schedule
	persist   enterprise.Persistence
	trigger   TriggerFunc
	now       func() time.Time

	// OnNext, when set, hears when the next schedule is due, whenever that changes. After
	// an error it is told again on the next tick. Set it before Start.
	OnNext func(next time.Time) error
	nextMu sync.Mutex
	told   time.Time
}

func NewScheduler(trigger TriggerFunc) *Scheduler {
	return &Scheduler{
		schedules: map[string]*Schedule{},
		trigger:   trigger,
		now:       time.Now,
	}
}

func (s *Scheduler) UsePersistence(p enterprise.Persistence) error {
	s.mu.Lock()
	s.persist = p
	s.mu.Unlock()
	if p == nil {
		return nil
	}
	all, err := p.ListState(StateSchedule)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, raw := range all {
		var sc Schedule
		if json.Unmarshal(raw, &sc) == nil && sc.ID != "" {
			s.schedules[id] = &sc
		}
	}
	return nil
}

// tellNext tells OnNext when the next schedule is due, unless it already knows.
func (s *Scheduler) tellNext() { _ = s.callOnNext(false) }

// TellNext tells OnNext when the next schedule is due, even if it was told before.
func (s *Scheduler) TellNext() error { return s.callOnNext(true) }

func (s *Scheduler) callOnNext(again bool) error {
	if s.OnNext == nil {
		return nil
	}
	s.nextMu.Lock()
	defer s.nextMu.Unlock()
	var next time.Time
	s.mu.RLock()
	for _, sc := range s.schedules {
		if sc.Enabled && !sc.NextRunAt.IsZero() && (next.IsZero() || sc.NextRunAt.Before(next)) {
			next = sc.NextRunAt
		}
	}
	s.mu.RUnlock()
	if next.IsZero() || (next.Equal(s.told) && !again) {
		return nil
	}
	if err := s.OnNext(next); err != nil {
		log.Printf("schedules: booking the next run at %s: %v", next.Format(time.RFC3339), err)
		return err
	}
	s.told = next
	return nil
}

func (s *Scheduler) Create(sc Schedule) (Schedule, error) {
	spec, err := ParseCron(sc.CronExpr)
	if err != nil {
		return Schedule{}, err
	}
	if strings.TrimSpace(sc.AgentID) == "" {
		return Schedule{}, fmt.Errorf("agentId is required")
	}
	if strings.TrimSpace(sc.Prompt) == "" {
		return Schedule{}, fmt.Errorf("prompt is required")
	}
	now := s.now().UTC()
	if sc.ID == "" {
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		sc.ID = "sch_" + hex.EncodeToString(b)
	}
	if sc.TenantID == "" {
		sc.TenantID = "default"
	}
	if sc.Name == "" {
		sc.Name = sc.AgentID + " (" + sc.CronExpr + ")"
	}
	if sc.EndUserID == "" {
		sc.EndUserID = "scheduler:" + sc.ID
	}
	sc.CreatedAt = now
	sc.NextRunAt = spec.Next(now)

	s.mu.Lock()
	cp := sc
	p := s.persist
	if p != nil {
		// Saved before it counts as made: a schedule that is only in this instance's
		// memory is gone at the next read from the store.
		b, err := json.Marshal(cp)
		if err == nil {
			err = p.SaveState(StateSchedule, cp.ID, b)
		}
		if err != nil {
			s.mu.Unlock()
			return Schedule{}, fmt.Errorf("saving the schedule: %w", err)
		}
	}
	s.schedules[sc.ID] = &cp
	s.mu.Unlock()
	s.tellNext()
	return cp, nil
}

func (s *Scheduler) Get(id string) (Schedule, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sc, ok := s.schedules[id]
	if !ok {
		return Schedule{}, false
	}
	return *sc, true
}

func (s *Scheduler) List(tenantID, agentID string) []Schedule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Schedule, 0, len(s.schedules))
	for _, sc := range s.schedules {
		if tenantID != "" && sc.TenantID != tenantID && !(tenantID == "default" && sc.TenantID == "") {
			continue
		}
		if agentID != "" && sc.AgentID != agentID {
			continue
		}
		out = append(out, *sc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (s *Scheduler) SetEnabled(id string, enabled bool) (Schedule, bool) {
	s.mu.Lock()
	sc, ok := s.schedules[id]
	if !ok {
		s.mu.Unlock()
		return Schedule{}, false
	}
	sc.Enabled = enabled
	if enabled {
		if parsed, err := ParseCron(sc.CronExpr); err == nil {
			sc.NextRunAt = parsed.Next(s.now().UTC())
		}
	}
	cp := *sc
	p := s.persist
	s.mu.Unlock()
	if p != nil {
		if b, err := json.Marshal(cp); err == nil {
			_ = p.SaveState(StateSchedule, cp.ID, b)
		}
	}
	s.tellNext()
	return cp, true
}

func (s *Scheduler) Delete(id string) error {
	// Under the lock, so that a Tick can't save it back in between.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.persist != nil {
		if err := s.persist.DeleteState(StateSchedule, id); err != nil {
			return err
		}
	}
	delete(s.schedules, id)
	return nil
}

// DeleteTenant deletes a workspace's schedules, including those that other instances made
// and this one hasn't read yet.
func (s *Scheduler) DeleteTenant(tenantID string) error {
	return s.deleteWhere(map[string]string{"tenantId": tenantID}, time.Time{}, func(sc *Schedule) bool { return sc.TenantID == tenantID })
}

// DeleteAgent deletes an agent's schedules, like DeleteTenant.
func (s *Scheduler) DeleteAgent(agentID string) error {
	return s.deleteWhere(map[string]string{"agentId": agentID}, time.Time{}, func(sc *Schedule) bool { return sc.AgentID == agentID })
}

// DeleteUser deletes the schedules that run for an end user, like DeleteTenant. If until is
// set, those created later stay.
func (s *Scheduler) DeleteUser(u User, until time.Time) error {
	return s.deleteWhere(u.fields(), until, func(sc *Schedule) bool { return u.has(sc.TenantID, sc.AccountID, sc.EndUserID) })
}

func (s *Scheduler) deleteWhere(fields map[string]string, until time.Time, match func(*Schedule) bool) error {
	// Under the lock, so that a Tick can't save one back in between.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.persist != nil {
		if err := enterprise.DeleteStateCreatedUntil(s.persist, StateSchedule, fields, until); err != nil {
			return err
		}
	}
	for id, sc := range s.schedules {
		if match(sc) && (until.IsZero() || !sc.CreatedAt.After(until)) {
			delete(s.schedules, id)
		}
	}
	return nil
}

// reloadLocked refreshes the in-memory schedules from persistence so that
// schedules created, changed or deleted on another replica take effect here.
func (s *Scheduler) reloadLocked(p enterprise.Persistence) error {
	all, err := p.ListState(StateSchedule)
	if err != nil {
		return err
	}
	fresh := make(map[string]*Schedule, len(all))
	for id, raw := range all {
		var sc Schedule
		if json.Unmarshal(raw, &sc) != nil || sc.ID == "" {
			continue
		}
		if cur, ok := s.schedules[id]; ok && cur.NextRunAt.After(sc.NextRunAt) && cur.Enabled == sc.Enabled {
			// Our copy already moved past a slot whose save has not landed.
			sc.NextRunAt = cur.NextRunAt
			sc.LastRunAt = cur.LastRunAt
			if sc.LastJobID == "" {
				sc.LastJobID = cur.LastJobID
			}
		}
		fresh[id] = &sc
	}
	s.schedules = fresh
	return nil
}

// Refresh reads the schedules from the shared store now, without waiting for the next
// tick. A caller that is about to decide from List what exists calls it first, so that
// it sees what another replica has just made or deleted.
func (s *Scheduler) Refresh() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.persist == nil {
		return nil
	}
	return s.reloadLocked(s.persist)
}

// Tick evaluates all enabled schedules at now and triggers any whose NextRunAt <= now.
//
// With several replicas every one of them ticks. Each firing carries its slot
// (FireAt), and the trigger enqueues it under SlotJobID, so the shared job store
// keeps one job per slot however many replicas fire it.
func (s *Scheduler) Tick(now time.Time) int {
	now = now.UTC()
	var due []Schedule
	s.mu.Lock()
	p := s.persist
	if p != nil {
		_ = s.reloadLocked(p) // on a failed read this tick goes by the copy it has
	}
	for _, sc := range s.schedules {
		if !sc.Enabled || sc.NextRunAt.IsZero() || sc.NextRunAt.After(now) {
			continue
		}
		parsed, err := ParseCron(sc.CronExpr)
		if err != nil {
			continue
		}
		slot := sc.NextRunAt
		sc.LastRunAt = now
		sc.NextRunAt = parsed.nextAfterSlot(slot, now)
		fire := *sc
		fire.FireAt = slot
		due = append(due, fire)
	}
	s.mu.Unlock()

	fired := 0
	for _, sc := range due {
		if s.trigger == nil {
			continue
		}
		jobID, err := s.trigger(sc)
		if err == nil {
			fired++
		}
		// Persist under the lock, and only if the schedule still exists: a
		// Delete that ran while the trigger was in flight must not be undone.
		s.mu.Lock()
		cur, exists := s.schedules[sc.ID]
		if exists {
			if err == nil {
				cur.LastJobID = jobID
			}
			if p != nil {
				// Another instance may have deleted it.
				if _, stored, err := p.GetState(StateSchedule, cur.ID); err == nil && !stored {
					delete(s.schedules, cur.ID)
				} else if b, err := json.Marshal(*cur); err == nil {
					_ = p.SaveState(StateSchedule, cur.ID, b)
				}
			}
		}
		s.mu.Unlock()
	}
	s.tellNext()
	return fired
}

// Start runs a background ticker that fires due schedules until ctx is cancelled.
func (s *Scheduler) Start(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	s.tellNext()
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				s.Tick(now)
			}
		}
	}()
}
