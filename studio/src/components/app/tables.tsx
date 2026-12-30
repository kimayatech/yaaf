import React, { useMemo, useState } from "react";
import { useNavigate } from "@tanstack/react-router";
import type { RunRecord, ThreadRecord } from "@yaaf-ai/react";
import { Activity, MessagesSquare, Search } from "lucide-react";
import { useRuns, useThreads, type RunFilter, type ThreadFilter } from "../../api/hooks";
import { Badge, DataTable, EmptyState, HarnessBadge, IdText, Input, Select, type ColumnDef } from "../../ui";
import { duration, num, relativeTime, usd, HARNESS_LABEL } from "../../lib/format";
import { AgentLink, RunStatusBadge, useAgentNames } from "./common";
import { AccountFilter, EndUserCell } from "./accounts";
import { RefreshError, tableError } from "./ErrorState";

const PAGE = 25;

const CHANNEL_LABEL: Record<string, string> = { web: "Web", slack: "Slack", teams: "Teams" };

export const ThreadsTable: React.FC<{
  filter: ThreadFilter;
  onFilterChange?: (f: ThreadFilter) => void;
  hideAgent?: boolean;
}> = ({ filter, onFilterChange, hideAgent }) => {
  const navigate = useNavigate();
  const names = useAgentNames();
  const [localOffset, setLocalOffset] = useState(0);
  const offset = onFilterChange ? filter.offset ?? 0 : localOffset;
  const threads = useThreads({ ...filter, offset, limit: PAGE });

  const columns = useMemo<ColumnDef<ThreadRecord>[]>(
    () => [
      {
        id: "thread",
        header: "Conversation",
        enableSorting: false,
        cell: ({ row }) => (
          <div className="flex min-w-0 flex-col">
            <span className="truncate text-fg">{row.original.lastMessage || <span className="text-fg-muted">No messages yet</span>}</span>
            <IdText id={row.original.id} className="text-[11px]" />
          </div>
        ),
      },
      ...(hideAgent
        ? []
        : [
            {
              id: "agent",
              header: "Agent",
              enableSorting: false,
              cell: ({ row }: { row: { original: ThreadRecord } }) => <AgentLink id={row.original.agentId} names={names} />,
            } as ColumnDef<ThreadRecord>,
          ]),
      {
        id: "user",
        header: "End user",
        accessorKey: "endUserId",
        enableSorting: false,
        cell: ({ row }) => <EndUserCell endUserId={row.original.endUserId} accountId={row.original.accountId} />,
      },
      {
        id: "channel",
        header: "Channel",
        accessorKey: "channel",
        enableSorting: false,
        cell: ({ getValue }) => <Badge tone="outline">{CHANNEL_LABEL[getValue<string>()] ?? "Web"}</Badge>,
      },
      {
        id: "harness",
        header: "Last harness",
        enableSorting: false,
        cell: ({ row }) => (row.original.lastHarness ? <HarnessBadge harness={row.original.lastHarness} /> : <span className="text-fg-muted">—</span>),
      },
      {
        id: "messages",
        header: "Messages",
        accessorKey: "messageCount",
        enableSorting: false,
        meta: { align: "right" },
        cell: ({ getValue }) => <span className="font-mono text-xs">{num(getValue<number>() ?? 0)}</span>,
      },
      {
        id: "updated",
        header: "Last activity",
        accessorKey: "updatedAt",
        enableSorting: false,
        cell: ({ getValue }) => <span className="text-xs text-fg-muted">{relativeTime(getValue<string>())}</span>,
      },
    ],
    [names, hideAgent],
  );

  return (
    <div className="flex flex-col gap-3">
    <RefreshError q={threads} what="threads" />
    <DataTable
      aria-label="Threads"
      columns={columns}
      data={threads.data?.items ?? []}
      loading={threads.isPending}
      error={tableError(threads, "threads")}
      getRowId={(t) => t.id}
      rowTestId="thread-row"
      onRowClick={(t) => void navigate({ to: "/threads/$threadId", params: { threadId: t.id } })}
      serverPage={{
        offset,
        limit: PAGE,
        total: threads.data?.total ?? 0,
        onOffsetChange: (o) => (onFilterChange ? onFilterChange({ ...filter, offset: o }) : setLocalOffset(o)),
      }}
      toolbar={
        onFilterChange ? (
          <div className="flex flex-1 flex-wrap items-center gap-2">
            <div className="relative w-full max-w-xs">
              <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-fg-muted" />
              <Input
                aria-label="Search by thread ID or end-user ID"
                title="Matches thread IDs and end-user IDs. Message text isn't searched."
                placeholder="Search thread ID or end-user ID"
                className="pl-8"
                value={filter.q ?? ""}
                onChange={(e) => onFilterChange({ ...filter, q: e.target.value || undefined, offset: 0 })}
              />
            </div>
            {!hideAgent && (
              <Select
                aria-label="Agent"
                className="w-48"
                value={filter.agentId ?? ""}
                onChange={(e) => onFilterChange({ ...filter, agentId: e.target.value || undefined, offset: 0 })}
              >
                <option value="">All agents</option>
                {Object.entries(names).map(([id, n]) => (
                  <option key={id} value={id}>
                    {n}
                  </option>
                ))}
              </Select>
            )}
            <AccountFilter value={filter.accountId} onChange={(accountId) => onFilterChange({ ...filter, accountId, offset: 0 })} />
            <Select
              aria-label="Channel"
              className="w-36"
              value={filter.channel ?? ""}
              onChange={(e) => onFilterChange({ ...filter, channel: e.target.value || undefined, offset: 0 })}
            >
              <option value="">All channels</option>
              <option value="web">Web</option>
              <option value="slack">Slack</option>
              <option value="teams">Teams</option>
            </Select>
          </div>
        ) : undefined
      }
      empty={
        <EmptyState
          icon={<MessagesSquare />}
          title={filter.q || filter.channel || filter.accountId ? "No matching threads" : "No threads yet"}
          description={
            filter.q
              ? "Search matches thread IDs and end-user IDs, not message text."
              : "Threads are created when someone starts a conversation in Studio, your app, Slack or Teams."
          }
        />
      }
    />
    </div>
  );
};

