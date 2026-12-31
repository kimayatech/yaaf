package e2e_test

import (
	"bufio"
	"context"
	"maps"
	"net"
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
	"github.com/kimayatech/yaaf/runtime/fleetclient"
	"github.com/kimayatech/yaaf/spec"
)

func TestE2E_PolyglotPythonWorker_AndMidThreadSwitch(t *testing.T) {
	testSwitchToPythonWorker(t, spec.HarnessGoogleADK, "google-adk-python", (*simulators.Bundle).GoogleADKBaseURL, nil)
}

// The same thread on Google's real Antigravity SDK, calling Gemini's native API.
func TestE2E_AntigravitySDK_AndMidThreadSwitch(t *testing.T) {
	if _, err := os.Stat("../workers/worker-antigravity/.venv/installed"); err != nil {
		if os.Getenv("YAAF_REQUIRE_ANTIGRAVITY") == "1" {
			t.Fatal("Google's Antigravity SDK is not installed: run make antigravity")
		}
		t.Skip("run make antigravity to test with Google's Antigravity SDK")
	}
	testSwitchToPythonWorker(t, spec.HarnessAntigravitySDK, "antigravity-sdk", (*simulators.Bundle).GeminiBaseURL,
		map[string]string{"YAAF_AGY_MODE": "sdk"}) // local endpoints run on yaaf's own loop by default
}

func testSwitchToPythonWorker(t *testing.T, harness, tag string, baseURL func(*simulators.Bundle) string, extraEnv map[string]string) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	dataDir := tempDataDir(t)
	sims := simulators.Start()
	defer sims.Close()

	st, err := store.New(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("polyglot-vault-secret", "")
	br := broker.New()
	providerEnv := map[string]string{
		"ANTHROPIC_BASE_URL":  sims.AnthropicBaseURL(),
		"ANTHROPIC_API_KEY":   "sim-anthropic-key",
		"GOOGLE_ADK_BASE_URL": baseURL(sims),
		"GEMINI_API_KEY":      "sim-gemini-key",
	}
	maps.Copy(providerEnv, extraEnv)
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
	defer dp.Close(context.Background())

	srv := server.New(st, v, br, dp, "polyglot-jwt")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	})
	cpSrv := httptest.NewServer(srv.Handler())
	defer cpSrv.Close()
	v.SetPublicBaseURL(cpSrv.URL)

	env := &testEnv{t: t, sims: sims, cpSrv: cpSrv, server: srv, dp: dp, vault: v, store: st, dataDir: dataDir}

	// Start on TypeScript claude-agent-sdk.
	agentSpec := spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "polyglot-agent"},
		Instructions: spec.InstructionsSpec{System: "Seamless TS to Python worker handoff."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		Tools: spec.ToolsSpec{
			BuiltIn: spec.BuiltInToolsSpec{
				Memory:    true,
				Workspace: spec.WorkspacePolicy{Enabled: true, Persistence: "thread"},
			},
		},
	}
	agentID := env.postJSON("/v1/agents", agentSpec, http.StatusCreated)["id"].(string)
	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "poly-user"}, http.StatusCreated)["id"].(string)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream := env.openSSE(ctx, threadID, 0)

	// Turn 1 (TypeScript Claude worker): establishes secret code + writes workspace file.
	run1 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Remember secret code: PYTHON-888 and write file please.",
	}, http.StatusAccepted)
	waitForRunCompletion(t, stream, run1["runId"].(string), nil)

	// Hot-swap agent v2 to the Python worker!
	agentSpec.Runtime.Harness = harness
	agentSpec.Runtime.Model = "gemini-2.5-flash"
	env.putJSON("/v1/agents/"+agentID, agentSpec, http.StatusOK)

	// Turn 2 (Python worker): recalls secret code via Portable Handoff!
	run2 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "What was the secret code?",
	}, http.StatusAccepted)
	events2 := waitForRunCompletion(t, stream, run2["runId"].(string), nil)
	assertHasEvent(t, events2, protocol.EventHandoffApplied)
	final2 := finalTextOf(events2)
	if !strings.Contains(final2, "["+tag+"]") || !strings.Contains(final2, "PYTHON-888") {
		t.Fatalf("expected the %s worker to recall PYTHON-888, got: %s", harness, final2)
	}

	// Turn 3 (Python worker): reads workspace file written earlier by TypeScript Claude worker!
	run3 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Please read file",
	}, http.StatusAccepted)
	events3 := waitForRunCompletion(t, stream, run3["runId"].(string), nil)
	if !strings.Contains(finalTextOf(events3), "Project Phoenix launch checklist verified by claude-harness") {
		t.Fatalf("expected Python worker to read TS-created file, got: %s", finalTextOf(events3))
	}
	assertHasEvent(t, events3, protocol.EventToolCallStarted)
	assertHasEvent(t, events3, protocol.EventToolCallResult)
	assertHasEvent(t, events3, protocol.EventUsageMetrics)
}

