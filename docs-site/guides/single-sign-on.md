# Single sign-on for an organization

An organization can sign its people in to Studio with its own identity provider, such as Okta, Microsoft Entra ID or Google Workspace, over OpenID Connect or SAML 2.0. SCIM can add its people and suspend them.

Admins of the organization's first workspace set this up in **Settings → Authentication**. If you run your own control plane and use only its home workspace, the same tab holds the sign-in settings of the whole server. See [Self-hosting](../../docs/self-hosting.md).

## Set up sign-in

1. Under **Email domains**, add your company's domain. Studio shows a DNS TXT record named `_yaaf-verify.<your domain>`.
2. Create the record at your DNS provider, then select **Verify**. Only one organization can verify a domain.
3. Register yaaf in your identity provider with the values under **Single sign-on**: the redirect URI for OpenID Connect, or the entity ID and ACS URL for SAML.
4. Enter the issuer URL, client ID and client secret, or the SAML metadata. Turn on **Enable SSO** and save.
5. Sign out, choose **Use your company's single sign-on** on the sign-in page and enter your work email.

The **Sign-in link** in the settings goes straight to your identity provider.

People on a verified domain who have no invitation join the organization's first workspace with the default role. You can change their role under **Members & roles**.

Microsoft Entra ID doesn't say whether an email address is verified, so yaaf refuses its OpenID Connect sign-ins until you turn on **Accept email addresses without a verification claim**.

## Require it

With **Require SSO** on, people on your verified domains can open the organization only after signing in through its identity provider. Sign in that way yourself first; yaaf won't let you turn it on otherwise. Guests on other domains sign in as before, and API keys keep working.

A session that started with your identity provider opens only your organization. It ends when you turn SSO off or remove the person's domain.

You can't turn off or change the identity provider while SSO is required. Turn off **Require SSO** first.

## Provision people with SCIM

Under **SCIM provisioning**, select **Create token** and copy the base URL and the token into your identity provider. The token is shown once.

SCIM can manage only people on your verified domains. When your identity provider deactivates someone, they're suspended in every workspace of the organization.
