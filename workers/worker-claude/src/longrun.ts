import type { SDKUserMessage } from "@anthropic-ai/claude-agent-sdk";
import type { StartRunCommand } from "@yaaf-ai/worker-sdk";

interface UserMessage {
  n: number;
  id: string;
  text: string;
}

const RETRY_MS = [500, 1000, 2000, 5000, 10000, 10000];

/**
 * A run that can take hours. Its user can send messages meanwhile, and it goes on in another
 * sandbox if this one is lost.
 */
export class LongRun {
  /** How many of the run's messages the agent got. */
  received = 0;
  /** What the agent gets next. One at a time: the SDK gives one answer for each. */
  private next: string | undefined;
  private ended = false;
  private wake: () => void = () => {};
  private last: Promise<unknown> = Promise.resolve();

  private constructor(private readonly cmd: StartRunCommand) {}

  /** Undefined if an earlier sandbox had the answer already and there is nothing new. */
  static async start(cmd: StartRunCommand, interrupted: boolean, done?: { received: number }): Promise<LongRun | undefined> {
    const run = new LongRun(cmd);
    // The input stays open while the agent plane lives. Without one nobody gets the result,
    // and another sandbox goes on with the run.
    process.stdin.on("end", () => process.exit(3));
    process.stdin.resume();
    if (interrupted && done) {
      run.received = done.received;
      if ((await run.fetch("POST")).length === 0) return undefined;
      run.received = 0;
    }
    const messages = await run.fetch("GET");
    run.next = interrupted ? interruptedPrompt(cmd.prompt, messages) : [cmd.prompt, ...messages.map((m) => m.text)].join("\n\n");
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
    const messages = await this.fetch("GET").catch(() => []); // it is asked again later
    if (messages.length === 0) return {};
    return {
      hookSpecificOutput: {
        hookEventName: input.hook_event_name as "PostToolUse",
        additionalContext: `The user sent ${messages.length > 1 ? "these messages" : "this message"} while you were working. Take it into account from here on.\n\n${messages.map((m) => m.text).join("\n\n")}`,
      },
    };
  };

  /** After an answer: goes on with new messages, or ends the run. */
  async answered(): Promise<void> {
    const messages = await this.fetch("POST");
    if (messages.length === 0) this.ended = true;
    else this.next = messages.map((m) => m.text).join("\n\n");
    this.wake();
  }

  /** Gets the messages after those received. One request at a time, so none comes twice. */
  private fetch(method: "GET" | "POST"): Promise<UserMessage[]> {
    const next = this.last.then(async () => {
      if (!this.cmd.messagesUrl) return [];
      for (let i = 0; ; i++) {
        let failure: unknown;
        try {
          const res = await fetch(`${this.cmd.messagesUrl}?after=${this.received}`, {
            method,
            headers: { Authorization: `Bearer ${this.cmd.sessionToken}` },
            signal: AbortSignal.timeout(30_000),
          });
          if (res.ok) {
            const { messages } = (await res.json()) as { messages: UserMessage[] };
            this.received += messages.length;
            return messages;
          }
          failure = new Error(`the agent plane answered ${res.status}`);
          // The run belongs to another sandbox now.
          if (res.status === 401) process.exit(3);
        } catch (err) {
          failure = err;
        }
        if (i >= RETRY_MS.length) {
          console.error("get the run's messages:", failure);
          process.exit(3);
        }
        await new Promise((ok) => setTimeout(ok, RETRY_MS[i]));
      }
    });
    this.last = next.catch(() => {});
    return next;
  }
}

function interruptedPrompt(prompt: string, messages: UserMessage[]): string {
  const sent = messages.length > 0 ? `\n\nWhile you were working, the user also sent:\n\n${messages.map((m) => m.text).join("\n\n")}` : "";
  return `Your work on the task below was interrupted, because the sandbox it ran in stopped. This is a new sandbox. The files in the workspace are as they were last saved, which can be about a minute before that. Programs that you started have probably stopped. If a command was running at that moment, consider that it may have been the cause, for example by using too much memory. Check what is already done before you do anything again, then finish the task.\n\nThe task:\n\n${prompt}${sent}`;
}
