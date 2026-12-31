import type { SDKUserMessage } from "@anthropic-ai/claude-agent-sdk";
import { RunMessages, interruptedPrompt, joined, sentMeanwhile, type StartRunCommand } from "@yaaf-ai/worker-sdk";

/**
 * A run that can take hours. Its user can send messages meanwhile, and it goes on in another
 * sandbox if this one is lost.
 */
export class LongRun {
  /** What the agent gets next. One at a time: the SDK gives one answer for each. */
  private next: string | undefined;
  private ended = false;
  private wake: () => void = () => {};

  private constructor(private readonly messages: RunMessages) {}

  /** How many of the run's messages the agent got. */
  get received(): number {
    return this.messages.received;
  }

  /** Undefined if an earlier sandbox had the answer already and there is nothing new. */
  static async start(cmd: StartRunCommand, interrupted: boolean, done?: { received: number }): Promise<LongRun | undefined> {
    const messages = new RunMessages(cmd);
    if (interrupted && done) {
      messages.received = done.received;
      if ((await messages.finish()).length === 0) return undefined;
      messages.received = 0;
    }
    const run = new LongRun(messages);
    const early = await messages.meanwhile();
    run.next = interrupted ? interruptedPrompt(cmd.prompt, early) : [cmd.prompt, ...early.map((m) => m.text)].join("\n\n");
    return run;
  }

  /** The prompt, and then the messages that came when the agent was done with the last. */
  async *input(): AsyncGenerator<SDKUserMessage> {
    for (;;) {
      const text = this.next;
      this.next = undefined;
      if (text !== undefined) {
        yield { type: "user", message: { role: "user", content: text }, parent_tool_use_id: null };
        continue;
      }
      if (this.ended) return;
      await new Promise<void>((ok) => (this.wake = ok));
    }
  }

  /** After a tool call: tells the agent what the user sent since. */
  afterTool = async (input: { hook_event_name: string }) => {
    const messages = await this.messages.meanwhile().catch(() => []); // it is asked again later
    if (messages.length === 0) return {};
    return {
      hookSpecificOutput: {
        hookEventName: input.hook_event_name as "PostToolUse",
        additionalContext: sentMeanwhile(messages),
      },
    };
  };

  /** After an answer: goes on with new messages, or ends the run. */
  async answered(): Promise<void> {
    const messages = await this.messages.finish();
    if (messages.length === 0) this.ended = true;
    else this.next = joined(messages);
    this.wake();
  }
}
