import React, { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState } from "react";
import type { AgentRecord, AgentSpec, CanonicalEvent } from "@yaaf-ai/react";
import { activeSpecOf, useCreateThread } from "../../api/hooks";
import { client } from "../../api/client";
import { specsEqual } from "../../lib/spec";

const threadKey = (agentId: string) => `yaaf.previewThread.${agentId}`;

function readSavedThread(agentId: string): string | null {
  try {
    return sessionStorage.getItem(threadKey(agentId));
  } catch {
    return null;
  }
}
function saveThread(agentId: string, id: string | null) {
  try {
    if (id) sessionStorage.setItem(threadKey(agentId), id);
    else sessionStorage.removeItem(threadKey(agentId));
  } catch {
    // storage unavailable
  }
}

export interface AgentWorkspace {
  agent: AgentRecord;
  /** Latest published spec. */
  published: AgentSpec;
  /** Version the draft was started from (or rebased onto). */
  baseVersion: number;
  draft: AgentSpec;
  setDraft: (s: AgentSpec) => void;
  /** Draft differs from the version it was based on. */
  dirty: boolean;
  /** Reset the draft to the latest published version. */
  discard: () => void;
  /**
   * Set when someone published a newer version while this draft had unsaved changes. The
   * draft is kept; the user chooses to discard it (loadLatest) or keep editing on top of the
   * new version (keepEditing). Publishing works either way.
   */
  newerVersion: number | null;
  loadLatest: () => void;
  keepEditing: () => void;
  /** Called after our own publish succeeds: the new version becomes the clean base. */
  acceptPublished: (rec: AgentRecord) => void;
  /** Replace the draft with an older version (Versions → "Restore to draft"). */
  loadVersion: (v: number) => void;
  openPublish: () => void;

  /**
   * Preview / playground thread shared by Build and Test. null means "new conversation": the
   * thread is created lazily when the first message is sent (see startThread).
   */
  threadId: string | null;
  /** Switch to an existing thread, or null for a new (not yet created) conversation. */
  selectThread: (id: string | null) => void;
  /** Start a fresh conversation. Nothing is created until the first message is sent. */
  newThread: () => void;
  /** Create a thread for the first message. Resolves with its id; the caller activates it. */
  startThread: () => Promise<string>;
  events: CanonicalEvent[];
  setEvents: (e: CanonicalEvent[]) => void;

  /**
   * Per-turn overrides that make the test panel run the draft rather than the published
   * version. POST /v1/threads/{id}/messages only accepts optional `harness` and `model`, so
   * only those draft fields are exercised before publishing. Changes to instructions, tools,
   * policies and channels only take effect in the playground after publish, because the API
   * can't take a full spec per message.
   */
  testOverrides: { harness: string; model: string } | undefined;
  /** True when the draft changes more than testOverrides can represent (instructions, tools, …). */
  draftHasUntestableChanges: boolean;
}

const Ctx = createContext<AgentWorkspace | null>(null);

export function useAgentWorkspace(): AgentWorkspace {
  const v = useContext(Ctx);
  if (!v) throw new Error("useAgentWorkspace must be used inside the agent layout");
  return v;
}

const clone = <T,>(v: T): T => structuredClone(v);
const same = (a: AgentSpec | undefined, b: AgentSpec | undefined) => specsEqual(a, b);

