import React, { useMemo } from "react";
import type { CanonicalEvent } from "@yaaf-ai/react";
import { ListTree } from "lucide-react";
import { EmptyState, cn } from "../../ui";
import { duration } from "../../lib/format";

type Kind = "run" | "model" | "tool" | "approval" | "auth" | "marker";

interface Span {
  key: string;
  label: string;
  detail?: string;
  kind: Kind;
  start: number;
  end: number;
  open?: boolean;
  error?: boolean;
}

const KIND_CLASS: Record<Kind, string> = {
  run: "bg-fg-muted/50",
  model: "bg-accent/80",
  tool: "bg-info/70",
  approval: "bg-warning/80",
  auth: "bg-warning/60",
  marker: "bg-fg-muted",
};

const ts = (e: CanonicalEvent) => new Date(e.timestamp).getTime();
const p = (e: CanonicalEvent) => (e.payload ?? {}) as Record<string, unknown>;

/** Turns a run's events into timed spans: the run, model streaming, each tool call and each interrupt. */
export function buildSpans(events: CanonicalEvent[]): { spans: Span[]; t0: number; t1: number } {
  const sorted = [...events].filter((e) => !Number.isNaN(ts(e))).sort((a, b) => ts(a) - ts(b) || a.seq - b.seq);
  if (sorted.length === 0) return { spans: [], t0: 0, t1: 0 };
  const t0 = ts(sorted[0]);
  const t1 = Math.max(ts(sorted[sorted.length - 1]), t0 + 1);
  const spans: Span[] = [];
  const tools = new Map<string, Span>();
  const approvals = new Map<string, Span>();
  const auths = new Map<string, Span>();
  let model: Span | null = null;
  let modelCount = 0;
  let run: Span | null = null;

  for (const e of sorted) {
    const t = ts(e);
    const pl = p(e);
    switch (e.type) {
      case "run.started":
        run = { key: `run-${e.id}`, label: "Run", detail: [e.harness, e.model].filter(Boolean).join(" · "), kind: "run", start: t, end: t1, open: true };
        spans.push(run);
        break;
      case "run.completed":
      case "run.cancelled":
      case "run.failed":
        if (run) {
          run.end = t;
          run.open = false;
          run.error = e.type === "run.failed";
        } else spans.push({ key: e.id, label: e.type === "run.failed" ? "Run failed" : e.type === "run.cancelled" ? "Run stopped" : "Run completed", kind: "marker", start: t, end: t, error: e.type === "run.failed" });
        if (model) {
          model.end = Math.max(model.end, t);
          model.open = false;
          model = null;
        }
        break;
      case "message.delta":
      case "reasoning.delta":
        if (!model) {
          modelCount++;
          model = { key: `model-${e.id}`, label: modelCount > 1 ? `Model output ${modelCount}` : "Model output", kind: "model", start: t, end: t, open: true };
          spans.push(model);
        }
        model.end = t;
        break;
      case "message.completed":
        if (model) {
          model.end = t;
          model.open = false;
          model = null;
        }
        break;
      case "tool.call.started": {
        // A tool call ends the current model segment; output after it is a new segment.
        if (model) {
          model.open = false;
          model = null;
        }
        const id = String(pl.callId ?? e.id);
        const s: Span = { key: `tool-${id}`, label: String(pl.toolName ?? pl.name ?? "tool"), detail: "tool call", kind: "tool", start: t, end: t1, open: true };
        tools.set(id, s);
        spans.push(s);
        break;
      }
      case "tool.call.result": {
        const id = String(pl.callId ?? "");
        const s = tools.get(id);
        if (s) {
          s.end = t;
          s.open = false;
          s.error = Boolean(pl.isError);
        } else spans.push({ key: `tool-${e.id}`, label: String(pl.toolName ?? "tool"), detail: "tool result", kind: "tool", start: t, end: t, error: Boolean(pl.isError) });
        break;
      }
      case "interrupt.approval_required": {
        const id = String(pl.callId ?? e.id);
        const s: Span = { key: `appr-${id}`, label: `Approval: ${String(pl.toolName ?? "")}`, kind: "approval", start: t, end: t1, open: true };
        approvals.set(id, s);
        spans.push(s);
        break;
      }
      case "interrupt.approval_resolved": {
        const s = approvals.get(String(pl.callId ?? ""));
        if (s) {
          s.end = t;
          s.open = false;
          s.detail = pl.approved ? "approved" : "rejected";
        }
        break;
      }
      case "interrupt.auth_required": {
        const id = String(pl.provider ?? e.id);
        const s: Span = { key: `auth-${e.id}`, label: `Connect: ${String(pl.provider ?? "")}`, kind: "auth", start: t, end: t1, open: true };
        auths.set(id, s);
        spans.push(s);
        break;
      }
      case "interrupt.auth_resolved": {
        const s = auths.get(String(pl.provider ?? ""));
        if (s) {
          s.end = t;
          s.open = false;
        }
        break;
      }
      case "handoff.applied":
        spans.push({ key: e.id, label: "Handoff", detail: `${String(pl.fromHarness ?? pl.from ?? "?")} → ${String(pl.toHarness ?? pl.to ?? "?")}`, kind: "marker", start: t, end: t });
        break;
      default:
        break;
    }
  }
  return { spans, t0, t1 };
}

