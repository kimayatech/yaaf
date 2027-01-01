import type { AgentSpec, HarnessName, MCPServerSpec } from "@yaaf-ai/react";
import { HARNESS_DEFAULT_MODEL, HARNESS_LABEL } from "./format";

export const HARNESSES = Object.keys(HARNESS_LABEL) as HarnessName[];

const isObj = (v: unknown): v is Record<string, unknown> => typeof v === "object" && v !== null && !Array.isArray(v);
const str = (v: unknown, d = ""): string => (typeof v === "string" ? v : d);
const bool = (v: unknown, d = false): boolean => (typeof v === "boolean" ? v : d);

/**
 * Fills in every section the editor reads so a partial spec (hand-edited JSON, an older
 * server, a missing field) renders instead of crashing. Unknown fields are preserved.
 */
export function normalizeSpec(input: unknown): AgentSpec {
  const s = isObj(input) ? input : {};
  const metadata = isObj(s.metadata) ? s.metadata : {};
  const instructions = isObj(s.instructions) ? s.instructions : {};
  const runtime = isObj(s.runtime) ? s.runtime : {};
  const tools = isObj(s.tools) ? s.tools : {};
  const builtIn = isObj(tools.builtIn) ? tools.builtIn : {};
  const workspace = isObj(builtIn.workspace) ? builtIn.workspace : {};
  const policies = isObj(s.policies) ? s.policies : {};
  const approvals = isObj(policies.approvals) ? policies.approvals : {};
  const harness = (HARNESSES as string[]).includes(str(runtime.harness)) ? (runtime.harness as HarnessName) : "claude-agent-sdk";

  const out = {
    ...s,
    metadata: { ...metadata, name: str(metadata.name) },
    instructions: { ...instructions, system: str(instructions.system) },
    runtime: { ...runtime, harness, model: str(runtime.model, HARNESS_DEFAULT_MODEL[harness]) },
    tools: {
      ...tools,
      ...(Array.isArray(tools.mcpServers)
        ? {
            mcpServers: (tools.mcpServers as unknown[]).filter(isObj).map((m) => ({
              ...m,
              name: str(m.name),
              url: str(m.url),
              auth: isObj(m.auth) ? { ...m.auth, type: str(m.auth.type, "none") } : { type: "none" },
            })) as MCPServerSpec[],
          }
        : {}),
      builtIn: {
        ...builtIn,
        memory: bool(builtIn.memory),
        workspace: { ...workspace, enabled: bool(workspace.enabled) },
      },
    },
    policies: {
      ...policies,
      approvals: {
        ...approvals,
        ...(Array.isArray(approvals.requireApprovalFor)
          ? { requireApprovalFor: (approvals.requireApprovalFor as unknown[]).filter((x): x is string => typeof x === "string") }
          : {}),
      },
      ...(isObj(policies.budgets) ? { budgets: policies.budgets } : {}),
    },
  };
  if (s.channels !== undefined && !isObj(s.channels)) delete (out as Record<string, unknown>).channels;
  return out as AgentSpec;
}

/**
 * Structural check for a hand-edited spec. Returns human-readable problems; empty means the
 * spec can be loaded into the form. Optional sections may be missing (they get defaults) but
 * must have the right type when present.
 */
export function validateSpecShape(v: unknown): string[] {
  const errs: string[] = [];
  if (!isObj(v)) return ["The spec must be a JSON object"];
  const section = (key: string, required: boolean) => {
    const x = v[key];
    if (x === undefined) {
      if (required) errs.push(`"${key}" is required`);
      return undefined;
    }
    if (!isObj(x)) {
      errs.push(`"${key}" must be an object`);
      return undefined;
    }
    return x;
  };
  const md = section("metadata", true);
  if (md) {
    if (typeof md.name !== "string" || !md.name.trim()) errs.push('"metadata.name" must be a non-empty string');
    if (md.description !== undefined && typeof md.description !== "string") errs.push('"metadata.description" must be a string');
  }
  const rt = section("runtime", true);
  if (rt) {
    if (!(HARNESSES as unknown[]).includes(rt.harness)) errs.push(`"runtime.harness" must be one of ${HARNESSES.join(", ")}`);
    if (typeof rt.model !== "string" || !rt.model.trim()) errs.push('"runtime.model" must be a non-empty string');
    if (rt.fallback !== undefined && (!isObj(rt.fallback) || !(HARNESSES as unknown[]).includes(rt.fallback.harness)))
      errs.push('"runtime.fallback" must be { harness, model }');
  }
  const ins = section("instructions", false);
  if (ins && ins.system !== undefined && typeof ins.system !== "string") errs.push('"instructions.system" must be a string');
  const tools = section("tools", false);
  if (tools) {
    if (tools.mcpServers !== undefined) {
      if (!Array.isArray(tools.mcpServers)) errs.push('"tools.mcpServers" must be an array');
      else
        tools.mcpServers.forEach((m, i) => {
          if (!isObj(m) || typeof m.name !== "string" || typeof m.url !== "string") errs.push(`"tools.mcpServers[${i}]" needs a name and url`);
          else if (m.auth !== undefined && !isObj(m.auth)) errs.push(`"tools.mcpServers[${i}].auth" must be an object`);
        });
    }
    if (tools.builtIn !== undefined && !isObj(tools.builtIn)) errs.push('"tools.builtIn" must be an object');
  }
  const pol = section("policies", false);
  if (pol) {
    if (pol.approvals !== undefined && !isObj(pol.approvals)) errs.push('"policies.approvals" must be an object');
    else if (isObj(pol.approvals) && pol.approvals.requireApprovalFor !== undefined && !Array.isArray(pol.approvals.requireApprovalFor))
      errs.push('"policies.approvals.requireApprovalFor" must be an array of tool names');
    if (pol.budgets !== undefined && !isObj(pol.budgets)) errs.push('"policies.budgets" must be an object');
  }
  if (v.channels !== undefined && !isObj(v.channels)) errs.push('"channels" must be an object');
  return errs;
}

