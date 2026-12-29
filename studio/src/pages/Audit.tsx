import React, { useMemo, useState } from "react";
import { useNavigate, useSearch } from "@tanstack/react-router";
import type { AuditEntry } from "@yaaf-ai/react";
import { Download, RefreshCw, ScrollText, Search } from "lucide-react";
import { client } from "../api/client";
import { useAudit } from "../api/hooks";
import { ROLE_LABEL, useCan } from "../auth";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { Badge, Button, CopyButton, DataTable, EmptyState, Input, KeyValue, Select, Sheet, SheetContent, type ColumnDef } from "../ui";
import { RefreshError, tableError } from "../components/app/ErrorState";
import { dateTime, relativeTime } from "../lib/format";

const PAGE = 50;
const ACTIONS = [
  ["", "All actions"],
  ["agent.", "Agents"],
  ["member.", "Members"],
  ["api_key.", "API keys"],
  ["sso.", "SSO"],
  ["workspace.", "Workspace"],
  ["approval.", "Approvals"],
  ["auth.", "Sign-in"],
] as const;
const RANGES: Record<string, number> = { "24h": 24 * 3600e3, "7d": 7 * 24 * 3600e3, "30d": 30 * 24 * 3600e3 };

/** Routine actions stay neutral, so the ones that remove something or change who can do what stand out. */
function actionTone(a: string): "danger" | "warning" | "accent" | "neutral" {
  if (/delete|removed|revoked|deprovisioned/.test(a)) return "danger";
  if (/role_changed|invited|provisioned|token_rotated|api_key\.created|sso\./.test(a)) return "warning";
  if (/promoted/.test(a)) return "accent";
  return "neutral";
}

