// Mock of guided setup: the connector registry with guides, write-only secrets, the helpers,
// device pairing and GET /api/setup. Used by mock.ts; `&fresh=1` starts from a fresh install.
// Test hooks: a Telegram token must look like "<digits>:<35 letters>"; fingerprint
// "SHA256:forgejoKEY" matches port 2222.

import type { Connector, ConnectorGuide, Device, SetupResponse, SetupStep } from "./api";

type Fail = (status: number, msg: string) => Error;

const MIN = 60_000;
/** `&identity=passkey`: the server runs without Cloudflare Access (T-54), so devices store no service token */
const passkeyIdentity = typeof window !== "undefined" && new URLSearchParams(window.location.search).get("identity") === "passkey";
const iso = (msAgo: number) => new Date(Date.now() - msAgo).toISOString();

const GUIDES: Record<string, ConnectorGuide> = {
  "cloudflare-access": {
    title: "Cloudflare Access",
    category: "access",
    purpose: "Guards the public hostname: only your email (and the satellite's service token on /api/sat/*) gets through to Baton.",
    steps: ["Zero Trust dashboard, Access, Applications: add a self-hosted application for the public hostname."],
    links: [{ label: "Cloudflare Zero Trust dashboard", url: "https://one.dash.cloudflare.com/" }],
  },
  claude: {
    title: "Claude Code",
    category: "engine",
    purpose: "Runs Claude Code agents on this server with your Claude subscription. The token is sent to each Claude run only.",
    steps: [
      "On a computer where Claude Code is installed and logged in to your plan, run: claude setup-token",
      "Follow the browser login it opens.",
      "Copy the long-lived token it prints and paste it below. It is stored write-only and never shown again.",
    ],
    secret_label: "Claude Code OAuth token",
    secret_hint: "one line, starts with sk-ant-",
  },
  codex: {
    title: "Codex",
    category: "engine",
    purpose: "Runs OpenAI Codex agents with your ChatGPT plan.",
    login: {
      command: 'sudo -u baton-runner sh -eu\nt="$(mktemp -d)"\nCODEX_HOME="$t" HOME="$t" codex login --device-auth\n…',
      why: "The Codex login belongs to the agent runner (user baton-runner), which Baton's web process cannot write to by design. Run this in an SSH session on the server; codex prints a URL and a code to open in your browser.",
    },
  },
  forgejo: {
    title: "Forgejo",
    category: "git",
    purpose: "The server's git host: Baton creates repos there over the API and pushes agent branches and main over SSH.",
    steps: [
      "Log in to Forgejo as the bot user Baton acts as.",
      "Settings, Applications, Generate new token, with the scopes below. Paste it here.",
      "Generate Baton's SSH key below and add its public key to the bot user.",
      "Pin Forgejo's SSH host key: paste the fingerprint Forgejo shows and confirm the port that matches.",
    ],
    links: [
      { label: "Forgejo token page", url: "https://forgejo.tailnet.example/user/settings/applications" },
      { label: "Forgejo SSH keys", url: "https://forgejo.tailnet.example/user/settings/keys" },
    ],
    scopes: ["write:repository", "write:organization", "read:user"],
    secret_label: "Forgejo API token",
    secret_hint: "40 hex characters",
    helpers: ["forgejo-ssh"],
  },
  tailscale: { title: "Tailscale", category: "network", purpose: "The private network between the server, Forgejo and your devices.", secret_label: "Tailscale auth key", secret_hint: "starts with tskey-auth-" },
  syncthing: { title: "Syncthing", category: "brain", purpose: "Keeps the brain vault in sync between your computer and the server.", secret_label: "Syncthing GUI API key" },
  brain: { title: "Brain vault", category: "brain", purpose: "Your Obsidian vault: agents read the project's brain note." },
  telegram: {
    title: "Telegram",
    category: "notify",
    purpose: "Two-way chat with Baton: it messages you about runs, decisions and Mac commands, and you can write to it. Tasks filed from Telegram wait for Run in the browser.",
    steps: [
      "Open @BotFather in Telegram, send /newbot, pick a name and a username ending in bot.",
      "BotFather replies with the bot token: paste it below.",
      "Send any message (for example /start) to your new bot, then press Find my chat ID and pick your chat.",
    ],
    links: [{ label: "Open @BotFather", url: "https://t.me/BotFather" }],
    secret_label: "Bot token",
    secret_hint: "digits, a colon, then about 35 letters (from BotFather)",
    helpers: ["telegram-chat-id", "telegram-twoway"],
  },
  discord: { title: "Discord", category: "notify", purpose: "Sends Baton's messages to a Discord channel. It only sends.", secret_label: "Webhook URL", secret_hint: "starts with https://discord.com/api/webhooks/" },
  slack: { title: "Slack", category: "notify", purpose: "Sends Baton's messages to a Slack channel. It only sends.", secret_label: "Webhook URL", secret_hint: "starts with https://hooks.slack.com/services/" },
  mattermost: { title: "Mattermost", category: "notify", purpose: "Sends Baton's messages to a channel on your Mattermost server. It only sends.", secret_label: "Webhook URL", secret_hint: "looks like https://<server>/hooks/<key>" },
  ntfy: { title: "ntfy", category: "notify", purpose: "Push notifications on your phone or desktop through ntfy.sh or your own ntfy server.", secret_label: "Topic address", secret_hint: "the server and the topic, starts with https://" },
  gotify: { title: "Gotify", category: "notify", purpose: "Push notifications through your own Gotify server.", secret_label: "Application token", secret_hint: "one line, from the Apps page" },
  matrix: { title: "Matrix", category: "notify", purpose: "Sends Baton's messages to a Matrix room. It only sends.", secret_label: "Access token", secret_hint: "one line, of Baton's own Matrix account" },
  webhook: { title: "Webhook", category: "notify", purpose: "Posts every message as JSON to an address of yours.", secret_label: "Address", secret_hint: "starts with https://" },
  backup: { title: "Backups", category: "backup", purpose: "Encrypted nightly backups of the database and credentials.", secret_label: "age public key", secret_hint: "starts with age1" },
  satellite: { title: "Satellite", category: "device", purpose: "A computer of yours that runs agents for its own projects and reports to this server." },
};