// ---------------------------------------------------------------- YAML (display only)

const PLAIN = /^[A-Za-z0-9_./@:+-][A-Za-z0-9 _./@:+-]*$/;
const RESERVED = /^(true|false|yes|no|on|off|null|~|-?\d+(\.\d+)?([eE][-+]?\d+)?)$/i;

function yamlScalar(v: unknown): string {
  if (v === null || v === undefined) return "null";
  if (typeof v === "boolean" || typeof v === "number") return String(v);
  const s = String(v);
  if (s === "") return '""';
  if (PLAIN.test(s) && !RESERVED.test(s) && !s.endsWith(" ") && !s.includes(": ") && !s.includes(" #")) return s;
  return JSON.stringify(s); // JSON strings are valid double-quoted YAML scalars
}

function yamlKey(k: string): string {
  return PLAIN.test(k) && !RESERVED.test(k) && !k.includes(" ") ? k : JSON.stringify(k);
}

function emit(v: unknown, indent: number, out: string[]): void {
  const pad = "  ".repeat(indent);
  if (Array.isArray(v)) {
    if (v.length === 0) {
      out[out.length - 1] += " []";
      return;
    }
    for (const item of v) {
      if (isObj(item) && Object.keys(item).length > 0) {
        const lines: string[] = [""];
        emit(item, indent + 1, lines);
        // Put the first key on the "- " line.
        const body = lines.slice(1);
        out.push(`${pad}- ${body[0].trimStart()}`);
        out.push(...body.slice(1));
      } else if (Array.isArray(item)) {
        out.push(`${pad}-`);
        emit(item, indent + 1, out);
      } else {
        out.push(`${pad}- ${isObj(item) ? "{}" : yamlScalar(item)}`);
      }
    }
    return;
  }
  if (isObj(v)) {
    const entries = Object.entries(v).filter(([, x]) => x !== undefined);
    if (entries.length === 0) {
      out[out.length - 1] += " {}";
      return;
    }
    for (const [k, x] of entries) {
      if (typeof x === "string" && x.includes("\n")) {
        // Literal block keeps multi-line instructions readable. "|-" strips the final newline;
        // "|" keeps exactly one.
        const chomp = x.endsWith("\n") ? "|" : "|-";
        out.push(`${pad}${yamlKey(k)}: ${chomp}`);
        const body = x.endsWith("\n") ? x.slice(0, -1) : x;
        for (const line of body.split("\n")) out.push(line ? `${pad}  ${line}` : "");
      } else if (isObj(x) || Array.isArray(x)) {
        out.push(`${pad}${yamlKey(k)}:`);
        emit(x, Array.isArray(x) ? indent : indent + 1, out);
      } else {
        out.push(`${pad}${yamlKey(k)}: ${yamlScalar(x)}`);
      }
    }
    return;
  }
  out.push(`${pad}${yamlScalar(v)}`);
}

/**
 * Minimal YAML emitter for showing and copying a spec. It covers what JSON can express
 * (objects, arrays, strings, numbers, booleans, null). It is not a parser: the YAML view is
 * read-only because Studio ships no YAML library.
 */
export function toYaml(v: unknown): string {
  const out: string[] = [""];
  emit(v, 0, out);
  return out.slice(1).join("\n") + "\n";
}

// ---------------------------------------------------------------- field-level changes

export interface FieldChange {
  field: string;
  before: string;
  after: string;
}

const fmtList = (xs?: string[]) => (xs && xs.length ? xs.join(", ") : "—");
const fmtBool = (b?: boolean) => (b ? "On" : "Off");

