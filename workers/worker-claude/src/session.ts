import type { StartRunCommand } from "@yaaf-ai/worker-sdk";

export interface ClaudeNativeState {
  sessionId?: string;
  lastModel?: string;
  /**
   * What the session was told of the thread when it began, null for nothing. Missing in
   * state saved by older versions.
   */
  startedWith?: StartRunCommand["handoff"] | null;
}

/**
 * What to tell a session of the thread, and to save with it. A resumed session holds
 * everything said since it began, so it only needs what came before that. The system prompt
 * isn't part of a session, so that has to be repeated each turn. undefined means unknown.
 */
export function sessionHandoff(
  resuming: boolean,
  state: ClaudeNativeState | null,
  handoff: StartRunCommand["handoff"],
): ClaudeNativeState["startedWith"] {
  return resuming ? state?.startedWith : (handoff ?? null);
}
