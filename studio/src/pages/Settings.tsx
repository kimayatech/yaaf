import React, { useEffect, useRef, useState } from "react";
import type { HarnessName, Role, SSOConfig, Workspace } from "@yaaf-ai/react";
import { KeyRound, Plus, RefreshCw, ShieldCheck, Trash2 } from "lucide-react";
import { useNavigate, useSearch } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import { API_BASE, selectWorkspace } from "../api/client";
import { useSpend, useApiKeys, useCreateApiKey, useDeleteWorkspace, useRevokeApiKey, useRotateVaultKey, useSSOConfig, useUpdateSSO, useUpdateWorkspace, useWorkspace } from "../api/hooks";
import { ROLE_DESCRIPTION, ROLE_LABEL, useCan, useIsOperator } from "../auth";
import { Page, PageBody, PageHeader } from "../shell/PageHeader";
import {
  Badge,
  Button,
  Card,
  CardBody,
  CardHeader,
  CopyButton,
  Dialog,
  DialogContent,
  EmptyState,
  Field,
  Input,
  Select,
  Textarea,
  Skeleton,
  SwitchRow,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  useToast,
} from "../ui";
import { HARNESS_DEFAULT_MODEL, HARNESS_LABEL, relativeTime } from "../lib/format";
import { ReadOnlyNotice } from "../components/app/common";
import { ErrorState, RefreshError } from "../components/app/ErrorState";
import { ClusterSelect } from "../components/app/ClusterSelect";
import { friendlyMessage } from "../lib/errors";

const TABS = ["general", "limits", "auth"] as const;
type SettingsTab = (typeof TABS)[number];

const ROLES: Role[] = ["admin", "developer", "viewer"];

export const SettingsPage: React.FC = () => {
  const can = useCan();
  const isOperator = useIsOperator();
  // The selected tab is in the URL (?tab=keys) so it survives reloads and can be linked.
  const search = useSearch({ from: "/shell/settings" });
  const navigate = useNavigate({ from: "/settings" });
  const rawTab: SettingsTab = (TABS as readonly string[]).includes(search.tab ?? "") ? (search.tab as SettingsTab) : "general";
  const tab: SettingsTab = !isOperator && rawTab === "auth" ? "general" : rawTab;
  return (
    <Page>
      <PageHeader
        title="Settings"
        description={isOperator ? "Workspace defaults, spend controls and single sign-on." : "Workspace defaults and spend controls."}
      />
      <PageBody>
        <Tabs value={tab} onValueChange={(v) => void navigate({ search: { tab: v === "general" ? undefined : v }, replace: true })}>
          <TabsList>
            <TabsTrigger value="general" data-testid="settings-tab-general">
              General
            </TabsTrigger>
            <TabsTrigger value="limits" data-testid="settings-tab-limits">
              Limits & budget
            </TabsTrigger>
            {isOperator && (
              <TabsTrigger value="auth" data-testid="settings-tab-auth">
                Authentication
              </TabsTrigger>
            )}
          </TabsList>
          <TabsContent value="general" className="pt-6">
            <GeneralSettings />
          </TabsContent>
          {isOperator && (
            <TabsContent value="auth" className="pt-6">
              {can("admin") ? <SSOSettings /> : <ReadOnlyNotice min="admin" what="that SSO is managed by admins" />}
            </TabsContent>
          )}
          <TabsContent value="limits" className="pt-6">
            <LimitsSettings />
          </TabsContent>
        </Tabs>
      </PageBody>
    </Page>
  );
};

