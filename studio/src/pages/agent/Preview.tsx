import React, { useRef, useState } from "react";
import { YaafChat } from "@yaaf-ai/react";
import { AlertTriangle, MessageSquarePlus, RotateCcw, Send } from "lucide-react";
import { Panel, PanelGroup, PanelResizeHandle } from "react-resizable-panels";
import { API_BASE, client } from "../../api/client";
import { useThreads } from "../../api/hooks";
import { useTheme } from "../../theme";
import { Badge, Button, IconButton, Select, Textarea, Tooltip, cn } from "../../ui";
import { Inspector } from "../../components/app/Inspector";
import { ErrorBoundary, ErrorDetails } from "../../components/app/ErrorState";
import { friendlyError, friendlyMessage } from "../../lib/errors";
import { relativeTime, shortId } from "../../lib/format";
import { useAgentWorkspace } from "./context";

export const ResizeHandle: React.FC<{ direction?: "horizontal" | "vertical" }> = ({ direction = "horizontal" }) => (
  <PanelResizeHandle
    className={
      direction === "horizontal"
        ? "group relative w-px bg-line outline-none data-[resize-handle-state=drag]:bg-accent data-[resize-handle-state=hover]:bg-line-strong"
        : "group relative h-px bg-line outline-none data-[resize-handle-state=drag]:bg-accent data-[resize-handle-state=hover]:bg-line-strong"
    }
  >
    <span className={direction === "horizontal" ? "absolute inset-y-0 -left-1.5 -right-1.5" : "absolute inset-x-0 -bottom-1.5 -top-1.5"} />
  </PanelResizeHandle>
);

/** Says exactly what the playground runs: the unsaved draft (harness/model overrides) or vN. */
export const TestTargetLabel: React.FC = () => {
  const ws = useAgentWorkspace();
  if (!ws.dirty) {
    return (
      <Badge tone="outline" className="font-mono" data-testid="test-target-label">
        Testing v{ws.agent.latestVersion}
      </Badge>
    );
  }
  const badge = (
    <Badge tone="warning" dot data-testid="test-target-label">
      Testing draft (unsaved)
    </Badge>
  );
  return ws.draftHasUntestableChanges ? (
    <Tooltip content="Harness and model changes run now. Instruction, tool and policy changes apply after you publish.">
      <span className="inline-flex" tabIndex={0}>
        {badge}
      </span>
    </Tooltip>
  ) : (
    badge
  );
};

/** Lists this agent's existing threads; "New conversation" starts one lazily. */
const ThreadPicker: React.FC = () => {
  const ws = useAgentWorkspace();
  const threads = useThreads({ agentId: ws.agent.id, limit: 30 });
  const items = threads.data?.items ?? [];
  const known = !ws.threadId || items.some((t) => t.id === ws.threadId);
  return (
    <Select
      aria-label="Conversation"
      data-testid="thread-picker"
      className="h-7 w-44 text-xs"
      value={ws.threadId ?? ""}
      onChange={(e) => ws.selectThread(e.target.value || null)}
    >
      <option value="">New conversation</option>
      {!known && ws.threadId && <option value={ws.threadId}>Current · {shortId(ws.threadId)}</option>}
      {items.map((t) => {
        const who = t.endUserId && t.endUserId !== "studio-user" ? `${t.endUserId} · ` : "";
        const text = t.lastMessage ? (t.lastMessage.length > 32 ? `${t.lastMessage.slice(0, 32)}…` : t.lastMessage) : shortId(t.id);
        return (
          <option key={t.id} value={t.id}>
            {who}
            {text} · {relativeTime(t.updatedAt)}
          </option>
        );
      })}
    </Select>
  );
};

/**
 * Composer shown before a conversation exists. The thread is created only when the first
 * message is sent, so opening the workspace (or clicking "New thread") never creates one.
 */
