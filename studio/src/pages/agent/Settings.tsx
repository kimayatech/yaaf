import React, { useState } from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { AlertTriangle, Archive, ArchiveRestore, Trash2, Upload } from "lucide-react";
import { useArchiveAgent, useDeleteAgent } from "../../api/hooks";
import { Button, Card, CardBody, CardHeader, CopyButton, Dialog, DialogContent, Field, Input, KeyValue, useToast } from "../../ui";
import { dateTime } from "../../lib/format";
import { RoleGate } from "../../components/app/common";
import { useCan } from "../../auth";
import { friendlyMessage } from "../../lib/errors";
import { useAgentWorkspace } from "./context";

export const AgentSettingsTab: React.FC = () => {
  const ws = useAgentWorkspace();
  const { agent, published } = ws;
  const can = useCan();
  const archive = useArchiveAgent(agent.id);
  const del = useDeleteAgent();
  const toast = useToast();
  const navigate = useNavigate();
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [typed, setTyped] = useState("");
  const name = published?.metadata?.name || agent.id;
  const draftName = ws.draft.metadata?.name ?? "";
  const draftDesc = ws.draft.metadata?.description ?? "";
  const identityChanged = draftName !== (published?.metadata?.name ?? "") || draftDesc !== (published?.metadata?.description ?? "");
  const setMeta = (patch: { name?: string; description?: string }) =>
    ws.setDraft({ ...ws.draft, metadata: { ...ws.draft.metadata, ...patch } });

  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex max-w-3xl flex-col gap-6 px-6 py-6">
        <Card>
          <CardHeader
            title="Name & description"
            description="Changes go into your draft and take effect when you publish a new version."
            actions={
              identityChanged ? (
                <RoleGate min="developer">
                  <Button size="sm" variant="primary" onClick={ws.openPublish} data-testid="settings-publish-btn">
                    <Upload /> Publish
                  </Button>
                </RoleGate>
              ) : null
            }
          />
          <CardBody>
            <fieldset disabled={!can("developer")} className="grid gap-4 md:grid-cols-2">
              <Field label="Name" htmlFor="settings-name" error={draftName.trim() ? undefined : "A name is required to publish."}>
                <Input id="settings-name" data-testid="settings-name-input" value={draftName} onChange={(e) => setMeta({ name: e.target.value })} />
              </Field>
              <Field label="Description" htmlFor="settings-desc">
                <Input
                  id="settings-desc"
                  data-testid="settings-desc-input"
                  value={draftDesc}
                  placeholder="What does this agent do?"
                  onChange={(e) => setMeta({ description: e.target.value })}
                />
              </Field>
            </fieldset>
          </CardBody>
        </Card>

        <Card>
          <CardHeader title="Details" />
          <CardBody>
            <KeyValue
              items={[
                [
                  "Agent ID",
                  <span className="flex items-center gap-2 font-mono text-xs">
                    {agent.id} <CopyButton value={agent.id} label="Copy agent ID" />
                  </span>,
                ],
                ["Owner", agent.owner || "—"],
                ["Created", dateTime(agent.createdAt)],
                ["Last updated", dateTime(agent.updatedAt)],
                ["Versions", agent.latestVersion],
              ]}
            />
          </CardBody>
        </Card>

        <Card>
          <CardHeader
            title="Use it in your app"
            description="End users run the version deployed to prod. Your server mints their token, and your frontend renders <YaafChat>."
            actions={
              <Button asChild size="sm" data-testid="agent-embed-link">
                <Link to="/developers" search={{ tab: "embed" }}>
                  Embed guide
                </Link>
              </Button>
            }
          />
        </Card>

        <Card className="border-danger/40">
          <CardHeader title="Danger zone" />
          <CardBody className="flex flex-col divide-y divide-line-subtle py-0">
            <div className="flex items-center justify-between gap-6 py-4">
              <div className="flex flex-col gap-0.5">
                <span className="text-[13px] font-medium text-fg">{agent.archived ? "Restore agent" : "Archive agent"}</span>
                <span className="text-xs text-fg-muted">Archived agents are hidden from lists. Deployments and history are kept.</span>
              </div>
              <RoleGate min="developer">
                <Button
                  onClick={() =>
                    archive.mutate(!agent.archived, {
                      onSuccess: () => toast({ title: agent.archived ? "Agent restored" : "Agent archived", tone: "success" }),
                      onError: (e) => toast({ title: "Couldn't update agent", description: friendlyMessage(e, "this agent"), tone: "danger" }),
                    })
                  }
                  loading={archive.isPending}
                >
                  {agent.archived ? <ArchiveRestore /> : <Archive />} {agent.archived ? "Restore" : "Archive"}
                </Button>
              </RoleGate>
            </div>
            <div className="flex items-center justify-between gap-6 py-4">
              <div className="flex flex-col gap-0.5">
                <span className="text-[13px] font-medium text-fg">Delete agent</span>
                <span className="text-xs text-fg-muted">Permanently deletes the agent with its versions, threads, files and runs. This can't be undone.</span>
              </div>
              <RoleGate min="admin">
                <Button variant="danger" onClick={() => setConfirmOpen(true)} data-testid="delete-agent-btn">
                  <Trash2 /> Delete
                </Button>
              </RoleGate>
            </div>
          </CardBody>
        </Card>
      </div>

      <Dialog open={confirmOpen} onOpenChange={(o) => (setConfirmOpen(o), setTyped(""))}>
        <DialogContent
          size="sm"
          title={`Delete ${name}?`}
          description="This permanently deletes the agent's versions, deployments, threads, files, runs, evals and schedules."
          footer={
            <>
              <Button onClick={() => setConfirmOpen(false)}>Cancel</Button>
              <Button
                variant="danger"
                disabled={typed !== name}
                loading={del.isPending}
                onClick={() =>
                  del.mutate(agent.id, {
                    onSuccess: () => {
                      toast({ title: `Deleted ${name}`, tone: "success" });
                      // The confirmation above covered the unsaved draft too; don't ask twice.
                      void navigate({ to: "/agents", ignoreBlocker: true });
                    },
                    onError: (e) => toast({ title: "Delete failed", description: friendlyMessage(e, "this agent"), tone: "danger" }),
                  })
                }
                data-testid="delete-agent-confirm"
              >
                Delete permanently
              </Button>
            </>
          }
        >
          {ws.dirty && (
            <p role="alert" className="mb-3 flex gap-2 rounded-sm border border-warning/40 bg-warning-subtle px-3 py-2 text-[13px] text-fg" data-testid="delete-unsaved-warning">
              <AlertTriangle className="mt-0.5 size-4 shrink-0 text-warning" /> Your unpublished draft changes will be lost too.
            </p>
          )}
          <Field label={`Type ${name} to confirm`} htmlFor="delete-confirm">
            <Input id="delete-confirm" value={typed} onChange={(e) => setTyped(e.target.value)} autoComplete="off" />
          </Field>
        </DialogContent>
      </Dialog>
    </div>
  );
};
