import React, { useState } from "react";
import { Link, useRouterState } from "@tanstack/react-router";
import type { HarnessName } from "@yaaf-ai/react";
import {
  BookOpen,
  Building2,
  Check,
  ChevronsUpDown,
  Keyboard,
  LogOut,
  Monitor,
  Moon,
  PanelLeftClose,
  PanelLeftOpen,
  Plus,
  Search,
  Settings,
  Sun,
} from "lucide-react";
import { useQueryClient } from "@tanstack/react-query";
import { client, selectWorkspace } from "../api/client";
import { useApprovals, useCreateWorkspace, useHealth, useMe, useWorkspaces } from "../api/hooks";
import { accountStatusText, openAccountPage } from "../lib/account";
import { friendlyMessage } from "../lib/errors";
import { HARNESS_DEFAULT_MODEL, HARNESS_LABEL } from "../lib/format";
import { ROLE_LABEL, useCan, useCurrentUser, useIsOperator } from "../auth";
import { useTheme, type ThemePreference } from "../theme";
import {
  Avatar,
  Badge,
  Button,
  Dialog,
  DialogContent,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  Field,
  Input,
  Kbd,
  Select,
  Tooltip,
  cn,
  useToast,
} from "../ui";
import { DOCS } from "./docs";
import { NAV } from "./nav";
import { useSignOut } from "./useSignOut";
import { useSwitchWorkspace } from "./useSwitchWorkspace";

export interface SidebarProps {
  collapsed: boolean;
  onToggleCollapsed: () => void;
  onOpenPalette: () => void;
  onOpenShortcuts: () => void;
}

function isActive(pathname: string, to: string): boolean {
  if (to === "/") return pathname === "/";
  return pathname === to || pathname.startsWith(to + "/");
}