const LimitsSettings: React.FC = () => {
  const ws = useWorkspace();
  const spend = useSpend();
  const update = useUpdateWorkspace();
  const can = useCan();
  const toast = useToast();
  const [perMinute, setPerMinute] = useState("");
  const [perDay, setPerDay] = useState("");
  const [budget, setBudget] = useState("");
  // The server values the inputs were last synced to. A refetch (window focus,
  // another tab saving) updates only the inputs the user hasn't edited.
  const baseline = useRef<LimitInputs | null>(null);
  useEffect(() => {
    if (!ws.data) return;
    const next = limitInputs(ws.data);
    const prev = baseline.current;
    baseline.current = next;
    const sync = (key: keyof LimitInputs) => (cur: string) => (prev === null || cur === prev[key] ? next[key] : cur);
    setPerMinute(sync("perMinute"));
    setPerDay(sync("perDay"));
    setBudget(sync("budget"));
  }, [ws.data]);
  if (!ws.data && ws.isError) return <ErrorState error={ws.error} what="workspace settings" onRetry={() => void ws.refetch()} retrying={ws.isFetching} />;
  if (!ws.data) return <Skeleton className="h-64" />;
  const perMinuteNum = parseLimit(perMinute, true);
  const perDayNum = parseLimit(perDay, true);
  const budgetNum = parseLimit(budget, false);
  const invalid = perMinuteNum === null || perDayNum === null || budgetNum === null;
  const saved = {
    perMinute: ws.data.endUserLimits?.runsPerMinute ?? 0,
    perDay: ws.data.endUserLimits?.runsPerDay ?? 0,
    budget: ws.data.monthlyBudgetUsd ?? 0,
  };
  const dirty = perMinuteNum !== saved.perMinute || perDayNum !== saved.perDay || budgetNum !== saved.budget;
  const spent = spend.data?.spentThisMonthUsd;
  const pct = spent !== undefined && saved.budget > 0 ? Math.min(100, (spent / saved.budget) * 100) : null;

  return (
    <form
      className="flex max-w-3xl flex-col gap-6"
      onSubmit={(e) => {
        e.preventDefault();
        if (invalid || !ws.data) return;
        const submitted: LimitInputs = { perMinute, perDay, budget };
        update.mutate(
          {
            endUserLimits: { runsPerMinute: perMinuteNum, runsPerDay: perDayNum },
            // Only the limit fields are sent: PUT /v1/workspace keeps the
            // stored value of every field the body leaves out (retention
            // included), so a save here can't undo a retention change made
            // elsewhere since this page loaded.
            monthlyBudgetUsd: budgetNum,
          },
          {
            onSuccess: () => {
              // The refetch that follows then replaces what was just saved.
              baseline.current = submitted;
              toast({ title: "Limits saved", tone: "success" });
            },
            onError: (err) => toast({ title: "Couldn't save", description: friendlyMessage(err), tone: "danger" }),
          },
        );
      }}
    >
      <ReadOnlyNotice min="admin" what="limits and budgets" />
      <fieldset disabled={!can("admin")} className="flex flex-col gap-6">
        <Card>
          <CardHeader
            title="Per-user run limits"
            description="Caps how many runs each of your end users (an end-user token's user) can start. Requests over a limit get a 429 with Retry-After. Leave empty for no limit."
          />
          <CardBody className="grid gap-4 md:grid-cols-2">
            <Field label="Runs per minute" htmlFor="lim-minute" error={perMinuteNum === null ? "Enter a whole number of 0 or more." : undefined}>
              <Input
                id="lim-minute"
                data-testid="limit-per-minute"
                inputMode="numeric"
                placeholder="No limit"
                value={perMinute}
                aria-invalid={perMinuteNum === null || undefined}
                onChange={(e) => setPerMinute(e.target.value)}
              />
            </Field>
            <Field label="Runs per day" htmlFor="lim-day" hint="Resets at midnight UTC" error={perDayNum === null ? "Enter a whole number of 0 or more." : undefined}>
              <Input
                id="lim-day"
                data-testid="limit-per-day"
                inputMode="numeric"
                placeholder="No limit"
                value={perDay}
                aria-invalid={perDayNum === null || undefined}
                onChange={(e) => setPerDay(e.target.value)}
              />
            </Field>
          </CardBody>
        </Card>
        <Card>
          <CardHeader
            title="Monthly budget"
            description="New runs stop once this month's estimated model spend reaches the budget. API calls get a 402 and Slack or Teams users get a message. Leave empty for no budget."
          />
          <CardBody className="flex flex-col gap-4">
            <Field label="Budget (USD per calendar month, UTC)" htmlFor="lim-budget" error={budgetNum === null ? "Enter an amount of 0 or more." : undefined}>
              <Input
                id="lim-budget"
                data-testid="monthly-budget"
                inputMode="decimal"
                placeholder="No budget"
                className="max-w-xs"
                value={budget}
                aria-invalid={budgetNum === null || undefined}
                onChange={(e) => setBudget(e.target.value)}
              />
            </Field>
            {pct !== null && (
              <div className="flex flex-col gap-1.5" data-testid="budget-progress">
                <div className="h-1.5 overflow-hidden rounded-full bg-subtle">
                  <div className={pct >= 90 ? "h-full bg-danger" : pct >= 75 ? "h-full bg-warning" : "h-full bg-accent"} style={{ width: `${pct}%` }} />
                </div>
                <span className="text-xs text-fg-muted">
                  ${(spent ?? 0).toFixed(2)} spent this month of ${saved.budget.toFixed(2)} ({Math.round(pct)}%)
                </span>
              </div>
            )}
          </CardBody>
        </Card>
        <p className="text-xs text-fg-muted">
          Limits and budgets are counted by each control-plane replica, and spend is estimated from list prices. Models without a known price count as $0. Use them as
          guard rails and not for billing.
        </p>
        <div className="flex justify-end">
          <Button type="submit" variant="primary" disabled={!dirty || invalid} loading={update.isPending} data-testid="save-limits">
            Save limits
          </Button>
        </div>
      </fieldset>
    </form>
  );
};

