package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
)

type ApprovalDecision struct {
	Approved   bool
	Reason     string
	EditedArgs map[string]any
	// Action is the app's answer when the call is an app action.
	Action *protocol.ActionResult
}

type PendingApproval struct {
	RunID    string         `json:"runId"`
	CallID   string         `json:"callId"`
	ToolName string         `json:"toolName"`
	Args     map[string]any `json:"args"`
	ch       chan ApprovalDecision
	release  func() // gives up the lease that tells other instances it is here
}

// Broker provides thread-scoped live event fan-out (in-process or multi-replica via Redis RESP2)
// and interactive HITL tool approval coordination.
type Broker struct {
	// OnApprovalWait, if set before use, hears when a run on this instance starts and
	// stops waiting for an approval.
	OnApprovalWait func(runID string, waiting bool)

	mu          sync.RWMutex
	subs        map[string]map[chan protocol.CanonicalEvent]chan struct{}
	approvals   map[string]*PendingApproval // key: runID + "|" + callID
	threadLocks sync.Map                    // map[threadID]chan struct{}
	redis       *RedisRESPClient
	peers       *Peers
	// OnApprovalRequested, if set, is called (in its own goroutine) when a
	// tool call starts waiting for approval.
	OnApprovalRequested func(PendingApproval)
	// OnApprovalResolved, if set, is called (in its own goroutine) when an
	// approval is answered from any surface, or times out.
	OnApprovalResolved func(pa PendingApproval, approved bool, reason string)
}

func New() *Broker {
	return &Broker{
		subs:      make(map[string]map[chan protocol.CanonicalEvent]chan struct{}),
		approvals: make(map[string]*PendingApproval),
	}
}

// AttachRedis connects this instance to the others: live events, turn locks, approvals
// and everything that goes through Peers. The returned channel closes once events flow.
func (b *Broker) AttachRedis(ctx context.Context, addr string) (<-chan struct{}, error) {
	return b.attachRedis(ctx, addr, defaultPeerTimes)
}

func (b *Broker) attachRedis(ctx context.Context, addr string, times peerTimes) (<-chan struct{}, error) {
	rc := NewRedisRESPClient(addr)
	if err := rc.Ping(ctx); err != nil {
		return nil, err
	}
	peers := newPeers(rc, times)
	peers.Handle("approval", b.answerApproval)
	if err := peers.start(ctx); err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.redis, b.peers = rc, peers
	b.mu.Unlock()

	ready := make(chan struct{})
	go func() {
		signal := ready // closed by the first subscription that works
		for {
			err := rc.SubscribeAllThreads(ctx, signal, b.publishLocal)
			select {
			case <-ready:
				signal = nil
			default:
			}
			if ctx.Err() != nil {
				return
			}
			// Without the subscription no live event reaches this instance's clients.
			log.Printf("redis: live events interrupted, reconnecting: %v", err)
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return
			}
		}
	}()
	return ready, nil
}

// Peers returns the link to the other instances, or nil without Redis.
func (b *Broker) Peers() *Peers {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.peers
}

// RedisClient returns the attached Redis RESP client, or nil if running in-process.
func (b *Broker) RedisClient() *RedisRESPClient {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.redis
}

