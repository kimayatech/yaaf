import { Chat, type ChatOptions } from "./chat.js";
import { Transport, type GetSession, type YaafSession } from "./transport.js";

export interface YaafOptions {
  /**
   * Asks your server for a session. Called for the first request, before a token ends and
   * when yaaf refuses one, so return a new session each time.
   */
  getSession?: GetSession;
  /** A fixed session instead of getSession. It isn't renewed: see setSession. */
  session?: YaafSession;
  /** Replaces the global fetch. */
  fetch?: typeof fetch;
}

/** A conversation in the user's list. */
export interface ThreadSummary {
  id: string;
  agentId: string;
  /** The start of the first message, to use as a title. */
  firstMessage?: string;
  createdAt: string;
  updatedAt: string;
}

export interface Yaaf {
  /** Opens a conversation. Call destroy() on it when the user leaves it. */
  chat(options: ChatOptions): Chat;
  threads: {
    /** The user's own conversations, latest first. Throws YaafError. */
    list(options?: { agentId?: string; limit?: number; offset?: number }): Promise<{ threads: ThreadSummary[]; total: number }>;
  };
  /** Replaces the session, for example after a new sign-in. Open chats reconnect with it. */
  setSession(session: YaafSession): void;
}

/** Connects a browser app to yaaf as the signed-in end user. */
export function createYaaf(options: YaafOptions): Yaaf {
  const source = options.getSession ?? options.session;
  if (!source) throw new Error("createYaaf needs getSession or session");
  const transport = new Transport(source, options.fetch ?? ((input, init) => fetch(input, init)));
  const chats = new Set<Chat>();
  return {
    chat(o) {
      const c = new Chat(transport, o, (done) => chats.delete(done));
      chats.add(c);
      return c;
    },
    threads: {
      list(o = {}) {
        const q = new URLSearchParams();
        for (const [k, v] of Object.entries(o)) if (v !== undefined) q.set(k, String(v));
        return transport.json(`/v1/threads?${q}`);
      },
    },
    setSession(session) {
      transport.setSession(session);
      for (const c of chats) c.reconnect();
    },
  };
}

export { YaafError } from "./errors.js";
export type { YaafErrorInfo } from "./errors.js";
export { Chat } from "./chat.js";
export type {
  ActionContext,
  ActionHandler,
  ChatOptions,
  ChatSnapshot,
  Connection,
  FileInfo,
  OutgoingMessage,
  Result,
  SendOptions,
} from "./chat.js";
export { reduceEvents } from "./events.js";
export type {
  ActionCall,
  Approval,
  AuthRequest,
  PolicyNotice,
  ToolCall,
  Turn,
  TurnArtifact,
  TurnStatus,
  YaafEvent,
} from "./events.js";
export type { GetSession, YaafSession } from "./transport.js";
