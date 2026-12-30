package dataplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/runtime/filesync"
)

// A long-running run outlives its sandbox. When one stops without an answer, the run goes
// on in a new one, from the files and the harness's session that were saved last.

var (
	// maxSandboxLosses is how many sandboxes in a row may stop before the agent got on.
	maxSandboxLosses = 3
	// maxOutage is how long a run that got on before keeps trying when no sandbox starts,
	// for example because Docker or the Kubernetes API is being upgraded.
	maxOutage = 10 * time.Minute
	// maxSandboxes is how many a run can have. An agent can do what ends its sandbox again
	// and again, with some progress in between.
	maxSandboxes = 50
	// restartWait is how long the run waits before its next sandbox. It doubles each time,
	// up to maxRestartWait.
	restartWait    = time.Second
	maxRestartWait = 30 * time.Second
	// stateEvery is how often the time worked is saved.
	stateEvery = 10 * time.Second
)

// ErrNoSuchRun is the answer to a message for a run that isn't here or isn't long-running.
var ErrNoSuchRun = errors.New("no such run is in progress")

// ErrRunEnding is the answer to a message that came as the run was ending.
var ErrRunEnding = errors.New("the run is ending")

// checkpointEvery is how often a sandbox with a disk of its own saves its files.
func checkpointEvery() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("YAAF_CHECKPOINT_INTERVAL")); err == nil && d >= time.Second {
		return d
	}
	return time.Minute
}

type earlierKey struct{}

// WithEarlier says that the run was begun before, perhaps on an agent plane whose disk is
// gone, and what its user sent it since.
func WithEarlier(ctx context.Context, messages []protocol.UserMessage) context.Context {
	return context.WithValue(ctx, earlierKey{}, messages)
}

// goOn completes the state with what the control plane knows of the run.
func (st *longState) goOn(messages []protocol.UserMessage) {
	if st.Sandbox == 0 {
		st.Sandbox, st.GotOn = 1, true
	}
	for _, m := range messages {
		if !slices.ContainsFunc(st.Messages, func(o protocol.UserMessage) bool { return o.ID == m.ID }) {
			m.N = len(st.Messages) + 1
			st.Messages = append(st.Messages, m)
		}
	}
}

// maxWorkingTime is the operator's limit for one run.
func maxWorkingTime() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("YAAF_MAX_WORKING_TIME")); err == nil && d > 0 {
		return d
	}
	return 8 * time.Hour
}

// longState is what is kept of a run on disk.
type longState struct {
	RunID    string                 `json:"runId"`
	Started  time.Time              `json:"started"`
	Sandbox  int                    `json:"sandbox"` // how many it has had
	WorkedMS int64                  `json:"workedMs"`
	GotOn    bool                   `json:"gotOn,omitempty"`  // the agent made some progress
	Failed   string                 `json:"failed,omitempty"` // it is over, and why
	Messages []protocol.UserMessage `json:"messages,omitempty"`
}

type longRun struct {
	path    string
	limit   time.Duration
	expire  func() // called once the limit is reached
	take    func(threadID string) (string, error)
	onEvent func(protocol.CanonicalEvent)

	snapMu sync.Mutex // one snapshot at a time, so that an older one can't come last

	sendMu sync.Mutex // messages are reported in their order

	mu       sync.Mutex
	st       longState
	since    time.Time // when it last began to work; zero while it doesn't
	waits    int       // tool calls that wait for a person or the app
	calls    int       // model calls in progress
	inside   bool      // a sandbox is running
	started  bool      // it sent something
	timer    *time.Timer
	closed   bool // no more messages
	progress bool // the agent got on since the last sandbox started
	gone     bool // the file was removed
}

func (l *longRun) worked() time.Duration {
	d := time.Duration(l.st.WorkedMS) * time.Millisecond
	if !l.since.IsZero() {
		d += time.Since(l.since)
	}
	return d
}

// adjust starts or stops the clock. The caller holds l.mu.
func (l *longRun) adjust() {
	works := l.inside && (l.waits == 0 || l.calls > 0)
	switch {
	case works && l.since.IsZero():
		l.since = time.Now()
		l.timer = time.AfterFunc(l.limit-l.worked(), l.expire)
	case !works && !l.since.IsZero():
		l.st.WorkedMS = l.worked().Milliseconds()
		l.since = time.Time{}
		l.timer.Stop()
	}
}

func (l *longRun) sandboxes() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.st.Sandbox
}

// heard notes that the worker in the sandbox sent something.
func (l *longRun) heard() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.started = true
}

func (l *longRun) setInside(v bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.inside = v
	if v {
		l.waits, l.calls, l.progress, l.started = 0, 0, false, false
		l.closed = false // the last sandbox may have been lost while it was ending
	}
	l.adjust()
}

// wait stops the clock until the returned function is called.
func (l *longRun) wait() func() { return l.during(&l.waits) }

// busy says that the agent works, also if one of its tool calls waits.
func (l *longRun) busy() func() { return l.during(&l.calls) }

