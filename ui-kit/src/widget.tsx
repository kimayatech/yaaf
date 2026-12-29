import React, { useEffect, useState } from "react";
import { createRoot, type Root } from "react-dom/client";
import { YaafClient } from "./client.js";
import { YaafChat } from "./YaafChat.js";

export interface YaafWidgetOptions {
  baseUrl: string;
  agentId: string;
  threadId?: string;
  endUserId?: string;
  token?: string;
  theme?: "dark" | "light" | "system";
  title?: string;
  launcherLabel?: string;
  position?: "bottom-right" | "bottom-left";
  defaultOpen?: boolean;
  placeholder?: string;
  suggestedPrompts?: string[];
}

declare global {
  interface Window {
    __YAAF_WIDGET_CSS__?: string;
    YaafWidget?: {
      init: (opts: YaafWidgetOptions) => { destroy: () => void };
    };
  }
}

const WIDGET_CHROME_CSS = `
.yaaf-widget-host {
  position: fixed;
  z-index: 2147483000;
  font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
}
.yaaf-widget-host[data-position="bottom-right"] { right: 20px; bottom: 20px; }
.yaaf-widget-host[data-position="bottom-left"] { left: 20px; bottom: 20px; }
.yaaf-widget-launcher {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  height: 44px;
  padding: 0 18px;
  border-radius: 9999px;
  border: 1px solid rgba(255,255,255,0.14);
  background: #18181b;
  color: #fafafa;
  font-size: 13.5px;
  font-weight: 600;
  cursor: pointer;
  box-shadow: 0 8px 24px rgba(0, 0, 0, 0.28);
}
.yaaf-widget-launcher:hover { opacity: 0.92; }
.yaaf-widget-panel {
  width: min(420px, calc(100vw - 32px));
  height: min(620px, calc(100vh - 96px));
  margin-bottom: 12px;
  border-radius: 12px;
  overflow: hidden;
  border: 1px solid rgba(128,128,128,0.28);
  box-shadow: 0 18px 48px rgba(0, 0, 0, 0.35);
  display: flex;
  flex-direction: column;
  background: #0f1115;
}
.yaaf-widget-panel[data-theme="light"] {
  background: #ffffff;
}
.yaaf-widget-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 10px 14px;
  border-bottom: 1px solid rgba(128,128,128,0.22);
  font-size: 13.5px;
  font-weight: 600;
  color: #f4f4f5;
  background: #14171f;
}
.yaaf-widget-panel[data-theme="light"] .yaaf-widget-header {
  background: #f8fafc;
  color: #0f172a;
}
.yaaf-widget-close {
  background: none;
  border: none;
  color: inherit;
  font-size: 18px;
  line-height: 1;
  cursor: pointer;
  padding: 2px 6px;
}
.yaaf-widget-body {
  flex: 1 1 auto;
  min-height: 0;
  display: flex;
}
.yaaf-widget-body > .yaaf-root {
  flex: 1 1 auto;
  height: 100%;
}
`;

const VISITOR_KEY = "yaaf-widget-visitor-id";

function randomId(): string {
  const c = (globalThis as { crypto?: Crypto }).crypto;
  if (c && typeof c.randomUUID === "function") return c.randomUUID();
  if (c && typeof c.getRandomValues === "function") {
    const b = new Uint8Array(16);
    c.getRandomValues(b);
    return Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
  }
  return `${Date.now().toString(36)}${Math.random().toString(36).slice(2)}`;
}

/**
 * A stable anonymous id for this browser, so visitors without an explicit
 * end-user id never share one identity (and its memories or connections).
 */
export function anonymousVisitorId(agentId: string): string {
  const key = `${VISITOR_KEY}:${agentId}`;
  try {
    const existing = window.localStorage.getItem(key);
    if (existing) return existing;
    const id = `widget-visitor-${randomId()}`;
    window.localStorage.setItem(key, id);
    return id;
  } catch {
    // Storage blocked (private mode, sandboxed iframe): fall back to a per-page id.
    return `widget-visitor-${randomId()}`;
  }
}