export const AuditPage: React.FC = () => {
  const can = useCan();
  const search = useSearch({ from: "/shell/audit" });
  const navigate = useNavigate({ from: "/audit" });
  // "Now" for relative ranges. Recomputed when the range changes or on Refresh, so "last 24
  // hours" doesn't stay anchored to when the page was opened.
  const [now, setNow] = useState(() => Date.now());
  const since = useMemo(
    () => (search.range && RANGES[search.range] ? new Date(Math.floor((now - RANGES[search.range]) / 60e3) * 60e3).toISOString() : undefined),
    [search.range, now],
  );
  // role is sent as ?role= to GET /v1/audit; useAudit also filters the page client-side for
  // servers that ignore it.
  const filter = { actor: search.actor, action: search.action, resource: search.resource, role: search.role, since };
  const audit = useAudit({ ...filter, limit: PAGE, offset: search.offset ?? 0 }, can("admin"));
  const set = (patch: Partial<typeof search>) => {
    if ("range" in patch) setNow(Date.now());
    void navigate({ search: { ...search, ...patch, offset: undefined, event: undefined }, replace: true });
  };
  // The open event lives in the URL (?event=<id>) so it can be linked to.
  const selected = search.event ? (audit.data?.items ?? []).find((e) => e.id === search.event) ?? null : null;
  const openEvent = (id: string | undefined) => void navigate({ search: { ...search, event: id }, replace: true });

  const columns = useMemo<ColumnDef<AuditEntry>[]>(
    () => [
      {
        id: "time",
        header: "Time",
        accessorKey: "timestamp",
        enableSorting: false,
        cell: ({ getValue }) => (
          <span className="whitespace-nowrap text-xs text-fg-secondary" title={dateTime(getValue<string>())}>
            {relativeTime(getValue<string>())}
          </span>
        ),
      },
      {
        id: "actor",
        header: "Actor",
        enableSorting: false,
        cell: ({ row }) => (
          <div className="flex flex-col">
            <span className="text-fg">{row.original.actor}</span>
            <span className="text-[11px] text-fg-muted">{row.original.role}</span>
          </div>
        ),
      },
      {
        id: "action",
        header: "Action",
        accessorKey: "action",
        enableSorting: false,
        cell: ({ getValue }) => (
          <Badge tone={actionTone(getValue<string>())} className="font-mono">
            {getValue<string>()}
          </Badge>
        ),
      },
      { id: "resource", header: "Resource", accessorKey: "resourceId", enableSorting: false, cell: ({ getValue }) => <span className="font-mono text-xs">{getValue<string>()}</span> },
      {
        id: "details",
        header: "Details",
        enableSorting: false,
        cell: ({ row }) => (
          <span className="block max-w-sm truncate font-mono text-[11px] text-fg-muted">
            {row.original.details ? JSON.stringify(row.original.details) : "—"}
          </span>
        ),
      },
    ],
    [],
  );

  if (!can("admin")) {
    return (
      <Page>
        <PageHeader title="Audit log" />
        <div className="flex flex-1 items-center justify-center">
          <EmptyState icon={<ScrollText />} title="Admins only" description="The audit log is available to workspace admins." />
        </div>
      </Page>
    );
  }

  return (
    <Page>
      <PageHeader
        title="Audit log"
        description="Who did what, when. Every change to agents, deployments, members, keys and SSO is recorded."
        actions={
          <div className="flex items-center gap-2">
            <Button
              onClick={() => {
                setNow(Date.now());
                void audit.refetch();
              }}
              loading={audit.isFetching && !audit.isPending}
              data-testid="audit-refresh"
            >
              <RefreshCw /> Refresh
            </Button>
            <Button asChild>
              <a href={client.auditCsvUrl(filter as Parameters<typeof client.auditCsvUrl>[0])} download data-testid="audit-export">
                <Download /> Export CSV
              </a>
            </Button>
          </div>
        }
      />
      <PageBody wide>
        <div data-testid="audit-panel" className="flex flex-col gap-3">
          <RefreshError q={audit} what="the audit log" />
          <DataTable
            aria-label="Audit log"
            columns={columns}
            data={audit.data?.items ?? []}
            loading={audit.isPending}
            error={tableError(audit, "the audit log")}
            getRowId={(e) => e.id}
            rowTestId="audit-row"
            onRowClick={(e) => openEvent(e.id)}
            serverPage={{
              offset: search.offset ?? 0,
              limit: PAGE,
              total: audit.data?.total ?? 0,
              onOffsetChange: (o) => void navigate({ search: { ...search, offset: o || undefined }, replace: true }),
            }}
            toolbar={
              <div className="flex flex-1 flex-wrap items-center gap-2">
                <div className="relative w-full max-w-[220px]">
                  <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-fg-muted" />
                  <Input aria-label="Actor" placeholder="Actor" className="pl-8" value={search.actor ?? ""} onChange={(e) => set({ actor: e.target.value || undefined })} />
                </div>
                <Select aria-label="Action" className="w-40" value={search.action ?? ""} onChange={(e) => set({ action: e.target.value || undefined })}>
                  {ACTIONS.map(([v, l]) => (
                    <option key={v} value={v}>
                      {l}
                    </option>
                  ))}
                </Select>
                <Select aria-label="Role" className="w-36" value={search.role ?? ""} onChange={(e) => set({ role: e.target.value || undefined })} data-testid="audit-role-filter">
                  <option value="">Any role</option>
                  {(["admin", "developer", "viewer"] as const).map((r) => (
                    <option key={r} value={r}>
                      {ROLE_LABEL[r]}
                    </option>
                  ))}
                </Select>
                <Input aria-label="Resource" placeholder="Resource id" className="w-48 font-mono" value={search.resource ?? ""} onChange={(e) => set({ resource: e.target.value || undefined })} />
                <Select aria-label="Time range" className="w-36" value={search.range ?? ""} onChange={(e) => set({ range: e.target.value || undefined })}>
                  <option value="">All time</option>
                  <option value="24h">Last 24 hours</option>
                  <option value="7d">Last 7 days</option>
                  <option value="30d">Last 30 days</option>
                </Select>
              </div>
            }
            empty={<EmptyState icon={<ScrollText />} title="No matching events" description="Try a wider time range or clear the filters." />}
          />
        </div>
      </PageBody>
      <Sheet open={!!search.event} onOpenChange={(o) => !o && openEvent(undefined)}>
        {search.event && !selected && (
          <SheetContent title="Event not in these results" description={search.event}>
            <p className="text-[13px] text-fg-secondary">
              {audit.isPending ? "Loading…" : "This event isn't on the current page of results. Clear the filters or widen the time range to find it."}
            </p>
          </SheetContent>
        )}
        {selected && (
          <SheetContent title={selected.action} description={dateTime(selected.timestamp)}>
            <div className="mb-3 flex items-center gap-2 text-xs text-fg-muted">
              Link to this event <CopyButton value={window.location.href} label="Copy link to this event" />
            </div>
            <div className="flex flex-col gap-5">
              <KeyValue
                items={[
                  ["Actor", selected.actor],
                  ["Role", selected.role],
                  ["Resource", <span className="font-mono text-xs">{selected.resourceId}</span>],
                  ["Tenant", <span className="font-mono text-xs">{selected.tenantId}</span>],
                  ["Event ID", <span className="font-mono text-xs">{selected.id}</span>],
                ]}
              />
              <div className="flex flex-col gap-1.5">
                <span className="text-xs font-medium text-fg-secondary">Details</span>
                <pre className="overflow-auto rounded-sm border border-line-subtle bg-subtle p-3 font-mono text-xs text-fg-secondary">
                  {JSON.stringify(selected.details ?? {}, null, 2)}
                </pre>
              </div>
            </div>
          </SheetContent>
        )}
      </Sheet>
    </Page>
  );
};
