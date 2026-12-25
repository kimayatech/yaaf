import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { YaafClient, type ArtifactInfo, type CanonicalEvent, type ConnectionState } from "./client.js";

export interface ToolCardState {
  callId: string;
  toolName: string;
  args: unknown;
  output?: string;
  isError?: boolean;
  status: "running" | "done";
  startedAtMs?: number;
  durationMs?: number;
}

export interface PendingApprovalState {
  runId: string;
  callId: string;
  toolName: string;
  args: unknown;
  reason?: string;
  resolved?: "approved" | "rejected";
}

export interface PendingAuthState {
  runId: string;
  provider: string;
  scopes: string[];
  connectUrl: string;
  toolName?: string;
  resolved?: boolean;
  popupCompleted?: boolean;
}

export interface PolicyNoticeState {
  type: "warning" | "blocked";
  toolName: string;
  pattern?: string;
  source?: string;
  reason: string;
}

export interface ArtifactState {
  name: string;
  sizeBytes?: number;
}

export interface UsageMetrics {
  inputTokens: number;
  outputTokens: number;
}

export type TurnStatus =
  | "running"
  | "awaiting_auth"
  | "awaiting_approval"
  | "completed"
  | "failed";

export interface ChatTurn {
  runId: string;
  userPrompt: string;
  assistantText: string;
  reasoningText: string;
  harness?: string;
  model?: string;
  switchedFrom?: string;
  handoffMessageCount?: number;
  tools: ToolCardState[];
  approvals: PendingApprovalState[];
  authRequests: PendingAuthState[];
  policyNotices: PolicyNoticeState[];
  artifacts: ArtifactState[];
  usage?: UsageMetrics;
  startedAtMs?: number;
  durationMs?: number;
  status: TurnStatus;
  error?: string;
  /** One next step for the error, from the control plane (run.failed payload.hint). */
  errorHint?: string;
}

