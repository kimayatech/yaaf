import React, { useState } from "react";
import type { GitAccess, GitAccessInput } from "@yaaf-ai/react";
import { CheckCircle2, ExternalLink, FolderGit2, PlugZap, Plus, Trash2, Webhook } from "lucide-react";
import { useDeleteGitAccess, useGitAccess, useGitHubAppEvents, useSaveGitAccess, useSetGitHubAppEvents, useTestGitAccess } from "../api/hooks";
import { ErrorState, RefreshError } from "../components/app/ErrorState";
import { friendlyMessage } from "../lib/errors";
import { relativeTime } from "../lib/format";
import { DOCS } from "../shell/docs";
import { Button, Card, Dialog, DialogContent, EmptyState, Field, IconButton, Input, Segmented, Sheet, SheetContent, Skeleton, SwitchRow, Textarea, useToast } from "../ui";

const lines = (s: string) =>
  s
    .split("\n")
    .map((l) => l.trim())
    .filter(Boolean);

const KIND = { github_app: "GitHub App", token: "Access token" } as const;

/** The workspace's credentials for Git hosts, a tab of the Integrations page. */
export const GitAccessTab: React.FC<{ isAdmin: boolean }> = ({ isAdmin }) => {
  const q = useGitAccess();
  const [editing, setEditing] = useState<GitAccess | "new" | null>(null);
  const [testing, setTesting] = useState<GitAccess | null>(null);
  const [receiving, setReceiving] = useState<GitAccess | null>(null);
  const [removing, setRemoving] = useState<GitAccess | null>(null);
  const del = useDeleteGitAccess();
  const toast = useToast();
  const all = q.data ?? [];

  return (
    <div className="flex flex-col gap-3">
      <div className="flex items-start justify-between gap-4">
        <p className="text-[13px] text-fg-muted">
          Lets agents clone private repositories and push branches. An agent never gets the credential itself.{" "}
          <a href={DOCS.repositories} target="_blank" rel="noreferrer" className="text-accent-text hover:underline">
            How agents use repositories
          </a>
        </p>
        {isAdmin && (
          <Button onClick={() => setEditing("new")} data-testid="new-git-access-btn">
            <Plus /> Add Git access
          </Button>
        )}
      </div>
      <RefreshError q={q} what="Git access" />
      <Card>
        {q.isPending ? (
          <Skeleton className="m-4 h-24" />
        ) : q.isError && !q.data ? (
          <ErrorState error={q.error} what="Git access" onRetry={() => void q.refetch()} retrying={q.isFetching} />
        ) : all.length === 0 ? (
          <EmptyState
            icon={<FolderGit2 />}
            title="No Git access"
            description={isAdmin ? "Agents can read public repositories. Add a GitHub App or an access token for the others." : "Agents can read public repositories. An admin can add access to others."}
          />
        ) : (
          <table className="w-full text-[13px]">
            <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
              <tr>
                <th className="px-4 py-2 font-medium">Repositories</th>
                <th className="px-4 py-2 font-medium">Credential</th>
                <th className="px-4 py-2 font-medium">Agents may push</th>
                <th className="px-4 py-2 font-medium">Changed</th>
                <th className="px-4 py-2" />
              </tr>
            </thead>
            <tbody className="divide-y divide-line-subtle">
              {all.map((a) => (
                <tr key={a.id} data-testid="git-access-row">
                  <td className="px-4 py-2.5 font-mono text-xs">
                    {isAdmin ? (
                      <button type="button" className="cursor-pointer text-left text-fg hover:text-accent-text hover:underline" onClick={() => setEditing(a)}>
                        {a.repositories.join(", ")}
                      </button>
                    ) : (
                      a.repositories.join(", ")
                    )}
                  </td>
                  <td className="px-4 py-2.5">{KIND[a.kind]}</td>
                  <td className="px-4 py-2.5 font-mono text-xs">
                    {a.push.length ? a.push.join(", ") : <span className="font-sans text-fg-muted">Nothing</span>}
                    {a.pullRequests && <span className="block font-sans text-fg-muted">and open pull requests</span>}
                  </td>
                  <td className="px-4 py-2.5 text-fg-muted">{relativeTime(a.updatedAt)}</td>
                  <td className="px-4 py-2.5">
                    {isAdmin && (
                      <div className="flex justify-end gap-1">
                        <IconButton label="Test on a repository" size="sm" icon={<PlugZap />} onClick={() => setTesting(a)} data-testid="git-access-test" />
                        {a.kind === "github_app" && (
                          <IconButton label="Events for triggers" size="sm" icon={<Webhook />} onClick={() => setReceiving(a)} data-testid="git-access-events" />
                        )}
                        <IconButton label="Delete" size="sm" icon={<Trash2 />} onClick={() => setRemoving(a)} data-testid="git-access-delete" />
                      </div>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Card>

      <Sheet open={!!editing} onOpenChange={(o) => !o && setEditing(null)}>
        {editing && <GitAccessForm key={editing === "new" ? "new" : editing.id} saved={editing === "new" ? null : editing} onClose={() => setEditing(null)} />}
      </Sheet>
      <Dialog open={!!testing} onOpenChange={(o) => !o && setTesting(null)}>{testing && <TestDialog access={testing} onClose={() => setTesting(null)} />}</Dialog>
      <Dialog open={!!receiving} onOpenChange={(o) => !o && setReceiving(null)}>{receiving && <EventsDialog access={receiving} onClose={() => setReceiving(null)} />}</Dialog>
      <Dialog open={!!removing} onOpenChange={(o) => !o && setRemoving(null)}>
        <DialogContent
          size="sm"
          title="Delete this Git access?"
          description={`Agents can no longer push to ${removing?.repositories.join(", ")}, or clone what is private there. This doesn't revoke the credential at the Git host.`}
          footer={
            <>
              <Button onClick={() => setRemoving(null)}>Cancel</Button>
              <Button
                variant="danger"
                loading={del.isPending}
                data-testid="git-access-delete-confirm"
                onClick={() =>
                  removing &&
                  del.mutate(removing.id, {
                    onSuccess: () => {
                      toast({ title: "Git access deleted", tone: "success" });
                      setRemoving(null);
                    },
                    onError: (err) => toast({ title: "Couldn't delete the Git access", description: friendlyMessage(err), tone: "danger" }),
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
    </div>
  );
};

const GitAccessForm: React.FC<{ saved: GitAccess | null; onClose: () => void }> = ({ saved, onClose }) => {
  const save = useSaveGitAccess();
  const toast = useToast();
  const [kind, setKind] = useState<GitAccess["kind"]>(saved?.kind ?? "github_app");
  const [repositories, setRepositories] = useState((saved?.repositories ?? []).join("\n"));
  const [push, setPush] = useState((saved?.push ?? ["yaaf/*"]).join("\n"));
  const [pulls, setPulls] = useState(saved?.pullRequests ?? false);
  const [appId, setAppId] = useState(saved?.appId ?? "");
  const [username, setUsername] = useState(saved?.username ?? "");
  const [secret, setSecret] = useState("");
  const app = kind === "github_app";
  const keeps = saved?.kind === kind;
  // GitHub's hosts can't be told by name: a company's own server has any. These surely aren't.
  const mayPull = !/^(https?:\/\/)?(gitlab\.com|bitbucket\.org|codeberg\.org|dev\.azure\.com)\//i.test(lines(repositories)[0] ?? "");

  const input: GitAccessInput = {
    kind,
    repositories: lines(repositories),
    push: lines(push),
    pullRequests: pulls && mayPull,
    ...(app ? { appId: appId.trim(), privateKey: secret.trim() || undefined } : { username: username.trim() || undefined, token: secret.trim() || undefined }),
  };

  return (
    <SheetContent
      className="max-w-xl"
      title={saved ? "Git access" : "Add Git access"}
      description="For the repositories you name here. The credential is stored encrypted and can't be read back."
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button
            variant="primary"
            disabled={!input.repositories.length || (app && !appId.trim()) || (!keeps && !secret.trim())}
            loading={save.isPending}
            data-testid="git-access-save"
            onClick={() =>
              save.mutate(
                { id: saved?.id, input },
                {
                  onSuccess: () => {
                    toast({ title: saved ? "Git access saved" : "Git access added", tone: "success" });
                    onClose();
                  },
                },
              )
            }
          >
            {saved ? "Save" : "Add"}
          </Button>
        </>
      }
    >
      <div className="flex min-w-0 flex-col gap-5">
        {save.isError && (
          <p role="alert" className="text-[13px] text-danger" data-testid="git-access-error">
            {friendlyMessage(save.error)}
          </p>
        )}
        <Segmented
          label="Credential"
          value={kind}
          onChange={(v) => {
            setKind(v as GitAccess["kind"]);
            setSecret("");
          }}
          options={[
            { value: "github_app", label: "GitHub App", testId: "git-kind-app" },
            { value: "token", label: "Access token", testId: "git-kind-token" },
          ]}
        />
        <p className="text-xs text-fg-muted">
          {app
            ? "yaaf makes a token for one repository at a time, which ends after an hour. The app needs the repository permission Contents (read and write), and has to be installed on the repositories."
            : "Works with any Git host over HTTPS, such as GitLab or Bitbucket. yaaf uses the token as it is, so give it no more access than agents need."}
        </p>
        <Field label="Repositories" htmlFor="git-repositories" hint="One per line, all at the same host. github.com/acme/* stands for all of acme's.">
          <Textarea id="git-repositories" data-testid="git-repositories" className="font-mono" placeholder="github.com/acme/shop" value={repositories} onChange={(e) => setRepositories(e.target.value)} />
        </Field>
        <Field
          label="Branches that agents may push"
          htmlFor="git-push"
          hint="One per line. A * stands for any text. Leave it empty to let agents read only. An agent's settings can narrow this but not widen it."
        >
          <Textarea id="git-push" data-testid="git-push" className="font-mono" value={push} onChange={(e) => setPush(e.target.value)} />
        </Field>
        {mayPull && (
          <SwitchRow
            id="git-pulls"
            label="Let agents open pull requests"
            description={`Agents get GitHub's tools to open, change and comment on pull requests. They can't merge or approve.${app ? " The app also needs the permission Pull requests (read and write)." : ""}`}
            checked={pulls}
            onCheckedChange={setPulls}
          />
        )}
        {app ? (
          <>
            <Field label="App ID or client ID" htmlFor="git-app-id" hint="On the app's settings page at GitHub.">
              <Input id="git-app-id" data-testid="git-app-id" className="font-mono" value={appId} onChange={(e) => setAppId(e.target.value)} />
            </Field>
            <Field label="Private key" htmlFor="git-private-key" hint={keeps ? "Leave it empty to keep the saved one." : "The contents of the .pem file that GitHub gave you for the app."}>
              <Textarea
                id="git-private-key"
                data-testid="git-private-key"
                className="font-mono"
                autoComplete="off"
                spellCheck={false}
                placeholder="-----BEGIN RSA PRIVATE KEY-----"
                value={secret}
                onChange={(e) => setSecret(e.target.value)}
              />
            </Field>
          </>
        ) : (
          <>
            <Field label="Access token" htmlFor="git-token" hint={keeps ? "Leave it empty to keep the saved one." : undefined}>
              <Input id="git-token" data-testid="git-token" type="password" autoComplete="off" className="font-mono" value={secret} onChange={(e) => setSecret(e.target.value)} />
            </Field>
            <Field label="Username" htmlFor="git-username" hint="Most hosts take any name with a token. Leave it empty unless yours wants a certain one.">
              <Input id="git-username" data-testid="git-username" autoComplete="off" value={username} onChange={(e) => setUsername(e.target.value)} />
            </Field>
          </>
        )}
      </div>
    </SheetContent>
  );
};

const TestDialog: React.FC<{ access: GitAccess; onClose: () => void }> = ({ access, onClose }) => {
  const test = useTestGitAccess();
  const [repository, setRepository] = useState(access.repositories.find((r) => !r.endsWith("*")) ?? access.repositories[0].replace(/\*$/, ""));
  return (
    <DialogContent
      size="sm"
      title="Test Git access"
      description={access.push.length ? "Checks that the credential can push to this repository. Nothing is changed." : "Checks that the credential can read this repository."}
      footer={
        <>
          <Button onClick={onClose}>Close</Button>
          <Button
            variant="primary"
            disabled={!repository.trim() || repository.trim().endsWith("/")}
            loading={test.isPending}
            data-testid="git-access-run-test"
            onClick={() => test.mutate({ id: access.id, repository: repository.trim() })}
          >
            Test
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-3">
        <Field label="Repository" htmlFor="git-test-repository">
          <Input
            id="git-test-repository"
            data-testid="git-test-repository"
            className="font-mono"
            value={repository}
            onChange={(e) => {
              setRepository(e.target.value);
              test.reset();
            }}
          />
        </Field>
        <div role="status" className="text-[13px]" data-testid="git-test-result">
          {test.data?.ok && (
            <span className="flex items-center gap-1.5 text-success">
              <CheckCircle2 className="size-4" /> It works.
            </span>
          )}
          {test.data && !test.data.ok && <span className="text-danger">{test.data.error}</span>}
          {test.isError && <span className="text-danger">{friendlyMessage(test.error)}</span>}
        </div>
      </div>
    </DialogContent>
  );
};

/** Has the GitHub App send its events to this server, so that they can start agents. */
const EventsDialog: React.FC<{ access: GitAccess; onClose: () => void }> = ({ access, onClose }) => {
  const q = useGitHubAppEvents(access.id);
  const set = useSetGitHubAppEvents();
  const app = q.data;
  return (
    <DialogContent
      title="Events for triggers"
      description="A trigger can start an agent when something happens in these repositories, such as a new label on an issue. Agents that lead work also hear when checks of their pull requests fail."
      data-testid="git-events-dialog"
      footer={
        <>
          <Button onClick={onClose}>Close</Button>
          {app && !app.on && (
            <Button variant="primary" loading={set.isPending} onClick={() => set.mutate({ id: access.id, replace: !!app.otherUrl })}>
              {app.otherUrl ? "Replace the address" : "Turn on events"}
            </Button>
          )}
        </>
      }
    >
      <div className="flex flex-col gap-3 text-[13px]">
        {q.isPending && <Skeleton className="h-16" />}
        {q.isError && <span className="text-danger">{friendlyMessage(q.error)}</span>}
        {set.isError && (
          <span role="alert" className="text-danger">
            {friendlyMessage(set.error)}
          </span>
        )}
        {app && !app.on && app.otherUrl && (
          <p className="text-warning">
            The app {app.app} sends its events to <span className="font-mono text-xs break-all">{app.otherUrl}</span>. An app has one address, so that service gets none once you replace it.
          </p>
        )}
        {app && !app.on && !app.otherUrl && <p className="text-fg-secondary">yaaf sets the address and a secret on the app {app.app}, with its private key.</p>}
        {app?.on && (
          <>
            <p className="flex items-center gap-1.5 text-success">
              <CheckCircle2 className="size-4" /> {app.app} sends its events here.
            </p>
            <p className="text-fg-secondary">
              {app.events.length ? (
                <>
                  Ticked on GitHub: <span className="font-mono text-xs">{app.events.join(", ")}</span>.
                </>
              ) : (
                "No events are ticked on GitHub yet, so none arrive."
              )}{" "}
              Choose them in the app’s settings, under Permissions &amp; events. The webhook also has to be active, under General.
            </p>
          </>
        )}
        {app?.appUrl && (
          <a href={app.appUrl} target="_blank" rel="noreferrer" className="flex items-center gap-1 text-accent-text hover:underline">
            Open {app.app} on GitHub <ExternalLink className="size-3.5" />
          </a>
        )}
      </div>
    </DialogContent>
  );
};
