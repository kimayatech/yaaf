import React, { useMemo } from "react";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import type { AgentRecord } from "@yaaf-ai/react";
import { Archive, ArchiveRestore, Bot, ExternalLink, LayoutGrid, List, MoreHorizontal, Plus, Search } from "lucide-react";
import { activeSpecOf, useAgents, useArchiveAgent } from "../api/hooks";
import { useCan } from "../auth";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { useNewAgent } from "../shell/NewAgentDialog";
import {
  Badge,
  Button,
  DataTable,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  EmptyState,
  HarnessBadge,
  IconButton,
  Input,
  Segmented,
  Select,
  Skeleton,
  Switch,
  useToast,
  type ColumnDef,
} from "../ui";
import { HARNESS_LABEL, relativeTime } from "../lib/format";
import { friendlyMessage } from "../lib/errors";
import { EnvBadges, RoleGate } from "../components/app/common";
import { ErrorState, RefreshError, tableError } from "../components/app/ErrorState";

/** Latest spec of an agent, tolerant of records with missing sections. */
const specOf = (a: AgentRecord) => activeSpecOf(a) ?? ({} as Partial<ReturnType<typeof activeSpecOf>>);
const nameOf = (a: AgentRecord) => specOf(a).metadata?.name || a.id;
const harnessOf = (a: AgentRecord) => specOf(a).runtime?.harness ?? "";
const modelOf = (a: AgentRecord) => specOf(a).runtime?.model ?? "";