interface LimitInputs {
  perMinute: string;
  perDay: string;
  budget: string;
}

function limitInputs(ws: Workspace): LimitInputs {
  return {
    perMinute: ws.endUserLimits?.runsPerMinute ? String(ws.endUserLimits.runsPerMinute) : "",
    perDay: ws.endUserLimits?.runsPerDay ? String(ws.endUserLimits.runsPerDay) : "",
    budget: ws.monthlyBudgetUsd ? String(ws.monthlyBudgetUsd) : "",
  };
}

/** Empty means none (0). Returns null for anything that isn't a finite number >= 0 (a whole number for run limits). */
function parseLimit(v: string, whole: boolean): number | null {
  if (v.trim() === "") return 0;
  const x = Number(v);
  if (!Number.isFinite(x) || x < 0) return null;
  if (whole && !Number.isInteger(x)) return null;
  return x;
}

const GeneralSettings: React.FC = () => {
  const ws = useWorkspace();
  const update = useUpdateWorkspace();
  const deleteWs = useDeleteWorkspace();
  const qc = useQueryClient();
  const navigate = useNavigate();
  const can = useCan();
  const isOperator = useIsOperator();
  const toast = useToast();
  const [form, setForm] = useState<Workspace | null>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);
  useEffect(() => {
    if (ws.data) setForm(ws.data);
  }, [ws.data]);
  if (!form && ws.isError) return <ErrorState error={ws.error} what="workspace settings" onRetry={() => void ws.refetch()} retrying={ws.isFetching} />;
  if (!form) return <Skeleton className="h-64" />;
  const dirty = JSON.stringify(form) !== JSON.stringify(ws.data);
  const isDefault = form.id === "default";

  return (
    <div className="flex max-w-3xl flex-col gap-6">
    <form
      className="flex flex-col gap-6"
      onSubmit={(e) => {
        e.preventDefault();
        // Only this tab's fields: limits and budget are saved on their own tab,
        // and sending a stale copy of them here would undo those changes.
        const { name, defaultHarness, defaultModel, defaultClusterId, retentionDays } = form;
        update.mutate({ name, defaultHarness, defaultModel, defaultClusterId, retentionDays }, {
          onSuccess: () => toast({ title: "Workspace saved", tone: "success" }),
          onError: (err) => toast({ title: "Couldn't save", description: friendlyMessage(err), tone: "danger" }),
        });
      }}
    >
      <ReadOnlyNotice min="admin" what="workspace settings" />
      <fieldset disabled={!can("admin")} className="flex flex-col gap-6">
        <Card>
          <CardHeader title="Workspace" />
          <CardBody className="grid gap-4 md:grid-cols-2">
            <Field label="Name" htmlFor="ws-name">
              <Input id="ws-name" data-testid="workspace-name-input" value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} />
            </Field>
            <Field label="Workspace ID" htmlFor="ws-id">
              <Input id="ws-id" className="font-mono" value={form.id} readOnly />
            </Field>
          </CardBody>
        </Card>
        <Card>
          <CardHeader title="Defaults for new agents" />
          <CardBody className="grid gap-4 md:grid-cols-2">
            <Field label="Default harness" htmlFor="ws-harness">
              <Select
                id="ws-harness"
                value={form.defaultHarness}
                onChange={(e) => setForm({ ...form, defaultHarness: e.target.value, defaultModel: HARNESS_DEFAULT_MODEL[e.target.value as HarnessName] })}
              >
                {Object.entries(HARNESS_LABEL).map(([h, l]) => (
                  <option key={h} value={h}>
                    {l}
                  </option>
                ))}
              </Select>
            </Field>
            <Field label="Default model" htmlFor="ws-model">
              <Input id="ws-model" className="font-mono" value={form.defaultModel} onChange={(e) => setForm({ ...form, defaultModel: e.target.value })} />
            </Field>
            <Field label="Default cluster" htmlFor="ws-cluster" hint="Where agents created in Studio run. Existing agents stay where they are.">
              <ClusterSelect
                id="ws-cluster"
                data-testid="workspace-default-cluster"
                value={form.defaultClusterId || "local"}
                onChange={(id) => setForm({ ...form, defaultClusterId: id })}
              />
            </Field>
          </CardBody>
        </Card>
        <Card>
          <CardHeader title="Data retention" description="How long thread transcripts and run traces are kept." />
          <CardBody className="max-w-xs">
            <Field label="Retention (days)" htmlFor="ws-retention" hint="0 keeps data forever.">
              <Input id="ws-retention" type="number" min={0} value={form.retentionDays} onChange={(e) => setForm({ ...form, retentionDays: Number(e.target.value) })} />
            </Field>
          </CardBody>
        </Card>
      </fieldset>
      {can("admin") && (
        <div className="flex gap-2">
          <Button type="submit" variant="primary" disabled={!dirty} loading={update.isPending} data-testid="workspace-save">
            Save changes
          </Button>
          {dirty && (
            <Button type="button" variant="ghost" onClick={() => setForm(ws.data!)}>
              Discard
            </Button>
          )}
        </div>
      )}
      {can("admin") && !isDefault && (
        <Card className="border-danger/40">
          <CardHeader
            title="Danger zone"
            description="Deletes this workspace and takes you back to the default one."
          />
          <CardBody>
            <Button type="button" variant="danger" onClick={() => setConfirmDelete(true)} data-testid="delete-workspace-btn">
              <Trash2 /> Delete workspace
            </Button>
          </CardBody>
        </Card>
      )}
      <Dialog open={confirmDelete} onOpenChange={setConfirmDelete}>
        <DialogContent
          title={`Delete workspace "${form.name}"?`}
          description={`Workspace ID "${form.id}" will be deleted.`}
          footer={
            <>
              <Button onClick={() => setConfirmDelete(false)}>Cancel</Button>
              <Button
                variant="danger"
                loading={deleteWs.isPending}
                data-testid="confirm-delete-workspace-btn"
                onClick={() =>
                  deleteWs.mutate(form.id, {
                    onSuccess: async () => {
                      toast({ title: `Deleted workspace ${form.name}`, tone: "success" });
                      setConfirmDelete(false);
                      selectWorkspace(undefined);
                      await navigate({ to: "/" });
                      await qc.resetQueries();
                    },
                    onError: (err) => toast({ title: "Couldn't delete workspace", description: friendlyMessage(err), tone: "danger" }),
                  })
                }
              >
                Delete workspace
              </Button>
            </>
          }
        >
          <p className="text-[13px] text-fg-secondary">This can't be undone.</p>
        </DialogContent>
      </Dialog>
    </form>
    {can("admin") && isOperator && isDefault && <VaultKeyRotationCard />}
    </div>
  );
};

