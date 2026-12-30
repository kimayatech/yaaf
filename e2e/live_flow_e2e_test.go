package e2e_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/models"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// These tests put a real model, on its real SDK, in the flows that the other
// tests run against simulated ones. Only the tool server is a stand-in, so that
// a test can see what reached it. They need keys: see docs/maintainers.md.

// liveTurnTimeout is longer than waitForRunCompletion's limit: a turn here is
// several model calls.
const liveTurnTimeout = 3 * time.Minute

// liveHarness is a harness with a model to run on it and the key it needs.
type liveHarness struct {
	harness, model string
	env            map[string]string
	overrides      map[string]map[string]any
}

// requireLive skips the test unless live tests are on.
func requireLive(t *testing.T) {
	t.Helper()
	if os.Getenv("YAAF_LIVE_TESTS") != "1" {
		t.Skip("skipping live test (set YAAF_LIVE_TESTS=1)")
	}
}

func requireLiveKey(t *testing.T, envVar, file string) string {
	t.Helper()
	key := loadSecretKey(envVar, file)
	if key == "" {
		t.Skipf("skipping live test: no %s or .secrets/%s", envVar, file)
	}
	return key
}

// liveModel is the model a live test uses, unless the variable names another, such as one
// that was released today.
func liveModel(envVar, usual string) string {
	return cmp.Or(strings.TrimSpace(os.Getenv(envVar)), usual)
}

func liveClaude(t *testing.T) liveHarness {
	return liveHarness{harness: spec.HarnessClaudeAgentSDK, model: liveModel("YAAF_LIVE_CLAUDE_MODEL", "claude-haiku-5-5"), env: map[string]string{
		"ANTHROPIC_API_KEY": requireLiveKey(t, "ANTHROPIC_API_KEY", "anthropic-key"), "YAAF_CLAUDE_MODE": "agent-sdk",
	}}
}

func liveOpenAI(t *testing.T) liveHarness {
	return liveHarness{harness: spec.HarnessOpenAIAgents, model: liveModel("YAAF_LIVE_OPENAI_MODEL", "gpt-6-luna"), env: map[string]string{
		"OPENAI_API_KEY": requireLiveKey(t, "OPENAI_API_KEY", "openai.key"),
	}}
}

// liveGemini uses a Gemini key, or Vertex AI if YAAF_LIVE_VERTEX_PROJECT is set.
func liveGemini(t *testing.T) liveHarness {
	if project := os.Getenv("YAAF_LIVE_VERTEX_PROJECT"); project != "" {
		t.Setenv("YAAF_ALLOW_VERTEX_ADC", "1")
		return liveHarness{harness: spec.HarnessAntigravitySDK, model: "gemini-3.8-flash",
			overrides: map[string]map[string]any{spec.HarnessAntigravitySDK: {"vertex": true, "project": project}}}
	}
	return liveHarness{harness: spec.HarnessAntigravitySDK, model: liveModel("YAAF_LIVE_AGY_MODEL", "gemini-4-hydrogen"), env: map[string]string{
		"GEMINI_API_KEY": requireLiveKey(t, "GEMINI_API_KEY", "aistudio.key"), "YAAF_AGY_MODE": "sdk",
	}}
}

// livePi runs Pi on Gemini's OpenAI-compatible API, because Pi has no provider of its own.
func livePi(t *testing.T) liveHarness {
	if project := os.Getenv("YAAF_LIVE_VERTEX_PROJECT"); project != "" && os.Getenv("PI_API_KEY") != "" {
		return liveHarness{harness: spec.HarnessPi, model: "google/gemini-3.8-flash", env: map[string]string{
			"PI_BASE_URL": "https://aiplatform.googleapis.com/v1beta1/projects/" + project + "/locations/global/endpoints/openapi",
			"PI_API_KEY":  os.Getenv("PI_API_KEY"), // an access token
		}}
	}
	return liveHarness{harness: spec.HarnessPi, model: "gemini-3.8-flash", env: map[string]string{
		"PI_BASE_URL": "https://generativelanguage.googleapis.com/v1beta/openai",
		"PI_API_KEY":  requireLiveKey(t, "GEMINI_API_KEY", "aistudio.key"),
	}}
}

func (h liveHarness) runtime() spec.RuntimeSpec {
	return spec.RuntimeSpec{Harness: h.harness, Model: h.model, HarnessOverrides: h.overrides}
}

