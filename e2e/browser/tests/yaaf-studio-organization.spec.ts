import { expect, test, type Page } from "@playwright/test";

/** Shows Studio to a customer organization's admin. Returns what the organization's record holds. */
async function asCustomer(page: Page, organization: Record<string, unknown>, accountPage = "", isOperator = false) {
  const org: Record<string, unknown> = organization;
  await page.route(
    (u) => u.pathname === "/v1/me",
    async (route) => {
      const me = await (await route.fetch()).json();
      await route.fulfill({
        json: { ...me, authMethod: "session", email: "alice@acme.test", orgId: "org_acme", isOperator, isOrgAdmin: true, accountPage, organization: org },
      });
    },
  );
  await page.route("**/v1/organizations/org_acme", (route) => {
    Object.assign(org, route.request().postDataJSON(), { namePending: false });
    return route.fulfill({ json: org });
  });
  return org;
}

// Studio may still be loading when a test ends, and its answers come from handlers above.
test.afterEach(({ page }) => page.unrouteAll({ behavior: "ignoreErrors" }));

test("a new organization is named once, on the page the person asked for", async ({ page }) => {
  const org = await asCustomer(page, { name: "Alice Smith", namePending: true });
  await page.goto("/settings");
  await expect(page.getByTestId("org-name-sign-out")).toBeVisible();
  await expect(page.getByTestId("org-name-input")).toHaveValue("Acme");
  await page.getByTestId("org-name-input").fill("Acme Robotics");
  await page.getByTestId("org-name-save").click();
  await expect(page.getByTestId("name-organization")).toHaveCount(0);
  await expect(page.getByTestId("workspace-switcher")).toContainText("Acme Robotics");
  await expect(page).toHaveURL(/\/settings/);

  await page.getByTestId("organization-name-input").fill("Acme Inc");
  await page.getByTestId("organization-name-save").click();
  await expect(page.getByTestId("workspace-switcher")).toContainText("Acme Inc");
  expect(org.name).toBe("Acme Inc");

  // The organization has its name, so the first steps don't ask for one.
  await page.goto("/");
  await expect(page.getByTestId("nav-home")).toBeVisible();
  await expect(page.getByTestId("setup-step-org")).toHaveCount(0);
});

test("operators aren't asked to name a customer's organization", async ({ page }) => {
  await asCustomer(page, { name: "Alice Smith", namePending: true }, "", true);
  await page.goto("/");
  await expect(page.getByTestId("workspace-switcher")).toContainText("Alice Smith");
});

test("the account page opens from the sidebar, a link and a limit", async ({ page }) => {
  const until = new Date(Date.now() + 11.5 * 86_400_000).toISOString();
  await asCustomer(page, { name: "Acme", namePending: false, account: { status: "Active", until } }, "My account");
  await page.route("**/v1/organizations/org_acme/account-token", (route) =>
    route.fulfill({ json: { url: "http://127.0.0.1:18080/account-page-spec", token: "tok" } }),
  );
  const posted: (string | null)[] = [];
  await page.route("**/account-page-spec", (route) => {
    posted.push(route.request().postData());
    return route.fulfill({ contentType: "text/html", body: "<h1>Operator page</h1>" });
  });

  await page.goto("/");
  await expect(page.getByTestId("nav-account")).toHaveText("My accountActive · 12 days left");
  await page.getByTestId("nav-account").click();
  await expect(page.getByRole("heading", { name: "Operator page" })).toBeVisible();

  await page.goto("/account?next=settings");
  await expect(page.getByRole("heading", { name: "Operator page" })).toBeVisible();
  expect(posted).toEqual(["token=tok", "token=tok&next=settings"]);
  // Back leads to Studio, which must not send the person straight out again.
  await page.goBack();
  await expect(page.getByTestId("nav-home")).toBeVisible();
  expect(posted).toHaveLength(2);

  await page.route("**/v1/members", (route) =>
    route.request().method() === "POST"
      ? route.fulfill({ status: 409, json: { error: "the organization has as many members as it may have (1)", code: "organization_limit" } })
      : route.fallback(),
  );
  await page.goto("/members");
  await page.getByTestId("invite-member-btn").click();
  await page.getByTestId("invite-email").fill("bob@acme.test");
  await page.getByTestId("invite-confirm").click();
  await expect(page.getByTestId("limit-notice")).toContainText("The organization has as many members as it may have (1).");
});

test("/account explains itself to people without an account page", async ({ page }) => {
  await page.goto("/account?next=settings");
  await expect(page.getByText("There's no account page for you here")).toBeVisible();
});

test("someone invited joins at their first sign-in, or starts their own", async ({ page }) => {
  const invitation = { id: "mem_1", workspaceId: "ws_1", workspaceName: "Default workspace", orgName: "Acme", role: "developer", invitedBy: "alice@acme.test", createdAt: new Date().toISOString() };
  const answers: unknown[] = [];
  await page.route("**/v1/auth/join", (route) => {
    if (route.request().method() === "GET") return route.fulfill({ json: { email: "bob@acme.test", invitations: [invitation] } });
    answers.push(route.request().postDataJSON());
    return route.fulfill({ json: { returnTo: "/agents" } });
  });
  await page.goto("/join");
  await expect(page.getByRole("heading", { name: "Join Acme" })).toBeVisible();
  await expect(page.getByTestId("join-mem_1")).toContainText("alice@acme.test invited you to Default workspace as Developer");
  await page.getByTestId("join-mem_1").getByRole("button", { name: "Join" }).click();
  await expect(page).toHaveURL(/\/agents$/);
  await page.goto("/join");
  await page.getByTestId("join-own").click();
  await expect(page).toHaveURL(/\/agents$/);
  expect(answers).toEqual([{ invitationId: "mem_1" }, { invitationId: "" }]);
});

test("a choice that took too long leads back to sign-in", async ({ page }) => {
  await page.goto("/join");
  await expect(page.getByRole("link", { name: "Go to sign-in" })).toBeVisible();
});