/** Waterfall of a run: one row per span, bars positioned by time offset from the first event. */
export const Waterfall: React.FC<{ events: CanonicalEvent[]; className?: string }> = ({ events, className }) => {
  const { spans, t0, t1 } = useMemo(() => buildSpans(events), [events]);
  const total = Math.max(t1 - t0, 1);
  if (spans.length === 0) {
    return <EmptyState icon={<ListTree />} title="No timed events" description="The waterfall appears once the run has events." className="py-8" />;
  }
  const ticks = [0, 0.25, 0.5, 0.75, 1];
  return (
    <div className={cn("flex min-h-0 flex-col overflow-auto", className)} data-testid="trace-waterfall">
      <div className="sticky top-0 z-10 grid grid-cols-[minmax(140px,220px)_1fr_64px] border-b border-line-subtle bg-surface text-[11px] text-fg-muted">
        <span className="px-3 py-1.5">Span</span>
        <span className="relative h-full">
          {ticks.map((f) => (
            <span key={f} className="absolute top-1.5 -translate-x-1/2 font-mono" style={{ left: `${f * 100}%` }}>
              {f === 0 ? "0" : duration(Math.round(total * f))}
            </span>
          ))}
        </span>
        <span className="px-2 py-1.5 text-right">Duration</span>
      </div>
      <ol className="divide-y divide-line-subtle">
        {spans.map((s) => {
          const left = ((s.start - t0) / total) * 100;
          const width = Math.max(((s.end - s.start) / total) * 100, 0);
          const instant = s.end === s.start;
          return (
            <li key={s.key} className="grid grid-cols-[minmax(140px,220px)_1fr_64px] items-center text-xs" data-testid="waterfall-row">
              <span className={cn("flex min-w-0 flex-col px-3 py-1.5", s.kind !== "run" && "pl-6")}>
                <span className={cn("truncate font-mono text-fg", s.error && "text-danger")}>{s.label}</span>
                {s.detail && <span className="truncate text-[11px] text-fg-muted">{s.detail}</span>}
              </span>
              <span className="relative h-6">
                {ticks.slice(1, -1).map((f) => (
                  <span key={f} aria-hidden className="absolute inset-y-0 w-px bg-line-subtle" style={{ left: `${f * 100}%` }} />
                ))}
                <span
                  title={`${s.label}: +${duration(s.start - t0)}${instant ? "" : `, ${duration(s.end - s.start)}`}`}
                  className={cn(
                    "absolute top-1/2 h-3 -translate-y-1/2 rounded-xs",
                    instant ? "w-1" : "min-w-[3px]",
                    s.error ? "bg-danger/80" : KIND_CLASS[s.kind],
                    s.open && "animate-pulse",
                  )}
                  style={{ left: `${Math.min(left, 99.5)}%`, width: instant ? undefined : `${width}%` }}
                />
              </span>
              <span className="px-2 text-right font-mono text-[11px] text-fg-muted">{instant ? "—" : s.open ? "…" : duration(s.end - s.start)}</span>
            </li>
          );
        })}
      </ol>
    </div>
  );
};
