import React, { useEffect, useState } from "react";
import type { OrgSSOConfig, Role } from "@yaaf-ai/react";
import { Globe, Plus, ShieldCheck, Trash2, Users } from "lucide-react";
import { useCreateOrgSCIMToken, useOrgSSO, useOrgSSOChange, useRevokeOrgSCIMToken } from "../../api/hooks";
import { ROLE_DESCRIPTION, ROLE_LABEL } from "../../auth";
import { Badge, Button, Card, CardBody, CardHeader, CopyButton, Dialog, DialogContent, Field, IconButton, Input, Select, Skeleton, SwitchRow, useToast } from "../../ui";
import { ErrorState } from "../../components/app/ErrorState";
import { errorStatus, friendlyMessage, serverReason } from "../../lib/errors";
import { ProviderFields } from "./ProviderFields";

const ROLES: Role[] = ["admin", "developer", "viewer"];

/** The server says what to do about these; nobody else changed anything. */
const reason = (err: unknown) => {
  const r = serverReason(err);
  return r ? `${r[0].toUpperCase()}${r.slice(1)}.` : friendlyMessage(err);
};

/** Single sign-on that an organization sets up for its own people. */
export const OrgSSOSettings: React.FC<{ orgId: string }> = ({ orgId }) => {
  const sso = useOrgSSO(orgId);
  if (!sso.data && errorStatus(sso.error) === 404)
    return (
      <Card className="max-w-3xl" data-testid="org-sso-unavailable">
        <CardHeader title={title(<ShieldCheck />, "Single sign-on")} description="This organization can't have its own single sign-on. Only organizations created by signing up can. People sign in the way the server is set up." />
      </Card>
    );
  if (!sso.data && sso.isError) return <ErrorState error={sso.error} what="SSO settings" onRetry={() => void sso.refetch()} retrying={sso.isFetching} />;
  if (!sso.data) return <Skeleton className="h-64" />;
  return (
    <div className="flex max-w-3xl flex-col gap-6">
      <DomainsCard orgId={orgId} sso={sso.data} />
      <ProviderForm orgId={orgId} sso={sso.data} />
      <ScimCard orgId={orgId} sso={sso.data} />
    </div>
  );
};

const title = (icon: React.ReactNode, text: string) => (
  <span className="flex items-center gap-2 [&_svg]:size-4 [&_svg]:text-fg-muted">
    {icon} {text}
  </span>
);

const Copyable: React.FC<{ label: string; value: string }> = ({ label, value }) => (
  <div className="flex min-w-0 flex-col gap-1">
    <span className="text-xs text-fg-muted">{label}</span>
    <div className="flex items-center gap-2">
      <span className="min-w-0 break-all font-mono text-xs text-fg">{value}</span>
      <CopyButton value={value} label={`Copy ${label}`} />
    </div>
  </div>
);

