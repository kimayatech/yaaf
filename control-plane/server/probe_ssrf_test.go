package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/spec"
)

func mcpSim(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"ping"}]}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestMCPProbeRefusesPrivateAddresses(t *testing.T) {
	e := newTestEnv(t)
	var hits atomic.Int32
	sim := mcpSim(t, &hits)
	resp, out := e.do(http.MethodPost, "/v1/mcp-servers/test", "", map[string]any{"url": sim.URL, "auth": map[string]any{"type": "none"}})
	if resp.StatusCode != http.StatusOK || out["ok"] != false || hits.Load() != 0 {
		t.Fatalf("loopback probe: %d %v with %d upstream hits, want ok=false and none", resp.StatusCode, out, hits.Load())
	}
	e.srv.AllowPrivateProbes = true
	resp, out = e.do(http.MethodPost, "/v1/mcp-servers/test", "", map[string]any{"url": sim.URL, "auth": map[string]any{"type": "none"}})
	if resp.StatusCode != http.StatusOK || out["ok"] != true || hits.Load() == 0 {
		t.Fatalf("loopback probe with AllowPrivateProbes: %d %v", resp.StatusCode, out)
	}
}

func TestProbesRejectTrickyURLs(t *testing.T) {
	e := newTestEnv(t)
	e.srv.AllowPrivateProbes = true
	var hits atomic.Int32
	sim := mcpSim(t, &hits)
	for _, u := range []string{"http://user:pw@" + strings.TrimPrefix(sim.URL, "http://"), sim.URL + "/#x", "ftp://example.com", "http:///nohost"} {
		_, out := e.do(http.MethodPost, "/v1/mcp-servers/test", "", map[string]any{"url": u, "auth": map[string]any{"type": "none"}})
		if out["ok"] != false {
			t.Errorf("MCP probe accepted %q: %v", u, out)
		}
	}
	for _, u := range []string{sim.URL + "/#", sim.URL + "/?a=b", "http://k:s@" + strings.TrimPrefix(sim.URL, "http://")} {
		_, out := e.do(http.MethodPost, "/v1/model-providers/openai/test", "", map[string]any{"baseUrl": u, "apiKey": "dummy"})
		if out["ok"] != false || !strings.Contains(out["error"].(string), "baseUrl") {
			t.Errorf("provider probe accepted %q: %v", u, out)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("rejected URLs still reached the server %d times", hits.Load())
	}
}

func TestProbesDoNotFollowRedirects(t *testing.T) {
	var internal atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { internal.Add(1) }))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/latest/meta-data", http.StatusFound)
	}))
	defer redirector.Close()

	e := newTestEnv(t)
	e.srv.AllowPrivateProbes = true
	if _, _, err := probeModelProvider(context.Background(), e.srv.probeClient(false), "openai", redirector.URL, "k"); err == nil {
		t.Fatal("a redirect answer was treated as success")
	}
	if _, _, err := e.srv.probeMCPServer(context.Background(), redirector.URL, specAuthNone()); err == nil {
		t.Fatal("MCP probe treated a redirect as success")
	}
	if internal.Load() != 0 {
		t.Fatal("probe followed a redirect")
	}
}

func TestProviderProbeBlockedWithoutFlag(t *testing.T) {
	var hits atomic.Int32
	sim := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
	}))
	defer sim.Close()
	e := newTestEnv(t)
	_, out := e.do(http.MethodPost, "/v1/model-providers/openai/test", "", map[string]any{"baseUrl": sim.URL, "apiKey": "dummy"})
	if out["ok"] != false || hits.Load() != 0 {
		t.Fatalf("loopback provider probe without AllowPrivateProbes: %v (%d hits)", out, hits.Load())
	}
}

func specAuthNone() spec.MCPAuthSpec { return spec.MCPAuthSpec{Type: "none"} }

