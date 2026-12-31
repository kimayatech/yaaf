import OpenAI from "openai";
import {
  Agent,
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
  saveNativeState,
} from "@yaaf-ai/worker-sdk";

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
          const result = await mcp.callTool(t.name, args);
          emitter.toolResult(callId, t.name, result.text, result.isError);
          return result.text;
        },
      }),
    );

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
    const tokens = (): [number, number, number, number] => {
      const usage = streamResult.state?.usage;
      const cached = (key: string) => (usage?.inputTokensDetails ?? []).reduce((sum, d) => sum + (Number(d[key]) || 0), 0);
      return [usage?.inputTokens ?? 0, usage?.outputTokens ?? 0, cached("cached_tokens"), cached("cache_write_tokens")];
    };

    let streamedText = "";
    for await (const ev of streamResult) {
      // After each step, so a run that is stopped still has its tokens counted.
      if (ev.type === "run_item_stream_event") emitter.usageSoFar(...tokens());
      if (ev.type === "raw_model_stream_event") {
        const data = ev.data as Record<string, unknown>;
        if (data?.type === "output_text_delta" && typeof data.delta === "string") {
          streamedText += data.delta;
          emitter.delta(data.delta);
        } else if (data?.type === "model") {
          const inner = data.event as Record<string, unknown> | undefined;
          if (inner?.type === "response.output_text.delta" && typeof inner.delta === "string") {
            streamedText += inner.delta;
            emitter.delta(inner.delta);
          }
        }
      }
    }

    await streamResult.completed;

    const finalOut =
      typeof streamResult.finalOutput === "string" && streamResult.finalOutput.length > 0
        ? streamResult.finalOutput
        : streamedText;

    if (!streamedText && finalOut) {
      emitter.delta(finalOut);
    }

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