export const AgentWorkspaceProvider: React.FC<{ agent: AgentRecord; openPublish: () => void; children: React.ReactNode }> = ({
  agent,
  openPublish,
  children,
}) => {
  const published = activeSpecOf(agent);
  const [baseVersion, setBaseVersion] = useState(agent.latestVersion);
  const [draft, setDraftState] = useState<AgentSpec>(() => clone(published));
  const base = agent.versions[String(baseVersion)] ?? published;
  const dirty = useMemo(() => !same(draft, base), [draft, base]);
  /** Version produced by our own publish, so the incoming record is accepted silently. */
  const selfPublished = useRef<number | null>(null);

  // A newer published version (ours or someone else's) rebases a clean draft silently. A dirty
  // draft is never thrown away: newerVersion makes the workspace ask the user what to do.
  useEffect(() => {
    if (agent.latestVersion === baseVersion) return;
    if (selfPublished.current === agent.latestVersion || !dirty || same(draft, published)) {
      selfPublished.current = null;
      setBaseVersion(agent.latestVersion);
      setDraftState(clone(published));
    }
  }, [agent.latestVersion, baseVersion, dirty, draft, published]);

  const newerVersion = agent.latestVersion > baseVersion && dirty ? agent.latestVersion : null;

  // ------------------------------------------------------------------ preview thread
  const [threadId, setThreadId] = useState<string | null>(null);
  const [events, setEvents] = useState<CanonicalEvent[]>([]);
  const createThread = useCreateThread();
  const checkedFor = useRef<string | null>(null);

  // Resume this browser session's preview conversation if it still exists. Opening the
  // workspace never creates a thread; the first sent message does.
  useEffect(() => {
    if (checkedFor.current === agent.id) return;
    checkedFor.current = agent.id;
    const saved = readSavedThread(agent.id);
    if (!saved) return;
    client
      .getThread(saved)
      .then((t) => {
        if (t.agentId === agent.id) setThreadId((cur) => cur ?? t.id);
        else saveThread(agent.id, null);
      })
      .catch(() => saveThread(agent.id, null));
  }, [agent.id]);

  const selectThread = useCallback(
    (id: string | null) => {
      saveThread(agent.id, id);
      setEvents([]);
      setThreadId(id);
    },
    [agent.id],
  );

  const { mutateAsync: createThreadAsync } = createThread;
  const startThread = useCallback(async () => {
    const thr = await createThreadAsync({ agentId: agent.id });
    return thr.id;
  }, [agent.id, createThreadAsync]);

  const testOverrides = useMemo(
    () => (dirty ? { harness: draft.runtime?.harness, model: draft.runtime?.model } : undefined),
    [dirty, draft.runtime?.harness, draft.runtime?.model],
  );
  const draftHasUntestableChanges = useMemo(() => {
    if (!dirty) return false;
    const strip = (s: AgentSpec) => ({ ...s, runtime: { ...s.runtime, harness: "claude-agent-sdk", model: "" } }) as AgentSpec;
    return !same(strip(draft), strip(base));
  }, [dirty, draft, base]);

  const resetToLatest = () => {
    setBaseVersion(agent.latestVersion);
    setDraftState(clone(published));
  };

  const value: AgentWorkspace = {
    agent,
    published,
    baseVersion,
    draft,
    setDraft: setDraftState,
    dirty,
    discard: resetToLatest,
    newerVersion,
    loadLatest: resetToLatest,
    keepEditing: () => {
      // Rebase onto the latest version; the draft keeps the user's edits and stays dirty.
      setBaseVersion(agent.latestVersion);
      setDraftState((d) => ({ ...d, metadata: { ...d.metadata, version: published.metadata?.version } }));
    },
    acceptPublished: (rec) => {
      selfPublished.current = rec.latestVersion;
      setBaseVersion(rec.latestVersion);
      setDraftState(clone(activeSpecOf(rec)));
    },
    loadVersion: (v) => {
      const spec = agent.versions[String(v)];
      if (spec) setDraftState(clone({ ...spec, metadata: { ...spec.metadata, version: base.metadata?.version } }));
    },
    openPublish,
    threadId,
    selectThread,
    newThread: () => selectThread(null),
    startThread,
    events,
    setEvents,
    testOverrides: testOverrides as AgentWorkspace["testOverrides"],
    draftHasUntestableChanges,
  };
  return <Ctx.Provider value={value}>{children}</Ctx.Provider>;
};