const SECRET: Record<string, string> = {
  claude: "claude-token",
  forgejo: "forgejo-token",
  tailscale: "tailscale-authkey",
  syncthing: "syncthing-key",
  telegram: "telegram-token",
  discord: "discord-url",
  slack: "slack-url",
  mattermost: "mattermost-url",
  ntfy: "ntfy-url",
  gotify: "gotify-token",
  matrix: "matrix-token",
  webhook: "webhook-url",
  backup: "backup-age-recipient",
};
const KEYS: Record<string, string[]> = {
  "cloudflare-access": ["team_domain", "audience", "allowed_email"],
  claude: ["default_model", "budget_usd"],
  forgejo: ["url", "owner", "ssh_url", "ssh_host_fp"],
  tailscale: ["tailnet", "hostname"],
  syncthing: ["url", "folder_id", "device_id", "vault_path"],
  brain: ["vault_path", "repo_path"],
  telegram: ["chat_id", "user_id"],
  gotify: ["server"],
  matrix: ["homeserver", "room_id"],
  backup: ["dir"],
  satellite: ["device"],
};

function make(name: string, config: Record<string, string>, secretSet: boolean, status: Connector["status"], detail: string, checkedMin: number | null): Connector {
  const kind = name.startsWith("satellite:") ? "satellite" : name;
  return {
    name,
    kind,
    config,
    secret_set: secretSet,
    status,
    checked_at: checkedMin === null ? null : iso(checkedMin * MIN),
    detail,
    set_command: SECRET[kind] ? `baton connector set ${name}` : kind === "codex" ? "codex login --device-auth" : "",
    secret_input: Boolean(SECRET[kind]),
    config_keys: KEYS[kind] ?? [],
    pinned: kind === "forgejo" ? ["url"] : [],
    guide: GUIDES[kind] ?? null,
  };
}

