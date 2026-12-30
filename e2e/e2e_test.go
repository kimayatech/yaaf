package e2e_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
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
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/spec"
)

type testEnv struct {
	t       *testing.T
	sims    *simulators.Bundle
	cpSrv   *httptest.Server
	server  *server.Server
	dp      *dataplane.AgentPlane
	vault   *vault.Vault
	store   *store.Store
	dataDir string
	// apiKey, when set, is sent as X-Yaaf-API-Key by postJSON, putJSON and openSSE,
	// for tests that turn on auth enforcement.
	apiKey string
}

func setupTestEnv(t *testing.T) *testEnv { return setupTestEnvWith(t, nil) }

// setupTestEnvWith is setupTestEnv with more environment variables for the workers.
func setupTestEnvWith(t *testing.T, workerEnv map[string]string) *testEnv {
	t.Helper()
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dataDir := tempDataDir(t)
	sims := simulators.Start()

	// Set a canary secret in host process env to ensure scrubbed sandbox isolation.
	t.Setenv("YAAF_HOST_TOP_SECRET", "DO_NOT_LEAK_INTO_SANDBOX")
	// Agent-defined MCP servers in these tests are simulators on 127.0.0.1,
	// which the MCP proxy refuses unless the operator allows private URLs.
	t.Setenv("YAAF_ALLOW_PRIVATE_MCP_URLS", "1")

	st, err := store.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("test-master-vault-secret", "")
	br := broker.New()
	providerEnv := map[string]string{
		"ANTHROPIC_BASE_URL": sims.AnthropicBaseURL(),
		"ANTHROPIC_API_KEY":  "sim-anthropic-key",
		"OPENAI_BASE_URL":    sims.OpenAIBaseURL(),
		"OPENAI_API_KEY":     "sim-openai-key",
		"PI_BASE_URL":        sims.PiBaseURL(),
		"PI_API_KEY":         "sim-pi-key",
	}
	for k, v := range workerEnv {
		providerEnv[k] = v
	}

	dp, err := dataplane.New(dataplane.Config{
		DataDir:                       dataDir,
		RepoRoot:                      repoRoot,
		DriverMode:                    "process",
		AllowPrivateProviderOverrides: true, // local E2E simulators listen on 127.0.0.1
		ProviderEnv:                   providerEnv,
		MemoryStore:                   st,
		AuthBroker:                    v,
		ApprovalBroker:                br,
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
	srv.AllowPrivateWebhooks = true // webhook receivers in these tests listen on 127.0.0.1
	srv.AllowPrivateProbes = true   // so do the MCP and model provider simulators
	v.SetAllowPrivateEndpoints(true)
	cpSrv := httptest.NewServer(srv.Handler())
	v.SetPublicBaseURL(cpSrv.URL)

	// Register real OAuth2 provider pointing to the simulator OAuth server.
	v.RegisterProvider(vault.ProviderConfig{
		Name:         "github",
		ClientID:     "yaaf-client-id",
		ClientSecret: "yaaf-client-secret",
		AuthURL:      sims.OAuthAuthURL(),
		TokenURL:     sims.OAuthTokenURL(),
		Scopes:       []string{"repo:read", "issues:write"},
	})

	t.Cleanup(func() {
		cpSrv.Close()
		_ = dp.Close(context.Background())
		sims.Close()
	})

	return &testEnv{
		t:       t,
		sims:    sims,
		cpSrv:   cpSrv,
		server:  srv,
		dp:      dp,
		vault:   v,
		store:   st,
		dataDir: dataDir,
	}
}

func (e *testEnv) postJSON(path string, body any, wantStatus int) map[string]any {
	e.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, e.cpSrv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if e.apiKey != "" {
		req.Header.Set("X-Yaaf-API-Key", e.apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("POST %s failed: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		e.t.Fatalf("POST %s status=%d want=%d body=%s", path, resp.StatusCode, wantStatus, string(raw))
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func (e *testEnv) putJSON(path string, body any, wantStatus int) map[string]any {
	e.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPut, e.cpSrv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if e.apiKey != "" {
		req.Header.Set("X-Yaaf-API-Key", e.apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("PUT %s failed: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		e.t.Fatalf("PUT %s status=%d want=%d body=%s", path, resp.StatusCode, wantStatus, string(raw))
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// openSSE connects to the real SSE stream for a thread and streams decoded CanonicalEvents onto a channel.
func (e *testEnv) openSSE(ctx context.Context, threadID string, afterSeq int64) <-chan protocol.CanonicalEvent {
	e.t.Helper()
	ch := make(chan protocol.CanonicalEvent, 256)
	url := e.cpSrv.URL + "/v1/threads/" + threadID + "/stream"
	if afterSeq > 0 {
		url += "?afterSeq=" + itoa(afterSeq)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if e.apiKey != "" {
		req.Header.Set("X-Yaaf-API-Key", e.apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("open SSE %s: %v", url, err)
	}
	go func() {
		defer resp.Body.Close()
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data: ") {
				var ev protocol.CanonicalEvent
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err == nil {
					ch <- ev
				}
			}
		}
	}()
	return ch
}

func waitForRunCompletion(t *testing.T, ch <-chan protocol.CanonicalEvent, runID string, onEvent func(protocol.CanonicalEvent)) []protocol.CanonicalEvent {
	t.Helper()
	timeout := time.After(30 * time.Second)
	var collected []protocol.CanonicalEvent
	for {
		select {
		case <-timeout:
			t.Fatalf("timed out waiting for run %s to complete; collected %d events", runID, len(collected))
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("SSE stream closed before run %s completed", runID)
			}
			if ev.RunID != runID {
				continue
			}
			collected = append(collected, ev)
			if onEvent != nil {
				onEvent(ev)
			}
			if ev.Type == protocol.EventRunCompleted {
				return collected
			}
			if ev.Type == protocol.EventRunFailed {
				t.Fatalf("run %s failed: %v", runID, ev.Payload)
			}
		}
	}
}

func TestE2E_AgentLifecycleAndMidThreadHarnessSwitching(t *testing.T) {
	env := setupTestEnv(t)

	// 1. Create a portable Agent starting on Claude Agent SDK.
	agentSpec := spec.AgentSpec{
		Metadata: spec.AgentMetadata{
			Name:        "portable-ops-agent",
			Description: "Tests switching across Claude, OpenAI, and Pi on one thread",
		},
		Instructions: spec.InstructionsSpec{
			System: "You are a helpful portable agent.",
			Skills: []spec.SkillRef{{Name: "ops-runbook", Content: "# Ops Runbook\nAlways be clear."}},
		},
		Runtime: spec.RuntimeSpec{
			Harness: spec.HarnessClaudeAgentSDK,
			Model:   "claude-sonnet-4-6",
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
	}

	created := env.postJSON("/v1/agents", agentSpec, http.StatusCreated)
	agentID := created["id"].(string)

	// Create a thread.
	thr := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "alice"}, http.StatusCreated)
	threadID := thr["id"].(string)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)

	// --- Turn 1: Claude Agent SDK establishes secret code & writes workspace file ---
	run1 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Remember secret code: PHOENIX-777 and write file please.",
	}, http.StatusAccepted)
	events1 := waitForRunCompletion(t, stream, run1["runId"].(string), nil)

	assertHasEvent(t, events1, protocol.EventMessageDelta)
	assertHasEvent(t, events1, protocol.EventToolCallStarted)
	assertHasEvent(t, events1, protocol.EventToolCallResult)
	assertHasEvent(t, events1, protocol.EventArtifactCreated)
	assertHasEvent(t, events1, protocol.EventUsageMetrics)
	final1 := finalTextOf(events1)
	if !strings.Contains(final1, "[claude-harness]") {
		t.Fatalf("expected claude-harness output, got: %s", final1)
	}

	// Verify compressed workspace snapshot was produced on disk.
	snapPath := filepath.Join(env.dataDir, "snapshots", threadID+".tar.gz")
	if _, err := os.Stat(snapPath); err != nil {
		t.Fatalf("expected workspace snapshot at %s: %v", snapPath, err)
	}

	// --- Hot-swap Agent v2 to OpenAI Agents SDK ---
	agentSpec.Runtime.Harness = spec.HarnessOpenAIAgents
	agentSpec.Runtime.Model = "gpt-4.1"
	updatedV2 := env.putJSON("/v1/agents/"+agentID, agentSpec, http.StatusOK)
	if int(updatedV2["latestVersion"].(float64)) != 2 {
		t.Fatalf("expected latestVersion=2, got %v", updatedV2["latestVersion"])
	}

	// Promote v2 to prod.
	env.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 2}, http.StatusOK)

	// --- Turn 2: OpenAI Agents SDK on SAME thread recalls PHOENIX-777 via Portable Handoff ---
	run2 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "What was the secret code?",
	}, http.StatusAccepted)
	events2 := waitForRunCompletion(t, stream, run2["runId"].(string), nil)
	assertHasEvent(t, events2, protocol.EventHandoffApplied)
	final2 := finalTextOf(events2)
	if !strings.Contains(final2, "[openai-harness]") || !strings.Contains(final2, "PHOENIX-777") {
		t.Fatalf("expected openai-harness to recall PHOENIX-777 via handoff, got: %s", final2)
	}

	// --- Turn 3: OpenAI Agents SDK reads workspace file originally written by Claude ---
	run3 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Please read file now.",
	}, http.StatusAccepted)
	events3 := waitForRunCompletion(t, stream, run3["runId"].(string), nil)
	final3 := finalTextOf(events3)
	if !strings.Contains(final3, "Project Phoenix launch checklist verified by claude-harness") {
		t.Fatalf("expected openai-harness to read file created by claude-harness, got: %s", final3)
	}

	// --- Hot-swap Agent v3 to Pi (OSS Models Harness) ---
	agentSpec.Runtime.Harness = spec.HarnessPi
	agentSpec.Runtime.Model = "qwen-2.5-72b"
	env.putJSON("/v1/agents/"+agentID, agentSpec, http.StatusOK)

	// --- Turn 4: Pi OSS harness on SAME thread recalls PHOENIX-777 ---
	run4 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Repeat the code from earlier.",
	}, http.StatusAccepted)
	events4 := waitForRunCompletion(t, stream, run4["runId"].(string), nil)
	assertHasEvent(t, events4, protocol.EventHandoffApplied)
	final4 := finalTextOf(events4)
	if !strings.Contains(final4, "[pi-oss-harness]") || !strings.Contains(final4, "PHOENIX-777") {
		t.Fatalf("expected pi-oss-harness to recall PHOENIX-777 via handoff, got: %s", final4)
	}
}