func liveEnvFor(t *testing.T, harnesses ...liveHarness) *testEnv {
	t.Helper()
	env := map[string]string{}
	for _, h := range harnesses {
		for k, v := range h.env {
			env[k] = v
		}
	}
	return setupLiveEnv(t, env)
}

// say sends a message and waits for the answer. onEvent may be nil.
func say(t *testing.T, e *testEnv, stream <-chan protocol.CanonicalEvent, threadID, text string, onEvent func(protocol.CanonicalEvent)) (string, []protocol.CanonicalEvent) {
	t.Helper()
	runID := e.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": text}, http.StatusAccepted)["runId"].(string)
	events, failure := waitForRunEnd(t, stream, runID, onEvent)
	if failure != "" {
		t.Fatalf("run %s failed: %s", runID, failure)
	}
	return finalTextOf(events), events
}

// waitForRunEnd is waitForRunCompletion for real models: it waits longer, and
// returns the error of a run that failed.
func waitForRunEnd(t *testing.T, stream <-chan protocol.CanonicalEvent, runID string, onEvent func(protocol.CanonicalEvent)) (events []protocol.CanonicalEvent, failure string) {
	t.Helper()
	timeout := time.After(liveTurnTimeout)
	for {
		select {
		case <-timeout:
			t.Fatalf("run %s didn't end; events: %v", runID, eventTypes(events))
		case ev, ok := <-stream:
			if !ok {
				t.Fatalf("the stream closed before run %s ended", runID)
			}
			if ev.RunID != runID {
				continue
			}
			events = append(events, ev)
			if onEvent != nil {
				onEvent(ev)
			}
			switch ev.Type {
			case protocol.EventRunCompleted:
				return events, ""
			case protocol.EventRunFailed:
				return events, fmt.Sprint(ev.Payload)
			}
		}
	}
}

func getJSON(t *testing.T, url string, out any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d %s", url, resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
}

func TestE2E_LiveFlowClaude(t *testing.T) { requireLive(t); runLiveFlow(t, liveClaude(t)) }
func TestE2E_LiveFlowOpenAI(t *testing.T) { requireLive(t); runLiveFlow(t, liveOpenAI(t)) }
func TestE2E_LiveFlowGemini(t *testing.T) { requireLive(t); runLiveFlow(t, liveGemini(t)) }
func TestE2E_LiveFlowPi(t *testing.T)     { requireLive(t); runLiveFlow(t, livePi(t)) }

