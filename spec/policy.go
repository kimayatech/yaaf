package spec

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// Tool policy actions ordered by restrictiveness: block > approve > warn > allow.
const (
	PolicyActionAllow   = "allow"
	PolicyActionWarn    = "warn"
	PolicyActionApprove = "approve"
	PolicyActionBlock   = "block"
)

// ToolPolicyRule governs whether a tool matching Pattern is allowed, warned, requires HITL
// approval, or is blocked. Patterns support `*` and `?` wildcards and match both `server:tool`
// and `server__tool` forms (e.g. `github:*`, `*:delete_*`, `workspace:bash`, `*`).
type ToolPolicyRule struct {
	ID      string `json:"id,omitempty"`
	Pattern string `json:"pattern"`
	// Command limits a rule for the shell to the commands that match it.
	Command string `json:"command,omitempty"`
	Action  string `json:"action"` // allow | warn | approve | block
	Reason  string `json:"reason,omitempty"`
	Scope   string `json:"scope,omitempty"`   // workspace | agent
	Enabled *bool  `json:"enabled,omitempty"` // nil or true => active
}

func (r ToolPolicyRule) IsEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

// ToolPolicyDecision is the resolved governance verdict for a tool call.
type ToolPolicyDecision struct {
	Action      string          `json:"action"` // allow | warn | approve | block
	MatchedRule *ToolPolicyRule `json:"matchedRule,omitempty"`
	Reason      string          `json:"reason,omitempty"`
	Source      string          `json:"source,omitempty"` // workspace | agent | server | legacy | default
}

// ValidPolicyAction reports whether action is one of allow, warn, approve, block.
func ValidPolicyAction(action string) bool {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case PolicyActionAllow, PolicyActionWarn, PolicyActionApprove, PolicyActionBlock:
		return true
	default:
		return false
	}
}

func policySeverity(action string) int {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case PolicyActionBlock:
		return 4
	case PolicyActionApprove:
		return 3
	case PolicyActionWarn:
		return 2
	case PolicyActionAllow:
		return 1
	default:
		return 0
	}
}

// CanonicalToolName normalizes tool identifiers to `server:tool` (or `workspace:tool`)
// so policies match consistently across Claude, OpenAI, Pi, and ADK harnesses.
func CanonicalToolName(name string) string {
	n := strings.TrimSpace(name)
	// "server__tool" names an MCP server's tool. Split it first, so a server
	// named like a built-in prefix ("workspace_ops__drop") keeps its name.
	if strings.Contains(n, "__") {
		return strings.Replace(n, "__", ":", 1)
	}
	if strings.HasPrefix(n, "workspace_") {
		n = "workspace:" + strings.TrimPrefix(n, "workspace_")
	} else if strings.HasPrefix(n, "memory_") {
		n = "memory:" + strings.TrimPrefix(n, "memory_")
	}
	return n
}

// MatchToolPattern reports whether toolName matches a glob pattern (`*` matches 0+ chars,
// `?` matches 1 char). Both raw and canonical (`server:tool`) forms are tested.
func MatchToolPattern(pattern, toolName string) bool {
	p := strings.TrimSpace(pattern)
	if p == "" {
		return false
	}
	if p == "*" {
		return true
	}
	canonPattern := strings.ToLower(CanonicalToolName(p))
	canonTool := strings.ToLower(CanonicalToolName(toolName))
	rawPattern := strings.ToLower(p)
	rawTool := strings.ToLower(strings.TrimSpace(toolName))

	return wildcardMatch(canonPattern, canonTool) || wildcardMatch(rawPattern, rawTool)
}

func wildcardMatch(pattern, s string) bool {
	px, sx := 0, 0
	starIdx, matchIdx := -1, 0
	for sx < len(s) {
		if px < len(pattern) && (pattern[px] == '?' || pattern[px] == s[sx]) {
			px++
			sx++
		} else if px < len(pattern) && pattern[px] == '*' {
			starIdx = px
			matchIdx = sx
			px++
		} else if starIdx != -1 {
			px = starIdx + 1
			matchIdx++
			sx = matchIdx
		} else {
			return false
		}
	}
	for px < len(pattern) && pattern[px] == '*' {
		px++
	}
	return px == len(pattern)
}

