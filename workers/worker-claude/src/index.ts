import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import Anthropic from "@anthropic-ai/sdk";
import { query, type HookInput, type McpHttpServerConfig } from "@anthropic-ai/claude-agent-sdk";
import {
  WorkerEmitter,
  YaafMCPClient,
  buildSystemPrompt,
  loadNativeState,
  readStartRunCommand,
  saveNativeState,
  type StartRunCommand,
} from "@yaaf-ai/worker-sdk";
import { permit, preToolUseDecision, staticallyBlockedTools, type PolicyEventSink, type Verdict } from "./confine.js";
import { LongRun } from "./longrun.js";
import { planSession, type ClaudeNativeState } from "./session.js";

/** Built-in Claude Code tools this agent may use, from its spec. */
function claudeBuiltInTools(cmd: StartRunCommand): string[] {
  const ws = cmd.agent.tools?.builtIn?.workspace;
  if (!ws?.enabled) return [];
  const tools = ["Read", "Glob", "Grep", "Write", "Edit"];
  if (ws.bash) tools.push("Bash");
  return tools;
}

/** Asks the agent plane about a call that needs approval, for as long as the person takes. */
async function authorize(cmd: StartRunCommand, tools: string[], args: Record<string, unknown>, signal?: AbortSignal): Promise<Verdict> {
  const res = await fetch(cmd.mcpProxyUrl.replace(/\/mcp$/, "/authorize"), {
    method: "POST",
    headers: { "Content-Type": "application/json", Authorization: `Bearer ${cmd.sessionToken}` },
    body: JSON.stringify({ tools, args }),
    signal,
  });
  if (!res.ok) throw new Error(`the agent plane answered ${res.status}`);
  return (await res.json()) as Verdict;
}

/**
 * Whether Claude Code still has this session's transcript. The data plane
 * gives each thread its own Claude config dir, so a session recorded under
 * an older layout (the host's ~/.claude) cannot resume; start fresh instead
 * of failing the run.
 */
function sessionTranscriptExists(sessionId: string): boolean {
  return transcripts(sessionId).length > 0;
}

function transcripts(sessionId: string): string[] {
  if (!/^[A-Za-z0-9-]+$/.test(sessionId)) return [];
  const configDir = process.env.CLAUDE_CONFIG_DIR || path.join(process.env.HOME || os.homedir(), ".claude");
  const projects = path.join(configDir, "projects");
  try {
    return fs
      .readdirSync(projects)
      .map((d) => path.join(projects, d, `${sessionId}.jsonl`))
      .filter((f) => fs.existsSync(f));
  } catch {
    return [];
  }
}

/** Drops a last line that was cut off when the session's sandbox was lost. */
function mendTranscript(sessionId: string): void {
  for (const file of transcripts(sessionId)) {
    const data = fs.readFileSync(file);
    const end = data.lastIndexOf(10) + 1;
    if (end > 0 && end < data.length) fs.truncateSync(file, end);
  }
}

function isLocalEndpoint(url?: string): boolean {
  if (!url) return false;
  return url.includes("127.0.0.1") || url.includes("localhost") || url.includes("host.docker.internal");
}

/** Display name for a tool: yaaf's MCP tools without the SDK's mcp__yaaf__ prefix. */
function displayToolName(name: string): string {
  return name.startsWith("mcp__yaaf__") ? name.slice("mcp__yaaf__".length) : name;
}

function toolResultText(content: unknown): string {
  if (typeof content === "string") return content;
  if (Array.isArray(content)) {
    return content
      .map((c) => {
        const b = c as Record<string, unknown>;
        return b.type === "text" && typeof b.text === "string" ? b.text : "";
      })
      .join("");
  }
  return content == null ? "" : JSON.stringify(content);
}

function reportToolBlocks(m: Record<string, unknown>, toolNames: Map<string, string>, emitter: WorkerEmitter): void {
  const message = m.message as Record<string, unknown> | undefined;
  const content = message?.content;
  if (!Array.isArray(content)) return;
  for (const raw of content) {
    const b = raw as Record<string, unknown>;
    if (m.type === "assistant" && b.type === "tool_use" && typeof b.id === "string" && typeof b.name === "string") {
      const name = displayToolName(b.name);
      toolNames.set(b.id, name);
      emitter.toolStarted(b.id, name, b.input ?? {});
    } else if (m.type === "user" && b.type === "tool_result" && typeof b.tool_use_id === "string") {
      const name = toolNames.get(b.tool_use_id) ?? "tool";
      emitter.toolResult(b.tool_use_id, name, toolResultText(b.content), b.is_error === true);
    }
  }
}