func (l *longRun) during(n *int) func() {
	l.mu.Lock()
	defer l.mu.Unlock()
	sandbox := l.st.Sandbox
	*n++
	l.adjust()
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.st.Sandbox != sandbox {
			return // its sandbox was lost, and the count began again
		}
		*n--
		l.adjust()
	})
}

// save writes the state. The caller holds l.mu.
func (l *longRun) save() error {
	if l.gone {
		return nil
	}
	st := l.st
	st.WorkedMS = l.worked().Milliseconds()
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := l.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, l.path)
}

func (l *longRun) saveOrLog() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.save(); err != nil {
		log.Printf("run %s: saving its state: %v", l.st.RunID, err)
	}
}

// fail keeps why the run ended, in case whoever asked for it didn't learn that.
func (l *longRun) fail(err error) error {
	l.mu.Lock()
	l.st.Failed = err.Error()
	l.mu.Unlock()
	l.saveOrLog()
	return err
}

// forget removes the state of a run that completed. If it is asked for again, the worker
// repeats its answer.
func (l *longRun) forget() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gone = true
	_ = os.Remove(l.path)
}

func (l *longRun) snapshot(threadID string) (string, error) {
	l.snapMu.Lock()
	defer l.snapMu.Unlock()
	return l.take(threadID)
}

// After implements mcpproxy.Mailbox.
func (l *longRun) After(n int) []protocol.UserMessage {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.after(n)
}

func (l *longRun) after(n int) []protocol.UserMessage {
	if n >= len(l.st.Messages) {
		return nil
	}
	return append([]protocol.UserMessage(nil), l.st.Messages[n:]...)
}

// Finish implements mcpproxy.Mailbox.
func (l *longRun) Finish(n int) []protocol.UserMessage {
	l.mu.Lock()
	defer l.mu.Unlock()
	msgs := l.after(n)
	l.closed = l.closed || len(msgs) == 0
	return msgs
}

// send adds a message. It is kept on disk before the caller learns that it was accepted.
func (l *longRun) send(id, text string, ev protocol.CanonicalEvent) error {
	l.sendMu.Lock()
	defer l.sendMu.Unlock()
	if err := l.add(id, text); err != nil {
		return err
	}
	ev.Payload = map[string]any{"messageId": id, "text": text}
	l.onEvent(ev) // also when it was sent again: the sender didn't get the first event
	return nil
}

func (l *longRun) add(id, text string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range l.st.Messages {
		if m.ID == id {
			return nil
		}
	}
	if l.closed || l.gone {
		return ErrRunEnding
	}
	l.st.Messages = append(l.st.Messages, protocol.UserMessage{N: len(l.st.Messages) + 1, ID: id, Text: text})
	if err := l.save(); err != nil {
		l.st.Messages = l.st.Messages[:len(l.st.Messages)-1]
		return fmt.Errorf("keep the message: %w", err)
	}
	return nil
}

// supportsLongRuns reports whether a run can go on in another sandbox of this driver.
func (ap *AgentPlane) supportsLongRuns() bool {
	switch ap.driver.Name() {
	case "local-process", "local-docker", "gke-gvisor":
		return true
	}
	return false
}

// SendMessage gives a long-running run that is in progress here a message from its user.
// Sending the same id again only repeats its message.user event.
func (ap *AgentPlane) SendMessage(runID, messageID, text string) error {
	if strings.TrimSpace(text) == "" || messageID == "" {
		return errors.New("a message needs an id and a text")
	}
	ap.longMu.Lock()
	t, ok := ap.longRuns[runID]
	ap.longMu.Unlock()
	if !ok {
		return ErrNoSuchRun
	}
	return t.long.send(messageID, text, t.event(protocol.EventUserMessage, nil))
}

func (t turn) event(typ string, payload map[string]any) protocol.CanonicalEvent {
	return protocol.CanonicalEvent{
		RunID: t.runID, ThreadID: t.threadID, AgentID: t.agent.Metadata.ID,
		Harness: t.agent.Runtime.Harness, Model: t.agent.Runtime.Model,
		Type: typ, Timestamp: time.Now().UTC(), Payload: payload,
	}
}

