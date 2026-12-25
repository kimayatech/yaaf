import React, { useMemo } from "react";
import { diffLines } from "diff";
import { cn } from "./cn";

export interface DiffViewProps {
  before: string;
  after: string;
  beforeLabel?: string;
  afterLabel?: string;
  /** Lines of unchanged context kept around each change. */
  context?: number;
  className?: string;
}

type Line = { kind: "add" | "del" | "same" | "gap"; text: string; a?: number; b?: number };

/** Unified line diff with line numbers, collapsing long unchanged runs. */
export const DiffView: React.FC<DiffViewProps> = ({ before, after, beforeLabel, afterLabel, context = 3, className }) => {
  const { lines, added, removed } = useMemo(() => {
    const parts = diffLines(before, after);
    const all: Line[] = [];
    let a = 1;
    let b = 1;
    let added = 0;
    let removed = 0;
    for (const p of parts) {
      const ls = p.value.replace(/\n$/, "").split("\n");
      for (const t of ls) {
        if (p.added) {
          all.push({ kind: "add", text: t, b: b++ });
          added++;
        } else if (p.removed) {
          all.push({ kind: "del", text: t, a: a++ });
          removed++;
        } else {
          all.push({ kind: "same", text: t, a: a++, b: b++ });
        }
      }
    }
    const keep = new Array(all.length).fill(false);
    all.forEach((l, i) => {
      if (l.kind !== "same") for (let j = Math.max(0, i - context); j <= Math.min(all.length - 1, i + context); j++) keep[j] = true;
    });
    const out: Line[] = [];
    let skipped = 0;
    all.forEach((l, i) => {
      if (keep[i]) {
        if (skipped) out.push({ kind: "gap", text: `${skipped} unchanged line${skipped === 1 ? "" : "s"}` });
        skipped = 0;
        out.push(l);
      } else skipped++;
    });
    if (skipped && out.length) out.push({ kind: "gap", text: `${skipped} unchanged line${skipped === 1 ? "" : "s"}` });
    return { lines: out, added, removed };
  }, [before, after, context]);

  return (
    <div className={cn("overflow-hidden rounded-md border border-line bg-surface", className)} data-testid="diff-view">
      <div className="flex items-center justify-between border-b border-line-subtle bg-canvas px-3 py-2 text-xs text-fg-muted">
        <span>
          {beforeLabel} → {afterLabel}
        </span>
        <span className="font-mono">
          <span className="text-success">+{added}</span> <span className="text-danger">−{removed}</span>
        </span>
      </div>
      {added + removed === 0 ? (
        <div className="px-3 py-6 text-center text-[13px] text-fg-muted">No differences.</div>
      ) : (
        <div className="max-h-[60vh] overflow-auto font-mono text-xs leading-5">
          {lines.map((l, i) =>
            l.kind === "gap" ? (
              <div key={i} className="border-y border-line-subtle bg-canvas px-3 py-0.5 text-center text-[11px] text-fg-subtle">
                {l.text}
              </div>
            ) : (
              <div
                key={i}
                className={cn(
                  "grid grid-cols-[3rem_3rem_1.25rem_1fr]",
                  l.kind === "add" && "bg-success-subtle",
                  l.kind === "del" && "bg-danger-subtle",
                )}
              >
                <span className="select-none pr-2 text-right text-fg-subtle">{l.a ?? ""}</span>
                <span className="select-none pr-2 text-right text-fg-subtle">{l.b ?? ""}</span>
                <span
                  className={cn(
                    "select-none text-center",
                    l.kind === "add" ? "text-success" : l.kind === "del" ? "text-danger" : "text-fg-subtle",
                  )}
                >
                  {l.kind === "add" ? "+" : l.kind === "del" ? "−" : ""}
                </span>
                <span className="whitespace-pre-wrap break-all pr-3 text-fg">{l.text || " "}</span>
              </div>
            ),
          )}
        </div>
      )}
    </div>
  );
};
