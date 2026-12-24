import { expect, test } from "@playwright/test";

// Telegram two-way (T-39) in mock mode: the card's notification switches and the ignored counter,
// and the Board's label on a task filed from Telegram.

const SERVER = "/?mock=1&role=server&session=1";
const TG_TOKEN = "123456789:AAAbbbCCCdddEEEfffGGGhhhIIIjjjKKKlll";

async function setUpTelegram(page: import("@playwright/test").Page) {
  await page.goto(`${SERVER}&fresh=1#/settings`);
  const tg = page.getByRole("article", { name: "telegram connector" });
  // The two-way panel needs the token and a chat.
  await expect(tg.getByTestId("telegram-twoway")).toHaveCount(0);
  await tg.getByTestId("secret-input").fill(TG_TOKEN);
  await tg.getByTestId("secret-save").click();
  await tg.getByRole("button", { name: "Find my chat ID" }).click();
  await tg.getByRole("button", { name: "I sent it, find my chat" }).click();
  // the sender of the word is shown, so several senders of one group can be told apart
  await expect(tg.getByTestId("telegram-helper")).toContainText("sent by Owner @owner");
  await tg.getByRole("button", { name: "Use chat Owner @owner" }).click();
  return tg;
}

test("Telegram card: ignored counter and one switch per notification kind", async ({ page }) => {
  const tg = await setUpTelegram(page);
  const panel = tg.getByTestId("telegram-twoway");
  await expect(panel).toBeVisible();
  await expect(tg.getByTestId("telegram-state")).toHaveText("listening");
  await expect(panel).toContainText("In a group, every member sees the replies.");
  // updates from other chats or people are counted, never answered
  await expect(tg.getByTestId("telegram-ignored")).toContainText("Ignored: 3 messages from other chats or people");
  await expect(tg.getByTestId("telegram-ignored")).toContainText("never answered");
  // the person who sent the word is recorded with the chat
  await expect(tg.getByTestId("telegram-helper")).toContainText("Chat ID 424242");
  await expect(tg).toContainText("user_id");

  for (const kind of ["review", "blocked", "decision", "command"]) {
    await expect(tg.getByTestId(`telegram-notify-${kind}`)).toBeChecked();
  }
  // T-66: a Mac command that worked is off by default
  await expect(tg.getByTestId("telegram-notify-command_done")).not.toBeChecked();
  await expect(panel).toContainText("Runs ready for review, as one summary");
  await expect(panel).toContainText("A Mac command failed or was refused");
  await tg.getByTestId("telegram-notify-command").uncheck();
  await expect(tg.getByTestId("telegram-notify-command")).not.toBeChecked();
  await tg.getByTestId("telegram-notify-review").uncheck();
  await expect(tg.getByTestId("telegram-notify-review")).not.toBeChecked();
  await expect(tg.getByTestId("telegram-notify-blocked")).toBeChecked();
  // the switches come back as stored when the card is rebuilt (another view and back)
  await page.evaluate(() => (window.location.hash = "#/network"));
  await expect(page.getByRole("article", { name: "telegram connector" })).toHaveCount(0);
  await page.evaluate(() => (window.location.hash = "#/settings"));
  const again = page.getByRole("article", { name: "telegram connector" });
  await expect(again.getByTestId("telegram-notify-review")).not.toBeChecked();
  await again.getByTestId("telegram-notify-review").check();
  await again.getByTestId("telegram-notify-command").check();
});

test("Telegram card: Quiet mutes for 8 hours and End brings notifications back (T-66)", async ({ page }) => {
  const tg = await setUpTelegram(page);
  const quiet = tg.getByTestId("telegram-quiet");
  await expect(quiet).toHaveAttribute("data-on", "false");
  await tg.getByTestId("telegram-quiet-8h").click();
  await expect(quiet).toHaveAttribute("data-on", "true");
  await expect(tg.getByTestId("telegram-quiet-state")).toContainText("Quiet until");
  await expect(quiet).toContainText("only decisions and alerts come through");
  await expect(quiet).toContainText("summarised when the quiet ends, not lost");
  await tg.getByTestId("telegram-quiet-end").click();
  await expect(quiet).toHaveAttribute("data-on", "false");
  await expect(tg.getByTestId("telegram-quiet-8h")).toBeVisible();
});

test("Board: a task filed from Telegram says it waits for Run", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/board");
  const card = page.locator("article", { hasText: "Try the dark theme on the phone" });
  await expect(card.getByTestId("card-held")).toHaveText("Filed from Telegram, press Run");
  await expect(page.locator("article", { hasText: "README with install and uninstall steps" }).getByTestId("card-held")).toHaveCount(0);
});
