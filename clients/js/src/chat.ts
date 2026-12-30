import { YaafError, toYaafError, type YaafErrorInfo } from "./errors.js";
import {
  applyEvent,
  withFilesNote,
  type ActionCall,
  type Approval,
  type AuthRequest,
  type Turn,
  type YaafEvent,
} from "./events.js";
import { EventStream } from "./stream.js";
import type { Transport } from "./transport.js";

/** What an in-app action's function gets besides its arguments. */
export interface ActionContext {
  runId: string;
  callId: string;
  threadId: string;
  /** Aborted when yaaf stops waiting for the result or the chat is destroyed. */
  signal: AbortSignal;
}

/**
 * A function in your app that the agent can call. What it returns goes to the agent; an
 * error it throws tells the agent that the action failed, with the error's message.
 * The arguments come from a model: check them like any user input.
 */
export type ActionHandler = (args: any, ctx: ActionContext) => unknown;

export interface ChatOptions {
  /** Start a new conversation with this agent. The thread is made with the first message. */
  agentId?: string;
  /** Continue this conversation. */
  threadId?: string;
  /** In-app actions this app can run, by the name in the agent's spec. */
  actions?: Record<string, ActionHandler>;
  /** Every event as it arrives, also types this SDK doesn't know. */
  onEvent?: (event: YaafEvent) => void;
}

export interface FileInfo {
  name: string;
  sizeBytes: number;
  contentType: string;
  source: string;
  updatedAt: string;
}

/** A message that isn't in the conversation yet. */
export interface OutgoingMessage {
  id: string;
  text: string;
  files: string[];
  status: "sending" | "failed";
  error?: YaafErrorInfo;
}

export type Connection =
  /** No conversation yet. */
  | "idle"
  | "connecting"
  | "open"
  | "reconnecting"
  /** Closed while the page is hidden and nothing runs. It reopens by itself. */
  | "paused"
  /** yaaf refused the connection; `error` says why. Call reconnect() to try again. */
  | "closed";

export interface ChatSnapshot {
  /** "working" while the agent runs, "waiting" when it needs the user. */
  status: "idle" | "working" | "waiting";
  connection: Connection;
  threadId: string | null;
  turns: Turn[];
  /** Messages that are being sent or couldn't be. Show them after the turns. */
  outgoing: OutgoingMessage[];
  /** Files in the conversation's workspace. */
  files: FileInfo[];
  /** What waits for the user or the app right now. */
  pending: {
    approvals: Approval[];
    authRequests: AuthRequest[];
    actions: ActionCall[];
  };
  /** The last thing that went wrong, until something succeeds or dismissError(). */
  error: YaafErrorInfo | null;
}

export type Result<T = void> = { ok: true; value: T } | { ok: false; error: YaafError };

export interface SendOptions {
  /** Files to upload to the conversation's workspace first. */
  files?: File[];
  /** Names of files that are already in the workspace, to mention with the message. */
  attached?: string[];
  /** For developers testing an agent. End-user tokens can't use it. */
  harness?: string;
  /** For developers testing an agent. End-user tokens can't use it. */
  model?: string;
}

const HIDDEN_IDLE_MS = 60_000;
/** Lets the end of a replay arrive, which may say that an action is already answered. */
const ACTION_DELAY_MS = 50;
const SEND_TRIES = 4;
const UPLOAD_TIMEOUT_MS = 5 * 60_000;

const active = (t: Turn): boolean => t.status !== "completed" && t.status !== "failed" && t.status !== "cancelled";
const seg = encodeURIComponent;

interface RunningAction {
  runId: string;
  ctrl: AbortController;
  /** Undefined while the function runs or its result is on the way. */
  outcome?: Result;
  current: Promise<Result>;
  /** Sends the result again, without running the function again. */
  resend?: () => Promise<Result>;
}

