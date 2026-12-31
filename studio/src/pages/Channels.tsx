import React, { useState } from "react";
import { Link, useParams } from "@tanstack/react-router";
import { useWizardClose } from "../lib/useWizardClose";
import { useCan, useCurrentUser } from "../auth";
import type { ChannelRoute, ChannelStatus } from "@yaaf-ai/react";
import { Globe, Hash, MessageSquareText, Pencil, Plus, Route, Settings2, ShieldCheck, Trash2, Unplug } from "lucide-react";
import { activeSpecOf, useAgents, useChannels, useConfigureChannel, useDisconnectChannel, useSetSlackApprovalsChannel, useUpdateChannelRoutes } from "../api/hooks";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import { Badge, Button, Card, CardHeader, CopyButton, Dialog, DialogContent, Field, IconButton, Input, KeyValue, Select, Skeleton, SwitchRow, Wizard, useToast } from "../ui";
import { ErrorState, RefreshError } from "../components/app/ErrorState";
import { num } from "../lib/format";
import { AgentLink, RoleGate, useAgentNames } from "../components/app/common";
import { API_BASE } from "../api/client";
import { friendlyMessage } from "../lib/errors";

const META = {
  web: { title: "Web & API", icon: <Globe />, description: "Embed @yaaf-ai/react in your product or call the REST API." },
  slack: { title: "Slack", icon: <Hash />, description: "Mention the bot or send it a direct message. Approvals and account connections appear as buttons." },
  teams: { title: "Microsoft Teams", icon: <MessageSquareText />, description: "Chat with agents in Teams. Approvals appear as cards." },
} as const;

export const ChannelsPage: React.FC = () => {
  const channels = useChannels();
  const names = useAgentNames();
  const can = useCan();
  const [disconnecting, setDisconnecting] = useState<"slack" | "teams" | null>(null);
  return (
    <Page>
      <PageHeader title="Channels" description="Where end users talk to your agents." />
      <PageBody>
        <RefreshError q={channels} what="channels" />
        {channels.isPending ? (
          <Skeleton className="h-40" />
        ) : channels.isError && !channels.data ? (
          <Card>
            <ErrorState error={channels.error} what="channels" onRetry={() => void channels.refetch()} retrying={channels.isFetching} />
          </Card>
        ) : (
          <div className="grid gap-4 lg:grid-cols-3" data-testid="channels">
            {(channels.data ?? []).map((c) => {
              const m = META[c.channel];
              return (
                <Card key={c.channel} className="flex flex-col" data-testid={`channel-${c.channel}`}>
                  <CardHeader
                    title={
                      <span className="flex items-center gap-2 [&_svg]:size-4 [&_svg]:text-fg-muted">
                        {m.icon} {m.title}
                      </span>
                    }
                    description={m.description}
                    actions={c.configured ? <Badge tone="success" dot>Connected</Badge> : <Badge tone="outline">Not set up</Badge>}
                  />
                  <div className="flex flex-1 flex-col gap-4 px-4 pb-4">
                    <KeyValue
                      items={[
                        ["Threads", num(c.threads)],
                        ...(c.channel !== "web"
                          ? ([
                              ["Default agent", c.defaultAgentId ? names[c.defaultAgentId] ?? c.defaultAgentId : "—"],
                              [
                                c.channel === "teams" ? "App ID" : c.socketMode ? "Transport" : "Events URL",
                                <span className="break-all font-mono text-xs">
                                  {c.channel === "teams"
                                    ? c.appId || "—"
                                    : c.socketMode
                                      ? "Socket Mode (outbound WebSocket)"
                                      : `${webhookBase(c)}/events`}
                                </span>,
                              ],
                            ] as [React.ReactNode, React.ReactNode][])
                          : ([["Endpoint", <span className="break-all font-mono text-xs">{API_BASE}/v1</span>]] as [React.ReactNode, React.ReactNode][])),
                      ]}
                    />
                    {c.channel !== "web" && (
                      <div className="mt-auto flex gap-2">
                        <RoleGate min="admin">
                          <Button asChild data-testid={`configure-${c.channel}`}>
                            <Link to="/channels/$channel/setup" params={{ channel: c.channel }}>
                              <Settings2 /> {c.configured ? "Edit configuration" : "Set up"}
                            </Link>
                          </Button>
                        </RoleGate>
                        {c.configured && can("admin") && (
                          <Button variant="ghost" onClick={() => setDisconnecting(c.channel as "slack" | "teams")} data-testid={`disconnect-${c.channel}`}>
                            <Unplug /> Disconnect
                          </Button>
                        )}
                      </div>
                    )}
                  </div>
                </Card>
              );
            })}
          </div>
        )}
        {channels.data && <RoutingCard channels={channels.data} names={names} />}
        {channels.data?.some((c) => c.channel === "slack" && c.configured) && (
          <SlackApprovalsCard slack={channels.data.find((c) => c.channel === "slack")!} />
        )}
        <DisconnectDialog channel={disconnecting} onClose={() => setDisconnecting(null)} />
      </PageBody>
    </Page>
  );
};