// ValidateToolRules ensures every rule has a non-empty pattern and valid action.
func ValidateToolRules(rules []ToolPolicyRule) error {
	for i, r := range rules {
		if strings.TrimSpace(r.Pattern) == "" {
			return fmt.Errorf("toolRules[%d].pattern is required", i)
		}
		if !ValidPolicyAction(r.Action) {
			return fmt.Errorf("toolRules[%d].action %q is invalid (must be allow, warn, approve, or block)", i, r.Action)
		}
		if strings.TrimSpace(r.Command) != "" && !slices.ContainsFunc(shellTools, func(name string) bool { return MatchToolPattern(r.Pattern, name) }) {
			return fmt.Errorf("toolRules[%d].command is for the shell: set the rule's pattern to workspace:bash", i)
		}
	}
	return nil
}

// ServerAllowsTool checks an MCPServerSpec's optional allowedTools / blockedTools lists
// against a remote tool name (either bare `create_issue` or qualified `github:create_issue`).
func ServerAllowsTool(srv MCPServerSpec, remoteToolName string) (bool, string) {
	qualified := srv.Name + ":" + remoteToolName
	for _, pat := range srv.BlockedTools {
		if MatchToolPattern(pat, remoteToolName) || MatchToolPattern(pat, qualified) {
			return false, fmt.Sprintf("tool %s is blocked on MCP server %s by pattern %q", qualified, srv.Name, pat)
		}
	}
	if len(srv.AllowedTools) > 0 {
		matched := false
		for _, pat := range srv.AllowedTools {
			if MatchToolPattern(pat, remoteToolName) || MatchToolPattern(pat, qualified) {
				matched = true
				break
			}
		}
		if !matched {
			return false, fmt.Sprintf("tool %s is not in allowedTools for MCP server %s", qualified, srv.Name)
		}
	}
	return true, ""
}

// EvaluateToolPolicy resolves the effective action for toolName combining:
//  1. Per-MCP-server allowedTools / blockedTools
//  2. Agent-level allowedTools / blockedTools
//  3. Workspace-level governance rules (highest severity wins; cannot be weakened by agent allow)
//  4. Agent-level toolRules and legacy approvals.requireApprovalFor
//  5. Default action (defaultAction or "allow")
//
// Most restrictive matching rule wins (`block` > `approve` > `warn` > `allow`).
func EvaluateToolPolicy(toolName string, workspaceRules []ToolPolicyRule, agent AgentSpec, defaultAction string) ToolPolicyDecision {
	return evaluateToolPolicy(toolName, workspaceRules, agent, defaultAction, false)
}

// shellTools are the names of the shell: yaaf's, and Claude Code's own.
var shellTools = []string{"workspace_bash", "Bash"}

