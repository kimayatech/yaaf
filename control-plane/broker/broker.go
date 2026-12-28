package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

type ApprovalDecision struct {
	Approved   bool
	Reason     string
	EditedArgs map[string]any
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
	mu          sync.RWMutex
	subs        map[string]map[chan protocol.CanonicalEvent]struct{}
	approvals   map[string]*PendingApproval // key: runID + "|" + callID
	waits       map[string]*approvalWait    // key: runID, while TrackWaits follows it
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
		subs:      make(map[string]map[chan protocol.CanonicalEvent]struct{}),
		approvals: make(map[string]*PendingApproval),
		waits:     make(map[string]*approvalWait),
	}
}

// approvalWait adds up the time in which at least one approval of a run was pending.
type approvalWait struct {
	pending int
	since   time.Time
	total   time.Duration
}

// TrackWaits starts measuring how long a run waits for approvals on this instance. The
// returned func stops and reports it.
func (b *Broker) TrackWaits(runID string) (stop func() time.Duration) {
	w := &approvalWait{}
	b.mu.Lock()
	b.waits[runID] = w
	b.mu.Unlock()
	return func() time.Duration {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.waits, runID)
		if w.pending > 0 {
			return w.total + time.Since(w.since)
		}
		return w.total
	}
}

func (b *Broker) approvalStarted(runID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if w := b.waits[runID]; w != nil {
		if w.pending++; w.pending == 1 {
			w.since = time.Now()
		}
	}
}

func (b *Broker) approvalEnded(runID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if w := b.waits[runID]; w != nil && w.pending > 0 {
		if w.pending--; w.pending == 0 {
			w.total += time.Since(w.since)
		}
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
	ch := make(chan protocol.CanonicalEvent, 128)
	b.mu.Lock()
	if b.subs[threadID] == nil {
		b.subs[threadID] = make(map[chan protocol.CanonicalEvent]struct{})
	}
	b.subs[threadID][ch] = struct{}{}
	b.mu.Unlock()

	unsub := func() {
		b.mu.Lock()
		if m, ok := b.subs[threadID]; ok {
			delete(m, ch)
			if len(m) == 0 {
				delete(b.subs, threadID)
			}
		}
		b.mu.Unlock()
	}
	return ch, unsub
}

func (b *Broker) Publish(ev protocol.CanonicalEvent) {
	// Ensure HITL approval slot exists BEFORE any SSE/Slack/Teams subscriber receives
	// interrupt.approval_required (eliminates remote BYOC HTTP ordering races).
	if ev.Type == protocol.EventApprovalRequired && ev.Payload != nil {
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
	chans := make([]chan protocol.CanonicalEvent, 0, len(m))
	for ch := range m {
		chans = append(chans, ch)
	}
	b.mu.RUnlock()

	for _, ch := range chans {
		select {
		case ch <- ev:
		default:
			// Drop only if a slow consumer filled its 128-event buffer.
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
	if hook := b.OnApprovalRequested; hook != nil {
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
	k := approvalKey(runID, callID)
	pa := b.ensureApprovalSlot(runID, callID, toolName, args)
	b.approvalStarted(runID)
	defer b.approvalEnded(runID)

	defer func() {
		b.mu.Lock()
		delete(b.approvals, k)
		b.mu.Unlock()
		if pa.release != nil {
			pa.release()
		}
	}()

	snapshot := PendingApproval{RunID: runID, CallID: callID, ToolName: toolName, Args: args}
	select {
	case dec := <-pa.ch:
		if hook := b.OnApprovalResolved; hook != nil {
			go hook(snapshot, dec.Approved, dec.Reason)
		}
		return dec.Approved, dec.Reason, dec.EditedArgs, nil
	case <-ctx.Done():
		if hook := b.OnApprovalResolved; hook != nil {
			go hook(snapshot, false, "timed out waiting for approval")
		}
		return false, "timed out waiting for approval", nil, ctx.Err()
	}
}

func (b *Broker) ResolveApproval(runID, callID string, approved bool, reason string) error {
	return b.ResolveApprovalWithEdits(runID, callID, approved, reason, nil)
}

func (b *Broker) ResolveApprovalWithEdits(runID, callID string, approved bool, reason string, editedArgs map[string]any) error {
	k := approvalKey(runID, callID)
	b.mu.RLock()
	pa, ok := b.approvals[k]
	b.mu.RUnlock()
	if !ok {
		return b.resolveOnPeer(runID, callID, ApprovalDecision{Approved: approved, Reason: reason, EditedArgs: editedArgs})
	}
	select {
	case pa.ch <- ApprovalDecision{Approved: approved, Reason: reason, EditedArgs: editedArgs}:
		return nil
	default:
		return fmt.Errorf("approval already resolved")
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
	none := fmt.Errorf("no pending approval for run=%s call=%s", runID, callID)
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
	return err
}

func (b *Broker) answerApproval(_ context.Context, payload []byte) ([]byte, error) {
	var a peerApproval
	if err := json.Unmarshal(payload, &a); err != nil {
		return nil, err
	}
	return nil, b.ResolveApprovalWithEdits(a.RunID, a.CallID, a.Decision.Approved, a.Decision.Reason, a.Decision.EditedArgs)
}
