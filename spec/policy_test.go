package spec

import "testing"

func TestCanonicalToolNameKeepsServerName(t *testing.T) {
	if got := CanonicalToolName("workspace_ops__drop"); got != "workspace_ops:drop" {
		t.Fatalf("CanonicalToolName = %q, want workspace_ops:drop", got)
	}
}

func TestWorkspaceDefaultIsAFloor(t *testing.T) {
	agent := AgentSpec{}
	agent.Policies.WorkspaceDefaultAction = PolicyActionApprove
	agent.Policies.ToolRules = []ToolPolicyRule{{Pattern: "*", Action: PolicyActionAllow, Scope: "agent"}}
	d := EvaluateToolPolicy("github__delete_repo", nil, agent, PolicyActionAllow)
	if d.Action != PolicyActionApprove {
		t.Fatalf("an agent allow rule must not lift the workspace default; got %q (%s)", d.Action, d.Reason)
	}
}

func TestWorkspaceDefaultFloorWithNoRules(t *testing.T) {
	agent := AgentSpec{}
	agent.Policies.WorkspaceDefaultAction = PolicyActionBlock
	d := EvaluateToolPolicy("github__delete_repo", nil, agent, PolicyActionAllow)
	if d.Action != PolicyActionBlock || d.Source != "workspace" {
		t.Fatalf("an agent with no rules must still get the workspace default; got %q (%s)", d.Action, d.Reason)
	}
	approver := agentWith(PolicyActionApprove)
	if !approver.RequiresApproval("github__delete_repo") {
		t.Fatal("RequiresApproval ignored the workspace default for an agent with no rules")
	}
	// A stricter default action still wins over a looser floor.
	agent.Policies.WorkspaceDefaultAction = PolicyActionWarn
	if d := EvaluateToolPolicy("x", nil, agent, PolicyActionBlock); d.Action != PolicyActionBlock {
		t.Fatalf("floor loosened a stricter default: %q", d.Action)
	}
}

func agentWith(floor string) AgentSpec {
	var a AgentSpec
	a.Policies.WorkspaceDefaultAction = floor
	return a
}

func TestWorkspaceRuleStillWinsOverFloor(t *testing.T) {
	agent := AgentSpec{}
	agent.Policies.WorkspaceDefaultAction = PolicyActionApprove
	ws := []ToolPolicyRule{{Pattern: "github:list_*", Action: PolicyActionAllow}}
	d := EvaluateToolPolicy("github__list_issues", ws, agent, PolicyActionAllow)
	if d.Action != PolicyActionAllow {
		t.Fatalf("an explicit workspace allow rule should apply; got %q", d.Action)
	}
}

func TestMCPServerNameValidation(t *testing.T) {
	for _, bad := range []string{"a__b", "x:y", "workspace", "memory", "workspace_ops", "memory_x", "yaaf"} {
		if ValidMCPServerName(bad) == nil {
			t.Errorf("ValidMCPServerName(%q) accepted a reserved or ambiguous name", bad)
		}
	}
	if err := ValidMCPServerName("github"); err != nil {
		t.Errorf("ValidMCPServerName(github) = %v", err)
	}
}

func TestReservedSecretRef(t *testing.T) {
	if !IsReservedSecretRef("__llm:anthropic") || IsReservedSecretRef("GITHUB_TOKEN") {
		t.Fatal("IsReservedSecretRef misclassified a ref")
	}
}

func TestEvaluateToolPolicyAny(t *testing.T) {
	rule := func(pattern, action string) ToolPolicyRule { return ToolPolicyRule{Pattern: pattern, Action: action} }
	for _, tc := range []struct {
		name string
		pol  PoliciesSpec
		def  string
		want string
	}{
		{"no rule", PoliciesSpec{}, "warn", "warn"},
		{"a rule for either name", PoliciesSpec{ToolRules: []ToolPolicyRule{rule("workspace:bash", "approve")}}, "allow", "approve"},
		{"the strictest rule", PoliciesSpec{ToolRules: []ToolPolicyRule{rule("Bash", "block"), rule("workspace:bash", "approve")}}, "allow", "block"},
		{"a rule over the default", PoliciesSpec{ToolRules: []ToolPolicyRule{rule("Bash", "allow")}}, "block", "allow"},
		{"allowed by one name", PoliciesSpec{AllowedTools: []string{"workspace_bash"}}, "allow", "allow"},
		{"not allowed", PoliciesSpec{AllowedTools: []string{"Read"}}, "allow", "block"},
		{"denied by one name", PoliciesSpec{BlockedTools: []string{"workspace:*"}}, "allow", "block"},
	} {
		if d := EvaluateToolPolicyAny([]string{"Bash", "workspace_bash"}, AgentSpec{Policies: tc.pol}, tc.def); d.Action != tc.want {
			t.Errorf("%s: %s (%s), want %s", tc.name, d.Action, d.Reason, tc.want)
		}
	}
}