/** One conversation: its state, and what the user can do in it. */
export class Chat {
  private snapshot: ChatSnapshot;
  private readonly listeners = new Set<(s: ChatSnapshot) => void>();
  private stream?: EventStream;
  private thread?: Promise<string>;
  private destroyed = false;
  private readonly retryOptions = new Map<string, SendOptions>();
  /** Ids of the messages and runs that this instance sent: it runs actions only for them. */
  private readonly mine = new Set<string>();
  /** The message that started each run this instance sent. */
  private readonly sent = new Map<string, string>();
  /** Messages that stop() was called for while they were still being sent. */
  private readonly stopOnArrival = new Set<string>();
  private readonly running = new Map<string, RunningAction>();
  /** Messages go out one at a time, so they arrive in order. */
  private queue: Promise<unknown> = Promise.resolve();
  /** Lets the queue go on when the stream shows a message before the answer to it. */
  private readonly onArrival = new Map<string, () => void>();
  /** The error in the snapshot that a working connection clears. */
  private streamError?: YaafErrorInfo;
  private hideTimer?: ReturnType<typeof setTimeout>;
  private readonly cleanup: Array<() => void> = [];

  /** @internal Use createYaaf().chat(). */
  constructor(
    private readonly transport: Transport,
    private readonly options: ChatOptions,
    private readonly onDestroy: (c: Chat) => void,
  ) {
    if (!options.agentId && !options.threadId) throw new Error("chat() needs an agentId or a threadId");
    this.snapshot = {
      status: "idle",
      connection: "idle",
      threadId: null,
      turns: [],
      outgoing: [],
      files: [],
      pending: { approvals: [], authRequests: [], actions: [] },
      error: null,
    };
    this.listen();
    if (options.threadId) this.open(options.threadId);
  }

  /** The current state. The same object until something changes, so it suits any store. */
  getSnapshot = (): ChatSnapshot => this.snapshot;

  /** Calls `listener` after each change. Returns a function that stops it. */
  subscribe = (listener: (s: ChatSnapshot) => void): (() => void) => {
    this.listeners.add(listener);
    return () => void this.listeners.delete(listener);
  };

  /**
   * Sends a message. It appears in `outgoing` at once and moves to `turns` when the agent
   * starts. If it can't be sent it stays in `outgoing` as "failed": see retry() and discard().
   */
  async send(text: string, options: SendOptions = {}): Promise<Result<{ runId: string }>> {
    if (this.destroyed) return fail(closed());
    const id = newId();
    this.mine.add(id);
    const files = [...(options.attached ?? []), ...(options.files ?? []).map((f) => f.name)];
    this.retryOptions.set(id, { ...options });
    this.set({
      outgoing: [...this.snapshot.outgoing, { id, text: text.trim(), files, status: "sending" }],
      error: null,
    });
    return this.deliver(id);
  }

  /** Sends a failed message again. yaaf never runs the same message twice. */
  async retry(messageId: string): Promise<Result<{ runId: string }>> {
    const m = this.snapshot.outgoing.find((o) => o.id === messageId);
    if (m?.status !== "failed") return fail(new YaafError({ code: "unknown", message: "No failed message has this id" }));
    // Sending it again is a new decision: an earlier stop() no longer applies.
    this.stopOnArrival.delete(messageId);
    this.patchOutgoing(messageId, { status: "sending", error: undefined });
    this.set({ error: null });
    return this.deliver(messageId);
  }

  /** Forgets a failed message. */
  discard(messageId: string): void {
    this.retryOptions.delete(messageId);
    this.stopOnArrival.delete(messageId);
    this.set({ outgoing: this.snapshot.outgoing.filter((o) => o.id !== messageId || o.status !== "failed") });
  }

