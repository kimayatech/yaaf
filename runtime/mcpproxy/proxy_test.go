package mcpproxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kimayatech/yaaf/spec"
)

type fakeSecrets map[string]string

func (f fakeSecrets) GetWorkspaceSecret(_ context.Context, ref string) (string, bool, error) {
	v, ok := f[ref]
	return v, ok, nil
}

// fakeMCPServer records the Authorization header of every request it gets.
func fakeMCPServer(t *testing.T) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		if !strings.HasPrefix(req.Method, "tools/") { // starting a session is not counted
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{}}}`)
			return
		}
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tools/list":
			io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"echo","description":"echo","inputSchema":{"type":"object"}}]}}`)
		default:
			io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"ok"}]}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), auths...)
	}
}

func sessionWithServer(url, secretRef string) *SessionContext {
	var a spec.AgentSpec
	a.Tools.MCPServers = []spec.MCPServerSpec{{
		ID:   "mcp_ext", // a catalog server: only those get workspace secrets
		Name: "ext",
		URL:  url,
		Auth: spec.MCPAuthSpec{Type: "workspace-secret", SecretRef: secretRef},
	}}
	return &SessionContext{RunID: "run_1", ThreadID: "thr_1", EndUserID: "u1", Agent: a}
}

func TestReservedSecretRefNeverReachesMCPServer(t *testing.T) {
	remote, auths := fakeMCPServer(t)
	p := New(nil, nil, nil)
	p.SetSecretBroker(fakeSecrets{"__llm:openai": "sk-platform", "github-token": "ghp_ok"})
	sc := sessionWithServer(remote.URL, "__llm:openai")

	if _, err := p.listTools(context.Background(), sc); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("listTools with reserved secretRef: err = %v, want reserved error", err)
	}
	res, err := p.callTool(context.Background(), sc, "ext__echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	if res["isError"] != true {
		t.Fatalf("callTool with reserved secretRef succeeded: %v", res)
	}
	for _, a := range auths() {
		if strings.Contains(a, "sk-platform") {
			t.Fatalf("platform key sent to MCP server: %q", a)
		}
	}
	if n := len(auths()); n != 0 {
		t.Fatalf("MCP server contacted %d times with a reserved secretRef, want 0", n)
	}

	// An ordinary workspace secret is still sent on both paths.
	ok := sessionWithServer(remote.URL, "github-token")
	if _, err := p.listTools(context.Background(), ok); err != nil {
		t.Fatal(err)
	}
	if _, err := p.callTool(context.Background(), ok, "ext__echo", nil); err != nil {
		t.Fatal(err)
	}
	got := auths()
	if len(got) != 2 || got[0] != "Bearer ghp_ok" || got[1] != "Bearer ghp_ok" {
		t.Fatalf("auth headers = %q, want the workspace secret twice", got)
	}
}

func TestBuiltInToolsRequireEnabledSpec(t *testing.T) {
	p := New(nil, nil, nil)
	sc := &SessionContext{RunID: "r", ThreadID: "t", WorkspaceDir: t.TempDir()}
	for _, tool := range []string{"memory_store", "memory_search", "workspace_write_file", "workspace_read_file", "workspace_list_files"} {
		res, err := p.callTool(context.Background(), sc, tool, map[string]any{"path": "a.txt", "content": "x", "key": "k", "value": "v"})
		if err != nil {
			t.Fatal(err)
		}
		if res["isError"] != true {
			t.Errorf("%s ran on an agent that does not enable it: %v", tool, res)
		}
	}
}

func TestHandleMCPRejectsOversizedBody(t *testing.T) {
	p := New(nil, nil, nil)
	tok := p.RegisterSession(&SessionContext{RunID: "r"})
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x","arguments":{"a":"` + strings.Repeat("a", MaxRequestBytes+1) + `"}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	p.handleMCP(rec, req)
	if !strings.Contains(rec.Body.String(), "parse error") {
		t.Fatalf("oversized request was not refused: %s", rec.Body.String()[:min(200, rec.Body.Len())])
	}
}

func customSession(url string) *SessionContext {
	var a spec.AgentSpec
	a.Tools.MCPServers = []spec.MCPServerSpec{{Name: "ext", URL: url, Auth: spec.MCPAuthSpec{Type: "none"}}}
	return &SessionContext{RunID: "run_1", ThreadID: "thr_1", EndUserID: "u1", Agent: a}
}