export const Sidebar: React.FC<SidebarProps> = ({ collapsed, onToggleCollapsed, onOpenPalette, onOpenShortcuts }) => {
  const pathname = useRouterState({ select: (s) => s.location.pathname });
  const can = useCan();
  const waiting = useApprovals(can("developer")).data?.length ?? 0;

  return (
    <aside
      aria-label="Primary"
      data-collapsed={collapsed}
      className={cn(
        "flex h-full shrink-0 flex-col border-r border-line bg-canvas transition-[width] duration-[var(--yaaf-duration-base)]",
        collapsed ? "w-14" : "w-60",
      )}
    >
      <div className={cn("flex h-14 items-center gap-2 border-b border-line-subtle", collapsed ? "justify-center px-2" : "px-3")}>
        <WorkspaceSwitcher collapsed={collapsed} />
      </div>

      <div className={cn("px-2 pt-3", collapsed && "flex justify-center")}>
        {collapsed ? (
          <Tooltip content="Search" shortcut="⌘K" side="right">
            <button
              type="button"
              onClick={onOpenPalette}
              aria-label="Search"
              className="flex size-9 cursor-pointer items-center justify-center rounded-sm text-fg-muted hover:bg-subtle hover:text-fg"
            >
              <Search className="size-4" />
            </button>
          </Tooltip>
        ) : (
          <button
            type="button"
            onClick={onOpenPalette}
            data-testid="open-command-palette"
            className="flex h-8 w-full cursor-pointer items-center gap-2 rounded-sm border border-line bg-surface px-2.5 text-[13px] text-fg-muted shadow-sm hover:border-line-strong"
          >
            <Search className="size-4" />
            <span className="flex-1 text-left">Search</span>
            <Kbd>⌘K</Kbd>
          </button>
        )}
      </div>

      <nav aria-label="Main navigation" className="min-h-0 flex-1 overflow-y-auto px-2 py-3">
        {NAV.map((section, i) => (
          <div key={i} className={cn(i > 0 && "mt-4")}>
            {section.label && !collapsed && (
              <div className="px-2 pb-1 text-[11px] font-medium uppercase tracking-wide text-fg-subtle">{section.label}</div>
            )}
            {section.label && collapsed && i > 0 && <div className="mx-2 mb-2 h-px bg-line-subtle" />}
            <ul className="flex flex-col gap-0.5">
              {section.items
                .filter((item) => !item.minRole || can(item.minRole))
                .map((item) => {
                  const active = isActive(pathname, item.to);
                  const Icon = item.icon;
                  const link = (
                    <Link
                      to={item.to}
                      data-testid={item.testId}
                      aria-current={active ? "page" : undefined}
                      aria-label={collapsed ? item.label : undefined}
                      className={cn(
                        "relative flex h-8 items-center gap-2.5 rounded-sm text-[13px] font-medium transition-colors",
                        collapsed ? "justify-center" : "px-2",
                        active ? "bg-accent-subtle text-accent-text" : "text-fg-secondary hover:bg-subtle hover:text-fg",
                      )}
                    >
                      <Icon className="size-4 shrink-0" />
                      {!collapsed && <span className="truncate">{item.label}</span>}
                      {item.count === "approvals" && waiting > 0 && (
                        <span
                          className={cn(
                            "rounded-full bg-accent px-1.5 text-[11px] font-semibold leading-4 text-on-accent",
                            collapsed ? "absolute right-1 top-0.5" : "ml-auto",
                          )}
                          data-testid="nav-approvals-count"
                          aria-label={`${waiting} waiting`}
                        >
                          {waiting}
                        </span>
                      )}
                    </Link>
                  );
                  return (
                    <li key={item.to}>
                      {collapsed ? (
                        <Tooltip content={item.label} side="right" shortcut={item.key ? `G ${item.key.toUpperCase()}` : undefined}>
                          {link}
                        </Tooltip>
                      ) : (
                        link
                      )}
                    </li>
                  );
                })}
              {section.label === "Admin" && <AccountNavItem collapsed={collapsed} />}
            </ul>
          </div>
        ))}
      </nav>

      <div className="flex flex-col gap-1 border-t border-line-subtle p-2">
        <RuntimeStatus collapsed={collapsed} />
        <div className={cn("flex items-center gap-1", collapsed ? "flex-col" : "justify-between")}>
          <UserMenu collapsed={collapsed} onOpenShortcuts={onOpenShortcuts} />
          <Tooltip content={collapsed ? "Expand sidebar" : "Collapse sidebar"} side="right" shortcut="[">
            <button
              type="button"
              onClick={onToggleCollapsed}
              aria-label={collapsed ? "Expand sidebar" : "Collapse sidebar"}
              data-testid="sidebar-toggle"
              className="flex size-8 shrink-0 cursor-pointer items-center justify-center rounded-sm text-fg-muted hover:bg-subtle hover:text-fg"
            >
              {collapsed ? <PanelLeftOpen className="size-4" /> : <PanelLeftClose className="size-4" />}
            </button>
          </Tooltip>
        </div>
      </div>
    </aside>
  );
};

const RuntimeStatus: React.FC<{ collapsed: boolean }> = ({ collapsed }) => {
  const health = useHealth();
  const ok = health.data?.status === "ok";
  const label = health.isError ? "Control plane unreachable" : ok ? `Runtime: ${health.data?.driver}` : "Connecting…";
  const dot = (
    <span
      aria-hidden
      className={cn("size-2 shrink-0 rounded-full", health.isError ? "bg-danger" : ok ? "bg-success" : "bg-warning")}
    />
  );
  if (collapsed) {
    return (
      <Tooltip content={label} side="right">
        <span className="flex h-6 items-center justify-center" role="status" aria-label={label}>
          {dot}
        </span>
      </Tooltip>
    );
  }
  return (
    <div role="status" className="flex h-6 items-center gap-2 px-2 text-xs text-fg-muted" data-testid="runtime-status">
      {dot}
      <span className="truncate font-mono">{label}</span>
    </div>
  );
};