const VaultKeyRotationCard: React.FC = () => {
  const rotate = useRotateVaultKey();
  const toast = useToast();
  const [keyVersion, setKeyVersion] = useState("");
  const [result, setResult] = useState<{ keyVersion: string; secretsRotated: number; tokensRotated: number; note?: string } | null>(null);

  return (
    <Card data-testid="vault-rotate-card">
      <CardHeader
        title={
          <span className="flex items-center gap-2">
            <KeyRound className="size-4 text-fg-muted" /> Vault key rotation
          </span>
        }
        description="Re-encrypts all stored workspace secrets and end-user OAuth tokens on this control plane with a key version from YAAF_VAULT_KEYS."
      />
      <CardBody className="flex flex-col gap-4">
        <div className="flex flex-col gap-3 sm:flex-row sm:items-end">
          <div className="flex-1">
            <Field
              label="Target key version"
              htmlFor="vault-key-version"
              hint="First add the new key to YAAF_VAULT_KEYS on every replica and restart. Then enter its version label, such as v2."
            >
              <Input
                id="vault-key-version"
                data-testid="vault-key-version-input"
                className="font-mono"
                placeholder="v2"
                value={keyVersion}
                onChange={(e) => setKeyVersion(e.target.value)}
              />
            </Field>
          </div>
          <Button
            type="button"
            variant="primary"
            disabled={!keyVersion.trim()}
            loading={rotate.isPending}
            data-testid="vault-rotate-btn"
            onClick={() =>
              rotate.mutate(
                { keyVersion: keyVersion.trim() },
                {
                  onSuccess: (res) => {
                    setResult(res);
                    toast({
                      title: `Vault rotated to ${res.keyVersion}`,
                      description: `Re-encrypted ${res.secretsRotated} secret(s) and ${res.tokensRotated} token(s).`,
                      tone: "success",
                    });
                  },
                  onError: (err) => toast({ title: "Vault rotation failed", description: friendlyMessage(err), tone: "danger" }),
                },
              )
            }
          >
            <RefreshCw /> Rotate keys
          </Button>
        </div>
        {result && (
          <div className="rounded-sm border border-line-subtle bg-subtle px-3 py-2 text-xs text-fg-secondary" data-testid="vault-rotate-result">
            Rotated to <span className="font-mono font-medium text-fg">{result.keyVersion}</span>: {result.secretsRotated} secret(s), {result.tokensRotated} token(s).
            {result.note ? ` ${result.note}.` : ""}
          </div>
        )}
      </CardBody>
    </Card>
  );
};

