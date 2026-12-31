// Tool policy evaluation for tools that never pass through yaaf's MCP proxy
// (for example Claude Code's built-in file tools). It mirrors spec/policy.go
// (EvaluateToolPolicy) so a rule means the same thing on every path.

export type PolicyAction = "allow" | "warn" | "approve" | "block";

export interface ToolPolicyRule {
  id?: string;
  pattern: string;
  /** Only for these commands of the shell. The agent plane decides about them: see hasCommandRules. */
  command?: string;
  action: string;
  reason?: string;
  scope?: string;
  enabled?: boolean;
}

export interface ToolPolicyDecision {
  action: PolicyAction;
  matchedRule?: ToolPolicyRule;
  reason: string;
  source: string;
}

/** The parts of an agent spec that tool policy reads. */
export interface PolicyAgent {
  tools?: {
    mcpServers?: Array<{ name: string; allowedTools?: string[]; blockedTools?: string[] }>;
  };
  policies?: {
    approvals?: { requireApprovalFor?: string[] };
    toolRules?: ToolPolicyRule[];
    allowedTools?: string[];
    blockedTools?: string[];
    defaultAction?: string;
    workspaceDefaultAction?: string;
  };
}

const SEVERITY: Record<string, number> = { block: 4, approve: 3, warn: 2, allow: 1 };

function severity(action: string | undefined): number {
  return SEVERITY[(action ?? "").trim().toLowerCase()] ?? 0;
}

export function validPolicyAction(action: string | undefined): action is PolicyAction {
  return severity(action) > 0;
}

/** Normalizes a tool name to `server:tool` (or `workspace:tool`, `memory:tool`). */
export function canonicalToolName(name: string): string {
  let n = name.trim();
  if (n.includes("__")) return n.replace("__", ":");
  if (n.startsWith("workspace_")) n = "workspace:" + n.slice("workspace_".length);
  else if (n.startsWith("memory_")) n = "memory:" + n.slice("memory_".length);
  return n;
}

function wildcardMatch(pattern: string, s: string): boolean {
  let px = 0;
  let sx = 0;
  let starIdx = -1;
  let matchIdx = 0;
  while (sx < s.length) {
    if (px < pattern.length && (pattern[px] === "?" || pattern[px] === s[sx])) {
      px++;
      sx++;
    } else if (px < pattern.length && pattern[px] === "*") {
      starIdx = px;
      matchIdx = sx;
      px++;
    } else if (starIdx !== -1) {
      px = starIdx + 1;
      matchIdx++;
      sx = matchIdx;
    } else {
      return false;
    }
  }
  while (px < pattern.length && pattern[px] === "*") px++;
  return px === pattern.length;
}

/** Glob match (`*`, `?`) on both raw and canonical (`server:tool`) forms. */
export function matchToolPattern(pattern: string, toolName: string): boolean {
  const p = pattern.trim();
  if (!p) return false;
  if (p === "*") return true;
  return (
    wildcardMatch(canonicalToolName(p).toLowerCase(), canonicalToolName(toolName).toLowerCase()) ||
    wildcardMatch(p.toLowerCase(), toolName.trim().toLowerCase())
  );
}

function ruleEnabled(r: ToolPolicyRule): boolean {
  if (r.command?.trim()) return false; // not a rule for the tool as a whole
  return r.enabled === undefined || r.enabled === null || r.enabled === true;
}

/** Whether a rule for single commands can apply to the tool that has these names. */
export function hasCommandRules(names: string[], agent: PolicyAgent): boolean {
  return (agent.policies?.toolRules ?? []).some(
    (r) => Boolean(r.command?.trim()) && r.enabled !== false && names.some((n) => matchToolPattern(r.pattern, n)),
  );
}

function serverAllowsTool(
  srv: { name: string; allowedTools?: string[]; blockedTools?: string[] },
  remoteTool: string,
): [boolean, string] {
  const qualified = `${srv.name}:${remoteTool}`;
  for (const pat of srv.blockedTools ?? []) {
    if (matchToolPattern(pat, remoteTool) || matchToolPattern(pat, qualified)) {
      return [false, `tool ${qualified} is blocked on MCP server ${srv.name} by pattern "${pat}"`];
    }
  }
  const allowed = srv.allowedTools ?? [];
  if (allowed.length > 0 && !allowed.some((pat) => matchToolPattern(pat, remoteTool) || matchToolPattern(pat, qualified))) {
    return [false, `tool ${qualified} is not in allowedTools for MCP server ${srv.name}`];
  }
  return [true, ""];
}

/**
 * Resolves the effective action for toolName: server filters, agent
 * allow/deny lists, workspace rules, agent rules, legacy requireApprovalFor,
 * the workspace default floor, then the default action. The most restrictive
 * matching rule wins.
 */
