import { expect, test, type Page } from "@playwright/test";

test("a workspace connects and disconnects its own Slack app", async ({ page, request }) => {
  const ws = "channels-spec";
  const headers = { "X-Yaaf-Workspace": ws };
  expect((await request.post("/v1/workspaces", { data: { id: ws, name: "Channels spec" } })).ok()).toBeTruthy();
  const agent = await request.post("/v1/agents", {
    headers,
    data: { metadata: { name: "channels-bot" }, instructions: { system: "Hi" }, runtime: { harness: "claude-agent-sdk", model: "claude-sonnet-4-6" } },
  });
  expect(agent.ok()).toBeTruthy();
  const agentId = (await agent.json()).id as string;
  try {
    await page.goto("/channels");
    await page.getByTestId("workspace-switcher").click();
    await page.getByTestId(`workspace-option-${ws}`).click();
    await expect(page.getByTestId("workspace-switcher")).toContainText("Channels spec");

    // Requests to a workspace's Teams bot are always verified, so there is no switch.
    await page.goto("/channels/teams/setup");
    await page.getByTestId("wizard-next").click();
    await expect(page.getByTestId("channel-wizard")).toContainText(`/v1/channels/teams/${ws}/messages`);
    await page.getByTestId("wizard-next").click();
    await expect(page.getByTestId("teams-tenant-input")).toBeVisible();
    await expect(page.locator("#teams-rs256")).toHaveCount(0);
    await page.locator("#teams-app").fill("app-id");
    await expect(page.getByTestId("wizard-next")).toBeDisabled();

    await page.goto("/channels/slack/setup");
    await page.getByTestId("wizard-next").click();
    await expect(page.getByTestId("channel-wizard")).toContainText(`/v1/channels/slack/${ws}/events`);
    await expect(page.getByTestId("channel-wizard")).toContainText(`/v1/channels/slack/${ws}/interactions`);
    await page.getByTestId("wizard-next").click();
    await page.locator("#slack-secret").fill("spec-signing-secret");
    await page.locator("#slack-token").fill("xoxb-spec");
    await page.getByTestId("wizard-next").click();
    await page.getByTestId("channel-save").click();
    await expect(page.getByTestId("channel-slack")).toContainText("Connected");

    await page.getByTestId("disconnect-slack").click();
    await page.getByTestId("confirm-disconnect").click();
    await expect(page.getByTestId("channel-slack")).toContainText("Not set up");
  } finally {
    expect((await request.delete(`/v1/agents/${agentId}`, { headers })).ok()).toBeTruthy();
    expect((await request.delete(`/v1/workspaces/${ws}`)).ok()).toBeTruthy();
  }
});

/** Shows Studio as an admin of a customer organization sees it, with its single sign-on kept in memory. */
async function asOrgAdmin(page: Page, isOrgAdmin = true) {
  const sso = {
    enabled: false,
    protocol: "oidc",
    issuer: "",
    clientId: "",
    clientSecretSet: false,
    enforceSso: false,
    defaultRole: "viewer",
    scimEnabled: false,
    domains: [] as { domain: string; verified: boolean; recordName: string; recordValue: string }[],
    signInUrl: "https://yaaf.test/v1/auth/sso/org/org_acme/start",
    oidcRedirectUrl: "https://yaaf.test/v1/auth/sso/org/org_acme/callback",
    samlServiceProvider: { entityId: "e", acsUrl: "a", metadataUrl: "m" },
  };
  const saved: Record<string, unknown>[] = [];
  await page.route(
    (u) => u.pathname === "/v1/me",
    async (route) => {
      const me = await (await route.fetch()).json();
      await route.fulfill({ json: { ...me, authMethod: "session", email: "alice@acme.test", orgId: "org_acme", isOperator: false, isOrgAdmin } });
    },
  );
  await page.route("**/v1/organizations/org_acme/sso**", async (route) => {
    const path = new URL(route.request().url()).pathname.split("/sso")[1];
    const body = route.request().postDataJSON() as Record<string, unknown> | null;
    if (path === "/scim-token") {
      sso.scimEnabled = true;
      return route.fulfill({ json: { token: "yaaf_scim_spec", baseUrl: "https://yaaf.test/scim/v2" } });
    }
    if (path === "/domains") {
      sso.domains.push({ domain: String(body!.domain), verified: false, recordName: `_yaaf-verify.${body!.domain}`, recordValue: "yaaf-verify=abc" });
    } else if (path.endsWith("/verify")) {
      sso.domains[0].verified = true;
    } else if (route.request().method() === "PUT") {
      saved.push(body!);
      const { clientSecret, ...rest } = body!;
      Object.assign(sso, rest, clientSecret ? { clientSecretSet: true } : {});
    }
    return route.fulfill({ json: sso });
  });
  return saved;
}