const FloatingWidget: React.FC<{ opts: YaafWidgetOptions }> = ({ opts }) => {
  const [open, setOpen] = useState(Boolean(opts.defaultOpen));
  const [threadId, setThreadId] = useState<string | null>(opts.threadId ?? null);
  const [initError, setInitError] = useState<string | null>(null);

  useEffect(() => {
    if (!open || threadId) return;
    let cancelled = false;
    const client = new YaafClient(opts.baseUrl, opts.token);
    client
      .createThread(opts.agentId, opts.endUserId || anonymousVisitorId(opts.agentId))
      .then((tr) => {
        if (!cancelled) setThreadId(tr.id);
      })
      .catch((err) => {
        if (!cancelled) setInitError(err instanceof Error ? err.message : String(err));
      });
    return () => {
      cancelled = true;
    };
  }, [open, threadId, opts.baseUrl, opts.agentId, opts.endUserId, opts.token]);

  const theme = opts.theme ?? "light";

  return (
    <div
      className="yaaf-widget-host"
      data-position={opts.position ?? "bottom-right"}
      data-testid="yaaf-widget-host"
    >
      {open && (
        <div className="yaaf-widget-panel" data-theme={theme} data-testid="yaaf-widget-panel">
          <div className="yaaf-widget-header">
            <span>{opts.title || "Assistant"}</span>
            <button
              type="button"
              className="yaaf-widget-close"
              aria-label="Close assistant"
              data-testid="yaaf-widget-close"
              onClick={() => setOpen(false)}
            >
              ×
            </button>
          </div>
          <div className="yaaf-widget-body">
            {initError ? (
              <div style={{ padding: 16, fontSize: 13, color: theme === "light" ? "#a3264f" : "#f08ca8" }}>
                Failed to start chat: {initError}
              </div>
            ) : (
              <YaafChat
                baseUrl={opts.baseUrl}
                threadId={threadId}
                token={opts.token}
                theme={theme}
                agentName={opts.title}
                placeholder={opts.placeholder}
                suggestedPrompts={opts.suggestedPrompts ?? []}
              />
            )}
          </div>
        </div>
      )}
      <button
        type="button"
        className="yaaf-widget-launcher"
        data-testid="yaaf-widget-launcher"
        onClick={() => setOpen((v) => !v)}
      >
        {open ? "Close chat" : opts.launcherLabel || opts.title || "Chat"}
      </button>
    </div>
  );
};

function injectStyles() {
  if (document.getElementById("yaaf-widget-styles")) return;
  const style = document.createElement("style");
  style.id = "yaaf-widget-styles";
  style.textContent = `${window.__YAAF_WIDGET_CSS__ ?? ""}\n${WIDGET_CHROME_CSS}`;
  document.head.appendChild(style);
}

function init(opts: YaafWidgetOptions): { destroy: () => void } {
  injectStyles();
  const container = document.createElement("div");
  container.setAttribute("data-yaaf-widget-root", "true");
  document.body.appendChild(container);
  const root: Root = createRoot(container);
  root.render(React.createElement(FloatingWidget, { opts }));
  return {
    destroy: () => {
      root.unmount();
      container.remove();
    },
  };
}

window.YaafWidget = { init };

// Auto-mount if loaded via declarative <script src=".../yaaf-widget.js" data-agent-id="...">
function autoMountFromScript() {
  const script =
    (document.currentScript as HTMLScriptElement | null) ||
    (document.querySelector("script[data-agent-id][data-yaaf-auto], script[src*='yaaf-widget'][data-agent-id]") as HTMLScriptElement | null);
  if (!script) return;
  const agentId = script.dataset.agentId;
  if (!agentId) return;
  const baseUrl =
    script.dataset.baseUrl ||
    (() => {
      try {
        return new URL(script.src, window.location.href).origin;
      } catch {
        return window.location.origin;
      }
    })();
  init({
    baseUrl,
    agentId,
    threadId: script.dataset.threadId,
    endUserId: script.dataset.endUserId,
    token: script.dataset.token,
    theme: (script.dataset.theme as YaafWidgetOptions["theme"]) || "light",
    title: script.dataset.title || "Assistant",
    launcherLabel: script.dataset.launcherLabel,
    position: (script.dataset.position as YaafWidgetOptions["position"]) || "bottom-right",
    defaultOpen: script.dataset.defaultOpen === "true",
    placeholder: script.dataset.placeholder,
  });
}

if (typeof document !== "undefined") {
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", autoMountFromScript, { once: true });
  } else {
    autoMountFromScript();
  }
}
