import { Agent, type AgentTool } from "@earendil-works/pi-agent-core";
import type { Model } from "@earendil-works/pi-ai";
import { streamSimple } from "@earendil-works/pi-ai/compat";
import { Type } from "@sinclair/typebox";
import {
  WorkerEmitter,
  YaafMCPClient,
  buildSystemPrompt,
  readStartRunCommand,
  saveNativeState,
} from "@yaaf-ai/worker-sdk";

/**
 * Gemini's OpenAI-compatible API puts a signature in the `extra_content` of a
 * tool call and refuses the next request if the call comes back without it. Pi
 * drops the field, so read it from the stream and put it back.
 */
class ToolCallExtras {
  private byCallId = new Map<string, unknown>();

  fetch: typeof fetch = async (input, init) => {
    const res = await fetch(input, init);
    if (!res.ok || !res.body || !res.headers.get("content-type")?.includes("text/event-stream")) return res;
    const decoder = new TextDecoder();
    let rest = "";
    const reader = new TransformStream<Uint8Array, Uint8Array>({
      transform: (chunk, out) => {
        const lines = (rest + decoder.decode(chunk, { stream: true })).split("\n");
        rest = lines.pop() ?? "";
        lines.forEach((line) => this.read(line));
        out.enqueue(chunk);
      },
      flush: () => this.read(rest),
    });
    return new Response(res.body.pipeThrough(reader), res);
  };

  private read(line: string): void {
    if (!line.startsWith("data:") || !line.includes('"extra_content"')) return;
    try {
      for (const choice of JSON.parse(line.slice(5)).choices ?? []) {
        for (const call of choice.delta?.tool_calls ?? []) {
          if (call.id && call.extra_content) this.byCallId.set(call.id, call.extra_content);
        }
      }
    } catch {
      // Pi reads the same line and reports what is wrong with it.
    }
  }

  restore = (payload: unknown): unknown => {
    const { messages } = payload as { messages?: { tool_calls?: { id: string; extra_content?: unknown }[] }[] };
    for (const call of messages?.flatMap((m) => m.tool_calls ?? []) ?? []) {
      const extra = this.byCallId.get(call.id);
      if (extra) call.extra_content = extra;
    }
    return payload;
  };
}

async function main(): Promise<void> {
  const cmd = await readStartRunCommand();
  const emitter = new WorkerEmitter(cmd);

  try {
    // Pi reads only PI_* settings: OPENAI_* belong to the OpenAI provider and
    // must not send its key or traffic to a Pi endpoint.
    const baseUrl = cmd.agent.runtime.providerBaseUrl || process.env.PI_BASE_URL || "http://127.0.0.1:11434/v1";
    const apiKey = process.env.PI_API_KEY || "yaaf-oss-sim-key";

    // Build an OpenAI-completions compatible Pi Model targeting any OSS endpoint
    // (vLLM, Ollama, OpenRouter, Together, Fireworks, or local E2E simulator).
    const piModel: Model<"openai-completions"> = {
      id: cmd.agent.runtime.model,
      name: cmd.agent.runtime.model,
      api: "openai-completions",
      provider: "openai",
      baseUrl,
      reasoning: false,
      input: ["text"],
      cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
      contextWindow: 128000,
      maxTokens: 4096,
      compat: {
        supportsStore: false,
        supportsDeveloperRole: false,
        supportsUsageInStreaming: true,
        supportsStrictMode: false,
        maxTokensField: "max_tokens",
      },
    };

    const mcp = new YaafMCPClient(cmd.mcpProxyUrl, cmd.sessionToken);
    await mcp.initialize();
    const mcpTools = await mcp.listTools();

    const piTools: AgentTool[] = mcpTools.map((t) => ({
      name: t.name,
      label: t.name,
      description: t.description || t.name,
      parameters: Type.Unsafe(
        (t.inputSchema && Object.keys(t.inputSchema).length > 0
          ? t.inputSchema
          : { type: "object", properties: {} }) as Record<string, unknown>,
      ),
      execute: async (_toolCallId, params) => {
        const args = (params && typeof params === "object" ? params : {}) as Record<string, unknown>;
        const res = await mcp.callTool(t.name, args);
        if (res.isError) {
          throw new Error(res.text);
        }
        return {
          content: [{ type: "text", text: res.text }],
          details: { isError: res.isError },
        };
      },
    }));

    const systemPrompt = buildSystemPrompt(cmd);
    const extras = new ToolCallExtras();
    const agent = new Agent({
      initialState: {
        systemPrompt,
        model: piModel,
        tools: piTools,
        thinkingLevel: "off",
      },
      // The model is a custom OpenAI-compatible endpoint, so stream through
      // pi-ai's compat layer rather than a provider catalog.
      streamFn: (model, context, options) =>
        streamSimple(model, context, { ...options, fetch: extras.fetch, onPayload: extras.restore }),
      getApiKey: () => apiKey,
    });

    let streamedText = "";
    let totalIn = 0;
    let totalOut = 0;
    let cacheRead = 0;
    let cacheWrite = 0;
    let runError: string | undefined;

    agent.subscribe((ev) => {
      if (ev.type === "message_update") {
        const sub = ev.assistantMessageEvent;
        if (sub.type === "text_delta" && sub.delta) {
          streamedText += sub.delta;
          emitter.delta(sub.delta);
        } else if (sub.type === "thinking_delta" && sub.delta) {
          emitter.reasoning(sub.delta);
        } else if (sub.type === "error") {
          runError = sub.error.errorMessage || "Pi model stream error";
        }
      } else if (ev.type === "tool_execution_start") {
        emitter.toolStarted(ev.toolCallId, ev.toolName, ev.args);
      } else if (ev.type === "tool_execution_end") {
        const text =
          Array.isArray(ev.result?.content)
            ? ev.result.content
                .map((c: { text?: string }) => c.text ?? "")
                .join("\n")
            : String(ev.result ?? "");
        emitter.toolResult(ev.toolCallId, ev.toolName, text, ev.isError);
      } else if (ev.type === "turn_end") {
        const msg = ev.message as { usage?: { input?: number; output?: number; cacheRead?: number; cacheWrite?: number }; errorMessage?: string; stopReason?: string };
        if (msg?.usage) {
          // Pi's input leaves out what the prompt cache served or stored.
          totalIn += (msg.usage.input ?? 0) + (msg.usage.cacheRead ?? 0) + (msg.usage.cacheWrite ?? 0);
          cacheRead += msg.usage.cacheRead ?? 0;
          cacheWrite += msg.usage.cacheWrite ?? 0;
          totalOut += msg.usage.output ?? 0;
          emitter.usageSoFar(totalIn, totalOut, cacheRead, cacheWrite);
        }
        if (msg?.stopReason === "error" && msg.errorMessage) {
          runError = msg.errorMessage;
        }
      }
    });

    await agent.prompt(cmd.prompt);
    await agent.waitForIdle();

    // pi-agent-core records errors raised before a turn starts (a bad
    // endpoint, a refused key) in state.errorMessage and ends quietly; they
    // must fail the run, not complete it with an empty answer.
    const stateError = agent.state.errorMessage;
    if (runError || stateError) {
      throw new Error(runError || stateError);
    }

    emitter.usage(totalIn, totalOut, cacheRead, cacheWrite);
    saveNativeState(cmd.nativeStatePath, {
      messageCount: agent.state.messages.length,
      lastModel: cmd.agent.runtime.model,
    });
    emitter.completed(streamedText);
  } catch (err) {
    emitter.failed(err);
    process.exitCode = 1;
  }
}

void main();
