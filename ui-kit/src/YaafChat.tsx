import React, { useEffect, useRef, useState } from "react";
import { useYaafChat, type ActionHandler, type ChatTurn, type TurnStatus } from "./useYaafChat.js";
import type { CanonicalEvent } from "./client.js";
import { MarkdownRenderer } from "./components/MarkdownRenderer.js";
import { ArtifactPanel } from "./components/ArtifactPanel.js";
import {
  ApprovalCard,
  ConnectAuthCard,
  HandoffDivider,
  ReasoningTimeline,
  ToolCallCard,
} from "./components/TurnCards.js";

export interface YaafChatProps {
  baseUrl: string;
  threadId: string | null;
  /**
   * End-user token minted by your server with POST /v1/auth/end-user-token.
   * Required when the control plane enforces authentication. Pass a fresh one
   * before it expires (tokens last an hour); the chat reconnects with it.
   */
  token?: string;
  /**
   * Colour theme. Defaults to "dark" (the 0.1 default). "light" is opt-in;
   * "system" follows the user's OS / browser preference (prefers-color-scheme).
   */
  theme?: "dark" | "light" | "system";
  tokens?: Record<string, string>;
  className?: string;
  agentName?: string;
  suggestedPrompts?: string[];
  turnOverrides?: { harness?: string; model?: string };
  onEventsChange?: (events: CanonicalEvent[]) => void;
  /** Defaults to "Message <agentName>". */
  placeholder?: string;
  /**
   * Shows what a developer wants to see: harness and model of each turn, harness
   * switches, tokens, timings and the connection state. Off by default, because the
   * chat is usually embedded for people who only want the answer.
   */
  showRunDetails?: boolean;
  /**
   * In-app actions this page can run, by the name in the agent's spec (tools.appActions).
   * The agent calls one as a tool and gets what the function returns.
   */
  actions?: Record<string, ActionHandler>;
}

/** An end-user token is a JWT. Without one the chat runs on a team member's session. */
const isEndUserToken = (token: string | undefined) => token?.split(".").length === 3;

function statusLabel(status: TurnStatus, details: boolean): string {
  switch (status) {
    case "awaiting_auth":
      return "Awaiting authorization";
    case "awaiting_approval":
      return "Awaiting approval";
    case "running":
      return details ? "Streaming" : "Working";
    case "completed":
      return "Completed";
    case "failed":
      return "Failed";
    case "cancelled":
      return "Stopped";
  }
}

/** Without details, a finished turn that only called tools has nothing to put in a card. */
function hasAssistantCard(turn: ChatTurn, details: boolean): boolean {
  if (details || turn.status !== "completed") return true;
  if (turn.assistantText.trim() || turn.error || turn.artifacts.length > 0) return true;
  // Nothing above the card either: keep it, so the turn doesn't end in silence.
  return turn.tools.length + turn.approvals.length + turn.authRequests.length + turn.policyNotices.length === 0;
}

function emptyAssistantPlaceholder(turn: ChatTurn): string {
  switch (turn.status) {
    case "awaiting_auth":
      return "Paused until you connect your account above.";
    case "awaiting_approval":
      return "Paused until you approve or reject the tool call above.";
    case "running":
      return "Working...";
    case "completed":
      // A file is a reply too.
      return turn.artifacts.length > 0 ? "" : "No reply";
    case "cancelled":
      return "Stopped before it replied.";
    default:
      return "";
  }
}

