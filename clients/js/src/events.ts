/** One event of a thread. docs/events.md lists the types and their payloads. */
export interface YaafEvent {
  id: string;
  seq: number;
  runId: string;
  threadId: string;
  agentId?: string;
  harness?: string;
  model?: string;
  type: string;
  timestamp: string;
  payload?: Record<string, unknown>;
}

export interface ToolCall {
  callId: string;
  toolName: string;
  args: unknown;
  output?: string;
  isError?: boolean;
  status: "running" | "done";
  startedAtMs?: number;
  durationMs?: number;
}

export interface Approval {
  runId: string;
  callId: string;
  toolName: string;
  args: unknown;
  reason?: string;
  resolved?: "approved" | "rejected";
  /** "staff": only the workspace's team can answer. An end-user token can't. */
  approvers?: "staff";
}

export interface AuthRequest {
  runId: string;
  provider: string;
  scopes: string[];
  connectUrl: string;
  toolName?: string;
  resolved?: boolean;
  /** The sign-in window reported success; yaaf's own event follows. */
  popupCompleted?: boolean;
}

/** A call of a function in your app. */
export interface ActionCall {
  runId: string;
  callId: string;
  name: string;
  args: Record<string, unknown>;
  /** Until yaaf stops waiting, in milliseconds since 1970. */
  expiresAtMs?: number;
  resolved?: "done" | "failed";
}

export interface PolicyNotice {
  type: "warning" | "blocked";
  toolName: string;
  pattern?: string;
  source?: string;
  reason: string;
}

export interface TurnArtifact {
  name: string;
  sizeBytes?: number;
}

export type TurnStatus = "running" | "awaiting_auth" | "awaiting_approval" | "completed" | "failed" | "cancelled";

/** One message of the user and everything the agent did about it. */
export interface Turn {
  runId: string;
  /** The id that send() gave the message, if this SDK sent it. */
  messageId?: string;
  /** The message as the agent got it. */
  userPrompt: string;
  /** The message without the note about attached files. */
  userText: string;
  /** Names of the files that were sent with it. */
  userFiles: string[];
  assistantText: string;
  reasoningText: string;
  harness?: string;
  model?: string;
  switchedFrom?: string;
  handoffMessageCount?: number;
  tools: ToolCall[];
  approvals: Approval[];
  authRequests: AuthRequest[];
  actions: ActionCall[];
  policyNotices: PolicyNotice[];
  artifacts: TurnArtifact[];
  usage?: { inputTokens: number; outputTokens: number };
  startedAtMs?: number;
  durationMs?: number;
  status: TurnStatus;
  error?: string;
  /** What the user can do about the error. */
  errorHint?: string;
}

const FILES_NOTE = /^\[Attached workspace files: ([^\]\n]*)\]\n?/;

/** The message for the agent, with a note about the files in its workspace. */
export function withFilesNote(text: string, files: string[]): string {
  return files.length ? `[Attached workspace files: ${files.join(", ")}]\n${text}` : text;
}

/** Turns a thread's events into turns, oldest first. */
export function reduceEvents(events: Iterable<YaafEvent>): Turn[] {
  let turns: Turn[] = [];
  for (const ev of events) turns = applyEvent(turns, ev);
  return turns;
}

const str = (v: unknown): string => (v === undefined || v === null ? "" : String(v));
const optStr = (v: unknown): string | undefined => (typeof v === "string" ? v : undefined);
const num = (v: unknown): number => (typeof v === "number" ? v : 0);

/**
 * Applies one event and returns a new list. Turns and entries that didn't change keep their
 * identity, so a UI can compare them by reference.
 */
