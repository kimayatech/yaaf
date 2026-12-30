import React, { useRef, useState } from "react";
import type { WebhookEventType } from "@yaaf-ai/react";
import { BookOpen, Code2, ExternalLink, Plus, Send, Trash2, Webhook as WebhookIcon } from "lucide-react";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { API_BASE } from "../api/client";
import { useAgents, useCreateWebhook, useDeleteWebhook, useTestWebhook, useWebhooks } from "../api/hooks";
import { useCan, useIsOperator } from "../auth";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { DOCS } from "../shell/docs";
import {
  Badge,
  Button,
  Card,
  CardBody,
  CardHeader,
  Checkbox,
  CopyButton,
  Dialog,
  DialogContent,
  EmptyState,
  Field,
  Input,
  Select,
  Skeleton,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  useToast,
} from "../ui";
import { ReadOnlyNotice } from "../components/app/common";
import { ErrorState, RefreshError } from "../components/app/ErrorState";
import { friendlyMessage } from "../lib/errors";
import { relativeTime } from "../lib/format";
import { ConnectedApps } from "./ConnectedApps";
import { ApiKeys } from "./Settings";
import { TraceExportSettings } from "./TraceExport";

const TABS = ["keys", "apps", "embed", "webhooks", "traces", "docs"] as const;
type DevTab = (typeof TABS)[number];

const WEBHOOK_EVENTS: { value: WebhookEventType; label: string; hint: string }[] = [
  { value: "run.completed", label: "Run completed", hint: "A run finished with an answer" },
  { value: "run.failed", label: "Run failed", hint: "A run stopped with an error" },
  { value: "run.cancelled", label: "Run stopped", hint: "Someone stopped a run before it finished" },
  { value: "approval.required", label: "Approval required", hint: "A tool call is waiting for a person" },
  { value: "approval.resolved", label: "Approval resolved", hint: "Someone approved or denied it, or it timed out" },
];

export const DevelopersPage: React.FC = () => {
  const can = useCan();
  const search = useSearch({ from: "/shell/developers" });
  const navigate = useNavigate({ from: "/developers" });
  const tab: DevTab = (TABS as readonly string[]).includes(search.tab ?? "") ? (search.tab as DevTab) : "keys";
  return (
    <Page>
      <PageHeader title="Developers" description="API keys, connected AI apps, embedding, webhooks, trace export and docs." />
      <PageBody>
        <Tabs value={tab} onValueChange={(v) => void navigate({ search: { tab: v === "keys" ? undefined : v }, replace: true })}>
          <TabsList>
            <TabsTrigger value="keys" data-testid="developers-tab-keys">
              API keys
            </TabsTrigger>
            <TabsTrigger value="apps" data-testid="developers-tab-apps">
              Connected apps
            </TabsTrigger>
            <TabsTrigger value="embed" data-testid="developers-tab-embed">
              Embed
            </TabsTrigger>
            <TabsTrigger value="webhooks" data-testid="developers-tab-webhooks">
              Webhooks
            </TabsTrigger>
            <TabsTrigger value="traces" data-testid="developers-tab-traces">
              Trace export
            </TabsTrigger>
            <TabsTrigger value="docs" data-testid="developers-tab-docs">
              Docs & clients
            </TabsTrigger>
          </TabsList>
          <TabsContent value="keys" className="pt-6">
            {can("admin") ? <ApiKeys /> : <ReadOnlyNotice min="admin" what="that API keys are managed by admins" />}
          </TabsContent>
          <TabsContent value="apps" className="pt-6">
            <ConnectedApps />
          </TabsContent>
          <TabsContent value="embed" className="pt-6">
            <EmbedGuide />
          </TabsContent>
          <TabsContent value="webhooks" className="pt-6">
            {can("admin") ? <Webhooks /> : <ReadOnlyNotice min="admin" what="that webhooks are managed by admins" />}
          </TabsContent>
          <TabsContent value="traces" className="pt-6">
            {can("admin") ? <TraceExportSettings /> : <ReadOnlyNotice min="admin" what="that trace export is managed by admins" />}
          </TabsContent>
          <TabsContent value="docs" className="pt-6">
            <DocsLinks />
          </TabsContent>
        </Tabs>
      </PageBody>
    </Page>
  );
};

