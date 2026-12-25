package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/spec"
)

func TestE2E_HyperscalerRuntimeDrivers_AWS_GCP_Azure(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}

	// Real HTTP protocol simulators for AWS Bedrock AgentCore, GCP Vertex Agent Engine, and Azure AI Foundry.
	var seenAWSHeader, seenGCPAuth, seenAzureKey bool
	hyperSim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		var tag string
		switch {
		case strings.Contains(r.URL.Path, "/runtimes/") && strings.HasSuffix(r.URL.Path, "/invocations"):
			if r.Header.Get("X-Amzn-Bedrock-AgentCore-Runtime-Session-Id") != "" &&
				r.Header.Get("Authorization") == "Bearer aws-sim-token" {
				seenAWSHeader = true
			}
			tag = "aws-bedrock-agentcore"

		case strings.Contains(r.URL.Path, "/reasoningEngines/") && strings.HasSuffix(r.URL.Path, ":streamQuery"):
			if r.Header.Get("Authorization") == "Bearer gcp-sim-token" {
				seenGCPAuth = true
			}
			tag = "gcp-vertex-agent-engine"

		case strings.Contains(r.URL.Path, "/agents/") && strings.HasSuffix(r.URL.Path, "/runs"):
			if r.Header.Get("api-key") == "azure-sim-key" {
				seenAzureKey = true
			}
			tag = "azure-ai-foundry"

		default:
			http.NotFound(w, r)
			return
		}

		emit := func(ev protocol.CanonicalEvent) {
			b, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", string(b))
			if flusher != nil {
				flusher.Flush()
			}
		}

		finalMsg := fmt.Sprintf("[%s] Executed portable yaaf agent cleanly", tag)
		emit(protocol.CanonicalEvent{Type: protocol.EventMessageDelta, Payload: map[string]any{"delta": finalMsg}})
		emit(protocol.CanonicalEvent{Type: protocol.EventUsageMetrics, Payload: map[string]any{"inputTokens": 30, "outputTokens": 12}})
		emit(protocol.CanonicalEvent{Type: protocol.EventRunCompleted, Payload: map[string]any{"finalText": finalMsg}})
	}))
	defer hyperSim.Close()

	cases := []struct {
		mode       string
		wantDriver string
		wantTag    string
	}{
		{"bedrock-agentcore", "aws-bedrock-agentcore", "[aws-bedrock-agentcore]"},
		{"vertex-agent-engine", "gcp-vertex-agent-engine", "[gcp-vertex-agent-engine]"},
		{"azure-foundry", "azure-ai-foundry", "[azure-ai-foundry]"},
	}

	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			dataDir := tempDataDir(t)
			st, _ := store.New(dataDir)
			v := vault.New("hyper-secret", "")
			br := broker.New()
			dp, err := dataplane.New(dataplane.Config{
				DataDir:    dataDir,
				RepoRoot:   repoRoot,
				DriverMode: tc.mode,
				HyperscalerCfg: drivers.HyperscalerConfig{
					AWSRegion:            "us-east-1",
					AWSRuntimeARN:        "arn:aws:bedrock-agentcore:us-east-1:111122223333:runtime/yaaf",
					AWSEndpointOverride:  hyperSim.URL,
					AWSBearerToken:       "aws-sim-token",
					GCPProject:           "yaaf-prod",
					GCPLocation:          "us-central1",
					GCPReasoningEngineID: "eng-99",
					GCPEndpointOverride:  hyperSim.URL,
					GCPAccessToken:       "gcp-sim-token",
					AzureEndpoint:        hyperSim.URL,
					AzureAgentID:         "asst-yaaf-01",
					AzureAPIKey:          "azure-sim-key",
				},
				MemoryStore:    st,
				AuthBroker:     v,
				ApprovalBroker: br,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer dp.Close(context.Background())

			if dp.DriverName() != tc.wantDriver {
				t.Fatalf("expected driver %s, got %s", tc.wantDriver, dp.DriverName())
			}

			srv := server.New(st, v, br, dp, "hyper-jwt")
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = srv.Close(ctx)
			})
			cpSrv := httptest.NewServer(srv.Handler())
			defer cpSrv.Close()
			env := &testEnv{t: t, cpSrv: cpSrv, server: srv, dp: dp, vault: v, store: st, dataDir: dataDir}

			agentID := env.postJSON("/v1/agents", spec.AgentSpec{
				Metadata:     spec.AgentMetadata{Name: "hyper-agent-" + tc.mode},
				Instructions: spec.InstructionsSpec{System: "Portable across clouds."},
				Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
			}, http.StatusCreated)["id"].(string)

			threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "cloud-user"}, http.StatusCreated)["id"].(string)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stream := env.openSSE(ctx, threadID, 0)

			run := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": "hello cloud"}, http.StatusAccepted)
			events := waitForRunCompletion(t, stream, run["runId"].(string), nil)
			if !strings.Contains(finalTextOf(events), tc.wantTag) {
				t.Fatalf("expected %s output, got: %s", tc.wantTag, finalTextOf(events))
			}
		})
	}

	if !seenAWSHeader || !seenGCPAuth || !seenAzureKey {
		t.Fatalf("missing hyperscaler auth/session headers: aws=%v gcp=%v azure=%v", seenAWSHeader, seenGCPAuth, seenAzureKey)
	}
}