/** An empty list of branches means that the agent may push none. */
export const repositoryIsReadOnly = (r: { readOnly?: boolean; push?: string[] }) => !!r.readOnly || r.push?.length === 0;

/** Human-readable changes between two specs, excluding the instructions text (diffed separately). */
export function specFieldChanges(a: AgentSpec | undefined, b: AgentSpec | undefined): FieldChange[] {
  const A = normalizeSpec(a);
  const B = normalizeSpec(b);
  const rows: [string, (s: AgentSpec) => string][] = [
    ["Name", (s) => s.metadata.name || "—"],
    ["Description", (s) => s.metadata.description || "—"],
    ["Harness", (s) => HARNESS_LABEL[s.runtime.harness] ?? s.runtime.harness],
    ["Model", (s) => s.runtime.model || "—"],
    ["Provider base URL", (s) => s.runtime.providerBaseUrl || "—"],
    ["Cluster", (s) => s.runtime.clusterId || "Automatic"],
    ["Sandbox environment", (s) => s.runtime.sandboxEnvironment || "None"],
    ["Git repositories", (s) => fmtList((s.runtime.repositories ?? []).map((r) => `${r.url}${r.branch ? ` (${r.branch})` : ""}${repositoryIsReadOnly(r) ? " (read only)" : r.push?.length ? ` (pushes ${r.push.join(", ")})` : ""}`))],
    ["Long-running", (s) => fmtBool(s.runtime.longRunning)],
    ["Fallback", (s) => (s.runtime.fallback ? `${HARNESS_LABEL[s.runtime.fallback.harness] ?? s.runtime.fallback.harness} · ${s.runtime.fallback.model}` : "None")],
    ["Memory", (s) => fmtBool(s.tools.builtIn.memory)],
    ["Web pages", (s) => (s.tools.builtIn.webFetch?.enabled ? `On (${s.tools.builtIn.webFetch.allowedHosts?.join(", ") || "any public site"})` : "Off")],
    ["Knowledge", (s) => fmtList(s.tools.builtIn.knowledge)],
    ["Workspace files", (s) => (s.tools.builtIn.workspace.enabled ? `On (${s.tools.builtIn.workspace.persistence ?? "thread"}${s.tools.builtIn.workspace.bash ? ", shell" : ""})` : "Off")],
    ["In-app actions", (s) => fmtList((s.tools.appActions ?? []).map((a) => a.name))],
    ["MCP servers", (s) => fmtList((s.tools.mcpServers ?? []).map((m) => `${m.name}${m.auth?.type === "end-user-oauth" ? " (OAuth)" : ""}`))],
    ["Require approval for", (s) => fmtList(s.policies.approvals.requireApprovalFor)],
    ["Who can approve", (s) => (s.policies.approvals.approvers === "staff" ? "Your team only" : "Anyone in the conversation")],
    ["Max turns per run", (s) => String(s.policies.budgets?.maxTurnsPerRun ?? "Unlimited")],
    ["Sandbox timeout", (s) => (s.policies.budgets?.sandboxTimeoutSec ? `${s.policies.budgets.sandboxTimeoutSec}s` : "Default")],
    ["Channels", (s) => fmtList((["web", "slack", "teams"] as const).filter((c) => s.channels?.[c]))],
    ["Skills", (s) => fmtList((s.instructions.skills ?? []).map((k) => k.name))],
  ];
  const out: FieldChange[] = [];
  for (const [field, get] of rows) {
    const before = get(A);
    const after = get(B);
    if (before !== after) out.push({ field, before, after });
  }
  return out;
}

/** Spec without server-managed fields, for diffs. */
export function stripServerFields(s: AgentSpec | undefined): AgentSpec | undefined {
  if (!s) return s;
  const c = structuredClone(s);
  if (c.metadata) {
    delete c.metadata.version;
    delete c.metadata.id;
  }
  return c;
}

/** JSON with sorted keys and undefined dropped, so equal specs compare equal regardless of key order. */
function stableJson(v: unknown): string {
  return JSON.stringify(v, (_k, x) =>
    isObj(x)
      ? Object.keys(x)
          .sort()
          .reduce<Record<string, unknown>>((o, k) => {
            if (x[k] !== undefined) o[k] = x[k];
            return o;
          }, {})
      : x,
  );
}

/**
 * True when two specs mean the same thing: compared after normalizing (so defaults the form
 * fills in do not count as edits) and ignoring key order and server-managed fields.
 */
export function specsEqual(a: AgentSpec | undefined, b: AgentSpec | undefined): boolean {
  if (!a || !b) return a === b;
  return stableJson(normalizeSpec(stripServerFields(a))) === stableJson(normalizeSpec(stripServerFields(b)));
}
