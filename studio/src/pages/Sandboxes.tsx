import React, { useState } from "react";
import { Link } from "@tanstack/react-router";
import type { SandboxEnvironment, SandboxEnvironmentInput } from "@yaaf-ai/react";
import { Box, Plus, RefreshCw, Trash2 } from "lucide-react";
import { useDeleteSandboxEnvironment, useRebuildSandboxEnvironment, useSandboxEnvironments, useSaveSandboxEnvironment } from "../api/hooks";
import { useCan } from "../auth";
import { ReadOnlyNotice, RoleGate } from "../components/app/common";
import { ErrorState, RefreshError } from "../components/app/ErrorState";
import { friendlyMessage } from "../lib/errors";
import { relativeTime } from "../lib/format";
import { DOCS } from "../shell/docs";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import {
  Button,
  Card,
  Dialog,
  DialogContent,
  EmptyState,
  Field,
  IconButton,
  Input,
  Segmented,
  Sheet,
  SheetContent,
  Skeleton,
  SwitchRow,
  Textarea,
  useToast,
} from "../ui";

const lines = (s: string) =>
  s
    .split("\n")
    .map((l) => l.trim())
    .filter(Boolean);

/** "2 CPUs, 4 GB memory", or what applies when no size is set. */
function sizeOf(e: SandboxEnvironment): string {
  const r = e.resources ?? {};
  const parts = [
    r.cpu ? `${r.cpu} ${r.cpu === 1 ? "CPU" : "CPUs"}` : "",
    r.memoryMb ? `${+(r.memoryMb / 1024).toFixed(2)} GB memory` : "",
    r.diskGb ? `${r.diskGb} GB disk` : "",
  ].filter(Boolean);
  return parts.join(", ") || "Default";
}

function networkOf(e: SandboxEnvironment): string {
  if (e.network.access === "open") return "Any public host";
  const n = e.network.allowedHosts?.length ?? 0;
  const parts = [n ? `${n} ${n === 1 ? "host" : "hosts"}` : "", e.network.packageRegistries ? "package registries" : ""].filter(Boolean);
  return parts.join(" and ") || "No access";
}