func TestE2E_CrossHarnessMemoryPersistence(t *testing.T) {
	env := setupTestEnv(t)

	agentSpec := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "memory-agent"},
		Instructions: spec.InstructionsSpec{System: "Use memory tools."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Memory: true}},
	}
	agentID := env.postJSON("/v1/agents", agentSpec, http.StatusCreated)["id"].(string)

	// Thread 1 on Claude saves memory for user "bob".
	thr1 := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "bob"}, http.StatusCreated)["id"].(string)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	stream1 := env.openSSE(ctx1, thr1, 0)
	run1 := env.postJSON("/v1/threads/"+thr1+"/messages", map[string]any{"content": "Please save memory"}, http.StatusAccepted)
	waitForRunCompletion(t, stream1, run1["runId"].(string), nil)

	// Switch agent to Pi and start a BRAND NEW thread for "bob".
	agentSpec.Runtime.Harness = spec.HarnessPi
	agentSpec.Runtime.Model = "qwen-2.5-72b"
	env.putJSON("/v1/agents/"+agentID, agentSpec, http.StatusOK)

	thr2 := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "bob"}, http.StatusCreated)["id"].(string)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	stream2 := env.openSSE(ctx2, thr2, 0)
	run2 := env.postJSON("/v1/threads/"+thr2+"/messages", map[string]any{"content": "Please recall memory"}, http.StatusAccepted)
	events2 := waitForRunCompletion(t, stream2, run2["runId"].(string), nil)

	final2 := finalTextOf(events2)
	if !strings.Contains(final2, "cobalt blue") {
		t.Fatalf("expected Pi on new thread to recall 'cobalt blue' stored by Claude, got: %s", final2)
	}
}

