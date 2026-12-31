import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { createYaaf, type ActionHandler, type Chat, type ChatSnapshot, type Yaaf, type YaafSession } from "@yaaf-ai/client";
import { YaafClient, type ArtifactInfo, type CanonicalEvent, type ConnectionState } from "./client.js";

export type {
  ActionHandler,
  Approval as PendingApprovalState,
  AuthRequest as PendingAuthState,
  PolicyNotice as PolicyNoticeState,
  ToolCall as ToolCardState,
  Turn as ChatTurn,
  TurnArtifact as ArtifactState,
  TurnStatus,
} from "@yaaf-ai/client";

export interface UsageMetrics {
  inputTokens: number;
  outputTokens: number;
}

const NOTHING: ChatSnapshot = {
  status: "idle",
  connection: "idle",
  threadId: null,
  turns: [],
  outgoing: [],
  files: [],
  pending: { approvals: [], authRequests: [], actions: [] },
  error: null,
};
const NO_CHAT = { subscribe: () => () => {}, getSnapshot: () => NOTHING };

const isJwt = (v: string | undefined) => v?.split(".").length === 3;

/** @yaaf-ai/client takes end-user tokens only. An API key goes in a header instead. */
function sessionFor(baseUrl: string, token?: string): YaafSession {
  return isJwt(token) ? { baseUrl, token } : { baseUrl };
}

async function base64(file: File): Promise<string> {
  let binary = "";
  for (const byte of new Uint8Array(await file.arrayBuffer())) binary += String.fromCharCode(byte);
  return btoa(binary);
}

