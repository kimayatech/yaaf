package fleet

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// slowApprovals answers an approval when told to.
type slowApprovals struct {
	asked  atomic.Int32
	answer chan bool
}

func (a *slowApprovals) RequestApproval(ctx context.Context, _, _, _ string, _ map[string]any) (bool, string, error) {
	a.asked.Add(1)
	select {
	case ok := <-a.answer:
		return ok, "said so", nil
	case <-ctx.Done():
		return false, "", ctx.Err()
	}
}

type fleetInstance struct {
	*Manager
	*httptest.Server
	approvals *slowApprovals
}

// newFleets returns the fleets of n instances that share a store and Redis.
func newFleets(t *testing.T, n int) []*fleetInstance {
	t.Helper()
	addr := os.Getenv("YAAF_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("set YAAF_TEST_REDIS_ADDR")
	}
	tokens, state := vault.New("k", ""), enterprise.NewMemoryPersistence()
	defer func(ttl time.Duration) { t.Cleanup(func() { clusterSyncTTL = ttl }) }(clusterSyncTTL)
	clusterSyncTTL = 0
	var out []*fleetInstance
	for range n {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		br := broker.New()
		if _, err := br.AttachRedis(ctx, addr); err != nil {
			t.Fatal(err)
		}
		appr := &slowApprovals{answer: make(chan bool)}
		m := NewManager("", nil, nil, appr)
		if err := m.AttachTokenStore(tokens); err != nil {
			t.Fatal(err)
		}
		m.AttachState(state)
		m.AttachPeers(br.Peers())
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			switch parts[0] {
			case "stream":
				m.HandleClusterStream(w, r, parts[1])
			case "events":
				m.HandleRunEvent(w, r, parts[1])
			case "done":
				m.HandleRunDone(w, r, parts[1])
			default:
				m.HandleBroker(w, r, strings.Join(parts[1:], "/"))
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(m.CloseStreams)
		out = append(out, &fleetInstance{m, srv, appr})
	}
	return out
}

func (f *fleetInstance) post(t *testing.T, ctx context.Context, path, token string, body any, header ...string) (int, string, error) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, f.URL+path, bytes.NewReader(b))
	req.Header.Set("X-Yaaf-Cluster-Token", token)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw), nil
}

// connect opens a cluster's stream and returns the runs that arrive on it.
func (f *fleetInstance) connect(t *testing.T, id, token string) <-chan DispatchRunCommand {
	t.Helper()
	return f.connectWith(t, id, token, "&accounts=1")
}

func (f *fleetInstance) connectWith(t *testing.T, id, token, query string) <-chan DispatchRunCommand {
	t.Helper()
	return f.connectUntil(context.Background(), t, id, token, query)
}

func (f *fleetInstance) connectUntil(ctx context.Context, t *testing.T, id, token, query string) <-chan DispatchRunCommand {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.URL+"/stream/"+id+"?name="+id+query, nil)
	req.Header.Set("X-Yaaf-Cluster-Token", token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("connect: %d", resp.StatusCode)
	}
	t.Cleanup(func() { resp.Body.Close() })
	runs := make(chan DispatchRunCommand, 10)
	sc := bufio.NewScanner(resp.Body)
	sc.Scan() // "event: connected"
	go func() {
		defer close(runs)
		for sc.Scan() {
			// A cancel_run event is not a run. One can still arrive for a run of an earlier
			// test, which ended it by ending its context.
			var cmd DispatchRunCommand
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok && json.Unmarshal([]byte(data), &cmd) == nil && cmd.RunID != "" && !cmd.Cancel {
				runs <- cmd
			}
		}
	}()
	return runs
}

func (f *fleetInstance) join(t *testing.T, name string) (id, token string) {
	t.Helper()
	c, _, token, err := f.DeployCluster(DeployClusterRequest{Name: name, Target: TargetKubernetes, Mode: DeployModeGuided, ControlPlaneURL: "https://cp.example.com"}, "me", nil)
	if err != nil {
		t.Fatal(err)
	}
	return c.ID, token
}

func testCommand(id string) DispatchRunCommand {
	return DispatchRunCommand{RunID: id, ThreadID: "thr_1", EndUserID: "alice", Agent: spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "agt_1"}, Runtime: spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK},
	}}
}

func nextRun(t *testing.T, runs <-chan DispatchRunCommand) DispatchRunCommand {
	t.Helper()
	select {
	case cmd, ok := <-runs:
		if ok {
			return cmd
		}
		t.Fatal("the stream ended")
	case <-time.After(10 * time.Second):
		t.Fatal("no run arrived")
	}
	return DispatchRunCommand{}
}