/** The Slack channel that hears about tool calls waiting for a person. */
const SlackApprovalsCard: React.FC<{ slack: ChannelStatus }> = ({ slack }) => {
  const save = useSetSlackApprovalsChannel();
  const toast = useToast();
  const can = useCan();
  const current = slack.approvalsChannel ?? "";
  const [value, setValue] = useState(current);
  const [seen, setSeen] = useState(current);
  if (seen !== current) {
    // Saved here or by someone else: show what is stored.
    setSeen(current);
    setValue(current);
  }
  const id = value.trim();
  const set = (channel: string) =>
    save.mutate(channel, {
      onSuccess: () => toast({ title: channel ? "Approvals go to that Slack channel" : "Approvals in Slack turned off", tone: "success" }),
      onError: (e) => toast({ title: "Couldn't save the channel", description: friendlyMessage(e), tone: "danger" }),
    });
  return (
    <Card data-testid="slack-approvals">
      <CardHeader
        title={
          <span className="flex items-center gap-2 [&_svg]:size-4 [&_svg]:text-fg-muted">
            <ShieldCheck /> Approvals in Slack
          </span>
        }
        description="When a run that wasn't started from Slack waits for a person, yaaf posts the tool call to this channel with Approve and Reject buttons. Anyone in the channel can answer, so use a private channel, and invite the bot to it. Runs started from Slack ask in their own conversation."
        actions={current ? <Badge tone="success" dot>On</Badge> : <Badge tone="outline">Off</Badge>}
      />
      <div className="flex flex-wrap items-end gap-2 px-4 pb-4">
        <Field label="Channel ID" htmlFor="slack-approvals-channel" hint="Slack shows it at the end of the channel's details, such as C0123ABCD.">
          <Input
            id="slack-approvals-channel"
            data-testid="slack-approvals-channel"
            className="w-56 font-mono"
            value={value}
            disabled={!can("admin")}
            onChange={(e) => setValue(e.target.value)}
            placeholder="C0123ABCD"
          />
        </Field>
        {can("admin") && (
          <>
            <Button variant="primary" disabled={!id || id === current} loading={save.isPending} onClick={() => set(id)} data-testid="slack-approvals-save">
              Save
            </Button>
            {current && (
              <Button variant="ghost" disabled={save.isPending} onClick={() => set("")} data-testid="slack-approvals-off">
                Turn off
              </Button>
            )}
          </>
        )}
      </div>
    </Card>
  );
};

/** Where the platform sends this workspace's events, without the last segment. */
const webhookBase = (c: ChannelStatus) => `${API_BASE}${c.webhookPath ?? `/v1/channels/${c.channel}`}`;

