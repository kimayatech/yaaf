package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/fleet"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/spec"
)

// A long-running run outlives the instance that has it. What it takes to go on is written
// down when it starts. When its instance shuts down or dies, another one, or the next
// start, takes the run over. On a connected cluster the agent meanwhile keeps working. On
// the built-in cluster it goes on in a new sandbox.

const (
	stateLongRun = "long_run" // run id -> longRunRecord, while the run lasts
	// stateLongThread names the long-running run that a thread is busy with. Between two
	// instances nobody holds the thread's lock, and its next run must not start then.
	stateLongThread = "long_thread" // thread id -> longThread

	forwardedRunMessage = "run-message"

	// maxTakeovers ends a run that stops every instance it runs on.
	maxTakeovers = 100

	// maxRunMessage is how long a message to a running agent may be, in bytes.
	maxRunMessage = 100_000
	// maxRunMessages is how long all messages to one run may be together, as JSON. An
	// agent plane that goes on with the run gets them in one command.
	maxRunMessages = 1 << 20
)

// messageWait is how long a request waits until the agent plane has the message.
var messageWait = 10 * time.Second

// budgetCheck is how often a long-running run is held against the budgets.
var budgetCheck = time.Minute

var errRunMoved = fleet.ErrRunMoved

type longRunRecord struct {
	RunID       string                   `json:"runId"`
	ThreadID    string                   `json:"threadId"`
	Agent       spec.AgentSpec           `json:"agent"`
	Prompt      string                   `json:"prompt"`
	WebhookURL  string                   `json:"webhookUrl,omitempty"`
	MessageID   string                   `json:"messageId,omitempty"`
	Environment string                   `json:"environment,omitempty"`
	Begun       bool                     `json:"begun,omitempty"` // Handoff is what the thread held before
	Handoff     *protocol.HandoffContext `json:"handoff,omitempty"`
	Plane       string                   `json:"plane,omitempty"` // the connected agent plane that has it
	Takeovers   int                      `json:"takeovers,omitempty"`
	// SandboxEnvironment is the one it began with, which can be changed or deleted meanwhile.
	SandboxEnvironment *spec.SandboxEnvironment `json:"sandboxEnvironment,omitempty"`
	// Repositories are those that it began with, with the branches it may push.
	Repositories []spec.Repository `json:"repositories,omitempty"`
}

// longRun is one that this instance has.
type longRun struct {
	after   <-chan struct{} // nil, or closed once the thread's earlier run is on its way
	started chan struct{}   // closed once this one is
	begin   func()          // closes it

	saving sync.Mutex // held while the record is written or removed
	over   bool       // it was removed
	behind bool       // it lacks the last change, because writing failed

	mu      sync.Mutex
	rec     longRunRecord
	cost    func() float64                                          // so far; nil until the run started
	end     context.CancelCauseFunc                                 // errRunMoved gives the run up for another instance
	account string                                                  // whose user it is for
	send    func(ctx context.Context, m protocol.UserMessage) error // nil until the run started
	said    []protocol.UserMessage                                  // those the agent plane has
	size    int                                                     // of the messages, as JSON
	sent    map[string]bool                                         // messages that count in size already
	taken   map[string]bool                                         // messages the agent plane has
	waits   map[string][]chan struct{}                              // by message id
}

type longThread struct {
	RunID string `json:"runId"`
}

func newLongRun(rec longRunRecord) *longRun {
	lr := &longRun{rec: rec, started: make(chan struct{}), taken: map[string]bool{}, sent: map[string]bool{}, waits: map[string][]chan struct{}{}}
	lr.begin = sync.OnceFunc(func() { close(lr.started) })
	return lr
}

func (s *Server) saveLongRun(lr *longRun) error {
	p := s.runPersistence()
	if p == nil {
		return nil
	}
	lr.mu.Lock()
	b, err := json.Marshal(lr.rec)
	lr.mu.Unlock()
	if err != nil {
		return err
	}
	lr.saving.Lock()
	defer lr.saving.Unlock()
	if lr.over {
		return nil
	}
	err = p.SaveState(stateLongRun, lr.rec.RunID, b)
	lr.behind = err != nil
	return err
}