/** The state of one thread for React, on top of @yaaf-ai/client. */
export function useYaafChat(
  baseUrl: string,
  threadId: string | null,
  turnOverrides?: { harness?: string; model?: string },
  /** End-user token from POST /v1/auth/end-user-token, minted by your server. */
  token?: string,
  /**
   * In-app actions this page can run, by the name in the agent's spec (tools.appActions).
   * The names are read when the thread opens; the functions can change between renders.
   */
  actions?: Record<string, ActionHandler>,
) {
  const client = useMemo(() => new YaafClient(baseUrl, token), [baseUrl, token]);
  const [live, setLive] = useState<{ yaaf: Yaaf; chat: Chat } | null>(null);
  const liveRef = useRef<{ baseUrl: string; threadId: string; chat: Chat } | null>(null);
  const [events, setEvents] = useState<CanonicalEvent[]>([]);
  const [sending, setSending] = useState(false);
  const [errorBanner, setErrorBanner] = useState<string | null>(null);
  const tokenRef = useRef(token);
  const usedToken = useRef(token);
  tokenRef.current = token;
  const actionsRef = useRef(actions);
  actionsRef.current = actions;

  useEffect(() => {
    setEvents([]);
    setErrorBanner(null);
    if (!threadId) {
      setLive(null);
      return;
    }
    usedToken.current = tokenRef.current;
    const yaaf = createYaaf({
      session: sessionFor(baseUrl, tokenRef.current),
      fetch: (input, init) => {
        const key = tokenRef.current;
        if (!key || isJwt(key)) return fetch(input, init);
        return fetch(input, { ...init, headers: { ...(init?.headers as Record<string, string>), "X-Yaaf-API-Key": key } });
      },
    });
    // Each name calls the function that the newest render passed.
    const names = Object.keys(actionsRef.current ?? {});
    const handlers: Record<string, ActionHandler> = {};
    for (const name of names) {
      handlers[name] = (args, ctx) => {
        const run = actionsRef.current?.[name];
        if (!run) throw new Error(`this page no longer runs ${name}`);
        return run(args, ctx);
      };
    }
    const chat = yaaf.chat({
      threadId,
      onEvent: (ev) => setEvents((prev) => [...prev, ev]),
      ...(names.length ? { actions: handlers } : {}),
    });
    setLive({ yaaf, chat });
    liveRef.current = { baseUrl, threadId, chat };
    return () => {
      liveRef.current = null;
      chat.destroy();
    };
  }, [baseUrl, threadId]);

  // A new token gives a new stream but keeps the transcript.
  useEffect(() => {
    if (!live || usedToken.current === token) return;
    usedToken.current = token;
    live.yaaf.setSession(sessionFor(baseUrl, token));
  }, [live, baseUrl, token]);

  const chat = live?.chat;
  const store = chat ?? NO_CHAT;
  const snapshot = useSyncExternalStore<ChatSnapshot>(store.subscribe, store.getSnapshot, NO_CHAT.getSnapshot);

  // The chat of the thread that a callback was made for. An effect of the app can call it
  // before the effect above ran, so this waits for the rest of the commit. No chat: the
  // hook shows another thread by now, or doesn't show this one yet.
  const chatHere = useCallback(async (): Promise<Chat | undefined> => {
    await Promise.resolve();
    const l = liveRef.current;
    return l && l.baseUrl === baseUrl && l.threadId === threadId ? l.chat : undefined;
  }, [baseUrl, threadId]);

  const sendMessage = useCallback(
    async (text: string) => {
      if (!threadId || !text.trim()) return;
      setSending(true);
      setErrorBanner(null);
      const here = await chatHere();
      try {
        if (here) {
          const r = await here.send(text, turnOverrides);
          if (!r.ok) {
            for (const m of here.getSnapshot().outgoing) here.discard(m.id);
            throw r.error;
          }
        } else {
          await client.sendMessage(threadId, text, turnOverrides);
        }
      } catch (err) {
        setErrorBanner(err instanceof Error ? err.message : String(err));
      } finally {
        setSending(false);
      }
    },
    [client, threadId, chatHere, turnOverrides],
  );

  const resolveApproval = useCallback(
    async (
      runId: string,
      callId: string,
      approved: boolean,
      reason = "",
      editedArgs?: Record<string, unknown>,
    ) => {
      setErrorBanner(null);
      try {
        await client.resolveApproval(runId, callId, approved, reason, editedArgs);
      } catch (err) {
        setErrorBanner(err instanceof Error ? err.message : String(err));
      }
    },
    [client],
  );

  const stop = useCallback(async () => {
    setErrorBanner(null);
    const here = await chatHere();
    if (!here) return;
    const r = await here.stop();
    if (!r.ok) setErrorBanner(r.error.message);
  }, [chatHere]);

  const refreshArtifacts = useCallback(async () => {
    await (await chatHere())?.refreshFiles();
  }, [chatHere]);

  const uploadFile = useCallback(
    async (file: File): Promise<ArtifactInfo | null> => {
      if (!threadId) return null;
      setErrorBanner(null);
      const here = await chatHere();
      try {
        if (here) {
          const r = await here.upload(file);
          if (!r.ok) throw r.error;
          return r.value;
        }
        return await client.uploadAttachment(threadId, {
          name: file.name,
          ...(file.type ? { contentType: file.type } : {}),
          contentBase64: await base64(file),
        });
      } catch (err) {
        setErrorBanner(err instanceof Error ? err.message : String(err));
        return null;
      }
    },
    [client, threadId, chatHere],
  );

  const { connection } = snapshot;
  // "idle" (no thread yet) and "paused" (the tab is hidden) are nothing for the UI to show.
  const connectionState: ConnectionState =
    connection === "idle" ? "connecting" : connection === "paused" ? "open" : connection;

  return {
    client,
    turns: snapshot.turns,
    events,
    artifacts: snapshot.files as ArtifactInfo[],
    sending,
    /** The agent is running or waits for the user: stop() has something to stop. */
    working: snapshot.status !== "idle" && snapshot.turns.some((t) => !["completed", "failed", "cancelled"].includes(t.status)),
    stop,
    connectionState,
    errorBanner,
    dismissError: () => setErrorBanner(null),
    sendMessage,
    resolveApproval,
    uploadFile,
    refreshArtifacts,
  };
}
