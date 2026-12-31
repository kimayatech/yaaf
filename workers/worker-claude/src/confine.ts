// Workspace confinement and tool policy for Claude Code's built-in tools.
// Pure helpers (no SDK imports) so they can be unit-tested directly.
import * as fs from "node:fs";
import * as path from "node:path";
import { evaluateToolPolicyAny, hasCommandRules, type PolicyAgent, type ToolPolicyDecision } from "@yaaf-ai/worker-sdk";

// Path-valued arguments of the file tools.
export const PATH_ARGS: Record<string, string[]> = {
  Read: ["file_path"],
  Write: ["file_path"],
  Edit: ["file_path"],
  Glob: ["path"],
  Grep: ["path"],
};

// Glob-valued arguments. Grep's `pattern` is a content regex, not a path.
export const GLOB_ARGS: Record<string, string[]> = {
  Glob: ["pattern"],
  Grep: ["glob"],
};

// yaaf's equivalent tool names, so a policy written for workspace_* (as the
// MCP proxy sees them) also governs Claude's built-ins.
export const POLICY_ALIASES: Record<string, string[]> = {
  Read: ["workspace_read_file"],
  Write: ["workspace_write_file"],
  Edit: ["workspace_write_file", "workspace_edit_file"],
  Glob: ["workspace_list_files"],
  Grep: ["workspace_read_file", "workspace_search_files"],
  Bash: ["workspace_bash"],
};

const MAX_SYMLINK_HOPS = 40;

/**
 * Resolves p to an absolute path with every symlink followed, walking one
 * component at a time with lstat/readlink. Unlike realpath it also follows
 * dangling links (a link to a file that does not exist yet still points
 * somewhere), and components past the first missing one are appended as is
 * (they cannot be links). Throws on link loops.
 */
export function resolveNoFollowEscape(p: string): string {
  let hops = 0;
  const walk = (abs: string): string => {
    const parsed = path.parse(abs);
    let cur = parsed.root;
    const parts = abs.slice(parsed.root.length).split(path.sep).filter((s) => s !== "" && s !== ".");
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i];
      if (part === "..") {
        cur = path.dirname(cur);
        continue;
      }
      const next = path.join(cur, part);
      let st: fs.Stats;
      try {
        st = fs.lstatSync(next);
      } catch {
        // Missing: nothing below it exists, so nothing below can be a link.
        return path.resolve(next, ...parts.slice(i + 1));
      }
      if (st.isSymbolicLink()) {
        if (++hops > MAX_SYMLINK_HOPS) throw new Error(`too many symlinks resolving ${p}`);
        const link = fs.readlinkSync(next);
        cur = walk(path.resolve(cur, link));
      } else {
        cur = next;
      }
    }
    return cur;
  };
  return walk(path.resolve(p));
}

function within(root: string, target: string): boolean {
  return target === root || target.startsWith(root.endsWith(path.sep) ? root : root + path.sep);
}

export type ConfineResult = { ok: true; path: string } | { ok: false; reason: string };

/**
 * Confines one path argument to the workspace and returns its canonical
 * absolute form (symlinks resolved) for the tool to use instead of the
 * model's spelling. Fails closed on an empty workspace, a leading "~" (Claude
 * Code expands it against $HOME), NUL bytes, and anything that resolves
 * outside the workspace, through ".." or a symlink at any depth.
 */
export function confinePath(workspaceDir: string, value: string): ConfineResult {
  if (!workspaceDir || !workspaceDir.trim()) return { ok: false, reason: "this run has no workspace directory" };
  if (value.includes("\0")) return { ok: false, reason: `${JSON.stringify(value)} contains a NUL byte` };
  if (value.trim().startsWith("~")) return { ok: false, reason: `${value} uses "~", which is outside this agent's workspace` };
  let root: string;
  let target: string;
  try {
    root = resolveNoFollowEscape(workspaceDir);
    target = resolveNoFollowEscape(path.resolve(root, value));
  } catch (err) {
    return { ok: false, reason: err instanceof Error ? err.message : String(err) };
  }
  if (!within(root, target)) return { ok: false, reason: `${value} is outside this agent's workspace` };
  return { ok: true, path: target };
}

/**
 * Checks a glob pattern (Glob.pattern, Grep.glob). Patterns are matched
 * relative to the (confined) search path, so they must stay relative and
 * single: no absolute paths, "~", ".." segments, brace sets ("{..,a}"),
 * comma lists, or whitespace-separated extra patterns.
 */