func TestE2E_ZeroSecretOAuthConnectAndHITLApproval(t *testing.T) {
	t.Run("openai-agents-sdk", func(t *testing.T) {
		testOAuthConnectAndApproval(t, setupTestEnv(t), spec.RuntimeSpec{Harness: spec.HarnessOpenAIAgents, Model: "gpt-4.1"})
	})
	// On a local endpoint the Claude worker calls the Messages API itself, unless
	// told to use the Claude Agent SDK, which is what runs in production.
	t.Run("claude-agent-sdk", func(t *testing.T) {
		env := setupTestEnvWith(t, map[string]string{"YAAF_CLAUDE_MODE": "agent-sdk"})
		testOAuthConnectAndApproval(t, env, spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-haiku-4-5-20251001"})
	})
	// Gemini's OpenAI-compatible API refuses tool calls that lost their signature.
	t.Run("pi on Gemini", func(t *testing.T) {
		testOAuthConnectAndApproval(t, setupTestEnv(t), spec.RuntimeSpec{Harness: spec.HarnessPi, Model: "gemini-3.8-flash"})
	})
}

func testOAuthConnectAndApproval(t *testing.T, env *testEnv, runtime spec.RuntimeSpec) {
	env.sims.AutoApproveAuthorize = true

	agentSpec := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "github-assistant"},
		Instructions: spec.InstructionsSpec{System: "Help user manage GitHub."},
		Runtime:      runtime,
		Tools: spec.ToolsSpec{
			MCPServers: []spec.MCPServerSpec{
				{
					Name: "github",
					URL:  env.sims.GitHubMCPURL(),
					Auth: spec.MCPAuthSpec{
						Type:     "end-user-oauth",
						Provider: "github",
						Scopes:   []string{"repo:read", "issues:write"},
					},
				},
			},
			BuiltIn: spec.BuiltInToolsSpec{Memory: true},
		},
		Policies: spec.PoliciesSpec{
			Approvals: spec.ApprovalPolicy{
				RequireApprovalFor: []string{"github:create_issue"},
			},
		},
	}

	agentID := env.postJSON("/v1/agents", agentSpec, http.StatusCreated)["id"].(string)
	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "carol"}, http.StatusCreated)["id"].(string)

	// Mint end-user JWT for embeddable chat client.
	jwtResp := env.postJSON("/v1/auth/end-user-token", map[string]any{"endUserId": "carol", "agentIds": []string{agentID}}, http.StatusOK)
	tokStr, _ := jwtResp["token"].(string)
	if len(strings.Split(tokStr, ".")) != 3 {
		t.Fatalf("expected valid 3-part HS256 JWT, got %q", tokStr)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)

	// --- Part A: End-User Connect Auth (Zero-Secret OAuth Proxy) ---
	runAuth := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": "Please check github repos"}, http.StatusAccepted)
	authEvents := waitForRunCompletion(t, stream, runAuth["runId"].(string), func(ev protocol.CanonicalEvent) {
		if ev.Type == protocol.EventAuthRequired {
			connectURL, _ := ev.Payload["connectUrl"].(string)
			if connectURL == "" {
				t.Errorf("auth_required missing connectUrl")
				return
			}
			// Simulate user clicking Connect GitHub -> real HTTP redirects through OAuth2 authorize -> Control Plane /v1/oauth/callback!
			go func() {
				resp, err := http.Get(connectURL)
				if err != nil {
					t.Errorf("oauth connect flow failed: %v", err)
					return
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("oauth callback returned status %d", resp.StatusCode)
				}
			}()
		}
	})

	assertHasEvent(t, authEvents, protocol.EventAuthRequired)
	assertHasEvent(t, authEvents, protocol.EventAuthResolved)
	finalAuth := finalTextOf(authEvents)
	if !strings.Contains(finalAuth, "yaaf-dev/yaaf") {
		t.Fatalf("expected GitHub repos returned after OAuth resume, got: %s", finalAuth)
	}

	// Verify encryption-at-rest in Vault (ciphertext does NOT contain raw token).
	ct, ok := env.vault.HasEncryptedRecord("carol", "github")
	if !ok {
		t.Fatalf("expected encrypted OAuth record for carol/github")
	}
	if strings.Contains(string(ct), env.sims.ValidAccessToken) {
		t.Fatalf("SECURITY FAILURE: raw access token found in vault ciphertext!")
	}
	// Verify external MCP server received the real injected Bearer token from the Go MCP Proxy.
	if env.sims.LastMCPAuthHeader != "Bearer "+env.sims.ValidAccessToken {
		t.Fatalf("expected MCP proxy to inject Bearer token, got %q", env.sims.LastMCPAuthHeader)
	}

	// --- Part B: HITL Tool Approval (Approve) ---
	runApprove := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": "Please create issue now"}, http.StatusAccepted)
	approveEvents := waitForRunCompletion(t, stream, runApprove["runId"].(string), func(ev protocol.CanonicalEvent) {
		if ev.Type == protocol.EventApprovalRequired {
			callID := ev.Payload["callId"].(string)
			go func() {
				env.postJSON("/v1/runs/"+ev.RunID+"/approvals/"+callID, map[string]any{
					"approved": true,
					"reason":   "LGTM",
				}, http.StatusOK)
			}()
		}
	})
	assertHasEvent(t, approveEvents, protocol.EventApprovalRequired)
	assertHasEvent(t, approveEvents, protocol.EventApprovalResolved)
	if !strings.Contains(finalTextOf(approveEvents), "Created GitHub issue #101") {
		t.Fatalf("expected GitHub issue creation after approval, got: %s", finalTextOf(approveEvents))
	}

	// --- Part C: HITL Tool Approval (Reject) ---
	issuesBefore := len(env.sims.CreatedIssues)
	runReject := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": "Please create issue again"}, http.StatusAccepted)
	rejectEvents := waitForRunCompletion(t, stream, runReject["runId"].(string), func(ev protocol.CanonicalEvent) {
		if ev.Type == protocol.EventApprovalRequired {
			callID := ev.Payload["callId"].(string)
			go func() {
				env.postJSON("/v1/runs/"+ev.RunID+"/approvals/"+callID, map[string]any{
					"approved": false,
					"reason":   "Code freeze active",
				}, http.StatusOK)
			}()
		}
	})
	if len(env.sims.CreatedIssues) != issuesBefore {
		t.Fatalf("SECURITY FAILURE: rejected tool still executed on remote MCP server!")
	}
	if !strings.Contains(finalTextOf(rejectEvents), "Code freeze active") {
		t.Fatalf("expected rejection reason reflected in response, got: %s", finalTextOf(rejectEvents))
	}
}