export function useYaafChat(
  baseUrl: string,
  threadId: string | null,
  turnOverrides?: { harness?: string; model?: string },
  /** End-user token from POST /v1/auth/end-user-token, minted by your server. */
  token?: string,
) {
  // A new token gives a new client (and a new stream) but keeps the transcript.
  const client = useMemo(() => new YaafClient(baseUrl, token), [baseUrl, token]);
  const [events, setEvents] = useState<CanonicalEvent[]>([]);
  const [sending, setSending] = useState(false);
  const [connectionState, setConnectionState] = useState<ConnectionState>("connecting");
  const [errorBanner, setErrorBanner] = useState<string | null>(null);
  const [popupCompletedProviders, setPopupCompletedProviders] = useState<Set<string>>(new Set());
  const seenSeqRef = useRef<Set<number>>(new Set());
  /** Highest seq received on this thread: a reconnect resumes after it. */
  const lastSeqRef = useRef(0);

  // Reset only when the conversation itself changes. Declared before the
  // subscription effect so a new thread subscribes from the start.
  useEffect(() => {
    setEvents([]);
    setErrorBanner(null);
    setPopupCompletedProviders(new Set());
    seenSeqRef.current = new Set();
    lastSeqRef.current = 0;
  }, [baseUrl, threadId]);

  useEffect(() => {
    if (!threadId) {
      setConnectionState("connecting");
      return;
    }
    const unsub = client.subscribeThread(
      threadId,
      (ev) => {
        if (seenSeqRef.current.has(ev.seq)) return;
        seenSeqRef.current.add(ev.seq);
        if (ev.seq > lastSeqRef.current) lastSeqRef.current = ev.seq;
        setEvents((prev) => [...prev, ev]);
      },
      setConnectionState,
      { afterSeq: lastSeqRef.current },
    );
    return unsub;
  }, [client, threadId]);

  // Listen for OAuth popup completion postMessage for immediate optimistic feedback.
  useEffect(() => {
    const onMsg = (e: MessageEvent) => {
      const data = e.data as { type?: string; provider?: string } | null;
      if (data?.type === "yaaf:oauth_complete" && data.provider) {
        setPopupCompletedProviders((prev) => new Set(prev).add(data.provider!));
      }
    };
    window.addEventListener("message", onMsg);
    return () => window.removeEventListener("message", onMsg);
  }, []);

  const turns = useMemo<ChatTurn[]>(() => {
    const map = new Map<string, ChatTurn>();
    const order: string[] = [];

    const ensureTurn = (ev: CanonicalEvent): ChatTurn => {
      let t = map.get(ev.runId);
      if (!t) {
        t = {
          runId: ev.runId,
          userPrompt: "",
          assistantText: "",
          reasoningText: "",
          harness: ev.harness,
          model: ev.model,
          tools: [],
          approvals: [],
          authRequests: [],
          policyNotices: [],
          artifacts: [],
          startedAtMs: Date.parse(ev.timestamp) || undefined,
          status: "running",
        };
        map.set(ev.runId, t);
        order.push(ev.runId);
      }
      return t;
    };

    for (const ev of events) {
      const turn = ensureTurn(ev);
      const p = ev.payload ?? {};
      const evMs = Date.parse(ev.timestamp) || undefined;

      switch (ev.type) {
        case "run.started":
          turn.userPrompt = String(p.prompt ?? "");
          turn.harness = String(p.harness ?? ev.harness ?? "");
          turn.model = String(p.model ?? ev.model ?? "");
          turn.startedAtMs = evMs;
          break;
        case "handoff.applied":
          turn.switchedFrom = String(p.fromHarness ?? "");
          turn.handoffMessageCount = typeof p.messageCount === "number" ? p.messageCount : undefined;
          break;
        case "reasoning.delta":
          turn.reasoningText += String(p.delta ?? "");
          break;
        case "message.delta":
          turn.assistantText += String(p.delta ?? "");
          break;
        case "message.completed":
          if (typeof p.text === "string" && p.text.length > 0) {
            turn.assistantText = p.text;
          }
          break;
        case "tool.call.started":
          turn.tools.push({
            callId: String(p.callId ?? ""),
            toolName: String(p.toolName ?? ""),
            args: p.args,
            status: "running",
            startedAtMs: evMs,
          });
          break;
        case "tool.call.result": {
          const cid = String(p.callId ?? "");
          const existing = turn.tools.find((x) => x.callId === cid);
          if (existing) {
            existing.output = String(p.output ?? "");
            existing.isError = Boolean(p.isError);
            existing.status = "done";
            if (existing.startedAtMs && evMs) {
              existing.durationMs = Math.max(0, evMs - existing.startedAtMs);
            }
          } else {
            turn.tools.push({
              callId: cid,
              toolName: String(p.toolName ?? ""),
              args: {},
              output: String(p.output ?? ""),
              isError: Boolean(p.isError),
              status: "done",
            });
          }
          break;
        }
        case "interrupt.approval_required":
          turn.approvals.push({
            runId: ev.runId,
            callId: String(p.callId ?? ""),
            toolName: String(p.toolName ?? ""),
            args: p.args,
            reason: String(p.reason ?? ""),
          });
          turn.status = "awaiting_approval";
          break;
        case "interrupt.approval_resolved": {
          const cid = String(p.callId ?? "");
          const ap = turn.approvals.find((a) => a.callId === cid);
          if (ap) ap.resolved = p.approved ? "approved" : "rejected";
          if (turn.status === "awaiting_approval") turn.status = "running";
          break;
        }
        case "interrupt.auth_required": {
          const provider = String(p.provider ?? "");
          turn.authRequests.push({
            runId: ev.runId,
            provider,
            scopes: Array.isArray(p.scopes) ? (p.scopes as string[]) : [],
            connectUrl: String(p.connectUrl ?? ""),
            toolName: typeof p.toolName === "string" ? p.toolName : undefined,
            popupCompleted: popupCompletedProviders.has(provider),
          });
          turn.status = "awaiting_auth";
          break;
        }
        case "interrupt.auth_resolved": {
          const prov = String(p.provider ?? "");
          for (const ar of turn.authRequests) {
            if (ar.provider === prov) ar.resolved = true;
          }
          if (turn.status === "awaiting_auth") turn.status = "running";
          break;
        }
        case "policy.warning":
          turn.policyNotices.push({
            type: "warning",
            toolName: String(p.toolName ?? ""),
            pattern: typeof p.pattern === "string" ? p.pattern : undefined,
            source: typeof p.source === "string" ? p.source : undefined,
            reason: String(p.reason ?? "A tool rule raised a warning"),
          });
          break;
        case "policy.blocked":
          turn.policyNotices.push({
            type: "blocked",
            toolName: String(p.toolName ?? ""),
            pattern: typeof p.pattern === "string" ? p.pattern : undefined,
            source: typeof p.source === "string" ? p.source : undefined,
            reason: String(p.reason ?? "Blocked by a tool rule"),
          });
          break;
        case "artifact.created":
          turn.artifacts.push({
            name: String(p.name ?? "artifact"),
            sizeBytes: typeof p.sizeBytes === "number" ? p.sizeBytes : undefined,
          });
          break;
        case "usage.metrics":
          turn.usage = {
            inputTokens: (turn.usage?.inputTokens ?? 0) + Number(p.inputTokens ?? 0),
            outputTokens: (turn.usage?.outputTokens ?? 0) + Number(p.outputTokens ?? 0),
          };
          break;
        case "run.completed":
          if (typeof p.finalText === "string" && p.finalText.length > 0 && !turn.assistantText) {
            turn.assistantText = p.finalText;
          }
          if (turn.startedAtMs && evMs) {
            turn.durationMs = Math.max(0, evMs - turn.startedAtMs);
          }
          turn.status = "completed";
          break;
        case "run.failed":
          turn.status = "failed";
          turn.error = String(p.error ?? "Run failed");
          if (typeof p.hint === "string" && p.hint) turn.errorHint = p.hint;
          break;
      }
    }

    return order.map((id) => map.get(id)!);
  }, [events, popupCompletedProviders]);

  const sendMessage = useCallback(
    async (text: string) => {
      if (!threadId || !text.trim()) return;
      setSending(true);
      setErrorBanner(null);
      try {
        await client.sendMessage(threadId, text.trim(), turnOverrides);
      } catch (err) {
        setErrorBanner(err instanceof Error ? err.message : String(err));
      } finally {
        setSending(false);
      }
    },
    [client, threadId, turnOverrides],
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

  const [artifacts, setArtifacts] = useState<ArtifactInfo[]>([]);

  const refreshArtifacts = useCallback(async () => {
    if (!threadId) {
      setArtifacts([]);
      return;
    }
    try {
      const list = await client.listArtifacts(threadId);
      setArtifacts(list);
    } catch {
      // Ignore transient artifact list errors.
    }
  }, [client, threadId]);

  useEffect(() => {
    void refreshArtifacts();
  }, [refreshArtifacts]);

  const artifactEventCount = useMemo(
    () => events.filter((e) => e.type === "artifact.created").length,
    [events],
  );

  useEffect(() => {
    if (artifactEventCount > 0) {
      void refreshArtifacts();
    }
  }, [artifactEventCount, refreshArtifacts]);

  const uploadFile = useCallback(
    async (file: File): Promise<ArtifactInfo | null> => {
      if (!threadId) return null;
      setErrorBanner(null);
      try {
        const buf = await file.arrayBuffer();
        const bytes = new Uint8Array(buf);
        let binary = "";
        for (let i = 0; i < bytes.length; i++) {
          binary += String.fromCharCode(bytes[i]);
        }
        const info = await client.uploadAttachment(threadId, {
          name: file.name,
          contentType: file.type || undefined,
          contentBase64: btoa(binary),
        });
        await refreshArtifacts();
        return info;
      } catch (err) {
        setErrorBanner(err instanceof Error ? err.message : String(err));
        return null;
      }
    },
    [client, threadId, refreshArtifacts],
  );

  return {
    client,
    turns,
    events,
    artifacts,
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
