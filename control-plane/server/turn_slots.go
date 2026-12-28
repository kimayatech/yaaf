package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/channels"
	"github.com/kimayatech/yaaf/spec"
)

// Customers share the operator's built-in agent plane. Each customer workspace runs at
// most MaxTurnsPerWorkspace turns on it at once, so one can't take all of its capacity.
// An organization with a maxConcurrentTurns limit has that many for all its workspaces.
// Further turns wait for a free slot, and once maxWaitingTurns wait, new runs are refused.

const (
	defaultMaxTurnsPerWorkspace = 2
	maxWaitingTurns             = 20
	turnSlotWait                = 10 * time.Minute // then the waiting turn fails
)

var errTurnSlotTimeout = errors.New("as many turns were already running at once as your limit allows on the shared cluster; try again later, or connect your own cluster under Fleet")

// turnSlots counts turns on this instance. With Redis, a turn also needs one of the
// workspace's places there, which all instances share.
type turnSlots struct {
	mu      sync.Mutex
	wait    time.Duration
	tenants map[string]*tenantTurns
	// families maps a run that has or inherited a slot to the lock its delegated
	// runs take turns on.
	families map[string]*turnFamily
}

type tenantTurns struct {
	pending int // running or waiting
	free    chan struct{}
}

// turnFamily makes the runs an agent delegates to share its slot, one at a time. If they
// needed slots of their own, parents holding every slot would wait for them forever.
type turnFamily struct{ busy chan struct{} }

func newTurnFamily() *turnFamily { return &turnFamily{busy: make(chan struct{}, 1)} }

func newTurnSlots() *turnSlots {
	return &turnSlots{wait: turnSlotWait, tenants: map[string]*tenantTurns{}, families: map[string]*turnFamily{}}
}

type parentRunKey struct{}

// withParentRun marks ctx as that of a run delegated by parentRunID.
func withParentRun(ctx context.Context, parentRunID string) context.Context {
	return context.WithValue(ctx, parentRunKey{}, parentRunID)
}

// usesTurnSlot reports whether a turn takes capacity customers share. The demo harness
// answers without a worker.
func (s *Server) usesTurnSlot(sp spec.AgentSpec) bool {
	cluster := sp.Runtime.ClusterID
	if runTenant(sp) == defaultTenant || (cluster != "" && cluster != "local") || sp.Runtime.Harness == spec.HarnessDemo {
		return false
	}
	_, limit := s.turnLimit(runTenant(sp))
	return limit > 0
}

// turnLimit returns how many turns a tenant runs at once, and what they are counted
// by: its organization when that has a limit of its own, else the workspace. 0 is no
// limit.
func (s *Server) turnLimit(tenant string) (key string, limit int) {
	if orgID, l := s.tenantLimits(tenant); l.MaxConcurrentTurns != nil {
		if orgID != "" {
			tenant = "org:" + orgID
		}
		return tenant, max(*l.MaxConcurrentTurns, 0)
	}
	return tenant, s.MaxTurnsPerWorkspace
}

// maxCustomerTurn is how long a customer's turn may last on the built-in cluster, which
// the operator pays for.
const maxCustomerTurn = 30 * time.Minute

func limitCustomerTurn(sp *spec.AgentSpec) {
	limit := int(maxCustomerTurn / time.Second)
	if cluster := sp.Runtime.ClusterID; runTenant(*sp) != defaultTenant && (cluster == "" || cluster == "local") &&
		sp.Policies.Budgets.SandboxTimeoutSec > limit {
		sp.Policies.Budgets.SandboxTimeoutSec = limit
	}
}

// turnsBusy reports whether a new turn would have to wait for a slot.
func (s *Server) turnsBusy(ctx context.Context, sp spec.AgentSpec) bool {
	if !s.usesTurnSlot(sp) {
		return false
	}
	_, limit := s.turnLimit(runTenant(sp))
	if s.pendingTurns(sp) >= limit {
		return true
	}
	if peers := s.peers(); peers != nil {
		n, err := peers.SlotsTaken(ctx, s.turnsKey(sp))
		return err == nil && n >= limit
	}
	return false
}

func (s *Server) turnsKey(sp spec.AgentSpec) string {
	key, _ := s.turnLimit(runTenant(sp))
	return "yaaf:turns:" + key
}

// turnQueueFull reports whether the workspace already has too many turns waiting.
func (s *Server) turnQueueFull(sp spec.AgentSpec) bool {
	if !s.usesTurnSlot(sp) {
		return false
	}
	_, limit := s.turnLimit(runTenant(sp))
	return s.pendingTurns(sp) >= limit+maxWaitingTurns
}

