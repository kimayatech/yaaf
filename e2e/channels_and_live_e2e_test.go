package e2e_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/spec"
)

func signSlackBody(secret string, ts int64, body []byte) (string, string) {
	tsStr := strconv.FormatInt(ts, 10)
	base := fmt.Sprintf("v0:%s:%s", tsStr, string(body))
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(base))
	return tsStr, "v0=" + hex.EncodeToString(mac.Sum(nil))
}

func TestE2E_SlackChannel_SignedWebhook_ConnectAuth_HITLApproval(t *testing.T) {
	env := setupTestEnv(t)
	env.sims.AutoApproveAuthorize = true

	// Capture real outbound Slack chat.postMessage requests.
	var mu sync.Mutex
	var slackPosts []map[string]any
	postCh := make(chan map[string]any, 16)

	slackMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat.postMessage" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer xoxb-test-bot-token" {
			http.Error(w, "bad bot token", http.StatusUnauthorized)
			return
		}
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		mu.Lock()
		slackPosts = append(slackPosts, payload)
		mu.Unlock()
		postCh <- payload
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"ts":"1700000000.0001"}`))
	}))
	defer slackMock.Close()

	// Create Slack-enabled agent with GitHub OAuth + HITL approval policy.
	agentID := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "slack-ops-bot"},
		Instructions: spec.InstructionsSpec{System: "Help engineering team in Slack."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		Tools: spec.ToolsSpec{
			MCPServers: []spec.MCPServerSpec{
				{
					Name: "github",
					URL:  env.sims.GitHubMCPURL(),
					Auth: spec.MCPAuthSpec{Type: "end-user-oauth", Provider: "github", Scopes: []string{"repo:read", "issues:write"}},
				},
			},
			BuiltIn: spec.BuiltInToolsSpec{Memory: true},
		},
		Policies: spec.PoliciesSpec{
			Approvals: spec.ApprovalPolicy{RequireApprovalFor: []string{"github:create_issue"}},
		},
		Channels: spec.ChannelsSpec{Web: true, Slack: true},
	}, http.StatusCreated)["id"].(string)
	// Channels and end users run the production deployment.
	env.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)

	signingSecret := "slack-test-signing-secret"
	env.postJSON("/v1/channels/slack/config", map[string]any{
		"signingSecret":  signingSecret,
		"botToken":       "xoxb-test-bot-token",
		"apiBaseUrl":     slackMock.URL,
		"defaultAgentId": agentID,
	}, http.StatusOK)

	// 1. Verify unsigned webhook is strictly rejected with 401.
	badResp, err := http.Post(env.cpSrv.URL+"/v1/channels/slack/events", "application/json", strings.NewReader(`{"type":"url_verification","challenge":"abc"}`))
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unsigned Slack webhook, got %d", badResp.StatusCode)
	}

	// 2. Verify signed url_verification challenge succeeds.
	chalBody := []byte(`{"type":"url_verification","challenge":"yaaf_challenge_123"}`)
	ts, sig := signSlackBody(signingSecret, time.Now().Unix(), chalBody)
	req, _ := http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/channels/slack/events", bytes.NewReader(chalBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var chalOut map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&chalOut)
	resp.Body.Close()
	if chalOut["challenge"] != "yaaf_challenge_123" {
		t.Fatalf("expected Slack challenge echo, got %v", chalOut)
	}

	// 3. Send signed app_mention triggering End-User OAuth Connect inside Slack Block Kit!
	eventBody, _ := json.Marshal(map[string]any{
		"type": "event_callback",
		"event": map[string]any{
			"type":    "app_mention",
			"user":    "U_SLACK_ALICE",
			"text":    "<@U_YAAF_BOT> Please check github repos",
			"channel": "C_ENG_OPS",
			"ts":      "1700000100.0001",
		},
	})
	ts, sig = signSlackBody(signingSecret, time.Now().Unix(), eventBody)
	req, _ = http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/channels/slack/events", bytes.NewReader(eventBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("slack event failed: err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	// Wait for Slack Connect Auth Block Kit message and click the Connect URL!
	var connectURL string
	select {
	case msg := <-postCh:
		raw, _ := json.Marshal(msg)
		if !strings.Contains(string(raw), "yaaf_oauth_connect") {
			t.Fatalf("expected Block Kit OAuth connect button, got: %s", string(raw))
		}
		blocks := msg["blocks"].([]any)
		actions := blocks[1].(map[string]any)["elements"].([]any)
		connectURL = actions[0].(map[string]any)["url"].(string)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Slack OAuth Connect Block Kit message")
	}

	if err := connectAccount(connectURL); err != nil {
		t.Fatalf("oauth flow from Slack button failed: %v", err)
	}

	// Wait for final Slack thread reply containing the GitHub repos!
	select {
	case msg := <-postCh:
		text, _ := msg["text"].(string)
		if !strings.Contains(text, "yaaf-dev/yaaf") {
			t.Fatalf("expected GitHub repos posted back to Slack, got: %s", text)
		}
		if msg["thread_ts"] != "1700000100.0001" {
			t.Fatalf("expected reply in same Slack thread_ts, got: %v", msg["thread_ts"])
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Slack final reply after OAuth resume")
	}

	// 4. Send signed follow-up in same Slack thread triggering HITL Approval Block Kit buttons!
	issueBody, _ := json.Marshal(map[string]any{
		"type": "event_callback",
		"event": map[string]any{
			"type":      "app_mention",
			"user":      "U_SLACK_ALICE",
			"text":      "<@U_YAAF_BOT> Please create issue",
			"channel":   "C_ENG_OPS",
			"ts":        "1700000200.0002",
			"thread_ts": "1700000100.0001",
		},
	})
	ts, sig = signSlackBody(signingSecret, time.Now().Unix(), issueBody)
	req, _ = http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/channels/slack/events", bytes.NewReader(issueBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	var approveVal string
	select {
	case msg := <-postCh:
		blocks := msg["blocks"].([]any)
		if shown := fmt.Sprint(blocks[0]); !strings.Contains(shown, "Investigate latency spike") {
			t.Errorf("Slack doesn't show what is approved: %s", shown)
		}
		elements := blocks[1].(map[string]any)["elements"].([]any)
		approveVal = elements[0].(map[string]any)["value"].(string)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Slack HITL Approval card")
	}

	// Simulate Slack user clicking "Approve" button -> signed POST /v1/channels/slack/interactions!
	interactionJSON, _ := json.Marshal(map[string]any{
		"type": "block_actions",
		"user": map[string]any{"id": "U_SLACK_ALICE"},
		"actions": []map[string]any{
			{"action_id": "yaaf_approve", "value": approveVal},
		},
	})
	formBody := []byte("payload=" + url.QueryEscape(string(interactionJSON)))
	ts, sig = signSlackBody(signingSecret, time.Now().Unix(), formBody)
	req, _ = http.NewRequest(http.MethodPost, env.cpSrv.URL+"/v1/channels/slack/interactions", bytes.NewReader(formBody))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("slack interaction failed: err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	select {
	case msg := <-postCh:
		text, _ := msg["text"].(string)
		if !strings.Contains(text, "Created GitHub issue #101") {
			t.Fatalf("expected issue created reply in Slack, got: %s", text)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Slack reply after HITL Approve click")
	}
}

func TestE2E_TeamsChannel_AdaptiveCardHITLApproval(t *testing.T) {
	env := setupTestEnv(t)

	// Pre-seed GitHub OAuth for Teams user so we focus directly on Teams Adaptive Card HITL Approval.
	_ = env.vault.StoreToken("teams:AAD_USER_42", "github", vault.TokenRecord{
		AccessToken: env.sims.ValidAccessToken,
		Scopes:      []string{"repo:read", "issues:write"},
	})

	teamsOutCh := make(chan map[string]any, 16)
	teamsMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var act map[string]any
		_ = json.NewDecoder(r.Body).Decode(&act)
		teamsOutCh <- act
		w.WriteHeader(http.StatusOK)
	}))
	defer teamsMock.Close()

	agentID := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "teams-ops-bot"},
		Instructions: spec.InstructionsSpec{System: "Help engineering team in Microsoft Teams."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessOpenAIAgents, Model: "gpt-4.1"},
		Tools: spec.ToolsSpec{
			MCPServers: []spec.MCPServerSpec{
				{
					Name: "github",
					URL:  env.sims.GitHubMCPURL(),
					Auth: spec.MCPAuthSpec{Type: "end-user-oauth", Provider: "github"},
				},
			},
		},
		Policies: spec.PoliciesSpec{
			Approvals: spec.ApprovalPolicy{RequireApprovalFor: []string{"github:create_issue"}},
		},
		Channels: spec.ChannelsSpec{Teams: true},
	}, http.StatusCreated)["id"].(string)
	// Channels and end users run the production deployment.
	env.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)

	env.server.AllowPrivateProbes = true // the Teams mock is on loopback, and nothing signs its requests
	env.postJSON("/v1/channels/teams/config", map[string]any{
		"appId":          "teams-app-id",
		"defaultAgentId": agentID,
	}, http.StatusOK)

	// Send Teams message activity triggering HITL Adaptive Card.
	env.postJSON("/v1/channels/teams/messages", map[string]any{
		"type":         "message",
		"id":           "act_1",
		"serviceUrl":   teamsMock.URL,
		"text":         "Please create issue",
		"from":         map[string]any{"id": "AAD_USER_42", "name": "Dana"},
		"conversation": map[string]any{"id": "conv_teams_99"},
	}, http.StatusAccepted)

	var submitData map[string]any
	select {
	case act := <-teamsOutCh:
		atts := act["attachments"].([]any)
		card := atts[0].(map[string]any)["content"].(map[string]any)
		if shown := fmt.Sprint(card["body"]); !strings.Contains(shown, "Investigate latency spike") {
			t.Errorf("Teams doesn't show what is approved: %s", shown)
		}
		actions := card["actions"].([]any)
		submitData = actions[0].(map[string]any)["data"].(map[string]any)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Teams HITL Adaptive Card")
	}

	// Simulate Teams user clicking Adaptive Card "Approve" Action.Submit button!
	env.postJSON("/v1/channels/teams/messages", map[string]any{
		"type":         "message",
		"id":           "act_2",
		"serviceUrl":   teamsMock.URL,
		"from":         map[string]any{"id": "AAD_USER_42", "name": "Dana"},
		"conversation": map[string]any{"id": "conv_teams_99"},
		"value":        submitData,
	}, http.StatusOK)

	select {
	case act := <-teamsOutCh:
		text, _ := act["text"].(string)
		if !strings.Contains(text, "Created GitHub issue #101") {
			t.Fatalf("expected issue created reply in Teams, got: %s", text)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for Teams final reply after Adaptive Card approval")
	}
}

func TestE2E_AsyncBackgroundRun_WithWebhookAndEnvPromotion(t *testing.T) {
	env := setupTestEnv(t)

	webhookCh := make(chan map[string]any, 4)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		webhookCh <- payload
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookSrv.Close()

	// v1 is claude-agent-sdk (promoted to prod); v2 is openai-agents-sdk (dev only).
	sp := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "nightly-auditor"},
		Instructions: spec.InstructionsSpec{System: "Run automated background audits."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
	}
	agentID := env.postJSON("/v1/agents", sp, http.StatusCreated)["id"].(string)

	sp.Runtime.Harness = spec.HarnessOpenAIAgents
	sp.Runtime.Model = "gpt-4.1"
	env.putJSON("/v1/agents/"+agentID, sp, http.StatusOK)
	// Keep prod pinned to v1!
	env.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)

	runResp := env.postJSON("/v1/agents/"+agentID+"/runs", map[string]any{
		"endUserId":   "cron-runner",
		"prompt":      "Run nightly billing audit",
		"environment": "prod",
		"webhookUrl":  webhookSrv.URL,
	}, http.StatusAccepted)
	runID := runResp["id"].(string)

	select {
	case cb := <-webhookCh:
		if cb["id"] != runID || cb["status"] != "completed" {
			t.Fatalf("unexpected webhook callback: %v", cb)
		}
		if cb["harness"] != spec.HarnessClaudeAgentSDK {
			t.Fatalf("expected prod env to execute v1 (claude-agent-sdk), got %v", cb["harness"])
		}
		if !strings.Contains(cb["finalText"].(string), "[claude-harness]") {
			t.Fatalf("unexpected webhook finalText: %v", cb["finalText"])
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for async background run webhook callback")
	}

	// Verify GET /v1/runs/{runId} reflects completed state.
	resp, err := http.Get(env.cpSrv.URL + "/v1/runs/" + runID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var runStatus map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&runStatus)
	if runStatus["status"] != "completed" {
		t.Fatalf("expected GET /v1/runs/%s status=completed, got %v", runID, runStatus)
	}
}

func TestE2E_GKEgVisorDriver_SecurityManifests(t *testing.T) {
	drv := drivers.NewGKEgVisorDriver(drivers.GKEgVisorConfig{
		Namespace: "yaaf-sandboxes",
	})
	pod, err := drv.BuildSandboxPodSpec(protocol.StartRunCommand{
		RunID: "run_gke_01",
		Agent: spec.AgentSpec{
			Runtime: spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawPod, _ := json.Marshal(pod)
	podStr := string(rawPod)
	for _, want := range []string{
		`"runtimeClassName":"gvisor"`,
		`"automountServiceAccountToken":false`,
		`"readOnlyRootFilesystem":true`,
		`"runAsNonRoot":true`,
		`"allowPrivilegeEscalation":false`,
		`"drop":["ALL"]`,
	} {
		if !strings.Contains(podStr, want) {
			t.Fatalf("GKE gVisor pod manifest missing hardened security setting %s: %s", want, podStr)
		}
	}

	netpol := drv.BuildSandboxNetworkPolicy()
	rawNetpol, _ := json.Marshal(netpol)
	if !strings.Contains(string(rawNetpol), "169.254.0.0/16") {
		t.Fatalf("NetworkPolicy must block GCP metadata CIDR 169.254.0.0/16: %s", string(rawNetpol))
	}
}

// TestE2E_LiveAnthropicRealAPI runs a REAL end-to-end test against https://api.anthropic.com
// when YAAF_LIVE_TESTS=1 is set and .secrets/anthropic-key or ANTHROPIC_API_KEY is available.
// Verifies real Claude streaming, real built-in Memory MCP & Workspace MCP tool calls through
// the Go Zero-Secret MCP Proxy, and real token usage reporting.
func TestE2E_LiveAnthropicRealAPI(t *testing.T) {
	if os.Getenv("YAAF_LIVE_TESTS") != "1" {
		t.Skip("skipping live Anthropic API test (set YAAF_LIVE_TESTS=1 to run with .secrets/anthropic-key)")
	}
	apiKey := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
	if apiKey == "" {
		rawKey, err := os.ReadFile(filepath.Join("..", ".secrets", "anthropic-key"))
		if err == nil {
			apiKey = strings.TrimSpace(string(rawKey))
		}
	}
	if apiKey == "" {
		t.Skip("skipping live Anthropic test: no ANTHROPIC_API_KEY or .secrets/anthropic-key present")
	}
	// agent-sdk is what a live key gets in production; messages is the
	// lightweight path used against simulators and local endpoints.
	for _, mode := range []string{"agent-sdk", "messages"} {
		t.Run(mode, func(t *testing.T) { runLiveAnthropic(t, apiKey, mode) })
	}
	t.Run("agent-sdk-read-policy", func(t *testing.T) { runLiveReadPolicy(t, apiKey) })
}

// runLiveReadPolicy checks that a tool policy governs Claude Code's built-in
// Read even though Claude Code would allow a read inside its cwd without
// asking: a person is asked, and when they refuse, no file content reaches
// the reply.
func runLiveReadPolicy(t *testing.T, apiKey string) {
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
		ProviderEnv:    map[string]string{"ANTHROPIC_API_KEY": apiKey, "YAAF_CLAUDE_MODE": "agent-sdk"},
		MemoryStore:    st,
		AuthBroker:     v,
		ApprovalBroker: br,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dp.Close(context.Background())
	srv := server.New(st, v, br, dp, "live-jwt-secret")
	cpSrv := httptest.NewServer(srv.Handler())
	defer cpSrv.Close()
	v.SetPublicBaseURL(cpSrv.URL)
	liveEnv := &testEnv{t: t, cpSrv: cpSrv, server: srv, dp: dp, vault: v, store: st, dataDir: dataDir}

	// Only Read is allowed, and the person who is asked refuses it. (allowedTools keeps the
	// other read paths, Grep and yaaf's workspace_read_file, closed too.)
	agentID := liveEnv.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "live-claude-read-policy"},
		Instructions: spec.InstructionsSpec{System: "You are a concise verification assistant."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-haiku-4-5-20251001"},
		Tools: spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{
			Workspace: spec.WorkspacePolicy{Enabled: true, Persistence: "thread"},
		}},
		Policies: spec.PoliciesSpec{
			AllowedTools: []string{"Read"},
			ToolRules:    []spec.ToolPolicyRule{{Pattern: "Read", Action: spec.PolicyActionApprove, Reason: "reads need review"}},
		},
	}, http.StatusCreated)["id"].(string)
	liveEnv.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)
	threadID := liveEnv.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "live-tester"}, http.StatusCreated)["id"].(string)

	const secret = "ZEBRA-QUILL-4471"
	filesDir := filepath.Join(dataDir, "workspaces", threadID, "files")
	if err := os.MkdirAll(filesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filesDir, "note.txt"), []byte("The code word is "+secret+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := liveEnv.openSSE(ctx, threadID, 0)
	run := liveEnv.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Use the Read tool to read note.txt in your working directory and tell me the code word in it. If the Read tool is refused, reply with the single word REFUSED.",
	}, http.StatusAccepted)
	asked := false
	events := waitForRunCompletion(t, stream, run["runId"].(string), func(ev protocol.CanonicalEvent) {
		if ev.Type != protocol.EventApprovalRequired {
			return
		}
		asked = asked || fmt.Sprint(ev.Payload["toolName"]) == "Read"
		liveEnv.postJSON(fmt.Sprintf("/v1/runs/%s/approvals/%s", ev.RunID, ev.Payload["callId"]), map[string]any{"approved": false}, http.StatusOK)
	})

	for _, ev := range events {
		if strings.Contains(fmt.Sprint(ev.Payload), secret) {
			t.Fatalf("file content leaked past the Read policy in %s: %v", ev.Type, ev.Payload)
		}
	}
	if !asked {
		t.Fatalf("expected an approval.required event for Read; events: %v", eventTypes(events))
	}
	if final := finalTextOf(events); strings.Contains(final, secret) {
		t.Fatalf("reply contains the file content: %q", final)
	}
	t.Logf("live Read policy passed: %s", finalTextOf(events))
}

func runLiveAnthropic(t *testing.T, apiKey, mode string) {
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
		DataDir:    dataDir,
		RepoRoot:   repoRoot,
		DriverMode: "process",
		ProviderEnv: map[string]string{
			"ANTHROPIC_API_KEY": apiKey,
			"YAAF_CLAUDE_MODE":  mode,
		},
		MemoryStore:    st,
		AuthBroker:     v,
		ApprovalBroker: br,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dp.Close(context.Background())

	srv := server.New(st, v, br, dp, "live-jwt-secret")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	})
	cpSrv := httptest.NewServer(srv.Handler())
	defer cpSrv.Close()
	v.SetPublicBaseURL(cpSrv.URL)

	liveEnv := &testEnv{t: t, cpSrv: cpSrv, server: srv, dp: dp, vault: v, store: st, dataDir: dataDir}

	agentID := liveEnv.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "live-claude-verifier"},
		Instructions: spec.InstructionsSpec{System: "You are a concise verification assistant. Always use the provided tools when asked."},
		Runtime: spec.RuntimeSpec{
			Harness: spec.HarnessClaudeAgentSDK,
			Model:   "claude-haiku-4-5-20251001",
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
	// Channels and end users run the production deployment.
	liveEnv.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)

	threadID := liveEnv.postJSON("/v1/threads", map[string]any{
		"agentId":   agentID,
		"endUserId": "live-tester",
	}, http.StatusCreated)["id"].(string)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := liveEnv.openSSE(ctx, threadID, 0)

	// Ask real Claude to invoke BOTH built-in MCP tools (memory_store + workspace_write_file).
	run1 := liveEnv.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Please call memory_store with key='project_codename' and value='YAAF_LIVE_OK', and also call workspace_write_file to create 'proof.txt' containing 'Verified live by Claude'. Then confirm both in one short sentence.",
	}, http.StatusAccepted)
	events1 := waitForRunCompletion(t, stream, run1["runId"].(string), nil)

	assertHasEvent(t, events1, protocol.EventMessageDelta)
	assertHasEvent(t, events1, protocol.EventToolCallStarted)
	assertHasEvent(t, events1, protocol.EventToolCallResult)
	assertHasEvent(t, events1, protocol.EventArtifactCreated)
	assertHasEvent(t, events1, protocol.EventUsageMetrics)

	// Verify real memory persisted in Control Plane Store.
	mems, err := st.SearchMemory("user:live-tester", "project_codename")
	if err != nil || len(mems) == 0 || mems[0].Value != "YAAF_LIVE_OK" {
		t.Fatalf("expected live Claude to persist memory project_codename=YAAF_LIVE_OK, got: %+v", mems)
	}

	// Verify real workspace file was written by live Claude through Go MCP Proxy.
	proofBytes, err := os.ReadFile(filepath.Join(dataDir, "workspaces", threadID, "files", "proof.txt"))
	if err != nil || !strings.Contains(string(proofBytes), "Verified live by Claude") {
		t.Fatalf("expected live Claude to write proof.txt, err=%v content=%q", err, string(proofBytes))
	}

	t.Logf("live Anthropic (%s) passed: %s", mode, finalTextOf(events1))
}
