import React, { useState } from "react";
import { Link } from "@tanstack/react-router";
import { Check, X } from "lucide-react";
import { useAgents, useClusters, useRuns, useUpdateWorkspace, useWorkspace } from "../../api/hooks";
import { useCan, useCurrentUser } from "../../auth";
import { useNewAgent } from "../../shell/NewAgentDialog";
import { DOCS } from "../../shell/docs";
import { friendlyMessage } from "../../lib/errors";
import { Button, Card, CardHeader, Collapse, Input, useToast } from "../../ui";
import { cn } from "../../ui/cn";
import { ClusterSelect } from "./ClusterSelect";
import { useHarnessOptions } from "./ProviderSetup";

const DISMISS_KEY = "yaaf.setup.dismissed";

interface Step {
  id: string;
  title: string;
  detail: React.ReactNode;
  done: boolean;
  action?: React.ReactNode;
}

/** End users that yaaf names itself: Studio and AI app tests, evals, Slack, Teams and schedules. */
const NOT_AN_APP_USER = /^(studio-user(:|$)|eval:|slack:|teams:|scheduler:)/;

/** The name every install starts with. */
const STARTING_NAME = "Default workspace";

/**
 * Getting-started steps on Home: name the workspace, choose where agents
 * run, connect a model, create an agent, get a reply, give it a tool,
 * promote it, embed it. The cluster
 * comes before the model because it decides where the model keys go. The first
 * two have defaults that take one click. Shown until dismissed; each step
 * checks itself off from live data.
 */
export const SetupChecklist: React.FC = () => {
  const [dismissed, setDismissed] = useState(readDismissed);
  // Dismissed: once it has folded away, render nothing and mount nothing, so the runs list isn't polled.
  return (
    <Collapse open={!dismissed}>
      <SetupChecklistCard
        onDismiss={() => {
          writeDismissed();
          setDismissed(true);
        }}
      />
    </Collapse>
  );
};

// localStorage throws in some private modes and sandboxed iframes; the
// checklist then just can't remember being hidden.
function readDismissed(): boolean {
  try {
    return localStorage.getItem(DISMISS_KEY) === "1";
  } catch {
    return false;
  }
}

function writeDismissed(): void {
  try {
    localStorage.setItem(DISMISS_KEY, "1");
  } catch {
    // ignore
  }
}