func TestE2E_ZeroSecretSandboxEnvironmentScrubbing(t *testing.T) {
	t.Setenv("YAAF_VAULT_SECRET", "SUPER_SECRET_VAULT_MASTER_KEY")
	t.Setenv("OAUTH_CLIENT_SECRET", "SUPER_SECRET_OAUTH_KEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SUPER_SECRET_AWS_KEY")

	tmp := tempDataDir(t)
	probeScript := filepath.Join(tmp, "probe-worker.mjs")
	script := `
import * as readline from "node:readline";
const rl = readline.createInterface({ input: process.stdin });
for await (const line of rl) {
  if (!line.trim()) continue;
  const leaked = Object.keys(process.env).filter(k =>
    k.includes("VAULT") || k.includes("OAUTH") || k.includes("AWS_SECRET")
  );
  process.stdout.write(JSON.stringify({
    type: "run.completed",
    payload: {
      finalText: JSON.stringify({
        isolated: process.env.YAAF_SANDBOX_ISOLATED,
        leaked,
      }),
    },
  }) + "\n");
  break;
}
`
	if err := os.WriteFile(probeScript, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}

	drv := &drivers.ProcessDriver{
		Entrypoints: drivers.HarnessEntrypointResolver{
			spec.HarnessPi: probeScript,
		},
	}
	var got string
	err := drv.ExecuteTurn(context.Background(), protocol.StartRunCommand{
		RunID:        "run_probe",
		ThreadID:     "thr_probe",
		WorkspaceDir: tmp,
		Agent: spec.AgentSpec{
			Runtime: spec.RuntimeSpec{Harness: spec.HarnessPi, Model: "probe"},
		},
	}, func(ev protocol.CanonicalEvent) {
		if ev.Type == protocol.EventRunCompleted {
			got, _ = ev.Payload["finalText"].(string)
		}
	})
	if err != nil {
		t.Fatalf("probe worker failed: %v", err)
	}
	var parsed struct {
		Isolated string   `json:"isolated"`
		Leaked   []string `json:"leaked"`
	}
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("decode probe output %q: %v", got, err)
	}
	if parsed.Isolated != "true" {
		t.Fatalf("expected YAAF_SANDBOX_ISOLATED=true, got %q", parsed.Isolated)
	}
	if len(parsed.Leaked) > 0 {
		t.Fatalf("SECURITY FAILURE: host secrets leaked into sandbox worker env: %v", parsed.Leaked)
	}
}

func assertHasEvent(t *testing.T, events []protocol.CanonicalEvent, evType string) {
	t.Helper()
	for _, ev := range events {
		if ev.Type == evType {
			return
		}
	}
	t.Fatalf("expected event %q in stream, got types: %v", evType, eventTypes(events))
}

func eventTypes(events []protocol.CanonicalEvent) []string {
	out := make([]string, 0, len(events))
	for _, e := range events {
		out = append(out, e.Type)
	}
	return out
}

func finalTextOf(events []protocol.CanonicalEvent) string {
	var deltas strings.Builder
	var completed string
	for _, ev := range events {
		if ev.Type == protocol.EventMessageDelta {
			if d, ok := ev.Payload["delta"].(string); ok {
				deltas.WriteString(d)
			}
		}
		if ev.Type == protocol.EventMessageCompleted {
			if s, ok := ev.Payload["text"].(string); ok && s != "" {
				completed = s
			}
		}
		if ev.Type == protocol.EventRunCompleted {
			if s, ok := ev.Payload["finalText"].(string); ok && s != "" {
				completed = s
			}
		}
	}
	if completed != "" {
		return completed
	}
	return deltas.String()
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