const SSOSettings: React.FC = () => {
  const sso = useSSOConfig();
  const update = useUpdateSSO();
  const toast = useToast();
  const [form, setForm] = useState<SSOConfig | null>(null);
  const [secret, setSecret] = useState("");
  const [domains, setDomains] = useState("");
  useEffect(() => {
    if (sso.data) {
      setForm(sso.data);
      setDomains((sso.data.allowedDomains ?? []).join(", "));
    }
  }, [sso.data]);
  if (!form && sso.isError) return <ErrorState error={sso.error} what="SSO settings" onRetry={() => void sso.refetch()} retrying={sso.isFetching} />;
  if (!form) return <Skeleton className="h-64" />;
  const set = (patch: Partial<SSOConfig>) => setForm({ ...form, ...patch });
  const callback = form.redirectUrl || form.oidcRedirectUrl || `${API_BASE}/v1/auth/sso/callback`;
  const spInfo = form.samlServiceProvider ?? {
    entityId: `${API_BASE}/v1/auth/sso/saml/metadata`,
    acsUrl: `${API_BASE}/v1/auth/sso/saml/acs`,
    metadataUrl: `${API_BASE}/v1/auth/sso/saml/metadata`,
  };

  const save = (e: React.FormEvent) => {
    e.preventDefault();
    const payload: Partial<SSOConfig> = {
      ...form,
      allowedDomains: domains.split(",").map((d) => d.trim().toLowerCase()).filter(Boolean),
      clientSecret: secret || undefined,
    };
    delete payload.clientSecretSet;
    delete payload.samlServiceProvider;
    delete payload.oidcRedirectUrl;
    update.mutate(payload, {
      onSuccess: () => {
        setSecret("");
        toast({ title: "SSO settings saved", tone: "success" });
      },
      onError: (err) => toast({ title: "Couldn't save SSO settings", description: friendlyMessage(err), tone: "danger" }),
    });
  };

  return (
    <form onSubmit={save} className="flex max-w-3xl flex-col gap-6" data-testid="sso-form">
      <Card>
        <CardHeader
          title={
            <span className="flex items-center gap-2">
              <ShieldCheck className="size-4 text-fg-muted" /> Single sign-on
            </span>
          }
          description="Let members sign in with your identity provider (Okta, Microsoft Entra ID, Google Workspace and others)."
          actions={sso.data?.enabled ? <Badge tone="success" dot>Enabled</Badge> : <Badge tone="outline">Off</Badge>}
        />
        <CardBody className="flex flex-col gap-4">
          <SwitchRow id="sso-enabled" label="Enable SSO" checked={form.enabled} onCheckedChange={(v) => set({ enabled: v })} />
          <div className="grid gap-4 md:grid-cols-2">
            <Field label="Protocol" htmlFor="sso-protocol">
              <Select id="sso-protocol" value={form.protocol} onChange={(e) => set({ protocol: e.target.value as SSOConfig["protocol"] })}>
                <option value="oidc">OpenID Connect</option>
                <option value="saml">SAML 2.0</option>
              </Select>
            </Field>
            <Field label="Button label" htmlFor="sso-display" hint='Shown as "Continue with …" on the sign-in page.'>
              <Input id="sso-display" placeholder="Okta" value={form.displayName ?? ""} onChange={(e) => set({ displayName: e.target.value })} />
            </Field>
          </div>
          {form.protocol === "saml" ? (
            <div className="grid gap-4 md:grid-cols-2" data-testid="sso-saml">
              <Field label="IdP metadata URL" htmlFor="sso-saml" hint="From your identity provider, for example the Federation metadata URL in Entra ID." className="md:col-span-2">
                <Input id="sso-saml" data-testid="sso-saml-url" className="font-mono" placeholder="https://your-org.okta.com/app/…/sso/saml/metadata" value={form.samlMetadataUrl ?? ""} onChange={(e) => set({ samlMetadataUrl: e.target.value })} />
              </Field>
              <Field label="Or paste the IdP metadata XML" htmlFor="sso-saml-xml" hint="Used instead of the URL when set." className="md:col-span-2">
                <Textarea id="sso-saml-xml" data-testid="sso-saml-xml" className="font-mono text-[12px]" rows={4} value={form.samlMetadataXml ?? ""} onChange={(e) => set({ samlMetadataXml: e.target.value })} />
              </Field>
              <Field label="Entity ID (audience)" htmlFor="sso-sp-entity" hint="Register these in your identity provider.">
                <div className="flex items-center gap-2">
                  <Input id="sso-sp-entity" className="font-mono" value={spInfo.entityId} readOnly />
                  <CopyButton value={spInfo.entityId} label="Copy entity ID" />
                </div>
              </Field>
              <Field label="ACS URL (reply URL)" htmlFor="sso-sp-acs">
                <div className="flex items-center gap-2">
                  <Input id="sso-sp-acs" className="font-mono" value={spInfo.acsUrl} readOnly />
                  <CopyButton value={spInfo.acsUrl} label="Copy ACS URL" />
                </div>
              </Field>
              <p className="text-[13px] text-fg-muted md:col-span-2">
                Your identity provider can also import{" "}
                <a className="text-accent underline-offset-2 hover:underline" href={`${spInfo.metadataUrl}?download=1`}>
                  yaaf's SP metadata
                </a>
                . Send the user's email as an attribute (email or mail) or as the NameID.
              </p>
            </div>
          ) : (
            <div className="grid gap-4 md:grid-cols-2">
              <Field label="Issuer URL" htmlFor="sso-issuer" className="md:col-span-2">
                <Input id="sso-issuer" data-testid="sso-issuer" className="font-mono" placeholder="https://your-org.okta.com" value={form.issuer ?? ""} onChange={(e) => set({ issuer: e.target.value })} />
              </Field>
              <Field label="Client ID" htmlFor="sso-client">
                <Input id="sso-client" data-testid="sso-client-id" className="font-mono" value={form.clientId ?? ""} onChange={(e) => set({ clientId: e.target.value })} />
              </Field>
              <Field label="Client secret" htmlFor="sso-secret" hint={form.clientSecretSet ? "A secret is saved. Leave empty to keep it." : "Write-only."}>
                <Input id="sso-secret" type="password" autoComplete="off" placeholder={form.clientSecretSet ? "••••••••" : ""} value={secret} onChange={(e) => setSecret(e.target.value)} />
              </Field>
              <Field label="Redirect URI" htmlFor="sso-redirect" hint="Register this in your identity provider." className="md:col-span-2">
                <div className="flex items-center gap-2">
                  <Input id="sso-redirect" className="font-mono" value={callback} readOnly />
                  <CopyButton value={callback} label="Copy redirect URI" />
                </div>
              </Field>
            </div>
          )}
        </CardBody>
      </Card>

      <Card>
        <CardHeader title="Access" description="Who can join, and whether Studio requires sign-in." />
        <CardBody className="flex flex-col gap-4">
          <Field label="Allowed email domains" htmlFor="sso-domains" hint="Comma separated. Anyone with a verified email on these domains joins with the default role. Leave empty to allow invited members only.">
            <Input id="sso-domains" placeholder="acme.com, acme.io" value={domains} onChange={(e) => setDomains(e.target.value)} />
          </Field>
          <Field label="Default role" htmlFor="sso-role" hint={ROLE_DESCRIPTION[form.defaultRole]}>
            <Select id="sso-role" className="max-w-xs" value={form.defaultRole} onChange={(e) => set({ defaultRole: e.target.value as Role })}>
              {ROLES.map((r) => (
                <option key={r} value={r}>
                  {ROLE_LABEL[r]}
                </option>
              ))}
            </Select>
          </Field>
          <SwitchRow
            id="sso-enforce"
            label="Require sign-in for Studio"
            description="When on, every Studio and API request needs an SSO session or an API key. Make sure SSO works before turning this on."
            checked={form.enforceSso}
            onCheckedChange={(v) => set({ enforceSso: v })}
          />
          <SwitchRow
            id="sso-open-signup"
            data-testid="sso-open-signup"
            label="Open signup"
            description="When on, anyone who signs in with SSO from outside your allowed domains gets their own isolated organization and workspace, as its admin. yaaf sends a member.signed_up webhook event."
            checked={!!form.openSignup}
            onCheckedChange={(v) => set({ openSignup: v })}
          />
        </CardBody>
      </Card>
      <div>
        <Button type="submit" variant="primary" loading={update.isPending} data-testid="sso-save">
          Save SSO settings
        </Button>
      </div>
    </form>
  );
};

