package e2e_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/spec"
)

func loadSecretKey(envVar, secretFilename string) string {
	if v := strings.TrimSpace(os.Getenv(envVar)); v != "" {
		return v
	}
	raw, err := os.ReadFile(filepath.Join("..", ".secrets", secretFilename))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func setupLiveEnv(t *testing.T, providerEnv map[string]string) *testEnv {
	t.Helper()
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dataDir := tempDataDir(t)
	st, err := store.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("live-e2e-vault-secret", "")
	br := broker.New()
	dp, err := dataplane.New(dataplane.Config{
		DataDir:        dataDir,
		RepoRoot:       repoRoot,
		DriverMode:     "process",
		ProviderEnv:    providerEnv,
		MemoryStore:    st,
		AuthBroker:     v,
		ApprovalBroker: br,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = dp.Close(context.Background())
	})
	srv := server.New(st, v, br, dp, "live-jwt-secret")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	})
	cpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(cpSrv.Close)
	v.SetPublicBaseURL(cpSrv.URL)
	return &testEnv{t: t, cpSrv: cpSrv, server: srv, dp: dp, vault: v, store: st, dataDir: dataDir}
}

// TestE2E_LiveOpenAIRealAPI runs a REAL end-to-end test against https://api.openai.com
// through the OpenAI Agents SDK worker, Go Zero-Secret LLM Proxy, and Go MCP Proxy
// when YAAF_LIVE_TESTS=1 is set and OPENAI_API_KEY or .secrets/openai.key is available.
func TestE2E_LiveOpenAIRealAPI(t *testing.T) {
	if os.Getenv("YAAF_LIVE_TESTS") != "1" {
		t.Skip("skipping live OpenAI API test (set YAAF_LIVE_TESTS=1 to run with .secrets/openai.key)")
	}
	apiKey := loadSecretKey("OPENAI_API_KEY", "openai.key")
	if apiKey == "" {
		t.Skip("skipping live OpenAI test: no OPENAI_API_KEY or .secrets/openai.key present")
	}

	model := strings.TrimSpace(os.Getenv("YAAF_LIVE_OPENAI_MODEL"))
	if model == "" {
		model = "gpt-6-luna"
	}

	liveEnv := setupLiveEnv(t, map[string]string{
		"OPENAI_API_KEY": apiKey,
	})

	agentID := liveEnv.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "live-openai-verifier"},
		Instructions: spec.InstructionsSpec{System: "You are a concise verification assistant. Always use the provided tools when asked."},
		Runtime: spec.RuntimeSpec{
			Harness: spec.HarnessOpenAIAgents,
			Model:   model,
		},
		Tools: spec.ToolsSpec{
			BuiltIn: spec.BuiltInToolsSpec{
				Memory: true,
				Workspace: spec.WorkspacePolicy{
					Enabled:     true,
					Persistence: "thread",
				},
			},
		},
	}, http.StatusCreated)["id"].(string)
	liveEnv.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)

	threadID := liveEnv.postJSON("/v1/threads", map[string]any{
		"agentId":   agentID,
		"endUserId": "live-openai-tester",
	}, http.StatusCreated)["id"].(string)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := liveEnv.openSSE(ctx, threadID, 0)

	run1 := liveEnv.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Please call memory_store with key='project_codename' and value='YAAF_OPENAI_LIVE_OK', and also call workspace_write_file to create 'proof_openai.txt' containing 'Verified live by OpenAI'. Then confirm both in one short sentence.",
	}, http.StatusAccepted)
	events1 := waitForRunCompletion(t, stream, run1["runId"].(string), nil)

	assertHasEvent(t, events1, protocol.EventMessageDelta)
	assertHasEvent(t, events1, protocol.EventToolCallStarted)
	assertHasEvent(t, events1, protocol.EventToolCallResult)
	assertHasEvent(t, events1, protocol.EventArtifactCreated)
	assertHasEvent(t, events1, protocol.EventUsageMetrics)

	mems, err := liveEnv.store.SearchMemory("user:live-openai-tester", "project_codename")
	if err != nil || len(mems) == 0 || mems[0].Value != "YAAF_OPENAI_LIVE_OK" {
		t.Fatalf("expected live OpenAI to persist memory project_codename=YAAF_OPENAI_LIVE_OK, got: %+v (err=%v)", mems, err)
	}

	proofBytes, err := os.ReadFile(filepath.Join(liveEnv.dataDir, "workspaces", threadID, "files", "proof_openai.txt"))
	if err != nil || !strings.Contains(string(proofBytes), "Verified live by OpenAI") {
		t.Fatalf("expected live OpenAI to write proof_openai.txt, err=%v content=%q", err, string(proofBytes))
	}

	t.Logf("live OpenAI (%s) passed: %s", model, finalTextOf(events1))
}