export function checkGlobPattern(value: string): string | null {
  if (value.includes("\0")) return "contains a NUL byte";
  if (value.trim().startsWith("~")) return 'uses "~"';
  if (path.isAbsolute(value) || /^[A-Za-z]:/.test(value) || value.startsWith("\\")) return "is absolute";
  if (/[{},\s\\]/.test(value)) return "uses braces, commas, backslashes or whitespace";
  if (value.split("/").includes("..")) return 'uses ".."';
  return null;
}

const GLOB_META = /[*?[\]{}!]/;

/**
 * The leading path segments of a glob pattern that contain no wildcard, for
 * example "src/lib" for "src/lib/**\/*.ts" and "a/b.txt" for "a/b.txt".
 * Empty when the first segment already has a wildcard.
 */
export function globStaticPrefix(pattern: string): string {
  const out: string[] = [];
  for (const seg of pattern.split("/")) {
    if (seg === "" || seg === ".") continue;
    if (GLOB_META.test(seg)) break;
    out.push(seg);
  }
  return out.join("/");
}

export type ToolCheck = { ok: true; updatedInput: Record<string, unknown> } | { ok: false; reason: string };

/**
 * Confines a built-in tool call to the workspace. Returns the input with
 * every path argument replaced by its canonical absolute path (and Glob/Grep
 * pinned to the workspace when they name no path), or a reason to deny.
 */
export function confineToolInput(tool: string, input: Record<string, unknown>, workspaceDir: string): ToolCheck {
  const pathKeys = PATH_ARGS[tool];
  const globKeys = GLOB_ARGS[tool] ?? [];
  if (!pathKeys && globKeys.length === 0) return { ok: true, updatedInput: input };
  if (!workspaceDir || !workspaceDir.trim()) return { ok: false, reason: "this run has no workspace directory" };

  const updated: Record<string, unknown> = { ...input };
  for (const k of pathKeys ?? []) {
    const v = input[k];
    if (v === undefined || v === null || v === "") {
      if (tool === "Glob" || tool === "Grep") {
        const root = confinePath(workspaceDir, ".");
        if (!root.ok) return root;
        updated[k] = root.path;
        continue;
      }
      return { ok: false, reason: `${tool} needs ${k}` };
    }
    if (typeof v !== "string") return { ok: false, reason: `${tool}.${k} must be a string` };
    const r = confinePath(workspaceDir, v);
    if (!r.ok) return r;
    updated[k] = r.path;
  }
  for (const k of globKeys) {
    const v = input[k];
    if (v === undefined || v === null || v === "") continue;
    if (typeof v !== "string") return { ok: false, reason: `${tool}.${k} must be a string` };
    const why = checkGlobPattern(v);
    if (why) return { ok: false, reason: `${tool} pattern ${JSON.stringify(v)} ${why}; use a relative pattern inside the workspace` };
    // The pattern's literal leading directories are walked as is, so a
    // symlink among them must not lead out of the workspace.
    const base = typeof updated.path === "string" && updated.path ? updated.path : workspaceDir;
    const prefix = globStaticPrefix(v);
    if (prefix) {
      const r = confinePath(workspaceDir, path.resolve(base, prefix));
      if (!r.ok) return { ok: false, reason: `${tool} pattern ${JSON.stringify(v)} leads outside this agent's workspace (${r.reason})` };
    }
  }
  return { ok: true, updatedInput: updated };
}

/** Policy decision for a built-in tool, under its own name and yaaf's aliases. */
export function builtInToolPolicy(tool: string, agent: PolicyAgent): ToolPolicyDecision & { toolName: string } {
  return evaluateToolPolicyAny([tool, ...(POLICY_ALIASES[tool] ?? [])], agent);
}

/** Whether the agent plane has to decide about each call, because rules name single commands. */
function decidedByCommand(tool: string, agent: PolicyAgent): boolean {
  return tool === "Bash" && hasCommandRules([tool, ...POLICY_ALIASES[tool]], agent);
}

export type PermissionDecision =
  | { behavior: "allow"; updatedInput: Record<string, unknown> }
  | { behavior: "approve"; updatedInput: Record<string, unknown> }
  | { behavior: "deny"; message: string };

export interface PolicyEventSink {
  (type: "policy.blocked" | "policy.warning", payload: Record<string, unknown>): void;
}

/**
 * The canUseTool decision for one call: only enabled tools, the agent's tool
 * policies, then workspace confinement with canonical paths. "approve" means
 * that the agent plane has to be asked, which asks a person if need be: see permit.
 * yaaf's own MCP tools are governed (and approved) by the MCP proxy.
 */