export function initialConnectors(fresh: boolean): Connector[] {
  if (fresh) {
    return [
      make("cloudflare-access", { team_domain: "example-team.cloudflareaccess.com", audience: "6f1c…e0a2", allowed_email: "you@example.com" }, false, "ok", "JWKS fetched, 2 keys", 2),
      make("claude", {}, false, "unset", "", null),
      make("codex", {}, false, "unset", "", null),
      make("forgejo", { url: "https://forgejo.tailnet.example" }, false, "unset", "", null),
      make("tailscale", {}, false, "unset", "", null),
      make("syncthing", {}, false, "unset", "", null),
      make("brain", { vault_path: "/srv/baton/vault" }, false, "unset", "", null),
      make("telegram", {}, false, "unset", "", null),
      make("discord", {}, false, "unset", "", null),
      make("slack", {}, false, "unset", "", null),
      make("mattermost", {}, false, "unset", "", null),
      make("ntfy", {}, false, "unset", "", null),
      make("gotify", {}, false, "unset", "", null),
      make("matrix", {}, false, "unset", "", null),
      make("webhook", {}, false, "unset", "", null),
      make("backup", { dir: "/srv/baton/backups" }, false, "unset", "", null),
      make("satellite", {}, false, "unset", "", null),
    ];
  }
  return [
    make("cloudflare-access", { team_domain: "example-team.cloudflareaccess.com", audience: "6f1c…e0a2", allowed_email: "you@example.com" }, false, "ok", "JWKS fetched, 2 keys; sample assertion verified", 6),
    make("claude", { default_model: "claude-sonnet-5-5", budget_usd: "50" }, true, "ok", "claude -p ok, $0.01", 120),
    make("codex", {}, true, "failing", "codex exec timed out after 20 s; run codex login --device-auth on the VM", 35),
    make("forgejo", { url: "https://forgejo.tailnet.example", owner: "baton", ssh_host_fp: "SHA256:forgejoKEY" }, true, "ok", "API token valid for baton-bot; host key pinned; git ls-remote ok", 4),
    make("tailscale", { tailnet: "example.ts.net", hostname: "baton-vm" }, true, "ok", "running as baton-vm", 60),
    make("syncthing", { folder_id: "brain-vault", vault_path: "/srv/baton/Brain" }, true, "ok", "folder idle, last sync 9 min ago", 9),
    make("brain", { vault_path: "/srv/baton/Brain" }, false, "ok", "vault readable", 60),
    make("telegram", { chat_id: "-1001234567" }, false, "unset", "not configured: missing secret (baton connector set telegram)", null),
    make("discord", {}, false, "unset", "", null),
    make("slack", {}, false, "unset", "", null),
    make("mattermost", {}, false, "unset", "", null),
    make("ntfy", {}, false, "unset", "", null),
    make("gotify", {}, false, "unset", "", null),
    make("matrix", {}, false, "unset", "", null),
    make("webhook", {}, false, "unset", "", null),
    make("backup", { dir: "/srv/baton/backups" }, true, "ok", "newest backup baton-20261219T020000Z.age, 7h0m0s old, 14 kept", 30),
    make("satellite:macbook", { device: "macbook" }, false, "ok", "last push 2 min ago", 2),
  ];
}

export interface SetupMockState {
  server: boolean;
  sat: boolean;
  fresh: boolean;
  connectors: Connector[];
  devices: Device[];
  passkeys: () => number;
}

