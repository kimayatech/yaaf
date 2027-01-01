import { NewAgentPage } from "./shell/NewAgentDialog";
import React from "react";
import {
  Link,
  type ErrorComponentProps,
  Outlet,
  createRootRoute,
  createRoute,
  createRouter,
  lazyRouteComponent,
  redirect,
} from "@tanstack/react-router";
import { AlertTriangle, Compass } from "lucide-react";
import { Button, EmptyState, Skeleton } from "./ui";
import { AppShell } from "./shell/AppShell";
import { SignInPage } from "./pages/SignIn";
import { ErrorDetails } from "./components/app/ErrorState";
import { friendlyError } from "./lib/errors";
import { NEXT_PATTERN } from "./lib/account";

// Every page is its own chunk, loaded on first navigation (the shell and sign-in stay in the
// main bundle). defaultPreload "intent" fetches a page's chunk on hover/focus of its link.
const page = <M extends Record<string, unknown>>(load: () => Promise<M>, name: keyof M & string) => lazyRouteComponent(load, name);

const NotFound: React.FC = () => (
  <div className="flex h-full items-center justify-center bg-canvas">
    <EmptyState
      icon={<Compass />}
      title="Page not found"
      description="The page you're looking for doesn't exist or has moved."
      action={
        <Button asChild variant="primary">
          <Link to="/">Back to Home</Link>
        </Button>
      }
    />
  </div>
);

const RouteError = ({ error, reset }: ErrorComponentProps) => {
  // A failed chunk load (e.g. after a deploy) is fixed by a reload, not by retrying the render.
  const chunk = error instanceof Error && /dynamically imported module|Loading chunk|Importing a module script failed/i.test(error.message);
  const f = friendlyError(error, "this page");
  return (
    <div className="flex h-full items-center justify-center bg-canvas" role="alert" data-testid="route-error">
      <EmptyState
        icon={<AlertTriangle />}
        title={chunk ? "Studio was updated" : "This page hit a problem"}
        description={
          <span className="flex flex-col items-center gap-3">
            <span>{chunk ? "Reload to get the latest version." : "The rest of Studio still works. Try again, or go back and retry later."}</span>
            <ErrorDetails details={f.details || (error instanceof Error ? error.message : String(error))} />
          </span>
        }
        action={
          <Button variant="primary" onClick={() => (chunk ? window.location.reload() : reset())}>
            {chunk ? "Reload" : "Try again"}
          </Button>
        }
      />
    </div>
  );
};

const RoutePending: React.FC = () => (
  <div className="flex flex-col gap-4 p-6" aria-busy="true" aria-label="Loading page">
    <Skeleton className="h-8 w-64" />
    <Skeleton className="h-64" />
  </div>
);

const str = (v: unknown) => (typeof v === "string" && v ? v : undefined);
const num = (v: unknown) => (typeof v === "number" ? v : typeof v === "string" && v !== "" && !isNaN(Number(v)) ? Number(v) : undefined);

const rootRoute = createRootRoute({ component: Outlet, notFoundComponent: NotFound, errorComponent: RouteError });

const signInRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/signin",
  validateSearch: (s: Record<string, unknown>): { returnTo?: string; error?: string } => ({ returnTo: str(s.returnTo), error: str(s.error) }),
  component: SignInPage,
});

const connectAppRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/connect-app",
  validateSearch: (s: Record<string, unknown>): { request?: string } => ({ request: str(s.request) }),
  component: page(() => import("./pages/ConnectApp"), "ConnectAppPage"),
});

const joinRoute = createRoute({ getParentRoute: () => rootRoute, path: "/join", component: page(() => import("./pages/Join"), "JoinPage") });

