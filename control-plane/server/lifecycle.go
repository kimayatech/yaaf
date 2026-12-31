package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
)

// A turn lives in the instance that started it. When that instance shuts down, Drain
// gives its turns time to finish and then records the rest as failed. When it dies
// without warning, another instance (or the next start, without Postgres) notices that
// it stopped reporting in and records them.

const (
	stateActiveRun = "active_run" // run or eval id -> activeRun, while it lasts
	stateInstance  = "instance"   // instance id -> its last report
)

var errTurnInterrupted = errors.New("the server restarted while this turn was running; send the message again")

type activeRun struct {
	Instance string `json:"instance"`
	// Peer is where the other instances reach this one, when they can.
	Peer string `json:"peer,omitempty"`
}

type lifecycle struct {
	instance string
	ctx      context.Context // ends when turns must stop
	stop     context.CancelCauseFunc

	mu       sync.Mutex
	draining bool
	live     int
	watched  map[int64]func() // turns on this instance -> look whether they must stop
	watchSeq int64
	unlisted map[string]bool // runs whose registration failed, so only we know them

	registering sync.Mutex // held while one of them is registered after all, or ends

	// How often instances report in, and how long one may be silent before the others
	// take it for dead.
	report, silence time.Duration
}

func newLifecycle() *lifecycle {
	ctx, stop := context.WithCancelCause(context.Background())
	l := &lifecycle{instance: newRandID("inst"), ctx: ctx, stop: stop, unlisted: map[string]bool{}, watched: map[int64]func(){}}
	l.setSilence(time.Minute)
	return l
}

func (l *lifecycle) setSilence(d time.Duration) { l.report, l.silence = d/6, d }

// SetInstanceTimeout sets how long an instance may be silent before the others record
// its turns as failed. Call it before RecoverRuns, with the same value everywhere.
func (s *Server) SetInstanceTimeout(d time.Duration) { s.life.setSilence(d) }

func (l *lifecycle) isDraining() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.draining
}

// isUnlisted reports whether a turn on this instance could not be registered.
func (l *lifecycle) isUnlisted(runID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.unlisted[runID]
}

func (l *lifecycle) listed(runID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.unlisted, runID)
}

// registerAgain registers a turn that could not be when it started.
func (s *Server) registerAgain(runID string) {
	l := s.life
	if !l.isUnlisted(runID) {
		return
	}
	l.registering.Lock() // not while the turn's outcome is claimed
	defer l.registering.Unlock()
	if p := s.runPersistence(); p != nil && l.isUnlisted(runID) && p.SaveState(stateActiveRun, runID, s.activeRunState()) == nil {
		l.listed(runID)
	}
}

func (l *lifecycle) liveRuns() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.live
}

// activeRunState is the registration of a turn on this instance.
func (s *Server) activeRunState() []byte {
	a := activeRun{Instance: s.life.instance}
	if peers := s.peers(); peers != nil {
		a.Peer = peers.ID
	}
	b, _ := json.Marshal(a)
	return b
}

// beginRun registers a turn on this instance. The returned context also ends when the
// instance has to stop or the agent or its workspace is deleted; done must be called when
// the turn is over.
func (s *Server) beginRun(ctx context.Context, runID, tenant, agentID string) (runCtx context.Context, done func()) {
	l := s.life
	l.mu.Lock()
	l.live++
	l.mu.Unlock()
	if p := s.runPersistence(); p != nil {
		if err := p.SaveState(stateActiveRun, runID, s.activeRunState()); err != nil {
			log.Printf("runs: registering %s: %v", runID, err)
			l.mu.Lock()
			l.unlisted[runID] = true
			l.mu.Unlock()
		}
	}
	s.stayAwake()
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(l.ctx, func() { cancel(context.Cause(l.ctx)) })
	unwatch := s.watchOwner(ctx, cancel, runID, tenant, agentID)
	return ctx, func() {
		stop()
		unwatch()
		cancel(nil)
		if errors.Is(context.Cause(ctx), errRunMoved) {
			s.stops.Delete(runID) // the instance that has the run now needs the request
		} else {
			s.forgetStop(runID)
		}
		l.mu.Lock()
		l.live--
		delete(l.unlisted, runID)
		l.mu.Unlock()
	}
}

