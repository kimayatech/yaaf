package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/knowledge/filetext"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/e2e/simulators"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/spec"
)

func main() {
	filetext.Main() // if the server started this process to read a file
	addr := flag.String("addr", "127.0.0.1:18080", "Listen address for E2E server")
	repoRoot := flag.String("repo-root", ".", "Repository root")
	flag.Parse()

	absRepo, err := filepath.Abs(*repoRoot)
	if err != nil {
		log.Fatal(err)
	}
	dataDir, err := os.MkdirTemp("", "yaaf-browser-e2e-*")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dataDir)

	sims := simulators.Start()
	defer sims.Close()
	// Keep AutoApproveAuthorize=false so real Chromium clicks "Grant Access" in the OAuth popup!
	sims.AutoApproveAuthorize = false

	publicURL := "http://" + *addr
	st, err := store.New(dataDir)
	if err != nil {
		log.Fatal(err)
	}
	v := vault.New("browser-e2e-vault-key", publicURL)
	lk := vault.NewVersionedLocalCipher("v1", "browser-e2e-vault-key")
	lk.AddKeyVersion("v2", "browser-e2e-vault-key-v2", false)
	v.SetLocalKeyring(lk)
	v.RegisterProvider(vault.ProviderConfig{
		Name:         "github",
		ClientID:     "yaaf-browser-client",
		ClientSecret: "yaaf-browser-secret",
		AuthURL:      sims.OAuthAuthURL(),
		TokenURL:     sims.OAuthTokenURL(),
		Scopes:       []string{"repo:read", "issues:write"},
	})
	br := broker.New()

	providerEnv := map[string]string{
		"ANTHROPIC_BASE_URL":  sims.AnthropicBaseURL(),
		"ANTHROPIC_API_KEY":   "sim-anthropic-key",
		"OPENAI_BASE_URL":     sims.OpenAIBaseURL(),
		"OPENAI_API_KEY":      "sim-openai-key",
		"PI_BASE_URL":         sims.PiBaseURL(),
		"PI_API_KEY":          "sim-pi-key",
		"GOOGLE_ADK_BASE_URL": sims.GoogleADKBaseURL(),
		"GEMINI_API_KEY":      "sim-gemini-key",
	}
	model := "claude-sonnet-4-6"
	// The live browser spec uses real models. The rest stays simulated.
	live := os.Getenv("YAAF_LIVE_TESTS") == "1"
	if live {
		model = "claude-haiku-5-5"
		providerEnv = map[string]string{"YAAF_CLAUDE_MODE": "agent-sdk", "YAAF_AGY_MODE": "sdk"}
		for _, name := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY"} {
			if providerEnv[name] = os.Getenv(name); providerEnv[name] == "" {
				log.Fatalf("the live browser spec needs %s", name)
			}
		}
	}

	dp, err := dataplane.New(dataplane.Config{
		DataDir:        dataDir,
		RepoRoot:       absRepo,
		DriverMode:     "process",
		ProviderEnv:    providerEnv,
		MemoryStore:    st,
		AuthBroker:     v,
		ApprovalBroker: br,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer dp.Close(context.Background())

	// Seed a portable multi-harness agent with OAuth MCP tool & HITL policy.
	_, err = st.CreateAgent(spec.AgentSpec{
		Metadata: spec.AgentMetadata{
			ID:          "agt_ops_copilot",
			Name:        "ops-copilot",
			Description: "Portable agent across Claude, OpenAI, and Pi with GitHub OAuth & HITL",
		},
		Instructions: spec.InstructionsSpec{
			System: "You are yaaf ops-copilot. Help users manage GitHub and preserve context across harnesses.",
		},
		Runtime: spec.RuntimeSpec{
			Harness: spec.HarnessClaudeAgentSDK,
			Model:   model,
		},
		Tools: spec.ToolsSpec{
			MCPServers: []spec.MCPServerSpec{
				{
					Name: "github",
					URL:  sims.GitHubMCPURL(),
					Auth: spec.MCPAuthSpec{
						Type:     "end-user-oauth",
						Provider: "github",
						Scopes:   []string{"repo:read", "issues:write"},
					},
				},
			},
			BuiltIn: spec.BuiltInToolsSpec{
				Memory: true,
				Workspace: spec.WorkspacePolicy{
					Enabled:     true,
					Persistence: "thread",
				},
			},
		},
		Policies: spec.PoliciesSpec{
			Approvals: spec.ApprovalPolicy{
				RequireApprovalFor: []string{"github:create_issue"},
			},
		},
		Channels: spec.ChannelsSpec{Web: true},
	})
	if err != nil {
		log.Fatal(err)
	}

	cp := server.New(st, v, br, dp, "browser-e2e-jwt")
	if cp.Files.Program, err = os.Executable(); err != nil {
		log.Fatal(err)
	}
	defer cp.Files.Close()
	vertex := simulators.StartVertex(absRepo)
	defer vertex.Close()
	cp.Fleet.VertexAPIBase = vertex.URL
	cp.AllowPrivateProbes = true // MCP and model provider simulators listen on 127.0.0.1
	cp.WatchKnowledge(context.Background())
	// Seed the live GitHub MCP simulator into the workspace MCP catalog in opt-in mode,
	// explicitly opted in only for the seeded ops-copilot agent.
	_, _ = cp.Governance.UpsertMCPServer(enterprise.MCPServerRecord{
		ID:          "mcp_github_sim",
		Name:        "github",
		Description: "Simulated GitHub MCP server with end-user OAuth",
		URL:         sims.GitHubMCPURL(),
		Transport:   "streamable-http",
		Auth: spec.MCPAuthSpec{
			Type:     "end-user-oauth",
			Provider: "github",
			Scopes:   []string{"repo:read", "issues:write"},
		},
		Enabled:         true,
		AccessMode:      enterprise.MCPAccessOptIn,
		AllowedAgentIDs: []string{"agt_ops_copilot"},
	})
	// Point local demo Model Providers at the built-in wire simulators so Test Connection works
	// out of the box (admins can override any provider with a real BYOK key + endpoint in Studio).
	for prov, base := range map[string]string{
		"anthropic": sims.AnthropicBaseURL(),
		"openai":    sims.OpenAIBaseURL(),
		"pi":        sims.PiBaseURL(),
		"google":    sims.GoogleADKBaseURL(),
	} {
		if live {
			break
		}
		b := base
		_, _ = cp.Governance.UpdateModelProvider(prov, func(c *enterprise.ModelProviderConfig) {
			c.BaseURL = b
		})
	}
	apiHandler := cp.Handler()
	studioDist := filepath.Join(absRepo, "studio", "dist")
	rootHandler := server.WithStudio(apiHandler, studioDist, server.StudioConfig{})

	httpSrv := &http.Server{Addr: *addr, Handler: rootHandler}
	go func() {
		log.Printf("yaaf E2E server (Studio + Control Plane + Simulators) listening on %s", publicURL)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
}