const shellRoute = createRoute({ getParentRoute: () => rootRoute, id: "shell", component: AppShell });
const homeRoute = createRoute({ getParentRoute: () => shellRoute, path: "/", component: page(() => import("./pages/Home"), "HomePage") });
export interface AgentsSearch {
  q?: string;
  archived?: boolean;
  view?: "grid" | "table";
  harness?: string;
  env?: string;
}
const agentsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/agents",
  validateSearch: (s: Record<string, unknown>): AgentsSearch => ({
    q: str(s.q),
    archived: s.archived === true || s.archived === "true" ? true : undefined,
    view: s.view === "grid" ? "grid" : undefined,
    harness: str(s.harness),
    env: str(s.env),
  }),
  component: page(() => import("./pages/Agents"), "AgentsPage"),
});

export const agentRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/agents/$agentId",
  component: page(() => import("./pages/agent/AgentLayout"), "AgentLayout"),
});
const agentIndexRoute = createRoute({
  getParentRoute: () => agentRoute,
  path: "/",
  beforeLoad: ({ params }) => {
    throw redirect({ to: "/agents/$agentId/build", params, replace: true });
  },
});
const versionsTab = page(() => import("./pages/agent/Versions"), "VersionsTab");
const agentVersionsRoute = createRoute({
  getParentRoute: () => agentRoute,
  path: "versions",
  validateSearch: (s: Record<string, unknown>): { a?: number; b?: number } => ({ a: num(s.a), b: num(s.b) }),
  component: versionsTab,
});
/** A specific version: /agents/$agentId/versions/$version?a=<version to compare against>. */
const agentVersionRoute = createRoute({
  getParentRoute: () => agentRoute,
  path: "versions/$version",
  validateSearch: (s: Record<string, unknown>): { a?: number } => ({ a: num(s.a) }),
  component: versionsTab,
});

const threadsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/threads",
  validateSearch: (s: Record<string, unknown>): { agentId?: string; accountId?: string; channel?: string; q?: string; offset?: number } => ({
    agentId: str(s.agentId),
    accountId: str(s.accountId),
    channel: str(s.channel),
    q: str(s.q),
    offset: num(s.offset),
  }),
  component: page(() => import("./pages/Threads"), "ThreadsPage"),
});
const threadRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/threads/$threadId",
  component: page(() => import("./pages/ThreadDetail"), "ThreadDetailPage"),
});
const runsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/runs",
  validateSearch: (s: Record<string, unknown>): { agentId?: string; accountId?: string; status?: string; harness?: string; offset?: number } => ({
    agentId: str(s.agentId),
    accountId: str(s.accountId),
    status: str(s.status),
    harness: str(s.harness),
    offset: num(s.offset),
  }),
  component: page(() => import("./pages/Runs"), "RunsPage"),
});
const approvalsRoute = createRoute({ getParentRoute: () => shellRoute, path: "/approvals", component: page(() => import("./pages/Approvals"), "ApprovalsPage") });
const workRoute = createRoute({ getParentRoute: () => shellRoute, path: "/work", component: page(() => import("./pages/Work"), "WorkPage") });
const workDetailRoute = createRoute({ getParentRoute: () => shellRoute, path: "/work/$workId", component: page(() => import("./pages/WorkDetail"), "WorkDetailPage") });
const knowledgeRoute = createRoute({ getParentRoute: () => shellRoute, path: "/knowledge", component: page(() => import("./pages/Knowledge"), "KnowledgePage") });
const collectionRoute = createRoute({ getParentRoute: () => shellRoute, path: "/knowledge/$collectionId", component: page(() => import("./pages/KnowledgeDetail"), "KnowledgeDetailPage") });
const runRoute = createRoute({ getParentRoute: () => shellRoute, path: "/runs/$runId", component: page(() => import("./pages/RunDetail"), "RunDetailPage") });
const auditRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/audit",
  validateSearch: (
    s: Record<string, unknown>,
  ): { actor?: string; action?: string; resource?: string; role?: string; range?: string; offset?: number; event?: string } => ({
    actor: str(s.actor),
    action: str(s.action),
    resource: str(s.resource),
    role: str(s.role),
    range: str(s.range),
    offset: num(s.offset),
    event: str(s.event),
  }),
  component: page(() => import("./pages/Audit"), "AuditPage"),
});
const settingsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/settings",
  validateSearch: (s: Record<string, unknown>): { tab?: string } => ({ tab: str(s.tab) }),
  // API keys moved to Developers; keep old links working.
  beforeLoad: ({ search }) => {
    if (search.tab === "keys") throw redirect({ to: "/developers", search: { tab: "keys" }, replace: true });
  },
  component: page(() => import("./pages/Settings"), "SettingsPage"),
});
const developersRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/developers",
  validateSearch: (s: Record<string, unknown>): { tab?: string } => ({ tab: str(s.tab) }),
  component: page(() => import("./pages/Developers"), "DevelopersPage"),
});
const integrationsRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/integrations",
  validateSearch: (s: Record<string, unknown>): { tab?: string } => ({ tab: str(s.tab) }),
  component: page(() => import("./pages/Integrations"), "IntegrationsPage"),
});

