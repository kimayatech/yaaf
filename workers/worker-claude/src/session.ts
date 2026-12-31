import type { StartRunCommand } from "@yaaf-ai/worker-sdk";

type Handoff = StartRunCommand["handoff"];

export interface ClaudeNativeState {
  sessionId?: string;
  lastModel?: string;
  /** The folder the session worked in. Claude Code finds a session only from there. */
  cwd?: string;
  /** The long-running run that is working in the session, until it is done. */
  runId?: string;
  /** Its answer, and how many messages it got, if it was done when the state was saved. */
  done?: { finalText: string; received: number };
  /** What the run answered so far. The user can go on while it works. */
  answers?: string[];
  /** What the session was told of the thread when it began, null for nothing. */
  startedWith?: Handoff | null;
  /** How many of the thread's messages the session holds or was told. */
  seen?: number;
}

export interface SessionPlan {
  /** The run was interrupted: its last sandbox was lost. */
  interrupted: boolean;
  /** The session to go on with; undefined starts a new one. */
  resume?: string;
  /** What the system prompt tells of the thread. */
  handoff?: Handoff;
  /** The state to save once the turn is done. more counts messages sent during the run. */
  next(sessionId: string | undefined, model: string, replied: boolean, more?: number): ClaudeNativeState;
}

/**
 * Goes on with the thread's Claude session if it has seen every message of the thread.
 * Otherwise, for example after a turn that failed or that another harness answered, a new
 * session is told the thread's messages, so none are missed and none come twice.
 */
export function planSession(state: ClaudeNativeState | null, handoff: Handoff, canResume: boolean, cwd?: string, runId?: string): SessionPlan {
  const total = handoff?.total ?? handoff?.messages?.length ?? 0;
  // Older control planes on Postgres never sent a thread's messages. All that is known then
  // is that the session is the thread's, not what it has missed.
  const unknown = !handoff && Boolean(state?.sessionId);
  // Another folder means another driver. States without one are from the process driver,
  // the only one that kept them, and containers all work in /workspace.
  const sameFolder = state?.cwd === undefined ? cwd !== "/workspace" : state.cwd === cwd;
  const interrupted = runId !== undefined && state?.runId === runId;
  const resuming = canResume && sameFolder && Boolean(state?.sessionId) && (interrupted || unknown || state?.seen === total);
  // Repeated as it was: depending on the SDK's settings, a session doesn't keep its system prompt.
  const startedWith = resuming ? state?.startedWith : (handoff ?? null);
  return {
    interrupted,
    resume: resuming ? state?.sessionId : undefined,
    handoff: startedWith ?? undefined,
    next: (sessionId, lastModel, replied, more = 0) => ({
      sessionId,
      lastModel,
      cwd,
      startedWith,
      seen: unknown ? undefined : total + (replied ? 2 : 1) + more,
    }),
  };
}
