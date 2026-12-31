import React, { useState } from "react";
import type { PendingApprovalState, PendingAuthState, ToolCardState } from "../useYaafChat.js";

// Re-exported for 0.1 deep imports; the source of truth is ../harness.ts.
export { harnessAccentColor } from "../harness.js";

export function formatToolLabel(raw: string): string {
  return raw.replace("__", ":");
}

export function formatProviderName(raw: string): string {
  const known: Record<string, string> = {
    github: "GitHub",
    google: "Google",
    slack: "Slack",
    linear: "Linear",
    notion: "Notion",
    jira: "Jira",
    microsoft: "Microsoft",
  };
  return known[raw.toLowerCase()] ?? (raw ? raw[0].toUpperCase() + raw.slice(1) : raw);
}

export const HandoffDivider: React.FC<{
  fromHarness: string;
  toHarness: string;
  messageCount?: number;
}> = ({ fromHarness, toHarness, messageCount }) => (
  <div className="yaaf-handoff" data-testid="handoff-banner">
    <span className="yaaf-handoff-line" />
    <span className="yaaf-handoff-pill">
      <span className="yaaf-dot" data-tone="harness" data-yaaf-harness={fromHarness} />
      <strong>{fromHarness}</strong>
      <span aria-hidden="true">→</span>
      <span className="yaaf-sr-only">to</span>
      <span className="yaaf-dot" data-tone="harness" data-yaaf-harness={toHarness} />
      <strong>{toHarness}</strong>
      {typeof messageCount === "number" && (
        <span className="yaaf-handoff-count">· {messageCount} msgs handed off</span>
      )}
    </span>
    <span className="yaaf-handoff-line" />
  </div>
);

export const ReasoningTimeline: React.FC<{
  text: string;
  isStreaming: boolean;
}> = ({ text, isStreaming }) => {
  const [open, setOpen] = useState(isStreaming);
  if (!text) return null;
  return (
    <div className="yaaf-reasoning" data-testid="reasoning-timeline">
      <button
        type="button"
        className="yaaf-reasoning-btn"
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
      >
        <span>{isStreaming ? "Reasoning..." : "Reasoning"}</span>
        <span>{open ? "Hide" : "Show"}</span>
      </button>
      {open && <div className="yaaf-reasoning-body">{text}</div>}
    </div>
  );
};

export const ToolCallCard: React.FC<{ tool: ToolCardState; showDuration?: boolean }> = ({ tool, showDuration = true }) => {
  const [expanded, setExpanded] = useState(Boolean(tool.isError));
  const label = formatToolLabel(tool.toolName);
  const statusTone = tool.status === "running" ? "accent" : tool.isError ? "danger" : "success";

  return (
    <div
      className="yaaf-tool"
      data-testid="tool-card"
      data-status={tool.status}
      data-error={tool.isError ? "true" : "false"}
    >
      <button
        type="button"
        className="yaaf-tool-header"
        data-testid="tool-card-toggle"
        aria-expanded={expanded}
        onClick={() => setExpanded((v) => !v)}
      >
        <span className="yaaf-tool-left">
          <span
            className={`yaaf-dot${tool.status === "running" ? " yaaf-pulse" : ""}`}
            data-tone={statusTone}
          />
          <span>{label}</span>
        </span>
        <span className="yaaf-tool-right">
          {showDuration && typeof tool.durationMs === "number" && <span>{tool.durationMs}ms</span>}
          <span className="yaaf-tool-state" data-tone={statusTone}>
            {tool.status === "done" ? (tool.isError ? "error" : "done") : "running"}
          </span>
          <span>{expanded ? "▴" : "▾"}</span>
        </span>
      </button>

      {expanded && (
        <div className="yaaf-tool-body">
          {tool.args !== undefined && (
            <div data-testid="tool-args-preview">
              <div className="yaaf-tool-section-label">Arguments</div>
              <pre className="yaaf-code-inset">{JSON.stringify(tool.args, null, 2)}</pre>
            </div>
          )}
          {tool.output !== undefined && (
            <div>
              <div className="yaaf-tool-section-label">Result</div>
              <pre className="yaaf-code-inset">{tool.output}</pre>
            </div>
          )}
        </div>
      )}
    </div>
  );
};

