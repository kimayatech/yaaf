package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
)

// Every known server can go into the catalog as it is listed.
func TestMCPGallery(t *testing.T) {
	e := tenantEnv(t)
	resp, out := e.do(http.MethodGet, "/v1/mcp-gallery", "acme-dev", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list: %d %v", resp.StatusCode, out)
	}
	listed, _ := out["servers"].([]any)
	if len(listed) != len(enterprise.MCPGallery()) || len(listed) < 3 {
		t.Fatalf("listed %d servers", len(listed))
	}
	keys := map[string]bool{}
	for _, g := range enterprise.MCPGallery() {
		if keys[g.Key] || g.Key == "" || g.DisplayName == "" || g.Description == "" || g.Notes == "" {
			t.Errorf("%q: a key twice, or a field left empty", g.Key)
		}
		keys[g.Key] = true
		if !strings.HasPrefix(g.URL, "https://") || !strings.HasPrefix(g.DocsURL, "https://") {
			t.Errorf("%s: addresses %q and %q", g.Key, g.URL, g.DocsURL)
		}
		if g.Auth.Type != "workspace-oauth" && g.Auth.Type != "workspace-secret" {
			t.Errorf("%s: sign-in %q isn't one the workspace holds", g.Key, g.Auth.Type)
		}
		resp, out := e.do(http.MethodPost, "/v1/mcp-servers", "acme-admin", map[string]any{"name": g.Name, "description": g.Description, "url": g.URL, "auth": g.Auth})
		if resp.StatusCode != http.StatusCreated {
			t.Errorf("%s: the catalog refused it: %d %v", g.Key, resp.StatusCode, out)
		}
	}
	if !keys["github"] {
		t.Error("GitHub isn't listed")
	}
}