export function decideToolUse(
  tool: string,
  input: Record<string, unknown>,
  opts: { enabledTools: string[]; workspaceDir: string; agent: PolicyAgent; emit?: PolicyEventSink },
): PermissionDecision {
  if (tool.startsWith("mcp__yaaf__")) return { behavior: "allow", updatedInput: input };
  if (!opts.enabledTools.includes(tool)) {
    return { behavior: "deny", message: `${tool} is not enabled for this agent` };
  }
  if (decidedByCommand(tool, opts.agent)) return { behavior: "approve", updatedInput: input };
  const decision = builtInToolPolicy(tool, opts.agent);
  const eventPayload = {
    toolName: tool,
    action: decision.action,
    pattern: decision.matchedRule?.pattern ?? "",
    source: decision.source,
    reason: decision.reason,
  };
  if (decision.action === "block") {
    opts.emit?.("policy.blocked", eventPayload);
    return { behavior: "deny", message: `Tool execution blocked by policy: ${decision.reason}` };
  }
  const confined = confineToolInput(tool, input, opts.workspaceDir);
  if (!confined.ok) return { behavior: "deny", message: confined.reason };
  if (decision.action === "approve") return { behavior: "approve", updatedInput: confined.updatedInput };
  if (decision.action === "warn") opts.emit?.("policy.warning", eventPayload);
  return { behavior: "allow", updatedInput: confined.updatedInput };
}

/** The agent plane's answer about a call: protocol.Verdict in Go. */
export interface Verdict {
  allowed: boolean;
  message?: string;
  args?: Record<string, unknown>;
}

/**
 * decideToolUse, and then what the person says if the call needs approval.
 * ask has the agent plane put the call to them, under each name that rules can
 * have for the tool. They can change the input, which is confined again.
 */
export async function permit(
  tool: string,
  input: Record<string, unknown>,
  opts: Parameters<typeof decideToolUse>[2],
  ask: (names: string[], input: Record<string, unknown>) => Promise<Verdict>,
): Promise<Exclude<PermissionDecision, { behavior: "approve" }>> {
  const decision = decideToolUse(tool, input, opts);
  if (decision.behavior !== "approve") return decision;
  let verdict: Verdict;
  try {
    verdict = await ask([tool, ...(POLICY_ALIASES[tool] ?? [])], decision.updatedInput);
  } catch (err) {
    return { behavior: "deny", message: `${tool} needs permission, and asking for it failed: ${err instanceof Error ? err.message : String(err)}` };
  }
  if (!verdict.allowed) return { behavior: "deny", message: verdict.message || `${tool} was not approved` };
  const confined = confineToolInput(tool, verdict.args ?? decision.updatedInput, opts.workspaceDir);
  return confined.ok ? { behavior: "allow", updatedInput: confined.updatedInput } : { behavior: "deny", message: confined.reason };
}

/** The PreToolUse hook answer this worker gives (a subset of the SDK's SyncHookJSONOutput). */
export type PreToolUseAnswer =
  | Record<string, never>
  | {
      hookSpecificOutput: {
        hookEventName: "PreToolUse";
        permissionDecision: "deny" | "ask";
        permissionDecisionReason: string;
        updatedInput?: Record<string, unknown>;
      };
    };

/**
 * The PreToolUse hook decision for one call. Claude Code runs PreToolUse
 * hooks for every tool call, including the read-only ones it would allow
 * without asking canUseTool (Read/Glob/Grep in the cwd, read-only Bash), so
 * this is where policy and confinement are enforced first. A denied call is
 * refused here; an allowed built-in call is answered "ask" with the
 * canonical input, which sends it on to canUseTool as a second check, and to
 * wait for a person's approval, which a hook has no time for, instead
 * of letting Claude Code's own read-only allowance skip it. yaaf's MCP tools
 * are left to the normal flow (the MCP proxy governs them).
 */
export function preToolUseDecision(
  tool: string,
  input: Record<string, unknown>,
  opts: { enabledTools: string[]; workspaceDir: string; agent: PolicyAgent; emit?: PolicyEventSink },
): PreToolUseAnswer {
  if (tool.startsWith("mcp__yaaf__")) return {};
  const d = decideToolUse(tool, input, opts);
  if (d.behavior === "deny") {
    return { hookSpecificOutput: { hookEventName: "PreToolUse", permissionDecision: "deny", permissionDecisionReason: d.message } };
  }
  return {
    hookSpecificOutput: {
      hookEventName: "PreToolUse",
      permissionDecision: "ask",
      permissionDecisionReason: "checked by yaaf: confirm in canUseTool",
      updatedInput: d.updatedInput,
    },
  };
}

/**
 * Built-in tools the agent's policy blocks whatever their input, so they can
 * be listed in disallowedTools and never offered to the model. Tools that
 * need approval stay offered.
 */
export function staticallyBlockedTools(tools: string[], agent: PolicyAgent): string[] {
  return tools.filter((t) => !decidedByCommand(t, agent) && builtInToolPolicy(t, agent).action === "block");
}