export const ConnectAuthCard: React.FC<{ auth: PendingAuthState }> = ({ auth }) => {
  const displayProvider = formatProviderName(auth.provider);
  return (
    <div className="yaaf-auth-card" data-testid="auth-card">
      <div className="yaaf-auth-main">
        <div className="yaaf-auth-eyebrow">Account needed</div>
        <div className="yaaf-auth-title">Connect {displayProvider}</div>
        <div className="yaaf-auth-sub">
          {auth.resolved
            ? `${displayProvider} connected. The agent is continuing.`
            : auth.popupCompleted
              ? `Checking your ${displayProvider} account, then continuing...`
              : `Needed for ${auth.toolName ?? displayProvider}. The agent never sees your sign-in.`}
        </div>
        {auth.scopes.length > 0 && (
          <div className="yaaf-scope-list">
            {auth.scopes.map((sc) => (
              <span key={sc} className="yaaf-scope-chip">
                {sc}
              </span>
            ))}
          </div>
        )}
      </div>

      {!auth.resolved ? (
        <button
          type="button"
          className="yaaf-btn-connect"
          data-testid="connect-oauth-btn"
          onClick={() => window.open(auth.connectUrl, "yaaf_oauth", "width=540,height=660")}
        >
          Connect {displayProvider}
        </button>
      ) : (
        <span className="yaaf-badge-connected" data-testid="oauth-connected-badge">
          <span className="yaaf-dot" data-tone="success" />
          Connected
        </span>
      )}
    </div>
  );
};

export const ApprovalCard: React.FC<{
  approval: PendingApprovalState;
  onResolve: (
    runId: string,
    callId: string,
    approved: boolean,
    reason?: string,
    editedArgs?: Record<string, unknown>,
  ) => Promise<void>;
  /** The person here can't answer: the workspace's team does. Shows no buttons. */
  waitsForTeam?: boolean;
}> = ({ approval, onResolve, waitsForTeam }) => {
  const [note, setNote] = useState("");
  const [editing, setEditing] = useState(false);
  const [argsText, setArgsText] = useState(() => JSON.stringify(approval.args ?? {}, null, 2));
  const [argsError, setArgsError] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);

  const handle = async (approved: boolean) => {
    let editedArgs: Record<string, unknown> | undefined;
    if (approved && editing) {
      try {
        const parsed = JSON.parse(argsText);
        if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) {
          setArgsError("Tool arguments must be a JSON object.");
          return;
        }
        editedArgs = parsed as Record<string, unknown>;
        setArgsError(null);
      } catch (e) {
        setArgsError(e instanceof Error ? e.message : "Invalid JSON");
        return;
      }
    }
    setSubmitting(true);
    try {
      await onResolve(
        approval.runId,
        approval.callId,
        approved,
        note.trim() || (approved ? (editing ? "Approved with edited args in UI" : "Approved in UI") : "Rejected in UI"),
        editedArgs,
      );
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="yaaf-approval-card" data-testid="approval-card">
      <div className="yaaf-approval-head">
        <span className="yaaf-approval-title">
          <span className="yaaf-dot" data-tone="warning" />
          {waitsForTeam ? "Waiting for approval" : "Human Approval Required"}
        </span>
        <span className="yaaf-approval-tool-pill">{approval.toolName}</span>
      </div>

      <div className="yaaf-approval-body">
        {approval.reason && (
          <div className="yaaf-approval-reason">{approval.reason}</div>
        )}
        <div>
          <div className="yaaf-tool-section-head">
            <span className="yaaf-tool-section-label">Tool Arguments</span>
            {!approval.resolved && !waitsForTeam && (
              <button
                type="button"
                className="yaaf-btn-inline"
                data-testid="approval-edit-args-btn"
                onClick={() => {
                  setEditing((v) => !v);
                  setArgsError(null);
                }}
              >
                {editing ? "Cancel edit" : "Edit args"}
              </button>
            )}
          </div>
          {editing && !approval.resolved ? (
            <>
              <textarea
                className="yaaf-code-editor"
                data-testid="approval-args-editor"
                rows={5}
                value={argsText}
                onChange={(e) => {
                  setArgsText(e.target.value);
                  setArgsError(null);
                }}
                disabled={submitting}
              />
              {argsError && (
                <div className="yaaf-args-error" role="alert">
                  {argsError}
                </div>
              )}
            </>
          ) : (
            <pre className="yaaf-code-inset">{JSON.stringify(approval.args, null, 2)}</pre>
          )}
        </div>

        {!approval.resolved && waitsForTeam ? (
          <div className="yaaf-approval-reason" data-testid="approval-waits-for-team">
            The team has to approve this. It continues once they answer.
          </div>
        ) : !approval.resolved ? (
          <div className="yaaf-approval-actions">
            <input
              type="text"
              className="yaaf-approval-note"
              value={note}
              onChange={(e) => setNote(e.target.value)}
              placeholder="Note for the audit log (optional)"
              disabled={submitting}
            />
            <div className="yaaf-approval-buttons">
              <button
                type="button"
                className="yaaf-btn-approve"
                data-testid="approve-btn"
                disabled={submitting}
                onClick={() => void handle(true)}
              >
                {submitting ? "Resuming..." : editing ? "Approve edited" : "Approve"}
              </button>
              <button
                type="button"
                className="yaaf-btn-reject"
                data-testid="reject-btn"
                disabled={submitting}
                onClick={() => void handle(false)}
              >
                Reject
              </button>
            </div>
          </div>
        ) : (
          <div
            className="yaaf-approval-resolved"
            data-testid="approval-status"
            data-decision={approval.resolved}
          >
            Decision: {approval.resolved}
          </div>
        )}
      </div>
    </div>
  );
};