func TestE2E_EnterpriseRBAC_AuditLog_AndMetering(t *testing.T) {
	env := setupTestEnv(t)

	// A second workspace of the operator's: customers' turns don't run on the process driver.
	if _, err := env.server.Governance.CreateWorkspace(enterprise.Workspace{ID: "acme", Name: "Acme", OrgID: enterprise.DefaultOrgID}); err != nil {
		t.Fatal(err)
	}
	// Enable strict Enterprise RBAC enforcement.
	env.server.Governance.EnforceAuth = true
	env.server.Governance.RegisterAPIKey("key-viewer", enterprise.Principal{TenantID: "acme", Subject: "viewer@acme.io", Role: enterprise.RoleViewer})
	env.server.Governance.RegisterAPIKey("key-dev", enterprise.Principal{TenantID: "acme", Subject: "dev@acme.io", Role: enterprise.RoleDeveloper})
	env.server.Governance.RegisterAPIKey("key-admin", enterprise.Principal{TenantID: "acme", Subject: "admin@acme.io", Role: enterprise.RoleAdmin})

	doReq := func(method, path, apiKey string, body any) (*http.Response, map[string]any) {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req, _ := http.NewRequest(method, env.cpSrv.URL+path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if apiKey != "" {
			req.Header.Set("X-Yaaf-API-Key", apiKey)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}

	// 1. Unauthenticated request rejected with 401.
	resp, _ := doReq(http.MethodGet, "/v1/agents", "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", resp.StatusCode)
	}

	// 2. Viewer can list agents (200) but cannot create agent (403) or read audit log (403).
	resp, _ = doReq(http.MethodGet, "/v1/agents", "key-viewer", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for viewer GET /v1/agents, got %d", resp.StatusCode)
	}
	agentSpec := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "governed-agent"},
		Instructions: spec.InstructionsSpec{System: "Governed agent"},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
	}
	resp, _ = doReq(http.MethodPost, "/v1/agents", "key-viewer", agentSpec)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer POST /v1/agents, got %d", resp.StatusCode)
	}
	resp, _ = doReq(http.MethodGet, "/v1/audit", "key-viewer", nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer GET /v1/audit, got %d", resp.StatusCode)
	}

	// 3. Developer can create & update agent, but cannot promote to prod (403).
	resp, created := doReq(http.MethodPost, "/v1/agents", "key-dev", agentSpec)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for dev POST /v1/agents, got %d", resp.StatusCode)
	}
	agentID := created["id"].(string)

	agentSpec.Runtime.Harness = spec.HarnessOpenAIAgents
	agentSpec.Runtime.Model = "gpt-4.1"
	resp, _ = doReq(http.MethodPut, "/v1/agents/"+agentID, "key-dev", agentSpec)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for dev PUT /v1/agents, got %d", resp.StatusCode)
	}
	resp, _ = doReq(http.MethodPost, "/v1/agents/"+agentID+"/promote", "key-dev", map[string]any{"environment": "prod", "version": 2})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for dev promote to prod, got %d", resp.StatusCode)
	}

	// 4. Admin can promote to prod (200), configure tenant model provider, and read immutable audit trail!
	resp, _ = doReq(http.MethodPost, "/v1/agents/"+agentID+"/promote", "key-admin", map[string]any{"environment": "prod", "version": 2})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for admin promote to prod, got %d", resp.StatusCode)
	}
	// Non-operator tenants bring their own model provider keys rather than inheriting host env.
	resp, _ = doReq(http.MethodPut, "/v1/model-providers/openai", "key-admin", map[string]any{
		"baseUrl": env.sims.OpenAIBaseURL(),
		"apiKey":  "sk-acme-tenant-test",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for tenant admin PUT /v1/model-providers/openai, got %d", resp.StatusCode)
	}

	// 5. Execute a real turn and verify Metering Summary + Audit Trail!
	// Auth is enforced, so thread calls need a developer key too.
	env.apiKey = "key-dev"
	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "acme-user"}, http.StatusCreated)["id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)
	run := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": "Meter this run"}, http.StatusAccepted)
	waitForRunCompletion(t, stream, run["runId"].(string), nil)

	resp, meter := doReq(http.MethodGet, "/v1/metering/summary", "key-viewer", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 metering summary, got %d", resp.StatusCode)
	}
	if int(meter["totalRuns"].(float64)) != 1 {
		t.Fatalf("expected totalRuns=1, got %v", meter["totalRuns"])
	}
	if int(meter["totalInputTokens"].(float64)) <= 0 || int(meter["totalOutputTokens"].(float64)) <= 0 {
		t.Fatalf("expected non-zero metered tokens, got %v", meter)
	}

	resp, auditResp := doReq(http.MethodGet, "/v1/audit", "key-admin", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 admin audit log, got %d", resp.StatusCode)
	}
	rawAudit, _ := json.Marshal(auditResp)
	for _, wantAction := range []string{"agent.created", "agent.version_published", "agent.promoted"} {
		if !strings.Contains(string(rawAudit), wantAction) {
			t.Fatalf("expected audit action %q in %s", wantAction, string(rawAudit))
		}
	}
}