  /**
   * Stops the agent. What it has written so far stays in the conversation, and the turn
   * ends as "cancelled". A message this instance sent that is still waiting for its turn
   * is stopped too, and one that is still being sent is stopped as soon as yaaf has it.
   * Resolves once yaaf has stopped every run that was under way; with nothing running it
   * does nothing.
   */
  stop(): Promise<Result> {
    return this.attempt(async () => {
      const runIds = new Set(this.snapshot.turns.filter(active).map((t) => t.runId));
      // A message sent while the agent works has a run already, which would start next.
      const waiting = new Set(this.snapshot.outgoing.map((o) => o.id));
      for (const [runId, messageId] of this.sent) if (waiting.has(messageId)) runIds.add(runId);
      // One that is still on its way (an upload, a slow network) has no run to stop yet.
      const known = new Set(this.sent.values());
      for (const o of this.snapshot.outgoing) if (o.status === "sending" && !known.has(o.id)) this.stopOnArrival.add(o.id);
      await Promise.all([...runIds].map((runId) => this.cancelRun(runId)));
    });
  }

  private async cancelRun(runId: string): Promise<void> {
    try {
      await this.persist(() => this.transport.json(`/v1/runs/${seg(runId)}/cancel`, "POST", {}));
    } catch (err) {
      // A run that is gone has nothing left to stop.
      if (toYaafError(err).status !== 404) throw err;
    }
  }

  /** Stops a run that stop() was called for before yaaf had given it an id. */
  private stopLate(runId: string): void {
    // stop() has answered already, so a failure here can only be shown in the state.
    void this.cancelRun(runId).catch((err) => this.set({ error: toYaafError(err).toJSON() }));
  }

  /** Lets a tool call go ahead, with other arguments if given. */
  approve(callId: string, options: { reason?: string; editedArgs?: Record<string, unknown> } = {}): Promise<Result> {
    return this.answer(callId, { approved: true, reason: options.reason ?? "", editedArgs: options.editedArgs });
  }

  /** Refuses a tool call. The agent reads the reason. */
  reject(callId: string, reason = ""): Promise<Result> {
    return this.answer(callId, { approved: false, reason });
  }

  /**
   * Opens the sign-in window of an account that the agent asked for. Call it from a click,
   * or the browser blocks the window. Returns false if there was nothing to open.
   */
  connectAccount(provider: string): boolean {
    const r = this.snapshot.pending.authRequests.find((a) => a.provider === provider);
    if (!r || !/^https?:/i.test(r.connectUrl) || typeof window === "undefined") return false;
    return window.open(r.connectUrl, "yaaf_oauth", "width=540,height=660") !== null;
  }

  /**
   * Runs the registered function of a pending action. A chat does this by itself for the
   * messages it sent. After a page reload, or in another tab, the action waits in
   * `pending.actions` and this runs it.
   */
  async runAction(callId: string): Promise<Result> {
    const call = this.snapshot.pending.actions.find((a) => a.callId === callId);
    const handler = call && this.handler(call.name);
    if (!call || !handler) {
      return fail(new YaafError({ code: "unknown", message: "No pending action with this id has a function here" }));
    }
    let a = this.running.get(callId);
    if (a) {
      // It ran, but its result didn't get through.
      if (a.outcome && !a.outcome.ok && a.resend) this.track(a, a.resend());
      return a.current;
    }
    a = { runId: call.runId, ctrl: new AbortController(), current: undefined! };
    this.running.set(callId, a);
    return this.track(a, this.perform(call, handler, a));
  }

  private track(a: RunningAction, work: Promise<Result>): Promise<Result> {
    a.outcome = undefined;
    a.current = work.then((r) => (a.outcome = r));
    return a.current;
  }

  private async perform(call: ActionCall, handler: ActionHandler, a: RunningAction): Promise<Result> {
    const { runId, callId } = call;
    const { signal } = a.ctrl;
    let output: unknown;
    let isError = false;
    try {
      output = await handler(call.args, { runId, callId, threadId: this.snapshot.threadId ?? "", signal });
      JSON.stringify(output); // the agent must hear about a result that can't be sent
    } catch (err) {
      output = messageOf(err);
      isError = true;
    }
    a.resend = async () => {
      // yaaf stopped waiting, and the event about that has already arrived.
      if (signal.aborted) return fail(new YaafError({ code: "action_answered", message: "yaaf stopped waiting" }));
      return this.resolveAction(callId, output, { isError });
    };
    const r = await a.resend();
    if (r.ok || (r.error.status !== 400 && r.error.status !== 413)) return r;
    // yaaf refused the result, for example because it is too large. Don't let the agent wait.
    output = r.error.message;
    isError = true;
    return a.resend();
  }

