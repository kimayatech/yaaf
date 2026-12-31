package mcpproxy

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/spec"
)

type fakeAuth struct {
	tokens map[string]string // "owner|provider" -> token
	began  []string
}

func (f *fakeAuth) GetAccessToken(_ context.Context, owner, provider string) (string, bool, error) {
	tok, ok := f.tokens[owner+"|"+provider]
	return tok, ok, nil
}

func (f *fakeAuth) BeginConnectAuth(_ context.Context, _, owner, provider string, _ []string) (string, <-chan struct{}, error) {
	f.began = append(f.began, owner+"|"+provider)
	return "http://connect", make(chan struct{}), nil
}

func TestWorkspaceConnectionIsNobodysEndUser(t *testing.T) {
	for _, tenant := range []string{"", "default", "acme"} {
		owner := WorkspaceConnection(tenant)
		if !IsWorkspaceConnection(owner) {
			t.Errorf("%q is not recognised", owner)
		}
		// No request can name an end user whose scoped id is the workspace's.
		for _, u := range [][2]string{{"_workspace", "workspace"}, {"", "workspace"}, {"", owner}, {"x", owner}} {
			if got := ScopedEndUser(tenant, u[0], u[1]); got == owner || IsWorkspaceConnection(got) {
				t.Errorf("end user %v of %q reads as the workspace's connection: %q", u, tenant, got)
			}
		}
	}
	if IsWorkspaceConnection("tenant:acme:user:workspace") || IsWorkspaceConnection("workspace") {
		t.Error("an end user reads as a workspace connection")
	}
}

// A workspace-oauth server gets the workspace's token, for listing and for calls, and the
// end user is not asked to connect anything.
func TestWorkspaceOAuthUsesTheWorkspacesAccount(t *testing.T) {
	remote, auths := fakeMCPServer(t)
	auth := &fakeAuth{tokens: map[string]string{
		WorkspaceConnection("default") + "|github": "ws-token",
		"u1|github": "user-token",
	}}
	p := New(nil, auth, nil)
	sc := sessionWithServer(remote.URL, "")
	sc.Agent.Tools.MCPServers[0].Auth = spec.MCPAuthSpec{Type: "workspace-oauth", Provider: "github"}
	ctx := context.Background()
	if _, err := p.listTools(ctx, sc); err != nil {
		t.Fatal(err)
	}
	res, err := p.callTool(ctx, sc, "ext__echo", nil)
	if got := resultText(t, res, err); got != "ok" {
		t.Fatalf("call: %q", got)
	}
	for _, a := range auths() {
		if a != "Bearer ws-token" {
			t.Errorf("sent %q, want the workspace's token", a)
		}
	}
	if len(auths()) != 2 {
		t.Errorf("%d requests, want tools/list and tools/call", len(auths()))
	}

	// Not connected: the call says what to do, and nobody is sent to a sign-in page.
	delete(auth.tokens, WorkspaceConnection("default")+"|github")
	res, err = p.callTool(ctx, sc, "ext__echo", nil)
	if got := fmt.Sprint(res); err != nil || res["isError"] != true || !strings.Contains(got, "not connected") {
		t.Fatalf("not connected: %v", res)
	}
	if len(auth.began) != 0 {
		t.Errorf("a sign-in was started: %v", auth.began)
	}

	// A server that an agent defines itself can't use the workspace's account.
	auth.tokens[WorkspaceConnection("default")+"|github"] = "ws-token"
	t.Setenv(AllowPrivateMCPURLsEnv, "1")
	own := New(nil, auth, nil)
	sc.Agent.Tools.MCPServers[0].ID = ""
	before := len(auths())
	res, err = own.callTool(ctx, sc, "ext__echo", nil)
	if got := fmt.Sprint(res); err != nil || res["isError"] != true || !strings.Contains(got, "not in the workspace catalog") {
		t.Fatalf("an agent's own server: %v", res)
	}
	if len(auths()) != before {
		t.Error("the server was called")
	}
}