// saveBehind writes the record again if that failed.
func (s *Server) saveBehind(lr *longRun) {
	lr.saving.Lock()
	behind := lr.behind
	lr.saving.Unlock()
	if behind && s.ownsRun(lr.rec.RunID) {
		_ = s.saveLongRun(lr)
	}
}

// forgetLongRun removes what was kept of a run that ended.
func (s *Server) forgetLongRun(p enterprise.Persistence, lr *longRun) {
	lr.saving.Lock()
	defer lr.saving.Unlock()
	lr.over = true
	if err := p.DeleteState(stateLongRun, lr.rec.RunID); err != nil {
		log.Printf("run %s: forgetting what it needed to go on: %v", lr.rec.RunID, err)
	}
	if t, ok := longThreadOf(p, lr.rec.ThreadID); ok && t == lr.rec.RunID {
		_ = p.DeleteState(stateLongThread, lr.rec.ThreadID)
	}
}

func longThreadOf(p enterprise.Persistence, threadID string) (runID string, ok bool) {
	raw, ok, err := p.GetState(stateLongThread, threadID)
	var t longThread
	return t.RunID, err == nil && ok && json.Unmarshal(raw, &t) == nil
}

// sweepLongRuns removes the records of runs that ended without doing so, for example
// because the database was away just then. They hold what a user wrote.
func (s *Server) sweepLongRuns() {
	p := s.runPersistence()
	if p == nil {
		return
	}
	// An outcome is recorded after these are removed. So those of an ended run are left over.
	for _, kind := range []string{stateActiveRun, stateLongRun} {
		kept, err := p.ListState(kind)
		if err != nil {
			log.Printf("runs: looking for leftover records: %v", err)
			return
		}
		for id := range kept {
			if s.longRunOf(id) != nil || strings.HasPrefix(id, "evl_") {
				continue
			}
			if _, ok, err := p.GetState(enterprise.StateRun, id); err != nil {
				continue
			} else if !ok {
				if _, active, err := p.GetState(stateActiveRun, id); err != nil || active {
					continue // it may be starting
				}
			}
			if ended, err := runEnded(p, id); err != nil || !ended {
				continue
			}
			if err := p.DeleteState(kind, id); err != nil {
				log.Printf("run %s: removing its leftover record: %v", id, err)
			}
		}
	}
	threads, err := p.ListState(stateLongThread)
	if err != nil {
		return
	}
	for id := range threads {
		if by, ok := longThreadOf(p, id); ok && s.longRunOf(by) == nil && !s.threadTaken(id, "") {
			_ = p.DeleteState(stateLongThread, id)
		}
	}
}