let pending: { name: string; polls: number } | null = null;
/** the moved repo without branch protection was fixed in Forgejo and rechecked */
let protectionFixed = false;
let tgWord: string | null = null;
/** the Telegram card's notification switches (all on by default) and the ignored-updates counter */
const tgSwitches: Record<string, boolean> = { review: true, blocked: true, decision: true, command: true, command_done: false };
const TG_LABELS: Record<string, string> = {
  review: "Runs ready for review, as one summary (not when auto-merge decides)",
  blocked: "A run is blocked or failed",
  decision: "A new decision waits for you",
  command: "A Mac command failed or was refused",
  command_done: "A Mac command worked",
};
/** T-66: muted until (ISO), or null */
let tgQuietUntil: string | null = null;
/** T-43: "Tasks from Telegram may start on their own"; off until the owner turns it on from a passkey session. */
let tgAutostart = false;
/** T-113: "Reviews from Telegram"; off until the owner turns it on with a fresh passkey check. */
let tgReviews = false;
const needPasskey = typeof window !== "undefined" && new URLSearchParams(window.location.search).get("nopasskey") === "1";
function tgPanel() {
  return {
    autostart: tgAutostart,
    reviews: tgReviews,
    state: "listening",
    state_at: iso(MIN),
    ignored: 3,
    ignored_last: iso(40 * MIN),
    switches: { ...tgSwitches },
    labels: TG_LABELS,
    kinds: Object.keys(TG_LABELS),
    ...(tgQuietUntil && new Date(tgQuietUntil) > new Date() ? { quiet_until: tgQuietUntil } : {}),
  };
}

