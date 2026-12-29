package spec

import "testing"

func TestAppActionsValidation(t *testing.T) {
	ok := AppActionSpec{Name: "open_record", Description: "Opens a record", InputSchema: map[string]any{"type": "object"}}
	with := func(f func(*AppActionSpec)) []AppActionSpec { a := ok; f(&a); return []AppActionSpec{a} }
	for name, tc := range map[string]struct {
		actions []AppActionSpec
		servers []MCPServerSpec
		valid   bool
	}{
		"valid":             {actions: []AppActionSpec{ok}, valid: true},
		"no name":           {actions: with(func(a *AppActionSpec) { a.Name = "" })},
		"double underscore": {actions: with(func(a *AppActionSpec) { a.Name = "a__b" })},
		"space":             {actions: with(func(a *AppActionSpec) { a.Name = "a b" })},
		"no description":    {actions: with(func(a *AppActionSpec) { a.Description = " " })},
		"not an object":     {actions: with(func(a *AppActionSpec) { a.InputSchema = map[string]any{"type": "string"} })},
		"too long to wait":  {actions: with(func(a *AppActionSpec) { a.TimeoutSec = 601 })},
		"twice":             {actions: []AppActionSpec{ok, ok}},
		"server named app":  {actions: []AppActionSpec{ok}, servers: []MCPServerSpec{{Name: "app", URL: "https://example.com/mcp"}}},
		"app server alone":  {servers: []MCPServerSpec{{Name: "app", URL: "https://example.com/mcp"}}, valid: true},
	} {
		a := AgentSpec{
			Metadata:     AgentMetadata{Name: "a"},
			Instructions: InstructionsSpec{System: "hi"},
			Runtime:      RuntimeSpec{Harness: HarnessClaudeAgentSDK, Model: "claude-sonnet-4-6"},
			Tools:        ToolsSpec{AppActions: tc.actions, MCPServers: tc.servers},
		}
		if err := a.Validate(); (err == nil) != tc.valid {
			t.Errorf("%s: %v", name, err)
		}
	}
}