const WorkspaceSwitcher: React.FC<{ collapsed: boolean }> = ({ collapsed }) => {
  const me = useCurrentUser();
  const meQuery = useMe();
  const can = useCan();
  const isAdmin = can("admin");
  // Admins of one workspace in an organization can't add others; its primary admins can.
  const canCreate = isAdmin && me.isOrgAdmin !== false;
  const workspaces = useWorkspaces();
  const qc = useQueryClient();
  const [createOpen, setCreateOpen] = useState(false);
  const others = (workspaces.data ?? []).filter((w) => !w.current && w.id !== me.workspace.id);

  // A remembered workspace the server no longer lets us use: /v1/me falls back to our own,
  // so forget the stale choice once /v1/me has settled (never mid-switch while refetching).
  const selected = client.selectedWorkspace();
  React.useEffect(() => {
    if (!meQuery.isFetching && !meQuery.isPending && selected && selected !== me.workspace.id) {
      selectWorkspace(undefined);
      void qc.resetQueries();
    }
  }, [meQuery.isFetching, meQuery.isPending, selected, me.workspace.id, qc]);

  const switchTo = useSwitchWorkspace();
  const mark = (
    <span className="flex size-7 shrink-0 items-center justify-center rounded-sm bg-accent font-mono text-sm font-semibold text-on-accent">
      y
    </span>
  );
  const label = (
    <span className="flex min-w-0 flex-1 flex-col leading-tight">
      <span className="truncate text-[13px] font-semibold text-fg">{me.workspace.name}</span>
      <span className="truncate text-[11px] text-fg-muted">{me.organization?.name ?? "yaaf Studio"} · {ROLE_LABEL[me.principal.role]}</span>
    </span>
  );

  // Non-admins with a single workspace have nothing to switch to or create: show the static badge.
  if (others.length === 0 && !isAdmin) {
    return (
      <div
        data-testid="workspace-switcher"
        aria-label={`Workspace: ${me.workspace.name}`}
        className={cn("flex min-w-0 items-center gap-2", collapsed ? "p-1" : "h-10 w-full px-1.5")}
        title={collapsed ? me.workspace.name : undefined}
      >
        {mark}
        {!collapsed && label}
      </div>
    );
  }

  return (
    <>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <button
            type="button"
            data-testid="workspace-switcher"
            aria-label={`Workspace: ${me.workspace.name}`}
            className={cn(
              "flex min-w-0 cursor-pointer items-center gap-2 rounded-sm text-left hover:bg-subtle",
              collapsed ? "p-1" : "h-10 w-full px-1.5",
            )}
          >
            {mark}
            {!collapsed && (
              <>
                {label}
                <ChevronsUpDown className="size-3.5 shrink-0 text-fg-muted" />
              </>
            )}
          </button>
        </DropdownMenuTrigger>
        <DropdownMenuContent className="w-64">
          <DropdownMenuLabel>Workspaces</DropdownMenuLabel>
          <DropdownMenuItem icon={<Check />}>
            <span className="flex flex-col">
              <span>{me.workspace.name}</span>
              <span className="text-xs text-fg-muted">
                {me.workspace.id} · {ROLE_LABEL[me.principal.role]}
              </span>
            </span>
          </DropdownMenuItem>
          {others.map((w) => (
            <DropdownMenuItem key={w.id} data-testid={`workspace-option-${w.id}`} onSelect={() => void switchTo(w.id)}>
              <span className="flex flex-col">
                <span>{w.name}</span>
                <span className="text-xs text-fg-muted">
                  {w.id} · {ROLE_LABEL[w.role]}
                </span>
              </span>
            </DropdownMenuItem>
          ))}
          <DropdownMenuSeparator />
          {canCreate && (
            <DropdownMenuItem icon={<Plus />} onSelect={() => setCreateOpen(true)} data-testid="new-workspace-btn">
              New workspace
            </DropdownMenuItem>
          )}
          <DropdownMenuItem icon={<Settings />} asChild>
            <Link to="/settings">Workspace settings</Link>
          </DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
      <CreateWorkspaceDialog
        open={createOpen}
        onClose={() => setCreateOpen(false)}
        onCreated={(id) => void switchTo(id)}
      />
    </>
  );
};

function slugifyId(name: string): string {
  return name
    .toLowerCase()
    .trim()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 48);
}