const Code: React.FC<{ children: string; testId?: string }> = ({ children, testId }) => (
  <div className="relative">
    <pre data-testid={testId} className="overflow-x-auto rounded-sm border border-line-subtle bg-subtle p-3 pr-12 font-mono text-xs leading-relaxed text-fg-secondary">
      {children}
    </pre>
    <span className="absolute right-2 top-2">
      <CopyButton value={children} label="Copy code" />
    </span>
  </div>
);

/** The control plane's URL as snippets should show it: where Studio's own API calls go. */
function apiOrigin(): string {
  try {
    return new URL(API_BASE, window.location.origin).href.replace(/\/$/, "");
  } catch {
    return API_BASE;
  }
}

const EmbedGuide: React.FC = () => {
  const agents = useAgents();
  const [agentId, setAgentId] = useState("");
  const id = agentId || agents.data?.[0]?.id || "agt_...";
  const origin = apiOrigin();
  // End users run prod. Until something is promoted, a snippet that says "prod" would fail
  // on its first message, so it points at dev and says so.
  const agent = agents.data?.find((a) => a.id === id);
  const noProd = Boolean(agent) && !agent!.environments?.prod;
  const environment = noProd ? "dev" : "prod";
  return (
    <div className="flex max-w-4xl flex-col gap-6">
      <p className="text-[13px] text-fg-secondary">
        Your server mints a short-lived token for each signed-in user with an API key. Your frontend renders the chat with that token. End users only see their own
        threads and run the version deployed to <span className="font-mono">prod</span>; mint with <span className="font-mono">environment: "dev"</span> while you build.
      </p>
      {(agents.data?.length ?? 0) > 0 && (
        <Field label="Agent" htmlFor="embed-agent">
          <Select id="embed-agent" className="max-w-sm" value={id} onChange={(e) => setAgentId(e.target.value)} data-testid="embed-agent-select">
            {agents.data!.map((a) => (
              <option key={a.id} value={a.id}>
                {a.versions[String(a.latestVersion)]?.metadata.name ?? a.id}
              </option>
            ))}
          </Select>
        </Field>
      )}
      {noProd && (
        <div
          role="status"
          data-testid="embed-no-prod"
          className="flex flex-wrap items-center gap-x-3 gap-y-2 rounded-sm border border-line bg-subtle px-3 py-2 text-[13px] text-fg"
        >
          <span className="min-w-0 flex-1">
            This agent has no version in prod yet, so the snippet below uses <span className="font-mono">dev</span>. Promote a version before your users
            arrive, then change it to <span className="font-mono">prod</span>.
          </span>
          <Button asChild size="sm" variant="secondary">
            <Link to="/agents/$agentId/deploy" params={{ agentId: id }} data-testid="embed-open-deploy">
              Open Deploy
            </Link>
          </Button>
        </div>
      )}
      <Card>
        <CardHeader title="1. On your server: mint a token and start a thread" description="Keep the API key on the server. Tokens last an hour." />
        <CardBody>
          <Code testId="embed-server-snippet">{`// POST /api/assistant-session, behind your own sign-in
const yaaf = "${origin}";
const { token } = await fetch(\`\${yaaf}/v1/auth/end-user-token\`, {
  method: "POST",
  headers: { "Content-Type": "application/json", "X-Yaaf-API-Key": process.env.YAAF_API_KEY },
  body: JSON.stringify({ endUserId: user.id, agentIds: ["${id}"], environment: "${environment}" }),
}).then((r) => r.json());

const thread = await fetch(\`\${yaaf}/v1/threads\`, {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: \`Bearer \${token}\` },
  body: JSON.stringify({ agentId: "${id}" }),
}).then((r) => r.json());

return { baseUrl: yaaf, token, threadId: thread.id };`}</Code>
        </CardBody>
      </Card>
      <Card>
        <CardHeader title="2. Render the chat" description="npm install @yaaf-ai/react@next" />
        <CardBody>
          <Code testId="embed-client-snippet">{`import { YaafChat } from "@yaaf-ai/react";
import "@yaaf-ai/react/styles.css";

const session = await fetch("/api/assistant-session", { method: "POST" }).then((r) => r.json());

<YaafChat baseUrl={session.baseUrl} token={session.token} threadId={session.threadId} />`}</Code>
        </CardBody>
      </Card>
      <Card>
        <CardHeader
          title="Or add a floating chat with a script tag"
          description="It puts a launcher bubble and a chat drawer on any page, without React or a bundler."
        />
        <CardBody>
          <Code testId="embed-widget-snippet">{`<script
  src="${origin}/yaaf-widget.js"
  data-yaaf-auto="true"
  data-base-url="${origin}"
  data-agent-id="${id}"
  data-token="YOUR_END_USER_JWT"
  data-title="Assistant"
  data-position="bottom-right"
></script>`}</Code>
        </CardBody>
      </Card>
      <p className="text-xs text-fg-muted">
        Per-user run limits and the monthly budget are under{" "}
        <Link to="/settings" search={{ tab: "limits" }} className="text-accent-text hover:underline">
          Settings → Limits & budget
        </Link>
        . A runnable example app is in{" "}
        <a href={DOCS.embedExample} target="_blank" rel="noreferrer" className="text-accent-text hover:underline">
          examples/embed-quickstart
        </a>
        .
      </p>
    </div>
  );
};

