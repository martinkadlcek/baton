import { expect, test, type Page } from "@playwright/test";

const PAGE = "/?mock=1&role=server&session=1#/plugins";
const card = (page: Page, name: string) => page.locator(`[data-testid="plugin"][data-plugin="${name}"]`);

test("a plugin gets nothing until its key, its tools and a project are given one by one", async ({ page }) => {
  await page.goto(PAGE);
  await page.getByLabel("Address", { exact: true }).fill("https://weather.example.com/mcp");
  await page.getByLabel("Name in Baton").fill("weather");
  await page.getByLabel("Names of its keys (optional)").fill("API_TOKEN");
  await page.getByLabel("Header value, with the key's name").fill("Bearer ${API_TOKEN}");
  await page.getByRole("button", { name: "Add", exact: true }).click();
  const c = card(page, "weather");
  await expect(c.getByTestId("plugin-state")).toHaveText("Needs a key");
  await c.getByLabel("API_TOKEN of weather", { exact: true }).fill("very-secret");
  await c.getByRole("button", { name: "Save API_TOKEN of weather" }).click();
  await expect(c.getByTestId("plugin-state")).toHaveText("Not started yet");
  await expect(page.locator("body")).not.toContainText("very-secret");
  await c.getByRole("button", { name: "Start weather" }).click();
  await expect(c.getByTestId("plugin-state")).toHaveText("Waiting for you");
  // nothing is ticked, and there is no project to pick before the approval
  await expect(c.getByRole("checkbox", { checked: true })).toHaveCount(0);
  await expect(c.getByRole("checkbox")).toHaveCount(2);
  await expect(c.getByRole("button", { name: "Approve weather" })).toBeDisabled();
  await c.getByRole("checkbox", { name: /today/ }).check();
  await c.getByRole("button", { name: "Approve weather" }).click();
  const dlg = page.getByRole("dialog", { name: "Allow weather?" });
  await expect(dlg).toContainText("can include the project's code");
  await dlg.getByRole("button", { name: "Approve", exact: true }).click();
  await expect(c.getByTestId("plugin-state")).toHaveText("On");
  await expect(c.getByLabel("baton")).not.toBeChecked();
  await c.getByLabel("baton").click();
  await expect(c.getByLabel("baton")).toBeChecked();
});

test("a plugin that changed is stopped and shows what is new, unticked", async ({ page }) => {
  await page.goto(PAGE);
  const c = card(page, "tickets");
  await expect(c.getByTestId("plugin-state")).toHaveText("Stopped: it changed");
  await expect(c.getByText("New or changed")).toHaveCount(1);
  await expect(c.getByRole("checkbox", { name: /delete_all/ })).not.toBeChecked();
  await expect(c.getByRole("checkbox", { name: /list/ })).toBeChecked();
});

test("turning off and removing need no passkey, giving asks for one", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1&nopasskey=1#/plugins");
  const c = card(page, "library-docs");
  await c.getByRole("button", { name: "Turn off library-docs" }).click();
  await expect(c.getByTestId("plugin-state")).toHaveText("Off");
  await c.getByRole("button", { name: "Turn on library-docs" }).click();
  await expect(c.getByRole("alert")).toContainText("passkey");
  await c.getByRole("button", { name: "Remove library-docs" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "Remove the plugin" }).click();
  await expect(c).toHaveCount(0);
});

test("a trigger is allowed, given a project and its setting, and tried before it files anything", async ({ page }) => {
  await page.goto(PAGE);
  const c = card(page, "github-issues");
  await expect(c.getByRole("checkbox", { checked: true })).toHaveCount(0);
  await expect(c.getByRole("button", { name: "Start github-issues" })).toHaveCount(0);
  await c.getByRole("checkbox", { name: "Propose tasks" }).check();
  await c.getByRole("button", { name: "Approve github-issues" }).click();
  const dlg = page.getByRole("dialog", { name: "Allow github-issues?" });
  await expect(dlg).toContainText("held until you release them");
  await dlg.getByRole("button", { name: "Approve", exact: true }).click();
  await c.getByRole("checkbox", { name: "baton" }).click();
  await expect(c.getByText("Starts when its settings are filled in.")).toBeVisible();
  await expect(c.getByRole("button", { name: /would file/ })).toHaveCount(0);
  await c.getByLabel("REPO of baton", { exact: true }).fill("example/web");
  await c.getByRole("button", { name: "Save REPO of baton" }).click();
  await c.getByRole("button", { name: "Show what github-issues would file in baton" }).click();
  await expect(c.getByRole("status")).toContainText("2 new, nothing filed yet");
});

test("a channel is tried with a test message", async ({ page }) => {
  await page.goto(PAGE);
  const c = card(page, "pushover");
  await expect(c.getByRole("group", { name: /Projects/ })).toHaveCount(0); // it has nothing to do with projects
  await c.getByRole("button", { name: "Send a test through pushover" }).click();
  await expect(c.getByRole("status")).toContainText("It took the message");
});

test("without slots only addresses can be added; a local Baton says where plugins run", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1&noslots=1#/plugins");
  await expect(page.getByRole("button", { name: "npm package" })).toBeDisabled();
  await expect(page.getByRole("button", { name: "Address" })).toBeEnabled();
  await page.goto("/?mock=1#/plugins");
  await expect(page.getByText("Plugins run on a Baton server")).toBeVisible();
});

test("the page fits a phone", async ({ page }) => {
  await page.setViewportSize({ width: 375, height: 800 });
  await page.goto(PAGE);
  await expect(card(page, "tickets")).toBeVisible();
  expect(await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)).toBeLessThanOrEqual(0);
});