function withoutNulls(usage: unknown): Record<string, number> {
  return Object.fromEntries(Object.entries((usage as Record<string, unknown>) ?? {}).filter(([, v]) => typeof v === "number")) as Record<string, number>;
}

/** Input, output, and how much of the input the prompt cache served and stored. */
function tokenCounts(usage: Record<string, number>): [number, number, number, number] {
  // Anthropic's input_tokens leaves out what the prompt cache served or stored.
  const read = usage.cache_read_input_tokens ?? 0;
  const written = usage.cache_creation_input_tokens ?? 0;
  return [(usage.input_tokens ?? 0) + read + written, usage.output_tokens ?? 0, read, written];
}

async function runWithClaudeAgentSDK(cmd: StartRunCommand, emitter: WorkerEmitter): Promise<void> {
  const nativeState = loadNativeState<ClaudeNativeState>(cmd.nativeStatePath);
  const session = planSession(nativeState, cmd.handoff, sessionTranscriptExists(nativeState?.sessionId ?? ""), cmd.workspaceDir, cmd.agent.runtime.longRunning ? cmd.runId : undefined);
  const long = cmd.agent.runtime.longRunning ? await LongRun.start(cmd, session.interrupted || cmd.restarted === true, session.interrupted ? nativeState?.done : undefined) : undefined;
  if (cmd.agent.runtime.longRunning && !long) {
    // The last sandbox was lost between saving the answer and sending it.
    emitter.completed(nativeState?.done?.finalText ?? "");
    return;
  }
  if (long && session.resume) mendTranscript(session.resume);

  const yaafMcp: McpHttpServerConfig = {
    type: "http",
    url: cmd.mcpProxyUrl,
    headers: {
      Authorization: `Bearer ${cmd.sessionToken}`,
    },
    // A call can wait for a person's approval or for the app. The SDK gives up after 60
    // seconds by default; the run's own time limit must end the wait instead.
    // A long-running run's limit doesn't count the wait, so a week is the longest there.
    timeout: long ? 7 * 24 * 3600 * 1000 : ((cmd.agent.policies?.budgets?.sandboxTimeoutSec || 3600) + 60) * 1000,
  };

  const systemPrompt = buildSystemPrompt({ ...cmd, handoff: session.handoff });
  const specTools = claudeBuiltInTools(cmd);
  if (specTools.length > 0 && !cmd.workspaceDir) {
    // File tools are confined to the workspace; without one, fail closed.
    throw new Error("workspace tools are enabled but this run has no workspace directory");
  }
  // Tools the policy blocks outright are never offered to the model.
  const disallowedTools = staticallyBlockedTools(specTools, cmd.agent);
  const builtInTools = specTools.filter((t) => !disallowedTools.includes(t));
  // One policy event per tool call, though the hook and canUseTool both check it.
  const reported = new Set<string>();
  const emitOnce = (id: string | undefined): PolicyEventSink => (type, payload) => {
    const key = `${type}:${id ?? ""}`;
    if (id && reported.has(key)) return;
    if (id) reported.add(key);
    emitter.emit(type, payload);
  };
  const policyOpts = (id: string | undefined) => ({
    enabledTools: builtInTools,
    workspaceDir: cmd.workspaceDir,
    agent: cmd.agent,
    emit: emitOnce(id),
  });
  // Claude Code moves a command that reaches its timeout to the background, and the stream
  // stays open until the command ends. An ordinary run has a short time limit and would
  // fail after its answer, so there such a command is stopped at its timeout.
  // The timeout has to come before the run's limit, with time left for the answer: Claude
  // Code's own are 2 minutes, and 10 if the model asks, but a run's default is 2 minutes.
  if (!long) {
    process.env.CLAUDE_CODE_DISABLE_BACKGROUND_TASKS = "1";
    const runMs = (cmd.agent.policies?.budgets?.sandboxTimeoutSec || 0) * 1000;
    if (runMs > 0) {
      process.env.BASH_DEFAULT_TIMEOUT_MS = String(Math.floor(Math.min(runMs / 2, 120_000)));
      process.env.BASH_MAX_TIMEOUT_MS = String(Math.floor(Math.min(runMs * 0.75, 600_000)));
    }
  }

  const stream = query({
    prompt: long ? long.input() : cmd.prompt,
    options: {
      model: cmd.agent.runtime.model,
      cwd: cmd.workspaceDir,
      systemPrompt,
      maxTurns: cmd.agent.policies?.budgets?.maxTurnsPerRun ?? 15,
      includePartialMessages: true,
      // Isolation: read no settings files (user ~/.claude, project
      // .claude/settings*.json in the workspace, which the agent can write)
      // and no MCP config but the one passed here (.mcp.json is ignored).
      // Otherwise a file written in one turn could add hooks, MCP servers or
      // permission rules that run commands or skip canUseTool in the next.
      settingSources: [],
      strictMcpConfig: true,
      // The end user's prompt is sent as is: no "@path" file expansion, which
      // would read host files into context before any tool check runs.
      verbatimPrompts: true,
      // Built-in tools follow the agent spec: workspace file tools only when
      // the workspace is enabled, Bash only when the spec opts in, and no
      // web tools (they would bypass yaaf's MCP governance). Everything else
      // reaches the model as mcp__yaaf__* tools, which the MCP proxy governs.
      tools: builtInTools,
      ...(disallowedTools.length > 0 ? { disallowedTools } : {}),
      // Never bypassPermissions: only enabled tools run, and file tools stay
      // inside the run's workspace, so a prompt-injected agent cannot read
      // the host's files. Claude Code allows read-only calls (Read, Glob,
      // Grep in the cwd, read-only Bash) without asking canUseTool, so the
      // agent's tool policies and workspace confinement are enforced first
      // in a PreToolUse hook, which runs for every call; a hook failure
      // blocks the call. The hook sends allowed built-in calls on to
      // canUseTool, which checks them again.
      permissionMode: "default" as const,
      hooks: {
        PreToolUse: [
          {
            onFailure: "block" as const,
            hooks: [
              async (input: HookInput, toolUseID: string | undefined) => {
                if (input.hook_event_name !== "PreToolUse") return {};
                const raw = input.tool_input;
                const toolInput = raw && typeof raw === "object" ? (raw as Record<string, unknown>) : {};
                return preToolUseDecision(input.tool_name, toolInput, policyOpts(toolUseID ?? input.tool_use_id));
              },
            ],
          },
        ],
        // Messages that the user sent meanwhile reach the agent after its tool calls.
        ...(long ? { PostToolUse: [{ hooks: [long.afterTool] }], PostToolUseFailure: [{ hooks: [long.afterTool] }] } : {}),
      },
      // The agent's tool policies apply to built-in tools too, and file
      // paths are rewritten to their canonical in-workspace form.
      canUseTool: async (tool: string, input: Record<string, unknown>, options: { signal?: AbortSignal; toolUseID?: string }) =>
        permit(tool, input, policyOpts(options.toolUseID), (names, args) => authorize(cmd, names, args, options.signal)),
      mcpServers: {
        yaaf: yaafMcp,
      },
      ...(session.resume ? { resume: session.resume } : {}),
    },
  });

  let finalText = "";
  let capturedSessionId = session.resume;
  let savedMessages = -1;
  // A long-running run counts from the stream: it has several results, or none if its
  // sandbox is lost.
  let call: Record<string, number> = {};
  const spent: [number, number, number, number] = [0, 0, 0, 0];
  const answers: string[] = (long && session.interrupted && nativeState?.answers) || [];
  // Tool names by tool_use id, so results can be reported under the same name.
  const toolNames = new Map<string, string>();
  // Tokens of the model calls finished so far, by message id: one message can arrive in
  // several parts that repeat its usage.
  const callUsage = new Map<string, number[]>();
  let streamingCall: string | undefined;
  const reportResultUsage = (usage: Record<string, number> | undefined) => {
    if (!usage) return;
    // Anthropic's input_tokens leaves out what the prompt cache served or stored.
    const read = usage.cache_read_input_tokens ?? 0;
    const written = usage.cache_creation_input_tokens ?? 0;
    emitter.usage((usage.input_tokens ?? 0) + read + written, usage.output_tokens ?? 0, read, written);
  };
  // Takes the newest counts of one model call (a later report may leave some out) and
  // reports the run's total so far.
  const noteCall = (id: string | undefined, u: Record<string, number> | undefined) => {
    if (!id || !u) return;
    const was = callUsage.get(id) ?? [0, 0, 0, 0];
    const read = u.cache_read_input_tokens ?? was[2];
    const written = u.cache_creation_input_tokens ?? was[3];
    const input = u.input_tokens === undefined ? was[0] : u.input_tokens + read + written;
    callUsage.set(id, [Math.max(was[0], input), Math.max(was[1], u.output_tokens ?? 0), read, written]);
    const sum = [0, 0, 0, 0];
    for (const one of callUsage.values()) one.forEach((n, i) => (sum[i] += n));
    emitter.usageSoFar(sum[0], sum[1], sum[2], sum[3]);
  };

  for await (const msg of stream) {
    const m = msg as Record<string, unknown>;
    if (typeof m.session_id === "string" && m.session_id !== capturedSessionId) {
      capturedSessionId = m.session_id;
      savedMessages = -1;
    }
    if (long && capturedSessionId && savedMessages !== long.received) {
      // From here on another sandbox can go on with the session.
      savedMessages = long.received;
      saveNativeState(cmd.nativeStatePath, { ...session.next(capturedSessionId, cmd.agent.runtime.model, false, savedMessages), runId: cmd.runId, answers });
    }
    if (m.type === "assistant" && !long) {
      // Reported as the run goes, so a run that is stopped still has its tokens counted.
      // The result message's totals at the end add whatever this missed.
      const message = m.message as { id?: string; usage?: Record<string, number> } | undefined;
      noteCall(message?.id, message?.usage);
    } else if (m.type === "stream_event" && !long) {
      // The assistant message arrives before its model call ends, with the output count
      // the call started at. message_delta carries the count the call ended with.
      const ev = m.event as { type?: string; message?: { id?: string; usage?: Record<string, number> }; usage?: Record<string, number> } | undefined;
      if (ev?.type === "message_start") {
        streamingCall = ev.message?.id;
        noteCall(streamingCall, ev.message?.usage);
      } else if (ev?.type === "message_delta") {
        noteCall(streamingCall, ev.usage);
      }
    }
    if (m.type === "assistant" || m.type === "user") {
      // Complete assistant turns carry the tool calls Claude made; the user
      // turns that follow carry their results. Report both, so runs on the
      // Agent SDK show the same tool.call.* events as every other harness.
      reportToolBlocks(m, toolNames, emitter);
    } else if (m.type === "stream_event") {
      const ev = m.event as Record<string, unknown> | undefined;
      if (ev?.type === "content_block_delta") {
        const delta = ev.delta as Record<string, unknown> | undefined;
        if (delta?.type === "text_delta" && typeof delta.text === "string") {
          finalText += delta.text;
          emitter.delta(delta.text);
        } else if (delta?.type === "thinking_delta" && typeof delta.thinking === "string") {
          emitter.reasoning(delta.thinking);
        }
      } else if (long && ev?.type === "message_start") {
        call = ((ev.message as Record<string, unknown> | undefined)?.usage as Record<string, number>) ?? {};
      } else if (long && ev?.type === "message_delta") {
        tokenCounts({ ...call, ...withoutNulls(ev.usage) }).forEach((n, i) => (spent[i] += n));
        emitter.usageSoFar(...spent);
      }
    } else if (m.type === "result") {
      // An error result (bad key, quota, max turns) fails the run instead of
      // standing in as the answer.
      if (m.is_error === true) {
        // A run that fails here (out of turns, say) still used these tokens.
        if (!long) reportResultUsage(m.usage as Record<string, number> | undefined);
        const errs = Array.isArray(m.errors) ? (m.errors as unknown[]).map(String).join("; ") : "";
        if (m.subtype === "error_max_turns") {
          const limit = cmd.agent.policies?.budgets?.maxTurnsPerRun ?? 15;
          throw new Error(`stopped after ${limit} turns (policies.budgets.maxTurnsPerRun)`);
        }
        throw new Error(
          (typeof m.result === "string" && m.result) || errs || `Claude Code ended with ${String(m.subtype ?? "an error")}`,
        );
      }
      if (typeof m.result === "string" && !finalText) {
        finalText = m.result;
        emitter.delta(finalText);
      }
      if (!long) reportResultUsage(m.usage as Record<string, number> | undefined);
      if (long) {
        if (typeof m.result === "string" && m.result) answers.push(m.result);
        savedMessages = -1; // saves the answer with the next message, if there is one
        await long.answered();
      }
    }
  }

  // What the agent said on the way was sent already. Its answer is what it ended with.
  if (long && answers.length > 0) finalText = answers.join("\n\n");
  saveNativeState(cmd.nativeStatePath, {
    ...session.next(capturedSessionId, cmd.agent.runtime.model, finalText !== "", long?.received),
    ...(long ? { runId: cmd.runId, done: { finalText, received: long.received }, answers } : {}),
  });
  emitter.completed(finalText);
}

