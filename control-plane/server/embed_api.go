package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash/fnv"
	"log"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/store"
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

// claimMessageRun takes a message's run id for this instance. taken means that another
// instance has it, and run is what that one starts.
func (s *Server) claimMessageRun(runID string, tr store.ThreadRecord, agent store.AgentRecord) (run RunRecord, taken bool) {
	sc, ok := s.runPersistence().(enterprise.StateCreator)
	if !ok {
		return RunRecord{}, false
	}
	now := time.Now().UTC()
	run = RunRecord{
		ID: runID, ThreadID: tr.ID, AgentID: tr.AgentID, TenantID: agentTenant(agent), EndUserID: tr.EndUserID,
		Status: "running", CreatedAt: now, UpdatedAt: now,
	}
	b, err := json.Marshal(run)
	if err != nil {
		return RunRecord{}, false
	}
	created, err := sc.CreateState(enterprise.StateRun, runID, b)
	if err != nil {
		log.Printf("runs: claiming %s: %v", runID, err)
		return RunRecord{}, false
	}
	if created {
		return RunRecord{}, false
	}
	if stored, ok := s.getRun(runID); ok {
		run = stored
	}
	return run, true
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
	for _, t := range s.Store.ListThreads() {
		if t.EndUserID != claims.Sub || (agentID != "" && t.AgentID != agentID) || !claimsAllowAgent(claims, t.AgentID) {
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
	sort.SliceStable(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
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