// runLiveFlow is one conversation of an end user with an agent that uses their
// GitHub account: the agent asks them to connect it, waits for approvals, takes no
// for an answer, and remembers what was said.
func runLiveFlow(t *testing.T, h liveHarness) {
	t.Setenv("YAAF_ALLOW_PRIVATE_MCP_URLS", "1") // the tool server is on 127.0.0.1
	sims := simulators.Start()
	defer sims.Close()
	sims.AutoApproveAuthorize = true
	e := liveEnvFor(t, h)
	e.vault.RegisterProvider(vault.ProviderConfig{
		Name: "github", ClientID: "yaaf-client-id", ClientSecret: "yaaf-client-secret",
		AuthURL: sims.OAuthAuthURL(), TokenURL: sims.OAuthTokenURL(), Scopes: []string{"repo:read", "issues:write"},
	})
	agentID := e.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "live-flow"},
		Instructions: spec.InstructionsSpec{System: "You help people with their GitHub account. Use the GitHub tools whenever you are asked to; never guess what they would return. If a tool call is refused, don't try it again: say that it was refused, and why."},
		Runtime:      h.runtime(),
		Tools: spec.ToolsSpec{MCPServers: []spec.MCPServerSpec{{
			Name: "github", URL: sims.GitHubMCPURL(),
			Auth: spec.MCPAuthSpec{Type: "end-user-oauth", Provider: "github", Scopes: []string{"repo:read", "issues:write"}},
		}}},
		Policies: spec.PoliciesSpec{Approvals: spec.ApprovalPolicy{RequireApprovalFor: []string{"github:create_issue"}}},
	}, http.StatusCreated)["id"].(string)
	threadID := e.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "carol"}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := e.openSSE(ctx, threadID, 0)

	// 1. The agent needs carol's account, waits while she connects it, and goes on.
	var once sync.Once
	answer, events := say(t, e, stream, threadID, "Our code word is TITAN-909; I'll ask for it later. Which GitHub repositories do I have? List their full names.", func(ev protocol.CanonicalEvent) {
		if ev.Type != protocol.EventAuthRequired {
			return
		}
		once.Do(func() {
			resp, err := http.Get(fmt.Sprint(ev.Payload["connectUrl"]))
			if err != nil {
				t.Errorf("connecting the account: %v", err)
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("connecting the account: %s", resp.Status)
			}
		})
	})
	assertHasEvent(t, events, protocol.EventAuthRequired)
	assertHasEvent(t, events, protocol.EventAuthResolved)
	assertHasEvent(t, events, protocol.EventMessageDelta)
	assertHasEvent(t, events, protocol.EventToolCallStarted)
	assertHasEvent(t, events, protocol.EventToolCallResult)
	if !strings.Contains(answer, "acme/billing-service") {
		t.Fatalf("the answer lacks what the tool returned: %s", answer)
	}

	decide := func(approved bool, reason string, before func(ev protocol.CanonicalEvent)) func(protocol.CanonicalEvent) {
		return func(ev protocol.CanonicalEvent) {
			if ev.Type != protocol.EventApprovalRequired {
				return
			}
			before(ev)
			e.postJSON(fmt.Sprintf("/v1/runs/%s/approvals/%s", ev.RunID, ev.Payload["callId"]), map[string]any{"approved": approved, "reason": reason}, http.StatusOK)
		}
	}

	// Without this some models ask for the repository, which the tool doesn't take.
	const anyRepository = " The tool chooses the repository, so call it right away."

	// 2. Nothing reaches the tool server until someone approves.
	answer, events = say(t, e, stream, threadID, `Create a GitHub issue titled "Latency spike".`+anyRepository, decide(true, "", func(protocol.CanonicalEvent) {
		if n := len(sims.CreatedIssues); n != 0 {
			t.Errorf("%d issues were created before the approval", n)
		}
	}))
	t.Logf("after the approval: %s", answer)
	assertHasEvent(t, events, protocol.EventApprovalRequired)
	assertHasEvent(t, events, protocol.EventApprovalResolved)
	if len(sims.CreatedIssues) != 1 || sims.CreatedIssues[0] != "Latency spike" {
		t.Fatalf("issues after the approval: %q", sims.CreatedIssues)
	}

	// 3. A refusal holds, and its reason reaches the model.
	answer, events = say(t, e, stream, threadID, `Create another GitHub issue, titled "Remove the cache".`+anyRepository, decide(false, "Code freeze until Monday", func(protocol.CanonicalEvent) {}))
	t.Logf("after the refusal: %s", answer)
	assertHasEvent(t, events, protocol.EventApprovalRequired)
	if len(sims.CreatedIssues) != 1 {
		t.Fatalf("a refused call reached the tool server: %q", sims.CreatedIssues)
	}
	if !strings.Contains(strings.ToLower(answer), "freeze") {
		t.Errorf("the answer doesn't give the reason for the refusal: %s", answer)
	}

	// 4. The conversation carries over turns.
	if answer, _ = say(t, e, stream, threadID, "What was our code word? Reply with only the code word.", nil); !strings.Contains(answer, "TITAN-909") {
		t.Fatalf("the agent forgot the code word: %s", answer)
	}

	// 5. Every run is recorded with its usage.
	var list struct {
		Runs []struct {
			Status                    string
			InputTokens, OutputTokens int64
			CostUSD                   float64
		} `json:"runs"`
	}
	getJSON(t, e.cpSrv.URL+"/v1/runs?agentId="+agentID, &list)
	if len(list.Runs) != 4 {
		t.Fatalf("%d runs were recorded, not 4", len(list.Runs))
	}
	for _, r := range list.Runs {
		if r.Status != "completed" || r.InputTokens == 0 || r.OutputTokens == 0 || r.CostUSD <= 0 {
			t.Errorf("run recorded as %+v", r)
		}
	}

	// 6. The provider's own list of models reaches the catalog.
	if len(h.env) > 0 {
		requireServedModels(t, e, h.harness)
	}
}

