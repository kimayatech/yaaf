import { expect, test } from "@playwright/test";
import { createAgent, deleteAgent, getAgent, uniqueName } from "./studio-helpers";

test("someone fills a collection, tries a search and gives it to an agent", async ({ page, request }) => {
  const name = uniqueName("e2e-help");
  const agent = await createAgent(request, uniqueName("e2e-reader"));
  const account = uniqueName("e2e-acct");
  expect((await request.put(`/v1/accounts/${account}`, { data: { name: account } })).ok()).toBeTruthy();
  let collection = "";
  try {
    await page.goto("/");
    await page.getByTestId("nav-knowledge").click();
    await page.getByTestId("new-collection-btn").click();
    await page.getByLabel("Name").fill(name);
    await page.getByLabel("Description").fill("Shipping and returns");
    await page.getByTestId("save-collection-btn").click();
    await expect(page).toHaveURL(/\/knowledge\/kn_/);
    collection = page.url().split("/").pop()!;

    const addSource = async (source: string, limit?: string) => {
      await page.getByTestId("new-source-btn").click();
      const dialog = page.getByTestId("source-dialog");
      await dialog.getByLabel("Name").fill(source);
      if (limit) await dialog.getByLabel("Customer account").selectOption(limit);
      await page.getByTestId("save-source-btn").click();
      await expect(dialog).toBeHidden();
    };
    await addSource("Articles");
    const articles = page.getByRole("region", { name: "Articles", exact: true });
    await page.getByLabel("Files for Articles").setInputFiles([
      { name: "returns.md", mimeType: "text/markdown", buffer: Buffer.from("# Returns\n\n## Lamps\n\nA lamp can go back within 47 days.") },
      { name: "photo.md", mimeType: "text/markdown", buffer: Buffer.from([0xff, 0xd8, 0xff, 0x00]) },
    ]);
    await expect(page.locator("body")).toContainText("Couldn't upload photo.md");
    await expect(page.locator("body")).toContainText("yaaf can't use this file. Reason:");
    await expect(articles.getByTestId("document-row")).toHaveCount(1);
    await expect(articles).toContainText("1 document");

    // A PDF, which the server reads in a process of its own.
    const draw = "BT /F1 12 Tf 72 720 Td (A heron needs no plug.) Tj ET";
    const pdf = `%PDF-1.4
1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj
2 0 obj<</Type/Pages/Count 1/Kids[4 0 R]>>endobj
3 0 obj<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>endobj
4 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 612 792]/Resources<</Font<</F1 3 0 R>>>>/Contents 5 0 R>>endobj
5 0 obj<</Length ${draw.length}>>stream
${draw}
endstream endobj
trailer<</Root 1 0 R>>
%%EOF`;
    await page.getByLabel("Files for Articles").setInputFiles({ name: "herons.pdf", mimeType: "application/pdf", buffer: Buffer.from(pdf) });
    await expect(articles.getByTestId("document-row")).toHaveCount(2, { timeout: 30_000 });

    await addSource("Contract", account);
    const contract = page.getByRole("region", { name: "Contract", exact: true });
    await page.getByLabel("Files for Contract").setInputFiles({ name: "contract.md", mimeType: "text/markdown", buffer: Buffer.from("# Contract\n\nThis customer returns a lamp within 90 days.") });
    await expect(contract.getByTestId("document-row")).toHaveCount(1);

    // Documents from elsewhere: a page of this server, and a repository that isn't there.
    const origin = new URL(page.url()).origin;
    await page.getByTestId("new-source-btn").click();
    const dialog = page.getByTestId("source-dialog");
    await dialog.getByRole("radio", { name: "Web pages" }).click();
    await dialog.getByLabel("Name").fill("Status page");
    await expect(page.getByTestId("save-source-btn")).toBeDisabled();
    await dialog.getByLabel("Addresses").fill(`${origin}/healthz\n${origin}/v1/nothing-here`);
    await page.getByTestId("save-source-btn").click();
    const status = page.getByRole("region", { name: "Status page", exact: true });
    await status.getByRole("button", { name: /Status page/ }).first().click();
    await expect(status.getByTestId("document-row")).toHaveCount(1);
    await expect(status.getByTestId("source-skipped")).toContainText("1 page couldn't be read.");
    await expect(status.getByRole("button", { name: "Upload" })).toHaveCount(0);
    await page.getByTestId("new-source-btn").click();
    await dialog.getByRole("radio", { name: "Git repository" }).click();
    await dialog.getByLabel("Name").fill("Handbook");
    await dialog.getByLabel("Repository to read").fill(`${origin}/acme/handbook`);
    await dialog.getByLabel("Folder").fill("docs");
    await page.getByTestId("save-source-btn").click();
    const handbook = page.getByRole("region", { name: "Handbook", exact: true });
    await expect(handbook).toContainText("Can't be read");
    await handbook.getByRole("button", { name: /Handbook/ }).first().click();
    await expect(handbook.getByTestId("source-error")).toBeVisible();
    await handbook.getByRole("button", { name: "Refresh" }).click();
    await expect(handbook).toContainText("folder docs");

    // Only a user of the account finds what is limited to it.
    await page.getByLabel("Question").fill("lamp returns");
    await page.getByTestId("search-btn").click();
    await expect(page.getByTestId("search-hit")).toHaveCount(1);
    await expect(page.getByTestId("search-hit")).toContainText("47 days");
    await page.getByLabel("For a user of").selectOption(account);
    await page.getByTestId("search-btn").click();
    await expect(page.getByTestId("search-hit")).toHaveCount(2);
    await page.getByTestId("search-hit").filter({ hasText: "90 days" }).click();
    await expect(page.getByTestId("document-text")).toContainText("This customer returns a lamp");
    await page.keyboard.press("Escape");

    await page.goto(`/agents/${agent.id}`);
    const section = page.getByTestId("knowledge-section");
    await section.getByLabel("Add a collection").selectOption({ label: name });
    await expect(section.getByTestId("agent-collection")).toContainText(name);
    await page.getByTestId("draft-bar-publish").click();
    await page.getByTestId("publish-confirm").click();
    await expect.poll(async () => {
      const a = await getAgent(request, agent.id);
      return a.versions[String(a.latestVersion)].tools.builtIn.knowledge;
    }).toEqual([collection]);

    await page.goto(`/knowledge/${collection}`);
    await page.getByRole("button", { name: "Delete Contract" }).click();
    await page.getByTestId("confirm-delete").click();
    await expect(contract).toBeHidden();
    await page.getByRole("button", { name: "Delete collection" }).click();
    await page.getByTestId("confirm-delete").click();
    await expect(page).toHaveURL(/\/knowledge$/);
    await expect(page.getByTestId("collection-row").filter({ hasText: name })).toHaveCount(0);
  } finally {
    if (collection) await request.delete(`/v1/knowledge/${collection}`);
    await request.delete(`/v1/accounts/${account}`);
    await deleteAgent(request, agent.id);
  }
});