const fleetRoute = createRoute({
  getParentRoute: () => shellRoute,
  path: "/fleet",
  // ?deploy=true opens the deploy dialog, for links from elsewhere in Studio.
  validateSearch: (s: Record<string, unknown>): { deploy?: boolean } => (s.deploy === true ? { deploy: true } : {}),
  component: page(() => import("./pages/Fleet"), "FleetPage"),
});

const devRoutes = import.meta.env.DEV
  ? [
      createRoute({
        getParentRoute: () => rootRoute,
        path: "/dev/components",
        component: lazyRouteComponent(() => import("./routes/ComponentGallery"), "ComponentGallery"),
      }),
    ]
  : [];

const routeTree = rootRoute.addChildren([
  signInRoute,
  connectAppRoute,
  joinRoute,
  shellRoute.addChildren([
    homeRoute,
    agentsRoute,
    // Full-page wizards (rendered over the shell, with their own URL).
    createRoute({ getParentRoute: () => shellRoute, path: "/agents/new", component: NewAgentPage }),
    createRoute({
      getParentRoute: () => shellRoute,
      path: "/agents/assistant",
      component: page(() => import("./pages/SetupAssistant"), "SetupAssistantPage"),
    }),
    createRoute({
      getParentRoute: () => shellRoute,
      path: "/agents/templates/$name",
      component: page(() => import("./pages/TemplateSetup"), "TemplateSetupPage"),
    }),
    agentRoute.addChildren([
      agentIndexRoute,
      createRoute({ getParentRoute: () => agentRoute, path: "build", component: page(() => import("./pages/agent/Build"), "BuildTab") }),
      createRoute({ getParentRoute: () => agentRoute, path: "test", component: page(() => import("./pages/agent/Test"), "TestTab") }),
      createRoute({ getParentRoute: () => agentRoute, path: "evals", component: page(() => import("./pages/agent/Evals"), "AgentEvalsTab") }),
      agentVersionsRoute,
      agentVersionRoute,
      createRoute({ getParentRoute: () => agentRoute, path: "deploy", component: page(() => import("./pages/agent/Deploy"), "DeployTab") }),
      createRoute({ getParentRoute: () => agentRoute, path: "threads", component: page(() => import("./pages/agent/Observe"), "AgentThreadsTab") }),
      createRoute({ getParentRoute: () => agentRoute, path: "runs", component: page(() => import("./pages/agent/Observe"), "AgentRunsTab") }),
      createRoute({ getParentRoute: () => agentRoute, path: "usage", component: page(() => import("./pages/agent/Observe"), "AgentUsageTab") }),
      createRoute({ getParentRoute: () => agentRoute, path: "settings", component: page(() => import("./pages/agent/Settings"), "AgentSettingsTab") }),
    ]),
    threadsRoute,
    threadRoute,
    runsRoute,
    approvalsRoute,
    knowledgeRoute,
    collectionRoute,
    workRoute,
    workDetailRoute,
    runRoute,
    createRoute({ getParentRoute: () => shellRoute, path: "/usage", component: page(() => import("./pages/Usage"), "UsagePage") }),
    createRoute({ getParentRoute: () => shellRoute, path: "/accounts", component: page(() => import("./pages/CustomerAccounts"), "CustomerAccountsPage") }),
    createRoute({ getParentRoute: () => shellRoute, path: "/accounts/$accountId", component: page(() => import("./pages/CustomerAccounts"), "CustomerAccountPage") }),
    createRoute({ getParentRoute: () => shellRoute, path: "/sandboxes", component: page(() => import("./pages/Sandboxes"), "SandboxesPage") }),
    auditRoute,
    integrationsRoute,
    developersRoute,
    createRoute({ getParentRoute: () => shellRoute, path: "/evals", component: page(() => import("./pages/Evals"), "EvalsPage") }),
    createRoute({
      getParentRoute: () => shellRoute,
      path: "/evals/new",
      validateSearch: (s: Record<string, unknown>): { agentId?: string } => ({ agentId: str(s.agentId) }),
      component: page(() => import("./pages/NewEval"), "NewEvalPage"),
    }),
    createRoute({ getParentRoute: () => shellRoute, path: "/evals/$evalId", component: page(() => import("./pages/EvalDetail"), "EvalDetailPage") }),
    createRoute({ getParentRoute: () => shellRoute, path: "/channels", component: page(() => import("./pages/Channels"), "ChannelsPage") }),
    createRoute({ getParentRoute: () => shellRoute, path: "/integrations/mcp/new", component: page(() => import("./pages/Integrations"), "MCPServerWizardPage") }),
    createRoute({ getParentRoute: () => shellRoute, path: "/integrations/mcp/$serverId/edit", component: page(() => import("./pages/Integrations"), "MCPServerWizardPage") }),
    createRoute({ getParentRoute: () => shellRoute, path: "/channels/$channel/setup", component: page(() => import("./pages/Channels"), "ChannelSetupPage") }),
    fleetRoute,
    createRoute({
      getParentRoute: () => shellRoute,
      path: "/fleet/$clusterId",
      component: page(() => import("./pages/ClusterDetail"), "ClusterDetailPage"),
    }),
    createRoute({ getParentRoute: () => shellRoute, path: "/environments", component: page(() => import("./pages/Environments"), "EnvironmentsPage") }),
    createRoute({ getParentRoute: () => shellRoute, path: "/members", component: page(() => import("./pages/Members"), "MembersPage") }),
    settingsRoute,
    createRoute({
      getParentRoute: () => shellRoute,
      path: "/account",
      validateSearch: (s: Record<string, unknown>): { next?: string } => {
        const next = str(s.next);
        return next && NEXT_PATTERN.test(next) ? { next } : {};
      },
      component: page(() => import("./pages/Account"), "AccountPage"),
    }),
  ]),
  ...devRoutes,
]);

// The routes that render ui/Wizard.
const WIZARD_PATH = /^\/(agents\/new|evals\/new|channels\/[^/]+\/setup|integrations\/mcp\/(new|[^/]+\/edit))\/?$/;

/**
 * Leaving a wizard is a view transition, so it can animate out after its route is gone (styled
 * in studio.css). Every other navigation returns false: pages fade in with plain CSS.
 */
function transitionTypes(from: string | undefined, to: string): string[] | false {
  if (from === undefined || !WIZARD_PATH.test(from) || WIZARD_PATH.test(to)) return false;
  return window.matchMedia("(prefers-reduced-motion: reduce)").matches ? false : ["wizard-close"];
}

export const router = createRouter({
  routeTree,
  defaultPreload: "intent",
  defaultErrorComponent: RouteError,
  defaultPendingComponent: RoutePending,
  scrollRestoration: true,
  // A browser without typed transitions would start one for every navigation, so it gets none.
  defaultViewTransition:
    typeof CSS !== "undefined" && CSS.supports?.("selector(:active-view-transition-type(a))")
      ? { types: ({ fromLocation, toLocation }) => transitionTypes(fromLocation?.pathname, toLocation.pathname) }
      : false,
});

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}