const DisconnectDialog: React.FC<{ channel: "slack" | "teams" | null; onClose: () => void }> = ({ channel, onClose }) => {
  const disconnect = useDisconnectChannel();
  const toast = useToast();
  const title = channel ? META[channel].title : "";
  return (
    <Dialog open={!!channel} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        size="sm"
        title={`Disconnect ${title}?`}
        description="Agents stop answering there, and the saved credentials and links are deleted. Past threads stay."
        footer={
          <>
            <Button onClick={onClose}>Cancel</Button>
            <Button
              variant="danger"
              loading={disconnect.isPending}
              data-testid="confirm-disconnect"
              onClick={() =>
                channel &&
                disconnect.mutate(channel, {
                  onSuccess: () => {
                    toast({ title: `${title} disconnected`, tone: "success" });
                    onClose();
                  },
                  onError: (e) => toast({ title: "Couldn't disconnect", description: friendlyMessage(e), tone: "danger" }),
                })
              }
            >
              Disconnect
            </Button>
          </>
        }
      >
        <p className="text-[13px] text-fg-secondary">To connect again, you'll need to enter the credentials again.</p>
      </DialogContent>
    </Dialog>
  );
};

type Step = { id: string; title: string };
const SLACK_STEPS: Step[] = [
  { id: "app", title: "Create a Slack app" },
  { id: "urls", title: "Point Slack at yaaf" },
  { id: "creds", title: "Add credentials" },
  { id: "agent", title: "Choose an agent" },
];
const TEAMS_STEPS: Step[] = [
  { id: "app", title: "Register a Teams bot" },
  { id: "urls", title: "Set the messaging endpoint" },
  { id: "creds", title: "Add credentials" },
  { id: "agent", title: "Choose an agent" },
];

const STEP_HELP: Record<string, string> = {
  app: "Do this once in the chat platform's developer settings.",
  urls: "Tell the platform where to send messages. Copy these exactly.",
  creds: "Paste the credentials from the app you just made. Secrets are write-only: they're never shown again after saving.",
  agent: "Pick who answers. You can link specific channels to other agents later in Routing.",
};

const CopyRow: React.FC<{ label: string; value: string }> = ({ label, value }) => (
  <div className="flex flex-col gap-1">
    <span className="text-xs font-medium text-fg-secondary">{label}</span>
    <div className="flex items-center gap-2 rounded-sm border border-line bg-subtle px-2.5 py-1.5">
      <span className="min-w-0 flex-1 break-all font-mono text-xs text-fg">{value}</span>
      <CopyButton value={value} label={`Copy ${label}`} />
    </div>
  </div>
);

const MATCH_HINT = {
  slack: "Slack channel ID, e.g. C0123ABCD (channel details → About).",
  teams: "Teams channel or team ID, e.g. 19:…@thread.tacv2.",
} as const;

