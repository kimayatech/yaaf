import React from "react";
import { Command } from "cmdk";
import { Dialog as D } from "radix-ui";
import { useNavigate } from "@tanstack/react-router";
import { BookOpen, Bot, Moon, Plus, Sun, Keyboard, CornerDownRight } from "lucide-react";
import { DOCS } from "./docs";
import { useAgents } from "../api/hooks";
import { useCan } from "../auth";
import { useTheme } from "../theme";
import { Kbd, useOpening } from "../ui";
import { ALL_NAV_ITEMS } from "./nav";
import { useNewAgent } from "./NewAgentDialog";

// Tabs inside pages, so they can be found by name.
const PAGE_TABS: { label: string; to: string; tab?: string; keywords: string; minRole?: "developer" | "admin" }[] = [
  { label: "Developers › API keys", to: "/developers", tab: "keys", keywords: "api key create token", minRole: "admin" },
  { label: "Developers › Embed", to: "/developers", tab: "embed", keywords: "embed react snippet end-user token" },
  { label: "Developers › Webhooks", to: "/developers", tab: "webhooks", keywords: "webhook events signing", minRole: "admin" },
  { label: "Developers › Trace export", to: "/developers", tab: "traces", keywords: "opentelemetry otel otlp traces observability collector", minRole: "admin" },
  { label: "Developers › Docs & clients", to: "/developers", tab: "docs", keywords: "docs openapi cli python sdk" },
  { label: "Integrations › Model providers", to: "/integrations", tab: "models", keywords: "model key anthropic openai gemini provider" },
  { label: "Integrations › MCP servers", to: "/integrations", tab: "mcp", keywords: "mcp tools server" },
  { label: "Integrations › Tool rules", to: "/integrations", tab: "governance", keywords: "policy governance approve block allow" },
  { label: "Integrations › OAuth providers", to: "/integrations", tab: "oauth", keywords: "oauth app connect" },
  { label: "Integrations › Workspace secrets", to: "/integrations", tab: "secrets", keywords: "secret vault", minRole: "developer" },
  { label: "Settings › Limits & budget", to: "/settings", tab: "limits", keywords: "rate limit budget spend cost quota" },
  { label: "Settings › Authentication", to: "/settings", tab: "auth", keywords: "sso oidc saml sign-in" },
];

const DOC_ITEMS = [
  { label: "Getting started", href: DOCS.gettingStarted },
  { label: "API reference (OpenAPI)", href: DOCS.openapi },
  { label: "Events & webhooks", href: DOCS.events },
  { label: "Agent spec reference", href: DOCS.agentSpec },
];

