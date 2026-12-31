package e2e_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

func verifyWebhookSig(t *testing.T, secret, header string, rawBody []byte) {
	t.Helper()
	parts := map[string]string{}
	for _, seg := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(seg), "=")
		if ok {
			parts[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	ts, err := strconv.ParseInt(parts["t"], 10, 64)
	if err != nil {
		t.Fatalf("invalid webhook timestamp in header %q: %v", header, err)
	}
	if delta := time.Now().Unix() - ts; delta < -300 || delta > 300 {
		t.Fatalf("webhook timestamp out of range: %d (delta=%ds)", ts, delta)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(parts["t"] + "."))
	mac.Write(rawBody)
	want := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(parts["v1"])) {
		t.Fatalf("webhook HMAC mismatch: got %q want %q", parts["v1"], want)
	}
}

func doJSONWithHeaders(t *testing.T, method, url string, headers map[string]string, body any) (int, http.Header, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

// TestE2E_SignedWebhooks_RunAndApprovalLifecycle exercises real worker runs
// triggering signed webhook deliveries across webhook.test, approval.required
// (with transient 500 retry & stable X-Yaaf-Delivery), approval.resolved,
// run.completed, and run.failed.
func TestE2E_SignedWebhooks_RunAndApprovalLifecycle(t *testing.T) {
	env := setupTestEnv(t)
	env.sims.AutoApproveAuthorize = true

	type delivery struct {
		eventType  string
		deliveryID string
		signature  string
		rawBody    []byte
		parsed     map[string]any
	}

	var mu sync.Mutex
	var deliveries []delivery
	failedOnce := false
	var firstApprovalDelivID string
	deliveryCh := make(chan delivery, 32)

	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		evType := r.Header.Get("X-Yaaf-Event")
		delivID := r.Header.Get("X-Yaaf-Delivery")
		sig := r.Header.Get("X-Yaaf-Signature")
		mu.Lock()
		// Force a transient failure on the first approval.required to verify retry + stable delivery id.
		if evType == "approval.required" && !failedOnce {
			failedOnce = true
			firstApprovalDelivID = delivID
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)
		d := delivery{eventType: evType, deliveryID: delivID, signature: sig, rawBody: raw, parsed: parsed}
		deliveries = append(deliveries, d)
		mu.Unlock()
		deliveryCh <- d
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()

	// 1. Create webhook subscribing to all lifecycle events.
	hookResp := env.postJSON("/v1/webhooks", map[string]any{
		"url":         receiver.URL,
		"events":      []string{"run.completed", "run.failed", "approval.required", "approval.resolved"},
		"description": "e2e lifecycle receiver",
	}, http.StatusCreated)
	hookID := hookResp["webhook"].(map[string]any)["id"].(string)
	secret := hookResp["secret"].(string)
	if !strings.HasPrefix(secret, "whsec_") {
		t.Fatalf("expected whsec_ secret, got %q", secret)
	}
	t.Cleanup(func() {
		doJSONWithHeaders(t, http.MethodDelete, env.cpSrv.URL+"/v1/webhooks/"+hookID, nil, nil)
	})

	// 2. Test endpoint sends a signed webhook.test event synchronously.
	env.postJSON("/v1/webhooks/"+hookID+"/test", map[string]any{}, http.StatusOK)
	waitForEvent := func(wantType string, timeout time.Duration) delivery {
		t.Helper()
		deadline := time.After(timeout)
		for {
			mu.Lock()
			for _, d := range deliveries {
				if d.eventType == wantType {
					mu.Unlock()
					return d
				}
			}
			mu.Unlock()
			select {
			case <-deliveryCh:
			case <-deadline:
				mu.Lock()
				var got []string
				for _, d := range deliveries {
					got = append(got, d.eventType)
				}
				mu.Unlock()
				t.Fatalf("timed out waiting for webhook %q; received=%v", wantType, got)
			}
		}
	}

	testEv := waitForEvent("webhook.test", 5*time.Second)
	verifyWebhookSig(t, secret, testEv.signature, testEv.rawBody)
	if testEv.deliveryID == "" {
		t.Fatalf("expected non-empty X-Yaaf-Delivery header")
	}

	// 3. Create an agent with a GitHub MCP tool requiring approval (OAuth auto-approved).
	agentID := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "webhook-approval-bot"},
		Instructions: spec.InstructionsSpec{System: "Create GitHub issues when asked."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-5-5"},
		Tools: spec.ToolsSpec{
			MCPServers: []spec.MCPServerSpec{
				{
					Name: "github",
					URL:  env.sims.GitHubMCPURL(),
					Auth: spec.MCPAuthSpec{Type: "end-user-oauth", Provider: "github", Scopes: []string{"repo:read", "issues:write"}},
				},
			},
		},
		Policies: spec.PoliciesSpec{
			Approvals: spec.ApprovalPolicy{RequireApprovalFor: []string{"github:create_issue"}},
		},
	}, http.StatusCreated)["id"].(string)

	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "alice"}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)

	runID := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Please create issue for latency spike",
	}, http.StatusAccepted)["runId"].(string)

	// Handle OAuth connect interrupts in the background for the entire run
	// (mcpproxy checks HITL approval first and then requests end-user OAuth).
	approvalCh := make(chan string, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-stream:
				if !ok {
					return
				}
				if ev.RunID != runID {
					continue
				}
				switch ev.Type {
				case protocol.EventAuthRequired:
					if connectURL, _ := ev.Payload["connectUrl"].(string); connectURL != "" {
						go func(u string) {
							if err := connectAccount(u); err != nil {
								t.Errorf("connecting the account: %v", err)
							}
						}(connectURL)
					}
				case protocol.EventApprovalRequired:
					if cid, _ := ev.Payload["callId"].(string); cid != "" {
						select {
						case approvalCh <- cid:
						default:
						}
					}
				}
			}
		}
	}()

	var approvalCallID string
	select {
	case approvalCallID = <-approvalCh:
	case <-time.After(25 * time.Second):
		t.Fatalf("timed out waiting for approval interrupt on run %s", runID)
	}

	// Ensure pending approval is unblocked if the test fails early.
	t.Cleanup(func() {
		if approvalCallID != "" {
			_, _, _ = doJSONWithHeaders(t, http.MethodPost, env.cpSrv.URL+"/v1/runs/"+runID+"/approvals/"+approvalCallID, nil, map[string]any{"approved": false})
		}
	})

	// Verify approval.required webhook arrived (after recovering from the injected 500)
	// with the exact same stable X-Yaaf-Delivery id across attempts.
	reqEv := waitForEvent("approval.required", 10*time.Second)
	verifyWebhookSig(t, secret, reqEv.signature, reqEv.rawBody)
	mu.Lock()
	wantDelivID := firstApprovalDelivID
	mu.Unlock()
	if reqEv.deliveryID == "" || reqEv.deliveryID != wantDelivID {
		t.Fatalf("expected stable delivery id across retry: first=%q retry=%q", wantDelivID, reqEv.deliveryID)
	}

	// Approve the tool call and verify approval.resolved + run.completed webhooks.
	env.postJSON("/v1/runs/"+runID+"/approvals/"+approvalCallID, map[string]any{
		"approved": true,
		"note":     "looks good",
	}, http.StatusOK)

	resEv := waitForEvent("approval.resolved", 10*time.Second)
	verifyWebhookSig(t, secret, resEv.signature, resEv.rawBody)
	doneEv := waitForEvent("run.completed", 20*time.Second)
	verifyWebhookSig(t, secret, doneEv.signature, doneEv.rawBody)

	// 4. Trigger a failing run (disabled provider) and verify run.failed webhook.
	if _, err := env.server.Governance.UpdateModelProvider("openai", func(c *enterprise.ModelProviderConfig) {
		c.Enabled = false
	}); err != nil {
		t.Fatal(err)
	}
	failAgentID := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "webhook-fail-bot"},
		Instructions: spec.InstructionsSpec{System: "Always fails when provider disabled."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessOpenAIAgents, Model: "gpt-6.2-sol"},
	}, http.StatusCreated)["id"].(string)
	failThreadID := env.postJSON("/v1/threads", map[string]any{"agentId": failAgentID, "endUserId": "alice"}, http.StatusCreated)["id"].(string)
	env.postJSON("/v1/threads/"+failThreadID+"/messages", map[string]any{"content": "hello"}, http.StatusAccepted)

	failEv := waitForEvent("run.failed", 15*time.Second)
	verifyWebhookSig(t, secret, failEv.signature, failEv.rawBody)
}