func TestE2E_BYOC_RemoteDataPlaneFederation_ZeroInboundPorts(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	cpDataDir := tempDataDir(t)
	byocDataDir := tempDataDir(t)

	sims := simulators.Start()
	defer sims.Close()
	sims.AutoApproveAuthorize = true
	// The agent's custom MCP server is a simulator on 127.0.0.1.
	t.Setenv("YAAF_ALLOW_PRIVATE_MCP_URLS", "1")

	// 1. Boot a Control-Plane-ONLY server (DataPlane == nil -> ZERO local execution!).
	st, err := store.New(cpDataDir)
	if err != nil {
		t.Fatal(err)
	}
	v := vault.New("byoc-vault-secret", "")
	br := broker.New()
	srv := server.New(st, v, br, nil, "byoc-jwt")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	})
	cpSrv := httptest.NewServer(srv.Handler())
	defer cpSrv.Close()
	v.SetPublicBaseURL(cpSrv.URL)
	v.RegisterProvider(vault.ProviderConfig{
		Name:         "github",
		ClientID:     "byoc-client-id",
		ClientSecret: "byoc-client-secret",
		AuthURL:      sims.OAuthAuthURL(),
		TokenURL:     sims.OAuthTokenURL(),
		Scopes:       []string{"repo:read", "issues:write"},
	})

	// 2. Boot an independent remote BYOC Agent Plane connecting OUTBOUND-ONLY to Control Plane!
	byocClient, err := fleetclient.New(fleetclient.Config{
		ControlPlaneURL: cpSrv.URL,
		ClusterID:       "byoc-gke-us-east",
		ClusterName:     "Customer GKE VPC (us-east-1)",
		Region:          "us-east-1",
		DataDir:         byocDataDir,
		RepoRoot:        repoRoot,
		DriverMode:      "process",
		ProviderEnv: map[string]string{
			"GOOGLE_ADK_BASE_URL": sims.GoogleADKBaseURL(),
			"GEMINI_API_KEY":      "sim-gemini-key",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer byocClient.Close(context.Background())

	byocCtx, cancelByoc := context.WithCancel(context.Background())
	defer cancelByoc()
	readyCh := make(chan struct{})
	go func() {
		_ = byocClient.Run(byocCtx, readyCh)
	}()

	select {
	case <-readyCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for BYOC Data Plane outbound tunnel connection")
	}

	// Verify Control Plane Fleet Manager lists byoc-gke-us-east online.
	clusters := srv.Fleet.ListClusters()
	if len(clusters) != 1 || clusters[0].ID != "byoc-gke-us-east" || clusters[0].Status != "online" {
		t.Fatalf("expected online byoc-gke-us-east cluster, got: %+v", clusters)
	}
	if got := clusters[0].Providers; len(got) != 1 || got[0] != "google" {
		t.Fatalf("expected the cluster to report its one model key (google), got: %v", got)
	}

	env := &testEnv{t: t, sims: sims, cpSrv: cpSrv, server: srv, vault: v, store: st, dataDir: cpDataDir}

	// 3. Create an Agent pinned to the remote BYOC cluster (using Python worker + OAuth + HITL!).
	agentID := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "byoc-enterprise-agent"},
		Instructions: spec.InstructionsSpec{System: "Runs remotely in customer VPC."},
		Runtime: spec.RuntimeSpec{
			Harness:   spec.HarnessGoogleADK,
			Model:     "gemini-2.5-flash",
			ClusterID: "byoc-gke-us-east",
		},
		Tools: spec.ToolsSpec{
			MCPServers: []spec.MCPServerSpec{
				{
					Name: "github",
					URL:  sims.GitHubMCPURL(),
					Auth: spec.MCPAuthSpec{Type: "end-user-oauth", Provider: "github", Scopes: []string{"repo:read", "issues:write"}},
				},
			},
			BuiltIn: spec.BuiltInToolsSpec{Memory: true},
		},
		Policies: spec.PoliciesSpec{
			Approvals: spec.ApprovalPolicy{RequireApprovalFor: []string{"github:create_issue"}},
		},
	}, http.StatusCreated)["id"].(string)

	threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": "enterprise-eve"}, http.StatusCreated)["id"].(string)

	sseCtx, cancelSSE := context.WithCancel(context.Background())
	defer cancelSSE()
	stream := env.openSSE(sseCtx, threadID, 0)

	// Turn 1: Remote BYOC OAuth Connect flow!
	run1 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Please check github repos",
	}, http.StatusAccepted)
	events1 := waitForRunCompletion(t, stream, run1["runId"].(string), func(ev protocol.CanonicalEvent) {
		if ev.Type == protocol.EventAuthRequired {
			connectURL, _ := ev.Payload["connectUrl"].(string)
			go func() {
				if err := connectAccount(connectURL); err != nil {
					t.Errorf("connecting the account: %v", err)
				}
			}()
		}
	})
	assertHasEvent(t, events1, protocol.EventAuthRequired)
	assertHasEvent(t, events1, protocol.EventAuthResolved)
	if !strings.Contains(finalTextOf(events1), "yaaf-dev/yaaf") {
		t.Fatalf("expected remote BYOC run to return GitHub repos, got: %s", finalTextOf(events1))
	}

	// Turn 2: Remote BYOC HITL Approval!
	run2 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Please create issue",
	}, http.StatusAccepted)
	events2 := waitForRunCompletion(t, stream, run2["runId"].(string), func(ev protocol.CanonicalEvent) {
		if ev.Type == protocol.EventApprovalRequired {
			callID := ev.Payload["callId"].(string)
			go func() {
				env.postJSON("/v1/runs/"+ev.RunID+"/approvals/"+callID, map[string]any{
					"approved": true,
					"reason":   "Approved for BYOC VPC execution",
				}, http.StatusOK)
			}()
		}
	})
	assertHasEvent(t, events2, protocol.EventApprovalRequired)
	assertHasEvent(t, events2, protocol.EventApprovalResolved)
	if !strings.Contains(finalTextOf(events2), "Created GitHub issue #101") {
		t.Fatalf("expected remote BYOC HITL approval to create issue, got: %s", finalTextOf(events2))
	}

	// Turn 3: Remote BYOC Memory persistence back to Control Plane!
	run3 := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{
		"content": "Please save memory",
	}, http.StatusAccepted)
	waitForRunCompletion(t, stream, run3["runId"].(string), nil)
	mems, _ := st.SearchMemory("user:enterprise-eve", "favorite_color")
	if len(mems) == 0 || mems[0].Value != "cobalt blue" {
		t.Fatalf("expected remote BYOC memory to persist to Control Plane, got: %+v", mems)
	}
}