export const RunsTable: React.FC<{
  filter: RunFilter;
  onFilterChange?: (f: RunFilter) => void;
  hideAgent?: boolean;
}> = ({ filter, onFilterChange, hideAgent }) => {
  const navigate = useNavigate();
  const names = useAgentNames();
  const [localOffset, setLocalOffset] = useState(0);
  const offset = onFilterChange ? filter.offset ?? 0 : localOffset;
  const runs = useRuns({ ...filter, offset, limit: PAGE });

  const columns = useMemo<ColumnDef<RunRecord>[]>(
    () => [
      { id: "status", header: "Status", accessorKey: "status", enableSorting: false, cell: ({ getValue }) => <RunStatusBadge status={getValue<string>()} /> },
      {
        id: "prompt",
        header: "Prompt",
        enableSorting: false,
        cell: ({ row }) => (
          <div className="flex min-w-0 max-w-md flex-col">
            <span className="truncate text-fg">{row.original.prompt || "—"}</span>
            <IdText id={row.original.id} className="text-[11px]" />
          </div>
        ),
      },
      ...(hideAgent
        ? []
        : [
            {
              id: "agent",
              header: "Agent",
              enableSorting: false,
              cell: ({ row }: { row: { original: RunRecord } }) => (
                <span className="flex items-center gap-1.5">
                  <AgentLink id={row.original.agentId} names={names} />
                  {row.original.version ? <span className="font-mono text-[11px] text-fg-muted">v{row.original.version}</span> : null}
                </span>
              ),
            } as ColumnDef<RunRecord>,
          ]),
      {
        id: "harness",
        header: "Harness",
        enableSorting: false,
        cell: ({ row }) => (
          <div className="flex flex-col gap-0.5">
            <HarnessBadge harness={row.original.harness} />
            <span className="font-mono text-[11px] text-fg-muted">{row.original.model}</span>
          </div>
        ),
      },
      {
        id: "tokens",
        header: "Tokens",
        enableSorting: false,
        meta: { align: "right" },
        cell: ({ row }) => <span className="font-mono text-xs">{num(row.original.inputTokens + row.original.outputTokens)}</span>,
      },
      { id: "cost", header: "Cost", accessorKey: "costUsd", enableSorting: false, meta: { align: "right" }, cell: ({ getValue }) => <span className="font-mono text-xs">{usd(getValue<number>())}</span> },
      {
        id: "duration",
        header: "Duration",
        accessorKey: "durationMs",
        enableSorting: false,
        meta: { align: "right" },
        cell: ({ getValue }) => <span className="font-mono text-xs">{duration(getValue<number>())}</span>,
      },
      { id: "created", header: "Started", accessorKey: "createdAt", enableSorting: false, cell: ({ getValue }) => <span className="text-xs text-fg-muted">{relativeTime(getValue<string>())}</span> },
    ],
    [names, hideAgent],
  );

  return (
    <div className="flex flex-col gap-3">
    <RefreshError q={runs} what="runs" />
    <DataTable
      aria-label="Runs"
      columns={columns}
      data={runs.data?.items ?? []}
      loading={runs.isPending}
      error={tableError(runs, "runs")}
      getRowId={(r) => r.id}
      rowTestId="run-row"
      onRowClick={(r) => void navigate({ to: "/runs/$runId", params: { runId: r.id } })}
      serverPage={{
        offset,
        limit: PAGE,
        total: runs.data?.total ?? 0,
        onOffsetChange: (o) => (onFilterChange ? onFilterChange({ ...filter, offset: o }) : setLocalOffset(o)),
      }}
      toolbar={
        onFilterChange ? (
          <div className="flex flex-1 flex-wrap items-center gap-2">
            {!hideAgent && (
              <Select aria-label="Agent" className="w-48" value={filter.agentId ?? ""} onChange={(e) => onFilterChange({ ...filter, agentId: e.target.value || undefined, offset: 0 })}>
                <option value="">All agents</option>
                {Object.entries(names).map(([id, n]) => (
                  <option key={id} value={id}>
                    {n}
                  </option>
                ))}
              </Select>
            )}
            <AccountFilter value={filter.accountId} onChange={(accountId) => onFilterChange({ ...filter, accountId, offset: 0 })} />
            <Select aria-label="Status" className="w-36" value={filter.status ?? ""} onChange={(e) => onFilterChange({ ...filter, status: e.target.value || undefined, offset: 0 })}>
              <option value="">Any status</option>
              <option value="running">Running</option>
              <option value="completed">Completed</option>
              <option value="failed">Failed</option>
              <option value="cancelled">Stopped</option>
            </Select>
            <Select aria-label="Harness" className="w-48" value={filter.harness ?? ""} onChange={(e) => onFilterChange({ ...filter, harness: e.target.value || undefined, offset: 0 })}>
              <option value="">Any harness</option>
              {Object.entries(HARNESS_LABEL).map(([h, l]) => (
                <option key={h} value={h}>
                  {l}
                </option>
              ))}
            </Select>
          </div>
        ) : undefined
      }
      empty={<EmptyState icon={<Activity />} title="No runs" description="Each message an agent answers is a run, with a full trace of model calls, tools and approvals." />}
    />
    </div>
  );
};