// runLong works on a turn in as many sandboxes as it takes. If the thread's directory has
// the state of this same run, it goes on with that.
func (ap *AgentPlane) runLong(ctx context.Context, t turn) error {
	if !ap.supportsLongRuns() {
		return fmt.Errorf("long-running agents can't run on the %s driver: use process, docker, gke-gvisor or kubernetes", ap.driver.Name())
	}
	limit := maxWorkingTime()
	if d := time.Duration(t.agent.Policies.Budgets.SandboxTimeoutSec) * time.Second; d > 0 && d < limit {
		limit = d
	}
	l := &longRun{path: ap.wsMgr.RunStatePath(t.threadID), limit: limit, take: ap.wsMgr.Snapshot, onEvent: t.onEvent}
	if b, err := os.ReadFile(l.path); err == nil {
		if err := json.Unmarshal(b, &l.st); err != nil || l.st.RunID != t.runID {
			l.st = longState{}
		}
	}
	if l.st.RunID == "" {
		l.st = longState{RunID: t.runID, Started: time.Now().UTC()}
	}
	if earlier, ok := ctx.Value(earlierKey{}).([]protocol.UserMessage); ok {
		l.st.goOn(earlier)
	}

	if l.st.Failed != "" {
		return errors.New(l.st.Failed)
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	l.expire = func() {
		cancel(fmt.Errorf("the run reached its time limit: it worked for %s (policies.budgets.sandboxTimeoutSec, or YAAF_MAX_WORKING_TIME on the agent plane)", limit))
	}
	ctx, stop := context.WithDeadlineCause(ctx, l.st.Started.Add(drivers.MaxRunTime),
		fmt.Errorf("the run was ended %d days after it started", drivers.MaxRunTime/(24*time.Hour)))
	defer stop()

	onEvent := t.onEvent
	t.onEvent = func(ev protocol.CanonicalEvent) {
		l.mu.Lock()
		if ev.Type == protocol.EventToolCallResult || ev.Type == protocol.EventMessageCompleted {
			l.progress, l.st.GotOn = true, true
		}
		l.mu.Unlock()
		onEvent(ev)
	}
	t.long = l
	ap.longMu.Lock()
	if _, busy := ap.longRuns[t.runID]; busy {
		ap.longMu.Unlock()
		return fmt.Errorf("run %s is already in progress", t.runID)
	}
	if ap.longRuns == nil {
		ap.longRuns = map[string]turn{}
	}
	ap.longRuns[t.runID] = t
	ap.longMu.Unlock()
	defer func() {
		ap.longMu.Lock()
		delete(ap.longRuns, t.runID)
		ap.longMu.Unlock()
	}()

	bg, endBg := context.WithCancel(ctx)
	var running sync.WaitGroup
	running.Go(func() { ap.keepLongRun(bg, t) })
	defer running.Wait()
	defer endBg()

	lost, crashed := 0, 0 // sandboxes since the agent last got on; those that had started
	var outage time.Time
	for {
		l.mu.Lock()
		l.st.Sandbox++
		sandbox := l.st.Sandbox
		err := l.save()
		l.mu.Unlock()
		if err != nil {
			return fmt.Errorf("save the run's state: %w", err)
		}
		if sandbox > 1 {
			t.onEvent(t.event(protocol.EventRunResumed, map[string]any{"sandbox": sandbox}))
		}
		l.setInside(true)
		how, err := ap.runSandbox(ctx, t)
		l.setInside(false)
		l.saveOrLog()
		switch {
		case how == endedCompleted:
			l.forget()
			return nil
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case how == endedFailed:
			if err == nil {
				err = errors.New("the worker reported that the run failed")
			}
			return l.fail(err)
		}
		if err == nil {
			err = errors.New("the sandbox ended without an answer")
		}
		l.mu.Lock()
		if l.progress {
			lost, crashed = 0, 0
		}
		started, gotOn := l.started, l.st.GotOn
		l.mu.Unlock()
		if lost++; lost == 1 {
			outage = time.Now()
		}
		if started {
			crashed++
		}
		switch {
		case crashed >= maxSandboxLosses, lost >= maxSandboxLosses && !gotOn:
			return l.fail(fmt.Errorf("the run's sandbox stopped %d times in a row before the agent got any further: %w", lost, err))
		case lost >= maxSandboxLosses && time.Since(outage) > maxOutage:
			return l.fail(fmt.Errorf("the run couldn't get a new sandbox for %s: %w", time.Since(outage).Round(time.Second), err))
		case sandbox >= maxSandboxes:
			return l.fail(fmt.Errorf("the run lost %d sandboxes, the most it can have: %w", sandbox, err))
		}
		log.Printf("run %s: its sandbox stopped, starting another: %v", t.runID, err)
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(min(restartWait<<min(lost-1, 10), maxRestartWait)):
		}
	}
}

// keepLongRun saves the run's state, and its files if others share the store, while it runs.
func (ap *AgentPlane) keepLongRun(ctx context.Context, t turn) {
	tree, _ := ap.wsMgr.SyncTree(t.threadID, t.agent.Runtime.Harness)
	var saved filesync.State
	last := time.Now()
	snapshotEvery := 2 * checkpointEvery() // to a store that others share
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(stateEvery, snapshotEvery)):
		}
		t.long.saveOrLog()
		if !ap.wsMgr.Shared() || time.Since(last) < snapshotEvery {
			continue
		}
		last = time.Now()
		now, err := tree.State()
		if changed, cerr := tree.Changed(saved); err != nil || (cerr == nil && !changed) {
			continue
		}
		if _, err := t.long.snapshot(t.threadID); err != nil {
			log.Printf("run %s: saving the thread's files meanwhile: %v", t.runID, err)
			continue
		}
		saved = now
	}
}
