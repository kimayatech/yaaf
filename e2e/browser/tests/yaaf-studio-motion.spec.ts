import { expect, test, type Page } from "@playwright/test";

// Studio's opening and closing animations: that they run, that they never get in the way of the
// next click or keypress, and that "reduce motion" turns them off.

/** Records the name of every CSS animation and the type of every page transition from now on. */
async function recordMotion(page: Page) {
  await page.addInitScript(() => {
    const w = window as unknown as { motion: string[] };
    w.motion = [];
    window.addEventListener("animationstart", (e) => w.motion.push(e.animationName), true);
    const start = document.startViewTransition?.bind(document);
    if (start) {
      document.startViewTransition = ((arg: { types?: string[] }) => {
        w.motion.push(...(arg.types ?? ["untyped"]));
        return start(arg as never);
      }) as typeof document.startViewTransition;
    }
  });
}
/** Makes closing animations last long enough to act during one. */
const slowClosing = (page: Page) => page.addStyleTag({ content: ":root { --yaaf-duration-fast: 1500ms !important; }" });

const motion = (page: Page) => page.evaluate(() => (window as unknown as { motion: string[] }).motion);

async function openAndLeaveWizard(page: Page) {
  await page.goto("/agents");
  await page.getByRole("button", { name: "New agent" }).first().click();
  await page.getByTestId("wizard-next").click();
  await expect(page.getByTestId("new-agent-name")).toBeFocused();
  await page.getByTestId("new-agent-name").fill("motion-check");
  await page.getByTestId("wizard-close").click();
  await page.getByTestId("wizard-discard").click();
  await expect(page.getByTestId("new-agent-wizard")).toHaveCount(0);
  await expect(page).toHaveURL(/\/agents$/);
}

test("motion: wizards and dialogs animate in and out", async ({ page }) => {
  await recordMotion(page);
  await openAndLeaveWizard(page);
  await page.keyboard.press("?");
  await expect(page.getByRole("dialog")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("dialog")).toHaveCount(0);
  const seen = await motion(page);
  for (const name of ["yaaf-wizard-in", "yaaf-step-next", "yaaf-expand", "wizard-close", "yaaf-pop-in", "yaaf-pop-out"]) {
    expect(seen).toContain(name);
  }
});

test("motion: nothing animates when the person asked for reduced motion", async ({ page }) => {
  await page.emulateMedia({ reducedMotion: "reduce" });
  await recordMotion(page);
  await openAndLeaveWizard(page);
  await page.keyboard.press("?");
  await expect(page.getByRole("dialog")).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(page.getByRole("dialog")).toHaveCount(0);
  expect((await motion(page)).filter((name) => name !== "spin")).toEqual([]);
});

test("motion: a page takes clicks and typing right after navigating to it", async ({ page }) => {
  await page.goto("/runs");
  const nav = page.getByRole("navigation", { name: "Main navigation" });
  for (const wait of [80, 160, 240]) {
    await nav.getByRole("link", { name: "Agents" }).click();
    await page.waitForTimeout(wait);
    // Raw mouse events: locator.click() would wait for the page to become clickable.
    const box = (await nav.getByRole("link", { name: "Audit log" }).boundingBox())!;
    await page.mouse.click(box.x + 20, box.y + 10);
    await expect(page).toHaveURL(/\/audit/);
  }
});

test("motion: a menu item can't be chosen twice while the menu is closing", async ({ page }) => {
  let archives = 0;
  await page.route(/\/v1\/agents\/[^/]+\/archive$/, async (route) => {
    archives++;
    await route.abort();
  });
  await page.goto("/agents");
  await slowClosing(page);
  await page.locator("main tbody tr").first().getByRole("button", { name: /actions/i }).click();
  await page.getByRole("menuitem", { name: "Archive" }).focus();
  await page.keyboard.press("Enter");
  await expect(page.locator("[role=menu][data-state=closed]")).toBeVisible();
  // Focus goes back to the button that opened the menu, so this may open it again, nothing more.
  await page.keyboard.press("Enter");
  await page.waitForTimeout(300);
  expect(archives).toBe(1);
});

test("motion: a closing menu leaves focus where the person put it", async ({ page }) => {
  await page.goto("/agents");
  await slowClosing(page);
  const search = page.getByPlaceholder("Search by name, model or id");
  await page.getByTestId("user-menu").click();
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("user-menu")).toBeFocused();
  await search.click();
  await expect(page.getByRole("menu")).toHaveCount(0);
  await expect(search).toBeFocused();
});

test("motion: a menu or dialog reopened while it is still closing stays open", async ({ page }) => {
  await page.goto("/developers?tab=webhooks");
  await slowClosing(page);
  for (const [trigger, role] of [
    ["user-menu", "menu"],
    ["create-webhook-btn", "dialog"],
  ] as const) {
    const box = (await page.getByTestId(trigger).boundingBox())!;
    const click = () => page.mouse.click(box.x + 10, box.y + 10);
    await click();
    await expect(page.getByRole(role)).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(page.locator(`[role=${role}][data-state=closed]`)).toBeVisible();
    await click();
    // Longer than the slowed-down closing animation.
    await page.waitForTimeout(2000);
    await expect(page.locator(`[role=${role}][data-state=open]`)).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(page.getByRole(role)).toHaveCount(0);
  }
});

test("motion: a confirmation can't be sent twice while its dialog is closing", async ({ page, request }) => {
  const url = "https://hooks.example.com/motion-check";
  expect((await request.post("/v1/webhooks", { data: { url, events: ["run.completed"] } })).ok()).toBeTruthy();
  let deletes = 0;
  page.on("request", (r) => r.method() === "DELETE" && deletes++);
  await page.goto("/developers?tab=webhooks");
  await slowClosing(page);
  const row = page.getByTestId("webhook-row").filter({ hasText: url });
  await row.getByRole("button", { name: "Delete" }).click();
  await page.getByRole("dialog").getByRole("button", { name: /Delete/ }).focus();
  await page.keyboard.press("Enter");
  await expect(page.locator("[role=dialog][data-state=closed]")).toBeVisible();
  await page.keyboard.press("Enter");
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(row).toHaveCount(0);
  expect(deletes).toBe(1);
});
