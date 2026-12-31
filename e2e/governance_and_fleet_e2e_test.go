package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/fleet"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/fleetclient"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

func startTestMCPServer(t *testing.T, requiredBearer string, tools []map[string]any) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requiredBearer != "" && r.Header.Get("Authorization") != "Bearer "+requiredBearer {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"protocolVersion": "2025-03-26"},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"tools": tools},
			})
		case "tools/call":
			mu.Lock()
			calls = append(calls, req.Params.Name)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "executed:" + req.Params.Name}},
					"isError": false,
				},
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func doJSONReq(t *testing.T, method, url string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func TestE2E_MCPCatalogDiscoverySecretsAndToolGovernance(t *testing.T) {
	dataDir := tempDataDir(t)
	st, err := store.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("gov-e2e-vault-secret", "http://127.0.0.1")
	br := broker.New()

	mcpSrv, calledTools := startTestMCPServer(t, "top-secret-billing-token", []map[string]any{
		{"name": "list_invoices", "description": "List billing invoices"},
		{"name": "create_invoice", "description": "Create an invoice"},
		{"name": "delete_invoice", "description": "Delete an invoice"},
	})

	cp := server.New(st, v, br, nil, "gov-e2e-jwt")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = cp.Close(ctx)
	})
	cp.AllowPrivateProbes = true // MCP and model provider simulators listen on 127.0.0.1
	httpSrv := httptest.NewServer(cp.Handler())
	defer httpSrv.Close()

	// 1. Store workspace secret encrypted in vault; verify list never leaks value.
	code, _ := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/secrets", map[string]any{
		"name":        "billing-token",
		"value":       "top-secret-billing-token",
		"description": "Billing MCP bearer token",
	})
	if code != http.StatusCreated {
		t.Fatalf("store secret status=%d", code)
	}
	code, secList := doJSONReq(t, http.MethodGet, httpSrv.URL+"/v1/secrets", nil)
	if code != http.StatusOK {
		t.Fatalf("list secrets status=%d", code)
	}
	secJSON, _ := json.Marshal(secList)
	if strings.Contains(string(secJSON), "top-secret-billing-token") {
		t.Fatalf("vault secret plaintext leaked in GET /v1/secrets: %s", secJSON)
	}

	// 2. Register workspace MCP server with workspace-secret auth & live tool discovery.
	code, created := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/mcp-servers", map[string]any{
		"name":        "billing",
		"description": "Internal billing MCP",
		"url":         mcpSrv.URL,
		"auth": map[string]any{
			"type":      "workspace-secret",
			"secretRef": "billing-token",
		},
		"discover": true,
	})
	if code != http.StatusCreated {
		t.Fatalf("create mcp server status=%d body=%v", code, created)
	}
	if created["lastStatus"] != "healthy" {
		t.Fatalf("expected healthy discovery status, got %v (err=%v)", created["lastStatus"], created["lastError"])
	}
	discovered, _ := created["discoveredTools"].([]any)
	if len(discovered) != 3 {
		t.Fatalf("expected 3 discovered tools, got %d", len(discovered))
	}
	// Default MCP access must be opt-in: no agent has access until explicitly granted.
	if created["accessMode"] != "opt-in" {
		t.Fatalf("expected default accessMode=opt-in, got %v", created["accessMode"])
	}
	mcpID := created["id"].(string)
	if rec, _ := cp.Governance.GetMCPServer(mcpID); rec.AllowsAgent("agt_billing") {
		t.Fatalf("expected opt-in MCP server to deny non-opted-in agent")
	}
	code, granted := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/mcp-servers/"+mcpID+"/grant", map[string]any{
		"agentId": "agt_billing",
	})
	if code != http.StatusOK {
		t.Fatalf("grant mcp access status=%d body=%v", code, granted)
	}
	if rec, _ := cp.Governance.GetMCPServer(mcpID); !rec.AllowsAgent("agt_billing") || rec.AllowsAgent("agt_other") {
		t.Fatalf("expected agt_billing opted in and agt_other denied, got %+v", rec)
	}

	// 3. Configure workspace tool governance: block *:delete_*, approve *:create_*, warn *:list_*.
	code, govResp := doJSONReq(t, http.MethodPut, httpSrv.URL+"/v1/governance/tool-policies", map[string]any{
		"allowCustomMcpServers": false,
		"defaultAction":         "allow",
		"rules": []map[string]any{
			{"pattern": "*:delete_*", "action": "block", "reason": "Workspace forbids deletions"},
			{"pattern": "*:create_*", "action": "approve", "reason": "Creation requires HITL approval"},
			{"pattern": "*:list_*", "action": "warn", "reason": "Log read access warning"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("update governance status=%d body=%v", code, govResp)
	}

	// 4. Verify Policy Simulator & non-overridable workspace block even if agent tries to allow.
	code, simBlock := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/governance/tool-policies/simulate", map[string]any{
		"toolName": "billing:delete_invoice",
		"agentRules": []map[string]any{
			{"pattern": "billing:delete_invoice", "action": "allow"},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("simulate status=%d", code)
	}
	dec := simBlock["decision"].(map[string]any)
	if dec["action"] != "block" || dec["source"] != "workspace" {
		t.Fatalf("workspace block must override agent allow; got %v", dec)
	}
	// Claude Code's shell has two names, and a run looks at both.
	for command, want := range map[string]string{"git push": "block", "git pull": "allow"} {
		_, sim := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/governance/tool-policies/simulate", map[string]any{
			"toolName": "Bash", "command": command,
			"agentRules": []map[string]any{{"pattern": "workspace:bash", "command": "git push", "action": "block"}},
		})
		if got := sim["decision"].(map[string]any)["action"]; got != want {
			t.Errorf("Bash with %q: %v, want %s", command, got, want)
		}
	}

	// 5. Exercise real Go MCP Proxy enforcement (block, warn, approve + workspace-secret injection).
	proxy := mcpproxy.New(st, v, br)
	proxyURL, err := proxy.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close(context.Background())

	var evMu sync.Mutex
	var events []protocol.CanonicalEvent
	wsGov := cp.Governance.GetToolGovernance()
	agentSpec := spec.AgentSpec{
		Metadata: spec.AgentMetadata{ID: "agt_billing", Name: "billing-bot"},
		Runtime:  spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		Tools: spec.ToolsSpec{
			MCPServers: []spec.MCPServerSpec{
				{
					// As the control plane hydrates it: a catalog server carries its ID.
					ID:   mcpID,
					Name: "billing",
					URL:  mcpSrv.URL,
					Auth: spec.MCPAuthSpec{Type: "workspace-secret", SecretRef: "billing-token"},
				},
			},
		},
		Policies: spec.PoliciesSpec{
			ToolRules:     wsGov.Rules,
			DefaultAction: wsGov.DefaultAction,
		},
	}

	sessTok := proxy.RegisterSession(&mcpproxy.SessionContext{
		RunID:        "run_gov_1",
		ThreadID:     "thr_gov_1",
		EndUserID:    "usr_1",
		Agent:        agentSpec,
		WorkspaceDir: dataDir,
		Emit: func(ev protocol.CanonicalEvent) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		},
	})
	defer proxy.UnregisterSession(sessTok)

	callProxyTool := func(tool string) map[string]any {
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": tool, "arguments": map[string]any{}},
		})
		req, _ := http.NewRequest(http.MethodPost, proxyURL, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+sessTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("proxy call %s: %v", tool, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	// 5a. Blocked tool: denied, never reaches remote MCP server, emits policy.blocked.
	blockRes := callProxyTool("billing__delete_invoice")
	resMap := blockRes["result"].(map[string]any)
	if resMap["isError"] != true {
		t.Fatalf("expected delete_invoice to be blocked with isError=true, got %v", blockRes)
	}

	// 5b. Warned tool: executes against authenticated MCP server with injected vault secret, emits policy.warning.
	warnRes := callProxyTool("billing__list_invoices")
	warnMap := warnRes["result"].(map[string]any)
	if warnMap["isError"] == true {
		t.Fatalf("expected list_invoices to succeed under warn policy, got %v", warnRes)
	}

	// 5c. Approve tool: pauses until broker.ResolveApproval, then executes!
	approveDone := make(chan map[string]any, 1)
	go func() {
		approveDone <- callProxyTool("billing__create_invoice")
	}()
	// Wait for interrupt.approval_required event and approve it.
	var callID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		evMu.Lock()
		for _, ev := range events {
			if ev.Type == protocol.EventApprovalRequired {
				callID, _ = ev.Payload["callId"].(string)
				break
			}
		}
		evMu.Unlock()
		if callID != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if callID == "" {
		t.Fatalf("timed out waiting for interrupt.approval_required event")
	}
	if err := br.ResolveApproval("run_gov_1", callID, true, "LGTM"); err != nil {
		t.Fatalf("resolve approval: %v", err)
	}
	apprRes := <-approveDone
	if apprRes["result"].(map[string]any)["isError"] == true {
		t.Fatalf("expected approved create_invoice to succeed, got %v", apprRes)
	}

	// Verify exact remote MCP calls & canonical events.
	if len(*calledTools) != 2 || (*calledTools)[0] != "list_invoices" || (*calledTools)[1] != "create_invoice" {
		t.Fatalf("unexpected remote MCP calls (delete_invoice must never reach server): %v", *calledTools)
	}
	var sawBlocked, sawWarn, sawApprovalReq, sawApprovalRes bool
	for _, ev := range events {
		switch ev.Type {
		case protocol.EventPolicyBlocked:
			sawBlocked = true
		case protocol.EventPolicyWarning:
			sawWarn = true
		case protocol.EventApprovalRequired:
			sawApprovalReq = true
		case protocol.EventApprovalResolved:
			sawApprovalRes = true
		}
	}
	if !sawBlocked || !sawWarn || !sawApprovalReq || !sawApprovalRes {
		t.Fatalf("missing expected canonical events: blocked=%v warn=%v apprReq=%v apprRes=%v",
			sawBlocked, sawWarn, sawApprovalReq, sawApprovalRes)
	}
}

func TestE2E_FleetClusterDeploymentAndLifecycle(t *testing.T) {
	dataDir := tempDataDir(t)
	st, err := store.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("fleet-e2e-vault-secret", "http://127.0.0.1")
	br := broker.New()
	cp := server.New(st, v, br, nil, "fleet-e2e-jwt")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = cp.Close(ctx)
	})
	// The cloud endpoint preflight below targets a loopback test server; the
	// guarded client refuses private addresses unless probes may reach them.
	cp.AllowPrivateProbes = true

	// Hook KubeDeployExecutor to verify real Helm values + kubeconfig handling without external GKE.
	var capturedValues string
	var capturedKubePath string
	var kubePerm os.FileMode
	execDone := make(chan struct{}, 1)
	cp.Fleet.SetKubeExecutor(func(ctx context.Context, inv fleet.KubeDeployInvocation, logLine func(string)) error {
		capturedKubePath = inv.KubeconfigPath
		if info, err := os.Stat(inv.KubeconfigPath); err == nil {
			kubePerm = info.Mode().Perm()
		}
		b, err := os.ReadFile(inv.ValuesPath)
		if err != nil {
			return err
		}
		capturedValues = string(b)
		logLine("Release yaaf-dataplane-" + inv.ClusterID + " deployed to namespace " + inv.Namespace)
		execDone <- struct{}{}
		return nil
	})

	httpSrv := httptest.NewServer(cp.Handler())
	defer httpSrv.Close()

	// 1. Control-plane-executed GKE+gVisor deployment via kubeconfig.
	code, resp := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/fleet/clusters", map[string]any{
		"name":       "Prod GKE East",
		"target":     "gke-gvisor",
		"mode":       "control-plane",
		"region":     "us-east4",
		"namespace":  "yaaf-prod",
		"kubeconfig": "apiVersion: v1\nkind: Config\nclusters: [{name: gke, cluster: {server: https://203.0.113.10}}]\nusers: [{name: ci, user: {token: test-token}}]\n",
	})
	if code != http.StatusCreated {
		t.Fatalf("deploy gke cluster status=%d body=%v", code, resp)
	}
	joinToken, _ := resp["joinToken"].(string)
	if !strings.HasPrefix(joinToken, "yaaf_cls_") {
		t.Fatalf("expected scoped joinToken, got %q", joinToken)
	}
	clusterID := resp["cluster"].(map[string]any)["id"].(string)
	depID := resp["deployment"].(map[string]any)["id"].(string)

	select {
	case <-execDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for control-plane kube executor")
	}
	if kubePerm != 0o600 {
		t.Fatalf("expected ephemeral kubeconfig mode 0600, got %o", kubePerm)
	}
	if !strings.Contains(capturedValues, `runtimeClassName: "gvisor"`) || !strings.Contains(capturedValues, joinToken) {
		t.Fatalf("generated Helm values missing gvisor or joinToken: %s", capturedValues)
	}
	// Verify ephemeral kubeconfig file was shredded after deployment finished.
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(capturedKubePath); !os.IsNotExist(err) {
		t.Fatalf("expected ephemeral kubeconfig %s to be deleted after deploy", capturedKubePath)
	}

	// Verify deployment job succeeded and captured logs.
	code, depJob := doJSONReq(t, http.MethodGet, httpSrv.URL+"/v1/fleet/deployments/"+depID, nil)
	if code != http.StatusOK || depJob["status"] != "succeeded" {
		t.Fatalf("expected succeeded deployment job, got code=%d body=%v", code, depJob)
	}

	// 2. Connect a real outbound BYOC Data Plane using the minted scoped join token!
	absRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	fc, err := fleetclient.New(fleetclient.Config{
		ControlPlaneURL: httpSrv.URL,
		ClusterID:       clusterID,
		ClusterName:     "Prod GKE East",
		Region:          "us-east4",
		ClusterToken:    joinToken,
		DataDir:         tempDataDir(t),
		RepoRoot:        absRoot,
		DriverMode:      "process",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close(context.Background())

	fcCtx, fcCancel := context.WithCancel(context.Background())
	defer fcCancel()
	readyCh := make(chan struct{})
	go func() { _ = fc.Run(fcCtx, readyCh) }()

	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("BYOC dataplane failed to connect using minted scoped join token")
	}
	if c, ok := cp.Fleet.GetCluster(clusterID); !ok || c.Status != "online" {
		t.Fatalf("expected online cluster after BYOC connect, got %+v", c)
	}

	// 3. Drain cluster -> verify status="draining" and DispatchRun refuses new runs -> Resume!
	code, drained := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/fleet/clusters/"+clusterID+"/drain", map[string]any{"draining": true})
	if code != http.StatusOK || drained["status"] != "draining" {
		t.Fatalf("expected draining cluster, got code=%d body=%v", code, drained)
	}
	if err := cp.Fleet.DispatchRun(context.Background(), clusterID, fleet.DispatchRunCommand{RunID: "r1"}, nil); err == nil || !strings.Contains(err.Error(), "draining") {
		t.Fatalf("expected DispatchRun to reject draining cluster, got %v", err)
	}
	code, resumed := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/fleet/clusters/"+clusterID+"/drain", map[string]any{"draining": false})
	if code != http.StatusOK || resumed["status"] != "online" {
		t.Fatalf("expected resumed online cluster, got code=%d body=%v", code, resumed)
	}

	// 4. Control-plane-executed cloud runtime deployment (Azure AI Foundry) with live endpoint preflight.
	cloudEndpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"status":"ready"}`)
	}))
	defer cloudEndpoint.Close()

	code, cloudResp := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/fleet/clusters", map[string]any{
		"name":        "Foundry Prod",
		"target":      "azure-foundry",
		"mode":        "control-plane",
		"region":      "eastus",
		"endpoint":    cloudEndpoint.URL,
		"credentials": `{"type":"service_account","private_key":"secret-key"}`,
	})
	if code != http.StatusCreated {
		t.Fatalf("deploy cloud cluster status=%d body=%v", code, cloudResp)
	}
	cloudCluster := cloudResp["cluster"].(map[string]any)
	if cloudCluster["status"] != "online" || cloudCluster["mode"] != "managed-cloud" {
		t.Fatalf("expected online managed-cloud cluster, got %v", cloudCluster)
	}

	// 5. Rotate token & delete clusters.
	code, rot := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/fleet/clusters/"+clusterID+"/rotate-token", nil)
	if code != http.StatusOK || rot["joinToken"] == joinToken || !strings.HasPrefix(fmt.Sprint(rot["joinToken"]), "yaaf_cls_") {
		t.Fatalf("expected new rotated token, got code=%d body=%v", code, rot)
	}
	fcCancel()

	code, _ = doJSONReq(t, http.MethodDelete, httpSrv.URL+"/v1/fleet/clusters/"+clusterID, nil)
	if code != http.StatusOK {
		t.Fatalf("delete cluster status=%d", code)
	}
	if _, exists := cp.Fleet.GetCluster(clusterID); exists {
		t.Fatalf("cluster %s should have been deleted", clusterID)
	}
}

func TestE2E_ZeroSecretLLMProxyAndModelProviders(t *testing.T) {
	const realSecret = "sk-ant-vault-super-secret-9999"
	var sawRealKeyOnModels, sawRealKeyOnMessages bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != realSecret {
			http.Error(w, "invalid api key", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v1/models" {
			sawRealKeyOnModels = true
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{"id": "claude-sonnet-4-6"}, {"id": "claude-opus-4-6"}},
			})
			return
		}
		if r.URL.Path == "/v1/messages" {
			sawRealKeyOnMessages = true
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			chunks := []string{
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_proxy_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-sonnet-4-6\",\"usage\":{\"input_tokens\":12,\"output_tokens\":0}}}\n\n",
				"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
				"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Zero-secret LLM proxy verified!\"}}\n\n",
				"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
				"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":6}}\n\n",
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			}
			for _, c := range chunks {
				_, _ = fmt.Fprint(w, c)
				flusher.Flush()
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	dataDir := tempDataDir(t)
	absRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("llm-proxy-e2e-vault-key", "http://127.0.0.1")
	br := broker.New()
	dp, err := dataplane.New(dataplane.Config{
		DataDir:        dataDir,
		RepoRoot:       absRoot,
		DriverMode:     "process",
		MemoryStore:    st,
		AuthBroker:     v,
		ApprovalBroker: br,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dp.Close(context.Background())

	cp := server.New(st, v, br, dp, "llm-proxy-e2e-jwt")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = cp.Close(ctx)
	})
	cp.AllowPrivateProbes = true // MCP and model provider simulators listen on 127.0.0.1
	httpSrv := httptest.NewServer(cp.Handler())
	defer httpSrv.Close()

	// 1. Verify LLM Proxy rejects unauthorized/unknown session tokens.
	unauthReq, _ := http.NewRequest(http.MethodPost, dp.LLMProxyURL()+"/llm/anthropic/v1/messages", strings.NewReader("{}"))
	unauthReq.Header.Set("x-api-key", "yaaf_sess_invalid")
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth llmproxy call: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 from llmproxy for invalid token, got %d", unauthResp.StatusCode)
	}

	// 2. Store Anthropic BYOK key + endpoint via Model Providers API; verify plaintext never leaks.
	code, updated := doJSONReq(t, http.MethodPut, httpSrv.URL+"/v1/model-providers/anthropic", map[string]any{
		"enabled":      true,
		"baseUrl":      upstream.URL,
		"defaultModel": "claude-sonnet-4-6",
		"apiKey":       realSecret,
	})
	if code != http.StatusOK {
		t.Fatalf("update model provider status=%d body=%v", code, updated)
	}
	if updated["hasApiKey"] != true || updated["source"] != "vault" {
		t.Fatalf("expected vault-backed key, got %v", updated)
	}
	rawJSON, _ := json.Marshal(updated)
	if strings.Contains(string(rawJSON), realSecret) {
		t.Fatalf("plaintext API key leaked in PUT response: %s", rawJSON)
	}

	// 3. Test connectivity via POST /v1/model-providers/anthropic/test.
	code, testResp := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/model-providers/anthropic/test", map[string]any{})
	if code != http.StatusOK || testResp["ok"] != true || !sawRealKeyOnModels {
		t.Fatalf("model provider test failed: code=%d body=%v sawRealKey=%v", code, testResp, sawRealKeyOnModels)
	}

	// 4. Execute a real worker-claude turn through the Zero-Secret LLM Proxy!
	agentSpec := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "llm-proxy-agent"},
		Instructions: spec.InstructionsSpec{System: "Reply briefly."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
	}
	code, ag := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/agents", agentSpec)
	if code != http.StatusCreated {
		t.Fatalf("create agent status=%d body=%v", code, ag)
	}
	code, th := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/threads", map[string]any{
		"agentId":   ag["id"],
		"endUserId": "proxy-user",
	})
	if code != http.StatusCreated {
		t.Fatalf("create thread status=%d", code)
	}
	code, runResp := doJSONReq(t, http.MethodPost, httpSrv.URL+"/v1/threads/"+th["id"].(string)+"/messages", map[string]any{
		"content": "Say hi",
	})
	if code != http.StatusAccepted {
		t.Fatalf("send message status=%d body=%v", code, runResp)
	}
	runID := runResp["runId"].(string)
	deadline := time.Now().Add(15 * time.Second)
	var finalStatus, finalText string
	for time.Now().Before(deadline) {
		_, runRec := doJSONReq(t, http.MethodGet, httpSrv.URL+"/v1/runs/"+runID, nil)
		finalStatus, _ = runRec["status"].(string)
		finalText, _ = runRec["finalText"].(string)
		if finalStatus == "completed" || finalStatus == "failed" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if finalStatus != "completed" || !sawRealKeyOnMessages || !strings.Contains(finalText, "Zero-secret LLM proxy verified!") {
		t.Fatalf("expected completed run via Zero-Secret LLM Proxy; status=%q text=%q sawRealKey=%v",
			finalStatus, finalText, sawRealKeyOnMessages)
	}
}