export const YaafChat: React.FC<YaafChatProps> = ({
  baseUrl,
  threadId,
  token,
  theme = "dark",
  tokens,
  className,
  agentName,
  suggestedPrompts = [],
  turnOverrides,
  onEventsChange,
  placeholder = agentName ? `Message ${agentName}` : "Write a message",
  showRunDetails = false,
  actions,
}) => {
  const {
    client,
    turns,
    events,
    artifacts,
    sending,
    working,
    stop,
    connectionState,
    errorBanner,
    dismissError,
    sendMessage,
    resolveApproval,
    uploadFile,
  } = useYaafChat(baseUrl, threadId, turnOverrides, token, actions);

  const [input, setInput] = useState("");
  const [atBottom, setAtBottom] = useState(true);
  const [uploading, setUploading] = useState(false);
  const [stopping, setStopping] = useState(false);
  const [pendingAttachments, setPendingAttachments] = useState<string[]>([]);
  const [artifactPanelOpen, setArtifactPanelOpen] = useState(false);
  const [selectedArtifact, setSelectedArtifact] = useState<string | null>(null);
  const scrollRef = useRef<HTMLDivElement>(null);
  const textareaRef = useRef<HTMLTextAreaElement>(null);
  const fileInputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    onEventsChange?.(events);
  }, [events, onEventsChange]);

  // Smooth auto-scroll when pinned to bottom.
  useEffect(() => {
    const el = scrollRef.current;
    if (!el || !atBottom) return;
    el.scrollTop = el.scrollHeight;
  }, [turns, atBottom]);

  // Auto-grow textarea cleanly up to 6 rows.
  useEffect(() => {
    const ta = textareaRef.current;
    if (!ta) return;
    ta.style.height = "24px";
    ta.style.height = `${Math.min(144, ta.scrollHeight)}px`;
  }, [input]);

  const handleScroll = () => {
    const el = scrollRef.current;
    if (!el) return;
    const distance = el.scrollHeight - el.scrollTop - el.clientHeight;
    setAtBottom(distance < 48);
  };

  const submitPrompt = async (text: string) => {
    const trimmed = text.trim();
    if ((!trimmed && pendingAttachments.length === 0) || !threadId || sending) return;
    const filesNote =
      pendingAttachments.length > 0
        ? `[Attached workspace files: ${pendingAttachments.join(", ")}]\n`
        : "";
    setInput("");
    setPendingAttachments([]);
    setAtBottom(true);
    await sendMessage(`${filesNote}${trimmed}`.trim());
  };

  const handleFileChange = async (e: React.ChangeEvent<HTMLInputElement>) => {
    const files = Array.from(e.target.files ?? []);
    e.target.value = "";
    if (!files.length || !threadId) return;
    setUploading(true);
    try {
      for (const f of files) {
        const uploaded = await uploadFile(f);
        if (uploaded) {
          setPendingAttachments((prev) => (prev.includes(uploaded.name) ? prev : [...prev, uploaded.name]));
          setSelectedArtifact(uploaded.name);
        }
      }
    } finally {
      setUploading(false);
    }
  };

  const handleStop = async () => {
    setStopping(true);
    try {
      await stop();
    } finally {
      setStopping(false);
    }
  };

  const openArtifact = (name: string) => {
    setSelectedArtifact(name);
    setArtifactPanelOpen(true);
  };

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    await submitPrompt(input);
  };

  const handleKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && !e.shiftKey) {
      e.preventDefault();
      void submitPrompt(input);
    }
  };

  const rootStyle = tokens as React.CSSProperties | undefined;

  return (
    <div
      data-testid="yaaf-chat"
      data-yaaf-theme={theme}
      className={`yaaf-root${className ? ` ${className}` : ""}`}
      style={rootStyle}
    >
      {errorBanner && (
        <div className="yaaf-banner yaaf-banner-error" role="alert">
          <span>{errorBanner}</span>
          <button type="button" className="yaaf-banner-dismiss" onClick={dismissError}>
            Dismiss
          </button>
        </div>
      )}

      {threadId && connectionState === "reconnecting" && (
        <div className="yaaf-banner yaaf-banner-warn" role="status">
          <span>Reconnecting...</span>
        </div>
      )}
      {threadId && connectionState === "closed" && (
        <div className="yaaf-banner yaaf-banner-warn" role="status" data-testid="yaaf-stream-closed">
          <span>The live connection ended, possibly because the session expired. Reload to reconnect.</span>
        </div>
      )}

      <div className="yaaf-shell-body">
      <div className="yaaf-chat-column">
      <div
        ref={scrollRef}
        onScroll={handleScroll}
        className="yaaf-transcript"
        data-testid="chat-messages"
        role="log"
        aria-live="polite"
        aria-relevant="additions text"
      >
        <div className="yaaf-transcript-inner">
          {turns.length === 0 && (
            <div className="yaaf-empty">
              <h2 className="yaaf-empty-title">
                {agentName ? `Chat with ${agentName}` : "Start a conversation"}
              </h2>
              <p className="yaaf-empty-sub">
                Send a message to begin.
              </p>
              {threadId && suggestedPrompts.length > 0 && (
                <div className="yaaf-prompt-chips">
                  {suggestedPrompts.map((p) => (
                    <button
                      key={p}
                      type="button"
                      className="yaaf-prompt-chip"
                      onClick={() => void submitPrompt(p)}
                    >
                      {p}
                    </button>
                  ))}
                </div>
              )}
            </div>
          )}

          {turns.map((turn) => (
            <div key={turn.runId} className="yaaf-turn" data-testid="chat-turn">
              {showRunDetails && turn.switchedFrom && (
                <HandoffDivider
                  fromHarness={turn.switchedFrom}
                  toHarness={turn.harness ?? ""}
                  messageCount={turn.handoffMessageCount}
                />
              )}

              {turn.userPrompt && (
                <div className="yaaf-user-row">
                  <div className="yaaf-user-bubble" data-testid="user-message">
                    {turn.userPrompt}
                  </div>
                </div>
              )}

              {turn.reasoningText && (
                <ReasoningTimeline
                  text={turn.reasoningText}
                  isStreaming={turn.status === "running"}
                />
              )}

              {turn.tools.map((tool, i) => (
                <ToolCallCard key={`${tool.callId}-${i}`} tool={tool} showDuration={showRunDetails} />
              ))}

              {turn.authRequests.map((ar, idx) => (
                <ConnectAuthCard key={`${ar.provider}-${idx}`} auth={ar} />
              ))}

              {turn.approvals.map((ap) => (
                <ApprovalCard
                  key={ap.callId}
                  approval={ap}
                  onResolve={resolveApproval}
                  waitsForTeam={ap.approvers === "staff" && isEndUserToken(token)}
                />
              ))}

              {turn.policyNotices.map((pn, idx) => (
                <div
                  key={`${pn.type}-${pn.toolName}-${idx}`}
                  className={pn.type === "blocked" ? "yaaf-banner yaaf-banner-error" : "yaaf-banner yaaf-banner-warn"}
                  data-testid={`policy-notice-${pn.type}`}
                >
                  <span>
                    <strong>{pn.type === "blocked" ? "Blocked by policy" : "Policy warning"}</strong>
                    {pn.toolName ? ` · ${pn.toolName}` : ""}
                    {pn.reason ? ` — ${pn.reason}` : ""}
                  </span>
                </div>
              ))}

              {hasAssistantCard(turn, showRunDetails) && (
                <div
                  className="yaaf-assistant"
                  data-testid="assistant-message"
                  data-state={turn.status}
                  data-yaaf-harness={showRunDetails ? (turn.harness ?? "") : undefined}
                >
                  {(showRunDetails || turn.status !== "completed") && (
                    <div className="yaaf-assistant-meta">
                      {showRunDetails && (
                        <span className="yaaf-harness-pill" data-testid="turn-harness-badge">
                          <span className="yaaf-dot" data-tone="harness" />
                          {turn.harness} / {turn.model}
                        </span>
                      )}
                      <span className="yaaf-status-chip" data-state={turn.status}>
                        {(turn.status === "running" ||
                          turn.status === "awaiting_auth" ||
                          turn.status === "awaiting_approval") && (
                          <span
                            className="yaaf-dot yaaf-pulse"
                            data-tone={turn.status === "awaiting_approval" ? "warning" : "accent"}
                          />
                        )}
                        {statusLabel(turn.status, showRunDetails)}
                      </span>
                    </div>
                  )}

                  {turn.error ? (
                    <div className="yaaf-turn-error" data-testid="yaaf-turn-error">
                      <div>Error: {turn.error}</div>
                      {turn.errorHint ? <div className="yaaf-turn-error-hint">{turn.errorHint}</div> : null}
                    </div>
                  ) : turn.assistantText.trim() ? (
                    <MarkdownRenderer text={turn.assistantText} />
                  ) : (
                    // Without details the status above already says it's working.
                    (showRunDetails || turn.status !== "running") && emptyAssistantPlaceholder(turn) && (
                      <div className="yaaf-turn-placeholder">{emptyAssistantPlaceholder(turn)}</div>
                    )
                  )}

                  {(turn.artifacts.length > 0 ||
                    (showRunDetails && (turn.usage || typeof turn.durationMs === "number"))) && (
                    <div className="yaaf-assistant-footer">
                      {showRunDetails && (
                        <span data-testid="usage-metrics-badge">
                          {turn.usage
                            ? `${turn.usage.inputTokens} in · ${turn.usage.outputTokens} out tokens`
                            : ""}
                          {typeof turn.durationMs === "number"
                            ? `${turn.usage ? " · " : ""}${(turn.durationMs / 1000).toFixed(2)}s`
                            : ""}
                        </span>
                      )}
                      {turn.artifacts.length > 0 && (
                        <span className="yaaf-artifact-chips">
                          {turn.artifacts.map((a) => (
                            <button
                              key={a.name}
                              type="button"
                              className="yaaf-artifact-chip"
                              onClick={() => openArtifact(a.name)}
                            >
                              {a.name}
                            </button>
                          ))}
                        </span>
                      )}
                    </div>
                  )}
                </div>
              )}
            </div>
          ))}
        </div>
      </div>

      {!atBottom && turns.length > 0 && (
        <button
          type="button"
          className="yaaf-jump-btn"
          onClick={() => {
            setAtBottom(true);
            if (scrollRef.current) scrollRef.current.scrollTop = scrollRef.current.scrollHeight;
          }}
        >
          ↓ Jump to latest
        </button>
      )}

      <div className="yaaf-composer-wrap">
        <form onSubmit={handleSubmit} className="yaaf-composer">
          {pendingAttachments.length > 0 && (
            <div className="yaaf-attachment-row">
              {pendingAttachments.map((name) => (
                <span key={name} className="yaaf-attachment-chip" data-testid="attached-file-chip">
                  <button type="button" className="yaaf-attachment-name" onClick={() => openArtifact(name)}>
                    {name}
                  </button>
                  <button
                    type="button"
                    className="yaaf-attachment-remove"
                    aria-label={`Remove ${name}`}
                    onClick={() => setPendingAttachments((prev) => prev.filter((x) => x !== name))}
                  >
                    ×
                  </button>
                </span>
              ))}
            </div>
          )}
          <textarea
            ref={textareaRef}
            rows={1}
            className="yaaf-textarea"
            data-testid="chat-input"
            value={input}
            onChange={(e) => setInput(e.target.value)}
            onKeyDown={handleKeyDown}
            placeholder={placeholder}
            disabled={!threadId || sending}
          />
          <div className="yaaf-composer-bar">
            {showRunDetails && (
              <span className="yaaf-composer-hint" data-testid="composer-hint">
                <span
                  className="yaaf-dot"
                  data-tone={
                    connectionState === "open" ? "success" : connectionState === "reconnecting" ? "warning" : "muted"
                  }
                />
                <span>
                  {!threadId
                    ? "No active thread"
                    : connectionState === "open"
                      ? "Live"
                      : connectionState}
                </span>
                <span>· Enter to send</span>
              </span>
            )}
            <div className="yaaf-composer-actions">
              <input
                ref={fileInputRef}
                type="file"
                multiple
                className="yaaf-sr-only"
                data-testid="chat-file-input"
                onChange={(e) => void handleFileChange(e)}
                disabled={!threadId || uploading}
              />
              <button
                type="button"
                className="yaaf-btn-inline"
                data-testid="chat-attach-btn"
                disabled={!threadId || uploading}
                onClick={() => fileInputRef.current?.click()}
              >
                {uploading ? "Uploading…" : "Attach"}
              </button>
              {artifacts.length > 0 && (
                <button
                  type="button"
                  className="yaaf-btn-inline"
                  data-testid="artifacts-toggle-btn"
                  onClick={() => setArtifactPanelOpen((v) => !v)}
                >
                  Artifacts ({artifacts.length})
                </button>
              )}
              {working && (
                <button
                  type="button"
                  className="yaaf-btn-inline"
                  data-testid="chat-stop-btn"
                  disabled={stopping}
                  onClick={() => void handleStop()}
                >
                  {stopping ? "Stopping…" : "Stop"}
                </button>
              )}
              <button
                type="submit"
                className="yaaf-btn-send"
                data-testid="chat-send-btn"
                disabled={!threadId || sending || (!input.trim() && pendingAttachments.length === 0)}
              >
                {sending ? "Sending..." : "Send"}
              </button>
            </div>
          </div>
        </form>
      </div>
      </div>
      {artifactPanelOpen && threadId && (
        <ArtifactPanel
          client={client}
          threadId={threadId}
          artifacts={artifacts}
          selectedName={selectedArtifact}
          onSelect={setSelectedArtifact}
          onClose={() => setArtifactPanelOpen(false)}
        />
      )}
      </div>
    </div>
  );
};
