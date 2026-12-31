import { expect, test } from "@playwright/test";

// A link must not be able to point somebody's Studio at a stranger's server.
for (const api of ["https://elsewhere.example", "javascript:alert(1)//"]) {
  test(`Studio ignores ?api=${api}`, async ({ page }) => {
    const elsewhere: string[] = [];
    await page.route("https://elsewhere.example/**", (route) => {
      elsewhere.push(route.request().url());
      return route.abort();
    });
    await page.goto(`/?api=${encodeURIComponent(api)}`);
    await expect(page.getByTestId("environment-indicator").first()).toHaveAttribute("aria-label", /Connected to http:\/\/127\.0\.0\.1:18080/);
    expect(elsewhere).toEqual([]);
  });
}
