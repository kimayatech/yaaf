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

/** What a response says of its failure. The SDK's own error leaves it out. */
function failureIn(event: Record<string, unknown> | undefined): (Error & { code?: string; cut?: boolean }) | undefined {
  const response = event?.response as { error?: { code?: string; message?: string }; incomplete_details?: { reason?: string } } | undefined;
  switch (event?.type) {
    case "response.incomplete": {
      const why = response?.incomplete_details?.reason;
      return Object.assign(new Error(`the response is incomplete: ${why}`), { cut: why === "max_output_tokens" });
    }
    case "response.failed":
    case "error": {
      const { code, message } = response?.error ?? (event.error as { code?: string; message?: string } | undefined) ?? (event as { code?: string; message?: string });
      return Object.assign(new Error(message || "the model stopped with an error"), { code: code || "server_error" });
    }
  }
}

/** Passes on what the model writes, and returns its answer, and whether that was cut off. */
async function streamText(
  result: AsyncIterable<{ type: string; data?: unknown }> & { completed: Promise<void>; finalOutput?: unknown },
  emitter: WorkerEmitter,
  onStep: () => void = () => {},
): Promise<{ text: string; cut?: boolean }> {
  let streamedText = "";
  let failure: ReturnType<typeof failureIn>;
  try {
    for await (const ev of result) {
      if (ev.type === "run_item_stream_event") onStep();
      if (ev.type === "raw_model_stream_event") {
        const data = ev.data as Record<string, unknown>;
        const inner = data?.type === "model" ? (data.event as Record<string, unknown> | undefined) : undefined;
        failure ??= failureIn(inner);
        // The "model" event with the same text comes too.
        if (data?.type === "output_text_delta" && typeof data.delta === "string") {
          streamedText += data.delta;
          emitter.delta(data.delta);
        }
      }
    }
    await result.completed;
  } catch (err) {
    if (failure?.cut && streamedText) return { text: streamedText, cut: true };
    throw failure ?? err;
  }
  const finalOut = typeof result.finalOutput === "string" && result.finalOutput.length > 0 ? result.finalOutput : streamedText;
  if (!streamedText && finalOut) emitter.delta(finalOut);
  return { text: finalOut };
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
          const result = await mcp.callTool(t.name, args).catch((err: unknown) => ({ text: `The tool failed: ${err instanceof Error ? err.message : err}`, isError: true }));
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
          let said: { text: string; cut?: boolean };
          let inputTokens = 0;
          try {
            said = await streamText(result, emitter);
          } catch (err) {
            // The SDK would take another turn after a response with no text and no tool call.
            if (!(err instanceof MaxTurnsExceededError)) throw err;
            said = { text: "" };
          } finally {
            inputTokens = count(result.state?.usage);
          }
          if (said.cut) {
            const part: AgentInputItem = { type: "message", role: "assistant", status: "completed", content: [{ type: "output_text", text: said.text }] };
            return { history: [...history, part], answer: said.text, cut: true, inputTokens };
          }
          // Also a call that the SDK answered itself, for example because its arguments were not JSON.
          const called = result.newItems.some((item) => item.type === "tool_call_item" || item.type === "tool_call_output_item");
          return { history: result.history, answer: called ? undefined : said.text, inputTokens };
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
    const { text: finalOut } = await streamText(streamResult, emitter, () => emitter.usageSoFar(...tokens()));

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