// TestE2E_LiveGeminiRealAPI runs REAL end-to-end tests against Google's Gemini API
// (AI Studio) for both antigravity-sdk (native Google Antigravity SDK) and google-adk
// when YAAF_LIVE_TESTS=1 is set and GEMINI_API_KEY or .secrets/aistudio.key is available.
func TestE2E_LiveGeminiRealAPI(t *testing.T) {
	if os.Getenv("YAAF_LIVE_TESTS") != "1" {
		t.Skip("skipping live Gemini API test (set YAAF_LIVE_TESTS=1 to run with .secrets/aistudio.key)")
	}
	apiKey := loadSecretKey("GEMINI_API_KEY", "aistudio.key")
	if apiKey == "" {
		t.Skip("skipping live Gemini test: no GEMINI_API_KEY or .secrets/aistudio.key present")
	}

	t.Run("antigravity-sdk", func(t *testing.T) {
		model := strings.TrimSpace(os.Getenv("YAAF_LIVE_AGY_MODEL"))
		if model == "" {
			model = "gemini-4-hydrogen"
		}
		liveEnv := setupLiveEnv(t, map[string]string{
			"GEMINI_API_KEY": apiKey,
			"YAAF_AGY_MODE":  "sdk",
		})
		runLiveGeminiHarness(t, liveEnv, spec.HarnessAntigravitySDK, model, "YAAF_GEMINI_AGY_LIVE_OK", "proof_antigravity.txt", "Verified live by Antigravity SDK")
	})

	t.Run("google-adk", func(t *testing.T) {
		model := strings.TrimSpace(os.Getenv("YAAF_LIVE_ADK_MODEL"))
		if model == "" {
			model = "gemini-3.8-flash"
		}
		liveEnv := setupLiveEnv(t, map[string]string{
			"GEMINI_API_KEY": apiKey,
		})
		runLiveGeminiHarness(t, liveEnv, spec.HarnessGoogleADK, model, "YAAF_GEMINI_ADK_LIVE_OK", "proof_google_adk.txt", "Verified live by Google ADK")
	})
}

// TestE2E_LiveVertexGemini runs an agent whose worker calls Gemini on Vertex AI
// with this machine's Application Default Credentials: a service account key
// file, `gcloud auth application-default login`, or the metadata server.
//
//	YAAF_LIVE_TESTS=1 YAAF_LIVE_VERTEX_PROJECT=<project> go test -run LiveVertex ./e2e/...
func TestE2E_LiveVertexGemini(t *testing.T) {
	project := strings.TrimSpace(os.Getenv("YAAF_LIVE_VERTEX_PROJECT"))
	if os.Getenv("YAAF_LIVE_TESTS") != "1" || project == "" {
		t.Skip("skipping live Vertex AI test (set YAAF_LIVE_TESTS=1 and YAAF_LIVE_VERTEX_PROJECT)")
	}
	model := strings.TrimSpace(os.Getenv("YAAF_LIVE_VERTEX_MODEL"))
	if model == "" {
		model = "gemini-3.8-flash"
	}
	t.Setenv("YAAF_ALLOW_VERTEX_ADC", "1")
	runLiveGeminiHarness(t, setupLiveEnv(t, nil), spec.HarnessAntigravitySDK, model, "YAAF_VERTEX_LIVE_OK", "proof_vertex.txt", "Verified live by Vertex AI",
		map[string]map[string]any{spec.HarnessAntigravitySDK: {"vertex": true, "project": project}})
}