  /** Answers a pending action yourself, for example from a dialog. */
  async resolveAction(callId: string, output: unknown, options: { isError?: boolean } = {}): Promise<Result> {
    const call = this.findCall((t) => t.actions, callId);
    if (this.destroyed) return fail(closed());
    if (!call) return fail(new YaafError({ code: "unknown", message: "No action has this id" }));
    try {
      await this.persist(() =>
        this.transport.json(`/v1/runs/${seg(call.runId)}/actions/${seg(callId)}`, "POST", {
          output: output ?? null,
          isError: options.isError ?? false,
        }),
      );
      return { ok: true, value: undefined };
    } catch (err) {
      const error = toYaafError(err);
      // Too late is between the app and the agent: nothing for the user to do.
      if (error.code !== "action_answered") this.set({ error: error.toJSON() });
      return fail(error);
    }
  }

  /** Uploads a file to the conversation's workspace without sending a message. */
  upload(file: File): Promise<Result<FileInfo>> {
    return this.attempt(async () => {
      const info = await this.put(await this.ensureThread(), file);
      await this.refreshFiles();
      return info;
    });
  }

  /** Reads a file of the conversation's workspace. */
  download(name: string): Promise<Result<Blob>> {
    return this.attempt(async () => {
      const path = name.split("/").map(seg).join("/");
      const res = await this.transport.request(`/v1/threads/${seg(this.needThread())}/artifacts/${path}`);
      return res.blob();
    });
  }

  /** Reads the list of files again. This also happens when the agent writes one. */
  async refreshFiles(): Promise<void> {
    const id = this.snapshot.threadId;
    if (!id) return;
    try {
      const r = await this.transport.json<{ artifacts?: FileInfo[] }>(`/v1/threads/${seg(id)}/artifacts`);
      this.set({ files: r.artifacts ?? [] });
    } catch {
      // The list is secondary; the next change reads it again.
    }
  }

  /** Connects again after "closed", or right away instead of waiting. */
  reconnect(): void {
    if (!this.destroyed) this.stream?.start();
  }

  dismissError(): void {
    this.set({ error: null });
  }

  /** Closes the connection. The agent carries on, and chat({ threadId }) shows the result. */
  destroy(): void {
    if (this.destroyed) return;
    this.destroyed = true;
    this.stream?.stop();
    clearTimeout(this.hideTimer);
    for (const a of this.running.values()) a.ctrl.abort();
    for (const f of this.cleanup) f();
    this.listeners.clear();
    this.onDestroy(this);
  }

  // ------------------------------------------------------------------ sending

  private deliver(id: string): Promise<Result<{ runId: string }>> {
    const message = this.snapshot.outgoing.find((o) => o.id === id)!;
    const result = this.queue.then(() => this.post(id, message));
    this.queue = Promise.race([result, new Promise<void>((r) => this.onArrival.set(id, r))]);
    void result.then(() => this.onArrival.delete(id));
    return result;
  }