// requireServedModels checks that GET /v1/models has models of the harness that only its
// provider can have named.
func requireServedModels(t *testing.T, e *testEnv, harness string) {
	t.Helper()
	var catalog struct{ Harnesses []server.HarnessCatalogEntry }
	getJSON(t, e.cpSrv.URL+"/v1/models", &catalog)
	for _, h := range catalog.Harnesses {
		if h.Harness != harness {
			continue
		}
		var served []string
		for _, id := range h.Models {
			if !slices.Contains(models.Current().Models[harness], id) {
				_, listed := models.Current().PriceOf(id)
				served = append(served, fmt.Sprintf("%s (listed price: %v)", id, listed))
			}
		}
		if len(served) == 0 {
			t.Errorf("no model of %s came from its provider: %v", harness, h.Models)
		}
		t.Logf("%s also serves %s", harness, strings.Join(served, ", "))
		return
	}
	t.Errorf("%s is not in the catalog", harness)
}

// TestE2E_LiveAllProviders needs all three keys: one thread that moves from
// model to model, an agent that asks an agent on another model, and an eval.
func TestE2E_LiveAllProviders(t *testing.T) {
	requireLive(t)
	claude, openai, gemini, pi := liveClaude(t), liveOpenAI(t), liveGemini(t), livePi(t)
	e := liveEnvFor(t, claude, openai, gemini, pi)

	t.Run("one thread on every harness", func(t *testing.T) {
		agent := spec.AgentSpec{
			Metadata:     spec.AgentMetadata{Name: "live-relay"},
			Instructions: spec.InstructionsSpec{System: "You are a concise assistant."},
			Runtime:      claude.runtime(),
		}
		agentID := e.postJSON("/v1/agents", agent, http.StatusCreated)["id"].(string)
		threadID := e.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "relay"}, http.StatusCreated)["id"].(string)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stream := e.openSSE(ctx, threadID, 0)
		say(t, e, stream, threadID, "Our code word is ORBIT-FALCON-9182. Reply only with OK.", nil)
		for _, h := range []liveHarness{openai, gemini, pi, claude} {
			agent.Runtime = h.runtime()
			e.putJSON("/v1/agents/"+agentID, agent, http.StatusOK)
			answer, events := say(t, e, stream, threadID, "What was our code word? Reply with only the code word.", nil)
			assertHasEvent(t, events, protocol.EventHandoffApplied)
			if !strings.Contains(answer, "ORBIT-FALCON-9182") {
				t.Fatalf("%s doesn't know the code word: %s", h.harness, answer)
			}
		}
	})

	t.Run("an agent asks another", func(t *testing.T) {
		expert := e.postJSON("/v1/agents", spec.AgentSpec{
			Metadata:     spec.AgentMetadata{Name: "refund-expert"},
			Instructions: spec.InstructionsSpec{System: "You answer questions about refunds. The refund limit is 417 euros."},
			Runtime:      openai.runtime(),
		}, http.StatusCreated)["id"].(string)
		front := e.postJSON("/v1/agents", spec.AgentSpec{
			Metadata:     spec.AgentMetadata{Name: "front-desk"},
			Instructions: spec.InstructionsSpec{System: "You know nothing about refunds yourself. For any question about them, ask the agent " + expert + " with the delegate_to_agent tool and pass on its answer."},
			Runtime:      claude.runtime(),
			Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{DelegateAgents: []string{expert}}},
		}, http.StatusCreated)["id"].(string)
		threadID := e.postJSON("/v1/threads", map[string]any{"agentId": front, "endUserId": "asker"}, http.StatusCreated)["id"].(string)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if answer, _ := say(t, e, e.openSSE(ctx, threadID, 0), threadID, "What is the refund limit?", nil); !strings.Contains(answer, "417") {
			t.Fatalf("the other agent's answer didn't arrive: %s", answer)
		}
	})

	t.Run("eval", func(t *testing.T) {
		agentID := e.postJSON("/v1/agents", spec.AgentSpec{
			Metadata:     spec.AgentMetadata{Name: "live-eval"},
			Instructions: spec.InstructionsSpec{System: "Answer with a number and nothing else."},
			Runtime:      claude.runtime(),
		}, http.StatusCreated)["id"].(string)
		evalID := e.postJSON("/v1/evals", map[string]any{
			"agentId": agentID, "name": "sums",
			"targets": []map[string]any{{"label": "claude", "environment": "dev"}, {"label": "openai", "environment": "dev", "harness": openai.harness, "model": openai.model}},
			"cases": []map[string]any{
				{"name": "right", "input": "What is 17 + 25?", "expect": map[string]any{"contains": []string{"42"}}},
				{"name": "must fail", "input": "What is 17 + 25?", "expect": map[string]any{"contains": []string{"43"}}},
			},
		}, http.StatusAccepted)["id"].(string)
		var eval struct {
			Status  string `json:"status"`
			Summary []struct {
				Passed int `json:"passed"`
			} `json:"summary"`
		}
		for deadline := time.Now().Add(liveTurnTimeout); ; time.Sleep(time.Second) {
			getJSON(t, e.cpSrv.URL+"/v1/evals/"+evalID, &eval)
			if eval.Status != "running" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the eval didn't finish")
			}
		}
		if eval.Status != "completed" || len(eval.Summary) != 2 || eval.Summary[0].Passed != 1 || eval.Summary[1].Passed != 1 {
			t.Fatalf("eval: %+v; want one of two cases passed for each target", eval)
		}
	})
}

