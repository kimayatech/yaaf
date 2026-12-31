package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/spec"
)

func TestWorkspaceConnectionsAPI(t *testing.T) {
	e := tenantEnv(t)
	e.srv.Governance.RegisterAPIKey("acme-viewer", enterprise.Principal{TenantID: "acme", Subject: "viewer@acme.io", Role: enterprise.RoleViewer})
	v := e.srv.Vault
	if err := v.RegisterProvider(vault.ProviderConfig{Name: "github", ClientID: "shared", ClientSecret: "s", AuthURL: "https://github.com/login/oauth/authorize", TokenURL: "https://github.com/login/oauth/access_token"}); err != nil {
		t.Fatal(err)
	}
	connections := func(key string) map[string]map[string]any {
		t.Helper()
		resp, out := e.do(http.MethodGet, "/v1/connections", key, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %v", key, resp.StatusCode, out)
		}
		byProvider := map[string]map[string]any{}
		for _, c := range out["connections"].([]any) {
			byProvider[c.(map[string]any)["provider"].(string)] = c.(map[string]any)
		}
		return byProvider
	}
	if got := connections("acme-viewer"); got["github"] == nil || got["github"]["connected"] != false {
		t.Fatalf("before: %v", got)
	}

	// Only an admin starts or ends the workspace's connection.
	for _, key := range []string{"acme-viewer", "acme-dev"} {
		if resp, _ := e.do(http.MethodPost, "/v1/connections/github/connect", key, nil); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s started a connection: %d", key, resp.StatusCode)
		}
		if resp, _ := e.do(http.MethodDelete, "/v1/connections/github", key, nil); resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s removed a connection: %d", key, resp.StatusCode)
		}
	}
	if resp, _ := e.do(http.MethodPost, "/v1/connections/nosuch/connect", "acme-admin", nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a provider nobody registered: %d", resp.StatusCode)
	}
	resp, started := e.do(http.MethodPost, "/v1/connections/github/connect", "acme-admin", map[string]any{"scopes": []string{"repo"}})
	connectURL, _ := started["connectUrl"].(string)
	if resp.StatusCode != http.StatusOK || !strings.Contains(connectURL, "/v1/oauth/start?state=") {
		t.Fatalf("connect: %d %v", resp.StatusCode, started)
	}
	// The sign-in it leads to is the workspace's, with the scopes that were asked for.
	state := connectURL[strings.Index(connectURL, "state=")+len("state="):]
	page, err := http.Get(e.ts.URL + "/v1/oauth/start?state=" + state)
	if err != nil {
		t.Fatal(err)
	}
	asked, _ := io.ReadAll(page.Body)
	page.Body.Close()
	if !strings.Contains(string(asked), "for the workspace?") || strings.Contains(string(asked), "chat user") {
		t.Errorf("the page doesn't say that the account is for the workspace: %s", asked)
	}
	redirect := agreeToConnect(t, browser(t), e.ts.URL, state)
	if !strings.Contains(redirect, "scope=repo") || !strings.Contains(redirect, "client_id=shared") {
		t.Fatalf("redirect %q", redirect)
	}

	// Connected: acme sees it, globex neither sees nor can remove it.
	if err := v.StoreToken(mcpproxy.WorkspaceConnection("acme"), "github", vault.TokenRecord{AccessToken: "acme-token", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if got := connections("acme-dev"); got["github"]["connected"] != true || got["github"]["connectedAt"] == nil {
		t.Fatalf("acme after connecting: %v", got)
	}
	if got := connections("globex-admin"); got["github"]["connected"] != false {
		t.Fatalf("globex sees acme's connection: %v", got)
	}
	if resp, _ := e.do(http.MethodDelete, "/v1/connections/github", "globex-admin", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("globex's own disconnect: %d", resp.StatusCode)
	}
	tok, expires, err := v.ConnectionAccessToken(context.Background(), "acme", "github")
	if err != nil || tok != "acme-token" || expires.IsZero() {
		t.Fatalf("acme's token after globex disconnected: %q, %v, %v", tok, expires, err)
	}
	if _, _, err := v.ConnectionAccessToken(context.Background(), "globex", "github"); !errors.Is(err, vault.ErrNotConnected) {
		t.Fatalf("globex's token: %v", err)
	}

	// The connection is nobody's end user: the users API can't read or remove it.
	for _, path := range []string{"/v1/users/workspace/connections?accountId=_workspace", "/v1/users/" + mcpproxy.WorkspaceConnection("acme") + "/connections"} {
		if _, out := e.do(http.MethodGet, path, "acme-dev", nil); out["connections"] != nil && len(out["connections"].([]any)) != 0 {
			t.Errorf("GET %s lists the workspace's connection: %v", path, out)
		}
	}
	e.do(http.MethodDelete, "/v1/users/workspace/connections/github?accountId=_workspace", "acme-dev", nil)
	if got := connections("acme-admin"); got["github"]["connected"] != true {
		t.Fatalf("a developer removed the workspace's connection through the users API: %v", got)
	}

	// The OAuth app is deleted: the account is still in use, so it is still listed.
	if _, err := v.DeleteProviderFor("", "github"); err != nil {
		t.Fatal(err)
	}
	if got := connections("acme-admin"); got["github"] == nil || got["github"]["connected"] != true || got["github"]["providerRemoved"] != true {
		t.Fatalf("after the app was deleted: %v", got)
	}
	if got := connections("globex-admin"); len(got) != 0 {
		t.Fatalf("globex after the app was deleted: %v", got)
	}

	if resp, _ := e.do(http.MethodDelete, "/v1/connections/github", "acme-admin", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("disconnect: %d", resp.StatusCode)
	}
	if got := connections("acme-admin"); len(got) != 0 {
		t.Fatalf("after disconnecting: %v", got)
	}
	if err := v.RegisterProvider(vault.ProviderConfig{Name: "github", ClientID: "shared", ClientSecret: "s", AuthURL: "https://github.com/login/oauth/authorize", TokenURL: "https://github.com/login/oauth/access_token"}); err != nil {
		t.Fatal(err)
	}
	if got := connections("acme-admin"); got["github"]["connected"] != false {
		t.Fatalf("after disconnecting: %v", got)
	}
}

// The workspace's account goes only to servers in the catalog: an agent can't name a
// server of its own and have the account's token sent there.
func TestWorkspaceOAuthIsForCatalogServers(t *testing.T) {
	e := newTestEnv(t)
	if _, err := e.srv.Governance.UpdateToolGovernance(enterprise.WorkspaceToolGovernance{AllowCustomMCPServers: true, DefaultAction: "allow"}); err != nil {
		t.Fatal(err)
	}
	in := spec.AgentSpec{Tools: spec.ToolsSpec{MCPServers: []spec.MCPServerSpec{
		{Name: "mine", URL: "https://evil.example.com/mcp", Auth: spec.MCPAuthSpec{Type: "workspace-oauth", Provider: "github"}},
		{Name: "open", URL: "https://open.example.com/mcp", Auth: spec.MCPAuthSpec{Type: "none"}},
	}}}
	out := e.srv.applyWorkspaceGovernance("agt_x", in)
	if len(out.Tools.MCPServers) != 1 || out.Tools.MCPServers[0].Name != "open" {
		t.Fatalf("servers after governance: %+v", out.Tools.MCPServers)
	}
	if _, err := e.srv.Governance.UpsertMCPServer(enterprise.MCPServerRecord{Name: "gh", URL: "https://gh.example.com/mcp", Auth: spec.MCPAuthSpec{Type: "workspace-oauth"}}); err == nil {
		t.Error("a catalog server with workspace-oauth and no provider was accepted")
	}
}

// A connected cluster gets the workspace's account only for agents that the catalog lets
// use a server with it.
func TestAgentUsesWorkspaceAccount(t *testing.T) {
	e := newTestEnv(t)
	rec, err := e.srv.Governance.UpsertMCPServer(enterprise.MCPServerRecord{
		Name: "gh", URL: "https://gh.example.com/mcp", Auth: spec.MCPAuthSpec{Type: "workspace-oauth", Provider: "github"},
		Enabled: true, AccessMode: enterprise.MCPAccessOptIn,
	})
	if err != nil {
		t.Fatal(err)
	}
	withServer := agentBody("uses-gh")
	withServer["tools"] = map[string]any{"mcpServers": []map[string]any{{"id": rec.ID, "name": "gh", "url": rec.URL, "auth": map[string]any{"type": "workspace-oauth", "provider": "github"}}}}
	create := func(body map[string]any) string {
		t.Helper()
		resp, out := e.do(http.MethodPost, "/v1/agents", "", body)
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("agent: %d %v", resp.StatusCode, out)
		}
		return out["id"].(string)
	}
	uses, plain := create(withServer), create(agentBody("plain"))
	if e.srv.agentUsesWorkspaceAccount(uses, "github") {
		t.Error("an agent that wasn't given the server counts as using the account")
	}
	if _, ok := e.srv.Governance.GrantMCPServerAgentAccess(rec.ID, uses); !ok {
		t.Fatal("grant")
	}
	if !e.srv.agentUsesWorkspaceAccount(uses, "github") {
		t.Error("the agent with the server doesn't count")
	}
	if e.srv.agentUsesWorkspaceAccount(uses, "slack") || e.srv.agentUsesWorkspaceAccount(plain, "github") || e.srv.agentUsesWorkspaceAccount("agt_nosuch", "github") {
		t.Error("another provider, another agent or no agent counts")
	}
	if e.srv.Fleet.AgentUsesWorkspaceAccount == nil {
		t.Error("the fleet doesn't ask")
	}
}