func TestE2E_RedisRESPClient_WireProtocol(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var receivedCmds []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2; i++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			r := bufio.NewReader(conn)
			header, _ := r.ReadString('\n') // *N\r\n
			_ = header
			_, _ = r.ReadString('\n') // $len\r\n
			cmd, _ := r.ReadString('\n')
			cmd = strings.ToUpper(strings.TrimSpace(cmd))
			receivedCmds = append(receivedCmds, cmd)
			switch cmd {
			case "PING":
				_, _ = conn.Write([]byte("+PONG\r\n"))
			case "PUBLISH":
				_, _ = conn.Write([]byte(":1\r\n"))
			}
			conn.Close()
		}
	}()

	rc := broker.NewRedisRESPClient(ln.Addr().String())
	ctx := context.Background()
	if err := rc.Ping(ctx); err != nil {
		t.Fatalf("redis ping failed: %v", err)
	}
	if err := rc.PublishEvent(ctx, protocol.CanonicalEvent{ThreadID: "thr_1", Type: protocol.EventRunStarted}); err != nil {
		t.Fatalf("publish event failed: %v", err)
	}
	<-done
	if strings.Join(receivedCmds, ",") != "PING,PUBLISH" {
		t.Fatalf("unexpected RESP command sequence: %v", receivedCmds)
	}
}
