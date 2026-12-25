import { expect, test, type Page } from "@playwright/test";

// (d) Main pages fit common laptop viewports without horizontal scrolling or clipped content.
const PAGES = [
  "/",
  "/agents",
  "/agents?view=grid",
  "/agents/agt_ops_copilot/build",
  "/agents/agt_ops_copilot/test",
  "/agents/agt_ops_copilot/versions",
  "/agents/agt_ops_copilot/deploy",
  "/agents/agt_ops_copilot/settings",
  "/threads",
  "/runs",
  "/usage",
  "/audit",
  "/channels",
  "/fleet",
  "/environments",
  "/members",
  "/integrations",
  "/settings",
];

const VIEWPORTS = [
  { width: 1280, height: 800 },
  { width: 1024, height: 768 },
];

/** Widths that overflow: the document itself, and the main content area (overflow there is clipped). */
async function overflow(page: Page) {
  return page.evaluate(() => {
    const doc = document.documentElement;
    const main = document.getElementById("main");
    return {
      document: doc.scrollWidth - doc.clientWidth,
      main: main ? main.scrollWidth - main.clientWidth : 0,
    };
  });
}

for (const vp of VIEWPORTS) {
  test(`no horizontal overflow at ${vp.width}x${vp.height}`, async ({ page }) => {
    test.setTimeout(120_000);
    await page.setViewportSize(vp);
    for (const path of PAGES) {
      await page.goto(path);
      await expect(page.getByTestId("shell-header")).toBeVisible();
      await expect(page.locator("main")).not.toBeEmpty();
      // Let lazy chunks, tables and charts settle.
      await page.waitForLoadState("networkidle", { timeout: 5_000 }).catch(() => undefined);
      const o = await overflow(page);
      expect.soft(o.document, `${path}: page scrolls horizontally by ${o.document}px`).toBeLessThanOrEqual(1);
      expect.soft(o.main, `${path}: content is ${o.main}px wider than the main area`).toBeLessThanOrEqual(1);
    }
  });
}