const CreateWorkspaceDialog: React.FC<{ open: boolean; onClose: () => void; onCreated: (id: string) => void }> = ({
  open,
  onClose,
  onCreated,
}) => {
  const isOperator = useIsOperator();
  const createWs = useCreateWorkspace();
  const toast = useToast();
  const [name, setName] = useState("");
  const [id, setId] = useState("");
  const [idTouched, setIdTouched] = useState(false);
  const [harness, setHarness] = useState<HarnessName>("claude-agent-sdk");
  const [model, setModel] = useState(HARNESS_DEFAULT_MODEL["claude-agent-sdk"]);

  const effectiveId = idTouched ? id : slugifyId(name);
  const valid = name.trim().length > 0 && (!isOperator || /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/.test(effectiveId));

  const reset = () => {
    setName("");
    setId("");
    setIdTouched(false);
    setHarness("claude-agent-sdk");
    setModel(HARNESS_DEFAULT_MODEL["claude-agent-sdk"]);
  };

  const close = () => {
    reset();
    onClose();
  };

  const submit = () => {
    if (!valid) return;
    createWs.mutate(
      {
        name: name.trim(),
        ...(isOperator ? { id: effectiveId } : {}),
        defaultHarness: harness,
        defaultModel: model.trim(),
      },
      {
        onSuccess: (ws) => {
          toast({ title: `Created workspace ${ws.name}`, tone: "success" });
          close();
          onCreated(ws.id);
        },
        onError: (e) => toast({ title: "Couldn't create workspace", description: friendlyMessage(e), tone: "danger" }),
      },
    );
  };

  return (
    <Dialog open={open} onOpenChange={(o) => !o && close()}>
      <DialogContent
        title="New workspace"
        description="Each workspace has its own agents, threads, runs, usage and audit log. Use one per team or customer."
        data-testid="create-workspace-dialog"
        footer={
          <>
            <Button onClick={close}>Cancel</Button>
            <Button
              variant="primary"
              disabled={!valid}
              loading={createWs.isPending}
              onClick={submit}
              data-testid="create-workspace-submit"
            >
              Create workspace
            </Button>
          </>
        }
      >
        <form
          className="flex flex-col gap-4"
          onSubmit={(e) => {
            e.preventDefault();
            submit();
          }}
        >
          <Field label="Workspace name" htmlFor="new-ws-name">
            <Input
              id="new-ws-name"
              data-testid="new-workspace-name"
              placeholder="Acme Engineering"
              value={name}
              onChange={(e) => setName(e.target.value)}
            />
          </Field>
          {isOperator && (
            <Field label="Workspace ID" htmlFor="new-ws-id" hint="API calls name the workspace with this ID, in the X-Yaaf-Workspace header.">
              <Input
                id="new-ws-id"
                data-testid="new-workspace-id"
                className="font-mono"
                placeholder="acme-engineering"
                value={effectiveId}
                onChange={(e) => {
                  setIdTouched(true);
                  setId(e.target.value);
                }}
              />
            </Field>
          )}
          <div className="grid gap-4 md:grid-cols-2">
            <Field label="Default harness" htmlFor="new-ws-harness">
              <Select
                id="new-ws-harness"
                value={harness}
                onChange={(e) => {
                  const h = e.target.value as HarnessName;
                  setHarness(h);
                  setModel(HARNESS_DEFAULT_MODEL[h]);
                }}
              >
                {Object.entries(HARNESS_LABEL).map(([h, l]) => (
                  <option key={h} value={h}>
                    {l}
                  </option>
                ))}
              </Select>
            </Field>
            <Field label="Default model" htmlFor="new-ws-model">
              <Input id="new-ws-model" className="font-mono" value={model} onChange={(e) => setModel(e.target.value)} />
            </Field>
          </div>
        </form>
      </DialogContent>
    </Dialog>
  );
};

function useOpenAccount(): () => void {
  const me = useCurrentUser();
  const toast = useToast();
  return () =>
    void openAccountPage(me.orgId ?? "").catch((e) =>
      toast({ title: `Couldn't open ${me.accountPage}`, description: friendlyMessage(e), tone: "danger" }),
    );
}