// LockThread waits until no other turn runs on the thread, on any instance. It fails only
// when ctx ends first.
func (b *Broker) LockThread(ctx context.Context, threadID string) (unlock func(), err error) {
	v, _ := b.threadLocks.LoadOrStore(threadID, make(chan struct{}, 1))
	local := v.(chan struct{})
	select {
	case local <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	peers := b.Peers()
	if peers == nil {
		return func() { <-local }, nil
	}
	for wait := 25 * time.Millisecond; ; wait = min(2*wait, time.Second) {
		release, ok, err := peers.TakeSlot(ctx, "yaaf:turn:"+threadID, 1)
		if err != nil && ctx.Err() == nil {
			// A Redis outage must not stop every turn.
			log.Printf("redis: locking thread %s: %v", threadID, err)
			return func() { <-local }, nil
		}
		if ok {
			return func() { release(); <-local }, nil
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			<-local
			return nil, ctx.Err()
		}
	}
}

func (b *Broker) Subscribe(threadID string) (<-chan protocol.CanonicalEvent, func()) {
	ch, _, unsub := b.SubscribeLagged(threadID)
	return ch, unsub
}

// SubscribeLagged is Subscribe for a subscriber that must not miss events. An event that
// finds the buffer full is dropped, and lagged then holds a value until it is read. Check
// it before using an event from the first channel, and read what is missing from the store.
func (b *Broker) SubscribeLagged(threadID string) (events <-chan protocol.CanonicalEvent, lagged <-chan struct{}, unsub func()) {
	ch := make(chan protocol.CanonicalEvent, 128)
	lag := make(chan struct{}, 1)
	b.mu.Lock()
	if b.subs[threadID] == nil {
		b.subs[threadID] = make(map[chan protocol.CanonicalEvent]chan struct{})
	}
	b.subs[threadID][ch] = lag
	b.mu.Unlock()

	unsub = func() {
		b.mu.Lock()
		if m, ok := b.subs[threadID]; ok {
			delete(m, ch)
			if len(m) == 0 {
				delete(b.subs, threadID)
			}
		}
		b.mu.Unlock()
	}
	return ch, lag, unsub
}

func (b *Broker) Publish(ev protocol.CanonicalEvent) {
	// Ensure HITL approval slot exists BEFORE any SSE/Slack/Teams subscriber receives
	// interrupt.approval_required (eliminates remote BYOC HTTP ordering races).
	if (ev.Type == protocol.EventApprovalRequired || ev.Type == protocol.EventActionRequired) && ev.Payload != nil {
		if callID, ok := ev.Payload["callId"].(string); ok && callID != "" {
			toolName, _ := ev.Payload["toolName"].(string)
			args, _ := ev.Payload["args"].(map[string]any)
			b.ensureApprovalSlot(ev.RunID, callID, toolName, args)
		}
	}

	b.mu.RLock()
	rc := b.redis
	b.mu.RUnlock()
	if rc != nil {
		if err := rc.PublishEvent(context.Background(), ev); err == nil {
			return
		}
	}
	b.publishLocal(ev)
}

func (b *Broker) publishLocal(ev protocol.CanonicalEvent) {
	b.mu.RLock()
	m := b.subs[ev.ThreadID]
	type sub struct {
		ch  chan protocol.CanonicalEvent
		lag chan struct{}
	}
	subs := make([]sub, 0, len(m))
	for ch, lag := range m {
		subs = append(subs, sub{ch, lag})
	}
	b.mu.RUnlock()

	for _, s := range subs {
		select {
		case s.ch <- ev:
		default:
			// Drop only if a slow consumer filled its 128-event buffer, and tell it.
			select {
			case s.lag <- struct{}{}:
			default:
			}
		}
	}
}

func (b *Broker) ensureApprovalSlot(runID, callID, toolName string, args map[string]any) *PendingApproval {
	k := approvalKey(runID, callID)
	b.mu.RLock()
	existing, ok := b.approvals[k]
	peers := b.peers
	b.mu.RUnlock()
	if ok {
		return existing
	}
	var release func()
	if peers != nil {
		// Before anyone hears about the approval, so whichever instance gets the
		// answer finds this one.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		var err error
		if release, err = peers.Lease(ctx, approvalLease(k), peers.ID); err != nil {
			log.Printf("redis: sharing an approval: %v", err)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if existing, ok := b.approvals[k]; ok {
		return existing
	}
	pa := &PendingApproval{
		RunID:    runID,
		CallID:   callID,
		ToolName: toolName,
		Args:     args,
		ch:       make(chan ApprovalDecision, 1),
		release:  release,
	}
	b.approvals[k] = pa
	if hook := b.OnApprovalRequested; hook != nil && !isAction(callID) {
		snapshot := PendingApproval{RunID: runID, CallID: callID, ToolName: toolName, Args: args}
		go hook(snapshot)
	}
	return pa
}

// RequestApproval implements mcpproxy.ApprovalBroker.
func (b *Broker) RequestApproval(ctx context.Context, runID, callID, toolName string, args map[string]any) (bool, string, error) {
	approved, reason, _, err := b.RequestApprovalWithEdits(ctx, runID, callID, toolName, args)
	return approved, reason, err
}

// RequestApprovalWithEdits implements mcpproxy.EditedApprovalBroker so humans may edit tool arguments before approval.
func (b *Broker) RequestApprovalWithEdits(ctx context.Context, runID, callID, toolName string, args map[string]any) (bool, string, map[string]any, error) {
	snapshot := PendingApproval{RunID: runID, CallID: callID, ToolName: toolName, Args: args}
	hook := b.OnApprovalResolved
	dec, err := b.awaitDecision(ctx, runID, callID, toolName, args)
	if err != nil {
		reason := "timed out waiting for approval"
		if errors.Is(ctx.Err(), context.Canceled) {
			// The run was stopped, or ended some other way, while it waited.
			reason = "the run ended before the approval was answered"
		}
		if hook != nil {
			go hook(snapshot, false, reason)
		}
		return false, reason, nil, err
	}
	if hook != nil {
		go hook(snapshot, dec.Approved, dec.Reason)
	}
	return dec.Approved, dec.Reason, dec.EditedArgs, nil
}

// RequestAction implements mcpproxy.ActionBroker: it waits for the app's answer.
func (b *Broker) RequestAction(ctx context.Context, runID, callID, toolName string, args map[string]any) (protocol.ActionResult, error) {
	if !isAction(callID) {
		return protocol.ActionResult{}, fmt.Errorf("%q is not an app action's call id", callID)
	}
	dec, err := b.awaitDecision(ctx, runID, callID, toolName, args)
	if err != nil {
		return protocol.ActionResult{}, err
	}
	if dec.Action == nil {
		return protocol.ActionResult{}, fmt.Errorf("the app sent no result")
	}
	return *dec.Action, nil
}

// ResolveAction gives the app's answer to the run that waits for it, on any instance.
func (b *Broker) ResolveAction(runID, callID string, res protocol.ActionResult) error {
	if !isAction(callID) {
		return fmt.Errorf("%w: no pending app action for run=%s call=%s", ErrNotWaiting, runID, callID)
	}
	return b.decide(runID, callID, ApprovalDecision{Action: &res})
}

func isAction(callID string) bool { return strings.HasPrefix(callID, mcpproxy.ActionCallPrefix) }

// awaitDecision waits for the answer to one tool call: a person's approval or the
// result of an app action.
func (b *Broker) awaitDecision(ctx context.Context, runID, callID, toolName string, args map[string]any) (ApprovalDecision, error) {
	k := approvalKey(runID, callID)
	pa := b.ensureApprovalSlot(runID, callID, toolName, args)
	if b.OnApprovalWait != nil {
		b.OnApprovalWait(runID, true)
		defer b.OnApprovalWait(runID, false)
	}

	defer func() {
		b.mu.Lock()
		delete(b.approvals, k)
		b.mu.Unlock()
		if pa.release != nil {
			pa.release()
		}
	}()

	select {
	case dec := <-pa.ch:
		return dec, nil
	case <-ctx.Done():
		return ApprovalDecision{}, ctx.Err()
	}
}

func (b *Broker) ResolveApproval(runID, callID string, approved bool, reason string) error {
	return b.ResolveApprovalWithEdits(runID, callID, approved, reason, nil)
}

func (b *Broker) ResolveApprovalWithEdits(runID, callID string, approved bool, reason string, editedArgs map[string]any) error {
	if isAction(callID) {
		return fmt.Errorf("no pending approval for run=%s call=%s", runID, callID)
	}
	return b.decide(runID, callID, ApprovalDecision{Approved: approved, Reason: reason, EditedArgs: editedArgs})
}

// ErrNotWaiting means that no tool call waits for this answer: it has one, or it gave up.
var ErrNotWaiting = errors.New("nothing waits for this answer")

func (b *Broker) decide(runID, callID string, d ApprovalDecision) error {
	k := approvalKey(runID, callID)
	b.mu.RLock()
	pa, ok := b.approvals[k]
	b.mu.RUnlock()
	if !ok {
		return b.resolveOnPeer(runID, callID, d)
	}
	select {
	case pa.ch <- d:
		return nil
	default:
		return fmt.Errorf("%w: already answered", ErrNotWaiting)
	}
}

func approvalKey(runID, callID string) string {
	return runID + "|" + callID
}

func approvalLease(key string) string { return "yaaf:approval:" + key }

type peerApproval struct {
	RunID, CallID string
	Decision      ApprovalDecision
}

// resolveOnPeer passes a decision to the instance whose run waits for it.
func (b *Broker) resolveOnPeer(runID, callID string, d ApprovalDecision) error {
	none := fmt.Errorf("%w: no pending approval for run=%s call=%s", ErrNotWaiting, runID, callID)
	peers := b.Peers()
	if peers == nil {
		return none
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	owner, ok, err := peers.Leased(ctx, approvalLease(approvalKey(runID, callID)))
	if err != nil {
		return err
	}
	if !ok || owner == peers.ID {
		return none
	}
	payload, err := json.Marshal(peerApproval{RunID: runID, CallID: callID, Decision: d})
	if err != nil {
		return err
	}
	_, err = peers.Call(ctx, owner, "approval", payload)
	if err != nil && strings.Contains(err.Error(), ErrNotWaiting.Error()) {
		return none // errors cross instances as text
	}
	return err
}

func (b *Broker) answerApproval(_ context.Context, payload []byte) ([]byte, error) {
	var a peerApproval
	if err := json.Unmarshal(payload, &a); err != nil {
		return nil, err
	}
	return nil, b.decide(a.RunID, a.CallID, a.Decision)
}