func runLiveGeminiHarness(t *testing.T, liveEnv *testEnv, harness, model, wantMemVal, proofFile, proofText string, overrides ...map[string]map[string]any) {
	t.Helper()
	endUser := "live-gemini-" + harness
	runtimeSpec := spec.RuntimeSpec{Harness: harness, Model: model}
	if len(overrides) > 0 {
		runtimeSpec.HarnessOverrides = overrides[0]
	}
	agentID := liveEnv.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "live-gemini-" + harness},
		Instructions: spec.InstructionsSpec{System: "You are a concise verification assistant. Always use the provided tools when asked."},
		Runtime:      runtimeSpec,
		Tools: spec.ToolsSpec{
			BuiltIn: spec.BuiltInToolsSpec{
				Memory: true,
				Workspace: spec.WorkspacePolicy{
					Enabled:     true,
					Persistence: "thread",
				},
			},
		},
	}, http.StatusCreated)["id"].(string)
	liveEnv.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)

	threadID := liveEnv.postJSON("/v1/threads", map[string]any{
		"agentId":   agentID,
		"endUserId": endUser,
	}, http.StatusCreated)["id"].(string)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := liveEnv.openSSE(ctx, threadID, 0)

	run1 := liveEnv.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Please call memory_store with key='project_codename' and value='" + wantMemVal + "', and also call workspace_write_file to create '" + proofFile + "' containing '" + proofText + "'. Then confirm both in one short sentence.",
	}, http.StatusAccepted)
	events1 := waitForRunCompletion(t, stream, run1["runId"].(string), nil)

	assertHasEvent(t, events1, protocol.EventMessageDelta)
	assertHasEvent(t, events1, protocol.EventToolCallStarted)
	assertHasEvent(t, events1, protocol.EventToolCallResult)
	assertHasEvent(t, events1, protocol.EventArtifactCreated)
	assertHasEvent(t, events1, protocol.EventUsageMetrics)

	mems, err := liveEnv.store.SearchMemory("user:"+endUser, "project_codename")
	if err != nil || len(mems) == 0 || mems[0].Value != wantMemVal {
		t.Fatalf("expected live %s to persist memory project_codename=%s, got: %+v (err=%v)", harness, wantMemVal, mems, err)
	}

	proofBytes, err := os.ReadFile(filepath.Join(liveEnv.dataDir, "workspaces", threadID, "files", proofFile))
	if err != nil || !strings.Contains(string(proofBytes), proofText) {
		t.Fatalf("expected live %s to write %s, err=%v content=%q", harness, proofFile, err, string(proofBytes))
	}

	t.Logf("live Gemini %s (%s) passed: %s", harness, model, finalTextOf(events1))
}

// TestE2E_LiveCrossHarnessSwitch_OpenAIToGemini verifies portable mid-thread handoff
// from a real OpenAI Agents SDK turn to a real Google Antigravity SDK turn.
func TestE2E_LiveCrossHarnessSwitch_OpenAIToGemini(t *testing.T) {
	if os.Getenv("YAAF_LIVE_TESTS") != "1" {
		t.Skip("skipping live cross-harness test (set YAAF_LIVE_TESTS=1)")
	}
	openaiKey := loadSecretKey("OPENAI_API_KEY", "openai.key")
	geminiKey := loadSecretKey("GEMINI_API_KEY", "aistudio.key")
	if openaiKey == "" || geminiKey == "" {
		t.Skip("skipping live cross-harness test: requires both openai.key and aistudio.key")
	}

	liveEnv := setupLiveEnv(t, map[string]string{
		"OPENAI_API_KEY": openaiKey,
		"GEMINI_API_KEY": geminiKey,
		"YAAF_AGY_MODE":  "sdk",
	})

	agentSpec := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "live-handoff-agent"},
		Instructions: spec.InstructionsSpec{System: "You are a concise assistant. Answer directly."},
		Runtime: spec.RuntimeSpec{
			Harness: spec.HarnessOpenAIAgents,
			Model:   "gpt-6-luna",
		},
	}
	agentID := liveEnv.postJSON("/v1/agents", agentSpec, http.StatusCreated)["id"].(string)
	liveEnv.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)

	threadID := liveEnv.postJSON("/v1/threads", map[string]any{
		"agentId":   agentID,
		"endUserId": "live-handoff-user",
	}, http.StatusCreated)["id"].(string)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := liveEnv.openSSE(ctx, threadID, 0)

	const secretPhrase = "ORBIT-FALCON-9182"
	run1 := liveEnv.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Remember this exact project code word for our conversation: " + secretPhrase + ". Reply only with ACK.",
	}, http.StatusAccepted)
	events1 := waitForRunCompletion(t, stream, run1["runId"].(string), nil)
	t.Logf("Turn 1 (openai-agents-sdk / gpt-6-luna): %s", finalTextOf(events1))

	// Switch the agent's harness from OpenAI Agents SDK to Google Antigravity SDK mid-thread!
	agentSpec.Runtime = spec.RuntimeSpec{
		Harness: spec.HarnessAntigravitySDK,
		Model:   "gemini-4-hydrogen",
	}
	liveEnv.putJSON("/v1/agents/"+agentID, agentSpec, http.StatusOK)
	liveEnv.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 2}, http.StatusOK)

	run2 := liveEnv.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "What was the exact project code word I gave you earlier in this conversation? Reply with just the code word.",
	}, http.StatusAccepted)
	events2 := waitForRunCompletion(t, stream, run2["runId"].(string), nil)
	final2 := finalTextOf(events2)
	if !strings.Contains(final2, secretPhrase) {
		t.Fatalf("expected Gemini Antigravity SDK turn 2 to recall %q after handoff from OpenAI, got: %q", secretPhrase, final2)
	}
	t.Logf("Turn 2 (antigravity-sdk / gemini-4-hydrogen): %s", final2)
}
