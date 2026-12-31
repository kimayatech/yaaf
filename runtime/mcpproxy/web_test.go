package mcpproxy

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/kimayatech/yaaf/runtime/egress"
	"github.com/kimayatech/yaaf/spec"
)

func TestWebFetchRules(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hello")) }))
	defer srv.Close()
	p := New(nil, nil, nil)
	has := func(sc *SessionContext) bool {
		tools, err := p.listTools(t.Context(), sc)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(tools, func(tool mcpTool) bool { return tool.Name == "web_fetch" })
	}
	call := func(sc *SessionContext, url string) string {
		t.Helper()
		got, err := p.callTool(t.Context(), sc, "web_fetch", map[string]any{"url": url})
		if err != nil {
			t.Fatal(err)
		}
		if got["isError"] != true {
			t.Errorf("%s was read: %v", url, got)
		}
		return got["content"].([]map[string]any)[0]["text"].(string)
	}
	on := &SessionContext{}
	on.Agent.Policies.DefaultAction = "allow"
	on.Agent.Tools.BuiltIn.WebFetch.Enabled = true
	if has(on) {
		t.Error("offered without a way out")
	}
	p.Web = egress.New(true)
	off := &SessionContext{}
	off.Agent.Policies.DefaultAction = "allow"
	if !has(on) || has(off) {
		t.Error("the tool isn't offered as the agent has it")
	}
	expect := func(got, want string) {
		t.Helper()
		if !strings.Contains(got, want) {
			t.Errorf("%q, want %q", got, want)
		}
	}
	expect(call(off, srv.URL), "not enabled")
	expect(call(on, srv.URL), "private address")                             // this machine
	expect(call(on, "http://169.254.169.254/latest/"), "private address")    // cloud metadata
	expect(call(on, "http://[::ffff:10.0.0.1]/"), "private address")         // written another way
	expect(call(on, "http://nowhere.invalid/"), "there is no host nowhere.") // and nothing about the resolver

	// The agent can't open a private address by naming it. Only an environment can.
	on.Agent.Tools.BuiltIn.WebFetch.AllowedHosts = []string{"10.255.255.1", "example.com"}
	expect(call(on, "http://10.255.255.1/"), "private address")
	expect(call(on, "http://example.org/"), "isn't among the hosts")
	on.Network = &spec.SandboxNetwork{Access: spec.NetworkLimited, AllowedHosts: []string{"example.org"}}
	expect(call(on, "http://example.org/"), "isn't among the hosts") // the agent's own rules
	expect(call(on, "http://example.com/"), "isn't among the hosts") // the environment's

	on.Agent.Policies.ToolRules = []spec.ToolPolicyRule{{Pattern: "web_fetch", Action: spec.PolicyActionBlock, Reason: "no web on Fridays"}}
	expect(call(on, "http://example.com/"), "no web on Fridays")
}