func (s *Server) pendingTurns(sp spec.AgentSpec) int {
	key, _ := s.turnLimit(runTenant(sp))
	s.turns.mu.Lock()
	defer s.turns.mu.Unlock()
	if t := s.turns.tenants[key]; t != nil {
		return t.pending
	}
	return 0
}

// allowTurn refuses a run that can't start any time soon.
func (s *Server) allowTurn(w http.ResponseWriter, sp spec.AgentSpec) bool {
	if !s.allowRun(w) {
		return false
	}
	if !s.turnQueueFull(sp) {
		return true
	}
	w.Header().Set("Retry-After", "30")
	writeErr(w, http.StatusTooManyRequests, "this workspace has too many turns waiting on the shared cluster; retry when some have finished, or connect your own cluster under Fleet")
	return false
}

func (s *Server) channelTurnError(sp spec.AgentSpec) error {
	if s.turnQueueFull(sp) {
		return fmt.Errorf("%w: too many turns waiting in this workspace", channels.ErrRateLimited)
	}
	return nil
}

// reserveTurn counts a launched turn as pending until the returned func is called.
func (s *Server) reserveTurn(ctx context.Context, sp spec.AgentSpec) (done func()) {
	if !s.usesTurnSlot(sp) || s.turns.family(ctx) != nil {
		return func() {}
	}
	ts := s.turns
	key, limit := s.turnLimit(runTenant(sp))
	ts.mu.Lock()
	defer ts.mu.Unlock()
	t := ts.tenants[key]
	if t == nil {
		t = &tenantTurns{}
		ts.tenants[key] = t
	}
	if cap(t.free) != limit {
		// The limit changed. Turns under way finish in the old places.
		t.free = make(chan struct{}, limit)
	}
	t.pending++
	return func() {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		if t.pending--; t.pending == 0 {
			delete(ts.tenants, key)
		}
	}
}

// family is the slot shared by the run that delegated to this one, if it has one.
func (ts *turnSlots) family(ctx context.Context) *turnFamily {
	parent, _ := ctx.Value(parentRunKey{}).(string)
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.families[parent]
}

// acquireTurn waits until the turn may run and returns the func that ends it.
func (s *Server) acquireTurn(ctx context.Context, runID string, sp spec.AgentSpec) (release func(), err error) {
	ts := s.turns
	family := ts.family(ctx)
	uses := s.usesTurnSlot(sp)
	if !uses && family == nil {
		return func() {}, nil
	}
	own := newTurnFamily()
	ts.mu.Lock()
	wait := ts.wait
	ts.mu.Unlock()
	var slot chan struct{}
	switch {
	case !uses:
		own = family // runs elsewhere, but what it delegates may come back here
	case family != nil:
		slot = family.busy
	default:
		key, _ := s.turnLimit(runTenant(sp))
		ts.mu.Lock()
		if t := ts.tenants[key]; t != nil {
			slot = t.free
		}
		ts.mu.Unlock()
	}
	leave := func() {}
	if slot != nil {
		wctx, cancel := context.WithTimeoutCause(ctx, wait, errTurnSlotTimeout)
		defer cancel()
		stopped := func() error {
			if cause := context.Cause(wctx); cause == errTurnSlotTimeout {
				return cause
			}
			return fmt.Errorf("stopped while waiting for a free turn on the shared cluster: %w", ctx.Err())
		}
		select {
		case slot <- struct{}{}:
		case <-wctx.Done():
			return nil, stopped()
		}
		if family == nil {
			if leave, err = s.takeSharedPlace(wctx, sp); err != nil {
				<-slot
				return nil, stopped()
			}
		}
	}
	ts.mu.Lock()
	ts.families[runID] = own
	ts.mu.Unlock()
	return func() {
		ts.mu.Lock()
		delete(ts.families, runID)
		ts.mu.Unlock()
		leave()
		if slot != nil {
			<-slot
		}
	}, nil
}

// takeSharedPlace waits for one of the workspace's places across all instances. It fails
// only when ctx ends first.
func (s *Server) takeSharedPlace(ctx context.Context, sp spec.AgentSpec) (leave func(), err error) {
	peers := s.peers()
	if peers == nil {
		return func() {}, nil
	}
	for wait := 50 * time.Millisecond; ; wait = min(2*wait, time.Second) {
		key, limit := s.turnLimit(runTenant(sp))
		if limit <= 0 {
			return func() {}, nil
		}
		leave, ok, err := peers.TakeSlot(ctx, "yaaf:turns:"+key, limit)
		if ok {
			return leave, nil
		}
		if ctx.Err() == nil && err != nil {
			// A Redis outage must not stop every turn; this instance's own count holds.
			log.Printf("redis: counting turns: %v", err)
			return func() {}, nil
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
