package e2e_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/spec"
)

// setupKeylessEnv is a fresh install: no provider keys anywhere.
func setupKeylessEnv(t *testing.T) *testEnv {
	t.Helper()
	for _, k := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "PI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY"} {
		t.Setenv(k, "")
	}
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	st, err := store.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("test-master-vault-secret", "")
	br := broker.New()
	dp, err := dataplane.New(dataplane.Config{
		DataDir:        dataDir,
		RepoRoot:       repoRoot,
		DriverMode:     "process",
		ProviderEnv:    map[string]string{},
		MemoryStore:    st,
		AuthBroker:     v,
		ApprovalBroker: br,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(st, v, br, dp, "test-jwt-secret")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	})
	cpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		cpSrv.Close()
		_ = dp.Close(context.Background())
	})
	return &testEnv{t: t, cpSrv: cpSrv, server: srv, dp: dp, vault: v, store: st, dataDir: dataDir}
}

// collectRun returns a run's events up to run.completed or run.failed.
func collectRun(t *testing.T, ch <-chan protocol.CanonicalEvent, runID string) []protocol.CanonicalEvent {
	t.Helper()
	timeout := time.After(30 * time.Second)
	var out []protocol.CanonicalEvent
	for {
		select {
		case <-timeout:
			t.Fatalf("timed out waiting for run %s; got %d events", runID, len(out))
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("stream closed before run %s ended", runID)
			}
			if ev.RunID != runID {
				continue
			}
			out = append(out, ev)
			if ev.Type == protocol.EventRunCompleted || ev.Type == protocol.EventRunFailed {
				// A second run.failed would arrive right after the first; give it a moment.
				deadline := time.After(300 * time.Millisecond)
				for {
					select {
					case ev2, ok := <-ch:
						if ok && ev2.RunID == runID {
							out = append(out, ev2)
						}
					case <-deadline:
						return out
					}
				}
			}
		}
	}
}

func TestE2E_FirstRunWithoutKeys(t *testing.T) {
	env := setupKeylessEnv(t)

	// The catalog says which harnesses can run right now.
	resp, err := http.Get(env.cpSrv.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	var cat struct {
		Harnesses []struct {
			Harness      string   `json:"harness"`
			Ready        bool     `json:"ready"`
			Keyless      bool     `json:"keyless"`
			DefaultModel string   `json:"defaultModel"`
			Models       []string `json:"models"`
		} `json:"harnesses"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&cat); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	ready := map[string]bool{}
	for _, h := range cat.Harnesses {
		ready[h.Harness] = h.Ready
		if len(h.Models) == 0 || h.DefaultModel == "" {
			t.Errorf("%s has no models or default", h.Harness)
		}
	}
	if ready[spec.HarnessClaudeAgentSDK] || ready[spec.HarnessOpenAIAgents] {
		t.Fatalf("keyless install reports a keyed harness ready: %v", ready)
	}
	if !ready[spec.HarnessDemo] {
		t.Fatalf("demo harness should always be ready: %v", ready)
	}

	created := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "hello-bot"},
		Instructions: spec.InstructionsSpec{System: "You are helpful."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-5-5"},
	}, http.StatusCreated)
	agentID := created["id"].(string)
	if envs, _ := created["environments"].(map[string]any); envs["prod"] != nil {
		t.Fatalf("new agent must not be deployed to prod: %v", envs)
	}

	thr := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "alice"}, http.StatusCreated)
	threadID := thr["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)

	// 1. Claude with no key fails fast, once, with a message that says what to do.
	run1 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": "Hello?"}, http.StatusAccepted)
	evs := collectRun(t, stream, run1["runId"].(string))
	var failures []protocol.CanonicalEvent
	for _, ev := range evs {
		if ev.Type == protocol.EventRunFailed {
			failures = append(failures, ev)
		}
	}
	if len(failures) != 1 {
		t.Fatalf("want exactly one run.failed, got %d: %+v", len(failures), evs)
	}
	msg, _ := failures[0].Payload["error"].(string)
	if !strings.Contains(msg, "no API key is configured for Anthropic") || !strings.Contains(msg, "Model providers") {
		t.Fatalf("failure should name the provider and the fix, got %q", msg)
	}

	// 2. The same thread works on the demo harness.
	b := map[string]any{
		"metadata":     map[string]any{"name": "hello-bot"},
		"instructions": map[string]any{"system": "You are helpful."},
		"runtime":      map[string]any{"harness": spec.HarnessDemo, "model": "demo"},
	}
	env.putJSON("/v1/agents/"+agentID, b, http.StatusOK)
	run2 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": "Hello again"}, http.StatusAccepted)
	evs = collectRun(t, stream, run2["runId"].(string))
	assertHasEvent(t, evs, protocol.EventMessageDelta)
	assertHasEvent(t, evs, protocol.EventToolCallStarted)
	assertHasEvent(t, evs, protocol.EventRunCompleted)
	if final := finalTextOf(evs); !strings.Contains(final, "demo harness") || !strings.Contains(final, "Hello again") {
		t.Fatalf("unexpected demo reply: %q", final)
	}
}

// Models a provider serves are offered next to the suggested ones, so a new model needs no
// new yaaf. Its name comes from the provider's own list, read with the workspace's key.
func TestE2E_CatalogListsWhatProvidersServe(t *testing.T) {
	list := func(env *testEnv) map[string][]string {
		var cat struct{ Harnesses []server.HarnessCatalogEntry }
		getJSON(t, env.cpSrv.URL+"/v1/models", &cat)
		out := map[string][]string{}
		for _, h := range cat.Harnesses {
			out[h.Harness] = h.Models
		}
		return out
	}
	// The simulators serve these, and yaaf suggests neither.
	const claude, openai = "claude-opus-4-6", "o3-mini"
	google := simulators.Start()
	defer google.Close()
	got := list(setupTestEnvWith(t, map[string]string{"GOOGLE_ADK_BASE_URL": google.GoogleADKBaseURL(), "GEMINI_API_KEY": "sim-gemini-key"}))
	if !slices.Contains(got[spec.HarnessClaudeAgentSDK], claude) || !slices.Contains(got[spec.HarnessOpenAIAgents], openai) {
		t.Errorf("the catalog lacks models the providers serve: %v", got)
	}
	// Both Google harnesses use the same key.
	for _, h := range []string{spec.HarnessAntigravitySDK, spec.HarnessGoogleADK} {
		if !slices.Contains(got[h], "gemini-2.5-pro") {
			t.Errorf("%s lacks a model Google serves: %v", h, got[h])
		}
	}
	if first := got[spec.HarnessClaudeAgentSDK][0]; first == claude {
		t.Errorf("suggested models come first, not %s", first)
	}
	// Without a key there is nobody to ask.
	if got = list(setupKeylessEnv(t)); slices.Contains(got[spec.HarnessClaudeAgentSDK], claude) {
		t.Errorf("models appeared without a key: %v", got)
	}
}
