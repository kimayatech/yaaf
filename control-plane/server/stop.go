package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/protocol"
)

// Stopping a run. Any instance may be asked to stop a run, and the one that runs it may be
// another. So the request is written down where the running turn looks for it, and the
// instance that has the run is told to look now. Without that message the turn still finds
// the request within ownerCheck.

const (
	stateRunStop = "run_stop" // run id -> when a stop was asked for, while the run lasts

	// recheckRuns asks a peer to make its turns look whether they must stop.
	recheckRuns = "recheck-runs"
)

var errRunStopped = errors.New("the run was stopped")

// stopWaitTime is how long a request to stop a run waits for it to end before it answers
// that the run is still stopping.
var stopWaitTime = 10 * time.Second

// requestStop asks the instance that runs a turn to end it.
// It fails when the request could not be recorded: nothing would stop the run then.
func (s *Server) requestStop(ctx context.Context, runID string) error {
	p := s.runPersistence()
	if p == nil {
		s.stops.Store(runID, true)
	} else {
		at, _ := json.Marshal(map[string]any{"at": time.Now().UTC().Format(time.RFC3339Nano)})
		if err := p.SaveState(stateRunStop, runID, at); err != nil {
			return fmt.Errorf("recording the request to stop run %s: %w", runID, err)
		}
	}
	s.recheckOwners()
	peers := s.peers()
	if p == nil || peers == nil {
		return nil
	}
	raw, ok, err := p.GetState(stateActiveRun, runID)
	var a activeRun
	if err != nil || !ok || json.Unmarshal(raw, &a) != nil || a.Peer == "" || a.Peer == peers.ID {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := peers.Call(cctx, a.Peer, recheckRuns, nil); err != nil {
		log.Printf("run %s: telling its instance to stop it: %v; it will notice within %s", runID, err, ownerCheck)
	}
	return nil
}

func (s *Server) answerRecheck(context.Context, []byte) ([]byte, error) {
	s.recheckOwners()
	return []byte("{}"), nil
}

// noteChild remembers that a run works for another, until forget is called.
func (s *Server) noteChild(parentRunID, childRunID string) (forget func()) {
	s.childMu.Lock()
	defer s.childMu.Unlock()
	if s.children == nil {
		s.children = map[string]map[string]bool{}
	}
	if s.children[parentRunID] == nil {
		s.children[parentRunID] = map[string]bool{}
	}
	s.children[parentRunID][childRunID] = true
	return func() {
		s.childMu.Lock()
		defer s.childMu.Unlock()
		delete(s.children[parentRunID], childRunID)
		if len(s.children[parentRunID]) == 0 {
			delete(s.children, parentRunID)
		}
	}
}

// stopHelpers marks the runs that work for a stopped run as stopped too. Ending the
// parent ends them anyway, and this makes them end as cancelled, not as failed.
func (s *Server) stopHelpers(runID string) {
	s.childMu.Lock()
	var kids []string
	for id := range s.children[runID] {
		kids = append(kids, id)
	}
	s.childMu.Unlock()
	for _, id := range kids {
		s.stops.Store(id, true)
		s.stopHelpers(id)
	}
}

// stopRequested reports whether someone asked to stop a run.
func (s *Server) stopRequested(runID string) bool {
	if _, ok := s.stops.Load(runID); ok {
		return true
	}
	p := s.runPersistence()
	if p == nil {
		return false
	}
	_, ok, err := p.GetState(stateRunStop, runID)
	return err == nil && ok
}

// forgetStop drops the request to stop a run that is over.
func (s *Server) forgetStop(runID string) {
	s.stops.Delete(runID)
	if p := s.runPersistence(); p != nil {
		_ = p.DeleteState(stateRunStop, runID)
	}
}

// stopped reports whether a turn ended because someone stopped the run. A helper of a
// stopped run ends with its parent's worker, before it notices the request itself.
func (s *Server) stopped(ctx context.Context, runID string) bool {
	if errors.Is(context.Cause(ctx), errRunStopped) {
		return true
	}
	_, asked := s.stops.Load(runID)
	return asked && ctx.Err() != nil
}

// emitCancelled tells the thread that a run was stopped. text is what the agent had
// written by then.
func (s *Server) emitCancelled(rec RunRecord, text string) {
	if _, ok := s.Store.GetThread(rec.ThreadID); !ok {
		return
	}
	ev := s.Store.AppendEvent(protocol.CanonicalEvent{
		RunID: rec.ID, ThreadID: rec.ThreadID, AgentID: rec.AgentID, Harness: rec.Harness, Model: rec.Model,
		Type: protocol.EventRunCancelled, Payload: map[string]any{"finalText": text},
	})
	if s.Broker != nil {
		s.Broker.Publish(ev)
	}
}

// handleRunCancel serves POST /v1/runs/{runId}/cancel. It answers with the run: 200 once
// it has ended, whether it was stopped or had already finished, and 202 while it is still
// stopping.
func (s *Server) handleRunCancel(w http.ResponseWriter, r *http.Request, runID string) {
	rec, ok := s.authorizeRun(w, r, runID, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	if rec.Status != "running" {
		writeJSON(w, http.StatusOK, runFor(r, rec))
		return
	}
	if err := s.requestStop(r.Context(), runID); err != nil {
		log.Printf("%v", err)
		w.Header().Set("Retry-After", "2")
		writeErrCode(w, http.StatusServiceUnavailable, codeBusy, "the run could not be stopped just now; try again")
		return
	}
	actor := enterprise.Principal{TenantID: rec.TenantID, Subject: "end-user:" + rec.EndUserID}
	if p, ok := s.Governance.Authenticate(r); ok && endUserToken(r, false) == "" {
		actor = p
		if !s.isOperator(p) && rec.TenantID != "" {
			actor.TenantID = rec.TenantID // the workspace they acted in, not their home
		}
	}
	s.Governance.RecordAudit(actor, "run.cancel_requested", runID, nil)

	deadline := time.NewTimer(stopWaitTime)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if now, ok := s.getRun(runID); ok && now.Status != "running" {
			// The run may have ended before the request was written down.
			s.forgetStop(runID)
			writeJSON(w, http.StatusOK, runFor(r, now))
			return
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			writeJSON(w, http.StatusAccepted, runFor(r, rec))
			return
		case <-r.Context().Done():
			return
		}
	}
}
