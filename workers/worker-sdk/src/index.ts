import * as fs from "node:fs";
import * as path from "node:path";
import * as readline from "node:readline";
import type { ToolPolicyRule } from "./policy.js";
import type { GitSetup } from "./repositories.js";

export * from "./policy.js";
export * from "./repositories.js";

export interface SkillRef {
  name: string;
  description?: string;
  content?: string;
  source?: string;
}

export interface MCPServerSpec {
  name: string;
  transport?: string;
  url: string;
  auth: {
    type: string;
    provider?: string;
    scopes?: string[];
    secretRef?: string;
  };
  allowedTools?: string[];
  blockedTools?: string[];
}

export interface AgentSpec {
  apiVersion: string;
  kind: string;
  metadata: {
    id?: string;
    name: string;
    version?: number;
    description?: string;
  };
  instructions: {
    system: string;
    skills?: SkillRef[];
  };
  runtime: {
    harness: "claude-agent-sdk" | "openai-agents-sdk" | "pi";
    model: string;
    providerBaseUrl?: string;
    longRunning?: boolean;
    harnessOverrides?: Record<string, Record<string, unknown>>;
  };
  tools: {
    mcpServers?: MCPServerSpec[];
    builtIn: {
      memory: boolean;
      workspace: {
        enabled: boolean;
        persistence?: string;
        bash?: boolean;
      };
    };
  };
  policies: {
    approvals?: {
      requireApprovalFor?: string[];
    };
    budgets?: {
      maxTurnsPerRun?: number;
      sandboxTimeoutSec?: number;
    };
    toolRules?: ToolPolicyRule[];
    allowedTools?: string[];
    blockedTools?: string[];
    defaultAction?: string;
    workspaceDefaultAction?: string;
  };
}

export interface CanonicalMessage {
  role: "user" | "assistant" | "tool";
  content: string;
  harness?: string;
  model?: string;
}

export interface HandoffContext {
  fromHarness?: string;
  summary?: string;
  messages?: CanonicalMessage[];
  /** How many messages the thread has; messages may hold only the latest. */
  total?: number;
}

export interface StartRunCommand {
  runId: string;
  threadId: string;
  endUserId: string;
  agent: AgentSpec;
  prompt: string;
  handoff?: HandoffContext;
  nativeStatePath?: string;
  workspaceDir: string;
  mcpProxyUrl: string;
  sessionToken: string;
  requiredApprovals?: string[];
  providerEnv?: Record<string, string>;
  /** Where a long-running run gets the messages its user sends meanwhile. */
  messagesUrl?: string;
  /** The run lost its last sandbox. */
  restarted?: boolean;
  /** How often a long-running run's files are saved meanwhile. */
  checkpointSec?: number;
  /** Set for a run with Git repositories. */
  git?: GitSetup;
}

export interface WorkerCommand {
  type: "start_run" | "approval_decision" | "auth_completed" | "cancel_run";
  startRun?: StartRunCommand;
}

export interface CanonicalEvent {
  runId: string;
  threadId: string;
  agentId?: string;
  harness?: string;
  model?: string;
  type: string;
  timestamp: string;
  payload?: Record<string, unknown>;
}

export interface MCPToolDef {
  name: string;
  description: string;
  inputSchema: Record<string, unknown>;
}

export interface MCPToolCallResult {
  text: string;
  isError: boolean;
}

/**
 * Reads the initial StartRunCommand sent by the Go Data Plane over NDJSON stdin.
 */
export async function readStartRunCommand(): Promise<StartRunCommand> {
  const rl = readline.createInterface({
    input: process.stdin,
    crlfDelay: Infinity,
  });
  for await (const line of rl) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const cmd = JSON.parse(trimmed) as WorkerCommand;
    if (cmd.type === "start_run" && cmd.startRun) {
      rl.close();
      applyProviderEnv(cmd.startRun.providerEnv);
      return cmd.startRun;
    }
  }
  throw new Error("stdin closed without start_run command");
}

/**
 * Fills process.env from the start_run command's providerEnv for names the
 * sandbox did not set. Drivers keep secrets such as the run's session token
 * out of pod specs and command lines, so they arrive only here, on stdin.
 * Values already in the environment win (drivers rewrite URLs there).
 */
export function applyProviderEnv(env: Record<string, string> | undefined, target: NodeJS.ProcessEnv = process.env): void {
  for (const [k, v] of Object.entries(env ?? {})) {
    if (target[k] === undefined || target[k] === "") target[k] = v;
  }
}

/**
 * Emits canonical NDJSON events to stdout for the Go Data Plane supervisor.
 */
export class WorkerEmitter {
  constructor(private readonly cmd: StartRunCommand) {}

  emit(type: string, payload?: Record<string, unknown>): void {
    const ev: CanonicalEvent = {
      runId: this.cmd.runId,
      threadId: this.cmd.threadId,
      agentId: this.cmd.agent.metadata.id,
      harness: this.cmd.agent.runtime.harness,
      model: this.cmd.agent.runtime.model,
      type,
      timestamp: new Date().toISOString(),
      payload,
    };
    process.stdout.write(JSON.stringify(ev) + "\n");
  }

  delta(text: string): void {
    if (text) this.emit("message.delta", { delta: text });
  }

  reasoning(text: string): void {
    if (text) this.emit("reasoning.delta", { delta: text });
  }

  toolStarted(callId: string, toolName: string, args: unknown): void {
    this.emit("tool.call.started", { callId, toolName, args });
  }

  toolResult(callId: string, toolName: string, output: string, isError: boolean): void {
    this.emit("tool.call.result", { callId, toolName, output, isError });
  }