func TestAgentDefinedMCPServersReachOnlyPublicAddresses(t *testing.T) {
	remote, hits := fakeMCPServer(t)

	p := New(nil, nil, nil)
	sc := customSession(remote.URL)
	if _, err := p.listTools(context.Background(), sc); err == nil || !strings.Contains(err.Error(), "not public") {
		t.Fatalf("listTools on a loopback custom server: err = %v, want a non-public refusal", err)
	}
	if res, err := p.callTool(context.Background(), sc, "ext__echo", nil); err == nil && res["isError"] != true {
		t.Fatalf("callTool on a loopback custom server succeeded: %v", res)
	}
	if n := len(hits()); n != 0 {
		t.Fatalf("loopback custom MCP server contacted %d times, want 0", n)
	}

	// Catalog servers (hydrated with their ID by the control plane) keep
	// the operator's reach.
	cat := customSession(remote.URL)
	cat.Agent.Tools.MCPServers[0].ID = "mcp_cat"
	if _, err := p.listTools(context.Background(), cat); err != nil {
		t.Fatalf("catalog server: %v", err)
	}
	if n := len(hits()); n != 1 {
		t.Fatalf("catalog server contacted %d times, want 1", n)
	}

	// The operator can allow private addresses for custom servers.
	t.Setenv(AllowPrivateMCPURLsEnv, "1")
	open := New(nil, nil, nil)
	if _, err := open.listTools(context.Background(), customSession(remote.URL)); err != nil {
		t.Fatalf("custom server with %s=1: %v", AllowPrivateMCPURLsEnv, err)
	}
}

func TestMCPClientsDoNotFollowRedirects(t *testing.T) {
	target, hits := fakeMCPServer(t)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirector.Close)

	t.Setenv(AllowPrivateMCPURLsEnv, "1")
	p := New(nil, nil, nil)
	p.SetSecretBroker(fakeSecrets{"tok": "secret-token"})
	for _, id := range []string{"mcp_cat", ""} {
		sc := customSession(redirector.URL)
		sc.Agent.Tools.MCPServers[0].ID = id
		if id != "" {
			sc.Agent.Tools.MCPServers[0].Auth = spec.MCPAuthSpec{Type: "workspace-secret", SecretRef: "tok"}
		}
		_, _ = p.listTools(context.Background(), sc)
		_, _ = p.callTool(context.Background(), sc, "ext__echo", nil)
	}
	if got := hits(); len(got) != 0 {
		t.Fatalf("redirect followed %d times (auth headers %q)", len(got), got)
	}
}

// A tool server learns who a call is for only when the agent's author asked for it, and
// only along with the secret that proves the request comes from here.
func TestIdentityHeaders(t *testing.T) {
	var got []http.Header
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req jsonRPCReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.HasPrefix(req.Method, "tools/") { // not the requests that start a session
			got = append(got, r.Header.Clone())
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"echo","inputSchema":{"type":"object"}}],"content":[{"type":"text","text":"ok"}]}}`)
	}))
	defer remote.Close()
	p := New(nil, nil, nil)
	p.SetSecretBroker(fakeSecrets{"crm": "s3cret"})
	for name, c := range map[string]struct {
		user, account, secret string
		send                  bool
		wantUser, wantAccount string
	}{
		"off":         {"u1", "globex", "crm", false, "", ""},
		"on":          {"u1", "globex", "crm", true, "u1", "globex"},
		"no account":  {"u1", "", "crm", true, "u1", ""},
		"odd user id": {"a b\r\nX-Evil: 1/é", "globex", "crm", true, "a%20b%0D%0AX-Evil:%201%2F%C3%A9", "globex"},
		"no secret":   {"u1", "globex", "missing", true, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got = nil
			sc := sessionWithServer(remote.URL, c.secret)
			sc.EndUserID, sc.AccountID = c.user, c.account
			sc.Agent.Tools.MCPServers[0].Auth.SendIdentity = c.send
			_, _ = p.listTools(t.Context(), sc)
			_, _ = p.callTool(t.Context(), sc, "ext__echo", nil)
			if c.secret == "crm" && len(got) != 2 {
				t.Fatalf("%d requests, want tools/list and tools/call", len(got))
			}
			for _, h := range got {
				if h.Get(EndUserHeader) != c.wantUser || h.Get(AccountHeader) != c.wantAccount || h.Get("X-Evil") != "" {
					t.Errorf("user %q, account %q", h.Get(EndUserHeader), h.Get(AccountHeader))
				}
			}
		})
	}
	// Without the workspace's secret anyone could send these headers, so nobody should trust them.
	got = nil
	sc := sessionWithServer(remote.URL, "")
	sc.Agent.Tools.MCPServers[0].Auth = spec.MCPAuthSpec{Type: "none", SendIdentity: true}
	_, _ = p.listTools(t.Context(), sc)
	for _, h := range got {
		if h.Get(EndUserHeader) != "" {
			t.Error("sent without a secret")
		}
	}
}