const SetupChecklistCard: React.FC<{ onDismiss: () => void }> = ({ onDismiss }) => {
  const can = useCan();
  const me = useCurrentUser();
  const newAgent = useNewAgent();
  const ws = useWorkspace();
  const clusters = useClusters();
  const clusterId = ws.data?.defaultClusterId;
  const opts = useHarnessOptions(clusterId);
  const agents = useAgents();
  const runs = useRuns({ limit: 20 });

  // Wait for every source, so a finished setup doesn't flash the card while runs load.
  if (!ws.data || (!clusters.data && !clusters.isError) || !opts.loaded || !agents.data || (!runs.data && !runs.isError)) return null;

  const firstAgent = agents.data[0];
  const completed = (runs.data?.items ?? []).filter((r) => r.status === "completed");
  const replied = completed.length > 0;
  const hasTool = agents.data.some((a) => {
    const tools = a.versions[String(a.latestVersion)]?.tools;
    return Boolean(tools?.mcpServers?.length || tools?.appActions?.length);
  });
  const promoted = agents.data.some((a) => Boolean(a.environments?.prod));
  // Tokens for end users always name an environment, and runs from Studio's playground
  // don't. Evals, tests from an AI app, Slack and Teams name one too, under users of their own.
  const embedded = completed.some(
    (r) => Boolean(r.environment) && Boolean(r.endUserId) && !(r as { isEval?: boolean }).isEval && !NOT_AN_APP_USER.test(r.endUserId ?? ""),
  );
  const named = Boolean(ws.data.nameConfirmed) || ws.data.name !== STARTING_NAME;
  const clusterName = opts.cluster?.name ?? clusterId;
  // Some clusters don't report their keys; a real reply from one proves it has a key.
  const modelReady =
    opts.anyProviderReady ?? completed.some((r) => r.clusterId === clusterId && r.harness !== "demo");
  const askAdmin = can("admin") ? "" : " Ask an admin to do this.";
  // Customer organizations are named at signup, so the workspace's name can wait.
  const nameStep: Step = {
    id: "org",
    title: "Name your workspace",
    detail: `Your team sees this name at the top of Studio.${askAdmin}`,
    done: named,
    action: can("admin") ? <NameForm name={ws.data.name} /> : undefined,
  };
  const steps: Step[] = [
    ...(me.organization ? [] : [nameStep]),
    {
      id: "cluster",
      title: "Choose where agents run",
      detail: `The built-in cluster is ready now. Your own cluster keeps runs and model keys in your network.${askAdmin}`,
      done: Boolean(clusterId),
      action: can("admin") ? <ClusterForm hasOthers={(clusters.data ?? []).some((c) => c.id !== "local")} /> : undefined,
    },
    {
      id: "model",
      title: "Connect a model",
      detail: !opts.remote
        ? "Add an API key for Anthropic, OpenAI, Gemini or an OSS endpoint. No key yet? The demo harness works without one."
        : opts.cluster?.providers
          ? `${clusterName} has no model keys. Set them on that cluster, because it never receives keys saved in Studio. No key yet? The demo harness works without one.`
          : opts.cluster?.status === "online"
            ? `${clusterName} doesn't report its model keys. Set them on that cluster, then send an agent a message to check.`
            : `Set model keys on ${clusterName} when you install it, because it never receives keys saved in Studio. This updates once it connects.`,
      done: modelReady,
      action: opts.remote ? (
        <Button asChild size="sm" variant="secondary">
          <a href={DOCS.clusterKeys} target="_blank" rel="noreferrer" data-testid="setup-cluster-keys">
            How to set keys
          </a>
        </Button>
      ) : can("admin") ? (
        <Button asChild size="sm" variant="secondary">
          <Link to="/integrations" search={{ tab: "models" }} data-testid="setup-add-key">
            Add a key
          </Link>
        </Button>
      ) : undefined,
    },
    {
      id: "agent",
      title: "Create an agent",
      detail: "Start from a template. You can change its harness and model at any time.",
      done: agents.data.length > 0,
      action: can("developer") ? (
        <Button size="sm" variant="secondary" onClick={newAgent} data-testid="setup-new-agent">
          New agent
        </Button>
      ) : undefined,
    },
    {
      id: "reply",
      title: "Get a first reply",
      detail: "Send a message in the playground and watch the trace stream in.",
      done: replied,
      action: firstAgent ? (
        <Button asChild size="sm" variant="secondary">
          <Link to="/agents/$agentId/test" params={{ agentId: firstAgent.id }} data-testid="setup-open-playground">
            Open playground
          </Link>
        </Button>
      ) : undefined,
    },
    {
      id: "tool",
      title: "Give it a tool",
      detail: "Connect an MCP server, so the agent can read or change something real.",
      done: hasTool,
      action: firstAgent ? (
        <Button asChild size="sm" variant="secondary">
          <Link to="/agents/$agentId/build" params={{ agentId: firstAgent.id }} hash="section-tools" data-testid="setup-add-tool">
            Add a tool
          </Link>
        </Button>
      ) : undefined,
    },
    {
      id: "promote",
      title: "Promote it to prod",
      detail: `Your users, Slack and Teams get the version in prod. New agents start on dev only.${askAdmin}`,
      done: promoted,
      action: firstAgent ? (
        <Button asChild size="sm" variant="secondary">
          <Link to="/agents/$agentId/deploy" params={{ agentId: firstAgent.id }} data-testid="setup-open-deploy">
            Open Deploy
          </Link>
        </Button>
      ) : undefined,
    },
    {
      id: "embed",
      title: "Embed it in your app",
      detail: "Mint end-user tokens on your server and render <YaafChat> in your frontend.",
      done: embedded,
      action: firstAgent ? (
        <Button asChild size="sm" variant="ghost">
          <Link to="/developers" search={{ tab: "embed" }} data-testid="setup-embed">
            Get the snippet
          </Link>
        </Button>
      ) : undefined,
    },
  ];
  const doneCount = steps.filter((s) => s.done).length;
  // Set up once there is a model, an agent, a reply and a version in prod. The
  // name and cluster have working defaults, and the tool and embed steps are
  // pointers, so none of those keeps the card on Home.
  if (modelReady && agents.data.length > 0 && replied && promoted) return null;
  const next = steps.find((s) => !s.done);

  return (
    <Card data-testid="setup-checklist">
      <CardHeader
        title="Get started"
        description={`${doneCount} of ${steps.length} done. Most people get a first reply in under five minutes.`}
        actions={
          <Button size="sm" variant="ghost" onClick={onDismiss} aria-label="Hide getting started" data-testid="setup-dismiss">
            <X />
          </Button>
        }
      />
      <ol className="divide-y divide-line-subtle">
        {steps.map((s, i) => (
          <li key={s.id} className="flex flex-wrap items-center gap-3 px-4 py-3" data-testid={`setup-step-${s.id}`} data-done={s.done || undefined}>
            <span
              className={cn(
                "flex size-6 shrink-0 items-center justify-center rounded-full border text-xs font-semibold",
                s.done ? "border-transparent bg-success-subtle text-success" : "border-line text-fg-muted",
                !s.done && s === next && "border-accent text-accent",
              )}
              aria-hidden
            >
              {s.done ? <Check className="size-3.5" /> : i + 1}
            </span>
            <span className="min-w-48 flex-1">
              <span className={cn("block text-[13px] font-medium", s.done ? "text-fg-muted line-through" : "text-fg")}>{s.title}</span>
              {!s.done && <span className="block text-xs text-fg-muted">{s.detail}</span>}
            </span>
            {!s.done && s.action}
          </li>
        ))}
      </ol>
    </Card>
  );
};