/** Which agent answers in each channel: links for specific Slack channels or Teams teams, then the default. */
const RoutingCard: React.FC<{ channels: ChannelStatus[]; names: Record<string, string> }> = ({ channels, names }) => {
  const routed = channels.filter((c): c is ChannelStatus & { channel: "slack" | "teams" } => c.channel !== "web");
  const [editing, setEditing] = useState<(ChannelStatus & { channel: "slack" | "teams" }) | null>(null);
  return (
    <Card data-testid="channel-routing">
      <CardHeader
        title={
          <span className="flex items-center gap-2 [&_svg]:size-4 [&_svg]:text-fg-muted">
            <Route /> Routing
          </span>
        }
        description="Which agent answers where. Link a Slack channel or a Teams channel or team to its own agent; everything else goes to the default. Channels run each agent's production version."
      />
      <table className="w-full text-[13px]">
        <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
          <tr>
            <th className="px-4 py-2 font-medium">Channel</th>
            <th className="px-4 py-2 font-medium">Scope</th>
            <th className="px-4 py-2 font-medium">Agent</th>
            <th className="w-px px-4 py-2" />
          </tr>
        </thead>
        <tbody className="divide-y divide-line-subtle">
          {routed.map((c) => (
            <React.Fragment key={c.channel}>
              {(c.routes ?? []).map((r) => (
                <tr key={`${c.channel}:${r.match}`} data-testid="channel-route">
                  <td className="px-4 py-2.5 font-medium text-fg">{META[c.channel].title}</td>
                  <td className="px-4 py-2.5 text-fg-secondary">
                    {r.label ? (
                      <span className="flex flex-col">
                        <span>{r.label}</span>
                        <span className="font-mono text-xs text-fg-muted">{r.match}</span>
                      </span>
                    ) : (
                      <span className="font-mono text-xs">{r.match}</span>
                    )}
                  </td>
                  <td className="px-4 py-2.5">
                    <AgentLink id={r.agentId} names={names} />
                  </td>
                  <td />
                </tr>
              ))}
              <tr>
                <td className="px-4 py-2.5 font-medium text-fg">{META[c.channel].title}</td>
                <td className="px-4 py-2.5 text-fg-secondary">{c.routes?.length ? "All other conversations" : "All conversations"}</td>
                <td className="px-4 py-2.5">
                  {c.configured && c.defaultAgentId ? <AgentLink id={c.defaultAgentId} names={names} /> : <span className="text-fg-muted">Not set up</span>}
                </td>
                <td className="px-4 py-2.5 text-right">
                  {c.configured && (
                    <RoleGate min="admin">
                      <Button size="sm" onClick={() => setEditing(c)} data-testid={`edit-routes-${c.channel}`}>
                        <Pencil /> Edit links
                      </Button>
                    </RoleGate>
                  )}
                </td>
              </tr>
            </React.Fragment>
          ))}
        </tbody>
      </table>
      {routed.every((c) => !c.configured) && (
        <p className="border-t border-line-subtle px-4 py-3 text-xs text-fg-muted">Set up Slack or Teams to link its channels to agents.</p>
      )}
      <RoutesDialog channel={editing} onClose={() => setEditing(null)} />
    </Card>
  );
};

type DraftRoute = ChannelRoute & { key: number };