// TestE2E_LivePublicToolServer has Claude ask DeepWiki, a tool server on the
// internet that needs no account, about the MCP SDK for Go.
func TestE2E_LivePublicToolServer(t *testing.T) {
	requireLive(t)
	claude := liveClaude(t)
	e := liveEnvFor(t, claude)
	agentID := e.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "live-deepwiki"},
		Instructions: spec.InstructionsSpec{System: "Answer questions about repositories with the DeepWiki tools, never from memory. If a tool fails, reply with its error."},
		Runtime:      claude.runtime(),
		Tools:        spec.ToolsSpec{MCPServers: []spec.MCPServerSpec{{Name: "deepwiki", URL: "https://mcp.deepwiki.com/mcp"}}},
	}, http.StatusCreated)["id"].(string)
	threadID := e.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "reader"}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	answer, events := say(t, e, e.openSSE(ctx, threadID, 0), threadID, "Call read_wiki_structure for the repository modelcontextprotocol/go-sdk and list its sections.", nil)
	t.Logf("answer: %s", answer)
	for _, ev := range events {
		if ev.Type == protocol.EventToolCallResult && ev.Payload["isError"] != true && strings.Contains(fmt.Sprint(ev.Payload), "modelcontextprotocol/go-sdk") {
			return
		}
	}
	t.Fatalf("no tool result came from DeepWiki; answer: %s; events: %v", answer, eventTypes(events))
}

// TestE2E_LiveRefusedKeys needs no key: each provider refuses a made-up one, and
// the run must fail and say so instead of ending with an empty answer.
func TestE2E_LiveRefusedKeys(t *testing.T) {
	requireLive(t)
	const bad = "yaaf-made-up-key-0000000000"
	for _, h := range []liveHarness{
		{harness: spec.HarnessClaudeAgentSDK, model: "claude-haiku-5-5", env: map[string]string{"ANTHROPIC_API_KEY": bad}},
		{harness: spec.HarnessOpenAIAgents, model: "gpt-6-luna", env: map[string]string{"OPENAI_API_KEY": bad}},
		{harness: spec.HarnessAntigravitySDK, model: "gemini-4-hydrogen", env: map[string]string{"GEMINI_API_KEY": bad}},
		{harness: spec.HarnessPi, model: "gemini-3.8-flash", env: map[string]string{"PI_BASE_URL": "https://generativelanguage.googleapis.com/v1beta/openai", "PI_API_KEY": bad}},
	} {
		t.Run(h.harness, func(t *testing.T) {
			t.Parallel()
			e := liveEnvFor(t, h)
			agentID := e.postJSON("/v1/agents", spec.AgentSpec{
				Metadata: spec.AgentMetadata{Name: "refused"}, Instructions: spec.InstructionsSpec{System: "Be concise."}, Runtime: h.runtime(),
			}, http.StatusCreated)["id"].(string)
			threadID := e.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "u"}, http.StatusCreated)["id"].(string)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stream := e.openSSE(ctx, threadID, 0)
			runID := e.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": "Hello"}, http.StatusAccepted)["runId"].(string)
			_, failure := waitForRunEnd(t, stream, runID, nil)
			// yaaf's hint for a provider's refusal. Its own error for a missing key has no hint.
			if !strings.Contains(failure, "API rejected the key") {
				t.Fatalf("the run should fail because the provider refused the key, got: %q", failure)
			}
			if strings.Contains(failure, bad) {
				t.Fatalf("the error shows the key: %s", failure)
			}
		})
	}
}