  /** inputTokens counts every input token; the cache counts say how many of them the provider's prompt cache served or stored. */
  usage(inputTokens: number, outputTokens: number, cacheReadTokens = 0, cacheWriteTokens = 0): void {
    this.reportUsage([inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens], true);
  }

  /**
   * The run's token counts so far, with the same meaning as usage(). Call it after each
   * model call, so that a run that is stopped or runs out of time still has its tokens
   * counted. Each call reports only what the earlier ones have not.
   */
  usageSoFar(inputTokens: number, outputTokens: number, cacheReadTokens = 0, cacheWriteTokens = 0): void {
    this.reportUsage([inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens], false);
  }

  private usageSent: number[] | null = null;

  // The control plane adds usage.metrics events up, so each one carries an increase.
  private reportUsage(totals: number[], final: boolean): void {
    const sent = this.usageSent ?? [0, 0, 0, 0];
    const more = totals.map((n, i) => Math.max(0, (Number(n) || 0) - sent[i]));
    const nothingNew = more.every((n) => n === 0);
    // A finished run always has one usage event, even with no tokens.
    if (nothingNew && (!final || this.usageSent)) return;
    this.usageSent = sent.map((n, i) => n + more[i]);
    const [inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens] = more;
    this.emit("usage.metrics", {
      inputTokens,
      outputTokens,
      ...(cacheReadTokens > 0 ? { cacheReadTokens } : {}),
      ...(cacheWriteTokens > 0 ? { cacheWriteTokens } : {}),
      harness: this.cmd.agent.runtime.harness,
      model: this.cmd.agent.runtime.model,
    });
  }

  completed(finalText: string): void {
    this.emit("message.completed", { text: finalText });
    this.emit("run.completed", {
      finalText,
      nativeStatePath: this.cmd.nativeStatePath,
    });
  }

  failed(err: unknown): void {
    const msg = err instanceof Error ? err.message : String(err);
    this.emit("run.failed", { error: msg });
  }
}

/**
 * Zero-secret MCP Proxy client used by every native harness worker.
 * Authenticates solely with the ephemeral sessionToken; never touches user OAuth tokens.
 */
export class YaafMCPClient {
  private rpcId = 1;

  constructor(
    private readonly proxyUrl: string,
    private readonly sessionToken: string,
  ) {}

  private async rpc<T>(method: string, params?: Record<string, unknown>): Promise<T> {
    const res = await fetch(this.proxyUrl, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${this.sessionToken}`,
      },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: this.rpcId++,
        method,
        params,
      }),
    });
    if (!res.ok) {
      throw new Error(`MCP proxy HTTP ${res.status}: ${await res.text()}`);
    }
    const body = (await res.json()) as { result?: T; error?: { message: string } };
    if (body.error) {
      throw new Error(`MCP proxy error: ${body.error.message}`);
    }
    return body.result as T;
  }

  async initialize(): Promise<void> {
    await this.rpc("initialize", {
      protocolVersion: "2025-03-26",
      clientInfo: { name: "yaaf-worker", version: "0.1.0" },
      capabilities: {},
    });
  }

  async listTools(): Promise<MCPToolDef[]> {
    const res = await this.rpc<{ tools: MCPToolDef[] }>("tools/list");
    return res.tools ?? [];
  }

  async callTool(name: string, args: Record<string, unknown>): Promise<MCPToolCallResult> {
    const res = await this.rpc<{
      content?: Array<{ type: string; text?: string }>;
      isError?: boolean;
    }>("tools/call", { name, arguments: args });
    const text = (res.content ?? [])
      .map((c) => c.text ?? "")
      .join("\n");
    return { text, isError: Boolean(res.isError) };
  }
}

export function buildSystemPrompt(cmd: StartRunCommand): string {
  const parts: string[] = [];
  if (cmd.agent.instructions.system) {
    parts.push(cmd.agent.instructions.system.trim());
  }
  if (cmd.agent.instructions.skills && cmd.agent.instructions.skills.length > 0) {
    const skillBlocks = cmd.agent.instructions.skills.map(
      (s) => `### Skill: ${s.name}\n${s.content ?? s.description ?? ""}`,
    );
    parts.push(`## Installed Skills\n${skillBlocks.join("\n\n")}`);
  }
  if (cmd.handoff && cmd.handoff.messages && cmd.handoff.messages.length > 0) {
    const switched =
      cmd.handoff.fromHarness && cmd.handoff.fromHarness !== cmd.agent.runtime.harness;
    const header = switched
      ? `## Portable Handoff Context (switched from ${cmd.handoff.fromHarness} to ${cmd.agent.runtime.harness})`
      : "## Prior Conversation History";
    const lines = cmd.handoff.messages.map((m) => `[${m.role}]: ${m.content}`);
    parts.push(`${header}\n${lines.join("\n")}`);
  }
  return parts.join("\n\n");
}

export function loadNativeState<T>(nativeStatePath?: string): T | null {
  if (!nativeStatePath || !fs.existsSync(nativeStatePath)) return null;
  try {
    return JSON.parse(fs.readFileSync(nativeStatePath, "utf8")) as T;
  } catch {
    return null;
  }
}

export function saveNativeState(nativeStatePath: string | undefined, state: unknown): void {
  if (!nativeStatePath) return;
  fs.mkdirSync(path.dirname(nativeStatePath), { recursive: true });
  // Never half written: the sandbox can be lost, or its files copied, at any moment.
  const tmp = `${nativeStatePath}.tmp`;
  fs.writeFileSync(tmp, JSON.stringify(state, null, 2), "utf8");
  fs.renameSync(tmp, nativeStatePath);
}