export const CommandPalette: React.FC<{ open: boolean; onOpenChange: (o: boolean) => void; onOpenShortcuts: () => void }> = ({
  open,
  onOpenChange,
  onOpenShortcuts,
}) => {
  const navigate = useNavigate();
  const can = useCan();
  const agents = useAgents();
  const newAgent = useNewAgent();
  const { theme, setPreference } = useTheme();

  const opening = useOpening(open);

  const run = (fn: () => void) => {
    onOpenChange(false);
    fn();
  };

  const item =
    "flex h-9 cursor-pointer items-center gap-2.5 rounded-sm px-2.5 text-[13px] text-fg-secondary data-[selected=true]:bg-subtle data-[selected=true]:text-fg [&_svg]:size-4 [&_svg]:text-fg-muted";
  const group =
    "px-1.5 [&_[cmdk-group-heading]]:px-2 [&_[cmdk-group-heading]]:pb-1 [&_[cmdk-group-heading]]:pt-2 [&_[cmdk-group-heading]]:text-[11px] [&_[cmdk-group-heading]]:font-medium [&_[cmdk-group-heading]]:uppercase [&_[cmdk-group-heading]]:tracking-wide [&_[cmdk-group-heading]]:text-fg-subtle";

  return (
    <D.Root open={open} onOpenChange={onOpenChange}>
      <D.Portal key={opening}>
        <D.Overlay className="fixed inset-0 z-[var(--yaaf-z-modal)] bg-[var(--yaaf-scrim)] data-[state=open]:animate-fade-in data-[state=closed]:animate-fade-out data-[state=closed]:pointer-events-none!" />
        <D.Content
          inert={!open}
          className="fixed left-1/2 top-[12vh] z-[var(--yaaf-z-modal)] w-[min(640px,calc(100vw-2rem))] -translate-x-1/2 overflow-hidden rounded-md border border-line bg-surface shadow-overlay data-[state=open]:animate-pop-in data-[state=closed]:animate-pop-out data-[state=closed]:pointer-events-none! focus:outline-none"
          data-testid="command-palette"
        >
          <D.Title className="sr-only">Command palette</D.Title>
          <D.Description className="sr-only">Search pages, agents and actions</D.Description>
          <Command label="Command palette" loop>
            <Command.Input
              autoFocus
              placeholder="Search agents, pages and actions…"
              data-testid="command-input"
              className="h-12 w-full border-b border-line-subtle bg-transparent px-4 text-sm text-fg placeholder:text-fg-subtle focus:outline-none"
            />
            <Command.List className="max-h-[min(420px,60vh)] overflow-y-auto pb-2">
              <Command.Empty className="px-4 py-8 text-center text-[13px] text-fg-muted">No results.</Command.Empty>
              {(agents.data?.length ?? 0) > 0 && (
                <Command.Group heading="Agents" className={group}>
                  {agents.data!.map((a) => {
                    const spec = a.versions[String(a.latestVersion)];
                    return (
                      <Command.Item
                        key={a.id}
                        value={`agent ${spec?.metadata.name ?? a.id} ${a.id}`}
                        className={item}
                        onSelect={() => run(() => void navigate({ to: "/agents/$agentId/build", params: { agentId: a.id } }))}
                      >
                        <Bot />
                        <span className="flex-1 truncate">{spec?.metadata.name ?? a.id}</span>
                        <span className="font-mono text-[11px] text-fg-subtle">v{a.latestVersion}</span>
                      </Command.Item>
                    );
                  })}
                </Command.Group>
              )}
              <Command.Group heading="Go to" className={group}>
                {ALL_NAV_ITEMS.filter((n) => !n.minRole || can(n.minRole)).map((n) => {
                  const Icon = n.icon;
                  return (
                    <Command.Item key={n.to} value={`go ${n.label}`} className={item} onSelect={() => run(() => void navigate({ to: n.to }))}>
                      <Icon />
                      <span className="flex-1">{n.label}</span>
                      {n.key && <Kbd>G {n.key.toUpperCase()}</Kbd>}
                    </Command.Item>
                  );
                })}
              </Command.Group>
              <Command.Group heading="Settings & tools" className={group}>
                {PAGE_TABS.filter((t) => !t.minRole || can(t.minRole)).map((t) => (
                  <Command.Item
                    key={t.label}
                    value={`tab ${t.label} ${t.keywords}`}
                    className={item}
                    onSelect={() => run(() => void navigate({ to: t.to, search: t.tab ? { tab: t.tab } : {} } as never))}
                  >
                    <CornerDownRight />
                    <span className="flex-1">{t.label}</span>
                  </Command.Item>
                ))}
              </Command.Group>
              <Command.Group heading="Docs" className={group}>
                {DOC_ITEMS.map((d) => (
                  <Command.Item key={d.label} value={`docs ${d.label}`} className={item} onSelect={() => run(() => window.open(d.href, "_blank", "noopener"))}>
                    <BookOpen />
                    <span className="flex-1">{d.label}</span>
                  </Command.Item>
                ))}
              </Command.Group>
              <Command.Group heading="Actions" className={group}>
                {can("developer") && (
                  <Command.Item value="action new agent create" className={item} onSelect={() => run(newAgent)}>
                    <Plus />
                    <span className="flex-1">New agent</span>
                  </Command.Item>
                )}
                <Command.Item
                  value="action toggle theme dark light"
                  className={item}
                  onSelect={() => run(() => setPreference(theme === "dark" ? "light" : "dark"))}
                >
                  {theme === "dark" ? <Sun /> : <Moon />}
                  <span className="flex-1">Switch to {theme === "dark" ? "light" : "dark"} theme</span>
                </Command.Item>
                <Command.Item value="action keyboard shortcuts help" className={item} onSelect={() => run(onOpenShortcuts)}>
                  <Keyboard />
                  <span className="flex-1">Keyboard shortcuts</span>
                  <Kbd>?</Kbd>
                </Command.Item>
              </Command.Group>
            </Command.List>
          </Command>
        </D.Content>
      </D.Portal>
    </D.Root>
  );
};
