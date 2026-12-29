import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { createYaaf, type Chat, type ChatSnapshot, type Yaaf, type YaafSession } from "@yaaf-ai/client";
import { YaafClient, type ArtifactInfo, type CanonicalEvent, type ConnectionState } from "./client.js";

export type {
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

/** The state of one thread for React, on top of @yaaf-ai/client. */
export function useYaafChat(
  baseUrl: string,
  threadId: string | null,
  turnOverrides?: { harness?: string; model?: string },
  /** End-user token from POST /v1/auth/end-user-token, minted by your server. */
  token?: string,
) {
  const client = useMemo(() => new YaafClient(baseUrl, token), [baseUrl, token]);
  const [live, setLive] = useState<{ yaaf: Yaaf; chat: Chat } | null>(null);
  const [events, setEvents] = useState<CanonicalEvent[]>([]);
  const [sending, setSending] = useState(false);
  const [errorBanner, setErrorBanner] = useState<string | null>(null);
  const tokenRef = useRef(token);
  const usedToken = useRef(token);
  tokenRef.current = token;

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
    const chat = yaaf.chat({ threadId, onEvent: (ev) => setEvents((prev) => [...prev, ev]) });
    setLive({ yaaf, chat });
    return () => chat.destroy();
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

  const sendMessage = useCallback(
    async (text: string) => {
      if (!chat || !text.trim()) return;
      setSending(true);
      setErrorBanner(null);
      const r = await chat.send(text, turnOverrides);
      if (!r.ok) {
        setErrorBanner(r.error.message);
        for (const m of chat.getSnapshot().outgoing) chat.discard(m.id);
      }
      setSending(false);
    },
    [chat, turnOverrides],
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

  const refreshArtifacts = useCallback(async () => {
    await chat?.refreshFiles();
  }, [chat]);

  const uploadFile = useCallback(
    async (file: File): Promise<ArtifactInfo | null> => {
      if (!chat) return null;
      setErrorBanner(null);
      const r = await chat.upload(file);
      if (r.ok) return r.value;
      setErrorBanner(r.error.message);
      return null;
    },
    [chat],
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
    connectionState,
    errorBanner,
    dismissError: () => setErrorBanner(null),
    sendMessage,
    resolveApproval,
    uploadFile,
    refreshArtifacts,
  };
}