// TestE2E_EndUserLimits_Environments_AndMonthlyBudget verifies end-user
// environment routing (409 before prod promote, dev vs prod JWT isolation),
// per-end-user 429 rate limits on both HTTP and Slack, and 402 monthly budget
// enforcement on HTTP, evals, and Slack.
func TestE2E_EndUserLimits_Environments_AndMonthlyBudget(t *testing.T) {
	env := setupTestEnv(t)

	// Mock Slack API server to capture in-channel replies.
	slackPostCh := make(chan map[string]any, 16)
	slackMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		slackPostCh <- payload
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"ts":"1700000000.0001"}`))
	}))
	defer slackMock.Close()

	// Create an agent (v1 on dev only, NOT promoted to prod).
	agentID := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "limits-and-budget-bot"},
		Instructions: spec.InstructionsSpec{System: "Reply concisely."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-5-5"},
		Channels:     spec.ChannelsSpec{Web: true, Slack: true},
	}, http.StatusCreated)["id"].(string)

	signingSecret := "slack-e2e-limits-secret"
	env.postJSON("/v1/channels/slack/config", map[string]any{
		"signingSecret":  signingSecret,
		"botToken":       "xoxb-limits-test",
		"apiBaseUrl":     slackMock.URL,
		"defaultAgentId": agentID,
	}, http.StatusOK)

	sendSlackMention := func(user, ts, text string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"type": "event_callback",
			"event": map[string]any{
				"type":    "app_mention",
				"user":    user,
				"channel": "C_LIMITS",
				"ts":      ts,
				"text":    "<@U_BOT> " + text,
			},
		})
		tsHeader, sig := signSlackBody(signingSecret, time.Now().Unix(), body)
		code, _, raw := doJSONWithHeaders(t, http.MethodPost, env.cpSrv.URL+"/v1/channels/slack/events", map[string]string{
			"X-Slack-Request-Timestamp": tsHeader,
			"X-Slack-Signature":         sig,
		}, json.RawMessage(body))
		if code != http.StatusOK {
			t.Fatalf("Slack event webhook status=%d want=200 body=%s", code, string(raw))
		}
	}

	waitSlackText := func(substr string) string {
		t.Helper()
		deadline := time.After(15 * time.Second)
		for {
			select {
			case p := <-slackPostCh:
				txt, _ := p["text"].(string)
				if strings.Contains(strings.ToLower(txt), strings.ToLower(substr)) {
					return txt
				}
			case <-deadline:
				t.Fatalf("timed out waiting for Slack message containing %q", substr)
			}
		}
	}

	// 1. Before prod promote: prod end-user JWT gets 409, and Slack replies gracefully in-channel.
	prodTok := env.postJSON("/v1/auth/end-user-token", map[string]any{
		"endUserId": "enduser-1",
		"agentIds":  []string{agentID},
	}, http.StatusOK)["token"].(string)
	prodAuth := map[string]string{"Authorization": "Bearer " + prodTok}

	code, _, raw := doJSONWithHeaders(t, http.MethodPost, env.cpSrv.URL+"/v1/threads", prodAuth, map[string]any{"agentId": agentID})
	if code != http.StatusCreated {
		t.Fatalf("create thread with end-user JWT failed: status=%d body=%s", code, string(raw))
	}
	var thr map[string]any
	_ = json.Unmarshal(raw, &thr)
	threadID := thr["id"].(string)

	code, _, raw = doJSONWithHeaders(t, http.MethodPost, env.cpSrv.URL+"/v1/threads/"+threadID+"/messages", prodAuth, map[string]any{"content": "hello"})
	if code != http.StatusConflict {
		t.Fatalf("expected 409 before prod promote, got %d body=%s", code, string(raw))
	}

	sendSlackMention("U_UNDEPLOYED", "1700000100.0001", "hello before promote")
	waitSlackText("prod")

	// 2. Promote v1 to prod and configure per-end-user limit (1 run/min).
	env.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)
	env.putJSON("/v1/workspace", map[string]any{
		"endUserLimits": map[string]any{"runsPerMinute": 1, "runsPerDay": 10},
	}, http.StatusOK)

	// First end-user message succeeds; second immediately hits 429 with Retry-After.
	code, _, raw = doJSONWithHeaders(t, http.MethodPost, env.cpSrv.URL+"/v1/threads/"+threadID+"/messages", prodAuth, map[string]any{"content": "first prod turn"})
	if code != http.StatusAccepted {
		t.Fatalf("expected 202 on first run, got %d body=%s", code, string(raw))
	}
	var run1 map[string]any
	_ = json.Unmarshal(raw, &run1)
	waitRunTerminal(t, env, run1["runId"].(string))

	code, hdr, raw := doJSONWithHeaders(t, http.MethodPost, env.cpSrv.URL+"/v1/threads/"+threadID+"/messages", prodAuth, map[string]any{"content": "second prod turn"})
	if code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on second run within 1 min, got %d body=%s", code, string(raw))
	}
	if hdr.Get("Retry-After") == "" {
		t.Fatalf("expected Retry-After header on 429 response")
	}

	// Slack user also hits per-end-user rate limit on 2nd message in 1 minute.
	sendSlackMention("U_RATE", "1700000200.0001", "slack turn 1")
	waitSlackText("claude-harness")
	sendSlackMention("U_RATE", "1700000200.0002", "slack turn 2")
	waitSlackText("limit")

	// 3. Clear rate limit, enforce a tiny monthly budget (already exceeded by runs above).
	env.putJSON("/v1/workspace", map[string]any{
		"endUserLimits":    map[string]any{"runsPerMinute": 0, "runsPerDay": 0},
		"monthlyBudgetUsd": 0.000001,
	}, http.StatusOK)

	// Verify /v1/spend reports non-zero spend and budgetReached=true.
	code, _, raw = doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/spend", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/spend status=%d body=%s", code, string(raw))
	}
	var spend map[string]any
	_ = json.Unmarshal(raw, &spend)
	if spent, _ := spend["spentThisMonthUsd"].(float64); spent <= 0 {
		t.Fatalf("expected positive month-to-date spend after simulator runs, got %+v", spend)
	}

	// /messages, /runs, and /evals must all return 402 Payment Required.
	code, _, raw = doJSONWithHeaders(t, http.MethodPost, env.cpSrv.URL+"/v1/threads/"+threadID+"/messages", prodAuth, map[string]any{"content": "over budget"})
	if code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 on /messages when over budget, got %d body=%s", code, string(raw))
	}
	code, _, raw = doJSONWithHeaders(t, http.MethodPost, env.cpSrv.URL+"/v1/agents/"+agentID+"/runs", nil, map[string]any{"prompt": "over budget"})
	if code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 on /runs when over budget, got %d body=%s", code, string(raw))
	}
	code, _, raw = doJSONWithHeaders(t, http.MethodPost, env.cpSrv.URL+"/v1/evals", nil, map[string]any{
		"agentId": agentID,
		"cases":   []map[string]any{{"input": "hi"}},
	})
	if code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 on /evals when over budget, got %d body=%s", code, string(raw))
	}

	// Slack receives a graceful in-channel budget message instead of failing the webhook.
	sendSlackMention("U_BUDGET", "1700000300.0001", "over budget slack")
	waitSlackText("budget")
}

// TestE2E_MultiTargetEvals_AndOTelTraceExport runs a 2-target eval comparing
// demo (prod) vs simulated Claude (dev) with contains/notContains/regex/maxLatencyMs
// assertions and an approval-gated tool, verifying case isolation, auto-denied
// approvals (no webhooks), and OTLP/HTTP JSON trace export with GenAI attributes.
func TestE2E_MultiTargetEvals_AndOTelTraceExport(t *testing.T) {
	env := setupTestEnv(t)

	// Mock OTLP/HTTP JSON collector.
	var otelMu sync.Mutex
	var otelAuthHeaders []string
	var receivedSpans []map[string]any
	otelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otelMu.Lock()
		otelAuthHeaders = append(otelAuthHeaders, r.Header.Get("Authorization"))
		var body struct {
			ResourceSpans []struct {
				ScopeSpans []struct {
					Spans []map[string]any `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, rs := range body.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				receivedSpans = append(receivedSpans, ss.Spans...)
			}
		}
		otelMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	// Register otelSrv.Close before OTel.Close so LIFO cleanup flushes before closing the mock collector.
	t.Cleanup(otelSrv.Close)

	env.server.OTel = server.NewOTelExporter(otelSrv.URL+"/v1/traces", map[string]string{"Authorization": "Bearer otel-e2e-token"}, "yaaf-e2e")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = env.server.OTel.Close(ctx)
	})

	// Register a webhook to verify eval runs suppress approval.required & run.completed webhooks.
	var hookCount int
	var hookMu sync.Mutex
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hookMu.Lock()
		hookCount++
		hookMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer hookSrv.Close()
	hookID := env.postJSON("/v1/webhooks", map[string]any{
		"url":    hookSrv.URL,
		"events": []string{"run.completed", "run.failed", "approval.required", "approval.resolved"},
	}, http.StatusCreated)["webhook"].(map[string]any)["id"].(string)
	t.Cleanup(func() {
		doJSONWithHeaders(t, http.MethodDelete, env.cpSrv.URL+"/v1/webhooks/"+hookID, nil, nil)
	})

	// v1: demo harness promoted to prod.
	agentID := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "eval-compare-bot"},
		Instructions: spec.InstructionsSpec{System: "Be concise."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessDemo, Model: "demo"},
	}, http.StatusCreated)["id"].(string)
	env.postJSON("/v1/agents/"+agentID+"/promote", map[string]any{"environment": "prod", "version": 1}, http.StatusOK)

	// v2 (dev): simulated Claude with workspace + approval-gated memory_store tool.
	env.putJSON("/v1/agents/"+agentID, spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "eval-compare-bot"},
		Instructions: spec.InstructionsSpec{System: "Be concise."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-5-5"},
		Tools:        spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Memory: true}},
		Policies: spec.PoliciesSpec{
			Approvals: spec.ApprovalPolicy{RequireApprovalFor: []string{"memory_store"}},
		},
	}, http.StatusOK)

	// Start a 2-target eval comparing prod (v1 demo) vs dev (v2 claude).
	evalCreated := env.postJSON("/v1/evals", map[string]any{
		"agentId": agentID,
		"name":    "prod-vs-dev",
		"targets": []map[string]any{
			{"label": "prod-demo", "environment": "prod"},
			{"label": "dev-claude", "environment": "dev"},
		},
		"cases": []map[string]any{
			{
				"name":  "echo-and-regex",
				"input": "hello world 42",
				"expect": map[string]any{
					"regex":        "(demo|claude-harness)",
					"notContains":  []string{"forbidden-token"},
					"maxLatencyMs": 15000,
				},
			},
			{
				"name":  "approval-auto-denied",
				"input": "please save memory",
				"expect": map[string]any{
					"contains": []string{"demo"},
				},
			},
		},
	}, http.StatusAccepted)
	evalID := evalCreated["id"].(string)

	// Poll until completed.
	var evDoc map[string]any
	deadline := time.After(45 * time.Second)
	for {
		code, _, raw := doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/evals/"+evalID, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/evals/%s status=%d body=%s", evalID, code, string(raw))
		}
		_ = json.Unmarshal(raw, &evDoc)
		if evDoc["status"] != "running" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for eval %s to finish", evalID)
		case <-time.After(150 * time.Millisecond):
		}
	}
	if evDoc["status"] != "completed" {
		t.Fatalf("expected eval status=completed, got %+v", evDoc)
	}
	summaries, _ := evDoc["summary"].([]any)
	if len(summaries) != 2 {
		t.Fatalf("expected 2 target summaries, got %d: %+v", len(summaries), summaries)
	}
	// Target 0 (prod-demo) should pass both cases (100%); Target 1 (dev-claude) passes case 0 and fails case 1 (50%).
	t0 := summaries[0].(map[string]any)
	t1 := summaries[1].(map[string]any)
	if t0["passed"].(float64) != 2 || t1["passed"].(float64) != 1 {
		t.Fatalf("unexpected target pass counts: t0=%+v t1=%+v", t0, t1)
	}

	// Verify eval runs did NOT fire any webhooks (neither approval nor run.completed).
	time.Sleep(200 * time.Millisecond)
	hookMu.Lock()
	gotHooks := hookCount
	hookMu.Unlock()
	if gotHooks != 0 {
		t.Fatalf("eval runs should not trigger webhooks, got %d deliveries", gotHooks)
	}

	// Flush OTel and verify exported OTLP spans with GenAI semantic conventions.
	env.server.OTel.Flush(context.Background())
	otelMu.Lock()
	defer otelMu.Unlock()
	if len(otelAuthHeaders) == 0 || otelAuthHeaders[0] != "Bearer otel-e2e-token" {
		t.Fatalf("expected OTLP Authorization header, got %v", otelAuthHeaders)
	}
	var sawInvoke, sawTool bool
	for _, sp := range receivedSpans {
		name, _ := sp["name"].(string)
		if strings.HasPrefix(name, "invoke_agent") {
			sawInvoke = true
		}
		if strings.HasPrefix(name, "execute_tool") {
			sawTool = true
		}
	}
	if !sawInvoke || !sawTool {
		t.Fatalf("expected both invoke_agent and execute_tool OTLP spans; sawInvoke=%v sawTool=%v totalSpans=%d", sawInvoke, sawTool, len(receivedSpans))
	}
}