export const ApiKeys: React.FC = () => {
  const keys = useApiKeys(true);
  const create = useCreateApiKey();
  const revoke = useRevokeApiKey();
  const toast = useToast();
  const [open, setOpen] = useState(false);
  const [name, setName] = useState("");
  const [role, setRole] = useState<Role>("developer");
  const [secret, setSecret] = useState<string | null>(null);
  const [revoking, setRevoking] = useState<{ id: string; name: string } | null>(null);

  const close = () => {
    setOpen(false);
    setSecret(null);
    setName("");
  };

  return (
    <div className="flex max-w-4xl flex-col gap-4">
      <div className="flex items-center justify-between gap-4">
        <p className="text-[13px] text-fg-secondary">
          Keys authenticate servers and CI with the <span className="font-mono">X-Yaaf-API-Key</span> header. Each key has a role, and its use is audited.
        </p>
        <Button variant="primary" onClick={() => setOpen(true)} data-testid="create-api-key-btn">
          <Plus /> Create key
        </Button>
      </div>
      <RefreshError q={keys} what="API keys" />
      <Card>
        {keys.isPending ? (
          <Skeleton className="m-4 h-24" />
        ) : keys.isError && !keys.data ? (
          <ErrorState error={keys.error} what="API keys" onRetry={() => void keys.refetch()} retrying={keys.isFetching} />
        ) : (keys.data?.length ?? 0) === 0 ? (
          <EmptyState icon={<KeyRound />} title="No API keys" description="Create a key to call the yaaf API from your backend." />
        ) : (
          <table className="w-full text-[13px]" data-testid="api-keys-table">
            <thead className="border-b border-line-subtle text-left text-xs text-fg-muted">
              <tr>
                <th className="px-4 py-2 font-medium">Name</th>
                <th className="px-4 py-2 font-medium">Key</th>
                <th className="px-4 py-2 font-medium">Role</th>
                <th className="px-4 py-2 font-medium">Created</th>
                <th className="px-4 py-2 font-medium">Last used</th>
                <th className="px-4 py-2" />
              </tr>
            </thead>
            <tbody className="divide-y divide-line-subtle">
              {keys.data!.map((k) => (
                <tr key={k.id} data-testid="api-key-row">
                  <td className="px-4 py-2.5 font-medium text-fg">{k.name}</td>
                  <td className="px-4 py-2.5 font-mono text-xs text-fg-secondary">{k.prefix}…</td>
                  <td className="px-4 py-2.5">
                    <Badge>{ROLE_LABEL[k.role]}</Badge>
                  </td>
                  <td className="px-4 py-2.5 text-xs text-fg-muted">
                    {relativeTime(k.createdAt)} · {k.createdBy}
                  </td>
                  <td className="px-4 py-2.5 text-xs text-fg-muted">{k.lastUsedAt ? relativeTime(k.lastUsedAt) : "Never"}</td>
                  <td className="px-4 py-2.5 text-right">
                    <Button size="sm" variant="ghost" onClick={() => setRevoking({ id: k.id, name: k.name })}>
                      <Trash2 /> Revoke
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
          title={secret ? "Copy your new key" : "Create API key"}
          description={secret ? "This is the only time the key is shown. Store it in your secret manager." : undefined}
          footer={
            secret ? (
              <Button variant="primary" onClick={close}>
                Done
              </Button>
            ) : (
              <>
                <Button onClick={close}>Cancel</Button>
                <Button
                  variant="primary"
                  disabled={!name.trim()}
                  loading={create.isPending}
                  data-testid="create-api-key-confirm"
                  onClick={() =>
                    create.mutate(
                      { name: name.trim(), role },
                      {
                        onSuccess: (r) => setSecret(r.secret),
                        onError: (err) => toast({ title: "Couldn't create key", description: friendlyMessage(err), tone: "danger" }),
                      },
                    )
                  }
                >
                  Create key
                </Button>
              </>
            )
          }
        >
          {secret ? (
            <div className="flex items-center gap-2">
              <Input readOnly value={secret} className="font-mono text-xs" data-testid="api-key-secret" onFocus={(e) => e.target.select()} />
              <CopyButton value={secret} label="Copy key" />
            </div>
          ) : (
            <div className="flex flex-col gap-4">
              <Field label="Name" htmlFor="key-name" hint="Where it's used, e.g. production-backend">
                <Input id="key-name" data-testid="api-key-name" autoFocus value={name} onChange={(e) => setName(e.target.value)} />
              </Field>
              <Field label="Role" htmlFor="key-role" hint={ROLE_DESCRIPTION[role]}>
                <Select id="key-role" value={role} onChange={(e) => setRole(e.target.value as Role)}>
                  {ROLES.map((r) => (
                    <option key={r} value={r}>
                      {ROLE_LABEL[r]}
                    </option>
                  ))}
                </Select>
              </Field>
            </div>
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={!!revoking} onOpenChange={(o) => !o && setRevoking(null)}>
        <DialogContent
          size="sm"
          title={`Revoke ${revoking?.name}?`}
          description="Requests that use this key will fail right away. This can't be undone."
          footer={
            <>
              <Button onClick={() => setRevoking(null)}>Cancel</Button>
              <Button
                variant="danger"
                loading={revoke.isPending}
                onClick={() =>
                  revoking &&
                  revoke.mutate(revoking.id, {
                    onSuccess: () => {
                      toast({ title: `Revoked ${revoking.name}`, tone: "success" });
                      setRevoking(null);
                    },
                    onError: (err) => toast({ title: "Couldn't revoke", description: friendlyMessage(err), tone: "danger" }),
                  })
                }
              >
                Revoke key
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