const DomainsCard: React.FC<{ orgId: string; sso: OrgSSOConfig }> = ({ orgId, sso }) => {
  const change = useOrgSSOChange(orgId);
  const toast = useToast();
  const [domain, setDomain] = useState("");
  const [removing, setRemoving] = useState<string | null>(null);
  const busy = (what: string, d: string) => change.isPending && change.variables?.do === what && "domain" in change.variables && change.variables.domain === d;
  const add = (e: React.FormEvent) => {
    e.preventDefault();
    if (!domain.trim()) return;
    change.mutate(
      { do: "add-domain", domain: domain.trim() },
      { onSuccess: () => setDomain(""), onError: (err) => toast({ title: "Couldn't add the domain", description: reason(err), tone: "danger" }) },
    );
  };
  return (
    <Card data-testid="sso-domains-card">
      <CardHeader title={title(<Globe />, "Email domains")} description="Your identity provider can sign in people on domains your organization has verified." />
      <CardBody className="flex flex-col gap-4">
        {sso.domains.map((d) => (
          <div key={d.domain} className="flex flex-col gap-3 rounded-sm border border-line-subtle p-3" data-testid="sso-domain">
            <div className="flex items-center gap-2">
              <span className="text-[13px] font-medium text-fg">{d.domain}</span>
              {d.verified ? <Badge tone="success" dot>Verified</Badge> : <Badge tone="warning" dot>Not verified</Badge>}
              <span className="flex-1" />
              {!d.verified && (
                <Button
                  size="sm"
                  loading={busy("verify-domain", d.domain)}
                  data-testid="sso-domain-verify"
                  onClick={() =>
                    change.mutate(
                      { do: "verify-domain", domain: d.domain },
                      {
                        onSuccess: () => toast({ title: `${d.domain} is verified`, tone: "success" }),
                        onError: (err) => toast({ title: "Not verified yet", description: reason(err), tone: "danger" }),
                      },
                    )
                  }
                >
                  Verify
                </Button>
              )}
              <IconButton label={`Remove ${d.domain}`} size="sm" icon={<Trash2 />} onClick={() => setRemoving(d.domain)} />
            </div>
            {!d.verified && (
              <>
                <p className="text-xs text-fg-secondary">Add this TXT record at your DNS provider, then select Verify. DNS changes can take a while to show up.</p>
                <div className="grid gap-3 sm:grid-cols-2">
                  <Copyable label="Name" value={d.recordName} />
                  <Copyable label="Value" value={d.recordValue} />
                </div>
              </>
            )}
          </div>
        ))}
        <form onSubmit={add} className="flex items-end gap-2">
          <Field label="Add a domain" htmlFor="sso-new-domain" className="flex-1">
            <Input id="sso-new-domain" data-testid="sso-domain-input" placeholder="example.com" value={domain} onChange={(e) => setDomain(e.target.value)} />
          </Field>
          <Button type="submit" disabled={!domain.trim()} loading={change.isPending && change.variables?.do === "add-domain"} data-testid="sso-domain-add">
            <Plus /> Add
          </Button>
        </form>
      </CardBody>
      <Dialog open={!!removing} onOpenChange={(o) => !o && setRemoving(null)}>
        <DialogContent
          size="sm"
          title={`Remove ${removing}?`}
          description="People on this domain can no longer use your organization's SSO, and those signed in with it are signed out."
          footer={
            <>
              <Button onClick={() => setRemoving(null)}>Cancel</Button>
              <Button
                variant="danger"
                loading={busy("remove-domain", removing ?? "")}
                data-testid="sso-domain-remove-confirm"
                onClick={() =>
                  removing &&
                  change.mutate(
                    { do: "remove-domain", domain: removing },
                    {
                      onSuccess: () => setRemoving(null),
                      onError: (err) => toast({ title: "Couldn't remove the domain", description: reason(err), tone: "danger" }),
                    },
                  )
                }
              >
                Remove domain
              </Button>
            </>
          }
        />
      </Dialog>
    </Card>
  );
};

const ProviderForm: React.FC<{ orgId: string; sso: OrgSSOConfig }> = ({ orgId, sso }) => {
  const change = useOrgSSOChange(orgId);
  const toast = useToast();
  const [form, setForm] = useState(sso);
  const [secret, setSecret] = useState("");
  // Changes to domains and SCIM reload the settings too, and must not undo edits here.
  const { domains: _d, scimEnabled: _s, ...saved } = sso;
  const savedKey = JSON.stringify(saved);
  useEffect(() => setForm(JSON.parse(savedKey) as OrgSSOConfig), [savedKey]);
  const set = (patch: Partial<OrgSSOConfig>) => setForm((f) => ({ ...f, ...patch }));
  const verified = sso.domains.some((d) => d.verified);
  // The server keeps a saved secret only for the client it was entered for.
  const sameClient = form.protocol === sso.protocol && (form.issuer ?? "").trim().replace(/\/+$/, "") === (sso.issuer ?? "") && (form.clientId ?? "") === (sso.clientId ?? "");
  const secretDropped = sso.clientSecretSet && !sameClient;

  const save = (e: React.FormEvent) => {
    e.preventDefault();
    const { enabled, protocol, issuer, clientId, samlMetadataUrl, samlMetadataXml, enforceSso, defaultRole, displayName, allowUnverifiedEmail } = form;
    change.mutate(
      {
        do: "save",
        config: { enabled, protocol, issuer, clientId, samlMetadataUrl, samlMetadataXml, enforceSso, defaultRole, displayName, allowUnverifiedEmail, clientSecret: secret || undefined },
      },
      {
        onSuccess: () => {
          setSecret("");
          toast({ title: "SSO settings saved", tone: "success" });
        },
        onError: (err) => toast({ title: "Couldn't save SSO settings", description: reason(err), tone: "danger" }),
      },
    );
  };

  return (
    <form onSubmit={save} data-testid="org-sso-form">
      <Card>
        <CardHeader
          title={title(<ShieldCheck />, "Single sign-on")}
          description="Let people in your organization sign in with its identity provider (Okta, Microsoft Entra ID, Google Workspace and others)."
          actions={sso.enabled ? <Badge tone="success" dot>Enabled</Badge> : <Badge tone="outline">Off</Badge>}
        />
        <CardBody className="flex flex-col gap-4">
          <SwitchRow
            id="sso-enabled"
            data-testid="org-sso-enabled"
            label="Enable SSO"
            description={verified ? "Turning it off or changing the identity provider signs out everyone who signed in with it." : "Nobody can sign in with it until you verify a domain."}
            checked={form.enabled}
            onCheckedChange={(v) => set({ enabled: v })}
          />
          <ProviderFields
            form={{ ...form, clientSecretSet: sso.clientSecretSet && sameClient }}
            secretHint={secretDropped ? "Enter the secret of the new client. The saved one is deleted when you save." : undefined}
            set={set}
            secret={secret}
            setSecret={setSecret}
            callback={sso.oidcRedirectUrl ?? ""}
            serviceProvider={sso.samlServiceProvider!}
          />
          {form.protocol === "oidc" && (
            <SwitchRow
              id="sso-unverified"
              label="Accept email addresses without a verification claim"
              description="Microsoft Entra ID doesn't say whether an address is verified. Turn this on only for a provider your organization manages."
              checked={!!form.allowUnverifiedEmail}
              onCheckedChange={(v) => set({ allowUnverifiedEmail: v })}
            />
          )}
          <Field label="Default role" htmlFor="sso-role" hint={`For people who sign in without an invitation. They join your organization's first workspace. ${ROLE_LABEL[form.defaultRole]}: ${ROLE_DESCRIPTION[form.defaultRole].toLowerCase()}.`}>
            <div className="max-w-xs">
              <Select id="sso-role" value={form.defaultRole} onChange={(e) => set({ defaultRole: e.target.value as Role })}>
                {ROLES.map((r) => (
                  <option key={r} value={r}>
                    {ROLE_LABEL[r]}
                  </option>
                ))}
              </Select>
            </div>
          </Field>
          <SwitchRow
            id="sso-enforce"
            data-testid="org-sso-enforce"
            label="Require SSO"
            description="People on your verified domains can open this organization only through its identity provider. Guests on other domains and API keys keep working. Sign in with SSO yourself once before you turn this on."
            checked={form.enforceSso}
            onCheckedChange={(v) => set({ enforceSso: v })}
          />
          {sso.enabled && verified && <Copyable label="Sign-in link" value={sso.signInUrl} />}
          <div>
            <Button type="submit" variant="primary" loading={change.isPending} data-testid="org-sso-save">
              Save SSO settings
            </Button>
          </div>
        </CardBody>
      </Card>
    </form>
  );
};

