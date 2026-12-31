package e2e_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/fleetclient"
	"github.com/kimayatech/yaaf/spec"
)

// childProcesses counts the processes this test started that are still alive.
func childProcesses(t *testing.T) int {
	t.Helper()
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	n, me := 0, strconv.Itoa(os.Getpid())
	for _, path := range stats {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		// "pid (name) state ppid ...": the name may hold spaces and brackets.
		rest := string(raw[strings.LastIndex(string(raw), ")")+1:])
		if f := strings.Fields(rest); len(f) > 1 && f[1] == me && f[0] != "Z" {
			n++
		}
	}
	return n
}

// nextEvent waits for an event of a run.
func nextEvent(t *testing.T, ch <-chan protocol.CanonicalEvent, runID string, types ...string) protocol.CanonicalEvent {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case <-timeout:
			t.Fatalf("no %v event for run %s", types, runID)
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("the stream closed before %v of run %s", types, runID)
			}
			if ev.RunID != runID {
				continue
			}
			for _, typ := range types {
				if ev.Type == typ {
					return ev
				}
			}
			if ev.Type == protocol.EventRunFailed || ev.Type == protocol.EventRunCompleted || ev.Type == protocol.EventRunCancelled {
				t.Fatalf("run %s ended with %s %v while waiting for %v", runID, ev.Type, ev.Payload, types)
			}
		}
	}
}

// Stops a run on each worker that streams from a model: the worker process ends, the text
// written so far stays, subscribers are told, and the thread takes the next message.
func TestE2E_StopARun(t *testing.T) {
	env := setupTestEnv(t)

	var mu sync.Mutex
	var deliveries []map[string]any
	hooks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		deliveries = append(deliveries, body)
		mu.Unlock()
	}))
	defer hooks.Close()
	env.postJSON("/v1/webhooks", map[string]any{"url": hooks.URL, "events": []string{"run.cancelled", "run.completed", "run.failed"}}, http.StatusCreated)

	for _, rt := range []spec.RuntimeSpec{
		{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		{Harness: spec.HarnessPi, Model: "pi-model"},
	} {
		t.Run(rt.Harness, func(t *testing.T) {
			agent := env.postJSON("/v1/agents", spec.AgentSpec{
				Metadata:     spec.AgentMetadata{Name: "stop-" + rt.Harness},
				Instructions: spec.InstructionsSpec{System: "You are a test agent."},
				Runtime:      rt,
			}, http.StatusCreated)["id"].(string)
			token := env.postJSON("/v1/auth/end-user-token", map[string]any{"endUserId": "alice", "agentIds": []string{agent}, "environment": "dev"}, http.StatusOK)["token"].(string)
			thread := env.postJSON("/v1/threads", map[string]any{"agentId": agent, "endUserId": "alice"}, http.StatusCreated)["id"].(string)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			events := env.openSSE(ctx, thread, 0)
			before := childProcesses(t)

			run := env.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": "Take your time with this one"}, http.StatusAccepted)["runId"].(string)
			nextEvent(t, events, run, protocol.EventMessageDelta)
			if runtime.GOOS == "linux" && childProcesses(t) <= before {
				t.Fatal("no worker process is running")
			}

			// The thread's own user stops it, with their token.
			req, _ := http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/runs/"+run+"/cancel", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			began := time.Now()
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var stopped map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&stopped)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || stopped["status"] != "cancelled" {
				t.Fatalf("stop: %d %v", resp.StatusCode, stopped)
			}
			if took := time.Since(began); took > 5*time.Second {
				t.Fatalf("stopping took %s", took)
			}
			partial, _ := stopped["finalText"].(string)
			if partial == "" || strings.Contains(partial, "this one") {
				t.Fatalf("finalText %q: want the first half of the answer only", partial)
			}
			if ev := nextEvent(t, events, run, protocol.EventRunCancelled); ev.Payload["finalText"] != partial {
				t.Fatalf("run.cancelled says %v, the run says %q", ev.Payload, partial)
			}
			if runtime.GOOS == "linux" {
				for deadline := time.Now().Add(5 * time.Second); childProcesses(t) > before; time.Sleep(20 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("the worker is still running: %d processes, %d before the run", childProcesses(t), before)
					}
				}
			}
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				mu.Lock()
				var got map[string]any
				for _, d := range deliveries {
					if data, _ := d["data"].(map[string]any); data["runId"] == run {
						got = d
					}
				}
				mu.Unlock()
				if got != nil {
					if got["type"] != "run.cancelled" || got["data"].(map[string]any)["finalText"] != partial {
						t.Fatalf("webhook: %v", got)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no webhook for the stopped run")
				}
			}

			// The thread goes on, and the agent sees what it had said.
			next := env.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": "And now a short answer"}, http.StatusAccepted)["runId"].(string)
			done := nextEvent(t, events, next, protocol.EventRunCompleted)
			if text, _ := done.Payload["finalText"].(string); !strings.Contains(text, "Acknowledged: And now a short answer") {
				t.Fatalf("the message after a stop got %q", text)
			}
			all, err := env.store.ThreadMessages(thread)
			if err != nil {
				t.Fatal(err)
			}
			msgs := all[thread]
			var roles []string
			for _, m := range msgs {
				roles = append(roles, m.Role)
			}
			if strings.Join(roles, ",") != "user,assistant,user,assistant" || msgs[1].Content != partial {
				t.Fatalf("the thread's messages: %+v", msgs)
			}
		})
	}
}