/**
 * Direct Anthropic Messages SDK streaming loop (used when targeting lightweight
 * local Anthropic-compatible endpoints/simulators or YAAF_CLAUDE_MODE=messages).
 */
async function runWithAnthropicMessagesSDK(cmd: StartRunCommand, emitter: WorkerEmitter): Promise<void> {
  const baseURL = cmd.agent.runtime.providerBaseUrl || process.env.ANTHROPIC_BASE_URL;
  const apiKey = process.env.ANTHROPIC_API_KEY || "yaaf-local-sim-key";
  const client = new Anthropic({ apiKey, baseURL });

  const mcp = new YaafMCPClient(cmd.mcpProxyUrl, cmd.sessionToken);
  await mcp.initialize();
  const mcpTools = await mcp.listTools();

  const anthropicTools: Anthropic.Messages.Tool[] = mcpTools.map((t) => ({
    name: t.name,
    description: t.description,
    input_schema: (t.inputSchema as Anthropic.Messages.Tool.InputSchema) ?? {
      type: "object",
      properties: {},
    },
  }));

  const systemPrompt = buildSystemPrompt(cmd);
  const messages: Anthropic.Messages.MessageParam[] = [
    { role: "user", content: cmd.prompt },
  ];

  const maxTurns = cmd.agent.policies?.budgets?.maxTurnsPerRun ?? 15;
  let finalText = "";
  let totalIn = 0;
  let totalOut = 0;

  for (let turn = 0; turn < maxTurns; turn++) {
    const stream = client.messages.stream({
      model: cmd.agent.runtime.model,
      max_tokens: 1024,
      system: systemPrompt,
      messages,
      ...(anthropicTools.length > 0 ? { tools: anthropicTools } : {}),
    });

    stream.on("text", (delta) => {
      finalText += delta;
      emitter.delta(delta);
    });

    const msg = await stream.finalMessage();
    totalIn += msg.usage?.input_tokens ?? 0;
    totalOut += msg.usage?.output_tokens ?? 0;
    emitter.usageSoFar(totalIn, totalOut);

    const toolUses = msg.content.filter(
      (b): b is Anthropic.Messages.ToolUseBlock => b.type === "tool_use",
    );

    if (toolUses.length === 0) {
      if (!finalText) {
        finalText = msg.content
          .filter((b): b is Anthropic.Messages.TextBlock => b.type === "text")
          .map((b) => b.text)
          .join("");
      }
      break;
    }

    messages.push({ role: "assistant", content: msg.content });
    const toolResults: Anthropic.Messages.ToolResultBlockParam[] = [];

    for (const tu of toolUses) {
      const args = (tu.input as Record<string, unknown>) ?? {};
      emitter.toolStarted(tu.id, tu.name, args);
      const result = await mcp.callTool(tu.name, args);
      emitter.toolResult(tu.id, tu.name, result.text, result.isError);
      toolResults.push({
        type: "tool_result",
        tool_use_id: tu.id,
        content: result.text,
        is_error: result.isError,
      });
    }

    messages.push({ role: "user", content: toolResults });
  }

  emitter.usage(totalIn, totalOut);
  saveNativeState(cmd.nativeStatePath, {
    sessionId: `claude_${cmd.threadId}`,
    lastModel: cmd.agent.runtime.model,
  });
  emitter.completed(finalText);
}

async function main(): Promise<void> {
  const cmd = await readStartRunCommand();
  const emitter = new WorkerEmitter(cmd);

  try {
    const baseURL = cmd.agent.runtime.providerBaseUrl || process.env.ANTHROPIC_BASE_URL;
    const mode = process.env.YAAF_CLAUDE_MODE;
    if (mode === "messages" || (mode !== "agent-sdk" && isLocalEndpoint(baseURL))) {
      await runWithAnthropicMessagesSDK(cmd, emitter);
    } else {
      await runWithClaudeAgentSDK(cmd, emitter);
    }
  } catch (err) {
    if (cmd.agent.runtime.longRunning && /terminated by signal|exited with code 137/.test(String(err))) {
      // Claude Code was killed, for example because memory ran out. That isn't how the run
      // ends: it goes on in another sandbox.
      console.error(err);
      process.exit(3);
    }
    emitter.failed(err);
    process.exitCode = 1;
  }
  if (cmd.agent.runtime.longRunning) process.stdin.destroy(); // see LongRun
}

void main();