export function applyEvent(turns: Turn[], ev: YaafEvent): Turn[] {
  if (!ev.runId) return turns;
  const p = ev.payload ?? {};
  const at = Date.parse(ev.timestamp) || undefined;
  let i = turns.length - 1;
  while (i >= 0 && turns[i].runId !== ev.runId) i--;
  const t: Turn =
    i >= 0
      ? { ...turns[i] }
      : {
          runId: ev.runId,
          userPrompt: "",
          userText: "",
          userFiles: [],
          assistantText: "",
          reasoningText: "",
          harness: ev.harness,
          model: ev.model,
          tools: [],
          approvals: [],
          authRequests: [],
          actions: [],
          policyNotices: [],
          artifacts: [],
          startedAtMs: at,
          status: "running",
        };
  const callId = str(p.callId);

  switch (ev.type) {
    case "run.started": {
      const files = FILES_NOTE.exec(str(p.prompt));
      t.userPrompt = str(p.prompt);
      t.userText = files ? t.userPrompt.slice(files[0].length) : t.userPrompt;
      t.userFiles = files ? files[1].split(", ") : [];
      t.messageId = optStr(p.messageId);
      t.harness = str(p.harness ?? ev.harness);
      t.model = str(p.model ?? ev.model);
      t.startedAtMs = at;
      break;
    }
    case "handoff.applied":
      t.switchedFrom = str(p.fromHarness);
      t.handoffMessageCount = typeof p.messageCount === "number" ? p.messageCount : undefined;
      break;
    case "reasoning.delta":
      t.reasoningText += str(p.delta);
      break;
    case "message.delta":
      t.assistantText += str(p.delta);
      break;
    case "message.completed":
      if (typeof p.text === "string" && p.text) t.assistantText = p.text;
      break;
    case "tool.call.started":
      t.tools = [...t.tools, { callId, toolName: str(p.toolName), args: p.args, status: "running", startedAtMs: at }];
      break;
    case "tool.call.result": {
      const done = { output: str(p.output), isError: Boolean(p.isError), status: "done" as const };
      const n = t.tools.findIndex((x) => x.callId === callId);
      if (n < 0) {
        t.tools = [...t.tools, { callId, toolName: str(p.toolName), args: {}, ...done }];
        break;
      }
      const started = t.tools[n].startedAtMs;
      t.tools = t.tools.map((x, k) =>
        k === n ? { ...x, ...done, ...(started && at ? { durationMs: Math.max(0, at - started) } : {}) } : x,
      );
      break;
    }
    case "interrupt.approval_required":
      t.approvals = [
        ...t.approvals,
        {
          runId: ev.runId,
          callId,
          toolName: str(p.toolName),
          args: p.args,
          reason: str(p.reason),
          ...(p.approvers === "staff" ? { approvers: "staff" as const } : {}),
        },
      ];
      t.status = "awaiting_approval";
      break;
    case "interrupt.approval_resolved":
      t.approvals = t.approvals.map((a) =>
        a.callId === callId ? { ...a, resolved: p.approved ? "approved" : "rejected" } : a,
      );
      if (t.status === "awaiting_approval") t.status = "running";
      break;
    case "interrupt.action_required":
      t.actions = [
        ...t.actions,
        {
          runId: ev.runId,
          callId,
          name: str(p.name),
          args: (p.args ?? {}) as Record<string, unknown>,
          ...(at && num(p.timeoutSec) ? { expiresAtMs: at + num(p.timeoutSec) * 1000 } : {}),
        },
      ];
      break;
    case "interrupt.action_resolved":
      t.actions = t.actions.map((a) => (a.callId === callId ? { ...a, resolved: p.isError ? "failed" : "done" } : a));
      break;
    case "interrupt.auth_required":
      t.authRequests = [
        ...t.authRequests,
        {
          runId: ev.runId,
          provider: str(p.provider),
          scopes: Array.isArray(p.scopes) ? (p.scopes as string[]) : [],
          connectUrl: str(p.connectUrl),
          toolName: optStr(p.toolName),
        },
      ];
      t.status = "awaiting_auth";
      break;
    case "interrupt.auth_resolved":
      t.authRequests = t.authRequests.map((a) => (a.provider === str(p.provider) ? { ...a, resolved: true } : a));
      if (t.status === "awaiting_auth") t.status = "running";
      break;
    case "policy.warning":
    case "policy.blocked": {
      const blocked = ev.type === "policy.blocked";
      t.policyNotices = [
        ...t.policyNotices,
        {
          type: blocked ? "blocked" : "warning",
          toolName: str(p.toolName),
          pattern: optStr(p.pattern),
          source: optStr(p.source),
          reason: str(p.reason ?? (blocked ? "Blocked by a tool rule" : "A tool rule raised a warning")),
        },
      ];
      break;
    }
    case "artifact.created":
      t.artifacts = [
        ...t.artifacts,
        { name: str(p.name ?? "artifact"), sizeBytes: typeof p.sizeBytes === "number" ? p.sizeBytes : undefined },
      ];
      break;
    case "usage.metrics":
      t.usage = {
        inputTokens: (t.usage?.inputTokens ?? 0) + num(p.inputTokens),
        outputTokens: (t.usage?.outputTokens ?? 0) + num(p.outputTokens),
      };
      break;
    case "run.completed":
      if (typeof p.finalText === "string" && p.finalText && !t.assistantText) t.assistantText = p.finalText;
      if (t.startedAtMs && at) t.durationMs = Math.max(0, at - t.startedAtMs);
      t.status = "completed";
      break;
    case "run.cancelled":
      // Stopped by someone. What the agent had written stays.
      if (typeof p.finalText === "string" && p.finalText && !t.assistantText) t.assistantText = p.finalText;
      if (t.startedAtMs && at) t.durationMs = Math.max(0, at - t.startedAtMs);
      t.status = "cancelled";
      t.tools = t.tools.map((c) => (c.status === "running" ? { ...c, status: "done" as const } : c));
      break;
    case "run.failed":
      t.status = "failed";
      t.error = str(p.error ?? "Run failed");
      if (typeof p.hint === "string" && p.hint) t.errorHint = p.hint;
      break;
    default:
      // A type from a newer yaaf. It still counts as a sign of the run.
      if (i >= 0) return turns;
  }
  if (i < 0) return [...turns, t];
  const next = turns.slice();
  next[i] = t;
  return next;
}