// A run that reaches its time limit says which limit, not "signal: killed".
func TestE2E_TimeLimitIsNamed(t *testing.T) {
	env := setupTestEnv(t)
	agent := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "slow"},
		Instructions: spec.InstructionsSpec{System: "You are a test agent."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		Policies:     spec.PoliciesSpec{Budgets: spec.BudgetPolicy{SandboxTimeoutSec: 3}},
	}, http.StatusCreated)["id"].(string)
	thread := env.postJSON("/v1/threads", map[string]any{"agentId": agent, "endUserId": "alice"}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := env.openSSE(ctx, thread, 0)
	run := env.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": "Take your time with this one"}, http.StatusAccepted)["runId"].(string)
	for ev := range events {
		if ev.RunID != run || (ev.Type != protocol.EventRunFailed && ev.Type != protocol.EventRunCompleted) {
			continue
		}
		msg, _ := ev.Payload["error"].(string)
		if ev.Type != protocol.EventRunFailed || !strings.Contains(msg, "time limit of 3 seconds") || !strings.Contains(msg, "sandboxTimeoutSec") {
			t.Fatalf("%s %v, want a failure that names the limit", ev.Type, ev.Payload)
		}
		return
	}
	t.Fatal("the stream closed before the run ended")
}

// On a cluster that connected to the control plane, the agent plane is told to end the
// run, so its worker stops while the model is still silent.
func TestE2E_StopARunOnAConnectedCluster(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	sims := simulators.Start()
	defer sims.Close()
	st, err := store.New(tempDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("stop-vault-secret", "")
	srv := server.New(st, v, broker.New(), nil, "stop-jwt")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	})
	cpSrv := httptest.NewServer(srv.Handler())
	defer cpSrv.Close()
	v.SetPublicBaseURL(cpSrv.URL)

	plane, err := fleetclient.New(fleetclient.Config{
		ControlPlaneURL: cpSrv.URL,
		ClusterID:       "own-cluster",
		ClusterName:     "Own cluster",
		DataDir:         tempDataDir(t),
		RepoRoot:        repoRoot,
		DriverMode:      "process",
		ProviderEnv:     map[string]string{"GOOGLE_ADK_BASE_URL": sims.GoogleADKBaseURL(), "GEMINI_API_KEY": "sim-gemini-key"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer plane.Close(context.Background())
	planeCtx, stopPlane := context.WithCancel(context.Background())
	defer stopPlane()
	ready := make(chan struct{})
	go func() { _ = plane.Run(planeCtx, ready) }()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("the agent plane did not connect")
	}

	env := &testEnv{t: t, sims: sims, cpSrv: cpSrv, server: srv, vault: v, store: st}
	agent := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "stop-own-cluster"},
		Instructions: spec.InstructionsSpec{System: "You are a test agent."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessGoogleADK, Model: "gemini-2.5-flash", ClusterID: "own-cluster"},
	}, http.StatusCreated)["id"].(string)
	thread := env.postJSON("/v1/threads", map[string]any{"agentId": agent, "endUserId": "alice"}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := env.openSSE(ctx, thread, 0)
	before := childProcesses(t)

	run := env.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": "Take your time with this one"}, http.StatusAccepted)["runId"].(string)
	nextEvent(t, events, run, protocol.EventMessageDelta)
	stopped := env.postJSON("/v1/runs/"+run+"/cancel", nil, http.StatusOK)
	partial, _ := stopped["finalText"].(string)
	if stopped["status"] != "cancelled" || partial == "" {
		t.Fatalf("stop: %v", stopped)
	}
	nextEvent(t, events, run, protocol.EventRunCancelled)
	if runtime.GOOS == "linux" {
		// The model says nothing more for a minute, so only the message from the control
		// plane can end the worker this soon.
		for deadline := time.Now().Add(5 * time.Second); childProcesses(t) > before; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the worker on the cluster is still running: %d processes, %d before the run", childProcesses(t), before)
			}
		}
	}

	next := env.postJSON("/v1/threads/"+thread+"/messages", map[string]any{"content": "And now a short answer"}, http.StatusAccepted)["runId"].(string)
	done := nextEvent(t, events, next, protocol.EventRunCompleted)
	if text, _ := done.Payload["finalText"].(string); !strings.Contains(text, "Acknowledged: And now a short answer") {
		t.Fatalf("the message after a stop got %q", text)
	}
}
