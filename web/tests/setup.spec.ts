import { expect, test } from "@playwright/test";

// Guided setup (T-14) in mock mode. `&fresh=1` is a server-role install with nothing set up yet.

const SERVER = "/?mock=1&role=server&session=1";
const FRESH = `${SERVER}&fresh=1`;
const TG_TOKEN = "123456789:AAAbbbCCCdddEEEfffGGGhhhIIIjjjKKKlll";

test("a fresh server leads with Setup and checks itself step by step", async ({ page }) => {
  await page.goto(`${FRESH}#/network`);
  // prominent until complete: a count on Settings and a chip in the top bar
  await expect(page.getByTestId("nav-setup")).toHaveText(/\d+/);
  await page.getByTestId("setup-chip").click();
  await expect(page.getByTestId("setup")).toBeVisible();
  await expect(page.getByTestId("setup-progress")).toHaveText(/1 of 5 required steps done/);

  const engine = page.locator('[data-step="engine"]');
  await expect(engine.getByTestId("step-status")).toHaveText("To do");
  // the runner step needs a terminal: exact command with a Copy button
  const runner = page.locator('[data-step="runner"]');
  await expect(runner.locator(".cmd code")).toHaveText("sudo systemctl enable --now baton-runner.socket baton-runner");
  await expect(runner.getByRole("button", { name: /Copy the start command/ })).toBeVisible();

  await expect(engine.getByTestId("step-secondary")).toHaveAttribute("href", /#\/models/);
  // one primary button opens the engine cards inline; paste the Claude token there
  await engine.getByTestId("step-action").click();
  const claude = engine.getByRole("article", { name: "claude connector" });
  await expect(claude).toContainText("claude setup-token");
  await claude.getByTestId("secret-input").fill("sk-ant-oat01-mock-token-value");
  await claude.getByTestId("secret-save").click();
  await expect(claude.getByTestId("connector-note")).toContainText("Saved in file /etc/baton/credentials/claude-token");
  await expect(claude.getByTestId("secret-input")).toHaveValue("");
  await expect(claude.getByTestId("connector-status")).toHaveText("OK");
  await expect(page.getByTestId("setup-progress")).toHaveText(/2 of 5 required steps done/);
  await expect(engine.getByTestId("step-status")).toHaveText("Done");
  await expect(engine.getByTestId("step-action")).toHaveText("Open Models");
  // the value never shows up anywhere on the page
  await expect(page.getByText("sk-ant-oat01-mock-token-value")).toHaveCount(0);
});

test("Telegram: paste, find my chat ID, test, remove with confirmation", async ({ page }) => {
  await page.goto(`${FRESH}#/settings`);
  const tg = page.getByRole("article", { name: "telegram connector" });
  await expect(tg.getByRole("link", { name: /Open @BotFather/ })).toHaveAttribute("href", "https://t.me/BotFather");
  // a value that cannot be a bot token is refused and not kept in the field
  await tg.getByTestId("secret-input").fill("not-a-token");
  await tg.getByTestId("secret-save").click();
  await expect(tg.getByRole("alert")).toContainText("bot token looks like");
  await expect(tg.getByTestId("secret-input")).toHaveValue("");

  await tg.getByTestId("secret-input").fill(TG_TOKEN);
  await tg.getByTestId("secret-save").click();
  await expect(tg.getByTestId("secret-state")).toHaveText("Secret set (write-only)");
  await expect(tg.getByTestId("connector-detail")).toContainText("missing chat_id");

  await tg.getByRole("button", { name: "Find my chat ID" }).click();
  await expect(tg.getByTestId("telegram-word")).toContainText("baton-k3v9qx2m");
  await tg.getByRole("button", { name: "I sent it, find my chat" }).click();
  await tg.getByRole("button", { name: "Use chat Owner @owner" }).click();
  await expect(tg.getByTestId("telegram-helper")).toContainText("Chat ID 424242");
  await tg.getByTestId("connector-test").click();
  await expect(tg.getByTestId("connector-status")).toHaveText("OK");
  await expect(tg.getByTestId("connector-detail")).toContainText("test message sent");

  await tg.getByRole("button", { name: "Remove the telegram secret" }).click();
  const dlg = page.getByRole("dialog", { name: "Remove the Telegram secret?" });
  await expect(dlg).toContainText("Baton deletes the stored Bot token at once");
  await dlg.getByRole("button", { name: "Cancel" }).click();
  await expect(dlg).toBeHidden();
  await expect(tg.getByTestId("secret-state")).toHaveText("Secret set (write-only)");
  await tg.getByRole("button", { name: "Remove the telegram secret" }).click();
  await page.getByRole("dialog", { name: "Remove the Telegram secret?" }).getByRole("button", { name: "Remove secret" }).click();
  await expect(tg.getByTestId("secret-state")).toHaveText("Secret not set");
  await expect(tg.getByTestId("connector-status")).toHaveText("Not set up");
});

test("Forgejo: SSH key and host key pinned on the port whose fingerprint matches", async ({ page }) => {
  await page.goto(`${FRESH}#/settings`);
  const fj = page.getByRole("article", { name: "forgejo connector" });
  await expect(fj.getByRole("link", { name: /Forgejo token page/ })).toHaveAttribute("href", /\/user\/settings\/applications$/);
  await expect(fj).toContainText("write:repository");
  await fj.getByRole("button", { name: /Generate or show SSH key/ }).click();
  await expect(fj.getByTestId("ssh-public-key")).toContainText("ssh-ed25519 ");
  await expect(fj.getByTestId("ssh-public-key")).not.toContainText("PRIVATE");

  await fj.getByTestId("hostkey-fp").fill("SHA256:wrong");
  await fj.getByRole("button", { name: "Find the port" }).click();
  await expect(fj.getByTestId("hostkey-scan")).toContainText("No port has that fingerprint");

  await fj.getByTestId("hostkey-fp").fill("SHA256:forgejoKEY");
  await fj.getByRole("button", { name: "Find the port" }).click();
  await expect(fj.getByTestId("hostkey-type")).toHaveText(["ssh-ed25519", "ssh-rsa (4096 bits)"]);
  await fj.getByRole("button", { name: "Pin port 2222" }).click();
  const dlg = page.getByRole("dialog", { name: "Pin Forgejo's SSH host key?" });
  await expect(dlg.getByTestId("confirm-fp")).toHaveText("SHA256:forgejoKEY");
  await dlg.getByRole("button", { name: "Pin this key" }).click();
  await expect(fj).toContainText("ssh://git@forgejo.tailnet.example:2222/baton/ssh-check.git");
});

test("Add device: one-time code, the commands for the new computer, then connected", async ({ page }) => {
  await page.goto(`${FRESH}#/settings`);
  const devices = page.getByTestId("devices");
  await expect(devices.getByText("No computer is paired yet")).toBeVisible();
  await devices.getByTestId("add-device-open").click();
  await devices.getByLabel("Name of the new computer").fill("macbook-air");
  await devices.getByRole("button", { name: "Create pairing code" }).click();
  await expect(devices.getByTestId("pair-code")).toHaveText("7KQ4M-X2P9D");
  await expect(devices.getByTestId("pair-expiry")).toContainText(/valid for (9|10):\d\d, once/);
  const cmds = devices.getByTestId("pair-command");
  await expect(cmds.nth(0)).toContainText("pbpaste | baton satellite access");
  await expect(cmds.nth(1)).toContainText("baton satellite join --server https://baton.example.net --code 7KQ4M-X2P9D");
  await expect(devices.getByRole("button", { name: "Copy the join command" })).toBeVisible();
  await expect(devices.getByTestId("pair-status")).toHaveText("macbook-air is connected.", { timeout: 15_000 });
  await devices.getByRole("button", { name: "Done" }).click();
  await expect(devices.getByTestId("device-row").filter({ hasText: "macbook-air" }).getByTestId("device-online")).toHaveText("Online");
});

test("the devices step in Setup opens Add device", async ({ page }) => {
  await page.goto(`${FRESH}#/setup`);
  const step = page.locator('[data-step="devices"]');
  await expect(step.getByTestId("step-status")).toHaveText("Optional");
  await step.getByTestId("step-action").click();
  await expect(step.getByTestId("add-device")).toBeVisible();
});

test("confirm dialogs say what happens and Escape cancels", async ({ page }) => {
  await page.goto(`${SERVER}#/settings`);
  const row = page.getByTestId("device-row").filter({ hasText: "Mac" });
  await row.getByRole("button", { name: "Revoke Mac" }).click();
  const dlg = page.getByRole("dialog", { name: "Revoke Mac?" });
  await expect(dlg).toContainText("Its own projects and data stay on it");
  await page.keyboard.press("Escape");
  await expect(dlg).toBeHidden();
  await expect(row.getByText("Revoked")).toHaveCount(0);

  const sec = page.getByTestId("security");
  await sec.getByRole("button", { name: "Remove passkey iPhone" }).click();
  const pk = page.getByRole("dialog", { name: "Remove the passkey iPhone?" });
  await expect(pk).toContainText("can no longer sign in");
  await pk.getByRole("button", { name: "Remove passkey" }).click();
  await expect(sec.getByTestId("passkey-row")).toHaveCount(1);
  await expect(sec.getByTestId("passkey-row")).toContainText("last passkey");
});

test("a completed setup shows no count and no chip", async ({ page }) => {
  await page.goto(`/?mock=1#/network`);
  await expect(page.getByTestId("project-card").first()).toBeVisible();
  await expect(page.getByTestId("nav-setup")).toHaveCount(0);
  await expect(page.getByTestId("setup-chip")).toHaveCount(0);
  await page.goto(`/?mock=1#/setup`);
  await expect(page.getByTestId("setup-progress")).toHaveText("Setup complete");
  await expect(page.locator('[data-step="hooks"] .cmd code')).toHaveText("baton hooks install");
});

test("a moved repo without branch protection stays on the checklist until it is rechecked", async ({ page }) => {
  await page.goto(`${SERVER}#/setup`);
  const step = page.locator('[data-step="protection"]');
  await expect(step).toContainText("1 of 2 moved repos");
  await expect(step).toContainText("add a rule for main and turn off force push and deletion");
  await expect(step.getByTestId("step-status")).toHaveText("Needs attention");
  await step.getByRole("button", { name: "Check again" }).click();
  await expect(step.getByTestId("step-status")).toHaveText("Done");
  await expect(step).toContainText("All 2 moved repos");
});

test("passkeys and recovery codes change only after a fresh passkey check (T-54)", async ({ page }) => {
  // stepup=1: the session's last passkey check is older than five minutes
  await page.goto(`${SERVER}&stepup=1#/settings`);
  const sec = page.getByTestId("security");
  await sec.getByRole("button", { name: "Regenerate recovery codes" }).click();
  await sec.getByRole("button", { name: "Confirm: replace all codes" }).click();
  await expect(sec.getByTestId("recovery-codes")).toBeVisible();
  expect(await page.evaluate(() => (window as unknown as { __stepUps?: number }).__stepUps)).toBe(1);
});

test("a session not signed in with a passkey cannot replace the recovery codes (T-54)", async ({ page }) => {
  await page.goto(`${SERVER}&nopasskey=1#/settings`);
  const sec = page.getByTestId("security");
  await sec.getByRole("button", { name: "Regenerate recovery codes" }).click();
  await sec.getByRole("button", { name: "Confirm: replace all codes" }).click();
  await expect(sec).toContainText("not signed in with a passkey");
  await expect(sec.getByTestId("recovery-codes")).toHaveCount(0);
});

test("without Cloudflare Access, Add device asks for no service token and Security shows no TOTP (T-54)", async ({ page }) => {
  await page.goto(`${FRESH}&identity=passkey#/settings`);
  const devices = page.getByTestId("devices");
  await devices.getByTestId("add-device-open").click();
  await devices.getByLabel("Name of the new computer").fill("macbook-air");
  await devices.getByRole("button", { name: "Create pairing code" }).click();
  await expect(devices.getByTestId("pair-code")).toBeVisible();
  await expect(devices.getByTestId("access-step")).toHaveCount(0);
  await expect(devices).not.toContainText("Cloudflare");
  await expect(devices.getByTestId("pair-command")).toHaveCount(1);
  await expect(devices.getByTestId("pair-command")).toContainText(
    "baton satellite join",
  );
  const sec = page.getByTestId("security");
  await expect(sec.getByTestId("passkey-row").first()).toBeVisible();
  await expect(sec.getByTestId("totp-row")).toHaveCount(0);
  await expect(sec).not.toContainText("TOTP");
});

test("behind Cloudflare Access, Add device still shows the service token step and Security the TOTP row", async ({ page }) => {
  await page.goto(`${FRESH}#/settings`);
  const devices = page.getByTestId("devices");
  await devices.getByTestId("add-device-open").click();
  await devices.getByLabel("Name of the new computer").fill("macbook-air");
  await devices.getByRole("button", { name: "Create pairing code" }).click();
  await expect(devices.getByTestId("access-step")).toBeVisible();
  await expect(
    page.getByTestId("security").getByTestId("totp-row"),
  ).toBeVisible();
});

test("another notification channel: set up from its own card, only sends", async ({ page }) => {
  await page.goto(`${FRESH}#/setup`);
  const step = page.locator('[data-step="notify"]');
  await step.getByTestId("step-action").click();
  for (const name of ["telegram", "discord", "slack", "mattermost", "ntfy", "gotify", "matrix", "webhook"]) {
    await expect(step.getByRole("article", { name: `${name} connector` })).toBeVisible();
  }
  const discord = step.getByRole("article", { name: "discord connector" });
  await expect(discord).toContainText("It only sends");
  await discord.getByTestId("secret-input").fill("https://discord.com/api/webhooks/1/mock-value");
  await discord.getByTestId("secret-save").click();
  await expect(discord.getByTestId("connector-status")).toHaveText("OK");
  await expect(page.getByText("mock-value")).toHaveCount(0);
  await expect(step.getByTestId("step-status")).toHaveText("Done");
});

test("Add device notices the new computer on a page that keeps updating", async ({ page }) => {
  await page.goto(`${FRESH}#/settings`);
  const devices = page.getByTestId("devices");
  await devices.getByTestId("add-device-open").click();
  await devices.getByLabel("Name of the new computer").fill("macbook-air");
  await devices.getByRole("button", { name: "Create pairing code" }).click();
  // live events refresh the page more often than Add device looks for the computer
  await page.evaluate(async () => {
    const lib = (await import(/* @vite-ignore */ String("/src/lib.ts"))) as { invalidate: (now?: boolean) => void };
    window.setInterval(() => lib.invalidate(true), 700);
  });
  await expect(devices.getByTestId("pair-status")).toHaveText("macbook-air is connected.", { timeout: 12_000 });
});