test("an organization admin verifies a domain and sets up single sign-on", async ({ page }) => {
  const saved = await asOrgAdmin(page);
  await page.goto("/settings?tab=auth");

  await page.getByTestId("sso-domain-input").fill("acme.test");
  await page.getByTestId("sso-domain-add").click();
  await expect(page.getByTestId("sso-domain")).toContainText("_yaaf-verify.acme.test");

  // Verifying a domain reloads the settings and keeps what was typed.
  await page.getByTestId("sso-issuer").fill("https://idp.acme.test");
  await page.getByTestId("sso-client-id").fill("yaaf");
  await page.getByTestId("sso-domain-verify").click();
  await expect(page.getByTestId("sso-domain")).toContainText("Verified");
  await expect(page.getByTestId("sso-issuer")).toHaveValue("https://idp.acme.test");

  await page.locator("#sso-enabled").click();
  await page.getByTestId("org-sso-save").click();
  await expect(page.getByText("https://yaaf.test/v1/auth/sso/org/org_acme/start")).toBeVisible();
  expect(saved).toHaveLength(1);
  expect(saved[0]).toMatchObject({ enabled: true, issuer: "https://idp.acme.test", clientId: "yaaf", enforceSso: false });
  expect(saved[0]).not.toHaveProperty("domains");

  // A saved secret isn't kept for another client.
  await page.locator("#sso-secret").fill("shh");
  await page.getByTestId("org-sso-save").click();
  await expect(page.getByText("A secret is saved. Leave empty to keep it.")).toBeVisible();
  await page.getByTestId("sso-client-id").fill("another");
  await expect(page.getByText("Enter the secret of the new client.")).toBeVisible();

  await page.getByTestId("sso-scim-create").click();
  await expect(page.getByTestId("sso-scim-token")).toContainText("yaaf_scim_spec");
});

test("people who don't run the organization don't see its authentication settings", async ({ page }) => {
  await asOrgAdmin(page, false);
  await page.goto("/settings?tab=auth");
  await expect(page.getByRole("heading", { name: "Settings", exact: true })).toBeVisible();
  await expect(page.getByTestId("settings-tab-auth")).toHaveCount(0);
  await expect(page.getByTestId("org-sso-form")).toHaveCount(0);
});

test("the sign-in page finds a company's identity provider by email", async ({ page }) => {
  await page.route(
    (u) => u.pathname === "/v1/me",
    (route) => route.fulfill({ status: 401, json: { error: "sign in", sso: { enabled: true, enforceSso: true, orgSso: true } } }),
  );
  let started = "";
  await page.route("**/v1/auth/sso/start**", (route) => {
    started = route.request().url();
    return route.fulfill({ contentType: "text/html", body: "identity provider" });
  });
  await page.goto("/signin");
  await page.getByTestId("company-sso-btn").click();
  await page.getByTestId("company-sso-email").fill("alice+spec@acme.test");
  await page.getByTestId("company-sso-continue").click();
  await expect(page.getByText("identity provider")).toBeVisible();
  expect(new URL(started).searchParams.get("email")).toBe("alice+spec@acme.test");
});

test("the sign-in page links the terms and privacy policy only when they are set", async ({ page }) => {
  await page.route(
    (u) => u.pathname === "/v1/me",
    (route) => route.fulfill({ status: 401, json: { error: "sign in", sso: { enabled: true, displayName: "Google", openSignup: true } } }),
  );
  await page.goto("/signin");
  await expect(page.getByTestId("sso-signin-btn")).toBeVisible();
  await expect(page.getByRole("img", { name: "yaaf" })).toBeVisible();
  await expect(page.getByTestId("signin-legal")).toHaveCount(0);

  await page.route("**/studio-config.json", (route) =>
    route.fulfill({ json: { termsUrl: "https://example.com/terms", privacyUrl: "https://example.com/privacy" } }),
  );
  await page.reload();
  await expect(page.getByRole("link", { name: "Terms of service" })).toHaveAttribute("href", "https://example.com/terms");
  await expect(page.getByRole("link", { name: "Privacy policy" })).toHaveAttribute("href", "https://example.com/privacy");
});

test("someone who is signed in stays so when a sign-in link is refused", async ({ page }) => {
  await page.goto("/signin?error=You%27re%20signed%20in%20as%20alice");
  await expect(page.getByTestId("signin-stayed")).toContainText("You're signed in as alice");
  await page.getByRole("button", { name: "Back to Studio" }).click();
  await expect(page.getByTestId("workspace-switcher")).toBeVisible();
});