  private async post(id: string, message: OutgoingMessage): Promise<Result<{ runId: string }>> {
    const options = this.retryOptions.get(id) ?? {};
    try {
      const threadId = await this.ensureThread();
      let upload: File | undefined;
      const names = [...(options.attached ?? [])];
      while ((upload = options.files?.[0])) {
        const { name } = await this.put(threadId, upload);
        names.push(name);
        // A retry doesn't upload it again.
        options.files = options.files!.slice(1);
        options.attached = [...names];
      }
      const content = withFilesNote(message.text, names).trim();
      const { runId } = await this.persist(() =>
        this.transport.json<{ runId: string }>(`/v1/threads/${seg(threadId)}/messages`, "POST", {
          content,
          messageId: id,
          ...(this.options.actions ? { appActions: Object.keys(this.options.actions) } : {}),
          ...(options.harness ? { harness: options.harness } : {}),
          ...(options.model ? { model: options.model } : {}),
        }),
      );
      this.mine.add(runId);
      this.sent.set(runId, id);
      if (this.stopOnArrival.delete(id)) this.stopLate(runId);
      this.retryOptions.delete(id);
      if (names.length) void this.refreshFiles();
      // Normally run.started, which carries the message's id, has removed it already or will.
      this.set(this.settle(this.snapshot.turns, new Set()));
      this.wake(true);
      return { ok: true, value: { runId } };
    } catch (err) {
      const error = toYaafError(err);
      // The answer got lost, but the agent has started.
      const turn = this.snapshot.turns.find((t) => t.messageId === id);
      if (turn) {
        if (this.stopOnArrival.delete(id)) this.stopLate(turn.runId);
        return { ok: true, value: { runId: turn.runId } };
      }
      // The stop stays asked for: the run may have started and show up on the stream.
      // retry() and discard() withdraw it.
      this.patchOutgoing(id, { status: "failed", error: error.toJSON() });
      this.set({ error: error.toJSON() });
      return fail(error);
    }
  }

  private ensureThread(): Promise<string> {
    if (this.snapshot.threadId) return Promise.resolve(this.snapshot.threadId);
    // Messages sent together share one new thread.
    // Repeating this can leave an empty thread behind, which nobody sees.
    this.thread ??= this.persist(() =>
      this.transport.json<{ id: string }>("/v1/threads", "POST", { agentId: this.options.agentId }),
    )
      .then((t) => {
        this.open(t.id);
        return t.id;
      })
      .catch((err: unknown) => {
        this.thread = undefined; // the next message tries again
        throw err;
      });
    return this.thread;
  }

  /** Repeats a request that is safe to repeat when yaaf is briefly unreachable or busy. */
  private async persist<T>(request: () => Promise<T>): Promise<T> {
    for (let n = 1; ; n++) {
      try {
        return await request();
      } catch (err) {
        const e = toYaafError(err);
        const brief = e.code === "network" || e.code === "busy" || (e.status !== undefined && e.status >= 502);
        const wait = e.retryAfter ?? 2 ** (n - 1);
        if (!brief || n >= SEND_TRIES || wait > 10 || this.destroyed) throw e;
        await new Promise((r) => setTimeout(r, wait * 1000));
      }
    }
  }

  private async put(threadId: string, file: File): Promise<FileInfo> {
    const body = {
      name: file.name,
      ...(file.type ? { contentType: file.type } : {}),
      contentBase64: base64(new Uint8Array(await file.arrayBuffer())),
    };
    return this.persist(() => this.transport.json<FileInfo>(`/v1/threads/${seg(threadId)}/attachments`, "POST", body, UPLOAD_TIMEOUT_MS));
  }

  private answer(callId: string, body: Record<string, unknown>): Promise<Result> {
    return this.attempt(async () => {
      const call = this.findCall((t) => t.approvals, callId);
      if (!call) throw new YaafError({ code: "unknown", message: "No approval has this id" });
      await this.transport.json(`/v1/runs/${seg(call.runId)}/approvals/${seg(callId)}`, "POST", body);
    });
  }

  private async attempt<T>(work: () => Promise<T>): Promise<Result<T>> {
    if (this.destroyed) return fail(closed());
    this.set({ error: null });
    try {
      return { ok: true, value: await work() };
    } catch (err) {
      const error = toYaafError(err);
      this.set({ error: error.toJSON() });
      return fail(error);
    }
  }

  private needThread(): string {
    if (!this.snapshot.threadId) throw new YaafError({ code: "not_found", message: "The conversation hasn't started" });
    return this.snapshot.threadId;
  }

  private findCall<T extends { callId: string }>(of: (t: Turn) => T[], callId: string): T | undefined {
    for (const t of this.snapshot.turns) {
      const found = of(t).find((c) => c.callId === callId);
      if (found) return found;
    }
    return undefined;
  }