/** The operator's account page, for those who may open it, with the note the operator put on it. */
const AccountNavItem: React.FC<{ collapsed: boolean }> = ({ collapsed }) => {
  const { accountPage, organization } = useCurrentUser();
  const open = useOpenAccount();
  if (!accountPage) return null;
  const status = organization?.account ? accountStatusText(organization.account) : "";
  const button = (
    <button
      type="button"
      onClick={open}
      data-testid="nav-account"
      aria-label={collapsed ? accountPage : undefined}
      className={cn(
        "flex h-8 w-full cursor-pointer items-center gap-2.5 rounded-sm text-[13px] font-medium text-fg-secondary transition-colors hover:bg-subtle hover:text-fg",
        collapsed ? "justify-center" : "px-2",
      )}
    >
      <Building2 className="size-4 shrink-0" />
      {!collapsed && <span className="shrink-0">{accountPage}</span>}
      {!collapsed && status && (
        <span className="ml-auto truncate text-[11px] font-normal text-fg-muted" title={status}>
          {status}
        </span>
      )}
    </button>
  );
  return (
    <li>
      {collapsed ? (
        <Tooltip content={status ? `${accountPage}: ${status}` : accountPage} side="right">
          {button}
        </Tooltip>
      ) : (
        button
      )}
    </li>
  );
};

const UserMenu: React.FC<{ collapsed: boolean; onOpenShortcuts: () => void }> = ({ collapsed, onOpenShortcuts }) => {
  const me = useCurrentUser();
  const { preference, setPreference, theme } = useTheme();
  const display = me.name || me.email || me.principal.subject;
  const method =
    me.authMethod === "session" ? "Signed in with SSO" : me.authMethod === "api-key" ? "API key" : "Local development mode";

  const openAccount = useOpenAccount();
  const signOut = useSignOut();

  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <button
          type="button"
          data-testid="user-menu"
          aria-label={`Account: ${display}`}
          className={cn(
            "flex min-w-0 cursor-pointer items-center gap-2 rounded-sm hover:bg-subtle",
            collapsed ? "p-0.5" : "h-9 flex-1 px-1.5",
          )}
        >
          <Avatar name={display} />
          {!collapsed && (
            <span className="flex min-w-0 flex-col text-left leading-tight">
              <span className="truncate text-[13px] font-medium text-fg">{display}</span>
              <span className="truncate text-[11px] text-fg-muted">{me.email || method}</span>
            </span>
          )}
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent side="top" align="start" className="w-64">
        <div className="flex items-center gap-2.5 px-2 py-2">
          <Avatar name={display} className="size-8" />
          <div className="flex min-w-0 flex-col">
            <span className="truncate text-[13px] font-medium text-fg">{display}</span>
            <span className="truncate text-xs text-fg-muted">{me.email || me.principal.subject}</span>
          </div>
        </div>
        <div className="flex items-center gap-1.5 px-2 pb-2">
          <Badge>{ROLE_LABEL[me.principal.role]}</Badge>
          <Badge tone="outline">{method}</Badge>
        </div>
        <DropdownMenuSeparator />
        <DropdownMenuLabel>Theme</DropdownMenuLabel>
        <DropdownMenuRadioGroup value={preference} onValueChange={(v) => setPreference(v as ThemePreference)}>
          <DropdownMenuRadioItem value="light" data-testid="theme-light">
            <span className="flex items-center gap-2">
              <Sun className="size-4 text-fg-muted" /> Light
            </span>
          </DropdownMenuRadioItem>
          <DropdownMenuRadioItem value="dark" data-testid="theme-dark">
            <span className="flex items-center gap-2">
              <Moon className="size-4 text-fg-muted" /> Dark
            </span>
          </DropdownMenuRadioItem>
          <DropdownMenuRadioItem value="system" data-testid="theme-system">
            <span className="flex items-center gap-2">
              <Monitor className="size-4 text-fg-muted" /> System ({theme})
            </span>
          </DropdownMenuRadioItem>
        </DropdownMenuRadioGroup>
        <DropdownMenuSeparator />
        {me.accountPage && (
          <DropdownMenuItem icon={<Building2 />} onSelect={openAccount} data-testid="account-page">
            {me.accountPage}
          </DropdownMenuItem>
        )}
        <DropdownMenuItem icon={<Keyboard />} shortcut="?" onSelect={onOpenShortcuts}>
          Keyboard shortcuts
        </DropdownMenuItem>
        <DropdownMenuItem icon={<BookOpen />} asChild>
          <a href={DOCS.home} target="_blank" rel="noreferrer">
            Documentation
          </a>
        </DropdownMenuItem>
        {me.authMethod === "session" && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem icon={<LogOut />} onSelect={() => void signOut()} data-testid="sign-out">
              Sign out
            </DropdownMenuItem>
          </>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
};