const ScimCard: React.FC<{ orgId: string; sso: OrgSSOConfig }> = ({ orgId, sso }) => {
  const create = useCreateOrgSCIMToken(orgId);
  const revoke = useRevokeOrgSCIMToken(orgId);
  const toast = useToast();
  const failed = (err: unknown) => toast({ title: "Couldn't change the SCIM token", description: reason(err), tone: "danger" });
  const [confirm, setConfirm] = useState<"replace" | "revoke" | null>(null);
  const mint = () => create.mutate(undefined, { onSuccess: () => setConfirm(null), onError: failed });
  return (
    <Card data-testid="sso-scim-card">
      <CardHeader
        title={title(<Users />, "SCIM provisioning")}
        description="Your identity provider can add and update people on your verified domains, and suspend them in every workspace of your organization."
        actions={sso.scimEnabled ? <Badge tone="success" dot>On</Badge> : <Badge tone="outline">Off</Badge>}
      />
      <CardBody className="flex flex-col gap-4">
        {create.data && (
          <div className="animate-reveal flex flex-col gap-3 rounded-sm border border-line-subtle bg-subtle p-3" data-testid="sso-scim-token">
            <p className="text-xs text-fg-secondary">Copy the token now. It isn't shown again.</p>
            <Copyable label="Base URL" value={create.data.baseUrl} />
            <Copyable label="Bearer token" value={create.data.token} />
          </div>
        )}
        <div className="flex gap-2">
          <Button type="button" loading={create.isPending} onClick={() => (sso.scimEnabled ? setConfirm("replace") : mint())} data-testid="sso-scim-create">
            {sso.scimEnabled ? "Replace token" : "Create token"}
          </Button>
          {sso.scimEnabled && (
            <Button type="button" variant="ghost" onClick={() => setConfirm("revoke")}>
              Turn off
            </Button>
          )}
        </div>
      </CardBody>
      <Dialog open={!!confirm} onOpenChange={(o) => !o && setConfirm(null)}>
        <DialogContent
          size="sm"
          title={confirm === "revoke" ? "Turn off SCIM?" : "Replace the SCIM token?"}
          description="The current token stops working right away."
          footer={
            <>
              <Button onClick={() => setConfirm(null)}>Cancel</Button>
              <Button
                variant="danger"
                loading={create.isPending || revoke.isPending}
                onClick={() =>
                  confirm === "replace"
                    ? mint()
                    : revoke.mutate(undefined, {
                        onSuccess: () => {
                          create.reset();
                          setConfirm(null);
                        },
                        onError: failed,
                      })
                }
              >
                {confirm === "revoke" ? "Turn off" : "Replace token"}
              </Button>
            </>
          }
        />
      </Dialog>
    </Card>
  );
};
