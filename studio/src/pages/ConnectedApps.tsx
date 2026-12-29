import React, { useState } from "react";
import { Plug, Unplug } from "lucide-react";
import type { ConnectedApp } from "@yaaf-ai/react";
import { useConnectedApps, useDisconnectApp } from "../api/hooks";
import { Badge, Button, Card, CardBody, CardHeader, CopyButton, Dialog, DialogContent, EmptyState, Input, Skeleton, useToast } from "../ui";
import { ErrorState, RefreshError } from "../components/app/ErrorState";
import { DOCS } from "../shell/docs";
import { friendlyMessage } from "../lib/errors";
import { relativeTime } from "../lib/format";

const PERMISSION_LABEL = { read: "Read", build: "Build", publish: "Publish" } as const;

function host(url: string): string {
  try {
    return new URL(url).hostname;
  } catch {
    return url;
  }
}

export const ConnectedApps: React.FC = () => {
  const q = useConnectedApps();
  const disconnect = useDisconnectApp();
  const toast = useToast();
  const [ending, setEnding] = useState<ConnectedApp | null>(null);
  const apps = q.data?.apps ?? [];
  const url = q.data?.mcpUrl ?? "";

  return (
    <div className="flex max-w-5xl flex-col gap-6">
      <Card>
        <CardHeader title="Connect an AI app" description="Set up yaaf and create, test and publish agents from Claude, ChatGPT or another app that supports MCP." />
        <CardBody className="flex flex-col gap-3 text-[13px] text-fg-secondary">
          {q.isPending ? (
            <Skeleton className="h-9 max-w-xl" />
          ) : url ? (
            <>
              <p>Add this address in the app as a custom connector or remote MCP server. The app then opens yaaf, where you sign in and choose what it can do.</p>
              <div className="flex max-w-xl items-center gap-2">
                <Input readOnly aria-label="MCP server address" value={url} className="font-mono text-xs" data-testid="mcp-url" onFocus={(e) => e.target.select()} />
                <CopyButton value={url} label="Copy address" />
              </div>
            </>
          ) : (
            <p data-testid="mcp-off">
              Apps can't sign in to this server yet: its public URL has to be set to an https address.{" "}
              <a href={`${DOCS.selfHosting}#connect-ai-apps-mcp`} target="_blank" rel="noreferrer" className="text-accent-text hover:underline">
                How to set it
              </a>
            </p>
          )}
        </CardBody>
      </Card>

      <RefreshError q={q} what="connected apps" />
      <Card>
        {q.isPending ? (
          <Skeleton className="m-4 h-24" />
        ) : q.isError && !q.data ? (
          <ErrorState error={q.error} what="connected apps" onRetry={() => void q.refetch()} retrying={q.isFetching} />
        ) : apps.length === 0 ? (
          <EmptyState icon={<Plug />} title="No connected apps" description="Apps that people connect to this workspace are listed here." />
        ) : (
          <table className="w-full text-[13px]" data-testid="connected-apps-table">
            <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
              <tr>
                <th className="px-4 py-2 font-medium">App</th>
                <th className="px-4 py-2 font-medium">Acts as</th>
                <th className="px-4 py-2 font-medium">Can</th>
                <th className="px-4 py-2 font-medium">Connected</th>
                <th className="px-4 py-2 font-medium">Last used</th>
                <th className="px-4 py-2" />
              </tr>
            </thead>
            <tbody className="divide-y divide-line-subtle">
              {apps.map((a) => (
                <tr key={a.id} data-testid="connected-app-row">
                  <td className="px-4 py-2.5">
                    <div className="font-medium text-fg">{a.name}</div>
                    <div className="font-mono text-xs text-fg-muted">{host(a.clientId)}</div>
                  </td>
                  <td className="px-4 py-2.5 text-fg-secondary">{a.email}</td>
                  <td className="px-4 py-2.5">
                    <div className="flex flex-wrap gap-1">
                      {a.permissions.map((p) => (
                        <Badge key={p} tone="outline">
                          {PERMISSION_LABEL[p]}
                        </Badge>
                      ))}
                    </div>
                  </td>
                  <td className="px-4 py-2.5 text-xs text-fg-muted">{relativeTime(a.createdAt)}</td>
                  <td className="px-4 py-2.5 text-xs text-fg-muted">{relativeTime(a.lastUsedAt)}</td>
                  <td className="whitespace-nowrap px-4 py-2.5 text-right">
                    <Button size="sm" variant="ghost" onClick={() => setEnding(a)} data-testid="disconnect-app">
                      <Unplug /> Disconnect
                    </Button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Card>

      <Dialog open={!!ending} onOpenChange={(o) => !o && setEnding(null)}>
        <DialogContent
          size="sm"
          title={`Disconnect ${ending?.name ?? "app"}?`}
          description={`It can no longer use this workspace as ${ending?.email ?? ""}. Agents it created stay.`}
          footer={
            <>
              <Button onClick={() => setEnding(null)}>Cancel</Button>
              <Button
                variant="danger"
                loading={disconnect.isPending}
                data-testid="disconnect-app-confirm"
                onClick={() =>
                  ending &&
                  disconnect.mutate(ending.id, {
                    onSuccess: () => {
                      toast({ title: "App disconnected", tone: "success" });
                      setEnding(null);
                    },
                    onError: (err) => toast({ title: "Couldn't disconnect", description: friendlyMessage(err), tone: "danger" }),
                  })
                }
              >
                Disconnect
              </Button>
            </>
          }
        >
          {null}
        </DialogContent>
      </Dialog>
    </div>
  );
};
