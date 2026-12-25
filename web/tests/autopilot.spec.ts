import { expect, test, type Page } from "@playwright/test";

// T-43: authority to run work on the server, given in advance from a passkey session.
// (1) Projects view: bulk "Allow agents" / "Hold agents" for server projects.
// (2) Telegram card: "Tasks from Telegram may start on their own".
// The mock's `nopasskey=1` plays a session that did not sign in with a passkey.

const PROJECTS = "/?mock=1&role=server&session=1#/projects";
const PROJECTS_NO_PASSKEY = "/?mock=1&role=server&session=1&nopasskey=1#/projects";
const SETTINGS = "/?mock=1&role=server&session=1&fresh=1#/settings";
const SETTINGS_NO_PASSKEY = "/?mock=1&role=server&session=1&fresh=1&nopasskey=1#/settings";
const TG_TOKEN = "123456789:AAAbbbCCCdddEEEfffGGGhhhIIIjjjKKKlll";

const rowOf = (page: Page, project: string) => page.getByTestId("project-row").filter({ has: page.getByLabel(`Select ${project}`) });
const state = (page: Page, project: string) => rowOf(page, project).getByTestId("agents-state");

test("the Projects list shows whether each server project's agents are held", async ({ page }) => {
  await page.goto(PROJECTS);
  await expect(state(page, "knowledge-base")).toHaveText("Agents held");
  await expect(state(page, "baton")).toHaveText("Agents allowed");
  await expect(state(page, "side-projects/timetable")).toHaveText("Agents held");
  // a project that lives on the Mac has no agents control from here
  await expect(page.getByTestId("project-row").filter({ hasText: "order-tracker" }).getByTestId("agents-state")).toHaveCount(0);
});

test("bulk Allow agents: one confirmation names every project, each gets a result, rows update", async ({ page }) => {
  await page.goto(PROJECTS);
  await page.getByLabel("Select knowledge-base").check();
  await page.getByLabel("Select side-projects/timetable").check();
  await page.getByLabel("Select tools/baton-kit").check();
  const bar = page.getByTestId("bulk-bar");
  await expect(bar).toContainText("3 selected");
  await expect(bar.getByRole("button", { name: "Hold agents for", exact: false })).toHaveCount(0);
  await bar.getByRole("button", { name: "Allow agents for 3 projects" }).click();
  const dlg = page.getByRole("dialog", { name: "Allow agents to start work on their own in 3 projects?" });
  await expect(dlg).toContainText("passkey");
  await expect(dlg).toContainText("never for #security or #prod");
  const names = dlg.getByTestId("bulk-names");
  for (const n of ["knowledge-base", "side-projects/timetable", "tools/baton-kit"]) await expect(names).toContainText(n);
  await dlg.getByRole("button", { name: "Allow agents", exact: true }).click();
  const results = page.getByTestId("bulk-results");
  await expect(results).toContainText("3 of 3 done");
  await expect(results.locator("li[data-status='ok']")).toHaveCount(3);
  await expect(state(page, "knowledge-base")).toHaveText("Agents allowed");
  await expect(state(page, "side-projects/timetable")).toHaveText("Agents allowed");
  await expect(state(page, "tools/baton-kit")).toHaveText("Agents allowed");
  // the other held project was not selected and stays held
  await expect(state(page, "side-projects/hamlet-site")).toHaveText("Agents held");
});

test("bulk Hold agents on allowed projects, with a mixed selection offering both", async ({ page }) => {
  await page.goto(PROJECTS);
  await page.getByLabel("Select baton", { exact: true }).check();
  await page.getByLabel("Select website").check();
  await page.getByLabel("Select knowledge-base").check();
  const bar = page.getByTestId("bulk-bar");
  await expect(bar.getByRole("button", { name: "Hold agents for 2 projects" })).toBeVisible();
  await expect(bar.getByRole("button", { name: "Allow agents for 1 project" })).toBeVisible();
  await bar.getByRole("button", { name: "Hold agents for 2 projects" }).click();
  const dlg = page.getByRole("dialog", { name: "Hold agents in 2 projects?" });
  await expect(dlg.getByTestId("bulk-names")).toContainText("website");
  await expect(dlg.getByTestId("bulk-names")).not.toContainText("knowledge-base");
  await dlg.getByRole("button", { name: "Hold agents", exact: true }).click();
  await expect(page.getByTestId("bulk-results")).toContainText("2 of 2 done");
  await expect(state(page, "baton")).toHaveText("Agents held");
  await expect(state(page, "website")).toHaveText("Agents held");
});

