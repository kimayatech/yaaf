import React, { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { LogOut, Sparkles } from "lucide-react";
import { API_BASE, client } from "../api/client";
import { ROLE_LABEL, useCurrentUser } from "../auth";
import {
  Avatar,
  Badge,
  Button,
  Dialog,
  DialogContent,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  Tooltip,
  cn,
  useToast,
} from "../ui";
import { forgetUser } from "../lib/analytics";
import { friendlyMessage } from "../lib/errors";
import { WHATS_NEW, WHATS_NEW_ID } from "./whatsNew";

const SEEN_KEY = "yaaf.whatsNew.seen";

/**
 * Which deployment of yaaf this Studio talks to. VITE_YAAF_ENVIRONMENT names it at build time
 * (e.g. "production", "staging"); otherwise it is derived from the API host.
 */
export function environmentName(fromServer?: string): string {
  // The control plane's YAAF_ENVIRONMENT names the deployment authoritatively.
  if (fromServer?.trim()) return fromServer.trim();
  const fromEnv = (import.meta.env.VITE_YAAF_ENVIRONMENT as string | undefined)?.trim();
  if (fromEnv) return fromEnv;
  try {
    const host = new URL(API_BASE).hostname;
    if (host === "localhost" || host === "::1" || /^127\./.test(host) || host.endsWith(".local")) return "local";
    return host;
  } catch {
    return "unknown";
  }
}

const envTone = (name: string): "danger" | "warning" | "info" => {
  const n = name.toLowerCase();
  if (/^(prod|production)$/.test(n)) return "danger";
  if (/stag|preview|test|qa|dev|local/.test(n)) return n === "local" ? "info" : "warning";
  return "warning";
};

export const EnvironmentIndicator: React.FC<{ className?: string }> = ({ className }) => {
  const me = useCurrentUser();
  const name = environmentName(me.environment);
  return (
    <Tooltip content={`Connected to ${API_BASE}`}>
      <span className={cn("inline-flex", className)} tabIndex={0} data-testid="environment-indicator" aria-label={`Environment: ${name}. Connected to ${API_BASE}`}>
        <Badge tone={envTone(name)} dot className="font-mono">
          {name}
        </Badge>
      </span>
    </Tooltip>
  );
};

const WhatsNew: React.FC = () => {
  const [open, setOpen] = useState(false);
  const [seen, setSeen] = useState(() => {
    try {
      return localStorage.getItem(SEEN_KEY) === WHATS_NEW_ID;
    } catch {
      return true;
    }
  });
  const show = () => {
    setOpen(true);
    setSeen(true);
    try {
      localStorage.setItem(SEEN_KEY, WHATS_NEW_ID);
    } catch {
      // storage unavailable
    }
  };
  return (
    <>
      <Button size="sm" variant="ghost" onClick={show} data-testid="whats-new-btn" aria-label={seen ? "What's new" : "What's new (unread)"}>
        <span className="relative inline-flex">
          <Sparkles />
          {!seen && <span aria-hidden className="absolute -right-0.5 -top-0.5 size-1.5 rounded-full bg-accent" />}
        </span>
        <span className="hidden sm:inline">What's new</span>
      </Button>
      <Dialog open={open} onOpenChange={setOpen}>
        <DialogContent title="What's new in Studio" description="Recent improvements to building, testing and shipping agents." data-testid="whats-new-dialog">
          <ul className="flex flex-col gap-3">
            {WHATS_NEW.map((item) => (
              <li key={item.title} className="flex flex-col gap-0.5">
                <span className="text-[13px] font-medium text-fg">{item.title}</span>
                <span className="text-[13px] text-fg-secondary">{item.body}</span>
              </li>
            ))}
          </ul>
        </DialogContent>
      </Dialog>
    </>
  );
};

const ProfileMenu: React.FC = () => {
  const me = useCurrentUser();
  const qc = useQueryClient();
  const toast = useToast();
  const display = me.name || me.email || me.principal.subject;
  const canSignOut = me.authMethod === "session";
  const signOut = async () => {
    try {
      await client.logout();
      await forgetUser();
      qc.clear();
      window.location.assign("/signin");
    } catch (e) {
      toast({ title: "Couldn't sign out", description: friendlyMessage(e), tone: "danger" });
    }
  };
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <button type="button" data-testid="profile-menu" aria-label={`Profile: ${display}`} className="cursor-pointer rounded-full">
          <Avatar name={display} />
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-64">
        <div className="flex flex-col gap-1.5 px-2 py-2">
          <span className="truncate text-[13px] font-medium text-fg" data-testid="profile-name">
            {display}
          </span>
          <span className="truncate text-xs text-fg-muted" data-testid="profile-email">
            {me.email || "No email on this account"}
          </span>
          <span className="flex items-center gap-1.5">
            <Badge tone="accent" data-testid="profile-role">
              {ROLE_LABEL[me.principal.role]}
            </Badge>
            <span className="truncate text-xs text-fg-muted">{me.workspace.name}</span>
          </span>
        </div>
        <DropdownMenuSeparator />
        <DropdownMenuItem icon={<LogOut />} disabled={!canSignOut} onSelect={() => void signOut()} data-testid="profile-sign-out">
          {canSignOut ? "Sign out" : me.authMethod === "api-key" ? "Signed in with an API key" : "Local mode: no session to sign out of"}
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
};

/** Slim bar above every page: environment, what's new and the profile menu. */
export const ShellHeader: React.FC = () => (
  <header className="flex h-10 shrink-0 items-center justify-end gap-2 border-b border-line bg-surface px-3" data-testid="shell-header">
    <EnvironmentIndicator className="mr-auto" />
    <WhatsNew />
    <ProfileMenu />
  </header>
);
