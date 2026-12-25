import { expect, test, type Locator, type Page } from "@playwright/test";

// (f) Keyboard users can see where focus is: table rows and inputs show a focus indicator.

/** Presses Tab until `target` has focus (at most `max` times). */
async function tabTo(page: Page, target: Locator, max = 60) {
  for (let i = 0; i < max; i++) {
    if (await target.evaluate((el) => el === document.activeElement).catch(() => false)) return;
    await page.keyboard.press("Tab");
  }
  throw new Error("element never received keyboard focus");
}

/** True when the focused element (or, for a table row, its cells) draws an outline or focus ring (box-shadow). */
async function hasVisibleFocus(target: Locator) {
  return target.evaluate((el) => {
    const drawsRing = (node: Element) => {
      const cs = getComputedStyle(node);
      const outline = cs.outlineStyle !== "none" && parseFloat(cs.outlineWidth) > 0;
      const ring = cs.boxShadow !== "none" && cs.boxShadow !== "";
      return outline || ring;
    };
    if (drawsRing(el)) return true;
    if (el.tagName === "TR") {
      const cells = Array.from(el.children).filter((c) => c.tagName === "TD" || c.tagName === "TH");
      return cells.length > 0 && cells.every(drawsRing);
    }
    return false;
  });
}

test("table rows and inputs show visible keyboard focus", async ({ page }) => {
  await page.goto("/agents");
  const search = page.getByTestId("agents-search");
  await expect(search).toBeVisible();
  const firstRow = page.getByTestId("agent-row").first();
  await expect(firstRow).toBeVisible();

  // Input: reached with Tab, shows a focus ring.
  await page.locator("body").click({ position: { x: 5, y: 5 } });
  await tabTo(page, search);
  await expect(search).toBeFocused();
  expect(await hasVisibleFocus(search)).toBe(true);

  // Table row: reached with Tab, shows an outline, and Enter opens it.
  await tabTo(page, firstRow);
  await expect(firstRow).toBeFocused();
  expect(await hasVisibleFocus(firstRow)).toBe(true);
  await page.keyboard.press("Enter");
  await expect(page).toHaveURL(/\/agents\/[^/]+\/build$/);
});

test("runs table rows show visible keyboard focus", async ({ page }) => {
  await page.goto("/runs");
  await expect(page.getByRole("table", { name: "Runs" })).toBeVisible();
  await page.waitForLoadState("networkidle", { timeout: 5_000 }).catch(() => undefined);
  const row = page.getByTestId("run-row").first();
  // The suite's main test creates runs; skip cleanly if this file runs on an empty server.
  test.skip((await page.getByTestId("run-row").count()) === 0, "no runs on this server yet");
  await page.locator("body").click({ position: { x: 5, y: 5 } });
  await tabTo(page, row, 80);
  expect(await hasVisibleFocus(row)).toBe(true);
});
