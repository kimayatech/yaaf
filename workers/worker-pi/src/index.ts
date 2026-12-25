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
    const agent = new Agent({
      initialState: {
        systemPrompt,
        model: piModel,
        tools: piTools,
        thinkingLevel: "off",
      },
      // The model is a custom OpenAI-compatible endpoint, so stream through
      // pi-ai's compat layer rather than a provider catalog.
      streamFn: streamSimple,
      getApiKey: () => apiKey,
    });

    let streamedText = "";
    let totalIn = 0;
    let totalOut = 0;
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
        const msg = ev.message as { usage?: { input?: number; output?: number }; errorMessage?: string; stopReason?: string };
        if (msg?.usage) {
          totalIn += msg.usage.input ?? 0;
          totalOut += msg.usage.output ?? 0;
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

    emitter.usage(totalIn, totalOut);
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