// claimOutcome reports whether the caller may record how a turn ended. Only the first
// caller may, on any instance, so a turn has one outcome.
func (s *Server) claimOutcome(runID string) bool {
	p := s.runPersistence()
	if p == nil {
		return true
	}
	if s.life.isUnlisted(runID) {
		s.life.registering.Lock()
		defer s.life.registering.Unlock()
	}
	if lr := s.longRunOf(runID); lr != nil {
		if !s.ownsRun(runID) {
			s.runsMu.Lock()
			delete(s.runs, runID)
			s.runsMu.Unlock()
			return false
		}
		s.forgetLongRun(p, lr)
		_ = p.DeleteState(stateRunStop, runID)
	}
	ok, err := p.TakeState(stateActiveRun, runID)
	if err != nil {
		log.Printf("runs: ending %s: %v", runID, err)
		return true
	}
	if ok {
		return true
	}
	unlisted := s.life.isUnlisted(runID)
	s.life.listed(runID)
	if !unlisted {
		// Another instance recorded the outcome: forget our copy, which says "running".
		s.runsMu.Lock()
		delete(s.runs, runID)
		s.runsMu.Unlock()
	}
	return unlisted
}

// Drain refuses new runs and waits for the ones on this instance. Those still running
// when ctx ends are stopped and recorded as failed.
func (s *Server) Drain(ctx context.Context) {
	l := s.life
	l.mu.Lock()
	l.draining = true
	l.mu.Unlock()
	// New turns on connected clusters come from the other instances: let the clusters go to them.
	s.Fleet.CloseStreams()
	s.moveLongRuns()
	if n := l.liveRuns(); n > 0 {
		log.Printf("shutting down: waiting for %d running turn(s)", n)
	}
	if !l.waitIdle(ctx) {
		log.Printf("shutting down: stopping %d turn(s) that didn't finish in time", l.liveRuns())
		l.stop(errTurnInterrupted)
		// Sandboxes save their threads' files first.
		sctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if !l.waitIdle(sctx) {
			log.Printf("shutting down: %d turn(s) didn't stop; they are recorded as failed later", l.liveRuns())
			// Their conversations hear now that no answer will come.
			gone, cancel := context.WithCancel(context.Background())
			cancel()
			s.Channels.WaitRelays(gone)
			return // keep our last report, so that the others look for them
		}
	}
	rctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s.Channels.WaitRelays(rctx)
	if p := s.runPersistence(); p != nil {
		_ = p.DeleteState(stateInstance, l.instance)
	}
}

func (l *lifecycle) waitIdle(ctx context.Context) bool {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for l.liveRuns() > 0 {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
	return true
}

// allowRun refuses new runs while the instance shuts down.
func (s *Server) allowRun(w http.ResponseWriter) bool {
	if !s.life.isDraining() {
		return true
	}
	w.Header().Set("Retry-After", "5")
	writeErrCode(w, http.StatusServiceUnavailable, codeBusy, "the server is restarting; try again in a few seconds")
	return false
}

// RecoverRuns records turns whose instance died as failed, now and until ctx ends. shared
// says that other instances use the same persistence; otherwise every turn that was
// running before this start is lost.
func (s *Server) RecoverRuns(ctx context.Context, shared bool) {
	p := s.runPersistence()
	if p == nil {
		return
	}
	l := s.life
	report := func() {
		b, _ := json.Marshal(map[string]any{"at": time.Now().UTC().Format(time.RFC3339Nano)})
		if err := p.SaveState(stateInstance, l.instance, b); err != nil {
			log.Printf("runs: reporting in: %v", err)
		}
	}
	if !shared {
		s.failForgottenRuns(p, 0)
		s.failLostRuns(p, func(string) bool { return true })
		return
	}
	report()
	s.failForgottenRuns(p, 24*time.Hour)
	s.failLostRuns(p, func(string) bool { return false }) // those that were given up
	go func() {
		// Judge silence by our own clock: instances' clocks may differ.
		type sighting struct {
			report string
			at     time.Time
		}
		seen := map[string]sighting{}
		t := time.NewTicker(l.report)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			report()
			reports, err := p.ListState(stateInstance)
			if err != nil {
				log.Printf("runs: looking for stopped instances: %v", err)
				continue
			}
			now := time.Now()
			for id, b := range reports {
				if last, ok := seen[id]; !ok || last.report != string(b) {
					seen[id] = sighting{string(b), now}
				}
			}
			dead := func(id string) bool {
				if _, reported := reports[id]; !reported {
					// It left, or it started after we listed the reports.
					if last, ok := seen[id]; !ok {
						seen[id] = sighting{"", now}
						return false
					} else if last.report != "" {
						seen[id] = sighting{"", now}
						return false
					}
				}
				return now.Sub(seen[id].at) > l.silence
			}
			if !s.failLostRuns(p, dead) {
				continue
			}
			for id := range reports {
				if id != l.instance && dead(id) {
					_ = p.DeleteState(stateInstance, id)
				}
			}
			for id, last := range seen {
				if now.Sub(last.at) > 10*l.silence {
					delete(seen, id)
				}
			}
		}
	}()
}

