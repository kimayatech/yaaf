package mcpproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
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
