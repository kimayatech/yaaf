package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/fleet"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// connectCluster opens a BYOC stream for clusterID and returns the dispatched
// run commands.
func connectCluster(t *testing.T, e *testEnv, clusterID string, query ...string) <-chan fleet.DispatchRunCommand {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.ts.URL+"/v1/fleet/clusters/"+clusterID+"/stream?"+strings.Join(query, "&"), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	cmds := make(chan fleet.DispatchRunCommand, 4)
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		dispatch := false
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "event: dispatch_run":
				dispatch = true
			case dispatch && strings.HasPrefix(line, "data: "):
				var c fleet.DispatchRunCommand
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &c) == nil {
					cmds <- c
				}
				dispatch = false
			}
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, ok := e.srv.Fleet.GetCluster(clusterID); ok && c.Status == "online" {
			return cmds
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("cluster did not come online")
	return nil
}

func postFleet(t *testing.T, e *testEnv, path string, body any) int {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(e.ts.URL+path, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// A run's cost counts cached tokens at their own price.
func TestRunCostCountsCachedTokens(t *testing.T) {
	e := newTestEnvWithRuns(t)
	cmds := connectCluster(t, e, "east")
	sp := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_cost", Name: "cost"},
		Instructions: spec.InstructionsSpec{System: "hi"},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-opus-5-6", ClusterID: "east"},
	}
	if _, err := e.srv.Store.CreateAgent(sp); err != nil {
		t.Fatal(err)
	}
	sp.Metadata.Version = 1
	tr, err := e.srv.Store.CreateThread("agt_cost", "u1")
	if err != nil {
		t.Fatal(err)
	}
	run := e.srv.launchRun(tr.ID, sp, "", "hello", "")
	var cmd fleet.DispatchRunCommand
	select {
	case cmd = <-cmds:
	case <-time.After(5 * time.Second):
		t.Fatal("no run was dispatched")
	}
	for _, ev := range []protocol.CanonicalEvent{
		{Type: protocol.EventUsageMetrics, Payload: map[string]any{"inputTokens": 1_000_000, "cacheReadTokens": 800_000, "cacheWriteTokens": 100_000, "outputTokens": 50_000}},
		{Type: protocol.EventRunCompleted, Payload: map[string]any{"finalText": "hi"}},
	} {
		if code := postFleet(t, e, "/v1/fleet/runs/"+cmd.RunID+"/events", ev); code != http.StatusAccepted {
			t.Fatalf("post %s: %d", ev.Type, code)
		}
	}
	if code := postFleet(t, e, "/v1/fleet/runs/"+cmd.RunID+"/done", map[string]any{}); code != http.StatusOK {
		t.Fatalf("post done: %d", code)
	}
	// $4 in, $0.20 from the cache, $5 into it, $20 out, for a million tokens each.
	const want = 0.4 + 0.16 + 0.5 + 1.0
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec, _ := e.srv.getRun(run.ID)
		if rec.Status == "completed" {
			if math.Abs(rec.CostUSD-want) > 1e-9 {
				t.Fatalf("the run cost %v, want %v", rec.CostUSD, want)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run did not complete: %+v", rec)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if spent := e.srv.Governance.CostSince(defaultTenant, monthStart(time.Now())); math.Abs(spent-want) > 1e-9 {
		t.Fatalf("the budget counts %v, want %v", spent, want)
	}
}

func TestBYOCEmptyRunFailedFailsRunAndLateEventsDropped(t *testing.T) {
	e := newTestEnvWithRuns(t)
	cmds := connectCluster(t, e, "east")
	sp := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{ID: "agt_byoc", Name: "byoc"},
		Instructions: spec.InstructionsSpec{System: "hi"},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo", ClusterID: "east"},
	}
	if _, err := e.srv.Store.CreateAgent(sp); err != nil {
		t.Fatal(err)
	}
	sp.Metadata.Version = 1
	tr, err := e.srv.Store.CreateThread("agt_byoc", "u1")
	if err != nil {
		t.Fatal(err)
	}
	run := e.srv.launchRun(tr.ID, sp, "", "hello", "")
	var cmd fleet.DispatchRunCommand
	select {
	case cmd = <-cmds:
	case <-time.After(5 * time.Second):
		t.Fatal("run was not dispatched")
	}
	if cmd.RunID != run.ID {
		t.Fatalf("dispatched %s, want %s", cmd.RunID, run.ID)
	}
	if code := postFleet(t, e, "/v1/fleet/runs/"+run.ID+"/events", protocol.CanonicalEvent{Type: protocol.EventRunFailed, Payload: map[string]any{}}); code != http.StatusAccepted {
		t.Fatalf("post run.failed: %d", code)
	}
	if code := postFleet(t, e, "/v1/fleet/runs/"+run.ID+"/done", map[string]any{}); code != http.StatusOK {
		t.Fatalf("post done: %d", code)
	}
	var rec RunRecord
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec, _ = e.srv.getRun(run.ID)
		if rec.Status != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if rec.Status != "failed" || rec.Error == "" {
		t.Fatalf("run after an empty run.failed: status %q error %q, want failed", rec.Status, rec.Error)
	}
	// The run is over: its events are no longer accepted.
	postFleet(t, e, "/v1/fleet/runs/"+run.ID+"/events", protocol.CanonicalEvent{Type: protocol.EventMessageDelta, Payload: map[string]any{"delta": "late"}})
	events := e.srv.Store.ListRunEvents(tr.ID, run.ID)
	if last := events[len(events)-1]; last.Type != protocol.EventRunFailed {
		t.Fatalf("last event is %s, want run.failed (events: %+v)", last.Type, events)
	}
	for _, ev := range events {
		if ev.Type == protocol.EventMessageDelta {
			t.Fatalf("late event was recorded: %+v", ev)
		}
	}
}