// lockThread waits until the thread is free, also of a long-running run that is on its way
// from one instance to another. That one's agent may still be working. The runs on this
// instance get the thread in the order in which they asked, but the one that is on its way
// goes first: the others wait for it.
func (s *Server) lockThread(ctx context.Context, threadID, runID string, goesOn bool) (unlock func(), err error) {
	if !goesOn {
		v, _ := s.threadQueues.LoadOrStore(threadID, make(chan struct{}, 1))
		queue := v.(chan struct{})
		select {
		case queue <- struct{}{}:
			defer func() { <-queue }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for {
		unlock, err := s.Broker.LockThread(ctx, threadID)
		if err != nil || !s.threadTaken(threadID, runID) {
			return unlock, err
		}
		unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(threadCheck):
		}
	}
}

// threadCheck is how often a run looks whether its thread's earlier run has ended.
var threadCheck = time.Second

func (s *Server) threadTaken(threadID, runID string) bool {
	p := s.runPersistence()
	if p == nil {
		return false
	}
	by, ok := longThreadOf(p, threadID)
	if !ok || by == runID {
		return false
	}
	if _, active, err := p.GetState(stateActiveRun, by); err == nil && !active {
		return false
	}
	ended, err := runEnded(p, by) // its registration may be left over
	return err != nil || !ended
}

// runEnded reports whether a run's outcome is recorded, or the run deleted.
func runEnded(p enterprise.Persistence, runID string) (bool, error) {
	raw, ok, err := p.GetState(enterprise.StateRun, runID)
	var run RunRecord
	if err != nil || !ok || json.Unmarshal(raw, &run) != nil {
		return err == nil, err
	}
	return run.Status != "running", nil
}

func (s *Server) longRunOf(runID string) *longRun {
	v, _ := s.longRuns.Load(runID)
	lr, _ := v.(*longRun)
	return lr
}

// setPlane notes which agent plane of a connected cluster has the run, so that another
// instance doesn't give it to a second one.
func (s *Server) setPlane(lr *longRun, plane string) {
	lr.mu.Lock()
	same := lr.rec.Plane == plane
	lr.rec.Plane = plane
	lr.mu.Unlock()
	if same || s.longRunOf(lr.rec.RunID) == nil || !s.ownsRun(lr.rec.RunID) {
		return
	}
	if err := s.saveLongRun(lr); err != nil {
		log.Printf("run %s: %v", lr.rec.RunID, err)
	}
}

// ownsRun reports whether this instance still has a run. Another may have taken it for dead.
func (s *Server) ownsRun(runID string) bool {
	p := s.runPersistence()
	if p == nil {
		return true
	}
	raw, ok, err := p.GetState(stateActiveRun, runID)
	if err != nil {
		return true // nobody can take it over either
	}
	if !ok {
		return s.life.isUnlisted(runID) // ours, but we could not write that down
	}
	var a activeRun
	return json.Unmarshal(raw, &a) == nil && a.Instance == s.life.instance
}

// moved reports whether a run goes on elsewhere, so that this instance must not record an
// end. If it is ours to give, it is marked as free.
func (s *Server) moved(ctx context.Context, runID string) bool {
	if !errors.Is(context.Cause(ctx), errRunMoved) || s.longRunOf(runID) == nil {
		return false
	}
	p := s.runPersistence()
	sc, ok := p.(enterprise.StateCreator)
	raw, found, err := p.GetState(stateActiveRun, runID)
	var a activeRun
	if ok && err == nil && found && json.Unmarshal(raw, &a) == nil && a.Instance == s.life.instance {
		free, _ := json.Marshal(activeRun{})
		if _, err := sc.ReplaceState(stateActiveRun, runID, raw, free); err != nil {
			log.Printf("run %s: giving it to another instance: %v", runID, err)
		}
	}
	// Our copy says "running" and would hide what the next instance records.
	s.runsMu.Lock()
	delete(s.runs, runID)
	s.runsMu.Unlock()
	return true
}

// moveLongRuns gives up the long-running runs of an instance that shuts down.
func (s *Server) moveLongRuns() {
	if s.runPersistence() == nil {
		return
	}
	s.longRuns.Range(func(_, v any) bool {
		v.(*longRun).end(errRunMoved)
		return true
	})
}

// takeOver goes on with a run whose instance is gone. raw is that instance's registration.
// It returns false if the run can't go on and has to be failed. onThread has the last run
// taken over on each thread: the next one starts after it.
func (s *Server) takeOver(p enterprise.Persistence, runID string, raw []byte, onThread map[string]*longRun) bool {
	b, ok, err := p.GetState(stateLongRun, runID)
	if err != nil {
		log.Printf("run %s: looking for what it needs to go on: %v", runID, err)
		return true // the next round tries again
	}
	var rec longRunRecord
	sc, can := p.(enterprise.StateCreator)
	if !ok || !can || json.Unmarshal(b, &rec) != nil || rec.Takeovers >= maxTakeovers {
		return false
	}
	if s.life.isDraining() {
		return true // for another instance
	}
	stored, found, err := p.GetState(enterprise.StateRun, runID)
	if err != nil {
		log.Printf("run %s: looking for its record: %v", runID, err)
		return true
	}
	var run RunRecord
	if !found || json.Unmarshal(stored, &run) != nil || run.Status != "running" {
		return false
	}
	if mine, err := sc.ReplaceState(stateActiveRun, runID, raw, s.activeRunState()); err != nil || !mine {
		if err != nil {
			log.Printf("run %s: taking it over: %v", runID, err)
		}
		return true // another instance has it
	}
	rec.Takeovers++
	lr := newLongRun(rec)
	if last := onThread[rec.ThreadID]; last != nil {
		lr.after = last.started
	}
	onThread[rec.ThreadID] = lr
	log.Printf("run %s goes on here", runID)
	ctx := withEnvironment(withChatMessage(context.Background(), chatMessage{ID: rec.MessageID, RunID: runID}), rec.Environment)
	s.startRun(ctx, runID, rec.ThreadID, rec.Agent, rec.Prompt, rec.WebhookURL, lr)
	return true
}

// longRunError refuses long-running runs where they can't work.
func (s *Server) longRunError(sp spec.AgentSpec, onBuiltIn bool) error {
	if !sp.Runtime.LongRunning || !onBuiltIn || !s.Governance.AuthEnforced() || s.inOperatorOrg(runTenant(sp)) {
		return nil
	}
	return errors.New("long-running agents can't run on the shared cluster. Connect a cluster of your own under Fleet and select it for this agent, or turn off runtime.longRunning")
}

var errOverBudget = errors.New("the run was ended")

// watchBudget ends a long-running run once it has used up what its workspace or account may
// spend. A run's cost is recorded when it ends, so the budgets don't have it yet.
// What the other long-running runs on this instance have used counts too.
func (s *Server) watchBudget(ctx context.Context, lr *longRun, tenant, account string) {
	t := time.NewTicker(budgetCheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.saveBehind(lr)
		var all, ofAccount float64
		s.longRuns.Range(func(_, v any) bool {
			other := v.(*longRun)
			other.mu.Lock()
			cost, theirs := other.cost, other.account
			other.mu.Unlock()
			if cost == nil || runTenant(other.rec.Agent) != tenant {
				return true
			}
			c := cost()
			all += c
			if theirs == account {
				ofAccount += c
			}
			return true
		})
		err := s.budgetErrorWith(tenant, all)
		if err == nil {
			if err = s.accountBudgetError(tenant, account, ofAccount); !errors.Is(err, errAccountBudget) {
				continue
			}
		}
		lr.end(fmt.Errorf("%w: %w", errOverBudget, err))
		return
	}
}

// promptIndex returns where a thread's messages hold the prompt of a run with these events,
// or how many there are if it isn't there. What the user said during the run comes after the
// prompt and may be the same text.
func promptIndex(msgs []protocol.CanonicalMessage, prompt string, events []protocol.CanonicalEvent) int {
	said := 0
	for _, ev := range events {
		if ev.Type == protocol.EventUserMessage {
			said++
		}
	}
	at := len(msgs)
	for i := len(msgs) - 1; i >= 0 && said >= 0; i-- {
		if msgs[i].Role != "user" {
			continue
		}
		if msgs[i].Content == prompt {
			at = i
		}
		said--
	}
	return at
}

// eventPrint tells a repeated event of a worker from another one.
func eventPrint(ev protocol.CanonicalEvent) string {
	b, _ := json.Marshal(ev.Payload)
	return fmt.Sprintf("%s %d %s", ev.Type, ev.Timestamp.UnixMilli(), b)
}

// closeOpenRequests answers what the run's last sandbox still waited for.
func closeOpenRequests(before []protocol.CanonicalEvent, emit func(protocol.CanonicalEvent)) {
	open := map[string]protocol.CanonicalEvent{}
	for _, ev := range before {
		id, _ := ev.Payload["callId"].(string)
		switch ev.Type {
		case protocol.EventApprovalRequired, protocol.EventActionRequired:
			open[id] = ev
		case protocol.EventApprovalResolved, protocol.EventActionResolved:
			delete(open, id)
		}
	}
	for id, ev := range open {
		out := protocol.CanonicalEvent{Type: protocol.EventApprovalResolved, Payload: map[string]any{
			"callId": id, "toolName": ev.Payload["toolName"], "approved": false, "reason": "the agent stopped waiting",
		}}
		if ev.Type == protocol.EventActionRequired {
			out.Type = protocol.EventActionResolved
			delete(out.Payload, "approved")
			out.Payload["name"], out.Payload["isError"] = ev.Payload["name"], true
		}
		emit(out)
	}
}

// runPending reports whether a connected cluster has a long-running run that no instance
// looks after right now. One will, so the cluster must not give the run up.
func (s *Server) runPending(runID, clusterID string) bool {
	run, ok := s.getRun(runID)
	if p := s.runPersistence(); !ok && p != nil {
		_, _, err := p.GetState(enterprise.StateRun, runID)
		return err != nil // we can't tell, so the cluster has to ask again
	}
	return ok && run.LongRunning && run.Status == "running" && (clusterID == "*" || run.ClusterID == clusterID)
}

// pendingRuns lists a cluster's long-running runs in progress.
func (s *Server) pendingRuns(clusterID string) ([]fleet.PendingRun, error) {
	p := s.runPersistence()
	if p == nil {
		return nil, nil
	}
	all, err := p.ListState(stateLongRun)
	if err != nil {
		log.Printf("runs: listing long-running ones: %v", err)
		return nil, err
	}
	var out []fleet.PendingRun
	for id := range all {
		if run, ok := s.getRun(id); ok && run.Status == "running" && run.ClusterID == clusterID {
			out = append(out, fleet.PendingRun{
				ClusterID: run.ClusterID, TenantID: run.TenantID, EndUserID: run.EndUserID,
				AccountID: run.AccountID, ThreadID: run.ThreadID, AgentID: run.AgentID,
			})
		}
	}
	return out, nil
}

/* ---- Messages to a run in progress ---- */

func messageSize(id, text string) int {
	b, _ := json.Marshal(protocol.UserMessage{ID: id, Text: text})
	return len(b)
}

// heard notes that the agent plane has a message. It returns false if it was known.
func (lr *longRun) heard(id, text string) bool {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	if lr.taken[id] {
		return false
	}
	lr.taken[id] = true
	lr.said = append(lr.said, protocol.UserMessage{ID: id, Text: text})
	if !lr.sent[id] {
		lr.size += messageSize(id, text)
	}
	for _, c := range lr.waits[id] {
		close(c)
	}
	delete(lr.waits, id)
	return true
}

// takeBack stops counting a message that didn't arrive. If it did after all, heard counts it.
func (lr *longRun) takeBack(m protocol.UserMessage) {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	if lr.sent[m.ID] && !lr.taken[m.ID] {
		delete(lr.sent, m.ID)
		lr.size -= messageSize(m.ID, m.Text)
	}
}

func (lr *longRun) messages() []protocol.UserMessage {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	return append([]protocol.UserMessage{}, lr.said...)
}

type runMessage struct {
	RunID   string               `json:"runId"`
	Message protocol.UserMessage `json:"message"`
	Check   bool                 `json:"check,omitempty"` // only ask whether it arrived before
}

type runMessageAnswer struct {
	Taken  bool `json:"taken,omitempty"`
	Ending bool `json:"ending,omitempty"` // no more messages: send it as the thread's next
	Full   bool `json:"full,omitempty"`   // the run has had too much text already
}

// deliverMessage gives a run on this instance a message and waits until its agent plane
// has it.
func (s *Server) deliverMessage(ctx context.Context, m runMessage) runMessageAnswer {
	lr := s.longRunOf(m.RunID)
	if lr == nil {
		return runMessageAnswer{}
	}
	lr.mu.Lock()
	send := lr.send
	if lr.taken[m.Message.ID] || send == nil || m.Check {
		defer lr.mu.Unlock()
		return runMessageAnswer{Taken: lr.taken[m.Message.ID]}
	}
	if !lr.sent[m.Message.ID] {
		size := messageSize(m.Message.ID, m.Message.Text)
		if lr.size+size > maxRunMessages {
			defer lr.mu.Unlock()
			return runMessageAnswer{Full: true}
		}
		// Now, because others may be on their way too. It stays counted if no answer
		// comes: it may have arrived.
		lr.sent[m.Message.ID] = true
		lr.size += size
	}
	has := make(chan struct{})
	lr.waits[m.Message.ID] = append(lr.waits[m.Message.ID], has)
	lr.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, messageWait)
	defer cancel()
	if err := send(ctx, m.Message); errors.Is(err, dataplane.ErrRunEnding) {
		return runMessageAnswer{Ending: true}
	} else if err != nil {
		log.Printf("run %s: passing on a message: %v", m.RunID, err)
		if errors.Is(err, fleet.ErrNotConnected) || errors.Is(err, dataplane.ErrNoSuchRun) {
			lr.takeBack(m.Message)
		}
		return runMessageAnswer{}
	}
	select {
	case <-has:
		return runMessageAnswer{Taken: true}
	case <-ctx.Done():
		return runMessageAnswer{}
	}
}