const OPERATOR_WEBHOOK_EVENTS: { value: WebhookEventType; label: string; hint: string }[] = [
  { value: "member.signed_up", label: "Member signed up", hint: "Someone signed in for the first time (operators only)" },
  { value: "member.invited", label: "Member invited", hint: "Someone was invited to a workspace (operators only)" },
];

const Webhooks: React.FC = () => {
  const isOperator = useIsOperator();
  const availableEvents = isOperator ? [...WEBHOOK_EVENTS, ...OPERATOR_WEBHOOK_EVENTS] : WEBHOOK_EVENTS;
  const hooks = useWebhooks();
  const create = useCreateWebhook();
  const del = useDeleteWebhook();
  const test = useTestWebhook();
  const toast = useToast();
  const [open, setOpen] = useState(false);
  const [url, setUrl] = useState("");
  const [description, setDescription] = useState("");
  const [events, setEvents] = useState<WebhookEventType[]>(["run.completed", "run.failed"]);
  const [secret, setSecret] = useState<string | null>(null);
  const [deleting, setDeleting] = useState<{ id: string; url: string } | null>(null);

  // Each opening of the dialog is a session. A create request only shows its
  // secret in the session that sent it, so a secret can never surface in a
  // later "Add webhook" dialog.
  const session = useRef(0);
  const openDialog = () => {
    session.current++;
    setSecret(null);
    create.reset();
    setOpen(true);
  };
  const close = () => {
    // The secret is only in the create response: closing mid-request would lose it.
    if (create.isPending) return;
    session.current++;
    setOpen(false);
    setSecret(null);
    setUrl("");
    setDescription("");
    setEvents(["run.completed", "run.failed"]);
  };
  const toggle = (e: WebhookEventType, on: boolean) => setEvents((cur) => (on ? [...cur, e] : cur.filter((x) => x !== e)));

  return (
    <div className="flex max-w-5xl flex-col gap-4">
      <div className="flex items-center justify-between gap-4">
        <p className="text-[13px] text-fg-secondary">
          yaaf posts signed JSON to your URL when runs finish or wait for approval. Verify the <span className="font-mono">X-Yaaf-Signature</span> header with the
          signing secret.{" "}
          <a href={DOCS.webhooks} target="_blank" rel="noreferrer" className="text-accent-text hover:underline">
            How to verify
          </a>
        </p>
        <Button variant="primary" onClick={openDialog} data-testid="create-webhook-btn">
          <Plus /> Add webhook
        </Button>
      </div>
      <RefreshError q={hooks} what="webhooks" />
      <Card>
        {hooks.isPending ? (
          <Skeleton className="m-4 h-24" />
        ) : hooks.isError && !hooks.data ? (
          <ErrorState error={hooks.error} what="webhooks" onRetry={() => void hooks.refetch()} retrying={hooks.isFetching} />
        ) : (hooks.data?.length ?? 0) === 0 ? (
          <EmptyState
            icon={<WebhookIcon />}
            title="No webhooks"
            description="Add an endpoint to hear about finished runs and pending approvals without polling."
          />
        ) : (
          <table className="w-full text-[13px]" data-testid="webhooks-table">
            <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
              <tr>
                <th className="px-4 py-2 font-medium">Endpoint</th>
                <th className="px-4 py-2 font-medium">Events</th>
                <th className="px-4 py-2 font-medium">Created</th>
                <th className="px-4 py-2" />
              </tr>
            </thead>
            <tbody className="divide-y divide-line-subtle">
              {hooks.data!.map((h) => (
                <tr key={h.id} data-testid="webhook-row">
                  <td className="max-w-[360px] px-4 py-2.5">
                    <div className="truncate font-mono text-xs text-fg">{h.url}</div>
                    {h.description && <div className="truncate text-xs text-fg-muted">{h.description}</div>}
                  </td>
                  <td className="px-4 py-2.5">
                    <div className="flex flex-wrap gap-1">
                      {h.events.map((e) => (
                        <Badge key={e} tone="outline" className="font-mono">
                          {e}
                        </Badge>
                      ))}
                    </div>
                  </td>
                  <td className="px-4 py-2.5 text-xs text-fg-muted">
                    {relativeTime(h.createdAt)}
                    {h.createdBy ? ` · ${h.createdBy}` : ""}
                  </td>
                  <td className="whitespace-nowrap px-4 py-2.5 text-right">
                    <Button
                      size="sm"
                      variant="ghost"
                      loading={test.isPending && test.variables === h.id}
                      data-testid="test-webhook-btn"
                      onClick={() =>
                        test.mutate(h.id, {
                          onSuccess: (r) =>
                            r.delivered
                              ? toast({ title: "Test event delivered", description: `Your endpoint answered ${r.status}.`, tone: "success" })
                              : toast({ title: "Test event not delivered", description: r.error || `Status ${r.status}`, tone: "danger" }),
                          onError: (err) => toast({ title: "Couldn't send test", description: friendlyMessage(err), tone: "danger" }),
                        })
                      }
                    >
                      <Send /> Send test
                    </Button>
                    <Button size="sm" variant="ghost" onClick={() => setDeleting({ id: h.id, url: h.url })}>
                      <Trash2 /> Delete
                    </Button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Card>

      <Dialog open={open} onOpenChange={(o) => !o && close()}>
        <DialogContent
          title={secret ? "Copy your signing secret" : "Add webhook"}
          description={secret ? "This is the only time the secret is shown. Store it with your endpoint's configuration." : undefined}
          footer={
            secret ? (
              <Button variant="primary" onClick={close}>
                Done
              </Button>
            ) : (
              <>
                <Button onClick={close} disabled={create.isPending}>
                  Cancel
                </Button>
                <Button
                  variant="primary"
                  disabled={!/^https?:\/\/.+/.test(url.trim()) || events.length === 0}
                  loading={create.isPending}
                  data-testid="create-webhook-confirm"
                  onClick={() => {
                    if (create.isPending) return;
                    const mine = session.current;
                    create.mutate(
                      { url: url.trim(), events, description: description.trim() || undefined },
                      {
                        onSuccess: (r) => {
                          if (session.current === mine) setSecret(r.secret);
                        },
                        onError: (err) => toast({ title: "Couldn't add webhook", description: friendlyMessage(err), tone: "danger" }),
                      },
                    );
                  }}
                >
                  Add webhook
                </Button>
              </>
            )
          }
        >
          {secret ? (
            <div className="flex items-center gap-2">
              <Input readOnly value={secret} className="font-mono text-xs" data-testid="webhook-secret" onFocus={(e) => e.target.select()} />
              <CopyButton value={secret} label="Copy secret" />
            </div>
          ) : (
            <div className="flex flex-col gap-4">
              <Field label="Endpoint URL" htmlFor="wh-url" hint="Must be reachable from the control plane. Private addresses are refused.">
                <Input
                  id="wh-url"
                  data-testid="webhook-url"
                  autoFocus
                  placeholder="https://api.example.com/yaaf/webhooks"
                  value={url}
                  onChange={(e) => setUrl(e.target.value)}
                />
              </Field>
              <Field label="Description" htmlFor="wh-desc">
                <Input id="wh-desc" placeholder="Production backend" value={description} onChange={(e) => setDescription(e.target.value)} />
              </Field>
              <fieldset className="flex flex-col gap-2">
                <legend className="mb-1 text-[13px] font-medium text-fg">Events</legend>
                {availableEvents.map((e) => (
                  <label key={e.value} className="flex cursor-pointer items-start gap-2.5 text-[13px]">
                    <Checkbox
                      className="mt-0.5"
                      checked={events.includes(e.value)}
                      onCheckedChange={(v) => toggle(e.value, v === true)}
                      data-testid={`webhook-event-${e.value}`}
                    />
                    <span className="flex flex-col">
                      <span className="text-fg">{e.label}</span>
                      <span className="text-xs text-fg-muted">{e.hint}</span>
                    </span>
                  </label>
                ))}
              </fieldset>
            </div>
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={!!deleting} onOpenChange={(o) => !o && setDeleting(null)}>
        <DialogContent
          size="sm"
          title="Delete webhook?"
          description={`${deleting?.url ?? ""} will stop receiving events and its secret is destroyed.`}
          footer={
            <>
              <Button onClick={() => setDeleting(null)}>Cancel</Button>
              <Button
                variant="danger"
                loading={del.isPending}
                onClick={() =>
                  deleting &&
                  del.mutate(deleting.id, {
                    onSuccess: () => {
                      toast({ title: "Webhook deleted", tone: "success" });
                      setDeleting(null);
                    },
                    onError: (err) => toast({ title: "Couldn't delete", description: friendlyMessage(err), tone: "danger" }),
                  })
                }
              >
                Delete webhook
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

const DOC_LINKS: { title: string; description: string; href: string }[] = [
  { title: "Getting started", description: "From a first agent to one embedded in your app.", href: DOCS.gettingStarted },
  { title: "API reference (OpenAPI)", description: "Agents, runs, threads, end-user tokens, webhooks and evals.", href: DOCS.openapi },
  { title: "Events & webhooks", description: "Event types, payloads, compatibility rules and signature checks.", href: DOCS.events },
  { title: "Agent spec", description: "Every field of an agent definition.", href: DOCS.agentSpec },
  { title: "@yaaf-ai/react", description: "YaafChat, useYaafChat and the TypeScript YaafClient.", href: DOCS.react },
  { title: "Python client", description: "Standard-library client with webhook verification.", href: DOCS.python },
  { title: "Self-hosting", description: "Auth, storage, clusters, OpenTelemetry and spend controls.", href: DOCS.selfHosting },
];

const DocsLinks: React.FC = () => (
  <div className="flex max-w-4xl flex-col gap-6">
    <div className="grid gap-3 sm:grid-cols-2">
      {DOC_LINKS.map((d) => (
        <a
          key={d.title}
          href={d.href}
          target="_blank"
          rel="noreferrer"
          className="group flex items-start gap-3 rounded-md border border-line bg-surface p-4 transition-colors hover:border-accent/50"
        >
          <BookOpen className="mt-0.5 size-4 shrink-0 text-fg-muted" />
          <span className="flex min-w-0 flex-col gap-0.5">
            <span className="flex items-center gap-1.5 text-[13px] font-medium text-fg">
              {d.title} <ExternalLink className="size-3 text-fg-subtle" />
            </span>
            <span className="text-xs text-fg-muted">{d.description}</span>
          </span>
        </a>
      ))}
    </div>
    <Card>
      <CardHeader title="CLI" description="Keep agents in files, chat, promote and run evals from your terminal or CI." />
      <CardBody>
        <Code>{`export YAAF_URL=${apiOrigin()} YAAF_API_KEY=...
yaaf init support-bot          # writes agent.json
yaaf push agent.json           # create, or publish a new version to dev
yaaf chat agt_... "hello"      # stream a reply
yaaf eval agt_... cases.json -target env:prod -target env:dev -min-pass 0.9
yaaf promote agt_...           # point prod at the dev version`}</Code>
      </CardBody>
    </Card>
    <p className="flex items-center gap-2 text-xs text-fg-muted">
      <Code2 className="size-3.5" /> Every request Studio makes is a public API call, so anything you can do here you can script.
    </p>
  </div>
);
