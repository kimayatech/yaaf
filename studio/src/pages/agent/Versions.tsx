import React, { useMemo, useState } from "react";
import { useNavigate, useParams, useSearch } from "@tanstack/react-router";
import { History, RotateCcw } from "lucide-react";
import { useCan } from "../../auth";
import { Badge, Button, Card, CardHeader, Dialog, DialogContent, DiffView, HarnessBadge, Select, cn, useToast } from "../../ui";
import { dateTime, relativeTime } from "../../lib/format";
import { specFieldChanges } from "../../lib/spec";
import { SpecFieldTable } from "../../components/app/SpecChanges";
import { useAgentWorkspace } from "./context";

export const VersionsTab: React.FC = () => {
  const ws = useAgentWorkspace();
  const { agent } = ws;
  const can = useCan();
  const toast = useToast();
  // Served at /agents/$agentId/versions (latest) and /agents/$agentId/versions/$version, so a
  // selected version has a shareable URL. ?a= picks the version to compare against.
  const params = useParams({ strict: false }) as { version?: string };
  const search = useSearch({ strict: false }) as { a?: number; b?: number };
  const navigate = useNavigate();
  const [confirmRestore, setConfirmRestore] = useState(false);
  const show = (target: number, base?: number) =>
    void navigate({
      to: "/agents/$agentId/versions/$version",
      params: { agentId: agent.id, version: String(target) },
      search: base !== undefined && base !== target ? { a: base } : {},
      replace: true,
    });

  const versions = useMemo(
    () => Object.keys(agent.versions).map(Number).sort((a, b) => b - a),
    [agent.versions],
  );
  const fromUrl = params.version !== undefined ? Number(params.version) : search.b;
  const b = fromUrl && agent.versions[String(fromUrl)] ? fromUrl : agent.latestVersion;
  const a = search.a && agent.versions[String(search.a)] ? search.a : versions.find((v) => v < b) ?? b;
  const envOf = (v: number) => Object.entries(agent.environments ?? {}).filter(([, ver]) => ver === v).map(([e]) => e);
  const strip = (v: number) => {
    const s = structuredClone(agent.versions[String(v)]);
    if (s?.metadata) delete s.metadata.version;
    return JSON.stringify(s, null, 2);
  };
  const fields = useMemo(() => specFieldChanges(agent.versions[String(a)], agent.versions[String(b)]), [agent.versions, a, b]);
  const restore = () => {
    ws.loadVersion(b);
    setConfirmRestore(false);
    toast({ title: `Loaded v${b} into your draft`, description: "Review it in Build, then publish to roll forward.", tone: "success" });
    void navigate({ to: "/agents/$agentId/build", params: { agentId: agent.id } });
  };

  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto grid max-w-[1600px] gap-6 px-6 py-6 lg:grid-cols-[360px_1fr]">
        <Card className="h-fit">
          <CardHeader title="Version history" description="Published versions never change. Select two to compare." />
          <ol className="divide-y divide-line-subtle" data-testid="version-list">
            {versions.map((v) => {
              const meta = agent.versionMeta?.[String(v)];
              const spec = agent.versions[String(v)];
              const envs = envOf(v);
              const selected = v === b;
              return (
                <li key={v}>
                  <button
                    type="button"
                    data-testid="version-row"
                    aria-pressed={selected}
                    onClick={() => show(v, versions.find((x) => x < v) ?? v)}
                    className={cn(
                      "flex w-full cursor-pointer flex-col gap-1 px-4 py-3 text-left hover:bg-subtle",
                      selected && "bg-accent-subtle/60",
                    )}
                  >
                    <div className="flex items-center gap-2">
                      <span className="font-mono text-[13px] font-semibold text-fg">v{v}</span>
                      {v === agent.latestVersion && <Badge tone="accent">Latest</Badge>}
                      {envs.map((e) => (
                        <Badge key={e} tone={e === "prod" ? "success" : "info"}>
                          {e}
                        </Badge>
                      ))}
                      <span className="ml-auto text-xs text-fg-muted" title={dateTime(meta?.createdAt)}>
                        {relativeTime(meta?.createdAt)}
                      </span>
                    </div>
                    <p className="line-clamp-2 text-[13px] text-fg-secondary">{meta?.note || <span className="text-fg-muted">No release note</span>}</p>
                    <div className="flex items-center gap-2 text-xs text-fg-muted">
                      <HarnessBadge harness={spec.runtime.harness} />
                      <span className="truncate font-mono">{spec.runtime.model}</span>
                      {meta?.author && <span className="ml-auto truncate">{meta.author}</span>}
                    </div>
                  </button>
                </li>
              );
            })}
          </ol>
        </Card>

        <Card className="min-w-0">
          <div className="flex flex-wrap items-center justify-between gap-3 border-b border-line-subtle px-4 py-3">
            <div className="flex items-center gap-2 text-[13px]">
              <span className="text-fg-muted">Compare</span>
              <Select aria-label="Base version" className="h-7 w-24 font-mono text-xs" value={a} onChange={(e) => show(b, Number(e.target.value))}>
                {versions.map((v) => (
                  <option key={v} value={v}>
                    v{v}
                  </option>
                ))}
              </Select>
              <span className="text-fg-muted">→</span>
              <Select aria-label="Target version" className="h-7 w-24 font-mono text-xs" value={b} onChange={(e) => show(Number(e.target.value), a)}>
                {versions.map((v) => (
                  <option key={v} value={v}>
                    v{v}
                  </option>
                ))}
              </Select>
            </div>
            {can("developer") && b !== agent.latestVersion && (
              <Button
                size="sm"
                onClick={() => (ws.dirty ? setConfirmRestore(true) : restore())}
                data-testid="restore-version-btn"
              >
                <RotateCcw /> Restore v{b} to draft
              </Button>
            )}
          </div>
          <div className="p-4">
            {a === b ? (
              <div className="flex flex-col items-center gap-2 py-10 text-center text-[13px] text-fg-muted">
                <History className="size-5" />
                Only one version so far. Publish a change to compare versions.
              </div>
            ) : (
              <div className="flex flex-col gap-4">
                {fields.length > 0 ? (
                  <SpecFieldTable fields={fields} beforeLabel={`v${a}`} afterLabel={`v${b}`} />
                ) : (
                  <p className="text-[13px] text-fg-muted">No field-level changes outside the instructions.</p>
                )}
                <DiffView before={strip(a)} after={strip(b)} beforeLabel={`v${a}`} afterLabel={`v${b}`} />
              </div>
            )}
          </div>
        </Card>
        <Dialog open={confirmRestore} onOpenChange={setConfirmRestore}>
          <DialogContent
            title={`Replace your unsaved draft with v${b}?`}
            description="Your draft has changes that haven't been published. Restoring this version replaces them."
            footer={
              <>
                <Button onClick={() => setConfirmRestore(false)}>Keep my draft</Button>
                <Button variant="danger" onClick={restore} data-testid="confirm-restore-version">
                  Replace draft with v{b}
                </Button>
              </>
            }
          >
            <p className="text-[13px] text-fg-secondary">
              To keep your changes, publish them first, then restore v{b} as the next version.
            </p>
          </DialogContent>
        </Dialog>
      </div>
    </div>
  );
};
