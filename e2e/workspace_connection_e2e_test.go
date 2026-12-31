package e2e_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/protocol"
	"github.com/kimayatech/yaaf/spec"
)

// An admin connects one account for the whole workspace. A catalog tool server with auth
// type workspace-oauth is then called with that account's token, whoever the end user is,
// and nobody in the chat is asked to sign in. The token is refreshed when it runs out.
func TestE2E_WorkspaceConnection(t *testing.T) {
	env := setupTestEnv(t)
	env.sims.AutoApproveAuthorize = true
	env.sims.TokenLifetime = 30 // inside the window in which yaaf refreshes, so every use refreshes

	auth := map[string]any{"type": "workspace-oauth", "provider": "github"}
	catalog := env.postJSON("/v1/mcp-servers", map[string]any{"name": "github", "url": env.sims.GitHubMCPURL(), "auth": auth}, http.StatusCreated)
	agentID := env.postJSON("/v1/agents", spec.AgentSpec{
		Metadata:     spec.AgentMetadata{Name: "repo-helper"},
		Instructions: spec.InstructionsSpec{System: "Help with repositories."},
		Runtime:      spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
		Tools: spec.ToolsSpec{MCPServers: []spec.MCPServerSpec{{
			Name: "github", URL: env.sims.GitHubMCPURL(), Auth: spec.MCPAuthSpec{Type: "workspace-oauth", Provider: "github"},
		}}},
	}, http.StatusCreated)["id"].(string)
	env.postJSON("/v1/mcp-servers/"+catalog["id"].(string)+"/grant", map[string]any{"agentId": agentID}, http.StatusOK)

	do := func(method, path string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, env.cpSrv.URL+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	ask := func(user string) (string, []protocol.CanonicalEvent) {
		t.Helper()
		threadID := env.postJSON("/v1/threads", map[string]any{"agentId": agentID, "endUserId": user}, http.StatusCreated)["id"].(string)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stream := env.openSSE(ctx, threadID, 0)
		run := env.postJSON("/v1/threads/"+threadID+"/messages", map[string]any{"content": `call tool: github__list_repos {}`}, http.StatusAccepted)
		events := waitForRunCompletion(t, stream, run["runId"].(string), nil)
		for _, ev := range events {
			if ev.Type == protocol.EventAuthRequired {
				t.Errorf("the end user %s was asked to sign in", user)
			}
		}
		return finalTextOf(events), events
	}

	// Nothing is connected yet: the call says what an admin has to do.
	if _, body := do(http.MethodGet, "/v1/connections"); !strings.Contains(body, `"provider":"github"`) || !strings.Contains(body, `"connected":false`) {
		t.Fatalf("connections before: %s", body)
	}
	if _, _, err := env.vault.ConnectionAccessToken(context.Background(), "default", "github"); !errors.Is(err, vault.ErrNotConnected) {
		t.Fatalf("token before connecting: %v", err)
	}
	if text, _ := ask("ada"); !strings.Contains(text, "account is not connected") || !strings.Contains(text, "Integrations") {
		t.Fatalf("before connecting: %q", text)
	}

	// The admin connects the workspace's account.
	started := env.postJSON("/v1/connections/github/connect", nil, http.StatusOK)
	resp, err := http.Get(started["connectUrl"].(string))
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), "The workspace's agents can use this account now") {
		t.Fatalf("after signing in: %d %s", resp.StatusCode, page)
	}
	if _, body := do(http.MethodGet, "/v1/connections"); !strings.Contains(body, `"connected":true`) {
		t.Fatalf("connections after: %s", body)
	}

	// Two different end users get the workspace's account, each time with a fresh token.
	for i, user := range []string{"ada", "grace"} {
		if text, _ := ask(user); !strings.Contains(text, "yaaf-dev/yaaf") {
			t.Fatalf("%s's call: %q", user, text)
		}
		valid, refreshes, last := env.sims.OAuthTokenState()
		if last != "Bearer "+valid || !strings.Contains(valid, "refreshed") || refreshes < i+1 {
			t.Fatalf("after %s's call: sent %q, valid %q, %d refreshes", user, last, valid, refreshes)
		}
	}
	// Other code gets the token the same way, with its expiry.
	tok, expires, err := env.vault.ConnectionAccessToken(context.Background(), "default", "github")
	if valid, _, _ := env.sims.OAuthTokenState(); err != nil || tok != valid || expires.IsZero() {
		t.Fatalf("ConnectionAccessToken: %q (valid %q), expires %v, %v", tok, valid, expires, err)
	}
	// No end user got a connection of their own out of this.
	if _, body := do(http.MethodGet, "/v1/users/ada/connections"); strings.Contains(body, "github") {
		t.Fatalf("ada has a connection: %s", body)
	}

	// Disconnected, the calls stop working again.
	if code, body := do(http.MethodDelete, "/v1/connections/github"); code != http.StatusOK {
		t.Fatalf("disconnect: %d %s", code, body)
	}
	if text, _ := ask("ada"); !strings.Contains(text, "account is not connected") {
		t.Fatalf("after disconnecting: %q", text)
	}
}