export function evaluateToolPolicy(
  toolName: string,
  agent: PolicyAgent,
  opts: { skipAllowList?: boolean } = {},
): ToolPolicyDecision {
  const canon = canonicalToolName(toolName);
  const pol = agent.policies ?? {};

  const colon = canon.indexOf(":");
  if (colon > 0) {
    const serverName = canon.slice(0, colon).toLowerCase();
    const remoteTool = canon.slice(colon + 1);
    for (const srv of agent.tools?.mcpServers ?? []) {
      if (srv.name.toLowerCase() === serverName) {
        const [ok, reason] = serverAllowsTool(srv, remoteTool);
        if (!ok) return { action: "block", reason, source: "server" };
      }
    }
  }

  for (const pat of pol.blockedTools ?? []) {
    if (matchToolPattern(pat, toolName)) {
      return {
        action: "block",
        matchedRule: { pattern: pat, action: "block", scope: "agent" },
        reason: `Blocked by agent denylist pattern "${pat}"`,
        source: "agent",
      };
    }
  }
  const allowList = pol.allowedTools ?? [];
  if (!opts.skipAllowList && allowList.length > 0 && !allowList.some((pat) => matchToolPattern(pat, toolName))) {
    return { action: "block", reason: `Tool "${canon}" is not in agent allowedTools`, source: "agent" };
  }

  let best: ToolPolicyDecision | undefined;
  let bestRank = 0;
  let workspaceMatched = false;

  const consider = (rule: ToolPolicyRule, defaultSource: string) => {
    if (!ruleEnabled(rule) || !matchToolPattern(rule.pattern, toolName)) return;
    const act = rule.action.trim().toLowerCase();
    const rank = severity(act);
    if (rank === 0) return;
    const src = rule.scope || defaultSource;
    if (rank > bestRank || (rank === bestRank && src === "workspace" && best?.source !== "workspace")) {
      let reason = (rule.reason ?? "").trim();
      if (!reason) {
        reason =
          act === "block"
            ? `Blocked by ${src} rule "${rule.pattern}"`
            : act === "approve"
              ? `Approval required by ${src} rule "${rule.pattern}"`
              : act === "warn"
                ? `Warning triggered by ${src} rule "${rule.pattern}"`
                : `Allowed by ${src} rule "${rule.pattern}"`;
      }
      best = { action: act as PolicyAction, matchedRule: { ...rule, action: act, scope: src }, reason, source: src };
      bestRank = rank;
    }
  };

  for (const r of pol.toolRules ?? []) {
    if (r.scope === "workspace" && ruleEnabled(r) && matchToolPattern(r.pattern, toolName)) {
      workspaceMatched = true;
    }
  }
  for (const r of pol.toolRules ?? []) consider(r, "agent");
  for (const pat of pol.approvals?.requireApprovalFor ?? []) {
    consider(
      { pattern: pat, action: "approve", reason: "Tool requires human-in-the-loop approval by agent policy", scope: "legacy" },
      "legacy",
    );
  }

  const def = (pol.defaultAction ?? "").trim().toLowerCase();
  const defAction: PolicyAction = validPolicyAction(def) ? def : "allow";

  // The workspace default is a floor for tools no workspace rule covers: an
  // agent's own allow rule, or its having no rule at all, cannot loosen it.
  // It only ever tightens: against the winning rule, or the agent's default
  // action when no rule matched (mirrors spec/policy.go).
  const floor = (pol.workspaceDefaultAction ?? "").trim().toLowerCase();
  if (!workspaceMatched && validPolicyAction(floor)) {
    const current = bestRank || severity(defAction);
    if (severity(floor) > current) {
      return {
        action: floor,
        reason: `Workspace default tool policy (${floor}) applies; agent rules cannot loosen it`,
        source: "workspace",
      };
    }
  }
  if (best && bestRank > 0) return best;

  return { action: defAction, reason: `Default tool policy (${defAction})`, source: "default" };
}

/**
 * Evaluates several names for one tool call (for example Claude's "Write" and
 * yaaf's equivalent "workspace_write_file"), so a rule written for either name
 * applies. Among names that some rule (or the workspace floor) decided, the
 * most restrictive decision wins; when none did, the default action applies.
 * An allow rule for one name is therefore not overridden by the default
 * action of an alias no rule mentions.
 */
export function evaluateToolPolicyAny(names: string[], agent: PolicyAgent): ToolPolicyDecision & { toolName: string } {
  // allowedTools admits the call when any of its names is listed.
  const allowList = agent.policies?.allowedTools ?? [];
  if (allowList.length > 0 && !names.some((n) => allowList.some((pat) => matchToolPattern(pat, n)))) {
    return {
      action: "block",
      reason: `Tool "${canonicalToolName(names[0] ?? "")}" is not in agent allowedTools`,
      source: "agent",
      toolName: names[0] ?? "",
    };
  }
  const all = names.map((n) => ({ ...evaluateToolPolicy(n, agent, { skipAllowList: true }), toolName: n }));
  const decided = all.filter((d) => d.source !== "default");
  const pool = decided.length > 0 ? decided : all;
  let out = pool[0];
  for (const d of pool) {
    if (severity(d.action) > severity(out.action)) out = d;
  }
  return out ?? { ...evaluateToolPolicy("", agent), toolName: "" };
}