  // ---------------------------------------------------------------- receiving

  private open(threadId: string): void {
    if (this.destroyed) return;
    this.set({ threadId });
    this.stream = new EventStream(this.transport, threadId, {
      onEvents: (events) => this.receive(events),
      onState: (connection, error) => {
        const patch: Partial<ChatSnapshot> = { connection };
        if (error && (connection === "closed" || error.code === "session")) {
          patch.error = this.streamError = error.toJSON();
        } else if (connection === "open" && this.snapshot.error && this.snapshot.error === this.streamError) {
          patch.error = null;
        }
        this.set(patch);
      },
    });
    this.stream.start();
    void this.refreshFiles();
  }

  private receive(events: YaafEvent[]): void {
    let turns = this.snapshot.turns;
    const arrived = new Set<string>();
    let files = false;
    for (const ev of events) {
      turns = applyEvent(turns, ev);
      const messageId = ev.type === "run.started" ? ev.payload?.messageId : undefined;
      if (typeof messageId === "string") {
        arrived.add(messageId);
        // Its send lost every answer, but yaaf did start it, after stop() was called.
        if (this.stopOnArrival.delete(messageId)) this.stopLate(ev.runId);
        if (this.mine.has(messageId)) this.mine.add(ev.runId);
      }
      if (ev.type === "artifact.created") files = true;
      if (ev.type === "interrupt.action_resolved") this.running.get(String(ev.payload?.callId))?.ctrl.abort();
      if (ev.type === "run.completed" || ev.type === "run.failed" || ev.type === "run.cancelled") {
        for (const a of this.running.values()) if (a.runId === ev.runId) a.ctrl.abort();
      }
    }
    this.set(this.settle(turns, arrived));
    for (const ev of events) guard(() => this.options.onEvent?.(ev));
    if (files) void this.refreshFiles();
    if (this.actionsToRun().length) {
      setTimeout(() => {
        if (this.destroyed) return;
        for (const a of this.actionsToRun()) void this.runAction(a.callId);
      }, ACTION_DELAY_MS);
    }
  }

  private actionsToRun(): ActionCall[] {
    return this.snapshot.pending.actions.filter(
      (a) => this.mine.has(a.runId) && !this.running.has(a.callId) && this.handler(a.name),
    );
  }

  private handler(name: string): ActionHandler | undefined {
    const actions = this.options.actions;
    return actions && Object.prototype.hasOwnProperty.call(actions, name) ? actions[name] : undefined;
  }

  /** Takes the messages out of `outgoing` that arrived or whose run has a turn. */
  private settle(turns: Turn[], arrived: Set<string>): Pick<ChatSnapshot, "turns" | "outgoing"> {
    const done = new Set(arrived);
    for (const o of this.snapshot.outgoing) {
      if (done.has(o.id)) continue;
      const i = turns.findIndex((t) => this.sent.get(t.runId) === o.id);
      if (i < 0) continue;
      done.add(o.id);
      // A run that ends before it starts never says which message it was for.
      if (!turns[i].messageId) {
        const t = { ...turns[i], messageId: o.id, userText: o.text, userPrompt: o.text, userFiles: o.files };
        turns = turns.map((old, n) => (n === i ? t : old));
      }
    }
    for (const id of done) this.onArrival.get(id)?.();
    return { turns, outgoing: done.size ? this.snapshot.outgoing.filter((o) => !done.has(o.id)) : this.snapshot.outgoing };
  }

  private patchOutgoing(id: string, patch: Partial<OutgoingMessage>): void {
    this.set({ outgoing: this.snapshot.outgoing.map((o) => (o.id === id ? { ...o, ...patch } : o)) });
  }

