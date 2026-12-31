package fleet

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/protocol"
)

func longCommand(run string) DispatchRunCommand {
	cmd := testCommand(run)
	cmd.Agent.Runtime.LongRunning = true
	return cmd
}

func quickly(t *testing.T) {
	a, b, c := lostCluster, lostPlane, followEvery
	t.Cleanup(func() { lostCluster, lostPlane, followEvery = a, b, c })
	lostPlane, followEvery = 300*time.Millisecond, 50*time.Millisecond
}

func noRun(t *testing.T, runs <-chan DispatchRunCommand, why string) {
	t.Helper()
	select {
	case cmd, ok := <-runs:
		if ok {
			t.Fatalf("%s: %+v", why, cmd)
		}
	case <-time.After(200 * time.Millisecond):
	}
}

func TestALongRunFollowsItsAgentPlane(t *testing.T) {
	quickly(t)
	f := newFleets(t, 2)
	a, b := f[0], f[1]
	id, token := a.join(t, "long")
	first, leave := context.WithCancel(t.Context())
	defer leave()
	one := a.connectUntil(first, t, id, token, "&long=1&plane=one")

	run := "run_" + randHex(6)
	cmd := longCommand(run)
	cmd.Said = func() []protocol.UserMessage { return []protocol.UserMessage{{ID: "m1", Text: "x"}} }
	var held []string
	cmd.Held = func(plane string) { held = append(held, plane) }
	events := make(chan string, 10)
	ended := make(chan error, 1)
	go func() {
		ended <- b.DispatchRun(t.Context(), id, cmd, func(ev protocol.CanonicalEvent) { events <- ev.Type })
	}()
	if got := nextRun(t, one); got.Resume || got.Earlier != nil {
		t.Errorf("%+v", got)
	}

	// Another agent plane of the cluster doesn't get it while the first is there.
	two := b.connectWith(t, id, token, "&long=1&plane=two")
	noRun(t, two, "both have the run")
	if err := b.SendMessage(t.Context(), id, run, protocol.UserMessage{ID: "m1", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if got := nextRun(t, one); got.Message == nil || got.Message.ID != "m1" {
		t.Errorf("%+v", got)
	}
	event := func(plane string) int {
		code, _, err := a.post(t, t.Context(), "/events/"+run, token, map[string]any{"type": plane}, "X-Yaaf-Event-Id", randHex(4), "X-Yaaf-Plane", plane)
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	if code := event("one"); code != http.StatusAccepted {
		t.Errorf("event: %d", code)
	}
	if code := event("two"); code != http.StatusGone {
		t.Errorf("event of the wrong one: %d", code)
	}

	// Its connection breaks for a moment: it gets the run again, and ignores that.
	leave()
	one = b.connectWith(t, id, token, "&long=1&plane=one")
	if got := nextRun(t, one); got.RunID != run || !got.Resume {
		t.Errorf("%+v", got)
	}
	b.CloseStreams()
	two = a.connectWith(t, id, token, "&long=1&plane=two")
	if got := nextRun(t, two); !got.Resume || len(got.Earlier) != 1 {
		t.Errorf("%+v", got)
	}
	if code := event("one"); code != http.StatusGone {
		t.Errorf("event of the one that lost the run: %d", code)
	}
	if code := event("two"); code != http.StatusAccepted {
		t.Errorf("event: %d", code)
	}
	if code, _, _ := a.post(t, t.Context(), "/done/"+run, token, map[string]any{}, "X-Yaaf-Plane", "two"); code != http.StatusOK {
		t.Errorf("done: %d", code)
	}
	if err := <-ended; err != nil || strings.Join(held, " ") != "one one two" {
		t.Errorf("%v, held by %v", err, held)
	}
}

func TestALongRunIsGivenToAnotherInstance(t *testing.T) {
	quickly(t)
	lostCluster = 400 * time.Millisecond
	f := newFleets(t, 2)
	a, b := f[0], f[1]
	pending := func(runID, clusterID string) bool { return true }
	a.RunPending, b.RunPending = pending, pending
	id, token := a.join(t, "moving")
	runs := b.connectWith(t, id, token, "&long=1&plane=one")
	run := "run_" + randHex(6)
	ctx, cancel := context.WithCancelCause(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- a.DispatchRun(ctx, id, longCommand(run), func(protocol.CanonicalEvent) {}) }()
	nextRun(t, runs)
	asked := make(chan int, 1)
	go func() {
		code, _, _ := b.post(t, t.Context(), "/broker/approval/request", token, map[string]any{"runId": run, "callId": "c", "toolName": "t"})
		asked <- code
	}()
	for a.approvals.asked.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel(ErrRunMoved)
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	if code := <-asked; code != http.StatusServiceUnavailable {
		t.Errorf("the approval's request must be repeated, not answered: %d", code)
	}
	if code, _, _ := b.post(t, t.Context(), "/events/"+run, token, map[string]any{"type": "x"}); code != http.StatusServiceUnavailable {
		t.Errorf("event meanwhile: %d", code)
	}
	noRun(t, runs, "the cluster was told to stop")

	// The next instance doesn't need the cluster to be there.
	b.CloseStreams()
	cmd := longCommand(run)
	cmd.Resume, cmd.Plane = true, "one"
	if err := a.DispatchRun(t.Context(), id, cmd, nil); err == nil || !strings.Contains(err.Error(), "has not been connected") {
		t.Error(err)
	}
}

func TestOldAgentPlaneGetsNoLongRuns(t *testing.T) {
	f := newFleets(t, 1)
	id, token := f[0].join(t, "old-long")
	old := f[0].connect(t, id, token)
	if err := f[0].DispatchRun(t.Context(), id, longCommand("run_x"), nil); err == nil || !strings.Contains(err.Error(), "upgrade it") {
		t.Error(err)
	}
	noRun(t, old, "it got the run")
}

// An instance that has just started doesn't know the cluster yet.
func TestNewInstanceKnowsAClusterByItsToken(t *testing.T) {
	st := newMemTokenStore()
	first := NewManager("", nil, nil, nil)
	if err := first.AttachTokenStore(st); err != nil {
		t.Fatal(err)
	}
	c, _, tok, err := first.DeployCluster(DeployClusterRequest{Name: "east", Target: TargetKubernetes}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ask := func(m *Manager, token, cluster string) int {
		r := tokenRequest(token)
		r.Header.Set("X-Yaaf-Cluster", cluster)
		w := httptest.NewRecorder()
		m.HandleRunEvent(w, r, "run_1")
		return w.Code
	}
	fresh := func() *Manager {
		m := NewManager("", nil, nil, nil)
		if err := m.AttachTokenStore(st); err != nil {
			t.Fatal(err)
		}
		m.RunPending = func(string, string) bool { return true }
		return m
	}
	if code := ask(fresh(), tok, c.ID); code != http.StatusServiceUnavailable {
		t.Errorf("a known cluster: %d", code)
	}
	if code := ask(fresh(), "guess", c.ID); code != http.StatusUnauthorized {
		t.Errorf("a wrong token: %d", code)
	}
	m := fresh()
	st.fail(true, false)
	if code := ask(m, tok, c.ID); code != http.StatusServiceUnavailable {
		t.Errorf("while the store is away: %d", code)
	}
}

// The instance was paused, and another took the run over meanwhile.
func TestALostRunsEndIsNotTaken(t *testing.T) {
	quickly(t)
	defer func(d time.Duration) { repeatEvery = d }(repeatEvery)
	repeatEvery = 100 * time.Millisecond
	f := newFleets(t, 1)[0]
	f.RunPending = func(string, string) bool { return true }
	id, token := f.join(t, "paused")
	runs := f.connectWith(t, id, token, "&long=1&plane=one")
	run := "run_" + randHex(6)
	cmd := longCommand(run)
	var owned atomic.Bool
	cmd.Owns = owned.Load
	ended := make(chan error, 1)
	go func() { ended <- f.DispatchRun(t.Context(), id, cmd, func(protocol.CanonicalEvent) {}) }()
	nextRun(t, runs)
	for _, path := range []string{"/events/", "/done/"} {
		if code, _, _ := f.post(t, t.Context(), path+run, token, map[string]any{}, "X-Yaaf-Plane", "one"); code != http.StatusServiceUnavailable {
			t.Errorf("%s %d", path, code)
		}
	}
	if got := nextRun(t, runs); got.RunID != run || !got.Resume {
		t.Errorf("not sent again: %+v", got)
	}
	owned.Store(true)
	if code, _, _ := f.post(t, t.Context(), "/done/"+run, token, map[string]any{}, "X-Yaaf-Plane", "one"); code != http.StatusOK {
		t.Errorf("done: %d", code)
	}
	if err := <-ended; err != nil {
		t.Error(err)
	}
}

func TestARunGoesOnOnADrainingCluster(t *testing.T) {
	quickly(t)
	f := newFleets(t, 1)[0]
	id, token := f.join(t, "draining")
	runs := f.connectWith(t, id, token, "&long=1&plane=one")
	if _, err := f.SetDraining(id, true); err != nil {
		t.Fatal(err)
	}
	cmd := longCommand("run_" + randHex(6))
	if err := f.DispatchRun(t.Context(), id, cmd, nil); err == nil || !strings.Contains(err.Error(), "draining") {
		t.Errorf("a new run: %v", err)
	}
	cmd.Resume, cmd.Plane = true, "one"
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- f.DispatchRun(ctx, id, cmd, nil) }()
	if got := nextRun(t, runs); got.RunID != cmd.RunID {
		t.Errorf("%+v", got)
	}
	cancel()
	<-ended
}

// Between two instances, the agent's memory calls are to be repeated, not refused.
func TestMemoryOfARunBetweenInstances(t *testing.T) {
	f := newFleets(t, 1)[0]
	id, token := f.join(t, "between")
	f.PendingRuns = func(cluster string) ([]PendingRun, error) {
		return []PendingRun{{ClusterID: cluster, EndUserID: "alice", ThreadID: "thr_1", AgentID: "agt_1"}}, nil
	}
	for user, want := range map[string]int{"alice": http.StatusServiceUnavailable, "bob": http.StatusForbidden} {
		for path, body := range map[string]any{
			"/broker/memory/search": map[string]any{"scope": "user:" + user},
			"/broker/auth/token":    map[string]any{"endUserId": user, "provider": "p"},
		} {
			if code, _, _ := f.post(t, t.Context(), path, token, body, "X-Yaaf-Cluster", id); code != want {
				t.Errorf("%s for %s: %d", path, user, code)
			}
		}
	}
}

// The agent plane was rolled back while the control plane was away.
func TestARunDoesNotWaitForeverForAnOldAgentPlane(t *testing.T) {
	quickly(t)
	lostCluster = 300 * time.Millisecond
	f := newFleets(t, 1)[0]
	id, token := f.join(t, "rolled-back")
	f.connectWith(t, id, token, "")
	cmd := longCommand("run_" + randHex(6))
	cmd.Resume, cmd.Plane = true, "one"
	if err := f.DispatchRun(t.Context(), id, cmd, nil); err == nil || !strings.Contains(err.Error(), "upgrade it") {
		t.Error(err)
	}
}

// awayState can't list anything for a while.
type awayState struct {
	StateStore
	away atomic.Bool
}

func (s *awayState) ListState(kind string) (map[string][]byte, error) {
	if s.away.Load() {
		return nil, errors.New("the database is away")
	}
	return s.StateStore.ListState(kind)
}

func TestARunGoesOnWhenTheDatabaseIsBack(t *testing.T) {
	quickly(t)
	f := newFleets(t, 2)
	id, token := f[0].join(t, "away")
	runs := f[0].connectWith(t, id, token, "&long=1&plane=one")
	next := f[1]
	st := &awayState{StateStore: next.state}
	st.away.Store(true)
	next.AttachState(st)
	cmd := longCommand("run_" + randHex(6))
	cmd.Resume, cmd.Plane = true, "one"
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- next.DispatchRun(ctx, id, cmd, nil) }()
	noRun(t, runs, "the cluster isn't known yet")
	st.away.Store(false)
	if got := nextRun(t, runs); got.RunID != cmd.RunID {
		t.Errorf("%+v", got)
	}
	cancel()
	<-ended
}

func TestTheSharedSecretNeedsNoTokenStore(t *testing.T) {
	st := newMemTokenStore()
	m := NewManager("", nil, nil, nil)
	if err := m.AttachTokenStore(st); err != nil {
		t.Fatal(err)
	}
	m.SetClusterSecret("shared")
	st.fail(true, false)
	r := tokenRequest("shared")
	r.Header.Set("X-Yaaf-Cluster", "east")
	if id, ok, err := m.clusterIdentityErr(r); id != anyCluster || !ok || err != nil {
		t.Errorf("%q %v %v", id, ok, err)
	}
}

// A caller that waits for less time than a cluster may take to come back learns that its
// message can't have arrived.
func TestAMessageToAClusterThatIsAwayDidNotArrive(t *testing.T) {
	f := newFleets(t, 2)
	a, b := f[0], f[1]
	id, token := a.join(t, "prod")
	conn, leave := context.WithCancel(t.Context())
	runs := a.connectUntil(conn, t, id, token, "&long=1&plane=one")
	cmd := longCommand("run_" + randHex(6))
	go func() { _ = b.DispatchRun(t.Context(), id, cmd, nil) }()
	nextRun(t, runs)
	leave()
	for range runs { // until it is gone
	}
	for i := 0; len(b.connections(t.Context(), id)) > 0; i++ { // also for the servers
		if i > 500 {
			t.Fatal("the cluster is still connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := b.SendMessage(ctx, id, cmd.RunID, protocol.UserMessage{ID: "m1", Text: "x"})
	if !errors.Is(err, ErrNotConnected) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