// EvaluateToolCall is EvaluateToolPolicyAny for a call with its arguments, which the rules for
// single commands need. Each command in a line of shell is looked at by itself, and the
// strictest decision applies to the line. For a command that rules of a scope name, those
// rules take the place of the scope's other rules for the shell.
func EvaluateToolCall(names []string, args map[string]any, agent AgentSpec, defaultAction string) ToolPolicyDecision {
	rules := agent.Policies.ToolRules
	forCommands := func(r ToolPolicyRule) bool { return strings.TrimSpace(r.Command) != "" }
	if !slices.ContainsFunc(rules, forCommands) {
		return EvaluateToolPolicyAny(names, agent, defaultAction)
	}
	line, _ := args["command"].(string)
	isShell := slices.ContainsFunc(names, func(n string) bool {
		return slices.ContainsFunc(shellTools, func(s string) bool { return CanonicalToolName(n) == CanonicalToolName(s) })
	})
	var commands []shellCommand
	if isShell {
		commands = shellCommands(line)
	}
	if len(commands) == 0 {
		commands = []shellCommand{{forms: []string{line}}}
	}
	var out ToolPolicyDecision
	for _, c := range commands {
		named := map[string]bool{} // by scope
		applies := func(r ToolPolicyRule) bool {
			return isShell && r.IsEnabled() && c.matches(r) &&
				slices.ContainsFunc(names, func(n string) bool { return MatchToolPattern(r.Pattern, n) })
		}
		scope := func(r ToolPolicyRule) string {
			if r.Scope == "workspace" {
				return "workspace"
			}
			return "agent"
		}
		for _, r := range rules {
			if forCommands(r) && applies(r) {
				named[scope(r)] = true
			}
		}
		own := agent
		own.Policies.ToolRules = nil
		for _, r := range rules {
			if forCommands(r) && applies(r) || !forCommands(r) && !named[scope(r)] {
				own.Policies.ToolRules = append(own.Policies.ToolRules, r)
			}
		}
		if named["agent"] {
			own.Policies.Approvals.RequireApprovalFor = nil
		}
		if d := EvaluateToolPolicyAny(names, own, defaultAction); policySeverity(d.Action) > policySeverity(out.Action) {
			out = d
		}
	}
	return out
}

// EvaluateToolPolicyAny evaluates several names for one tool call, such as Claude's "Bash" and
// yaaf's "workspace_bash", so that a rule for either applies. The most restrictive decision
// wins among the names that some rule decided. If none did, the default action applies.
func EvaluateToolPolicyAny(names []string, agent AgentSpec, defaultAction string) ToolPolicyDecision {
	// allowedTools admits the call when any of its names is listed.
	if list := agent.Policies.AllowedTools; len(list) > 0 && !slices.ContainsFunc(names, func(name string) bool {
		return slices.ContainsFunc(list, func(pat string) bool { return MatchToolPattern(pat, name) })
	}) {
		return ToolPolicyDecision{
			Action: PolicyActionBlock,
			Reason: fmt.Sprintf("Tool %q is not in agent allowedTools", CanonicalToolName(names[0])),
			Source: "agent",
		}
	}
	var out ToolPolicyDecision
	for _, name := range names {
		d := evaluateToolPolicy(name, nil, agent, defaultAction, true)
		decided, had := d.Source != "default", out.Source != "" && out.Source != "default"
		if out.Source == "" || decided && !had || decided == had && policySeverity(d.Action) > policySeverity(out.Action) {
			out = d
		}
	}
	return out
}