const NameForm: React.FC<{ name: string }> = ({ name }) => {
  const [value, setValue] = useState(name);
  const update = useUpdateWorkspace();
  const toast = useToast();
  return (
    <form
      className="flex items-center gap-2"
      onSubmit={(e) => {
        e.preventDefault();
        update.mutate(
          { name: value.trim() },
          { onError: (err) => toast({ title: "Couldn't save the name", description: friendlyMessage(err), tone: "danger" }) },
        );
      }}
    >
      <Input
        aria-label="Workspace name"
        className="w-48"
        value={value}
        onChange={(e) => setValue(e.target.value)}
        data-testid="setup-org-name"
      />
      <Button type="submit" size="sm" variant="secondary" disabled={!value.trim()} loading={update.isPending} data-testid="setup-org-save">
        {value.trim() === name ? "Keep this name" : "Save"}
      </Button>
    </form>
  );
};

const ClusterForm: React.FC<{ hasOthers: boolean }> = ({ hasOthers }) => {
  const [value, setValue] = useState("local");
  const update = useUpdateWorkspace();
  const toast = useToast();
  return (
    <span className="flex flex-wrap items-center gap-2">
      {hasOthers && (
        <ClusterSelect
          id="setup-cluster"
          aria-label="Cluster"
          className="w-60"
          value={value}
          onChange={setValue}
          data-testid="setup-cluster-select"
        />
      )}
      <Button asChild size="sm" variant="ghost">
        <Link to="/fleet" search={{ deploy: true }} data-testid="setup-deploy-cluster">
          Deploy a cluster
        </Link>
      </Button>
      <Button
        size="sm"
        variant="secondary"
        loading={update.isPending}
        onClick={() =>
          update.mutate(
            { defaultClusterId: value },
            { onError: (err) => toast({ title: "Couldn't save the cluster", description: friendlyMessage(err), tone: "danger" }) },
          )
        }
        data-testid="setup-cluster-save"
      >
        {hasOthers ? "Use this cluster" : "Use built-in"}
      </Button>
    </span>
  );
};
