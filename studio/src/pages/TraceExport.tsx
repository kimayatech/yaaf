import React, { useState } from "react";
import type { TraceExport } from "@yaaf-ai/react";
import { Plus, Send, Trash2 } from "lucide-react";
import { useDeleteTraceExport, useTestTraceExport, useTraceExport, useUpdateTraceExport } from "../api/hooks";
import { DOCS } from "../shell/docs";
import { Button, Card, CardBody, CardHeader, Dialog, DialogContent, Field, IconButton, Input, Skeleton, SwitchRow, useToast } from "../ui";
import { ErrorState, RefreshError } from "../components/app/ErrorState";
import { friendlyMessage } from "../lib/errors";
import { relativeTime } from "../lib/format";

/** Where this workspace sends its runs' traces. */
export const TraceExportSettings: React.FC = () => {
  const q = useTraceExport();
  if (q.isPending) return <Skeleton className="h-64 max-w-3xl" />;
  if (q.isError && q.data === undefined) return <ErrorState error={q.error} what="trace export" onRetry={() => void q.refetch()} retrying={q.isFetching} />;
  return (
    <div className="flex max-w-3xl flex-col gap-4">
      <p className="text-[13px] text-fg-secondary">
        yaaf can send a trace of every run in this workspace to your OpenTelemetry collector or tracing service. Prompts, answers and tool data stay in yaaf.{" "}
        <a href={DOCS.traces} target="_blank" rel="noreferrer" className="text-accent-text hover:underline">
          What a trace contains
        </a>
      </p>
      <RefreshError q={q} what="trace export" />
      {/* A saved change starts the form over from what the server stored. */}
      <TraceExportForm key={q.data?.updatedAt ?? "new"} saved={q.data ?? null} />
    </div>
  );
};

type HeaderRow = { id: number; name: string; value: string };
let rowId = 0;
const emptyRow = (): HeaderRow => ({ id: ++rowId, name: "", value: "" });