func evaluateToolPolicy(toolName string, workspaceRules []ToolPolicyRule, agent AgentSpec, defaultAction string, skipAllowList bool) ToolPolicyDecision {
	canon := CanonicalToolName(toolName)

	// 1. Per-MCP-server tool allow/block filters.
	if serverName, remoteTool, ok := strings.Cut(canon, ":"); ok {
		for _, srv := range agent.Tools.MCPServers {
			if strings.EqualFold(srv.Name, serverName) {
				if allowed, reason := ServerAllowsTool(srv, remoteTool); !allowed {
					return ToolPolicyDecision{
						Action: PolicyActionBlock,
						Reason: reason,
						Source: "server",
					}
				}
			}
		}
	}

	// 2. Agent-level explicit blockedTools / allowedTools.
	for _, pat := range agent.Policies.BlockedTools {
		if MatchToolPattern(pat, toolName) {
			r := ToolPolicyRule{Pattern: pat, Action: PolicyActionBlock, Scope: "agent"}
			return ToolPolicyDecision{
				Action:      PolicyActionBlock,
				MatchedRule: &r,
				Reason:      fmt.Sprintf("Blocked by agent denylist pattern %q", pat),
				Source:      "agent",
			}
		}
	}
	if len(agent.Policies.AllowedTools) > 0 && !skipAllowList {
		allowed := false
		for _, pat := range agent.Policies.AllowedTools {
			if MatchToolPattern(pat, toolName) {
				allowed = true
				break
			}
		}
		if !allowed {
			return ToolPolicyDecision{
				Action: PolicyActionBlock,
				Reason: fmt.Sprintf("Tool %q is not in agent allowedTools", canon),
				Source: "agent",
			}
		}
	}

	best := ToolPolicyDecision{}
	bestRank := 0
	workspaceMatched := false

	consider := func(rule ToolPolicyRule, defaultSource string) {
		if !rule.IsEnabled() {
			return
		}
		if !MatchToolPattern(rule.Pattern, toolName) {
			return
		}
		act := strings.ToLower(strings.TrimSpace(rule.Action))
		rank := policySeverity(act)
		if rank == 0 {
			return
		}
		src := rule.Scope
		if src == "" {
			src = defaultSource
		}
		// Higher severity always wins; on a tie, workspace rule takes precedence over agent rule.
		if rank > bestRank || (rank == bestRank && src == "workspace" && best.Source != "workspace") {
			cp := rule
			cp.Action = act
			cp.Scope = src
			reason, match := strings.TrimSpace(rule.Reason), cmp.Or(strings.TrimSpace(rule.Command), rule.Pattern)
			if reason == "" {
				switch act {
				case PolicyActionBlock:
					reason = fmt.Sprintf("Blocked by %s rule %q", src, match)
				case PolicyActionApprove:
					reason = fmt.Sprintf("Approval required by %s rule %q", src, match)
				case PolicyActionWarn:
					reason = fmt.Sprintf("Warning triggered by %s rule %q", src, match)
				default:
					reason = fmt.Sprintf("Allowed by %s rule %q", src, match)
				}
			}
			best = ToolPolicyDecision{
				Action:      act,
				MatchedRule: &cp,
				Reason:      reason,
				Source:      src,
			}
			bestRank = rank
		}
	}

	// 3. Workspace-level rules (passed explicitly or embedded in agent.Policies.ToolRules with Scope=="workspace").
	for _, r := range workspaceRules {
		if r.IsEnabled() && MatchToolPattern(r.Pattern, toolName) {
			workspaceMatched = true
		}
		consider(r, "workspace")
	}
	for _, r := range agent.Policies.ToolRules {
		if r.Scope == "workspace" && r.IsEnabled() && MatchToolPattern(r.Pattern, toolName) {
			workspaceMatched = true
		}
	}

	// 4. Agent-level structured rules.
	for _, r := range agent.Policies.ToolRules {
		consider(r, "agent")
	}

	// 5. Legacy approvals.requireApprovalFor (backwards compatible).
	for _, pat := range agent.Policies.Approvals.RequireApprovalFor {
		consider(ToolPolicyRule{
			Pattern: pat,
			Action:  PolicyActionApprove,
			Reason:  "Tool requires human-in-the-loop approval by agent policy",
			Scope:   "legacy",
		}, "legacy")
	}

	def := strings.ToLower(strings.TrimSpace(defaultAction))
	if !ValidPolicyAction(def) {
		def = PolicyActionAllow
	}

	// The workspace default is a floor for tools no workspace rule covers: an
	// agent's own allow rule, or its having no rule at all, cannot loosen it.
	if floor := strings.ToLower(strings.TrimSpace(agent.Policies.WorkspaceDefaultAction)); !workspaceMatched && ValidPolicyAction(floor) {
		current := bestRank
		if current == 0 {
			current = policySeverity(def)
		}
		if policySeverity(floor) > current {
			return ToolPolicyDecision{
				Action: floor,
				Reason: fmt.Sprintf("Workspace default tool policy (%s) applies; agent rules cannot loosen it", floor),
				Source: "workspace",
			}
		}
	}
	if bestRank > 0 {
		return best
	}

	return ToolPolicyDecision{
		Action: def,
		Reason: fmt.Sprintf("Default tool policy (%s)", def),
		Source: "default",
	}
}