// failLostRuns fails the registered turns of dead instances, or goes on with them if they
// are long-running. A run that its instance gave up has none. It reports whether it could look.
func (s *Server) failLostRuns(p enterprise.Persistence, dead func(instance string) bool) bool {
	active, err := p.ListState(stateActiveRun)
	if err != nil {
		log.Printf("runs: looking for interrupted turns: %v", err)
		return false
	}
	type lostRun struct {
		id, instance string
		raw          []byte
		at           time.Time
	}
	var lost []lostRun
	for runID, b := range active {
		var a activeRun
		if json.Unmarshal(b, &a) != nil || a.Instance == s.life.instance || (a.Instance != "" && !dead(a.Instance)) {
			continue
		}
		rec, _ := s.getRun(runID)
		lost = append(lost, lostRun{runID, a.Instance, b, rec.CreatedAt})
	}
	// Runs of one thread go on in the order in which they started.
	slices.SortFunc(lost, func(a, b lostRun) int { return a.at.Compare(b.at) })
	onThread := map[string]*longRun{}
	for _, l := range lost {
		runID := l.id
		if s.takeOver(p, runID, l.raw, onThread) || !s.claimOutcome(runID) {
			continue
		}
		_ = p.DeleteState(stateLongRun, runID)
		if strings.HasPrefix(runID, "evl_") {
			s.failLostEval(runID)
			continue
		}
		rec, ok := s.getRun(runID)
		if !ok || rec.Status != "running" {
			continue
		}
		_ = p.DeleteState(stateRunStop, runID)
		log.Printf("run %s was interrupted: instance %s stopped", runID, l.instance)
		if rec.LongRunning {
			s.countEarlier(rec)
		}
		s.finishRunRecord(runID, "failed", "", errTurnInterrupted.Error(), rec.WebhookURL)
		s.emitFailed(rec, errTurnInterrupted)
	}
	return true
}

// failForgottenRuns fails turns that versions before active_run left as running. They
// are old news, so nobody is notified.
func (s *Server) failForgottenRuns(p enterprise.Persistence, olderThan time.Duration) {
	active, err := p.ListState(stateActiveRun)
	if err != nil {
		return
	}
	for _, rec := range s.listRuns() {
		if _, registered := active[rec.ID]; registered || rec.Status != "running" || time.Since(rec.CreatedAt) < olderThan {
			continue
		}
		s.updateRun(rec.ID, func(r *RunRecord) {
			r.Status, r.Error, r.UpdatedAt = "failed", errTurnInterrupted.Error(), time.Now().UTC()
		})
		s.emitFailed(rec, errTurnInterrupted)
	}
}

// emitFailed tells the thread that a turn failed outside executeRun's own reporting.
func (s *Server) emitFailed(rec RunRecord, cause error) {
	if _, ok := s.Store.GetThread(rec.ThreadID); !ok {
		return
	}
	ev := s.Store.AppendEvent(protocol.CanonicalEvent{
		RunID: rec.ID, ThreadID: rec.ThreadID, AgentID: rec.AgentID, Harness: rec.Harness, Model: rec.Model,
		Type: protocol.EventRunFailed, Payload: map[string]any{"error": cause.Error()},
	})
	if s.Broker != nil {
		s.Broker.Publish(ev)
	}
}

/* ---- Answering for each other's runs ---- */

func (s *Server) peers() *broker.Peers {
	if s.Broker == nil {
		return nil
	}
	return s.Broker.Peers()
}

const forwardedToolCall = "tool-call"

// peerSharer lets the agent plane share runs through Redis.
type peerSharer struct{ peers *broker.Peers }

var _ dataplane.SessionSharer = peerSharer{}

type sharedSession struct {
	Owner string `json:"owner"`
	Data  []byte `json:"data"` // encrypted by the agent plane
}

func sessionKey(id string) string { return "yaaf:session:" + id }

func (p peerSharer) ShareSession(ctx context.Context, id string, data []byte) (func(), error) {
	b, err := json.Marshal(sharedSession{Owner: p.peers.ID, Data: data})
	if err != nil {
		return nil, err
	}
	return p.peers.Lease(ctx, sessionKey(id), string(b))
}

func (p peerSharer) FindSession(ctx context.Context, id string) ([]byte, string, bool, error) {
	raw, ok, err := p.peers.Leased(ctx, sessionKey(id))
	if err != nil || !ok {
		return nil, "", false, err
	}
	var sess sharedSession
	if err := json.Unmarshal([]byte(raw), &sess); err != nil {
		return nil, "", false, err
	}
	return sess.Data, sess.Owner, true, nil
}

func (p peerSharer) Forward(ctx context.Context, owner string, payload []byte) ([]byte, error) {
	return p.peers.Call(ctx, owner, forwardedToolCall, payload)
}
