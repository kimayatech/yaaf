import OpenAI from "openai";
import {
  type AgentInputItem,
  Agent,
  MaxTurnsExceededError,
  Runner,
  setDefaultOpenAIClient,
  setTracingDisabled,
  tool,
} from "@openai/agents";
import {
  WorkerEmitter,
  YaafMCPClient,
  buildSystemPrompt,
  readStartRunCommand,
  runLong,
  saveNativeState,
} from "@yaaf-ai/worker-sdk";

type Usage = { inputTokens?: number; outputTokens?: number; inputTokensDetails?: Record<string, unknown>[] } | undefined;

/** Input, output, and how much of the input the prompt cache served and stored. */
function tokenCounts(usage: Usage): [number, number, number, number] {
  const cached = (key: string) => (usage?.inputTokensDetails ?? []).reduce((sum, d) => sum + (Number(d[key]) || 0), 0);
  return [usage?.inputTokens ?? 0, usage?.outputTokens ?? 0, cached("cached_tokens"), cached("cache_write_tokens")];
}

/** Passes on what the model writes, and returns its answer. */
async function streamText(
  result: AsyncIterable<{ type: string; data?: unknown }> & { completed: Promise<void>; finalOutput?: unknown },
  emitter: WorkerEmitter,
  onStep: () => void = () => {},
): Promise<string> {
  let streamedText = "";
  for await (const ev of result) {
    if (ev.type === "run_item_stream_event") onStep();
    if (ev.type === "raw_model_stream_event") {
      const data = ev.data as Record<string, unknown>;
      const inner = data?.type === "model" ? (data.event as Record<string, unknown> | undefined) : undefined;
      const delta = data?.type === "output_text_delta" ? data.delta : inner?.type === "response.output_text.delta" ? inner.delta : undefined;
      if (typeof delta === "string") {
        streamedText += delta;
        emitter.delta(delta);
      }
    }
  }
  await result.completed;
  const finalOut = typeof result.finalOutput === "string" && result.finalOutput.length > 0 ? result.finalOutput : streamedText;
  if (!streamedText && finalOut) emitter.delta(finalOut);
  return finalOut;
}

async function main(): Promise<void> {
  const cmd = await readStartRunCommand();
  const emitter = new WorkerEmitter(cmd);

  try {
    // Disable background cloud tracing export inside isolated sandboxes.
    setTracingDisabled(true);

    const baseURL = cmd.agent.runtime.providerBaseUrl || process.env.OPENAI_BASE_URL;
    const apiKey = process.env.OPENAI_API_KEY || "yaaf-local-sim-key";
    const openaiClient = new OpenAI({ apiKey, baseURL });
    setDefaultOpenAIClient(openaiClient);

    // Discover all tools exposed by the Go Zero-Secret Credential & MCP Proxy.
    const mcp = new YaafMCPClient(cmd.mcpProxyUrl, cmd.sessionToken);
    await mcp.initialize();
    const mcpTools = await mcp.listTools();

    let running: (tool: string, args: unknown) => void = () => {};
    // Bridge every MCP proxy tool into native OpenAI Agents SDK FunctionTools.
    const sdkTools = mcpTools.map((t) =>
      tool({
        name: t.name,
        description: t.description || t.name,
        strict: false,
        parameters: {
          type: "object",
          properties:
            ((t.inputSchema?.properties as Record<string, unknown>) ?? {}),
          required: (t.inputSchema?.required as string[]) ?? [],
          additionalProperties: true,
        } as never,
        execute: async (input: unknown, _ctx, details) => {
          const callId = details?.toolCall?.callId ?? `call_${Date.now()}`;
          const args = (input && typeof input === "object" ? input : {}) as Record<string, unknown>;
          emitter.toolStarted(callId, t.name, args);
          running(t.name, args);
          const result = await mcp.callTool(t.name, args);
          emitter.toolResult(callId, t.name, result.text, result.isError);
          return result.text;
        },
      }),
    );

    if (cmd.agent.runtime.longRunning) {
      const spent: [number, number, number, number] = [0, 0, 0, 0];
      const count = (usage: Usage): number => {
        tokenCounts(usage).forEach((n, i) => (spent[i] += n));
        emitter.usageSoFar(...spent);
        return usage?.inputTokens ?? 0;
      };
      const runner = new Runner();
      const name = cmd.agent.metadata.name || "yaaf-openai-agent";
      const model = cmd.agent.runtime.model;
      await runLong<AgentInputItem>(cmd, emitter, {
        user: (text) => ({ type: "message", role: "user", content: text }),
        step: async (system, history, onCall) => {
          running = onCall;
          // The turn ends after the tools, so that yaaf can save it and add what the user sent.
          const agent = new Agent({
            name, instructions: system, model, tools: sdkTools,
            toolUseBehavior: () => ({ isFinalOutput: true, isInterrupted: undefined, finalOutput: "" }),
          });
          const result = await runner.run(agent, history, { stream: true, maxTurns: 1 });
          let text = "";
          let inputTokens = 0;
          try {
            text = await streamText(result, emitter);
          } catch (err) {
            // The SDK would take another turn after a response with no text and no tool call.
            throw err instanceof MaxTurnsExceededError ? new Error("the model sent an empty response") : err;
          } finally {
            inputTokens = count(result.state?.usage);
          }
          // Also a call that the SDK answered itself, for example because its arguments were not JSON.
          const called = result.newItems.some((item) => item.type === "tool_call_item" || item.type === "tool_call_output_item");
          return { history: result.history, answer: called ? undefined : text, inputTokens };
        },
        ask: async (prompt) => {
          const result = await runner.run(new Agent({ name, model }), prompt, { maxTurns: 1 });
          count(result.state?.usage);
          return String(result.finalOutput ?? "");
        },
      });
      emitter.usage(...spent);
      return;
    }

    const systemPrompt = buildSystemPrompt(cmd);
    const agent = new Agent({
      name: cmd.agent.metadata.name || "yaaf-openai-agent",
      instructions: systemPrompt,
      model: cmd.agent.runtime.model,
      tools: sdkTools,
    });

    const runner = new Runner();
    const streamResult = await runner.run(agent, cmd.prompt, {
      stream: true,
      maxTurns: cmd.agent.policies?.budgets?.maxTurnsPerRun ?? 15,
    });

    // The run's tokens so far. The SDK adds each model response to state.usage.
    const tokens = () => tokenCounts(streamResult.state?.usage);

    // After each step, so a run that is stopped still has its tokens counted.
    const finalOut = await streamText(streamResult, emitter, () => emitter.usageSoFar(...tokens()));

    emitter.usage(...tokens());

    saveNativeState(cmd.nativeStatePath, {
      lastResponseId: streamResult.lastResponseId,
      lastModel: cmd.agent.runtime.model,
    });

    emitter.completed(finalOut);
  } catch (err) {
    emitter.failed(err);
    process.exitCode = 1;
  }
}

void main();