func TestAnyInstanceRunsOnAConnectedCluster(t *testing.T) {
	f := newFleets(t, 3)
	a, b, c := f[0], f[1], f[2]
	id, token := c.join(t, "prod")
	_, otherToken := c.join(t, "other")
	runs := a.connect(t, id, token)
	ctx := t.Context()

	for i, in := range f {
		if info, ok := in.GetCluster(id); !ok || info.Status != "online" {
			t.Fatalf("instance %d sees %+v", i, info)
		}
	}

	run := "run_" + randHex(6)
	events := make(chan string, 10)
	ended := make(chan error, 1)
	go func() {
		ended <- b.DispatchRun(ctx, id, testCommand(run), func(ev protocol.CanonicalEvent) { events <- ev.Type })
	}()
	if cmd := nextRun(t, runs); cmd.RunID != run || cmd.EndUserID != "alice" {
		t.Fatalf("dispatched %+v", cmd)
	}

	// The agent plane's requests reach an instance that has neither the run nor the stream.
	for range 2 { // the second is a repetition
		if code, body, err := c.post(t, ctx, "/events/"+run, token, map[string]any{"type": "x"}, "X-Yaaf-Event-Id", "1"); code != http.StatusAccepted {
			t.Fatalf("event: %d %s %v", code, body, err)
		}
	}
	if code, _, _ := c.post(t, ctx, "/events/"+run, token, map[string]any{"type": "y"}, "X-Yaaf-Event-Id", "2"); code != http.StatusAccepted {
		t.Fatalf("event: %d", code)
	}
	if x, y := <-events, <-events; x != "x" || y != "y" {
		t.Fatalf("events: %s, %s", x, y)
	}
	if code, _, _ := c.post(t, ctx, "/events/"+run, otherToken, map[string]any{"type": "z"}); code != http.StatusGone {
		t.Fatalf("another cluster's event: %d", code)
	}
	if code, _, _ := c.post(t, ctx, "/events/"+run, "guess", map[string]any{"type": "z"}); code != http.StatusUnauthorized {
		t.Fatalf("event without a token: %d", code)
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Yaaf-Cluster-Token", token)
	if !c.callerServesScope(r, "user:alice") || c.callerServesScope(r, "user:bob") {
		t.Fatal("scopes don't follow the run")
	}

	// An approval outlives the request that waits for it.
	ask := map[string]any{"runId": run, "callId": "call_1", "toolName": "t"}
	short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	if _, _, err := c.post(t, short, "/broker/approval/request", token, ask); err == nil {
		t.Fatal("answered before the decision")
	}
	cancel()
	type reply struct {
		code int
		body string
	}
	replies := make(chan reply, 1)
	go func() {
		code, body, _ := a.post(t, ctx, "/broker/approval/request", token, ask)
		replies <- reply{code, body}
	}()
	select {
	case b.approvals.answer <- true:
	case <-time.After(10 * time.Second):
		t.Fatal("nobody asks for the approval")
	}
	if got := <-replies; got.code != http.StatusOK || !strings.Contains(got.body, `"approved":true`) {
		t.Fatalf("approval: %+v", got)
	}
	if n := b.approvals.asked.Load(); n != 1 {
		t.Fatalf("the approval was asked for %d times", n)
	}

	if code, _, _ := a.post(t, ctx, "/done/"+run, token, map[string]any{"error": "worker died"}); code != http.StatusOK {
		t.Fatalf("done: %d", code)
	}
	if err := <-ended; err == nil || err.Error() != "worker died" {
		t.Fatalf("run ended with %v", err)
	}
	if code, _, _ := a.post(t, ctx, "/events/"+run, token, map[string]any{"type": "late"}); code != http.StatusGone {
		t.Fatalf("event after the end: %d", code)
	}
}

func TestRunsWaitForAClusterThatChangesInstance(t *testing.T) {
	f := newFleets(t, 2)
	a, b := f[0], f[1]
	id, token := a.join(t, "prod")
	runs := a.connect(t, id, token)
	a.CloseStreams() // as when it shuts down
	if _, ok := <-runs; ok {
		t.Fatal("a run nobody started")
	}
	req, _ := http.NewRequest(http.MethodGet, a.URL+"/stream/"+id, nil)
	req.Header.Set("X-Yaaf-Cluster-Token", token)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("connecting to an instance that shuts down: %v %v", resp, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	run := "run_" + randHex(6)
	go func() { ended <- a.DispatchRun(ctx, id, testCommand(run), nil) }()
	time.Sleep(300 * time.Millisecond)
	if cmd := nextRun(t, b.connect(t, id, token)); cmd.RunID != run {
		t.Fatalf("got %+v", cmd)
	}
	cancel()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}

	defer func(d time.Duration) { reconnectWait = d }(reconnectWait)
	reconnectWait = 0
	never, _ := a.join(t, "never-connected")
	if err := b.DispatchRun(t.Context(), never, testCommand("run_x"), nil); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Fatalf("cluster that never connected: %v", err)
	}
}

