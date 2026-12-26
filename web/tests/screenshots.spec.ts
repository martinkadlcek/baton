import { expect, test } from "@playwright/test";

// Regenerates the screenshots in docs/screenshots from the mock UI (neutral example data, no real
// project, host or person): `BATON_PW_PORT=7469 npm run screenshots`. Skipped in a normal `npm test`.
test.skip(!process.env.BATON_SCREENSHOTS, "set BATON_SCREENSHOTS=1 (npm run screenshots)");

const OUT = "../docs/screenshots";

const VIEWS: { route: string; file: string; ready: string; query?: string }[] = [
  { route: "network", file: "today", ready: "[data-testid=project-card]" },
  { route: "agents", file: "agents", ready: "main" },
  { route: "board", file: "board", ready: "main" },
  { route: "timeline", file: "timeline", ready: "main" },
  { route: "costs", file: "costs", ready: "main" },
  { route: "brain", file: "brain", ready: "main" },
  { route: "models", file: "models", ready: "main" },
  { route: "routines", file: "routines", ready: "main" },
  { route: "plugins", file: "plugins", ready: "main h2", query: "&role=server&session=1" },
  { route: "autopilot", file: "autopilot", ready: "main" },
];

for (const v of VIEWS) {
  test(`screenshot ${v.file}`, async ({ page }) => {
    await page.goto(`/?mock=1${v.query ?? ""}#/${v.route}`);
    await expect(page.locator(v.ready).first()).toBeVisible();
    await page.waitForLoadState("networkidle");
    await page.waitForTimeout(600);
    await page.screenshot({ path: `${OUT}/${v.file}.png`, animations: "disabled" });
  });
}

test.describe("phone", () => {
  test.use({ viewport: { width: 390, height: 844 }, deviceScaleFactor: 2, isMobile: true, hasTouch: true });
  for (const v of [{ route: "network", file: "mobile-today" }, { route: "board", file: "mobile-board" }, { route: "agents", file: "mobile-agents" }]) {
    test(`screenshot ${v.file}`, async ({ page }) => {
      await page.goto(`/?mock=1#/${v.route}`);
      await expect(page.locator("main").first()).toBeVisible();
      await page.waitForLoadState("networkidle");
      await page.waitForTimeout(600);
      await page.screenshot({ path: `${OUT}/${v.file}.png`, animations: "disabled" });
    });
  }
});