export const AgentsPage: React.FC = () => {
  const search = useSearch({ from: "/shell/agents" });
  const navigate = useNavigate({ from: "/agents" });
  const can = useCan();
  const newAgent = useNewAgent();
  const agents = useAgents(!!search.archived);
  const q = (search.q ?? "").toLowerCase();
  const view = search.view ?? "table";
  const setSearch = (patch: Partial<typeof search>) => void navigate({ search: { ...search, ...patch }, replace: true });

  const envNames = useMemo(() => {
    const set = new Set<string>(["dev", "prod"]);
    for (const a of agents.data ?? []) for (const e of Object.keys(a.environments ?? {})) set.add(e);
    return [...set];
  }, [agents.data]);

  const rows = useMemo(
    () =>
      (agents.data ?? []).filter((a) => {
        if (search.harness && harnessOf(a) !== search.harness) return false;
        if (search.env === "none" && Object.values(a.environments ?? {}).some(Boolean)) return false;
        if (search.env && search.env !== "none" && !a.environments?.[search.env]) return false;
        if (!q) return true;
        const s = specOf(a);
        return [a.id, s.metadata?.name ?? "", s.metadata?.description ?? "", modelOf(a), harnessOf(a)].some((v) => v.toLowerCase().includes(q));
      }),
    [agents.data, q, search.harness, search.env],
  );
  const filtered = !!(q || search.harness || search.env);

  const columns = useMemo<ColumnDef<AgentRecord>[]>(
    () => [
      {
        id: "name",
        header: "Name",
        accessorFn: (a) => nameOf(a),
        cell: ({ row }) => {
          const s = specOf(row.original);
          return (
            <div className="flex min-w-0 flex-col">
              <span className="flex items-center gap-2 font-medium text-fg">
                {nameOf(row.original)}
                {row.original.archived && <Badge tone="warning">Archived</Badge>}
              </span>
              <span className="truncate text-xs text-fg-muted">{s.metadata?.description || row.original.id}</span>
            </div>
          );
        },
      },
      {
        id: "harness",
        header: "Harness",
        accessorFn: (a) => harnessOf(a),
        cell: ({ getValue }) => <HarnessBadge harness={getValue<string>()} />,
      },
      {
        id: "model",
        header: "Model",
        accessorFn: (a) => modelOf(a),
        cell: ({ getValue }) => <span className="font-mono text-xs">{getValue<string>()}</span>,
      },
      {
        id: "version",
        header: "Latest",
        accessorKey: "latestVersion",
        meta: { align: "right" },
        cell: ({ getValue }) => <span className="font-mono text-xs">v{getValue<number>()}</span>,
      },
      { id: "envs", header: "Deployed", enableSorting: false, cell: ({ row }) => <EnvBadges agent={row.original} /> },
      {
        id: "updated",
        header: "Updated",
        accessorKey: "updatedAt",
        cell: ({ getValue }) => <span className="text-xs text-fg-muted">{relativeTime(getValue<string>())}</span>,
      },
      {
        id: "actions",
        header: () => <span className="sr-only">Actions</span>,
        enableSorting: false,
        enableHiding: false,
        cell: ({ row }) => <RowActions agent={row.original} />,
      },
    ],
    [],
  );

  const toolbar = (
    <div className="flex flex-1 flex-wrap items-center gap-2">
      <div className="relative w-full max-w-xs">
        <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-fg-muted" />
        <Input
          aria-label="Search agents"
          placeholder="Search by name, model or id"
          className="pl-8"
          value={search.q ?? ""}
          data-testid="agents-search"
          onChange={(e) => setSearch({ q: e.target.value || undefined })}
        />
      </div>
      <Select aria-label="Harness" className="w-48" value={search.harness ?? ""} data-testid="agents-harness-filter" onChange={(e) => setSearch({ harness: e.target.value || undefined })}>
        <option value="">Any harness</option>
        {Object.entries(HARNESS_LABEL).map(([h, l]) => (
          <option key={h} value={h}>
            {l}
          </option>
        ))}
      </Select>
      <Select aria-label="Environment" className="w-44" value={search.env ?? ""} data-testid="agents-env-filter" onChange={(e) => setSearch({ env: e.target.value || undefined })}>
        <option value="">Any environment</option>
        {envNames.map((e) => (
          <option key={e} value={e}>
            Deployed to {e}
          </option>
        ))}
        <option value="none">Not deployed</option>
      </Select>
      <label className="flex items-center gap-2 text-[13px] text-fg-secondary">
        <Switch checked={!!search.archived} onCheckedChange={(v) => setSearch({ archived: v || undefined })} aria-label="Show archived" />
        Show archived
      </label>
      <Segmented
        label="Layout"
        className="ml-auto"
        value={view}
        onChange={(v) => setSearch({ view: v === "grid" ? "grid" : undefined })}
        options={[
          { value: "table", label: "Table", icon: <List />, testId: "agents-view-table" },
          { value: "grid", label: "Grid", icon: <LayoutGrid />, testId: "agents-view-grid" },
        ]}
      />
    </div>
  );

  const empty = filtered ? (
    <EmptyState
      icon={<Search />}
      title="No matching agents"
      description={q ? `Nothing matches "${search.q}" with these filters.` : "No agents match these filters."}
      action={
        <Button onClick={() => setSearch({ q: undefined, harness: undefined, env: undefined })} data-testid="agents-clear-filters">
          Clear filters
        </Button>
      }
    />
  ) : (
    <EmptyState
      icon={<Bot />}
      title="No agents yet"
      description="Create an agent from a template. You can switch harness and model at any time without losing threads."
      action={
        can("developer") ? (
          <Button variant="primary" onClick={newAgent}>
            <Plus /> New agent
          </Button>
        ) : undefined
      }
    />
  );

  return (
    <Page>
      <PageHeader
        title="Agents"
        description="Each publish creates a version you can test, compare and deploy."
        actions={
          <RoleGate min="developer">
            <Button variant="primary" onClick={newAgent} data-testid="new-agent-btn">
              <Plus /> New agent
            </Button>
          </RoleGate>
        }
      />
      <PageBody wide>
        {view === "table" ? (
          <>
            <RefreshError q={agents} what="agents" />
            <DataTable
              aria-label="Agents"
              columns={columns}
              data={rows}
              loading={agents.isPending}
              error={tableError(agents, "agents")}
              getRowId={(a) => a.id}
              rowTestId="agent-row"
              initialSorting={[{ id: "updated", desc: true }]}
              onRowClick={(a) => void navigate({ to: "/agents/$agentId/build", params: { agentId: a.id } })}
              toolbar={toolbar}
              empty={empty}
            />
          </>
        ) : (
          <div className="flex flex-col gap-3">
            <div className="flex flex-wrap items-center gap-2">{toolbar}</div>
            <RefreshError q={agents} what="agents" />
            {agents.isPending ? (
              <div className="grid gap-4 sm:grid-cols-2 xl:grid-cols-3">
                {Array.from({ length: 6 }).map((_, i) => (
                  <Skeleton key={i} className="h-36" />
                ))}
              </div>
            ) : agents.isError && !agents.data ? (
              <div className="rounded-md border border-line bg-surface">
                <ErrorState error={agents.error} what="agents" onRetry={() => void agents.refetch()} retrying={agents.isFetching} />
              </div>
            ) : rows.length === 0 ? (
              <div className="rounded-md border border-line bg-surface">{empty}</div>
            ) : (
              <ul className="grid gap-4 sm:grid-cols-2 xl:grid-cols-3" aria-label="Agents">
                {rows.map((a) => (
                  <li key={a.id}>
                    <AgentCard agent={a} />
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}
      </PageBody>
    </Page>
  );
};

const AgentCard: React.FC<{ agent: AgentRecord }> = ({ agent }) => {
  const s = specOf(agent);
  return (
    <div className="group relative flex h-full flex-col gap-3 rounded-md border border-line bg-surface p-4 shadow-sm hover:border-line-strong" data-testid="agent-card">
      <div className="flex items-start gap-2">
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <Link
            to="/agents/$agentId/build"
            params={{ agentId: agent.id }}
            className="truncate font-medium text-fg after:absolute after:inset-0 after:rounded-md focus-visible:outline-none focus-visible:after:outline-2 focus-visible:after:outline-focus"
          >
            {nameOf(agent)}
          </Link>
          <span className="line-clamp-2 text-xs text-fg-muted">{s.metadata?.description || agent.id}</span>
        </div>
        {agent.archived && <Badge tone="warning">Archived</Badge>}
        <div className="relative z-10">
          <RowActions agent={agent} />
        </div>
      </div>
      <div className="flex flex-wrap items-center gap-2 text-xs text-fg-muted">
        {harnessOf(agent) && <HarnessBadge harness={harnessOf(agent)} />}
        <span className="truncate font-mono">{modelOf(agent)}</span>
      </div>
      <div className="mt-auto flex flex-wrap items-center justify-between gap-2">
        <EnvBadges agent={agent} />
        <span className="text-xs text-fg-muted">
          v{agent.latestVersion} · {relativeTime(agent.updatedAt)}
        </span>
      </div>
    </div>
  );
};

const RowActions: React.FC<{ agent: AgentRecord }> = ({ agent }) => {
  const navigate = useNavigate();
  const can = useCan();
  const archive = useArchiveAgent(agent.id);
  const toast = useToast();
  const name = nameOf(agent);
  const toggle = (archived: boolean) =>
    archive.mutate(archived, {
      onSuccess: () =>
        toast({
          title: archived ? `Archived ${name}` : `Restored ${name}`,
          tone: "success",
          action: { label: "Undo", onClick: () => archive.mutate(!archived) },
        }),
      onError: (e) => toast({ title: "Couldn't update agent", description: friendlyMessage(e, "this agent"), tone: "danger" }),
    });
  return (
    <div className="flex justify-end" onClick={(e) => e.stopPropagation()}>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <IconButton label={`Actions for ${name}`} size="sm" icon={<MoreHorizontal />} />
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end">
          <DropdownMenuItem icon={<ExternalLink />} onSelect={() => void navigate({ to: "/agents/$agentId/build", params: { agentId: agent.id } })}>
            Open
          </DropdownMenuItem>
          {can("developer") && (
            <>
              <DropdownMenuSeparator />
              {agent.archived ? (
                <DropdownMenuItem icon={<ArchiveRestore />} onSelect={() => toggle(false)}>
                  Restore
                </DropdownMenuItem>
              ) : (
                <DropdownMenuItem icon={<Archive />} onSelect={() => toggle(true)}>
                  Archive
                </DropdownMenuItem>
              )}
            </>
          )}
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
  );
};