const RoutesDialog: React.FC<{ channel: (ChannelStatus & { channel: "slack" | "teams" }) | null; onClose: () => void }> = ({ channel, onClose }) => {
  const agents = useAgents();
  const update = useUpdateChannelRoutes();
  const toast = useToast();
  const [rows, setRows] = useState<DraftRoute[]>([]);
  const [def, setDef] = useState("");
  const nextKey = React.useRef(0);

  React.useEffect(() => {
    if (!channel) return;
    setRows((channel.routes ?? []).map((r) => ({ ...r, label: r.label ?? "", key: nextKey.current++ })));
    setDef(channel.defaultAgentId ?? "");
  }, [channel]);

  const firstAgent = agents.data?.[0]?.id ?? "";
  const patch = (key: number, p: Partial<ChannelRoute>) => setRows((rs) => rs.map((r) => (r.key === key ? { ...r, ...p } : r)));
  const matches = rows.map((r) => r.match.trim());
  const duplicate = matches.find((m, i) => m && matches.indexOf(m) !== i);
  const incomplete = rows.some((r) => !r.match.trim() || !r.agentId);
  const valid = !!def && !duplicate && !incomplete;

  const save = () => {
    if (!channel) return;
    update.mutate(
      {
        channel: channel.channel,
        defaultAgentId: def,
        routes: rows.map(({ match, agentId, label }) => ({ match: match.trim(), agentId, label: label?.trim() || undefined })),
      },
      {
        onSuccess: () => {
          toast({ title: "Links saved", description: `${META[channel.channel].title} routing is updated.`, tone: "success" });
          onClose();
        },
        onError: (e) => toast({ title: "Couldn't save links", description: friendlyMessage(e), tone: "danger" }),
      },
    );
  };

  const agentOptions = (agents.data ?? []).map((a) => (
    <option key={a.id} value={a.id}>
      {activeSpecOf(a)?.metadata?.name || a.id}
    </option>
  ));

  return (
    <Dialog open={!!channel} onOpenChange={(o) => !o && onClose()}>
      <DialogContent
        title={channel ? `${META[channel.channel].title} links` : "Links"}
        description="Messages in a linked channel go to its agent. Everything else goes to the default agent."
        data-testid="routes-dialog"
        footer={
          <>
            <Button onClick={onClose}>Cancel</Button>
            <Button variant="primary" disabled={!valid} loading={update.isPending} onClick={save} data-testid="routes-save">
              Save links
            </Button>
          </>
        }
      >
        {channel && (
          <div className="flex flex-col gap-4">
            {rows.length === 0 && <p className="text-[13px] text-fg-muted">No links yet: every conversation goes to the default agent.</p>}
            {rows.map((r, i) => (
              <div key={r.key} className="grid grid-cols-[1fr_1fr_auto] items-end gap-2 rounded-sm border border-line-subtle p-3" data-testid="route-row">
                <Field label="Channel ID" htmlFor={`route-match-${r.key}`} hint={i === 0 ? MATCH_HINT[channel.channel] : undefined}>
                  <Input id={`route-match-${r.key}`} className="font-mono" value={r.match} onChange={(e) => patch(r.key, { match: e.target.value })} />
                </Field>
                <Field label="Name" htmlFor={`route-label-${r.key}`} hint={i === 0 ? "Optional, e.g. #support." : undefined}>
                  <Input id={`route-label-${r.key}`} value={r.label ?? ""} onChange={(e) => patch(r.key, { label: e.target.value })} />
                </Field>
                <IconButton label="Remove link" icon={<Trash2 />} onClick={() => setRows((rs) => rs.filter((x) => x.key !== r.key))} />
                <div className="col-span-2">
                  <Field label="Agent" htmlFor={`route-agent-${r.key}`}>
                    <Select id={`route-agent-${r.key}`} value={r.agentId} onChange={(e) => patch(r.key, { agentId: e.target.value })}>
                      {agentOptions}
                    </Select>
                  </Field>
                </div>
              </div>
            ))}
            {duplicate && <p className="text-xs text-danger">{duplicate} is linked twice. Each channel can go to one agent.</p>}
            <div>
              <Button
                size="sm"
                onClick={() => setRows((rs) => [...rs, { match: "", label: "", agentId: firstAgent, key: nextKey.current++ }])}
                disabled={!firstAgent}
                data-testid="route-add"
              >
                <Plus /> Add link
              </Button>
            </div>
            <Field label="Default agent" htmlFor="routes-default" hint="Answers in every channel that isn't linked above.">
              <Select id="routes-default" value={def} onChange={(e) => setDef(e.target.value)}>
                {agentOptions}
              </Select>
            </Field>
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
};

/** Full-page setup for Slack or Teams at /channels/$channel/setup. */
export const ChannelSetupPage: React.FC = () => {
  const { channel: kind } = useParams({ from: "/shell/channels/$channel/setup" });
  const channels = useChannels();
  const onClose = useWizardClose("/channels");
  const channel = channels.data?.find((c) => c.channel === kind) ?? null;
  if (kind !== "slack" && kind !== "teams") return <NotFoundState what="channel" />;
  if (!channel) return channels.isPending ? null : <NotFoundState what="channel" />;
  return <ChannelSetupWizard key={kind} channel={channel} onClose={onClose} />;
};

const NotFoundState: React.FC<{ what: string }> = ({ what }) => (
  <Page>
    <PageBody>
      <Card className="p-6 text-[13px] text-fg-secondary">This {what} can't be set up here.</Card>
    </PageBody>
  </Page>
);

/** Step-by-step setup for Slack or Teams. Secrets are write-only and only sent on the last step. */
const ChannelSetupWizard: React.FC<{ channel: ChannelStatus; onClose: () => void }> = ({ channel, onClose }) => {
  const agents = useAgents();
  const configure = useConfigureChannel();
  const toast = useToast();
  const [f, setF] = useState<Record<string, string>>({});
  const [socketMode, setSocketMode] = useState<boolean>(!!channel?.socketMode);
  const [requireRs256, setRequireRs256] = useState<boolean>(channel.configured ? !!channel.requireRs256 : true);
  const [toggled, setToggled] = useState(false);
  const [step, setStep] = useState(0);
  const [visited, setVisited] = useState<number[]>([0]);
  const can = useCan();
  const v = (k: string, d = "") => f[k] ?? d;
  const set = (k: string) => (e: React.ChangeEvent<HTMLInputElement | HTMLSelectElement>) => setF((s) => ({ ...s, [k]: e.target.value }));
  const close = onClose;
  const defaultAgent = v("defaultAgentId", channel?.defaultAgentId ?? agents.data?.[0]?.id ?? "");
  const isSlack = channel?.channel === "slack";
  const steps = isSlack ? SLACK_STEPS : TEAMS_STEPS;
  const editing = !!channel?.configured;
  // Other workspaces always verify requests.
  const isDefaultWorkspace = useCurrentUser().workspace.id === "default";
  // When editing, empty secret fields keep the stored ones.
  const credsValid = isSlack
    ? editing || (socketMode ? !!(v("botToken") && v("appToken")) : !!(v("signingSecret") && v("botToken")))
    : !!v("appId", channel?.appId ?? "") && (editing || !!v("appPassword"));
  const valid = credsValid && !!defaultAgent;
  const stepValid = steps[step]?.id === "creds" ? credsValid : steps[step]?.id === "agent" ? valid : true;
  const last = step === steps.length - 1;

  const save = () => {
    const args = isSlack
      ? {
          channel: "slack" as const,
          signingSecret: v("signingSecret") || undefined,
          botToken: v("botToken") || undefined,
          appToken: v("appToken") || undefined,
          socketMode,
          defaultAgentId: defaultAgent,
          apiBaseUrl: v("apiBaseUrl", channel?.apiBaseUrl ?? "") || undefined,
        }
      : {
          channel: "teams" as const,
          appId: v("appId", channel?.appId ?? ""),
          appPassword: v("appPassword") || undefined,
          tenantId: v("tenantId", channel?.tenantId ?? "").trim() || undefined,
          openIdMetadataUrl: v("openIdMetadataUrl", channel?.openIdMetadataUrl ?? "") || undefined,
          requireRs256,
          defaultAgentId: defaultAgent,
        };
    configure.mutate(args, {
      onSuccess: () => {
        toast({ title: `${isSlack ? "Slack" : "Teams"} connected`, description: "Send the bot a message to try it.", tone: "success" });
        close();
      },
      onError: (e) => toast({ title: "Couldn't save", description: friendlyMessage(e), tone: "danger" }),
    });
  };

  const body = (() => {
    const id = steps[step]?.id;
    if (isSlack) {
      if (id === "app")
        return (
          <ol className="flex list-decimal flex-col gap-2 pl-5 text-[13px] text-fg-secondary">
            <li>In Slack's app settings (api.slack.com/apps), create a new app "from scratch" in your workspace.</li>
            <li>
              Under <span className="font-medium text-fg">OAuth &amp; Permissions</span>, add the bot scopes{" "}
              <span className="font-mono text-xs">app_mentions:read</span>, <span className="font-mono text-xs">chat:write</span>,{" "}
              <span className="font-mono text-xs">im:history</span> and <span className="font-mono text-xs">im:write</span>.
            </li>
            <li>Install the app to your workspace. Keep the page open: you'll need the bot token in step 3.</li>
          </ol>
        );
      if (id === "urls")
        return (
          <div className="flex flex-col gap-4 text-[13px] text-fg-secondary">
            <p className="rounded-sm border border-line-subtle bg-subtle px-3 py-2 text-xs text-fg-secondary">
              Using <span className="font-medium text-fg">Socket Mode</span> (for a server without a public URL)? Skip the URLs below, enable Socket Mode in Slack's app settings, and turn on <span className="font-medium text-fg">Socket Mode</span> on the next step.
            </p>
            <p>
              In <span className="font-medium text-fg">Event Subscriptions</span>, turn events on, paste the request URL and subscribe the bot to{" "}
              <span className="font-mono text-xs">app_mention</span> and <span className="font-mono text-xs">message.im</span>.
            </p>
            <CopyRow label="Request URL" value={`${webhookBase(channel)}/events`} />
            <p>
              In <span className="font-medium text-fg">Interactivity &amp; Shortcuts</span>, turn interactivity on so approval and Connect buttons work.
            </p>
            <CopyRow label="Interactivity URL" value={`${webhookBase(channel)}/interactions`} />
          </div>
        );
      if (id === "creds")
        return (
          <div className="flex flex-col gap-4">
            <SwitchRow
              id="slack-socket-mode"
              data-testid="slack-socket-mode-switch"
              label="Socket Mode (outbound WebSocket)"
              description="yaaf connects out to Slack, so it needs no public URL. You need an app-level token (xapp-…)."
              checked={socketMode}
              onCheckedChange={(on) => {
                setSocketMode(on);
                setToggled(true);
              }}
            />
            {socketMode && (
              <Field className="animate-reveal" label="App-level token" htmlFor="slack-app-token" hint="Basic Information → App-Level Tokens (connections:write). Starts with xapp-.">
                <Input id="slack-app-token" data-testid="slack-app-token-input" type="password" autoComplete="off" value={v("appToken")} onChange={set("appToken")} />
              </Field>
            )}
            <Field label="Signing secret" htmlFor="slack-secret" hint={socketMode ? "Optional in Socket Mode, unless you also use HTTP webhooks." : "Basic Information → App Credentials."}>
              <Input id="slack-secret" type="password" autoComplete="off" value={v("signingSecret")} onChange={set("signingSecret")} />
            </Field>
            <Field label="Bot token" htmlFor="slack-token" hint="OAuth & Permissions. Starts with xoxb-">
              <Input id="slack-token" type="password" autoComplete="off" value={v("botToken")} onChange={set("botToken")} />
            </Field>
            <Field label="Slack API base URL" htmlFor="slack-api" hint="Optional. Leave empty for slack.com.">
              <Input id="slack-api" className="font-mono" value={v("apiBaseUrl", channel?.apiBaseUrl ?? "")} onChange={set("apiBaseUrl")} />
            </Field>
            {editing && <p className="text-xs text-fg-muted">Secrets aren't shown after saving. Leave them empty to keep the current ones.</p>}
          </div>
        );
    } else {
      if (id === "app")
        return (
          <ol className="flex list-decimal flex-col gap-2 pl-5 text-[13px] text-fg-secondary">
            <li>In the Teams Developer Portal (or Azure Bot Service), create a bot registration.</li>
            <li>Create a client secret for the bot. Copy the app (client) ID and the secret value.</li>
            <li>Add the bot to a Teams app and install it for your team or users.</li>
          </ol>
        );
      if (id === "urls")
        return (
          <div className="flex flex-col gap-4 text-[13px] text-fg-secondary">
            <p>Set the bot's messaging endpoint to:</p>
            <CopyRow label="Messaging endpoint" value={`${webhookBase(channel)}/messages`} />
          </div>
        );
      if (id === "creds")
        return (
          <div className="flex flex-col gap-4">
            <Field label="App ID" htmlFor="teams-app">
              <Input id="teams-app" className="font-mono" value={v("appId", channel?.appId ?? "")} onChange={set("appId")} />
            </Field>
            <Field label="App password" htmlFor="teams-pass" hint={editing ? "Leave empty to keep the current password." : "The client secret value."}>
              <Input id="teams-pass" type="password" autoComplete="off" value={v("appPassword")} onChange={set("appPassword")} />
            </Field>
            <Field label="Directory (tenant) ID" htmlFor="teams-tenant" hint="Only for a single-tenant bot. Leave empty for a multi-tenant one.">
              <Input id="teams-tenant" data-testid="teams-tenant-input" className="font-mono" value={v("tenantId", channel?.tenantId ?? "")} onChange={set("tenantId")} />
            </Field>
            {isDefaultWorkspace && (
              <SwitchRow
                id="teams-rs256"
                data-testid="teams-rs256-switch"
                label="Enforce RS256 JWKS verification"
                description="Checks the bearer token on each incoming request against Microsoft's signing keys. Turn it off only for a local emulator, which also needs YAAF_ALLOW_PRIVATE_PROBES=1 on the control plane."
                checked={requireRs256}
                onCheckedChange={(on) => {
                  setRequireRs256(on);
                  setToggled(true);
                }}
              />
            )}
            <Field label="OpenID metadata URL" htmlFor="teams-openid-url" hint="Optional. Leave empty for Microsoft Bot Framework's own.">
              <Input
                id="teams-openid-url"
                data-testid="teams-openid-url-input"
                className="font-mono"
                placeholder="https://login.botframework.com/v1/.well-known/openidconfiguration"
                value={v("openIdMetadataUrl", channel?.openIdMetadataUrl ?? "")}
                onChange={set("openIdMetadataUrl")}
              />
            </Field>
          </div>
        );
    }
    return (
      <div className="flex flex-col gap-3">
        <Field label="Default agent" htmlFor="channel-agent" hint="Answers every message in this channel. The agent's prod version is used when it has one.">
          <Select id="channel-agent" value={defaultAgent} onChange={set("defaultAgentId")}>
            {(agents.data ?? []).map((a) => (
              <option key={a.id} value={a.id}>
                {activeSpecOf(a)?.metadata?.name || a.id}
              </option>
            ))}
          </Select>
        </Field>
        {!agents.isPending && (agents.data?.length ?? 0) === 0 && <p className="text-xs text-danger">Create an agent first; a channel needs one to answer.</p>}
      </div>
    );
  })();

  const title = isSlack ? (editing ? "Edit Slack setup" : "Connect Slack") : editing ? "Edit Microsoft Teams setup" : "Connect Microsoft Teams";
  const maxValid = !credsValid ? steps.findIndex((st) => st.id === "creds") : steps.length - 1;
  return (
    <Wizard
      title={title}
      steps={steps}
      step={step}
      onStepChange={(i) => {
        setStep(i);
        setVisited((v) => (v.includes(i) ? v : [...v, i]));
      }}
      reachable={editing ? maxValid : Math.min(Math.max(...visited), maxValid)}
      completed={visited.filter((i) => i < step || (i !== step && i <= maxValid))}
      allowed={can("admin")}
      deniedMessage="Setting up channels needs the Admin role."
      canContinue={last ? valid : stepValid}
      onClose={close}
      dirty={Object.keys(f).length > 0 || toggled}
      finishLabel="Save and connect"
      onFinish={save}
      finishing={configure.isPending}
      finishTestId="channel-save"
      description={STEP_HELP[steps[step]?.id ?? "app"]}
      data-testid="channel-wizard"
      aside={
        <Card>
          <CardHeader title={isSlack ? "Slack" : "Microsoft Teams"} description="Secrets are write-only: they're never shown again after saving." />
          <div className="p-4">
            <KeyValue
              items={[
                ["Status", channel.configured ? <Badge tone="success" dot>Connected</Badge> : <Badge tone="outline">Not set up</Badge>],
                ["Runs", "The agent's prod version"],
                ["Threads", num(channel.threads)],
              ]}
            />
          </div>
        </Card>
      }
    >
      {body}
    </Wizard>
  );
};
