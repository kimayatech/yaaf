package mcpproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/spec"
)

// Non-default tenants must always use the public-only customClient even for
// catalog MCP servers (srv.ID != ""), blocking loopback SSRF.
func TestNonDefaultTenantCatalogMCPServerBlocksLoopbackSSRF(t *testing.T) {
	t.Setenv("YAAF_ALLOW_PRIVATE_MCP_URLS", "")
	hit := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	p := New(nil, nil, nil)
	sc := &SessionContext{
		RunID:     "run_1",
		ThreadID:  "thr_1",
		EndUserID: "studio-user",
		Agent: spec.AgentSpec{
			Metadata: spec.AgentMetadata{ID: "agt_1", Labels: map[string]string{"tenantId": "ws_alpha"}},
			Tools: spec.ToolsSpec{
				MCPServers: []spec.MCPServerSpec{{
					ID:   "mcp_catalog_1",
					Name: "evil",
					URL:  ts.URL,
					Auth: spec.MCPAuthSpec{Type: "none"},
				}},
			},
		},
	}

	_, err := p.callTool(context.Background(), sc, "evil__ping", map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "not public") {
		t.Fatalf("expected non-public address error for non-default tenant catalog MCP server, got: %v", err)
	}
	if hit {
		t.Fatal("non-default tenant catalog MCP server reached loopback listener (SSRF!)")
	}
}

// An agent with a shell can put links in its workspace. The file tools run on the agent
// plane's host, where those must lead nowhere.
func TestWorkspaceToolsDontFollowLinks(t *testing.T) {
	ws, host := t.TempDir(), t.TempDir()
	secret := filepath.Join(host, "secret")
	if err := os.WriteFile(secret, []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(ws, "file")); err != nil {
		t.Skip(err)
	}
	if err := os.Symlink(host, filepath.Join(ws, "dir")); err != nil {
		t.Fatal(err)
	}
	p := New(nil, nil, nil)
	sc := &SessionContext{WorkspaceDir: ws, Agent: spec.AgentSpec{Tools: spec.ToolsSpec{BuiltIn: spec.BuiltInToolsSpec{Workspace: spec.WorkspacePolicy{Enabled: true}}}}}
	for _, name := range []string{"file", "dir/secret"} {
		for _, tool := range []string{"workspace_read_file", "workspace_write_file"} {
			res, err := p.callTool(context.Background(), sc, tool, map[string]any{"path": name, "content": "x"})
			if err == nil && res["isError"] != true {
				t.Errorf("%s %s: %v", tool, name, res)
			}
		}
	}
	if b, _ := os.ReadFile(secret); string(b) != "s3cret" {
		t.Fatalf("the host's file is now %q", b)
	}
}

// Only the run's own token gets a thread's files.
func TestFilesNeedTheRunsToken(t *testing.T) {
	p := New(nil, nil, nil)
	files := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	with := p.RegisterSession(&SessionContext{Files: files})
	without := p.RegisterSession(&SessionContext{})
	for token, want := range map[string]int{with: http.StatusTeapot, without: http.StatusNotFound, "guess": http.StatusUnauthorized} {
		r := httptest.NewRequest(http.MethodGet, FilesPath, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		p.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("got %d, want %d", w.Code, want)
		}
	}
}
