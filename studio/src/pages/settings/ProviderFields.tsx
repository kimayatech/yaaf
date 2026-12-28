import React from "react";
import type { SSOConfig } from "@yaaf-ai/react";
import { CopyButton, Field, Input, Select, Textarea } from "../../ui";

type Provider = Pick<SSOConfig, "protocol" | "displayName" | "issuer" | "clientId" | "clientSecretSet" | "samlMetadataUrl" | "samlMetadataXml">;

/** The identity provider's settings, and what to register there. */
export const ProviderFields: React.FC<{
  form: Provider;
  set: (patch: Partial<Provider>) => void;
  secret: string;
  setSecret: (v: string) => void;
  callback: string;
  /** Whether the sign-in page shows a button for this provider. */
  showLabel?: boolean;
  /** Replaces the hint under the client secret. */
  secretHint?: string;
  serviceProvider: { entityId: string; acsUrl: string; metadataUrl: string };
}> = ({ form, set, secret, setSecret, callback, serviceProvider, showLabel, secretHint }) => (
  <>
    <div className="grid gap-4 md:grid-cols-2">
      <Field label="Protocol" htmlFor="sso-protocol">
        <Select id="sso-protocol" value={form.protocol} onChange={(e) => set({ protocol: e.target.value as "oidc" | "saml" })}>
          <option value="oidc">OpenID Connect</option>
          <option value="saml">SAML 2.0</option>
        </Select>
      </Field>
      {showLabel && (
        <Field label="Button label" htmlFor="sso-display" hint='Shown as "Continue with …" on the sign-in page.'>
          <Input id="sso-display" placeholder="Okta" value={form.displayName ?? ""} onChange={(e) => set({ displayName: e.target.value })} />
        </Field>
      )}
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
            <Input id="sso-sp-entity" className="font-mono" value={serviceProvider.entityId} readOnly />
            <CopyButton value={serviceProvider.entityId} label="Copy entity ID" />
          </div>
        </Field>
        <Field label="ACS URL (reply URL)" htmlFor="sso-sp-acs">
          <div className="flex items-center gap-2">
            <Input id="sso-sp-acs" className="font-mono" value={serviceProvider.acsUrl} readOnly />
            <CopyButton value={serviceProvider.acsUrl} label="Copy ACS URL" />
          </div>
        </Field>
        <p className="text-[13px] text-fg-muted md:col-span-2">
          Your identity provider can also import{" "}
          <a className="text-accent underline-offset-2 hover:underline" href={`${serviceProvider.metadataUrl}?download=1`}>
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
        <Field label="Client secret" htmlFor="sso-secret" hint={secretHint ?? (form.clientSecretSet ? "A secret is saved. Leave empty to keep it." : "Write-only.")}>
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
  </>
);
