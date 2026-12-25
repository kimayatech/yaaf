import React from "react";
import { Link } from "@tanstack/react-router";
import { KeyRound } from "lucide-react";
import type { ClusterInfo, HarnessCatalogEntry } from "@yaaf-ai/react";
import { useClusters, useModelCatalog } from "../../api/hooks";
import { useCan } from "../../auth";
import { HARNESS_DEFAULT_MODEL, HARNESS_LABEL, HARNESS_MODELS } from "../../lib/format";
import { Button } from "../../ui";
import { cn } from "../../ui/cn";

export interface HarnessOptions {
  /** Harness ids in display order. */
  harnesses: string[];
  label: (h: string) => string;
  models: (h: string) => string[];
  defaultModel: (h: string) => string;
  /** true or false once known; undefined while loading, or when a cluster doesn't report its keys. */
  ready: (h: string) => boolean | undefined;
  entry: (h: string) => HarnessCatalogEntry | undefined;
  /** A harness that needs a key has one. undefined when that isn't known. */
  anyProviderReady: boolean | undefined;
  loaded: boolean;
  /** Runs go to a cluster other than the built-in one, so its own keys count, not the ones saved in Studio. */
  remote: boolean;
  /** That cluster, when it is connected or known. */
  cluster: ClusterInfo | undefined;
}

/** Agents on Vertex AI Agent Engine call models through this control plane, with its keys. */
export const usesStudioKeys = (c: ClusterInfo | undefined) => c?.id === "local" || c?.provider === "vertex-agent-engine";

/**
 * Harness choices from the control plane's catalog, with local fallbacks while
 * it loads. Pass the cluster the runs go to: other clusters never receive the
 * keys saved in Studio, so readiness comes from what that cluster reports.
 */
export function useHarnessOptions(clusterId?: string): HarnessOptions {
  const catalog = useModelCatalog();
  const elsewhere = Boolean(clusterId) && clusterId !== "local";
  const clusters = useClusters(elsewhere);
  const cluster = elsewhere ? clusters.data?.find((c) => c.id === clusterId) : undefined;
  const remote = elsewhere && !usesStudioKeys(cluster);
  const isReady = (e: HarnessCatalogEntry): boolean | undefined => {
    if (e.keyless || !remote) return e.ready;
    return cluster?.providers ? cluster.providers.includes(e.provider ?? "") : undefined;
  };
  const byId = new Map((catalog.data ?? []).map((e) => [e.harness as string, e]));
  const harnesses = catalog.data?.length ? catalog.data.map((e) => e.harness as string) : Object.keys(HARNESS_LABEL);
  return {
    harnesses,
    label: (h) => byId.get(h)?.label ?? HARNESS_LABEL[h] ?? h,
    models: (h) => byId.get(h)?.models ?? HARNESS_MODELS[h] ?? [],
    defaultModel: (h) => byId.get(h)?.defaultModel ?? HARNESS_DEFAULT_MODEL[h] ?? "",
    ready: (h) => {
      if (!catalog.data) return undefined;
      const e = byId.get(h);
      return e ? isReady(e) : false;
    },
    entry: (h) => byId.get(h),
    anyProviderReady:
      catalog.data && (!remote || cluster?.providers) ? catalog.data.some((e) => !e.keyless && isReady(e)) : undefined,
    loaded: Boolean(catalog.data) && (!elsewhere || !clusters.isPending),
    remote,
    cluster,
  };
}

/**
 * Says, before a run fails, that the chosen harness has no model key, and
 * offers the two ways forward: add a key, or use the demo harness.
 */
export const ProviderSetupNotice: React.FC<{
  harness: string;
  /** Where the runs go; the built-in cluster when empty. */
  clusterId?: string;
  onUseDemo?: () => void;
  /** Called when "Add a key" navigates away, e.g. to close a dialog. */
  onNavigate?: () => void;
  className?: string;
}> = ({ harness, clusterId, onUseDemo, onNavigate, className }) => {
  const opts = useHarnessOptions(clusterId);
  const can = useCan();
  const e = opts.entry(harness);
  if (!e || e.keyless || opts.ready(harness) !== false) return null;
  const provider = e.providerName ?? e.provider ?? "this provider";
  return (
    <div
      role="status"
      data-testid="provider-setup-notice"
      className={cn(
        "flex flex-wrap items-center gap-x-3 gap-y-2 rounded-sm border border-warning/40 bg-warning-subtle px-3 py-2 text-[13px] text-fg",
        className,
      )}
    >
      <KeyRound className="size-4 shrink-0 text-warning" aria-hidden />
      <span className="min-w-0 flex-1">
        {opts.remote
          ? `${opts.cluster?.name ?? clusterId} has no key for ${provider}, so ${opts.label(harness)} can't answer there. Set the key on that cluster, or try the demo harness, which needs none.`
          : `No API key for ${provider} yet, so ${opts.label(harness)} can't answer. Add a key, or try the demo harness, which needs none.`}
      </span>
      <span className="flex items-center gap-2">
        {opts.remote && clusterId ? (
          <Button asChild size="sm" variant="secondary">
            <Link to="/fleet/$clusterId" params={{ clusterId }} onClick={onNavigate} data-testid="provider-setup-open-cluster">
              Open cluster
            </Link>
          </Button>
        ) : can("admin") ? (
          <Button asChild size="sm" variant="secondary">
            <Link to="/integrations" search={{ tab: "models" }} onClick={onNavigate} data-testid="provider-setup-add-key">
              Add a key
            </Link>
          </Button>
        ) : (
          <span className="text-xs text-fg-muted">Ask an admin to add one.</span>
        )}
        {onUseDemo && (
          <Button size="sm" variant="ghost" onClick={onUseDemo} data-testid="provider-setup-use-demo">
            Use demo harness
          </Button>
        )}
      </span>
    </div>
  );
};