  private set(patch: Partial<ChatSnapshot>): void {
    if (this.destroyed) return;
    const s = this.snapshot;
    const next = { ...s, ...patch };
    if ((Object.keys(patch) as Array<keyof ChatSnapshot>).every((k) => s[k] === next[k])) return;
    if (next.turns !== s.turns || next.outgoing !== s.outgoing) {
      const live = next.turns.filter(active);
      const waits = live.some((t) => t.status === "awaiting_approval" || t.status === "awaiting_auth");
      next.status = waits
        ? "waiting"
        : live.length || next.outgoing.some((o) => o.status === "sending")
          ? "working"
          : "idle";
      next.pending = {
        approvals: live.flatMap((t) => t.approvals.filter((a) => !a.resolved)),
        authRequests: live.flatMap((t) => t.authRequests.filter((a) => !a.resolved)),
        actions: live.flatMap((t) => t.actions.filter((a) => !a.resolved)),
      };
      if (next.status === "idle") this.sleepIfHidden(next);
    }
    this.snapshot = next;
    for (const l of [...this.listeners]) guard(() => l(next));
  }

  // ------------------------------------------------------------------ browser

  private listen(): void {
    if (typeof window === "undefined" || typeof document === "undefined") return;
    const on = (target: EventTarget, type: string, f: (e: any) => void) => {
      target.addEventListener(type, f);
      this.cleanup.push(() => target.removeEventListener(type, f));
    };
    on(window, "online", () => this.stream?.hurry());
    on(document, "visibilitychange", () => {
      if (document.visibilityState === "hidden") this.sleepIfHidden(this.snapshot);
      else this.wake();
    });
    // The page after a sign-in tells the page that opened it. This only changes what the UI
    // says until yaaf's own event arrives, so a message from elsewhere can do no harm.
    on(window, "message", (e: MessageEvent) => {
      const d = e.data as { type?: unknown; provider?: unknown } | null;
      if (d?.type !== "yaaf:oauth_complete" || typeof d.provider !== "string") return;
      const provider = d.provider;
      this.set({
        turns: this.snapshot.turns.map((t) =>
          t.authRequests.some((a) => a.provider === provider && !a.resolved)
            ? {
                ...t,
                authRequests: t.authRequests.map((a) => (a.provider === provider ? { ...a, popupCompleted: true } : a)),
              }
            : t,
        ),
      });
    });
  }

  private sleepIfHidden(s: ChatSnapshot): void {
    if (typeof document === "undefined" || document.visibilityState !== "hidden" || s.status !== "idle") return;
    clearTimeout(this.hideTimer);
    this.hideTimer = setTimeout(() => {
      const { status, connection } = this.snapshot;
      if (document.visibilityState !== "hidden" || status !== "idle" || connection === "closed" || !this.stream) return;
      this.stream.stop();
      this.set({ connection: "paused" });
    }, HIDDEN_IDLE_MS);
  }

  /** `accepted` means that yaaf has just taken a request, so a refused connection may work now. */
  private wake(accepted = false): void {
    if (this.destroyed) return;
    clearTimeout(this.hideTimer);
    const { connection } = this.snapshot;
    if (connection === "paused" || (accepted && connection === "closed")) this.stream?.start();
    else this.stream?.hurry();
  }
}

function fail(error: YaafError): { ok: false; error: YaafError } {
  return { ok: false, error };
}

const closed = () => new YaafError({ code: "closed", message: "The chat was destroyed" });
const messageOf = (err: unknown): string => (err instanceof Error ? err.message : String(err));

/** Reports an error in the app's own callback without breaking the chat. */
function guard(f: () => void): void {
  try {
    f();
  } catch (err) {
    setTimeout(() => {
      throw err;
    });
  }
}

function newId(): string {
  const c = globalThis.crypto;
  if (c?.randomUUID) return c.randomUUID();
  // Pages without https have no randomUUID.
  return Array.from(c.getRandomValues(new Uint8Array(16)), (x) => x.toString(16).padStart(2, "0")).join("");
}

function base64(bytes: Uint8Array): string {
  let binary = "";
  for (let i = 0; i < bytes.length; i += 0x8000) binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return btoa(binary);
}