test("bulk Allow agents without a passkey session is refused for every project, with the reason", async ({ page }) => {
  await page.goto(PROJECTS_NO_PASSKEY);
  await page.getByLabel("Select knowledge-base").check();
  await page.getByLabel("Select tools/baton-kit").check();
  await page.getByRole("button", { name: "Allow agents for 2 projects" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Allow agents", exact: true }).click();
  const results = page.getByTestId("bulk-results");
  await expect(results).toContainText("0 of 2 done, 2 not changed");
  await expect(results.locator("li[data-status='refused']")).toHaveCount(2);
  await expect(results).toContainText("signed in with a passkey");
  await expect(state(page, "knowledge-base")).toHaveText("Agents held");
  // holding needs no passkey: it takes authority away
  await page.getByLabel("Select baton", { exact: true }).check();
  await page.getByRole("button", { name: "Hold agents for 1 project" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Hold agents", exact: true }).click();
  await expect(state(page, "baton")).toHaveText("Agents held");
});

async function telegramCard(page: Page) {
  const tg = page.getByRole("article", { name: "telegram connector" });
  await tg.getByTestId("secret-input").fill(TG_TOKEN);
  await tg.getByTestId("secret-save").click();
  await tg.getByRole("button", { name: "Find my chat ID" }).click();
  await tg.getByRole("button", { name: "I sent it, find my chat" }).click();
  await tg.getByRole("button", { name: "Use chat Owner @owner" }).click();
  await expect(tg.getByTestId("telegram-twoway")).toBeVisible();
  return tg;
}

test("Telegram card: tasks from Telegram wait for Run until the switch is turned on, then back off", async ({ page }) => {
  await page.goto(SETTINGS);
  const tg = await telegramCard(page);
  const sw = tg.getByTestId("telegram-autostart");
  await expect(sw).toHaveAttribute("data-on", "false");
  await expect(tg.getByTestId("telegram-autostart-state")).toHaveText("Tasks from Telegram wait for Run in the browser");
  await sw.getByRole("button", { name: "Turn on autostart" }).click();
  const dlg = page.getByRole("dialog", { name: "Let tasks from Telegram start on their own?" });
  await expect(dlg).toContainText("server project whose agents are allowed");
  await expect(dlg).toContainText("Mac projects stay held");
  await expect(dlg).toContainText("never for #security or #prod");
  await expect(dlg).toContainText("passkey");
  await dlg.getByRole("button", { name: "Turn on", exact: true }).click();
  await expect(sw).toHaveAttribute("data-on", "true");
  await expect(tg.getByTestId("telegram-autostart-state")).toHaveText("Tasks from Telegram may start on their own");
  await expect(sw).toContainText("Held projects stay held");
  await expect(sw).toContainText("tasks for Mac projects are always held");
  await expect(sw).toContainText("Turning it off takes no passkey");
  // it is stored: the card comes back as set
  await page.evaluate(() => (window.location.hash = "#/network"));
  await page.evaluate(() => (window.location.hash = "#/settings"));
  await expect(page.getByRole("article", { name: "telegram connector" }).getByTestId("telegram-autostart")).toHaveAttribute("data-on", "true");
  await page.getByRole("article", { name: "telegram connector" }).getByTestId("telegram-autostart-off").click();
  await expect(page.getByRole("article", { name: "telegram connector" }).getByTestId("telegram-autostart")).toHaveAttribute("data-on", "false");
});

test("Telegram card: without a passkey session the switch cannot be turned on and the dialog says why", async ({ page }) => {
  await page.goto(SETTINGS_NO_PASSKEY);
  const tg = await telegramCard(page);
  await tg.getByRole("button", { name: "Turn on autostart" }).click();
  const dlg = page.getByRole("dialog", { name: "Let tasks from Telegram start on their own?" });
  await dlg.getByRole("button", { name: "Turn on", exact: true }).click();
  await expect(dlg.getByRole("alert")).toContainText("signed in with a passkey");
  await dlg.getByRole("button", { name: "Cancel" }).click();
  await expect(tg.getByTestId("telegram-autostart")).toHaveAttribute("data-on", "false");
});

test("Telegram card: reviews from Telegram are off until turned on, and turn off without a passkey", async ({ page }) => {
  await page.goto(SETTINGS);
  const tg = await telegramCard(page);
  const sw = tg.getByTestId("telegram-reviews");
  await expect(sw).toHaveAttribute("data-on", "false");
  await expect(sw).toContainText("Telegram only shows results");
  await sw.getByRole("button", { name: "Turn on reviews" }).click();
  const dlg = page.getByRole("dialog", { name: "Merge and send back results from Telegram?" });
  await expect(dlg).toContainText("at most 20 a day");
  await expect(dlg).toContainText("#security, #prod, #data or #needs-*");
  await dlg.getByRole("button", { name: "Turn on", exact: true }).click();
  await expect(sw).toHaveAttribute("data-on", "true");
  await sw.getByTestId("telegram-reviews-off").click();
  await expect(sw).toHaveAttribute("data-on", "false");
});

test("Telegram card: reviews cannot be turned on without a passkey session and the dialog says why", async ({ page }) => {
  await page.goto(SETTINGS_NO_PASSKEY);
  const tg = await telegramCard(page);
  await tg.getByRole("button", { name: "Turn on reviews" }).click();
  const dlg = page.getByRole("dialog", { name: "Merge and send back results from Telegram?" });
  await dlg.getByRole("button", { name: "Turn on", exact: true }).click();
  await expect(dlg.getByRole("alert")).toContainText("signed in with a passkey");
  await dlg.getByRole("button", { name: "Cancel" }).click();
  await expect(tg.getByTestId("telegram-reviews")).toHaveAttribute("data-on", "false");
});
