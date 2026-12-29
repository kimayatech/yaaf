package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/fnv"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// What apps that embed an agent need besides the thread endpoints: app actions, safe
// retries of a message, and an end user's own list of conversations.

const (
	maxMessageID    = 128
	maxActionResult = 1 << 20
)

// chatMessage is what the sender of a chat message said about it besides its text.
type chatMessage struct {
	ID         string   // the client's id
	RunID      string   // of the run it starts, derived from ID
	AppActions []string // the app actions the sender can run
}

type chatMessageKey struct{}

func withChatMessage(ctx context.Context, m chatMessage) context.Context {
	return context.WithValue(ctx, chatMessageKey{}, m)
}

func chatMessageOf(ctx context.Context) chatMessage {
	m, _ := ctx.Value(chatMessageKey{}).(chatMessage)
	return m
}

// offerAppActions leaves a turn only the app actions whose app sent it. Turns from
// anywhere else (Slack, schedules, evals, another agent) have no app to run them.
func offerAppActions(ctx context.Context, sp *spec.AgentSpec) {
	if len(sp.Tools.AppActions) == 0 {
		return
	}
	can := map[string]bool{}
	for _, name := range chatMessageOf(ctx).AppActions {
		can[name] = true
	}
	var offered []spec.AppActionSpec // never the stored spec's slice
	for _, a := range sp.Tools.AppActions {
		if can[a.Name] {
			offered = append(offered, a)
		}
	}
	sp.Tools.AppActions = offered
}

// messageRunID is the id of the run that a message starts, so sending the message again
// finds that run instead of starting another.
func messageRunID(threadID, messageID string) string {
	sum := sha256.Sum256([]byte(threadID + "\x00" + messageID))
	return "run_" + hex.EncodeToString(sum[:12])
}

// claimMessageRun takes a message's run id for this instance, which then launches the run
// or calls releaseMessageRun. taken means that another instance had it, and stored is the
// run it started. An error means that nobody can say yet: the message can be sent again.
// The caller holds the message's lock in s.sending and found no such run.
//
// The claim is the run's registration in active_run, which every turn has. If this
// instance dies, the others remove it (failLostRuns).
func (s *Server) claimMessageRun(runID string) (stored RunRecord, taken bool, err error) {
	p := s.runPersistence()
	sc, ok := p.(enterprise.StateCreator)
	if !ok {
		return RunRecord{}, false, nil
	}
	mine, err := sc.CreateState(stateActiveRun, runID, s.activeRunState())
	if err != nil {
		return RunRecord{}, false, err
	}
	if !mine {
		b, found, err := p.GetState(stateActiveRun, runID)
		if err != nil {
			return RunRecord{}, false, err
		}
		var owner activeRun
		if found {
			if err := json.Unmarshal(b, &owner); err != nil {
				return RunRecord{}, false, err
			}
		}
		// Ours without a run is left from a try whose answer from the database got lost.
		if owner.Instance != s.life.instance {
			if run, ok := s.getRun(runID); ok {
				return run, true, nil
			}
			return RunRecord{}, false, errors.New("another instance is starting it")
		}
	}
	// The other instance's turn may be over already.
	b, found, err := p.GetState(enterprise.StateRun, runID)
	if err != nil {
		return RunRecord{}, false, err // the next try finds our claim
	}
	if !found {
		return RunRecord{}, false, nil
	}
	s.releaseMessageRun(runID)
	if err := json.Unmarshal(b, &stored); err != nil {
		return RunRecord{}, false, err
	}
	return stored, true, nil
}

// releaseMessageRun gives up a claim whose run was not launched.
func (s *Server) releaseMessageRun(runID string) {
	if p := s.runPersistence(); p != nil {
		if _, err := p.TakeState(stateActiveRun, runID); err != nil {
			log.Printf("runs: releasing %s: %v", runID, err) // the next try finds our claim
		}
	}
}

// keyedLocks serializes work by key. Different keys may share a lock.
type keyedLocks [64]sync.Mutex

func (k *keyedLocks) lock(key string) (unlock func()) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	m := &k[h.Sum32()%uint32(len(k))]
	m.Lock()
	return m.Unlock
}

// handleActionResult takes an app's answer to an app action:
// POST /v1/runs/{runId}/actions/{callId} {"output": any, "isError": bool}
func (s *Server) handleActionResult(w http.ResponseWriter, r *http.Request, runID, callID string) {
	rec, ok := s.authorizeRun(w, r, runID, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	var res protocol.ActionResult
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxActionResult)).Decode(&res); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid action result: "+err.Error())
		return
	}
	if err := s.Broker.ResolveAction(rec.ID, callID, res); err != nil {
		if !errors.Is(err, broker.ErrNotWaiting) {
			log.Printf("run %s: passing on the result of an app action: %v", rec.ID, err)
			w.Header().Set("Retry-After", "1")
			writeErrCode(w, http.StatusServiceUnavailable, codeBusy, "the result could not be passed to the agent; try again")
			return
		}
		writeErrCode(w, http.StatusConflict, codeActionAnswered, "this app action no longer waits for an answer")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "resolved"})
}

// endUserThread is a conversation in an end user's own list.
type endUserThread struct {
	ID           string    `json:"id"`
	AgentID      string    `json:"agentId"`
	FirstMessage string    `json:"firstMessage,omitempty"` // to use as a title
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// listEndUserThreads serves GET /v1/threads?agentId=&limit=&offset= to an end-user token:
// the user's own threads on the agents the token is for, latest first.
func (s *Server) listEndUserThreads(w http.ResponseWriter, r *http.Request, token string) {
	claims, ok := s.VerifyEndUserJWT(token)
	if !ok {
		writeErrCode(w, http.StatusUnauthorized, codeTokenInvalid, "invalid or expired end-user JWT")
		return
	}
	agentID := r.URL.Query().Get("agentId")
	out := []endUserThread{}
	visible := map[string]bool{}
	threads, err := s.Store.ListUserThreads(claims.Sub, agentID)
	if err != nil {
		log.Printf("threads of an end user: %v", err)
		writeErr(w, http.StatusInternalServerError, "could not read the threads; try again")
		return
	}
	for _, t := range threads {
		if !claimsAllowAgent(claims, t.AgentID) {
			continue
		}
		see, known := visible[t.AgentID]
		if !known {
			rec, found := s.Store.GetAgent(t.AgentID)
			// A token without agents is the default workspace's. The same user id in
			// another workspace is someone else.
			see = found && (len(claims.AgentIDs) > 0 || agentTenant(rec) == defaultTenant)
			visible[t.AgentID] = see
		}
		if !see {
			continue
		}
		out = append(out, endUserThread{ID: t.ID, AgentID: t.AgentID, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt})
	}
	total := len(out)
	limit := queryInt(r, "limit", 20, 100)
	if limit == 0 {
		limit = 20
	}
	page := paginate(out, queryInt(r, "offset", 0, 0), limit)
	for i := range page {
		page[i].FirstMessage = truncate(s.Store.FirstPrompt(page[i].ID), 160)
	}
	writeJSON(w, http.StatusOK, map[string]any{"threads": page, "total": total})
}
