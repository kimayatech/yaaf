package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunFailureHint(t *testing.T) {
	cases := []struct{ harness, msg, want string }{
		{"claude-agent-sdk", "no API key is configured for Anthropic, which ...", ""},
		{"claude-agent-sdk", "Claude Code returned an error result: Invalid API key", "rejected the key"},
		{"openai-agents-sdk", "401 Incorrect API key provided", "OpenAI API rejected the key"},
		{"pi", "context deadline exceeded", "sandbox time limit"},
		{"claude-agent-sdk", "something else broke", ""},
	}
	for _, c := range cases {
		got := runFailureHint(c.harness, c.msg)
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("runFailureHint(%q, %q) = %q, want it to contain %q", c.harness, c.msg, got, c.want)
		}
	}
}

func TestProviderReadyWithoutDataPlane(t *testing.T) {
	for _, k := range []string{"ANTHROPIC_API_KEY", "OPENAI_API_KEY"} {
		t.Setenv(k, "")
	}
	e := newTestEnv(t)
	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	if resp, out := e.do(http.MethodPut, "/v1/model-providers/openai", "", map[string]any{"apiKey": "sk-x", "enabled": true}); resp.StatusCode != http.StatusOK {
		t.Fatalf("save provider: %d %v", resp.StatusCode, out)
	}
	if !e.srv.providerReady(r, "openai") {
		t.Fatal("enabled provider with a stored key reported not ready")
	}
	// The key vanished from the vault (another replica deleted it, say).
	e.srv.Vault.DeleteWorkspaceSecret("__llm:openai")
	if e.srv.providerReady(r, "openai") {
		t.Fatal("provider whose vault key is missing reported ready")
	}
	e.do(http.MethodPut, "/v1/model-providers/openai", "", map[string]any{"apiKey": "sk-x", "enabled": false})
	if e.srv.providerReady(r, "openai") {
		t.Fatal("disabled provider reported ready")
	}
}
