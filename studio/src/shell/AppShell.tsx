import React, { useEffect, useRef, useState } from "react";
import { Outlet, useNavigate } from "@tanstack/react-router";
import { AlertTriangle, Loader2 } from "lucide-react";
import { YaafApiError } from "@yaaf-ai/react";
import { useMe } from "../api/hooks";
import { API_BASE } from "../api/client";
import { MeProvider } from "../auth";
import { Button, EmptyState } from "../ui";
import { Sidebar } from "./Sidebar";
import { ShellHeader } from "./ShellHeader";
import { CommandPalette } from "./CommandPalette";
import { ShortcutsDialog } from "./ShortcutsDialog";
import { InvitationBanner } from "./InvitationBanner";
import { LimitNotice } from "./LimitNotice";
import { NameOrganization } from "./NameOrganization";
import { NewAgentProvider } from "./NewAgentDialog";
import { ALL_NAV_ITEMS } from "./nav";
import { identifyUser } from "../lib/analytics";
import { friendlyError } from "../lib/errors";
import { ErrorDetails } from "../components/app/ErrorState";

const SIDEBAR_KEY = "yaaf.sidebar";

function isTypingTarget(t: EventTarget | null): boolean {
  if (!(t instanceof HTMLElement)) return false;
  return t.isContentEditable || ["INPUT", "TEXTAREA", "SELECT"].includes(t.tagName) || !!t.closest(".cm-editor");
}

/** Loads the signed-in principal, then renders the console chrome around the active route. */
export const AppShell: React.FC = () => {
  const me = useMe();
  const user = me.data;
  useEffect(() => {
    if (user) void identifyUser(user);
  }, [user]);
  // 401s (from this or any other query) are handled globally in main.tsx: the cached principal is
  // removed and the router goes to /signin. Here we only avoid flashing the console meanwhile.
  const unauthenticated = me.error instanceof YaafApiError && me.error.status === 401;

  if (me.isPending || unauthenticated) {
    return (
      <div className="flex h-full items-center justify-center bg-canvas text-fg-muted" role="status" aria-live="polite">
        <Loader2 className="size-5 animate-spin" aria-hidden />
        <span className="sr-only">Loading Studio…</span>
      </div>
    );
  }
  if (me.isError) {
    return (
      <div className="flex h-full items-center justify-center bg-canvas">
        <EmptyState
          icon={<AlertTriangle />}
          title={friendlyError(me.error).title}
          description={
            <span className="flex flex-col items-center gap-3">
              <span>
                Studio couldn't load your account from <span className="font-mono">{API_BASE}</span>. {friendlyError(me.error).message}
              </span>
              <ErrorDetails details={friendlyError(me.error).details} />
            </span>
          }
          action={
            <Button variant="primary" onClick={() => void me.refetch()}>
              Retry
            </Button>
          }
        />
      </div>
    );
  }

  // Operators can open customers' workspaces, but the name is the customer's to choose.
  if (me.data.isOrgAdmin && !me.data.isOperator && me.data.organization?.namePending) {
    return (
      <MeProvider me={me.data}>
        <NameOrganization />
      </MeProvider>
    );
  }

  return (
    <MeProvider me={me.data}>
      <NewAgentProvider>
        <ShellFrame />
      </NewAgentProvider>
    </MeProvider>
  );
};

const ShellFrame: React.FC = () => {
  const navigate = useNavigate();
  const [collapsed, setCollapsed] = useState(() => localStorage.getItem(SIDEBAR_KEY) === "collapsed");
  const [paletteOpen, setPaletteOpen] = useState(false);
  const [shortcutsOpen, setShortcutsOpen] = useState(false);
  const chord = useRef<number | null>(null);

  useEffect(() => {
    localStorage.setItem(SIDEBAR_KEY, collapsed ? "collapsed" : "expanded");
  }, [collapsed]);

  // Narrow viewports start collapsed.
  useEffect(() => {
    const mq = window.matchMedia("(max-width: 900px)");
    const apply = () => mq.matches && setCollapsed(true);
    apply();
    mq.addEventListener("change", apply);
    return () => mq.removeEventListener("change", apply);
  }, []);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setPaletteOpen((o) => !o);
        return;
      }
      if (e.metaKey || e.ctrlKey || e.altKey || isTypingTarget(e.target)) return;
      if (document.querySelector("[role=dialog]:not([data-state=closed])")) return;
      if (chord.current !== null) {
        const item = ALL_NAV_ITEMS.find((n) => n.key === e.key.toLowerCase());
        window.clearTimeout(chord.current);
        chord.current = null;
        if (item) {
          e.preventDefault();
          void navigate({ to: item.to });
        }
        return;
      }
      if (e.key === "g") {
        chord.current = window.setTimeout(() => (chord.current = null), 1200);
      } else if (e.key === "?") {
        e.preventDefault();
        setShortcutsOpen(true);
      } else if (e.key === "[") {
        e.preventDefault();
        setCollapsed((c) => !c);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [navigate]);

  return (
    <div className="flex h-full min-h-0 bg-canvas text-fg">
      <a
        href="#main"
        className="sr-only z-50 rounded-sm bg-surface px-3 py-2 text-[13px] focus:not-sr-only focus:absolute focus:left-2 focus:top-2"
      >
        Skip to content
      </a>
      <Sidebar
        collapsed={collapsed}
        onToggleCollapsed={() => setCollapsed((c) => !c)}
        onOpenPalette={() => setPaletteOpen(true)}
        onOpenShortcuts={() => setShortcutsOpen(true)}
      />
      <div className="flex min-w-0 flex-1 flex-col">
        <ShellHeader />
        <InvitationBanner />
        <LimitNotice />
        <main id="main" tabIndex={-1} className="min-h-0 min-w-0 flex-1 overflow-hidden focus:outline-none">
          <Outlet />
        </main>
      </div>
      <CommandPalette open={paletteOpen} onOpenChange={setPaletteOpen} onOpenShortcuts={() => setShortcutsOpen(true)} />
      <ShortcutsDialog open={shortcutsOpen} onOpenChange={setShortcutsOpen} />
    </div>
  );
};
