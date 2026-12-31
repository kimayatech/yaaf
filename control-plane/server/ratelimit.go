package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/store"
)

// distributedCounter abstracts atomic cross-replica rate-limit counters (Redis RESP2).
type distributedCounter interface {
	IncrWithTTL(ctx context.Context, key string, ttl time.Duration) (int64, error)
	Decr(ctx context.Context, key string) error
}

// endUserLimiter counts runs per end user and per customer account against their
// limits. When a distributedCounter (Redis) is attached via Broker,
// counts are shared across all Control Plane replicas; otherwise kept in memory.
type endUserLimiter struct {
	mu      sync.Mutex
	minute  map[string][]time.Time
	day     map[string]dayCount
	now     func() time.Time
	lastGC  time.Time
	counter func() distributedCounter
}

type dayCount struct {
	day   string
	count int
}

func newEndUserLimiter() *endUserLimiter {
	return &endUserLimiter{minute: map[string][]time.Time{}, day: map[string]dayCount{}, now: time.Now}
}

// allow records a run for key if it fits both limits. When it doesn't, it
// returns how long until the caller may retry.
func (l *endUserLimiter) allow(key string, perMinute, perDay int) (bool, time.Duration) {
	ok, wait, _ := l.take(key, perMinute, perDay)
	return ok, wait
}

// take is allow with a way to take the run back, for one that another limit then refuses.
func (l *endUserLimiter) take(key string, perMinute, perDay int) (ok bool, wait time.Duration, giveBack func()) {
	giveBack = func() {}
	if perMinute <= 0 && perDay <= 0 {
		return true, 0, giveBack
	}
	now := l.now().UTC()
	if l.counter != nil {
		if rc := l.counter(); rc != nil {
			if ok, wait, handled := l.allowDistributed(rc, key, now, perMinute, perDay); handled {
				if ok {
					giveBack = func() { giveBackDistributed(rc, key, now, perMinute, perDay) }
				}
				return ok, wait, giveBack
			}
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	today := now.Format("2006-01-02")

	recent := l.minute[key][:0]
	for _, t := range l.minute[key] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	dc := l.day[key]
	if dc.day != today {
		dc = dayCount{day: today}
	}
	if perDay > 0 && dc.count >= perDay {
		l.minute[key] = recent
		midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		return false, midnight.Sub(now), giveBack
	}
	if perMinute > 0 && len(recent) >= perMinute {
		l.minute[key] = recent
		return false, time.Minute - now.Sub(recent[0]), giveBack
	}
	l.minute[key] = append(recent, now)
	dc.count++
	l.day[key] = dc
	l.gcLocked(now, today)
	return true, 0, func() { l.giveBack(key) }
}

// counterKeys are the shared counters of a key's day and minute.
func counterKeys(key string, now time.Time) (day, minute string) {
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:12])
	return "yaaf:rl:day:" + h + ":" + now.Format("2006-01-02"), "yaaf:rl:min:" + h + ":" + strconv.FormatInt(now.Unix()/60, 10)
}

func (l *endUserLimiter) allowDistributed(rc distributedCounter, key string, now time.Time, perMinute, perDay int) (bool, time.Duration, bool) {
	dayCounter, minKey := counterKeys(key, now)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Each counter is incremented to reserve a slot and decremented again when
	// the request is rejected, so only admitted runs count: a client retrying
	// after a 429 does not burn its daily quota.
	dayKey := ""
	if perDay > 0 {
		dayKey = dayCounter
		n, err := rc.IncrWithTTL(ctx, dayKey, 25*time.Hour)
		if err != nil {
			return false, 0, false // fall back to local limiter if Redis is transiently unreachable
		}
		if n > int64(perDay) {
			_ = rc.Decr(ctx, dayKey)
			midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
			return false, midnight.Sub(now), true
		}
	}
	if perMinute > 0 {
		minBucket := now.Unix() / 60
		n, err := rc.IncrWithTTL(ctx, minKey, 65*time.Second)
		if err != nil {
			if dayKey != "" {
				_ = rc.Decr(ctx, dayKey)
			}
			return false, 0, false
		}
		if n > int64(perMinute) {
			_ = rc.Decr(ctx, minKey)
			if dayKey != "" {
				_ = rc.Decr(ctx, dayKey)
			}
			nextMin := time.Unix((minBucket+1)*60, 0).UTC()
			return false, nextMin.Sub(now), true
		}
	}
	return true, 0, true
}

// gcLocked drops idle keys so the maps don't grow with every end user seen.
func (l *endUserLimiter) gcLocked(now time.Time, today string) {
	if now.Sub(l.lastGC) < time.Minute {
		return
	}
	l.lastGC = now
	for k, ts := range l.minute {
		if len(ts) == 0 || now.Sub(ts[len(ts)-1]) >= time.Minute {
			delete(l.minute, k)
		}
	}
	for k, dc := range l.day {
		if dc.day != today {
			delete(l.day, k)
		}
	}
}

func giveBackDistributed(rc distributedCounter, key string, at time.Time, perMinute, perDay int) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	day, minute := counterKeys(key, at)
	if perDay > 0 {
		_ = rc.Decr(ctx, day)
	}
	if perMinute > 0 {
		_ = rc.Decr(ctx, minute)
	}
}

// giveBack takes back a run that was counted in memory.
func (l *endUserLimiter) giveBack(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := len(l.minute[key]); n > 0 {
		l.minute[key] = l.minute[key][:n-1]
	}
	if dc := l.day[key]; dc.count > 0 {
		dc.count--
		l.day[key] = dc
	}
}

// endUserRunAllowed counts one run toward the workspace's per-end-user limits. When the
// user is over a limit it returns false and how long until a run would be allowed.
func (s *Server) endUserRunAllowed(tenant string, u store.EndUser) (ok bool, wait time.Duration, giveBack func()) {
	if u.ID == "" {
		return true, 0, func() {}
	}
	if tenant == "" {
		tenant = defaultTenant
	}
	// A tenant's own workspace settings win; otherwise the operator
	// workspace's limits apply to everyone.
	lim := s.Governance.Workspace().EndUserLimits
	if ws, ok := s.Governance.WorkspaceByID(tenant); ok && ws.ID == tenant && ws.EndUserLimits != nil {
		lim = ws.EndUserLimits
	}
	if lim == nil {
		return true, 0, func() {}
	}
	key := tenant + "\x00" + u.ID
	if u.AccountID != "" {
		key = tenant + "\x00" + u.AccountID + "\x00" + u.ID
	}
	return s.limiter.take(key, lim.RunsPerMinute, lim.RunsPerDay)
}

func retryAfterSeconds(wait time.Duration) int {
	secs := int(wait.Seconds() + 0.999)
	if secs < 1 {
		secs = 1
	}
	return secs
}
