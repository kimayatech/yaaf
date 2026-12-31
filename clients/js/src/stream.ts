import type { YaafEvent } from "./events.js";
import { toYaafError, type YaafError } from "./errors.js";
import type { Transport } from "./transport.js";

/** yaaf sends something at least every 15 seconds. */
const SILENCE_MS = 45_000;
const MAX_DELAY_MS = 30_000;

export interface StreamHandlers {
  /** Events that arrived together, in order and never twice. */
  onEvents(events: YaafEvent[]): void;
  /** "closed" is final: yaaf refused, and `error` says why. "reconnecting" may say why too. */
  onState(state: "connecting" | "open" | "reconnecting" | "closed", error?: YaafError): void;
}

/** Follows a thread and resumes where it stopped. */
export class EventStream {
  private ctrl?: AbortController;
  private retryTimer?: ReturnType<typeof setTimeout>;
  private failures = 0;
  private lastSeq = 0;
  private stopped = true;

  constructor(
    private readonly transport: Transport,
    private readonly threadId: string,
    private readonly handlers: StreamHandlers,
  ) {}

  /** Connects now, instead of a connection that is open or waiting to be retried. */
  start(): void {
    this.stop();
    this.stopped = false;
    this.failures = 0;
    this.handlers.onState("connecting");
    void this.connect();
  }

  /** Skips the wait before the next try. */
  hurry(): void {
    if (this.stopped || this.retryTimer === undefined) return;
    clearTimeout(this.retryTimer);
    this.retryTimer = undefined;
    void this.connect();
  }

  stop(): void {
    this.stopped = true;
    clearTimeout(this.retryTimer);
    this.retryTimer = undefined;
    this.ctrl?.abort();
  }

  private retry(failure?: YaafError): void {
    this.handlers.onState("reconnecting", failure);
    const backoff = Math.min(MAX_DELAY_MS, 1_000 * 2 ** Math.min(this.failures++, 5));
    // Spread out, so that clients don't all return at once after a restart.
    const delay = Math.max((failure?.retryAfter ?? 0) * 1000, backoff * (0.75 + Math.random() * 0.25));
    this.retryTimer = setTimeout(() => {
      this.retryTimer = undefined;
      void this.connect();
    }, delay);
  }

  private async connect(): Promise<void> {
    const ctrl = new AbortController();
    this.ctrl = ctrl;
    let watchdog = setTimeout(() => ctrl.abort(), SILENCE_MS);
    // A custom fetch may ignore the signal: a closed stream leaves no timer behind.
    ctrl.signal.addEventListener("abort", () => clearTimeout(watchdog), { once: true });
    const over = () => this.stopped || this.ctrl !== ctrl;
    let failure: YaafError | undefined;
    try {
      const query = this.lastSeq > 0 ? `?afterSeq=${this.lastSeq}` : "";
      const res = await this.transport.request(`/v1/threads/${encodeURIComponent(this.threadId)}/stream${query}`, {
        headers: { Accept: "text/event-stream" },
        signal: ctrl.signal,
      });
      if (over()) return ctrl.abort();
      this.handlers.onState("open");
      const reader = res.body!.getReader();
      const decoder = new TextDecoder();
      let rest = "";
      for (;;) {
        const { value, done } = await reader.read();
        if (done || over()) break;
        clearTimeout(watchdog);
        watchdog = setTimeout(() => ctrl.abort(), SILENCE_MS);
        this.failures = 0;
        rest = (rest + decoder.decode(value, { stream: true })).replace(/\r\n/g, "\n");
        const end = rest.lastIndexOf("\n\n");
        if (end < 0) continue;
        const events = this.parse(rest.slice(0, end));
        rest = rest.slice(end + 2);
        if (events.length) this.handlers.onEvents(events);
      }
    } catch (err) {
      failure = toYaafError(err);
    } finally {
      clearTimeout(watchdog);
      ctrl.abort();
    }
    if (over()) return;
    const status = failure?.status;
    if (failure && status !== undefined && status < 500 && status !== 429 && status !== 408) {
      this.stopped = true;
      this.handlers.onState("closed", failure);
      return;
    }
    this.retry(failure);
  }

  private parse(text: string): YaafEvent[] {
    const out: YaafEvent[] = [];
    for (const block of text.split("\n\n")) {
      const data = block
        .split("\n")
        .filter((l) => l.startsWith("data:"))
        .map((l) => l.slice(l[5] === " " ? 6 : 5))
        .join("\n");
      if (!data) continue; // a ping
      try {
        const ev = JSON.parse(data) as YaafEvent;
        if (typeof ev.seq !== "number" || ev.seq <= this.lastSeq) continue;
        this.lastSeq = ev.seq;
        out.push(ev);
      } catch {
        // Not an event.
      }
    }
    return out;
  }
}