func (s *Server) answerRunMessage(ctx context.Context, payload []byte) ([]byte, error) {
	var m runMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		return nil, err
	}
	return json.Marshal(s.deliverMessage(ctx, m))
}

// passMessage finds the instance with the run.
func (s *Server) passMessage(ctx context.Context, m runMessage) runMessageAnswer {
	peers, p := s.peers(), s.runPersistence()
	if s.longRunOf(m.RunID) != nil || peers == nil || p == nil {
		return s.deliverMessage(ctx, m)
	}
	raw, ok, err := p.GetState(stateActiveRun, m.RunID)
	var a activeRun
	if err != nil || !ok || json.Unmarshal(raw, &a) != nil || a.Peer == "" || a.Peer == peers.ID {
		return runMessageAnswer{}
	}
	payload, _ := json.Marshal(m)
	cctx, cancel := context.WithTimeout(ctx, messageWait+5*time.Second)
	defer cancel()
	var ans runMessageAnswer
	b, err := peers.Call(cctx, a.Peer, forwardedRunMessage, payload)
	if err == nil {
		err = json.Unmarshal(b, &ans)
	}
	if err != nil {
		log.Printf("run %s: passing a message to its instance: %v", m.RunID, err)
	}
	return ans
}

// handleRunMessage serves POST /v1/runs/{runId}/messages: something the user says to an
// agent that is working. It answers 202 once the agent plane has it.
func (s *Server) handleRunMessage(w http.ResponseWriter, r *http.Request, runID string) {
	rec, ok := s.authorizeRun(w, r, runID, enterprise.RoleDeveloper)
	if !ok {
		return
	}
	var body struct {
		Content   string `json:"content"`
		MessageID string `json:"messageId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	switch {
	case strings.TrimSpace(body.Content) == "":
		writeErr(w, http.StatusBadRequest, "content is required")
		return
	case len(body.Content) > maxRunMessage:
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("content may have at most %d bytes", maxRunMessage))
		return
	case len(body.MessageID) > maxMessageID:
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("messageId may have at most %d characters", maxMessageID))
		return
	}
	repeated := body.MessageID != ""
	if !repeated {
		body.MessageID = newRandID("msg")
	}
	msg := runMessage{RunID: runID, Message: protocol.UserMessage{ID: body.MessageID, Text: body.Content}}
	accepted := func() {
		writeJSON(w, http.StatusAccepted, map[string]any{"runId": runID, "messageId": body.MessageID})
	}
	if rec.Status == "running" && !rec.LongRunning {
		writeErrCode(w, http.StatusConflict, codeNotLongRunning, "only runs of agents with runtime.longRunning take messages while they work; send it to the thread instead")
		return
	}
	ended := func() {
		writeErrCode(w, http.StatusConflict, codeRunEnded, "the run has ended or is about to; send the message to the thread")
	}
	if rec.Status != "running" {
		ended()
		return
	}
	if repeated {
		// One that arrived must not count twice, or be refused now.
		check := msg
		check.Check = true
		if s.passMessage(r.Context(), check).Taken {
			accepted()
			return
		}
	}
	if !s.allowBudget(w, rec.TenantID, rec.ClusterID) || !s.allowUserRun(w, rec.TenantID, rec.user(), endUserToken(r, false) != "") {
		return
	}
	ans := s.passMessage(r.Context(), msg)
	switch now, _ := s.getRun(runID); {
	case ans.Taken:
		accepted()
	case ans.Full:
		writeErr(w, http.StatusRequestEntityTooLarge, "the messages to this run would be longer than 1 MB together; send this one to the thread once the run has ended")
	case ans.Ending || now.Status != "running":
		ended()
	default:
		w.Header().Set("Retry-After", "2")
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "the agent could not be reached just now; send the message again with the same messageId",
			"code":  codeBusy, "messageId": body.MessageID,
		})
	}
}
