import React, { useEffect, useMemo, useState } from "react";
import type { CanonicalEvent } from "@yaaf-ai/react";
import { Brain, RefreshCw, Search } from "lucide-react";
import { useMemory } from "../../api/hooks";
import { EmptyState, IconButton, Input, Tabs, TabsContent, TabsList, TabsTrigger, TabCount, KeyValue, cn } from "../../ui";
import { num, relativeTime } from "../../lib/format";
import { TraceList } from "./Trace";

/** Trace / Memory / Usage tabs for the live preview and playground. */
export const Inspector: React.FC<{ events: CanonicalEvent[]; className?: string }> = ({ events, className }) => {
  const memory = useMemory();
  const [q, setQ] = useState("");
  const completed = events.filter((e) => e.type === "run.completed").length;
  // The list below leaves out streamed text fragments, so the count does too.
  const traceCount = events.filter((e) => e.type !== "message.delta").length;

  useEffect(() => {
    if (completed > 0) void memory.refetch();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [completed]);

  const mems = useMemo(() => {
    const s = q.trim().toLowerCase();
    const all = memory.data ?? [];
    return s ? all.filter((m) => [m.key, m.value, m.scope].some((v) => v.toLowerCase().includes(s))) : all;
  }, [memory.data, q]);

  const usage = useMemo(() => {
    let input = 0,
      output = 0,
      runs = 0;
    for (const ev of events) {
      if (ev.type === "run.started") runs++;
      if (ev.type === "usage.metrics") {
        input += Number(ev.payload?.inputTokens ?? 0);
        output += Number(ev.payload?.outputTokens ?? 0);
      }
    }
    return { input, output, runs };
  }, [events]);

  return (
    <Tabs defaultValue="trace" className={cn("flex min-h-0 flex-col", className)}>
      <TabsList className="px-2">
        <TabsTrigger value="trace" data-testid="tab-trace">
          Trace <TabCount>{traceCount}</TabCount>
        </TabsTrigger>
        <TabsTrigger value="memory" data-testid="tab-memory" onClick={() => void memory.refetch()}>
          Memory <TabCount>{memory.data?.length ?? 0}</TabCount>
        </TabsTrigger>
        <TabsTrigger value="usage" data-testid="tab-usage">
          Usage
        </TabsTrigger>
      </TabsList>
      <TabsContent value="trace" className="min-h-0 flex-1 pt-0">
        <TraceList events={events} compact className="h-full" />
      </TabsContent>
      <TabsContent value="memory" className="min-h-0 flex-1 overflow-y-auto pt-0">
        <div className="flex items-center gap-2 border-b border-line-subtle px-3 py-2">
          <div className="relative flex-1">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-fg-muted" />
            <Input aria-label="Filter memory" placeholder="Filter by key, value or scope" className="h-7 pl-8 text-xs" value={q} onChange={(e) => setQ(e.target.value)} />
          </div>
          <IconButton label="Refresh memory" size="sm" icon={<RefreshCw />} onClick={() => void memory.refetch()} />
        </div>
        <div data-testid="memory-inspector">
          {mems.length === 0 ? (
            <EmptyState icon={<Brain />} title="No memories" description="Memories saved by any harness appear here and follow the user across harnesses." className="py-8" />
          ) : (
            <table className="w-full text-xs">
              <thead className="text-left text-fg-muted">
                <tr>
                  <th className="px-3 py-1.5 font-medium">Key</th>
                  <th className="px-3 py-1.5 font-medium">Value</th>
                  <th className="px-3 py-1.5 font-medium">Scope</th>
                  <th className="px-3 py-1.5 text-right font-medium">Updated</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-line-subtle">
                {mems.map((m) => (
                  <tr key={m.id}>
                    <td className="px-3 py-1.5 font-mono text-fg">{m.key}</td>
                    <td className="px-3 py-1.5 text-fg-secondary">{m.value}</td>
                    <td className="px-3 py-1.5 font-mono text-fg-muted">{m.scope}</td>
                    <td className="px-3 py-1.5 text-right text-fg-muted">{relativeTime(m.updatedAt)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      </TabsContent>
      <TabsContent value="usage" className="p-4">
        <KeyValue
          items={[
            ["Runs in this thread", num(usage.runs)],
            ["Input tokens", num(usage.input)],
            ["Output tokens", num(usage.output)],
          ]}
        />
      </TabsContent>
    </Tabs>
  );
};