const FirstMessage: React.FC = () => {
  const ws = useAgentWorkspace();
  const [text, setText] = useState("");
  const [sending, setSending] = useState(false);
  const [failed, setFailed] = useState<{ error: unknown; text: string } | null>(null);
  // A thread that was created but whose first send failed is reused on retry.
  const created = useRef<string | null>(null);

  const send = async (prompt: string) => {
    if (!prompt.trim() || sending) return;
    setSending(true);
    setFailed(null);
    try {
      const id = created.current ?? (await ws.startThread());
      created.current = id;
      await client.sendMessage(id, prompt.trim(), ws.testOverrides);
      created.current = null;
      ws.selectThread(id); // unmounts this composer; YaafChat replays the thread's events
    } catch (error) {
      setFailed({ error, text: prompt });
      setSending(false);
    }
  };

  return (
    <div data-testid="yaaf-chat" className="flex h-full min-h-0 flex-col rounded-md border border-line bg-surface">
      <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-2 px-6 text-center" data-testid="chat-messages">
        <MessageSquarePlus className="size-5 text-fg-muted" aria-hidden />
        <p className="text-sm font-medium text-fg">Start a conversation with {ws.published.metadata?.name || "this agent"}</p>
        <p className="max-w-xs text-xs text-fg-muted">A new thread is created when you send the first message.</p>
      </div>
      {failed && (
        <div role="alert" data-testid="thread-start-error" className="animate-reveal mx-3 mb-2 flex flex-col gap-2 rounded-sm border border-danger/30 bg-danger-subtle px-3 py-2 text-[13px] text-danger">
          <span className="flex items-center gap-2">
            <AlertTriangle className="size-4 shrink-0" aria-hidden />
            <span className="flex-1">
              {created.current ? "Couldn't send your message." : "Couldn't start a conversation."} {friendlyMessage(failed.error)}
            </span>
            <Button size="sm" onClick={() => void send(failed.text)} data-testid="thread-start-retry">
              <RotateCcw /> Retry
            </Button>
          </span>
          <ErrorDetails details={friendlyError(failed.error).details} />
        </div>
      )}
      <form
        className="flex items-end gap-2 border-t border-line-subtle p-2"
        onSubmit={(e) => {
          e.preventDefault();
          void send(text);
        }}
      >
        <Textarea
          data-testid="chat-input"
          aria-label="Message"
          rows={2}
          className="min-h-0 flex-1 resize-none"
          placeholder="Message your agent... (Enter to send, Shift+Enter for newline)"
          value={text}
          disabled={sending}
          onChange={(e) => setText(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
              e.preventDefault();
              void send(text);
            }
          }}
        />
        <Button type="submit" variant="primary" loading={sending} disabled={!text.trim()} data-testid="chat-send-btn" aria-label="Send">
          <Send />
        </Button>
      </form>
    </div>
  );
};

/** Live chat for the agent: runs the draft's harness/model when dirty, else the latest version. */
export const PreviewChat: React.FC<{ title?: string; showInspector?: boolean }> = ({ title = "Preview", showInspector = true }) => {
  const ws = useAgentWorkspace();
  const { theme } = useTheme();
  return (
    <div className="flex h-full min-h-0 flex-col bg-canvas">
      <div className="flex h-10 shrink-0 items-center justify-between gap-2 border-b border-line bg-surface px-3">
        <div className="flex min-w-0 items-center gap-2 text-[13px]">
          <span className="font-medium text-fg">{title}</span>
          <TestTargetLabel />
        </div>
        <div className="flex items-center gap-1.5">
          <ThreadPicker />
          <IconButton label="New thread" size="sm" icon={<RotateCcw />} onClick={ws.newThread} data-testid="new-thread-btn" />
        </div>
      </div>
      <PanelGroup direction="vertical" autoSaveId="yaaf.preview">
        <Panel defaultSize={showInspector ? 64 : 100} minSize={30}>
          <div className={cn("h-full min-h-0 p-3")}>
            <ErrorBoundary area="the chat" resetKey={ws.threadId}>
              {ws.threadId ? (
                <YaafChat
                  key={ws.threadId}
                  baseUrl={API_BASE}
                  threadId={ws.threadId}
                  theme={theme}
                  agentName={ws.published.metadata?.name}
                  turnOverrides={ws.testOverrides}
                  onEventsChange={ws.setEvents}
                  showRunDetails
                />
              ) : (
                <FirstMessage />
              )}
            </ErrorBoundary>
          </div>
        </Panel>
        {showInspector && (
          <>
            <ResizeHandle direction="vertical" />
            <Panel defaultSize={36} minSize={12} className="bg-surface">
              <ErrorBoundary area="the inspector">
                <Inspector events={ws.events} className="h-full" />
              </ErrorBoundary>
            </Panel>
          </>
        )}
      </PanelGroup>
    </div>
  );
};