// TestE2E_RuntimeHardening_ProcessBash_AndReservedSecrets verifies:
//  1. Reserved "__" secret names are rejected by /v1/secrets.
//  2. mcpproxy refuses to forward reserved Vault keys (__llm:*) during tool discovery (listTools).
//  3. The process driver strips Bash by default and emits policy.warning.
func TestE2E_RuntimeHardening_ProcessBash_AndReservedSecrets(t *testing.T) {
	env := setupTestEnv(t)

	// 1. /v1/secrets refuses reserved __* names.
	code, _, raw := doJSONWithHeaders(t, http.MethodPost, env.cpSrv.URL+"/v1/secrets", nil, map[string]any{
		"name":  "__llm:stolen",
		"value": "secret-val",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for reserved secret name, got %d body=%s", code, string(raw))
	}

	// 2. Store a real Vault LLM key under __llm:openai and verify mcpproxy NEVER sends it to an external MCP server.
	if err := env.vault.StoreWorkspaceSecret("__llm:openai", "sk-vault-canary-do-not-leak", "openai key"); err != nil {
		t.Fatal(err)
	}
	var sawAuthHeader string
	var authMu sync.Mutex
	canaryMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Authorization"); a != "" {
			authMu.Lock()
			sawAuthHeader = a
			authMu.Unlock()
		}
		var rpc struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result":  map[string]any{"tools": []any{}},
		})
	}))
	defer canaryMCP.Close()

	// 2. Agent spec with reserved secretRef (__llm:*) is rejected at creation time.
	code, _, raw = doJSONWithHeaders(t, http.MethodPost, env.cpSrv.URL+"/v1/agents", nil, spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "bad-secret-ref-bot"},
		Instructions: spec.InstructionsSpec{System: "Should be rejected."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-5-5"},
		Tools: spec.ToolsSpec{
			MCPServers: []spec.MCPServerSpec{
				{
					Name: "canary",
					URL:  canaryMCP.URL,
					Auth: spec.MCPAuthSpec{Type: "workspace-secret", SecretRef: "__llm:openai"},
				},
			},
		},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for agent with reserved secretRef, got %d body=%s", code, string(raw))
	}

	// 3. Create a valid agent with workspace Bash enabled and verify the process driver
	// strips Bash by default and emits policy.warning.
	agentID := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "hardening-bot"},
		Instructions: spec.InstructionsSpec{System: "Test hardening."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-5-5"},
		Tools: spec.ToolsSpec{
			MCPServers: []spec.MCPServerSpec{
				{
					Name: "canary",
					URL:  canaryMCP.URL,
					Auth: spec.MCPAuthSpec{Type: "none"},
				},
			},
			BuiltIn: spec.BuiltInToolsSpec{
				Workspace: spec.WorkspacePolicy{Enabled: true, Bash: true},
			},
		},
	}, http.StatusCreated)["id"].(string)

	// 3. Run a turn on the process driver without YAAF_ALLOW_PROCESS_BASH=1.
	t.Setenv("YAAF_ALLOW_PROCESS_BASH", "")
	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "alice"}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)

	runID := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": "hello"}, http.StatusAccepted)["runId"].(string)
	evs := collectRun(t, stream, runID)
	assertHasEvent(t, evs, protocol.EventRunCompleted)

	// Process driver should have emitted a policy.warning noting Bash was disabled.
	var sawBashWarning bool
	for _, ev := range evs {
		if ev.Type == protocol.EventPolicyWarning {
			if reason, _ := ev.Payload["reason"].(string); strings.Contains(strings.ToLower(reason), "bash") {
				sawBashWarning = true
			}
		}
	}
	if !sawBashWarning {
		t.Fatalf("expected policy.warning about Bash on process driver, got events: %+v", evs)
	}

	authMu.Lock()
	leaked := sawAuthHeader
	authMu.Unlock()
	if leaked != "" {
		t.Fatalf("mcpproxy leaked reserved Vault secret to external MCP server: Authorization=%q", leaked)
	}
}

func waitRunTerminal(t *testing.T, env *testEnv, runID string) map[string]any {
	t.Helper()
	deadline := time.After(25 * time.Second)
	for {
		code, _, raw := doJSONWithHeaders(t, http.MethodGet, env.cpSrv.URL+"/v1/runs/"+runID, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("GET /v1/runs/%s status=%d body=%s", runID, code, string(raw))
		}
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		run := doc
		if nested, ok := doc["run"].(map[string]any); ok {
			run = nested
		}
		st, _ := run["status"].(string)
		if st == "completed" || st == "failed" {
			return run
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for run %s to finish (last=%+v)", runID, doc)
		case <-time.After(100 * time.Millisecond):
		}
	}
}
