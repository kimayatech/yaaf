import React, { useMemo, useState } from "react";
import type { CanonicalEvent } from "@yaaf-ai/react";
import { ChevronRight, ListTree } from "lucide-react";
import { Badge, Collapse, EmptyState, Segmented, cn } from "../../ui";
import { HARNESS_COLOR } from "../../lib/format";

export type TraceFilter = "all" | "tools" | "interrupts" | "errors";

function tone(type: string): "neutral" | "success" | "warning" | "danger" | "info" {
  if (type === "run.failed" || type === "policy.blocked") return "danger";
  if (type === "run.completed") return "success";
  if (type.startsWith("tool.") || type.startsWith("subagent.")) return "info";
  if (type.startsWith("interrupt.") || type === "handoff.applied" || type === "policy.warning") return "warning";
  return "neutral";
}

const repoName = (url: unknown) => String(url ?? "").replace(/^https?:\/\//, "");

function summary(ev: CanonicalEvent): string {
  const p = ev.payload ?? {};
  if (ev.type.startsWith("tool.")) return String(p.name ?? p.tool ?? p.toolName ?? "");
  if (ev.type === "subagent.spawned") return `→ ${String(p.targetAgentId ?? "subagent")}: ${String(p.prompt ?? "").slice(0, 60)}`;
  if (ev.type === "subagent.event") return `← ${String(p.targetAgentId ?? "subagent")} (${String(p.childRunId ?? "done")})`;
  if (ev.type === "policy.warning" || ev.type === "policy.blocked") {
    const tool = String(p.toolName ?? "");
    const reason = String(p.reason ?? "");
    return tool && reason ? `${tool} — ${reason}` : tool || reason;
  }
  if (ev.type === "usage.metrics") return `${p.inputTokens ?? 0} in / ${p.outputTokens ?? 0} out`;
  if (ev.type === "environment.setup") return `${p.environment ?? "Sandbox"}: setup ${p.status ?? ""}`;
  if (ev.type === "repository.checked_out") return `${repoName(p.repository)}: checked out ${p.branch || String(p.commit ?? "").slice(0, 7)}`;
  if (ev.type === "repository.pull_request_opened") return `${repoName(p.repository)}: opened ${p.url}`;
  if (ev.type === "repository.pushed") return `${repoName(p.repository)}: ${p.deleted ? "deleted" : "pushed"} ${p.branch}${p.commit ? ` at ${String(p.commit).slice(0, 7)}` : ""}`;
  if (ev.type === "check.completed") return `${p.name}: ${p.passed ? "passed" : "failed"}`;
  if (ev.type === "run.resumed") return "Goes on in a new sandbox";
  if (ev.type === "message.user" || ev.type === "message.delta" || ev.type === "message.completed") {
    const t = String(p.text ?? p.delta ?? p.content ?? "");
    return t.length > 80 ? t.slice(0, 80) + "…" : t;
  }
  if (ev.type === "run.failed") return String(p.error ?? "");
  if (ev.type === "run.cancelled") return "Stopped before it finished";
  if (ev.type === "handoff.applied") return `${p.fromHarness ?? p.from ?? "?"} → ${p.toHarness ?? p.to ?? "?"}`;
  return "";
}

/** Its own component so that only open rows pay for formatting their payload. */
const Payload: React.FC<{ event: CanonicalEvent }> = ({ event }) => (
  // The space below is padding on a wrapper, so it is part of the height Collapse animates.
  <div className="px-3 pb-2">
    <pre className="max-h-64 overflow-auto rounded-sm border border-line-subtle bg-subtle p-2 font-mono text-[11px] leading-relaxed text-fg-secondary">
      {JSON.stringify(event.payload ?? {}, null, 2)}
    </pre>
  </div>
);

/** Chronological event list with filters and expandable payloads. */
export const TraceList: React.FC<{ events: CanonicalEvent[]; className?: string; compact?: boolean }> = ({ events, className, compact }) => {
  const [filter, setFilter] = useState<TraceFilter>("all");
  const [open, setOpen] = useState<Set<string>>(new Set());
  const start = events[0] ? new Date(events[0].timestamp).getTime() : 0;

  const shown = useMemo(
    () =>
      events.filter((ev) => {
        if (filter === "tools") return ev.type.startsWith("tool.") || ev.type.startsWith("subagent.");
        if (filter === "interrupts") return ev.type.startsWith("interrupt.") || ev.type === "handoff.applied" || ev.type.startsWith("policy.");
        if (filter === "errors") return ev.type === "run.failed" || ev.type === "policy.blocked" || Boolean(ev.payload?.isError);
        return ev.type !== "message.delta" || !compact;
      }),
    [events, filter, compact],
  );

  return (
    <div className={cn("flex min-h-0 flex-col", className)}>
      <div className="flex items-center justify-between gap-2 border-b border-line-subtle px-3 py-2">
        <Segmented
          label="Filter events"
          value={filter}
          onChange={setFilter}
          options={[
            { value: "all", label: "All" },
            { value: "tools", label: "Tools" },
            { value: "interrupts", label: "Interrupts" },
            { value: "errors", label: "Errors" },
          ]}
        />
        <span className="font-mono text-[11px] text-fg-muted">{shown.length} events</span>
      </div>
      <div className="min-h-0 flex-1 overflow-y-auto" data-testid="trace-inspector">
        {shown.length === 0 ? (
          <EmptyState icon={<ListTree />} title="No events" description="Send a message to see the run trace stream in." className="py-8" />
        ) : (
          <ol className="divide-y divide-line-subtle">
            {shown.map((ev) => {
              const isOpen = open.has(ev.id);
              const offset = ((new Date(ev.timestamp).getTime() - start) / 1000).toFixed(2);
              return (
                <li key={ev.id}>
                  <button
                    type="button"
                    aria-expanded={isOpen}
                    onClick={() =>
                      setOpen((s) => {
                        const n = new Set(s);
                        if (n.has(ev.id)) n.delete(ev.id);
                        else n.add(ev.id);
                        return n;
                      })
                    }
                    className="flex w-full cursor-pointer items-center gap-2 px-3 py-1.5 text-left text-xs hover:bg-subtle"
                  >
                    <ChevronRight className={cn("size-3.5 text-fg-muted transition-transform", isOpen && "rotate-90")} />
                    <span className="w-12 shrink-0 text-right font-mono text-[11px] text-fg-subtle">+{offset}s</span>
                    {ev.harness && (
                      <span
                        aria-hidden
                        className="size-1.5 shrink-0 rounded-full"
                        style={{ background: HARNESS_COLOR[ev.harness] ?? "var(--yaaf-accent)" }}
                      />
                    )}
                    <Badge tone={tone(ev.type)} className="font-mono">
                      {ev.type}
                    </Badge>
                    <span className="min-w-0 flex-1 truncate text-fg-secondary">{summary(ev)}</span>
                  </button>
                  <Collapse open={isOpen}>
                    <Payload event={ev} />
                  </Collapse>
                </li>
              );
            })}
          </ol>
        )}
      </div>
    </div>
  );
};
