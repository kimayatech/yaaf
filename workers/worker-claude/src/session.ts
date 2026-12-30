import type { StartRunCommand } from "@yaaf-ai/worker-sdk";

type Handoff = StartRunCommand["handoff"];

export interface ClaudeNativeState {
  sessionId?: string;
  lastModel?: string;
  /** The folder the session worked in. Claude Code finds a session only from there. */
  cwd?: string;
  /** What the session was told of the thread when it began, null for nothing. */
  startedWith?: Handoff | null;
  /** How many of the thread's messages the session holds or was told. */
  seen?: number;
}

export interface SessionPlan {
  /** The session to go on with; undefined starts a new one. */
  resume?: string;
  /** What the system prompt tells of the thread. */
  handoff?: Handoff;
  /** The state to save once the turn is done. */
  next(sessionId: string | undefined, model: string, replied: boolean): ClaudeNativeState;
}

/**
 * Goes on with the thread's Claude session if it has seen every message of the thread.
 * Otherwise, for example after a turn that failed or that another harness answered, a new
 * session is told the thread's messages, so none are missed and none come twice.
 */
export function planSession(state: ClaudeNativeState | null, handoff: Handoff, canResume: boolean, cwd?: string): SessionPlan {
  const total = handoff?.total ?? handoff?.messages?.length ?? 0;
  // Older control planes on Postgres never sent a thread's messages. All that is known then
  // is that the session is the thread's, not what it has missed.
  const unknown = !handoff && Boolean(state?.sessionId);
  // Another folder means another driver. States without one are from the process driver,
  // the only one that kept them, and containers all work in /workspace.
  const sameFolder = state?.cwd === undefined ? cwd !== "/workspace" : state.cwd === cwd;
  const resuming = canResume && sameFolder && Boolean(state?.sessionId) && (unknown || state?.seen === total);
  // Repeated as it was: depending on the SDK's settings, a session doesn't keep its system prompt.
  const startedWith = resuming ? state?.startedWith : (handoff ?? null);
  return {
    resume: resuming ? state?.sessionId : undefined,
    handoff: startedWith ?? undefined,
    next: (sessionId, lastModel, replied) => ({
      sessionId,
      lastModel,
      cwd,
      startedWith,
      seen: unknown ? undefined : total + (replied ? 2 : 1),
    }),
  };
}
