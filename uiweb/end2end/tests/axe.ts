import { test, expect } from "@playwright/test";
import AxeBuilder from "@axe-core/playwright";

// scan opens path and fails on any axe violation of WCAG 2 A/AA or best
// practice, naming the node (and the colours, for a contrast failure).
export const scan = async (page: import("@playwright/test").Page, path: string) => {
  await page.goto(path);
  await page.waitForLoadState("domcontentloaded");
  const results = await new AxeBuilder({ page })
    .withTags(["wcag2a", "wcag2aa", "best-practice"])
    .analyze();
  if (results.violations.length) {
    throw new Error(results.violations.map((violation) =>
      `${violation.id}: ${violation.nodes.map((node) => {
        const data = node.any[0]?.data as { fgColor?: string; bgColor?: string; contrastRatio?: number } | undefined;
        return data?.fgColor ? `${node.html} [${data.fgColor} on ${data.bgColor}, ${data.contrastRatio}]` : node.html;
      }).join(" | ")}`
    ).join("\n"));
  }
};

// themeScans scans the main pages in one theme. The page scans of
// accessibility.spec.ts run in the default dark theme, and contrast depends on
// the palette. Each theme has its own spec file, so the UI groups of
// scripts/test-ui.sh can share them out and finish together.
export const themeScans = (theme: "light" | "cream") => {
  test.describe(`accessibilità con il tema ${theme}`, () => {
    for (const path of ["/", "/?view=downloads", "/?view=series", "/?view=movies", "/?view=search", "/?view=archive",
      "/?view=settings&tab=scores", "/?view=maintenance", "/?view=health", "/?view=logs", "/?view=ed2k", "/?view=list-import"]) {
      test(`nessuna violazione axe su ${path} con il tema ${theme}`, async ({ page }) => {
        await page.addInitScript((value) => localStorage.setItem("gextto_theme", value), theme);
        await scan(page, path);
        expect(await page.evaluate(() => document.documentElement.getAttribute("data-theme"))).toBe(theme);
      });
    }
  });
};