export const SandboxesPage: React.FC = () => {
  const q = useSandboxEnvironments();
  const can = useCan();
  const admin = can("admin");
  const toast = useToast();
  const rebuild = useRebuildSandboxEnvironment();
  const del = useDeleteSandboxEnvironment();
  const [editing, setEditing] = useState<SandboxEnvironment | "new" | null>(null);
  const [removing, setRemoving] = useState<SandboxEnvironment | null>(null);
  const envs = q.data?.sandboxEnvironments ?? [];

  return (
    <Page>
      <PageHeader
        title="Sandboxes"
        description="The machine an agent works in: its image, packages, size, and the hosts it can reach."
        actions={
          <RoleGate min="admin">
            <Button variant="primary" onClick={() => setEditing("new")} data-testid="new-sandbox-btn">
              <Plus /> New environment
            </Button>
          </RoleGate>
        }
      />
      <PageBody wide>
        {!admin && <ReadOnlyNotice min="admin" what="sandbox environments" />}
        <RefreshError q={q} what="sandbox environments" />
        <Card>
          {q.isPending ? (
            <Skeleton className="m-4 h-24" />
          ) : q.isError && !q.data ? (
            <ErrorState error={q.error} what="sandbox environments" onRetry={() => void q.refetch()} retrying={q.isFetching} />
          ) : envs.length === 0 ? (
            <EmptyState
              icon={<Box />}
              title="No sandbox environments"
              description={
                <>
                  Without one, an agent works in yaaf's own image, with the network access of the cluster it runs on.{" "}
                  <a href={DOCS.sandboxEnvironments} target="_blank" rel="noreferrer" className="text-accent-text hover:underline">
                    What an environment sets
                  </a>
                </>
              }
            />
          ) : (
            <table className="w-full text-[13px]" data-testid="sandboxes-table">
              <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
                <tr>
                  <th className="px-4 py-2 font-medium">Name</th>
                  <th className="px-4 py-2 font-medium">Image</th>
                  <th className="px-4 py-2 font-medium">Size</th>
                  <th className="px-4 py-2 font-medium">Network</th>
                  <th className="px-4 py-2 font-medium">Used by</th>
                  <th className="px-4 py-2 font-medium">Changed</th>
                  <th className="px-4 py-2" />
                </tr>
              </thead>
              <tbody className="divide-y divide-line-subtle">
                {envs.map((e) => (
                  <tr key={e.id} data-testid="sandbox-row">
                    <td className="px-4 py-2.5">
                      <button type="button" className="cursor-pointer text-left font-medium text-fg hover:text-accent-text hover:underline" onClick={() => setEditing(e)}>
                        {e.name}
                      </button>
                      {e.description && <div className="text-xs text-fg-muted">{e.description}</div>}
                    </td>
                    <td className="max-w-56 truncate px-4 py-2.5 font-mono text-xs text-fg-secondary">{e.image || "yaaf's own"}</td>
                    <td className="px-4 py-2.5 text-fg-secondary">{sizeOf(e)}</td>
                    <td className="px-4 py-2.5 text-fg-secondary">{networkOf(e)}</td>
                    <td className="px-4 py-2.5">
                      {e.agents.length === 0 ? (
                        <span className="text-fg-muted">No agents</span>
                      ) : (
                        <span className="flex flex-wrap gap-x-2">
                          {e.agents.map((a) => (
                            <Link key={a.id} to="/agents/$agentId/build" params={{ agentId: a.id }} className="text-fg hover:text-accent-text hover:underline">
                              {a.name}
                            </Link>
                          ))}
                        </span>
                      )}
                    </td>
                    <td className="whitespace-nowrap px-4 py-2.5 text-xs text-fg-muted">{relativeTime(e.updatedAt)}</td>
                    <td className="whitespace-nowrap px-4 py-2.5 text-right">
                      {admin && (
                        <span className="inline-flex gap-1">
                          <IconButton
                            label={`Set up ${e.name} again`}
                            icon={<RefreshCw />}
                            data-testid="sandbox-rebuild"
                            disabled={rebuild.isPending}
                            onClick={() =>
                              rebuild.mutate(e.id, {
                                onSuccess: () => toast({ title: "The next run sets it up again", description: "It installs the packages and runs the setup script from scratch.", tone: "success" }),
                                onError: (err) => toast({ title: "Couldn't reset the environment", description: friendlyMessage(err), tone: "danger" }),
                              })
                            }
                          />
                          <IconButton label={`Delete ${e.name}`} icon={<Trash2 />} data-testid="sandbox-delete" onClick={() => setRemoving(e)} />
                        </span>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </Card>
      </PageBody>

      <Sheet open={editing !== null} onOpenChange={(o) => !o && setEditing(null)}>
        {editing !== null && (
          <EnvironmentForm
            key={editing === "new" ? "new" : editing.id}
            saved={editing === "new" ? null : editing}
            registries={q.data?.packageRegistryHosts ?? []}
            readOnly={!admin}
            onClose={() => setEditing(null)}
          />
        )}
      </Sheet>

      <Dialog open={!!removing} onOpenChange={(o) => !o && setRemoving(null)}>
        <DialogContent
          size="sm"
          title={`Delete ${removing?.name ?? "environment"}?`}
          description={
            removing?.agents.length
              ? `${removing.agents.map((a) => a.name).join(", ")} ${removing.agents.length === 1 ? "uses" : "use"} it. Choose another environment there first.`
              : "No agent uses it."
          }
          footer={
            <>
              <Button onClick={() => setRemoving(null)}>Cancel</Button>
              <Button
                variant="danger"
                disabled={!!removing?.agents.length}
                loading={del.isPending}
                data-testid="sandbox-delete-confirm"
                onClick={() =>
                  removing &&
                  del.mutate(removing.id, {
                    onSuccess: () => {
                      toast({ title: "Environment deleted", tone: "success" });
                      setRemoving(null);
                    },
                    onError: (err) => toast({ title: "Couldn't delete the environment", description: friendlyMessage(err), tone: "danger" }),
                  })
                }
              >
                Delete
              </Button>
            </>
          }
        >
          {null}
        </DialogContent>
      </Dialog>
    </Page>
  );
};

const EnvironmentForm: React.FC<{ saved: SandboxEnvironment | null; registries: string[]; readOnly: boolean; onClose: () => void }> = ({
  saved,
  registries,
  readOnly,
  onClose,
}) => {
  const save = useSaveSandboxEnvironment();
  const toast = useToast();
  const [name, setName] = useState(saved?.name ?? "");
  const [description, setDescription] = useState(saved?.description ?? "");
  const [image, setImage] = useState(saved?.image ?? "");
  const [npm, setNpm] = useState((saved?.packages?.npm ?? []).join("\n"));
  const [pip, setPip] = useState((saved?.packages?.pip ?? []).join("\n"));
  const [script, setScript] = useState(saved?.setupScript ?? "");
  const [cpu, setCpu] = useState(saved?.resources?.cpu ? String(saved.resources.cpu) : "");
  const [memory, setMemory] = useState(saved?.resources?.memoryMb ? String(saved.resources.memoryMb / 1024) : "");
  const [disk, setDisk] = useState(saved?.resources?.diskGb ? String(saved.resources.diskGb) : "");
  const [access, setAccess] = useState<"limited" | "open">(saved?.network.access ?? "limited");
  const [hosts, setHosts] = useState((saved?.network.allowedHosts ?? []).join("\n"));
  const [packageRegistries, setPackageRegistries] = useState(saved?.network.packageRegistries ?? false);

  const number = (s: string) => (s.trim() === "" ? undefined : Number(s));
  const badNumber = [cpu, memory, disk].some((s) => s.trim() !== "" && !(Number(s) > 0)) || !Number.isInteger(number(disk) ?? 1);
  const needsRegistry = access === "limited" && !packageRegistries && lines(npm + "\n" + pip).length > 0 && lines(hosts).length === 0;
  const memoryMb = number(memory);

  const input: SandboxEnvironmentInput = {
    name: name.trim(),
    description: description.trim() || undefined,
    image: image.trim() || undefined,
    packages: { npm: lines(npm), pip: lines(pip) },
    setupScript: script.trim() ? script : undefined,
    resources: { cpu: number(cpu), memoryMb: memoryMb === undefined ? undefined : Math.round(memoryMb * 1024), diskGb: number(disk) },
    network: { access, allowedHosts: lines(hosts), packageRegistries: packageRegistries || undefined },
  };

  return (
    <SheetContent
      className="max-w-2xl"
      title={saved ? saved.name : "New sandbox environment"}
      description="Agents on any harness can use it, on the docker, kubernetes and gke-gvisor drivers."
      footer={
        <>
          <Button onClick={onClose}>{readOnly ? "Close" : "Cancel"}</Button>
          {!readOnly && (
            <Button
              variant="primary"
              disabled={!name.trim() || badNumber}
              loading={save.isPending}
              data-testid="sandbox-save"
              onClick={() =>
                save.mutate(
                  { id: saved?.id, input },
                  {
                    onSuccess: () => {
                      toast({ title: saved ? "Environment saved" : "Environment created", description: saved ? "Agents that use it get the change in their next run." : undefined, tone: "success" });
                      onClose();
                    },
                  },
                )
              }
            >
              {saved ? "Save" : "Create"}
            </Button>
          )}
        </>
      }
    >
      <fieldset disabled={readOnly} className="flex min-w-0 flex-col gap-6">
        {save.isError && (
          <p role="alert" className="text-[13px] text-danger" data-testid="sandbox-error">
            {friendlyMessage(save.error)}
          </p>
        )}
        <div className="grid gap-4 md:grid-cols-2">
          <Field label="Name" htmlFor="sandbox-name">
            <Input id="sandbox-name" data-testid="sandbox-name" value={name} onChange={(e) => setName(e.target.value)} />
          </Field>
          <Field label="Description" htmlFor="sandbox-description">
            <Input id="sandbox-description" value={description} onChange={(e) => setDescription(e.target.value)} />
          </Field>
        </div>

        <Field
          label="Image"
          htmlFor="sandbox-image"
          hint="Any Linux image with a shell and glibc, such as Debian or Ubuntu. Alpine doesn't work. Leave it empty for yaaf's own image, which has Node 22, or Python 3.12 for google-adk and antigravity-sdk. Those two need it empty."
        >
          <Input id="sandbox-image" data-testid="sandbox-image" className="font-mono" placeholder="python:3.12-slim" value={image} onChange={(e) => setImage(e.target.value)} />
        </Field>

        <section className="flex flex-col gap-4">
          <h3 className="text-[13px] font-semibold text-fg">Network</h3>
          <Segmented
            label="Network access"
            value={access}
            onChange={(v) => setAccess(v as "limited" | "open")}
            options={[
              { value: "limited", label: "Only these hosts", testId: "sandbox-access-limited" },
              { value: "open", label: "Any public host", testId: "sandbox-access-open" },
            ]}
          />
          {access === "limited" && (
            <>
              <Field label="Allowed hosts" htmlFor="sandbox-hosts" hint="One per line, such as api.example.com, *.example.com or db.example.com:5432. Without a port, 80 and 443 are allowed.">
                <Textarea id="sandbox-hosts" data-testid="sandbox-hosts" className="font-mono" value={hosts} onChange={(e) => setHosts(e.target.value)} />
              </Field>
              <SwitchRow
                id="sandbox-registries"
                label="Package registries"
                description={`Also allow ${registries.slice(0, 4).join(", ")} and the public registries for Go, Rust, Ruby and Java.`}
                checked={packageRegistries}
                disabled={readOnly}
                onCheckedChange={setPackageRegistries}
              />
            </>
          )}
          <p className="text-xs text-fg-muted">Private addresses can't be reached unless the cluster's operator allows them. The model and the agent's tool servers don't need an entry.</p>
        </section>

        <section className="flex flex-col gap-4">
          <h3 className="text-[13px] font-semibold text-fg">Setup</h3>
          <div className="grid gap-4 md:grid-cols-2">
            <Field label="npm packages" htmlFor="sandbox-npm" hint="One per line, such as typescript@5.9.2.">
              <Textarea id="sandbox-npm" data-testid="sandbox-npm" className="font-mono" value={npm} onChange={(e) => setNpm(e.target.value)} />
            </Field>
            <Field label="Python packages" htmlFor="sandbox-pip" hint="One per line, such as requests==2.32.5. The image needs Python.">
              <Textarea id="sandbox-pip" data-testid="sandbox-pip" className="font-mono" value={pip} onChange={(e) => setPip(e.target.value)} />
            </Field>
          </div>
          {needsRegistry && (
            <p className="text-xs text-warning" data-testid="sandbox-registry-hint">
              The packages can't be installed until you allow the package registries.
            </p>
          )}
          <Field
            label="Setup script"
            htmlFor="sandbox-script"
            hint="Runs once, after the packages, and again when you change it. Runs get what it puts in /env, and can't change it. Don't put secrets in it."
          >
            <Textarea id="sandbox-script" data-testid="sandbox-script" className="min-h-32 font-mono" value={script} onChange={(e) => setScript(e.target.value)} />
          </Field>
        </section>

        <section className="flex flex-col gap-4">
          <h3 className="text-[13px] font-semibold text-fg">Size</h3>
          <div className="grid grid-cols-3 gap-4">
            <Field label="CPUs" htmlFor="sandbox-cpu">
              <Input id="sandbox-cpu" data-testid="sandbox-cpu" inputMode="decimal" placeholder="Default" value={cpu} onChange={(e) => setCpu(e.target.value)} />
            </Field>
            <Field label="Memory (GB)" htmlFor="sandbox-memory">
              <Input id="sandbox-memory" data-testid="sandbox-memory" inputMode="decimal" placeholder="Default" value={memory} onChange={(e) => setMemory(e.target.value)} />
            </Field>
            <Field label="Disk (GB)" htmlFor="sandbox-disk">
              <Input id="sandbox-disk" data-testid="sandbox-disk" inputMode="numeric" placeholder="Default" value={disk} onChange={(e) => setDisk(e.target.value)} />
            </Field>
          </div>
          <p className="text-xs text-fg-muted">The disk size applies on Kubernetes. The cluster's operator sets the most that an environment can ask for.</p>
        </section>
      </fieldset>
    </SheetContent>
  );
};