func TestNormalizeMCPURLCanonicalizes(t *testing.T) {
	want := normalizeMCPURL("https://mcp.example.com/mcp")
	for _, u := range []string{
		"https://mcp.example.com/mcp/",
		"HTTPS://MCP.Example.com:443/mcp",
		"https://mcp.example.com/mcp?x=1",
		"https://mcp.example.com/mcp#frag",
		"https://mcp.example.com/./mcp",
		"https://mcp.example.com/a/../mcp",
		"https://mcp.example.com./mcp",
		"https://user:pw@mcp.example.com/mcp",
		"https://mcp.example.com/%6dcp",
		"  https://mcp.example.com//mcp  ",
		// The port is a number, and the scheme (with its default port) is
		// not significant for catalog matching.
		"https://mcp.example.com:0443/mcp",
		"https://mcp.example.com:00443/mcp",
		"http://mcp.example.com/mcp",
		"http://mcp.example.com:80/mcp",
		"http://mcp.example.com:080/mcp",
		"http://mcp.example.com:443/mcp",
		"HTTP://mcp.example.com/mcp",
		"ws://mcp.example.com/mcp",
	} {
		if got := normalizeMCPURL(u); got != want {
			t.Errorf("normalizeMCPURL(%q) = %q, want %q", u, got, want)
		}
	}
	for _, u := range []string{"https://mcp.example.com:8443/mcp", "http://mcp.example.com:08443/mcp", "https://mcp.example.com/other"} {
		if normalizeMCPURL(u) == want {
			t.Errorf("%s collapsed into %s", u, want)
		}
	}
	if normalizeMCPURL("https://mcp.example.com:08443/mcp") != normalizeMCPURL("http://mcp.example.com:8443/mcp") {
		t.Error("leading zeros on a non-default port were significant")
	}
}

func TestCustomMCPURLVariantNeedsCatalogOptIn(t *testing.T) {
	e := newTestEnv(t)
	if _, err := e.srv.Governance.UpsertMCPServer(enterprise.MCPServerRecord{
		Name: "crm", URL: "https://crm.example.com/mcp", Transport: "streamable-http",
		Auth: spec.MCPAuthSpec{Type: "none"}, Enabled: false,
	}); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"https://crm.example.com:443/mcp", "https://crm.example.com/mcp?", "https://crm.example.com/mcp#x", "https://crm.example.com/./mcp", "https://crm.example.com:0443/mcp", "http://crm.example.com/mcp", "http://crm.example.com:080/mcp"} {
		in := spec.AgentSpec{Tools: spec.ToolsSpec{MCPServers: []spec.MCPServerSpec{{Name: "my-crm", URL: u, Auth: spec.MCPAuthSpec{Type: "none"}}}}}
		out := e.srv.applyWorkspaceGovernance("agt_x", in)
		if len(out.Tools.MCPServers) != 0 {
			t.Errorf("custom server %q bypassed the disabled catalog entry: %+v", u, out.Tools.MCPServers)
		}
	}
}

func TestMCPProbeLimitsTheAnswer(t *testing.T) {
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}` + strings.Repeat(" ", 3<<20)))
	}))
	defer big.Close()
	e := newTestEnv(t)
	e.srv.AllowPrivateProbes = true
	if _, _, err := e.srv.probeMCPServer(context.Background(), big.URL, specAuthNone()); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("an answer over the limit: %v", err)
	}
}

// A server that keeps sessions answers tools/list only inside one, so the check starts one
// and ends it afterwards.
func TestMCPProbeUsesASession(t *testing.T) {
	var mu sync.Mutex
	var ended []string
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodDelete {
			ended = append(ended, r.Header.Get("Mcp-Session-Id"))
			return
		}
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == "initialize":
			w.Header().Set("Mcp-Session-Id", "probe-1")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{}}}`))
		case r.Header.Get("Mcp-Session-Id") != "probe-1":
			http.Error(w, "a session id is required", http.StatusBadRequest)
		case req.Method == "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"open_page","description":"Open a page"}]}}`))
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer remote.Close()
	e := newTestEnv(t)
	e.srv.AllowPrivateProbes = true
	tools, _, err := e.srv.probeMCPServer(context.Background(), remote.URL, specAuthNone())
	if err != nil || len(tools) != 1 || tools[0].Name != "open_page" {
		t.Fatalf("tools = %v, err = %v", tools, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ended) != 1 || ended[0] != "probe-1" {
		t.Errorf("sessions ended: %v, want probe-1", ended)
	}
}