export function setupRoute(st: SetupMockState, fail: Fail, method: string, p: string[], b: Record<string, unknown>): unknown {
  const [, a, x, y, z] = p;
  if (a === "setup" && method === "GET") return setup(st);
  if (!st.server) return undefined;
  const conn = (n: string) => {
    const c = st.connectors.find((k) => k.name === n);
    if (!c) throw fail(404, "unknown connector");
    return c;
  };
  if (a === "setup" && x === "protection" && y === "check" && method === "POST") {
    protectionFixed = true;
    return { checked: 2, attention: 0 };
  }
  if (a === "connectors" && x === "telegram" && y === "word" && method === "POST") {
    tgWord = "baton-k3v9qx2m";
    return { word: tgWord, expires: new Date(Date.now() + 15 * 60_000).toISOString() };
  }
  if (a === "connectors" && x === "telegram" && y === "chats" && method === "POST") {
    if (!conn("telegram").secret_set) throw fail(400, "bad connector config: paste the bot token first");
    if (!tgWord) throw fail(400, "bad connector config: no valid word: press Find my chat ID to get a new one");
    tgWord = null; // one-time: a match uses it up
    return { chats: [{ id: "424242", type: "private", title: "Owner @owner", user_id: "424242", sender: "Owner @owner" }] };
  }
  if (a === "telegram" && !x && method === "GET") return tgPanel();
  if (a === "telegram" && x === "notify" && method === "PUT") {
    const kind = String(b.kind ?? "");
    if (!(kind in tgSwitches) || typeof b.on !== "boolean") throw fail(400, "telegram: unknown notification kind");
    tgSwitches[kind] = b.on;
    return tgPanel();
  }
  if (a === "telegram" && x === "quiet" && method === "PUT") {
    if (b.off === true) {
      tgQuietUntil = null;
      return tgPanel();
    }
    const hours = Number(b.hours);
    if (!Number.isInteger(hours) || hours < 1 || hours > 72) throw fail(400, 'body must be {"hours": 1-72} or {"off": true}');
    tgQuietUntil = new Date(Date.now() + hours * 3600_000).toISOString();
    return tgPanel();
  }
  if (a === "telegram" && x === "reviews" && method === "PUT") {
    if (typeof b.on !== "boolean") throw fail(400, 'body must be {"on": true|false}');
    if (needPasskey && b.on) throw fail(403, "allowing agents to run on the server needs a session signed in with a passkey: sign out and sign in again with your passkey");
    tgReviews = b.on;
    return tgPanel();
  }
  if (a === "telegram" && x === "autostart" && method === "PUT") {
    if (needPasskey && b.on === true) throw fail(403, "allowing agents to run on the server needs a session signed in with a passkey: sign out and sign in again with your passkey");
    if (typeof b.on !== "boolean") throw fail(400, 'body must be {"on": true|false}');
    tgAutostart = b.on;
    return tgPanel();
  }
  if (a === "connectors" && x === "forgejo" && y === "ssh-key" && method === "POST") {
    return { public_key: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMockKeyOnly baton@vm", path: "/srv/baton/.ssh/id_ed25519.pub", created: true };
  }
  if (a === "connectors" && x === "forgejo" && y === "host-key") {
    const host = String(b.host || "forgejo.tailnet.example");
    const want = String(b.fingerprint ?? "").trim().replace(/^SHA256:/, "");
    const keys = [
      { port: 22, type: "ssh-ed25519", fingerprint: "SHA256:hostSSHD", matches: want === "hostSSHD" },
      { port: 2222, type: "ssh-rsa", bits: 4096, fingerprint: "SHA256:forgejoKEY", matches: want === "forgejoKEY" },
    ];
    if (z === "scan") return { host, keys };
    if (z === "pin") {
      const k = keys.find((k) => k.port === Number(b.port));
      if (!k || !k.matches) throw fail(400, `bad connector config: port ${String(b.port)} of ${host} does not have fingerprint SHA256:${want}`);
      const c = conn("forgejo");
      c.config = { ...c.config, ssh_host_fp: k.fingerprint, ssh_url: c.config.ssh_url ?? `ssh://git@${host}:${k.port}/baton/ssh-check.git` };
      return c;
    }
  }
  if (a === "connectors" && x && y === "secret") {
    const c = conn(x);
    if (!c.secret_input) throw fail(400, `bad connector config: ${x} keeps no secret in Baton; log in with ${c.set_command}`);
    if (method === "PUT") {
      const v = String(b.value ?? "").trim();
      if (!v) throw fail(400, "bad connector config: the value is empty");
      if (/\s/.test(v)) throw fail(400, "bad connector config: the value must be one line without spaces (check the copy)");
      if (x === "telegram" && !/^\d{5,}:[A-Za-z0-9_-]{30,}$/.test(v))
        throw fail(400, "bad connector config: a bot token looks like 123456789:AA... (digits, a colon, about 35 letters); copy it again from BotFather");
      c.secret_set = true;
      c.status = "unset";
      c.checked_at = null;
      c.detail = "secret set; press Test to check it";
      return { connector: c, stored_in: "file /etc/baton/credentials/" + (SECRET[c.kind] ?? x) + " (mode 0600)", restart: false, note: "Baton uses the new value at once; no restart needed." };
    }
    if (method === "DELETE") {
      c.secret_set = false;
      c.status = "unset";
      c.checked_at = null;
      c.detail = "secret removed";
      return { connector: c, stored_in: "file /etc/baton/credentials/" + (SECRET[c.kind] ?? x) + " (mode 0600), emptied", restart: false, note: "Removed. Baton stops using it at once; no restart needed." };
    }
  }
  if (a === "connectors" && x && y === "test" && method === "POST") {
    const c = conn(x);
    c.checked_at = iso(0);
    if (c.secret_input && !c.secret_set) {
      c.status = "unset";
      c.detail = `not configured: missing secret (${c.set_command})`;
    } else if (c.kind === "telegram" && !c.config.chat_id) {
      c.status = "unset";
      c.detail = "not configured: missing chat_id";
    } else if (c.kind === "codex" && !c.secret_set) {
      c.status = "unset";
      c.detail = "not logged in: run codex login --device-auth";
    } else if (c.status !== "failing" || c.detail === "secret set; press Test to check it") {
      c.status = "ok";
      c.detail = c.kind === "telegram" ? "test message sent" : `${c.kind} answered`;
    }
    return c;
  }
  if (a === "connectors" && x && !y && method === "POST") {
    const c = conn(x);
    for (const [k, v] of Object.entries(b)) {
      if (/token|secret|key|password/i.test(k)) throw fail(400, `key "${k}" looks like a secret; paste secrets in the write-only secret field`);
      if (!(c.config_keys ?? []).includes(k)) throw fail(400, `bad connector config: ${c.kind} has no setting "${k}"`);
      if ((c.pinned ?? []).includes(k)) throw fail(400, `bad connector config: ${k} of ${c.kind} is set in config.toml`);
      const s = String(v).trim();
      if (s) c.config[k] = s;
      else delete c.config[k];
    }
    c.status = c.status === "ok" ? "ok" : "unset";
    return c;
  }
  if (a === "connectors" && !x && method === "GET") return { connectors: st.connectors };
  if (a === "devices" && x === "pair" && method === "POST") {
    const name = String(b.name ?? "").trim();
    if (!name || name.length > 64) throw fail(400, "device name: give a short one-line name, e.g. mac");
    pending = { name, polls: 0 };
    return {
      code: "7KQ4M-X2P9D",
      expires: new Date(Date.now() + 10 * MIN).toISOString(),
      name,
      server_url: "https://baton.example.net",
      join_command: "baton satellite join --server https://baton.example.net --code 7KQ4M-X2P9D",
      access_needed: !passkeyIdentity,
      access_command: passkeyIdentity ? "" : "baton satellite access",
      access_configured: !passkeyIdentity,
    };
  }
  if (a === "devices" && !x && method === "GET" && pending) {
    // The new computer joins on the second poll after the code was made.
    if (++pending.polls >= 2) {
      st.devices.push({ id: `d-${st.devices.length + 1}`, name: pending.name, created: iso(0), last_seen: iso(0), revoked: false, online: true });
      pending = null;
    }
  }
  return undefined;
}

function connStep(st: SetupMockState, id: string, title: string, required: boolean, names: string[], anyOK: boolean, why: string): SetupStep {
  const list = st.connectors.filter((c) => names.includes(c.name));
  const ok = list.filter((c) => c.status === "ok").map((c) => c.name);
  const failing = list.filter((c) => c.status === "failing").map((c) => c.name);
  const done = anyOK ? ok.length > 0 : list.length > 0 && ok.length === list.length;
  const step: SetupStep = { id, title, required, connectors: names, status: "todo", detail: `${why} Not set up yet.`, action: { kind: "connectors", label: "Set up" } };
  if (done) Object.assign(step, { status: "done", detail: `${why} Ready: ${ok.join(", ")}.`, action: { kind: "connectors", label: "Review" } });
  else if (failing.length) Object.assign(step, { status: "attention", detail: `${why} Failing: ${failing.join(", ")}.`, action: { kind: "connectors", label: "Fix" } });
  else if (!required) step.status = "optional";
  return step;
}

/** Moved repos whose default branch is unprotected: the bot cannot set it, so the step says what to do by hand. */
function protectionStep(st: SetupMockState): SetupStep {
  const base = { id: "protection", title: "Branch protection on moved repos", required: false };
  if (st.fresh) return { ...base, status: "done", detail: "No repo has been moved to the server yet. After a home move, Baton checks that main is protected in Forgejo.", action: { kind: "check-protection", label: "Check again" } };
  if (protectionFixed) return { ...base, status: "done", detail: "All 2 moved repos have a protected default branch. Baton cannot see whether force push and deletion are off in the rule; check that when you create it.", action: { kind: "check-protection", label: "Check again" } };
  return {
    ...base,
    status: "attention",
    detail:
      "1 of 2 moved repos need a branch protection rule on their default branch (Baton's Forgejo bot has no admin rights, so this is by hand). Then press Check again.\nbaton/gamma: branch main is not protected, so a leaked agent credential could rewrite or delete it. Do this by hand in https://forgejo.tailnet.example/baton/gamma/settings/branches: Settings > Branches > add a rule for main and turn off force push and deletion.",
    action: { kind: "check-protection", label: "Check again" },
  };
}

/** Like the server: done points at the Models view; otherwise Models is the second button. */
function engineStep(step: SetupStep): SetupStep {
  const models = { kind: "go" as const, label: "Open Models", route: "models" as const };
  if (step.status === "done") return { ...step, action: models };
  return { ...step, secondary: models };
}

function setup(st: SetupMockState): SetupResponse {
  let steps: SetupStep[];
  if (st.server) {
    const active = st.devices.filter((d) => !d.revoked);
    steps = [
      {
        id: "login",
        title: "Sign-in: passkey, TOTP fallback, recovery codes",
        required: true,
        status: st.passkeys() > 0 ? "done" : "todo",
        detail: `${st.passkeys()} passkey(s), TOTP on, 10 recovery code(s) left`,
        action: { kind: "go", label: "Open security settings", route: "settings", anchor: "set-security" },
      },
      engineStep(connStep(st, "engine", "At least one engine ready", true, ["claude", "codex"], true, "An engine is the agent CLI that does the work (Claude Code, Codex, Gemini, OpenCode...).")),
      connStep(st, "forgejo", "Forgejo: API token, SSH key, pinned host key", true, ["forgejo"], false, "Where the server keeps its repos and pushes agent branches."),
      {
        id: "runner",
        title: "Agent runner (agents run as their own user)",
        required: true,
        status: st.fresh ? "todo" : "done",
        detail: st.fresh ? "baton-runner executes every agent as user baton-agent. socket /run/baton-runner.sock missing" : "baton-runner answers.",
        action: st.fresh
          ? { kind: "command", label: "Copy the start command", command: "sudo systemctl enable --now baton-runner.socket baton-runner" }
          : { kind: "go", label: "See running agents", route: "agents" },
      },
      connStep(st, "brain", "Brain vault and Syncthing", false, ["brain", "syncthing"], false, "Agents read the project's brain note."),
      {
        id: "devices",
        title: "Your computers (satellites)",
        required: false,
        status: active.length ? "done" : "optional",
        detail: active.length ? `${active.length} paired, ${active.filter((d) => d.online !== false).length} online now.` : "Pair a computer so its projects, costs and decisions show up here.",
        action: { kind: "add-device", label: "Add device" },
      },
      protectionStep(st),
      connStep(st, "notify", "Notifications (Telegram, Discord, Slack, Mattermost, ntfy, Gotify, Matrix, webhook)", false, ["telegram", "discord", "slack", "mattermost", "ntfy", "gotify", "matrix", "webhook"], true, "A message when a run waits for review."),
      connStep(st, "backup", "Encrypted backups", false, ["backup"], false, "Nightly encrypted copy of the database and credentials."),
      {
        id: "first-run",
        title: "First agent run",
        required: true,
        status: st.fresh ? "todo" : "done",
        detail: st.fresh ? "Add a small item with owner agent and size s, move it to Ready and press Run." : "12 run(s) so far.",
        action: { kind: "go", label: st.fresh ? "Open the board" : "See runs", route: st.fresh ? "board" : "agents" },
      },
    ];
  } else {
    steps = [
      ...(st.sat
        ? [
            {
              id: "server-link",
              title: "Connected to the server",
              required: true,
              status: "done" as const,
              detail: "The server answers this computer's pushes.",
              action: { kind: "go" as const, label: "See the network", route: "network" as const },
            },
          ]
        : []),
      { id: "engine", title: "At least one engine installed and logged in", required: true, status: "done", detail: "On PATH: claude, codex.", action: { kind: "command", label: "Copy the login check", command: "claude -p ok --max-budget-usd 0.05" } },
      { id: "hooks", title: "Claude Code hooks (live agent state, costs)", required: false, status: "done", detail: "Installed.", action: { kind: "command", label: "Copy the install command", command: "baton hooks install" } },
      { id: "track", title: "Projects tracked", required: true, status: "done", detail: "9 tracked.", action: { kind: "go", label: "Choose projects", route: "settings", anchor: "set-new" } },
      {
        id: "dispatch",
        title: "Dispatcher on (agents pick up Ready @agent items)",
        required: false,
        status: "done",
        detail: "On.",
        action: { kind: "go", label: "Open dispatch settings", route: "settings", anchor: "set-dispatch" },
      },
      { id: "first-run", title: "First agent run", required: true, status: "done", detail: "12 run(s) so far.", action: { kind: "go", label: "See runs", route: "agents" } },
    ];
  }
  const req = steps.filter((s) => s.required);
  const done = req.filter((s) => s.status === "done").length;
  return { role: st.server ? "server" : st.sat ? "satellite" : "local", steps, done, total: req.length, complete: done === req.length };
}