func TestClusterRecordsAreShared(t *testing.T) {
	f := newFleets(t, 2)
	a, b := f[0], f[1]
	id, token := a.join(t, "prod")
	a.connect(t, id, token)

	if info, err := b.SetDraining(id, true); err != nil || info.Status != "draining" {
		t.Fatalf("drain on b: %+v %v", info, err)
	}
	if info, _ := a.GetCluster(id); info.Status != "draining" {
		t.Fatalf("a sees %+v", info)
	}
	if err := a.DispatchRun(t.Context(), id, testCommand("run_x"), nil); err == nil || !strings.Contains(err.Error(), "draining") {
		t.Fatalf("run on a draining cluster: %v", err)
	}
	if info, err := a.SetDraining(id, false); err != nil || info.Status != "online" {
		t.Fatalf("back on a: %+v %v", info, err)
	}
	a.RegisterEmbeddedLocal("process")
	b.RegisterEmbeddedLocal("process")
	if _, err := a.SetDraining("local", true); err != nil {
		t.Fatal(err)
	}
	if info, _ := b.GetCluster("local"); !info.Draining {
		t.Fatalf("the built-in cluster on b: %+v", info)
	}

	info, _ := b.GetCluster(id)
	job, ok := b.GetDeployment(info.DeploymentID)
	if !ok || job.ClusterID != id {
		t.Fatalf("a's deployment on b: %+v %v", job, ok)
	}
	if _, _, _, err := b.DeployCluster(DeployClusterRequest{Name: "prod", ClusterID: id, Target: TargetKubernetes, Mode: DeployModeGuided, ControlPlaneURL: "https://cp.example.com"}, "me", nil); err == nil {
		t.Fatal("b deployed a second cluster with the same id")
	}

	a.changeDeployment(job.ID, func(j *DeploymentJob) { j.Status, j.CreatedAt = "running", time.Now().Add(-2*maxDeploymentAge) })
	if job, _ := b.GetDeployment(job.ID); job.Status != "failed" || job.Error == "" {
		t.Fatalf("an interrupted deployment: %+v", job)
	}

	if err := b.DeleteCluster(id); err != nil {
		t.Fatal(err)
	}
	if info, ok := a.GetCluster(id); ok {
		t.Fatalf("a still has the deleted cluster: %+v", info)
	}
}

func TestOneInstanceDeploysAVertexCluster(t *testing.T) {
	f := newFleets(t, 2)
	a, b := f[0], f[1]
	api := newFakeVertex(t)
	api.pending = true
	defer func(ttl time.Duration) { vertexSyncTTL = ttl }(vertexSyncTTL)
	vertexSyncTTL = 0
	for _, in := range f {
		in.VertexAPIBase, in.vertexPoll = api.URL, time.Millisecond
		in.WorkerProxyURL = func() string { return "https://yaaf.example.com/v1/worker-proxy" }
	}
	c, job, _, err := a.DeployCluster(vertexRequest(nil), "admin", nil)
	if err != nil {
		t.Fatal(err)
	}
	for !api.called("GET " + fakeEngine + "/operations/9") {
		time.Sleep(time.Millisecond)
	}
	waitForStatus(t, b.Manager, c.ID, "provisioning")
	b.mu.Lock()
	busy := b.vertexBusy[c.ID]
	b.mu.Unlock()
	if busy {
		t.Fatal("both instances work on the deployment")
	}
	api.set(func() { api.pending = false })
	waitForStatus(t, b.Manager, c.ID, "online")
	waitForStatus(t, a.Manager, c.ID, "online")
	if _, _, ok, err := b.VertexDriver(c.ID); !ok || err != nil {
		t.Fatalf("the engine on b: %v %v", ok, err)
	}
	for deadline := time.Now().Add(5 * time.Second); job.Status != "succeeded"; time.Sleep(5 * time.Millisecond) {
		if job, _ = b.GetDeployment(job.ID); time.Now().After(deadline) {
			t.Fatalf("the deployment on b: %+v", job)
		}
	}
	if _, err := b.SetDraining(c.ID, true); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, a.Manager, c.ID, "draining")
	if _, _, _, err := a.VertexDriver(c.ID); err == nil {
		t.Fatal("a runs agents on a cluster drained on b")
	}
}