const TraceExportForm: React.FC<{ saved: TraceExport | null }> = ({ saved }) => {
  const update = useUpdateTraceExport();
  const del = useDeleteTraceExport();
  const test = useTestTraceExport();
  const toast = useToast();
  const [endpoint, setEndpoint] = useState(saved?.endpoint ?? "");
  const [enabled, setEnabled] = useState(saved?.enabled ?? true);
  const [redact, setRedact] = useState(saved?.redact ?? false);
  // null keeps the saved headers, whose values can't be shown.
  const [headers, setHeaders] = useState<HeaderRow[] | null>(saved?.headerNames.length ? null : [emptyRow()]);
  const [removing, setRemoving] = useState(false);

  const rows = (headers ?? []).filter((h) => h.name.trim() || h.value.trim());
  const incomplete = rows.some((h) => !h.name.trim() || !h.value.trim());
  const names = rows.map((h) => h.name.trim().toLowerCase());
  const twice = new Set(names).size !== names.length;
  const headersChanged = headers !== null && (rows.length > 0 || (saved?.headerNames.length ?? 0) > 0);
  const dirty = !saved || endpoint.trim() !== saved.endpoint || enabled !== saved.enabled || redact !== saved.redact || headersChanged;
  const valid = /^https?:\/\/.+/.test(endpoint.trim()) && !incomplete && !twice;
  const setRow = (id: number, patch: Partial<HeaderRow>) => setHeaders((cur) => (cur ?? []).map((h) => (h.id === id ? { ...h, ...patch } : h)));

  return (
    <Card>
      <CardHeader title="OpenTelemetry endpoint" description="OTLP over HTTP with JSON. Each run is sent once it finishes." />
      <CardBody>
        <form
          className="flex flex-col gap-4"
          onSubmit={(e) => {
            e.preventDefault();
            if (!valid || !dirty || update.isPending) return;
            update.mutate(
              {
                endpoint: endpoint.trim(),
                enabled,
                redact,
                ...(headersChanged ? { headers: Object.fromEntries(rows.map((h) => [h.name.trim(), h.value.trim()])) } : {}),
              },
              {
                onSuccess: () => toast({ title: "Trace export saved", tone: "success" }),
                onError: (err) => toast({ title: "Couldn't save trace export", description: friendlyMessage(err), tone: "danger" }),
              },
            );
          }}
        >
          <Field label="Endpoint URL" htmlFor="otel-endpoint" hint="A public https address. yaaf adds /v1/traces unless the address ends in it.">
            <Input
              id="otel-endpoint"
              data-testid="trace-export-endpoint"
              placeholder="https://otel.example.com"
              value={endpoint}
              onChange={(e) => setEndpoint(e.target.value)}
            />
          </Field>

          <fieldset className="flex flex-col gap-2">
            <legend className="mb-1 text-[13px] font-medium text-fg">Headers</legend>
            {headers === null ? (
              <div className="flex flex-wrap items-center gap-3 text-[13px] text-fg-secondary" data-testid="trace-export-saved-headers">
                <span>
                  Saved: <span className="font-mono text-xs">{saved?.headerNames.join(", ")}</span>
                </span>
                <Button size="sm" onClick={() => setHeaders([emptyRow()])} data-testid="trace-export-replace-headers">
                  Replace headers
                </Button>
              </div>
            ) : (
              <>
                {headers.map((h, i) => (
                  <div key={h.id} className="flex items-center gap-2">
                    <Input
                      aria-label={`Header ${i + 1} name`}
                      placeholder="Authorization"
                      className="max-w-[220px] font-mono text-xs"
                      value={h.name}
                      onChange={(e) => setRow(h.id, { name: e.target.value })}
                    />
                    <Input
                      aria-label={`Header ${i + 1} value`}
                      type="password"
                      autoComplete="off"
                      placeholder="Bearer …"
                      className="font-mono text-xs"
                      value={h.value}
                      onChange={(e) => setRow(h.id, { value: e.target.value })}
                    />
                    <IconButton icon={<Trash2 />} label={`Remove header ${i + 1}`} onClick={() => setHeaders(headers.filter((x) => x.id !== h.id))} />
                  </div>
                ))}
                <div className="flex items-center gap-2">
                  <Button size="sm" variant="ghost" onClick={() => setHeaders([...headers, emptyRow()])}>
                    <Plus /> Add header
                  </Button>
                  {!!saved?.headerNames.length && (
                    <Button size="sm" variant="ghost" onClick={() => setHeaders(null)}>
                      Keep saved headers
                    </Button>
                  )}
                </div>
                <p className="text-xs text-fg-muted">
                  {twice
                    ? "Each header can be there only once."
                    : saved?.headerNames.length
                      ? "These replace all saved headers when you save."
                      : "Usually your service's API key. Values are encrypted and can't be read back."}
                </p>
              </>
            )}
          </fieldset>

          <div className="divide-y divide-line-subtle border-y border-line-subtle">
            <SwitchRow id="otel-enabled" label="Send traces" description="Turn off to pause without losing the endpoint and headers." checked={enabled} onCheckedChange={setEnabled} />
            <SwitchRow
              id="otel-redact"
              label="Leave out user ids and error messages"
              description="Traces then only say that a run failed, not why or for whom."
              checked={redact}
              onCheckedChange={setRedact}
            />
          </div>

          {saved?.lastAttempt && (
            <p className={`text-[13px] ${saved.lastAttempt.ok ? "text-fg-secondary" : "text-danger"}`} data-testid="trace-export-status">
              {saved.lastAttempt.ok
                ? `Last trace delivered ${relativeTime(saved.lastAttempt.at)}.`
                : `Last delivery failed ${relativeTime(saved.lastAttempt.at)}: ${saved.lastAttempt.error}`}
            </p>
          )}

          {saved?.droppedAt && (
            <p className="text-[13px] text-danger" data-testid="trace-export-dropped">
              Traces were dropped {relativeTime(saved.droppedAt)} because too many were waiting for your endpoint.
            </p>
          )}

          <div className="flex flex-wrap items-center gap-2">
            <Button type="submit" variant="primary" disabled={!valid || !dirty} loading={update.isPending} data-testid="trace-export-save">
              Save
            </Button>
            {saved && (
              <>
                <Button
                  disabled={dirty}
                  loading={test.isPending}
                  data-testid="trace-export-test"
                  onClick={() =>
                    test.mutate(undefined, {
                      onSuccess: (r) =>
                        r.delivered
                          ? toast({ title: "Test trace delivered", description: "Look for a span named “yaaf test”.", tone: "success" })
                          : toast({ title: "Test trace not delivered", description: r.error || `Status ${r.status}`, tone: "danger" }),
                      onError: (err) => toast({ title: "Couldn't send test trace", description: friendlyMessage(err), tone: "danger" }),
                    })
                  }
                >
                  <Send /> Send test trace
                </Button>
                <Button variant="ghost" onClick={() => setRemoving(true)} data-testid="trace-export-remove">
                  <Trash2 /> Remove
                </Button>
              </>
            )}
          </div>
        </form>
      </CardBody>

      <Dialog open={removing} onOpenChange={setRemoving}>
        <DialogContent
          size="sm"
          title="Remove trace export?"
          description="yaaf stops sending traces and deletes the endpoint and its headers. Traces you already received aren't affected."
          footer={
            <>
              <Button onClick={() => setRemoving(false)}>Cancel</Button>
              <Button
                variant="danger"
                loading={del.isPending}
                data-testid="trace-export-remove-confirm"
                onClick={() =>
                  del.mutate(undefined, {
                    onSuccess: () => {
                      setRemoving(false);
                      toast({ title: "Trace export removed", tone: "success" });
                    },
                    onError: (err) => toast({ title: "Couldn't remove trace export", description: friendlyMessage(err), tone: "danger" }),
                  })
                }
              >
                Remove
              </Button>
            </>
          }
        >
          {null}
        </DialogContent>
      </Dialog>
    </Card>
  );
};
