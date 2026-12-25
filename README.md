# Baton

**Give your coding agents a backlog, a budget and a gate they cannot talk their way past.**

Baton runs Claude Code, Codex, Gemini CLI, Antigravity CLI and OpenCode over your git repositories. It takes tasks from a
`BACKLOG.md`, starts the right agent in its own worktree, checks the result itself, and leaves you a branch to merge.
You can be asleep, or on the phone.

- **Checked, not claimed.** Secret scan, linters and tests run outside the agent, on the commits it made. Only the commit
  that was checked can be merged.
- **It stops at your limit.** Caps per run, project, day and month. If the spend cannot be read, nothing starts.
- **Review from your phone.** Telegram shows each finished result with its checks, the AI review and the size of the
  change. With one switch on, you merge it, send it back or revert it there.
- **You stay in charge.** Agents propose decisions, you answer them. Nothing merges on its own unless you switch that on
  for a project.
- **Your tools, your subscription.** Baton starts the agent CLIs you already use, and picks one by task size.
- **One binary, your machine.** Go, a built-in web UI on `127.0.0.1`, plain Markdown and SQLite. No hosted service.

![Today: what needs you, what is running, the week](docs/screenshots/today.png)

**Try it in five minutes:** [docs/quickstart.md](docs/quickstart.md) (macOS and Linux). `baton demo` creates a sample
project and starts no agent; you need no server and no account.

**How is this different from OpenClaw or Hermes Agent?** They are personal assistants that can also code. Baton does only
the coding part. See the [comparison](docs/comparison.md), including what they do better.

## What it is

Baton is one Go binary, `baton`, with a web UI and API on `127.0.0.1`, plus a kit of rules, skills and agent definitions
for Claude Code and Codex. It runs on one computer (role `local`), or on a Linux server (role `server`) with your Mac as a
satellite (role `satellite`). It is single-user: there is one owner. This is an early release (0.3).

On your own computer agents run with your own permissions. The separate user and the network allowlist come with the
server role.

## Features

- **Backlog**: one `BACKLOG.md` per repository, readable and editable from the CLI, the MCP server (for the agents)
  and the web UI. Decisions are explicit `D-` items with options and a recommendation; agents may propose them, only
  the owner answers.
- **Quality gate**: `baton check` runs deterministic checks outside the agent (gitleaks, disabled TLS verification,
  linters, tests) as a git pre-commit hook and on demand. `baton audit` checks projects against the standards and
  proposes backlog items.
- **Cost**: parses Claude Code and Codex usage logs and the usage the other engines report into API-equivalent USD per
  project, tool, model and day. Prices live in `~/.config/baton/prices.toml`.
- **Plan limits**: records the Claude and Codex 5-hour and weekly windows; the dispatcher waits while a tool's window
  is at 90 % or more.
- **Dispatcher**: runs `@agent` backlog items unattended in git worktrees within a daily budget, per-size cost caps and
  timeouts, and leaves a branch for review. Nothing merges without the owner's click unless automatic merging is switched on for the project; transient failures (timeout,
  rate limit, network) are retried once.
- **Engines**: `claude`, `codex`, `gemini`, `antigravity` (experimental) and `opencode`, plus two Claude Code
  provider profiles, `deepseek` and `openrouter`. Routing per backlog size with an ordered fallback list; another
  provider runs only when you list it.
- **Brain**: projects link to notes in a Markdown vault (Obsidian-style); answered decisions and lessons flow back into
  it. Writes take a file lock in a directory shared with your other brain tools, replace files atomically and refuse
  when a sync conflict copy exists.
- **Server and satellite roles**: Baton on a Linux VM behind Cloudflare Access (passkey login), with the Mac sending
  usage, sessions and backlog state. On the server, agents run as a separate user through `baton runner` and hand back
  only a verified git bundle.
- **Guided setup**: the Setup page checks every step from a fresh install to the first agent run, with one button per
  step; connector cards explain where to get each key and take it in a write-only field; Add device pairs a new
  computer with a one-time code.
- **Self-improvement**: a weekly retro proposes changes to the kit as decisions with a metric and a revert condition.
  On the server every finished agent run is also read once by a run without tools, which may propose lessons for the
  vault and, from a solved problem, a skill for the kit; nothing is written until you approve the decision, which
  takes the browser, where its text is shown (`[dispatch] lessons = false` turns it off). An approved skill is
  committed to `kit/skills/` in the server's baton repo; Claude Code and Codex use it only on the Mac, once the commit
  is in the Mac's checkout and `./install.sh` has run there. Agents on the server do not get it. The reader runs on
  Claude without a provider profile; when the route for size s has no such target ready, runs wait unread.
- **Web UI**: a Today page that starts with what needs you, then tasks, projects, activity, automation, knowledge and settings (Projects lists every project by workspace and folder, quiet ones and the Mac's included). The Map view (`#/map`) draws the vault's notes as a graph of their `[[wikilinks]]` (read-only; the archive conversations are off unless toggled, at most 1500 notes, project notes marked, notes iCloud has not downloaded left out and counted; a click shows the note's Status excerpt, never the full body). Settings > Spending edits the agent budget (daily pool, per-run caps, Codex runs per day, optional monthly budget, months counted in `[dispatch] time_zone`, default UTC); Costs shows the Claude and Codex plan limits (5-hour and weekly windows), and the dispatcher waits while a tool's window is at 90 % or more.

## The UI

Screenshots of the mock UI (example data; regenerate with `cd web && BATON_PW_PORT=7469 npm run screenshots`):

| Today | Tasks |
| --- | --- |
| ![Today: what needs you, what is running, the week](docs/screenshots/today.png) | ![Tasks: the backlog by status](docs/screenshots/board.png) |
| **Agents** | **Costs** |
| ![Agents: live sessions and what waits for you](docs/screenshots/agents.png) | ![Costs: spend per project, tool and day](docs/screenshots/costs.png) |

On a phone: [Today](docs/screenshots/mobile-today.png), [Tasks](docs/screenshots/mobile-board.png),
[Agents](docs/screenshots/mobile-agents.png). More pages: [Timeline](docs/screenshots/timeline.png),
[Brain](docs/screenshots/brain.png), [Models](docs/screenshots/models.png), [Routines](docs/screenshots/routines.png),
[Autopilot](docs/screenshots/autopilot.png).

**New task** (or the `/` key) files a task from any page. The menu:

- **Today** (home): what needs you first (sessions waiting, reviews, decisions, proposals), then the projects an agent
  works on now, the week's numbers and live activity. The menu shows how many things wait for you on every page.
- **Ask** (server role): the chat that turns a message into tasks.
- **Tasks**: the backlog of one or all projects by status, with Run, Retry, Move, Decide, Send back, Merge and Discard,
  and a text search. Open an item to write a comment on it: agents read the comments when they next start on that item.
  A comment on a Mac project is written on the Mac and is not shown on the server.
- **Projects**: every tracked project by workspace and folder; "Not in Baton" lists what a scan of this machine found and
  you have not tracked.
- **Activity**
  - Agents: live and recent Claude Code and Codex sessions, what waits for you, the dispatcher and run history. **Log**
    on a run (also in its item's panel) follows the newest output while it runs and shows the end of a finished run;
    credentials are masked. Run history searches the past year's runs by item, title, project, branch and summary. A
    Mac's run keeps its log on the Mac.
  - Timeline: finished items, decisions and spend per day.
  - Costs: spend per project, tool, model and day, the plan-limit windows, and how well agents do over 7, 30 or 90 days:
    outcomes, success rate, time and cost of task runs per project and engine, a weekly trend, and the connections the
    network proxy refused (server role).
- **Automation**: Autopilot (which projects Baton works on and merges by itself, server role) and Routines (scheduled
  report and plan runs, and the built-in ones).
- **Knowledge**: Brain (vault health, note coverage, recent reads and writes) and Map (the notes as a graph).
- **Settings**: General (spending limits, notifications, connectors and devices), Models (engines, credentials, plan
  limits, the routing table) and Setup (the checklist from install to the first agent run).

Every acting CLI command has a button where it belongs; destructive ones ask to confirm with one plain sentence.

## Requirements

- macOS for the `local` and `satellite` roles (the installer registers launchd jobs); Linux (systemd) for the `server`
  role.
- Go 1.27 (`CGO_ENABLED=0`), Node and npm to build the UI, `golangci-lint` for `make check`, `gitleaks` for the secret
  gate.
- Optional: `eslint`, `pip-audit` (their checks are skipped when missing; `baton doctor` reports what is installed).
- At least one engine CLI (Claude Code, Codex, Gemini CLI, Antigravity CLI or OpenCode); a Markdown vault for the brain
  features.

## Install

Release binaries (macOS and Linux, arm64 and amd64) with checksums and an SBOM are on the Releases page; the
[quickstart](docs/quickstart.md) shows how to install and verify one. To build from source: `make ui && make build`.
Upgrade, uninstall and troubleshooting: [docs/quickstart.md](docs/quickstart.md) (sections "Upgrade", "Uninstall", "Troubleshooting").

### A Mac (role `local`)

```sh
./install.sh --dry-run   # show what would change
./install.sh             # build the UI and binary, link the kit, register MCP and hooks, start launchd jobs
```

The installer builds the UI and the binary into `~/.local/bin/baton`, symlinks the kit skills and agents, adds a marked workflow block (`<!-- baton:start -->` ... `<!-- baton:end -->`) to `~/.claude/CLAUDE.md` and `~/.codex/AGENTS.md`, registers the MCP server in Claude Code (user scope) and Codex, and installs two launchd jobs: `com.baton.serve` (the UI) and `com.baton.weekly` (prune, scan, ingest, audit, followups, retro). Existing files are backed up under `~/.local/share/baton/backups` and an install manifest is kept so uninstall is exact. Set `BATON_SKIP_UI=1` or `BATON_SKIP_LAUNCHD=1` to skip those steps and `BATON_BIN_DIR` to change the binary location.

Tell Baton where your repositories are in `~/.config/baton/config.toml`:

```toml
[[roots]]
path = "~/code"
profile = "private"
```

Then:

```sh
baton doctor              # check the installation and tools
baton scan                # discover projects under the roots
baton track <name>        # let Baton touch a project (or: baton track --all-git)
baton init [path]         # BACKLOG.md and the pre-commit hook in a repo
```

Open <http://127.0.0.1:7420>; the Setup page walks through the rest.

### A Linux server (role `server`)

The full runbook is [`deploy/README.md`](deploy/README.md). In short:

1. Run `deploy/bootstrap.sh --timezone <IANA zone>` on the VM as root (service users, permissions, pinned tools,
   Syncthing, systemd units including the agent runner).
2. Fill the `@...@` placeholders of `deploy/config.toml.tmpl` (public host, Cloudflare Access team and AUD, allowed
   email, Forgejo URL). Secrets never go in the config.
3. Put Baton behind a Cloudflare Tunnel (cloudflared) and an Access application; Baton listens on `127.0.0.1` only.
4. Connect Forgejo over SSH (Baton pushes there, never forced).
5. Deploy the binary with `deploy/deploy.sh`, then `baton auth enroll` for a one-time passkey link.
6. Sign in; the Setup page covers engines, connectors, devices, notifications and backups.

A Mac joins as a satellite with Add device (Settings or Setup) and:

```sh
baton satellite join --server https://<host> --code <code>
```

## Run

```sh
baton serve                 # UI and API on http://127.0.0.1:7420 (--port to change)
baton list                  # backlog items across tracked projects
baton add --project acme-api "title"
baton move T-5 doing --project acme-api
baton check --full          # the quality gate
```

Normally `serve` already runs under launchd (Mac) or systemd (server). Baton binds only to `127.0.0.1`: port 7420
for the UI and API, 7421 for the Vite dev server.

## Commands

Run `baton help` for the authoritative list. Backlog:

| Command | Purpose |
| --- | --- |
| `baton list` | list items `[--decisions\|--ready] [--project P] [--json]` |
| `baton add` | add an item `[--decision] [--p N] [--tag t] [--owner agent\|owner] [--size s\|m\|l] "title"` |
| `baton move` | move an item `<ID> <ready\|doing\|review\|blocked\|done> [--note "Key: text"]` |
| `baton decide` | answer a decision `<ID> "answer"` |

Projects and setup:

| Command | Purpose |
| --- | --- |
| `baton scan` | discover projects under the configured roots |
| `baton projects` | list projects `[--new\|--tracked\|--ignored]` |
| `baton track` | track a project `<name\|id>` or `--all-git` |
| `baton ignore` | ignore a project |
| `baton init` | set up `BACKLOG.md`, the pre-commit hook and tracking for a repo |
| `baton serve` | run the web UI and API on 127.0.0.1 `[--port 7420]` |
| `baton auth` | server-role login: `enroll` (one-time passkey link, 10 min), `status`, `reset-totp`, `sessions [--revoke-all]` |
| `baton doctor` | check the installation and tools |
| `baton version` | print the version |

Quality:

| Command | Purpose |
| --- | --- |
| `baton check` | run the gates `[--staged\|--full] [--hook] [--inputs FILE] [path]` (`--inputs`: an agent's `baton-gate`, no state opened) |
| `baton baseline` | record current linter findings so only new ones fail |
| `baton audit` | check projects against the standards `[--project X \| --all] [--dry-run]` |
| `baton proposals` | list open audit proposals |
| `baton accept` | accept an audit proposal into the backlog |
| `baton dismiss` | dismiss an audit proposal |

Agents and review:

| Command | Purpose |
| --- | --- |
| `baton dispatch` | dispatcher control: `status [--json]`, `pause`, `resume`, `tick` |
| `baton drain` | `on`, `off`, `status`: stop new agent runs while a deploy waits for the running ones (`status` prints `drain=on running=N`; `deploy/deploy.sh` uses it) |
| `baton breaker` | `status`, `reset`: the failure circuit breaker (3 failures in a row skip a project for an hour; infrastructure failures across projects stop every start until a probe succeeds or you reset it) |
| `baton routines` | `spread [--yes <digest>]`: plan routines that start at the same time on a common day move to free spread times between 06:00 and 09:55 (the preview prints its digest; `--yes <digest>` applies exactly that preview and sends the Telegram alert; the Routines view has the same button) |
| `baton egress` | `list`, `check [--proxy URL] [host...]`: the agents' network allowlist of the server role and a check that each host answers through the proxy |
| `baton run` | run one backlog item with an agent now `<project> <ID>`; `--retry` moves a Blocked item back to Ready and runs it (transient failures are retried once automatically) |
| `baton review` | show an agent run `<project> <ID> [--diff]` |
| `baton sendback` | send a run back with feedback |
| `baton merge` | merge a reviewed agent branch locally (never pushes); only the commit its gate passed on, `--ungated <sha>` for a run gated before T-69 |
| `baton discard` | discard an agent branch, item moves to Blocked |
| `baton satellite` | server: `pair <name>`, `devices`, `revoke <id>`; Mac: `join --server URL --code CODE` (one-time code from Add device in the server's UI) or `join` (device token on stdin), `access` (Cloudflare Access service token: client id and secret on stdin, one per line), `backfill [--dry-run] [--since YYYY-MM-DD]` (send the Mac's history to the server once) |
| `baton home` | `status`; `move <project> [--create] [--yes]` (Mac: preview, then push to Forgejo and hand the project to the server; adopts the project's existing repo when its remote is in an adopted org, `--create` makes a new `baton/` repo instead); `rekey <project\|key> <owner/repo> [--yes]` (server: re-point a server-homed project to another repo); `adopt <owner/repo> [--yes]` (server: home an existing Forgejo repo that has no copy on the Mac); `cancel [<repo>]` (server: list or cancel a home move a Mac left pending); `upload <work-project> on\|off` |
| `baton runner` | server role only, as user `baton-agent` (`baton-runner.service`): runs the agents `baton serve` sends over its socket `[--config /etc/baton-runner/config.toml]` |
| `baton plugin-host` | server role only, started by systemd (`baton-plugin@N.service`), never by hand: runs one plugin in its sandbox ([docs/plugins.md](docs/plugins.md)) |

Cost, brain and self-improvement:

| Command | Purpose |
| --- | --- |
| `baton backup` | encrypted backup of state and credentials for the VM `--to <backup repo clone> [--keep 14] [--no-push]` (see `deploy/README.md`) |
| `baton alert` | record a problem and notify, for systemd `OnFailure=` `--unit NAME [--message TEXT] [--clear]`; the health strip shows it until `baton health` finds the unit healthy (see `deploy/README.md`, Alerts) |
| `baton notify` | send a one-off message to the owner (Telegram in the server role, a macOS notification otherwise) `--message TEXT\|-` (`-` reads stdin; 500 characters at most, the Telegram limit, newlines only as control characters); records a `notify` event, raises no alert; exit 0 sent, 1 not sent, 2 bad input. |
| `baton health` | server role: check the units, disk, backup age and local `/healthz`, alert only when a problem appears or clears `[--dry-run]` (`baton-health.timer`, every 5 minutes) |
| `baton prune` | apply `[retention]` (weekly job, also on the Mac): delete events and brain events older than `event_days` (default 90), fold `usage` rows older than `usage_rollup_days` (30) into daily rows, delete old `gate_runs`, sessions and acknowledged satellite commands, cap the satellite outbox at `outbox_max`; then compact the database `[--days N]`. On a satellite only usage already sent to the server is folded |
| `baton cost` | cost report `[--since 7d] [--by project\|model\|tool\|day] [--top N] [--json]` |
| `baton ingest` | read new Claude Code and Codex usage |
| `baton brain` | `link <project> [note]`, `status <project>`, `autolink` |
| `baton retro` | weekly retrospective `[--dry-run] [--no-agent]` |
| `baton apply` | approve and apply a retro proposal |
| `baton revert` | undo one applied change |
| `baton followups` | check applied proposals after 14 days, propose reverts when worse |

Integration (called by the tools, rarely by hand):

| Command | Purpose |
| --- | --- |
| `baton mcp` | MCP server on stdin/stdout for Claude Code and Codex |
| `baton hook` | record a Claude Code hook event from stdin |
| `baton hooks` | manage baton's Claude Code hooks: `install`, `uninstall`, `status`; `install` also sets `statusLine` to `baton statusline` and keeps the previous one, `uninstall` restores it |
| `baton statusline` | Claude Code status line: records the plan limits (5-hour and weekly windows) from stdin, then runs the previous status line command with the same input and passes its output through |
| `baton connector` | external connections: `list [--json]`, `set <name>` (secret read from stdin, hidden on a terminal; never an argument; in the server role also the write-only field on the connector card), `config <name> key=value...`, `test <name>` |

## Configuration

[`config.example.toml`](config.example.toml) lists every key with its default and what it does (generated from the
configuration structs by `make example-config`; a test keeps it in sync). Copy it to `~/.config/baton/config.toml` and
uncomment what you change.

User config is `~/.config/baton/config.toml` (roots with their standards profile, excludes, `vault_path`, `data_dir`, `port`, per-role `[models]`, `retro_day`, `retro_time`, `retro_branch`, and the `[dispatch]` limits: enabled, daily USD budget, concurrency, per-size caps and timeouts). Model prices are in `~/.config/baton/prices.toml`. State, logs and agent worktrees live in `~/.local/share/baton`. `[git] name` and `email` are the identity of the commits Baton makes itself (merge, bookkeeping, retro and VM agent commits) in a repo that sets no `user.name`/`user.email` of its own; both or neither, a repo's own identity wins, a `[[git.name_rule]]` forces the commit name for the repos it matches, and without an identity such a commit fails naming these keys. The server role requires both (its repos have none), and `baton serve` refuses to start without them. The full field list is in `internal/config/config.go`. Server role: `[server] forgejo_adopt_owners = ["home", "team"]` lists other Forgejo organisations whose existing repos a home move adopts (default empty = off; see "Adopting existing Forgejo repos" below).

## Engines

| Engine / profile | Binary | Credential | Set with |
|---|---|---|---|
| `claude` | `claude` (Claude Code) | Claude Code's own login; on a server a token from `claude setup-token` | `claude`; server: Claude connector card |
| `codex` | `codex` | Codex login | `codex login`; server: `codex login --device-auth` for the runner (deploy/README.md) |
| `gemini` | `gemini` (Gemini CLI) | `gemini-api-key`, or Login with Google (Mac only) | `baton connector set gemini`, or `gemini` |
| `antigravity` (experimental) | `agy` | its own login (Mac), `gemini-api-key` (server) | `agy login`, or `baton connector set gemini` |
| `opencode` | `opencode` | the key of the provider in the model id (`google/`, `deepseek/`, `openrouter/`) | `baton connector set <provider>` |
| `deepseek` profile | `claude` | `deepseek-api-key` | `baton connector set deepseek` |
| `openrouter` profile | `claude` | `openrouter-api-key` | `baton connector set openrouter` |

The Models view shows each engine's state and holds the routing table: per size (s, m, l) and role an engine,
profile and model, then an ordered fallback list. An item tagged `#security`, `#data`, `#prod`, `#arch` or `#design`
takes the l route; `#codex` runs on Codex. Without a stored table Baton uses Claude Code with the `[models]` config.

Each run gets only the credential of its own engine and profile. A repository cannot redirect a key: Claude Code
profile runs load only user settings, Gemini CLI and Antigravity get the official endpoints pinned, OpenCode runs
without project config. Gemini CLI and Antigravity report usage only at the end, so the dispatcher uses them only
after you set a spend limit on the key at the provider and record it in Models.

## Configuration

`~/.config/baton/config.toml` (all keys optional in the `local` role; `internal/config/config.go` has the full list):

| Key | Default | Meaning |
|---|---|---|
| `role` | `"local"` | `local`, `server` or `satellite` |
| `[[roots]]` `path`, `profile` | `~/code`, `"private"` | folders scanned for projects and their standards profile |
| `excludes` | build and backup globs | base-name globs never treated as projects (added to the defaults) |
| `work_profile_name` | `"work"` | projects of this root profile stay on the satellite, send only day totals unless uploads are on, and cannot move to the server |
| `restricted_terms` | none | words that keep a note, project name or text out of Telegram, the chat model, the daily digest, routine messages, agent brain tools and new project names (case-insensitive; at least 2 characters). A configured `work_profile_name` is a restricted term of its own |
| `owner_handle` | `"owner"` | the `@handle` Baton writes for items owned by you; any `@handle` other than `@agent` marks an item for a person |
| `vault_path` | `~/Documents/Brain` | the Markdown vault |
| `vault_name` | base name of `vault_path` | the vault name in `obsidian://` links |
| `brain_lock_dir` | `~/.cache/baton/brain-locks` | lock directory shared with other tools that write the vault |
| `baton_repo` | `~/code/baton` | this repository, where retro applies approved kit changes |
| `data_dir` | `~/.local/share/baton` | state, logs and agent worktrees |
| `port` | `7420` | UI and API port on `127.0.0.1` |
| `[models]` | | model per agent role |
| `[dispatch]` | | `enabled`, `daily_usd`, `concurrency`, `per_project`, `cap_usd`, `timeout_min`, `notify` |
| `[dispatch] time_zone` | the host's own zone (`TZ`, `/etc/localtime`), else `"UTC"` | IANA zone the monthly budget counts months in; use the same on server and satellite (a satellite follows the server's) |
| `[engines]` | | `bins` (engine id = binary), `antigravity_pty`, `antigravity_idle_min`, `antigravity_hard_min` |
| `[[git.name_rule]]` | none | `match` (a project name) and `name`: commits in a repo whose path has a component equal to `match`, an `owner@name` server clone owned by `match`, or a name that is `match` or starts with `match` and `-`, `_` or `.`, use the commit name `name`, whatever the repo or `[git]` says |
| `[[audit.identity]]` | none | git identity rules: `profile`, `path_contains`, `email`, `not_email`, `name`; the audit proposes fixing a repo's git identity when a rule matches |
| `[server]`, `[satellite]` | | role settings, see `deploy/config.toml.tmpl` |

A work profile that is not named (`work_profile_name` unset) is still protected: every project whose profile is not `private` is
treated as a work project, so a forgotten key hides too much and never too little. Name your work profile and add the employer's
name to `restricted_terms` to keep notes and texts that mention it out of the places listed above.

Upgrading an installation that has run before: a database that predates `work_profile_name` (data stored, no marker), or whose
marker names a work profile other than the default, makes `baton serve` and every acting command refuse to start unless
`work_profile_name` is set in the config file. The error names `docs/upgrade-0.x.md` and lists the keys an older installation
relied on. Nothing is guessed and nothing is renamed: setting the key to the stored name changes nothing, setting a different
one rewrites the stored profile of every project and the `<name>-<n>` pseudonyms once (`baton serve` and the other commands that
open the state database), keeping the newer row where a satellite already reports under the new name. Once the marker is
written it is sticky: a later config that drops the key is refused too. `baton doctor` still runs and shows why. Keep the same
name on the server and every satellite, and let a satellite's outbox drain before renaming (queued pseudonyms keep their old
name until the next export).

A scan never turns a work project into a non-work one: when a root now carries another profile, the stored work profile is kept
and the start, `baton doctor` and (server role) an ops alert say so; `baton profile <project> <profile> --yes` is the deliberate
way. Projects that no `[[roots]]` entry covers any more (the built-in root is only `~/code`) are never untracked, never reported
as removed and keep their pseudonyms; a scan simply does not refresh them, and the same warnings name them and the `[[roots]]`
lines to add. The start also warns when the vault folder is missing in a non-local role, when an older shared lock folder
under `~/.cache` (from tools that predate Baton's own lock folder) exists while `brain_lock_dir` is unset, when backlogs carry owners other than `@agent` while
`owner_handle` is unset, when recent commits were authored under a name Baton would not use (a missing `[[git.name_rule]]`), and when `baton_repo` is unset and the default is not a folder. The checks run once at start and again, in the background, when the config file changes or hourly; a Mac does not re-walk its roots every export. `baton check` still runs when the state is refused and prints the reason as a warning.
What reaches Telegram or the health strip is generic ("run baton doctor"); the details are in the log and in `baton doctor`. A
Mac sends only the names of its problems to the server.

Example identity rule:

```toml
[[audit.identity]]
profile = "work"
email = "you@example.com"
```

Example restrictions and a commit name rule:

```toml
work_profile_name = "acme"
restricted_terms = ["acme", "acme-internal"]

[[git.name_rule]]
match = "client-site"
name = "Client Team"
```

## Safety

- Every role binds `127.0.0.1` only; on a server, cloudflared reaches Baton locally.
- Secrets are entered through `baton connector set` (stdin) or a write-only field on a connector card, and stored
  only in the credentials store (files with mode 0600, or the macOS Keychain); never in SQLite, logs, events, argv or
  a response. Every change is audited without the value.
- Server: Cloudflare Access in front, then a passkey session (TOTP as a fallback). Secret changes need a passkey
  session and send an alert. A satellite's device token can sync and proxy backlog edits but can never start a run.
- Server: agents run as user `baton-agent`, started by `baton runner` over a unix socket, with no access to Baton's
  secrets, config or database; Baton takes their work only as a verified git bundle holding the run branch.
- Each engine run gets only its own credential; a profile never sees the Claude token, and Claude never the provider
  keys.
- On the Mac, Baton never pushes, except the one push of `baton home move` after you confirm its preview. It commits
  in a project only when you click Merge on a reviewed agent branch.
- On the server, Baton pushes only to the Forgejo remote over SSH, never forced.
- The UI accepts writes only from its own origin with JSON bodies.

Stage 3 runs Baton on a VM behind Cloudflare Access or its own passkey login (role `server`, see "Identity" below), with the Mac as a satellite (role `satellite`) that
pushes usage, sessions and backlog state and proxies the backlog of server-homed projects. Projects move to the server
with `baton home move`; the server syncs them with Forgejo over SSH. Work-profile projects send only daily totals unless
`baton home upload <project> on`. The role is `role` in `config.toml`; the default, `local`, is the single-Mac setup above.
With `[satellite] headless = true` the Mac's `baton serve` opens no UI (use the server's); its dispatcher, ingest and
sync keep running, so agents for Mac-homed projects still run locally.
On the server, agents never run inside Baton: `baton runner` (user `baton-agent`, no access to Baton's secrets,
config or DB) clones the project, runs the agent and the gate, and returns a git bundle; Baton imports only the
run branch (`server.agent_home`, `server.runner_socket`, `server.baton_user`).
Every run and session shows where it runs (`VM` or the satellite's name); the top bar shows each satellite
("Mac: online, seen 12 s ago" / "offline since 02:40") and the VM agent runner, and on the Mac the link to the server.
The server's Board, project cards and Needs you also list the Mac's projects from what it sent; actions on them
(answer, move, run, merge, send back, discard, pause the Mac's dispatcher) are queued as satellite commands and
show queued / applied / failed. A Mac run's review on the server shows only file names, line counts and checks;
the diff stays on the Mac. The spending limits set on the server apply to the Mac's runs too (one pool).
The Projects view on the server also changes where a Mac project lives, so a headless Mac needs no UI of its own: "Move to
the server" asks the Mac for its preview (`home_preview`), shows it like the Mac's own, and moves on confirmation
(`home_move`, carrying the preview's digest; the Mac re-checks it and refuses a changed project); "Stop copying" turns a
work project's uploads off (`upload`). These commands are queued from your browser session only, need the Mac online
(a few seconds, it polls every 15 s) and are dropped after 10 minutes if the Mac never takes them. A move takes a private
project off the Mac, so it needs a session signed in with a passkey (a TOTP or recovery-code session is refused) and sends
you a Telegram alert when it is queued. The Mac runs a move in the background (it can push for a while), the row shows
"running on the Mac" meanwhile, and "Stop waiting" stops only the waiting: the Mac may still do it. A work project the
server knows only as `<work>-N` offers nothing there, and copying is turned on on the Mac only.
Setting up the VM, Cloudflare, Forgejo, Syncthing, the satellite and backups: `deploy/README.md`; after `baton auth enroll`
the Setup page walks through the rest. A new computer joins with Add device (Settings or Setup): a one-time code valid
10 minutes and `baton satellite join --server https://<host> --code <code>`.

### Identity: Cloudflare Access or Baton's own passkey login (T-54)

`[server] identity` says who vouches for the browser. `"access"` (the default when `access_team`/`access_aud` are
set) keeps Cloudflare Access in front: every request needs the Access assertion, then a Baton session (passkey, or an
authenticator or recovery code). `"passkey"` runs without Cloudflare: Baton is its own identity provider behind any
TLS reverse proxy or `tailscale serve`, and every request but `/healthz`, the login page and the satellite routes needs
a Baton session. In passkey mode:

- Sign-in is a passkey. Authenticator (TOTP) codes do not sign in (six digits are too little without Access in front);
  recovery codes still do, with the narrower powers they always had (no connector, device, authority, passkey or
  recovery-code changes, never the step-up). A lost passkey is replaced with `baton auth enroll` on the server, as on day one.
- The lockout (5 failed codes in 15 minutes) applies to recovery codes only: a passkey cannot be guessed, so failed
  passkey prompts do not count and a stranger trying codes cannot lock the owner's passkey out. Anyone on the internet
  can trigger that lockout, so its Telegram alert goes out at most once an hour and counts the lockouts in between;
  rate-limit `/auth/*` per client at the proxy if it gets noisy.
- `allowed_email` is only the owner's name in audit entries and alerts; leave every `access_*` key out (mixing is
  refused). `public_host` must be a bare DNS name (the passkey origin is `https://<public_host>`).
- The satellite authenticates with its device token alone (`baton satellite join` as usual; `baton satellite access`
  is not needed).
- Baton still binds only 127.0.0.1 and trusts no forwarding header. `[server] trusted_proxy = "127.0.0.1"` makes it log
  the client address from the proxy's `X-Forwarded-For` in failed sign-ins and lockouts, and at Debug level in requests
  refused for want of a session (log lines only, never a decision).

In both modes:

- Adding or removing a passkey and replacing the recovery codes need a session signed in with a passkey that
  confirmed it within the last 5 minutes (the browser asks for the passkey again). A recovery-code or TOTP session
  cannot change who can sign in; "Sign out everywhere" works from any session and never removes a passkey.
- A sign-in with a recovery code, every passkey added or removed and new recovery codes send a Telegram alert. The
  last passkey cannot be removed; add another first.
- A passkey login keeps no state on the server: its challenge travels in a signed `__Host-baton-login` cookie valid
  for 5 minutes and used once, so a flood of login attempts cannot push the owner's login out.

What the internet reaches in passkey mode (everything else needs a session):

- `GET /healthz` (ok or not ok, nothing else), `GET /login` and the page assets.
- `/auth/*`: `GET /auth/me`, `POST /auth/passkey/begin|finish`, `POST /auth/recovery`, `POST /auth/totp` (always
  refused), `POST /auth/logout`, the one-time enrolment link `/auth/enroll/<token>` (`GET`, `POST .../begin|finish`);
  the session routes (`/auth/stepup/*`, `/auth/passkey/register/*`, `/auth/passkey/<id>/remove`,
  `/auth/recovery/regenerate`, `/auth/logout-all`) answer 401 without a session.
- `/api/sat/*` with a device token; `POST /api/sat/pair` with a pairing code (10 characters, valid 10 minutes, once).
  Its failure limit is global, so a stranger guessing codes can block pairing for 15 minutes but not guess one.
- The enrolment token is in the URL path, so it appears in the proxy's access log. It works once and for 10 minutes;
  keep that log private or exclude `/auth/enroll/` from it.
- On a host where agents run unattended (the server role), agents reach Baton's login surface over localhost like
  anyone on the internet reaches it through the proxy: they cannot sign in without the passkey, but they can try codes
  and trigger the lockout. Behind Cloudflare Access they cannot pass Access at all; that is the difference to weigh.

The proxy must pass the Host header through, end TLS and not buffer the event stream:

```
# Caddy
baton.example.com {
	reverse_proxy 127.0.0.1:7420
}

# nginx (inside the server block for baton.example.com, with TLS configured)
location / {
	proxy_pass http://127.0.0.1:7420;
	proxy_set_header Host $host;
	proxy_set_header X-Forwarded-For $remote_addr;
	proxy_buffering off;
	proxy_read_timeout 1h;
}

# tailscale serve (tailnet only; public_host = "<machine>.<tailnet>.ts.net")
tailscale serve --bg --https=443 http://127.0.0.1:7420
```

### Reviewing a run in Forgejo

Off by default. With `[server] forgejo_pulls = true` every run branch in review gets a pull request on Forgejo within
one sync round. Turning it on opens one for every run that is already in review, and whatever reacts to pull requests
there (webhooks, `on: pull_request` workflows) starts reacting.

With your login in `[server] forgejo_reviewers` (default empty: pull requests are opened, nothing is read back), submit
a review as **Request changes**: the item goes back to Ready with the review text and that review's line comments as its
send-back note, and the next run continues on the same branch and pull request. The text instructs an agent without any
further check in Baton, and on Forgejo people with write access to the repo may be able to edit someone else's comment
(not verified), so list reviewers only for repos where you trust everyone who can write.

- Only *Request changes* sends back. A *Comment* review, a single line comment, a plain conversation comment and an
  approval do not, and editing a text that was already read changes nothing.
- A reviewer's latest verdict counts: a later approval or a dismissed review cancels the request. A review written on
  an earlier commit than the run's is not sent back.
- The login of Baton's own token is never a reviewer (the token needs `read:user` to tell which login that is).
- A note holds 6000 characters; it ends with how many more comments are in the pull request.
- While a reviewer's request is open, or the pull request cannot be read, the autopilot does not merge the run. Your own
  Merge and *Merge all approved* in Baton are not held by it.
- After a new commit, a reply on an old review thread is not read: submit a new *Request changes*.
- Setting `forgejo_pulls` back to false closes nothing: Baton stops contacting Forgejo about pull requests, so close the
  open ones there.

The pull request is closed when its run is merged or discarded. Merge in Baton, not in Forgejo: a merge in Forgejo skips
the gates and leaves the item in review.

### Adopting existing Forgejo repos

Many projects already live in other Forgejo organisations (imported repos that other bots read and open PRs in). With
`[server] forgejo_adopt_owners = ["home", ...]` a home move does not create a duplicate in `baton`: when a git remote
of the project (any name) points at the server's Forgejo host and its owner is one of those orgs, the preview says
"adopt existing repo owner/name" and the project is homed on that repo. Nothing is created; the server looks the repo
up with the bot token and refuses a missing or archived repo and one the bot cannot push to. The Mac pushes `main`
and its non-`baton/` branches atomically and never forced; a diverged repo makes the push fail, nothing is marked
homed and the message says to reconcile `main` first. `baton home move <project> --create` (or "Create a new repo
instead" in the UI) forces the old behaviour. The key is `<owner>/<name>`; the server clone lives in
`repos/<owner>@<name>` (clones of `baton/<name>` keep `repos/<name>`, one path component for the runner). A request
can name only an owner from the list; device tokens never name an arbitrary owner or URL.

A project already homed as `baton/<x>` moves with `baton home rekey <project|baton/x> <owner/repo> [--yes]` on the
server (user `baton`, previews without `--yes`): the target must exist, not be archived and accept the bot's push;
`main` must fast-forward one way or the other (a diverged `main` is refused and the divergence printed); `main` and
non-`baton/` branches are pushed without force; the clone's `forgejo` remote, `project_keys`, `project_home` and queued
commands switch to the new key in one transaction with an audit event. The old `baton/` repo is archived (never
deleted) only when the bot is admin there; as a Write member it is not, so the command prints the manual step. The Mac
learns the new key from its next poll and re-points its own `forgejo` remote to the URL the server sends (only a URL on
the server's own Forgejo host; if that fails the Mac keeps the old key, logs it and retries on the next poll, and its
commands are not held up). `baton/*` review branches of server runs reach an adopted repo through the sync loop (agent
branch pushes), like any other repo. `rekey` takes no lock against `baton serve`: if `git remote set-url` fails on
`config.lock` because a sync was running, just run it again (it is safe to repeat). `rekey` is
CLI-only (it runs on the server, as user `baton`, and changes a remote repo; see the engines-and-setup design).

#### Base branch and adopting a repo without a Mac copy (T-49)

Every server-homed project has a base branch, stored with its home (`project_home.base_branch`, default `main`). It is
the branch the server clone is on, agent runs are cut from, Merge lands on and pushes, bookkeeping commits go to and
`rekey` compares. Repos Baton creates use `main`; an adopted repo uses the default branch Forgejo reports
(`dev`, `server-production-state`, ...). A clone found on any other branch (an old `master` line) is refused by sync,
push, run and bookkeeping; Baton never creates, renames or deletes a branch upstream. The Mac's `home move` of an
existing repo also follows that default branch instead of insisting on `main`.

`baton home adopt <owner/repo> [--yes]` (on the server, user `baton`) homes an existing repo of an owner in
`forgejo_adopt_owners` (or the create owner) that the Mac holds no copy of. Without `--yes` it previews: the base
branch, the clone path, whether the bot may push to it, protection, and the BACKLOG.md plan; with `--yes` it clones the
base branch, registers the project with its agents held and writes an audit event. It refuses a repo whose owner or
name mentions the work profile or a restricted term, a name that matches a work project on the Mac or the server, a repo already homed, a missing,
archived, empty or read-only repo. In the browser, Projects has "Adopt a repo" (server role; the preview is open to
your session, applying needs a passkey session, never TOTP or a recovery code, and the preview's digest). If the repo
has no BACKLOG.md it is created only as the first bookkeeping commit on the base branch; when the bot cannot push there
(protected default branch) nothing is pushed: the preview says so, the file and Baton's bookkeeping commits stay local on the
VM, the sync shows "the bot cannot push to <base>" until the bot may push or the file is merged by hand, and agent branches
carry the local BACKLOG.md commit. If the base branch ever disappears from Forgejo, Baton never recreates it: the project's
sync pauses with the reason and you get an alert.

The work-profile check refuses names that mention the work profile or a restricted term and names matching a work project the server or the Mac (uploads on)
reports; a Mac work project with uploads off is only a pseudonym on the server, so `forgejo_adopt_owners` is the real
control: list only organisations without work repos. A home move a Mac left half-done blocks the same repo for an hour;
`baton home cancel [<repo>]` (or Cancel in the Projects view) lists and cancels such pending moves, and an adoption replaces
one older than an hour. A Mac `home move` into an adopted repo pushes only its base branch.

## Scheduled tasks and reminders

In the browser's Ask or in Telegram, these are read by Baton itself (no model, no cost), in English or Czech:

- `run T-5 at 02:00`, `run T-5 tomorrow 14:00`, `project: run T-5 in 2 hours` (`spusť T-5 ve 02:00`)
- `remind me Friday to renew the certificate` (`připomeň mi v pátek ve 14 ...`)

Times are in `[dispatch] time_zone`: `14:00`, `5pm`, `2:00 pm`, `ve 14`, `tomorrow`, `next Friday`, `příští pátek`,
`in an hour`, `za týden`, `2026-12-31 18:00`. A time alone means its next occurrence, a day alone means 09:00. Put one
clear time first; when the message could mean another time (`tomorrow evening`, `the report due Friday`), Baton asks
instead of guessing. The item panel has the same two actions, and the Routines view lists the pending reminders, where
they can be cancelled.

A start time is a `Start-at:` line under the task: the dispatcher does not start it earlier, and for 24 hours from that
time puts it first in the queue (after that it waits its turn by priority like any task). It is not a promise to start
at that minute (budget, concurrency, the pause, a held project and unreviewed runs still apply) and it grants nothing:
a task that only starts when you press Run (`#held`, `#security`, `#prod`, `#needs-*`, or not `@agent` in Ready) is
refused. Pressing Run in the browser ignores and removes the start time; Telegram `/run` refuses a task scheduled for
later. Telegram can move a start time later, never earlier. A line Baton cannot read as a time holds the task.

Reminders are sent by the server (Telegram and the other notification channels) or a local Baton (macOS
notification), whatever the notification switch and quiet hours say. One is refused when nothing could deliver it, and
a failed send is retried (after 30 seconds, then twice as long each time, at most hourly) while the Routines view shows
it as overdue. A late one says when it was due. One about a work project says only that a reminder is due; the Routines
view shows the text of the reminders sent in the last week. A satellite neither sends reminders nor sets start times.

## Ask (server role)

**History** lists past conversations, searches their messages and goes on with one; the conversation in Telegram stays
in Telegram. `/new` starts a conversation. The Model picker or `/model opus <text>` (haiku, sonnet, opus) chooses the
model of a message, under the same per-call and daily cap. The UI can be installed as an app from the browser's menu (it has
no offline mode and no push messages yet).

`#/ask` is the one chat, second in the menu and on the phone's bottom bar. You write what you want; Baton picks the
project (or you name it with `project:` in front of the text, or with the picker beside the input) and answers with a
proposal card: the project, up to 3 tasks with editable titles, and `File`, `File and run`, change project or
`Dismiss`. A message that fits no project proposes a new one: an editable name, a summary and a first task, and
`Create` makes the private Forgejo repo `baton/<name>`, a working copy under the server's repos directory, a first
commit (README.md, AGENTS.md, CLAUDE.md, BACKLOG.md with the tasks) pushed to `main` over SSH (never forced), tracks it
as a server-homed project and writes a stub brain note. A project also answers to the title of its brain note (front matter `title:` or its `# ` heading) and the heading of its README ("Garden House" for `cabin-notes`;
case and diacritics do not matter; generic headings such as Status, Notes or README never count), and a new project may not take an existing one's name. If the model's answer is
unusable Baton asks it once more, then says why in your language instead of a general apology. Sending a message files nothing; `File and run` and `Create`
ask first, in one sentence. The Mac's projects are offered too: their tasks are queued for the Mac (`add` command, a
Mac on an older build answers "refused"), and they cannot be started from the card. Tasks after the first of a
sequence get `After T-N` in their body, so they wait.

A question about a project's code that the chat cannot answer from its data ("is X built in Y") becomes an
**Investigation** card: **Investigate** (asks first, in one sentence) starts a read-only agent run in a copy of the
project (no item, no gate, no merge, no push; up to `[orchestrator] investigate_usd`, default $1) and its answer appears
in the chat a few minutes later. Telegram offers it only while "Tasks from Telegram may start on their
own" is on, a server project whose agents are allowed, as a card with an **Investigate** button (your tap starts it),
and its answer is sent to the chat. The model is `[orchestrator] investigate_model` (default `sonnet`).

Each message is one `claude -p` call, two when the first answer was unusable and the daily cap has room for a retry
(`[orchestrator] model`, `per_message_usd` is the most one call may cost, not one message, `daily_usd`; defaults sonnet, 0.20,
5.00) with no tools and no MCP. The prompt holds the system rules, a catalogue of the writable projects (name, type,
status, up to 5 open titles; at most ~32 000 characters, shrinking the catalogue first), the last 10 turns, up to 6
vault note excerpts matched by keywords, and the message, all of it as quoted data. Work projects are kept out in four ways:
projects that send only totals (`<work>-N`) are never listed and a `<work>-N:` prefix is refused; a vault note that
mentions a restricted term (the work profile name when configured, and `restricted_terms`) anywhere (path, frontmatter or body) is never excerpted; a project's own note contributes its Status
only when that text does not mention a restricted term; and a new project's name cannot start with the work profile name or a restricted term. The filter matches those words only, so a note that names a work project without one of them is not caught. The model's answer
must be one JSON object that validates strictly; project ids must be in the catalogue. A model that cannot be reached,
or a daily limit that is reached (spent today plus what running calls may still spend; at most 2 calls run at once),
files the message as typed under the project you named (or an exact project name found in the text), marked "rules".
An answer that is not valid JSON gives no proposal: "I could not understand that, try rephrasing". The call's cost
shows in the Costs view (as unassigned, from the transcript ingest, like `baton retro`) and in the chat's "Today $x of
$y" line, which sums the cost of each answer.
Routes (the owner's browser session, exactly like the Run button; device tokens and satellites get 403; other roles 404): `GET /api/ask`, `POST /api/ask/messages`,
`POST /api/ask/messages/{id}/apply`, `POST /api/ask/clear`. A card is claimed in the database before anything is
filed, so a double click, two tabs or a retry never file twice; a card left "applying" by a crash is not retried
(look at the Board). Creating a project never writes into a directory or repo that is not its own earlier,
unfinished attempt (one commit with this create's message, nothing else), and a create that pushed but did not
register is finished by trying again. New projects start with agents held; allow them on the Projects page. Branch
protection on the new repo is only checked (the bot is not admin): the card warns when `main` is unprotected.

## Other notification channels (server role)

Besides Telegram, Baton can send its messages to Discord, Slack, Mattermost, ntfy, Gotify, Matrix and any address that takes a JSON POST
(Home Assistant, n8n, a script of yours). Set up as many as you like in Setup; each has its own card with the steps and
a test button. They get the notifications Telegram gets, security alerts included, so use private channels; the switches
on the Telegram card and `/quiet` apply to them too. Answers to questions you ask in Telegram stay there, and so do its
buttons. One failing channel does not stop the others, and Baton tries it again a few times (until a restart).

These channels only send: nothing written there reaches Baton, so none can start, approve or change work. A message that
names a work project or a restricted term is replaced there by "Open Baton to read it". Names match anywhere in the text, so a work project called "web" hides
more than its own messages.

## Telegram (server role)

The telegram connector (Setup, Telegram card: bot token and chat) is a two-way chat with Baton, from your phone.
Baton reads the bot by long polling (`getUpdates`; no webhook, nothing is exposed) and obeys only the configured chat
and, in a group, only the user who sent the one-time word when the chat was picked; every other update is ignored, never
answered and counted on the card ("Ignored: N"). The bot token never reaches a log, an error or a command line.
Forwarded messages are dropped (their text is not yours), like edits. In a group every member sees Baton's replies, so use
a private chat for anything you would not show them. Mac command results for a work project, a project the Mac has not
reported or a device-wide command reach Telegram only as "done", "refused" or "error"; an error of a private project
goes without its text (it may name paths), which the browser shows.

- Write a message: it goes to the orchestrator with its own thread and `[telegram] model` (default `sonnet`), answers in
  at most 500 characters (in Czech when you write Czech, buttons and confirmations too; it also sees up to 3 short brain
  notes; it remembers only the last messages of the chat and keeps no standing instructions; what it says it can do is
  read from your switches for every message), and either answers a status question from facts Baton already has (open
  items, runs going now, the last 24 hours, review, blocked, decisions, the autopilot, dispatcher and breaker state, the
  budget, routines, Mac online; no tools), looks one thing up first (projects by part of the name, a project's items, recent runs,
  brain notes), offers a read-only investigation run (an **Investigate** button, while the autostart switch is on), or proposes tasks with buttons **File**, **Change
  project** and **Dismiss**. The calls share Ask's per-call and daily cap (a message may take two calls). Work projects and notes that mention a restricted term
  are never offered or quoted there (work-profile projects show only as a count); private Mac projects are offered and a
  task for one is queued held as an `add_held` command: the reply says it appears when the Mac is online.
- `/add <project>: <title>` files a task at once, `/status` answers without the model, `/new` starts a new
  conversation, `/help`.
- A task filed from Telegram is **held** (`#held`): the dispatcher never starts it; the Board says "Filed from
  Telegram, press Run", and only your browser session starts it (starting a run removes the tag), unless you gave Telegram
  authority in advance with the switches of the Autopilot view (below). There is no File and run, no decision and no
  merge by hand from Telegram except through Reviews below; Create project exists only while "Telegram may create projects" is on. The reply links to
  the card in the browser.
- **Reviews**: `/review`, or **Review one by one** on the summary, shows the results that wait for you as cards: what the
  checks and the AI review said, the size of the change and the agent's summary, with **Changes** (file names and line
  counts, never code), **Open** and **Next**. With "Reviews from Telegram" on (same card, off by default; turning it on
  takes a fresh passkey check and a user recorded with the chat, turning it off only your identity, and `/stop` turns it
  off) a card also has **Merge** (a second tap within 2 minutes, at most 20 a day, only what *Merge all approved* would
  take, with **Revert** afterwards) and **Send back** (with the reviewer's findings, or your reply to Baton's question),
  and a failed run gets **Retry**. Anyone holding your unlocked Telegram could use these, so leave the switch off if that worries you.
- **Autostart** (Setup, Telegram card: "Tasks from Telegram may start on their own", off by default) is that
  authority given in advance, from the browser. Turning it on needs a session signed in with a passkey; turning it off
  needs only your identity (it takes authority away). Both are events and send a Telegram alert; tasks already filed
  keep their state, so use **Hold agents** to stop them. With it on, a task filed (button or `/add`) into a **server**
  project whose agents are allowed is filed without `#held`, so the dispatcher starts it within its usual caps; a
  project whose agents are held keeps the task held and the reply says so. A task for a private **Mac** project is
  always held (a Mac has no per-project allow yet) and queued as an `add_held` command: it appears on the Mac when it
  is online, and a Mac running an older Baton refuses the command instead of adding a startable task. A task is never
  started on its own when the conversation (since `/new` or the last filed card; `/add` reads only its own title), the message or the task names `#security`
  or `#prod`: it is held and carries that tag. Agents are allowed or held per project, or for several selected
  projects at once, in the Projects view (**Allow agents** / **Hold agents**; allowing needs the passkey session too).
- Baton tells the chat at once when a run is blocked or failed, a new decision waits, or a Mac command failed (a command
  that worked only when you turn that switch on). Runs ready for review (not where auto-merge decides) and proposed
  lessons come as one summary, half an hour after the last one or two hours after the first. Tasks that plan routines
  file are counted in the daily digest, not announced. Each kind has a switch on the card and `/notify <kind> on|off`; at most 20 messages an
  hour, a burst is one message. Auto-merges arrive as one summary per 30 minutes (`[telegram] merge_report_minutes`)
  with a Revert button per merge, so a Revert from Telegram is possible only once the summary arrives (up to the
  window after the merge); Revert in the browser's Autopilot view works at once.
- `/quiet [hours]` (or Quiet on the card) mutes everything but decisions and alerts (breaker, budget, kill switch, health)
  for 8 hours or the hours given; `/quiet off` ends it. Non-urgent updates are summarised, not lost: when the quiet ends
  one line says how many were held back ("N updates while quiet (...): see the board"), and merge summaries go out then.
- Every accepted message, filed task and button press is an event (`telegram`, at most 80 characters of text).

- Commands: `/run <project> <T-N>` starts a Ready task when autopilot covers the project, `/pause` and `/resume` pause and
  resume the dispatcher from Telegram (`/resume` undoes only a pause set there), `/stop` is the kill switch (see below),
  `/quiet` and `/notify` (above).


## Autopilot (server role)

The Autopilot view lets Baton work without you. You give the authority in advance, in the browser, with a passkey; Telegram
and device tokens never gain more than the switches you turned on, and turning anything off needs only your identity.

- **Master switch**: pick projects, then agents are allowed there, tasks from Telegram start on their own (never with
  `#security` or `#prod`), `/run` works and, if you tick it, a daily plan routine keeps three tasks Ready. Auto-merge stays
  off until you turn it on per project.
- **Auto-merge** (per project, off by default): after a run passes its gate, a separate read-only review agent with no tools
  reads the diff and must answer with a strict JSON verdict; only an approval merges, with the Merge button's code (into the
  project's base branch, pushed to Forgejo, never forced). Baton does not deploy, but a push can start the project's own
  pipeline), recorded as "by autopilot". The merge lands exactly the commit that was reviewed. Always left for you:
  changes to rules, agent configuration and secrets (`BACKLOG.md`, `AGENTS.md`, `CLAUDE.md`, `.claude/`, `.baton.toml`, CI and
  hooks), build, test and lint configuration (`Makefile`, `package.json`, `pyproject.toml`, `conftest.py`, linter and test
  runner configs, `tsconfig*`), lockfiles, `go.mod`, Dockerfiles, `.env` files, migrations (you can add patterns, never remove
  these), symbolic links, submodules and file-mode changes, deleted or renamed tests, diffs over 400 lines or 20 files, tasks
  tagged `#security` or `#prod`, and more than 5 merges a day (all adjustable per project except the protected paths). A
  production line (any base branch but `main` and `dev`, one you flag, or one with a pipeline that runs on push, found by a heuristic that cannot see external webhooks) needs a second
  explicit confirmation naming the branch, shown on its card as your recorded exception.
- **Stop all** (browser) and `/stop` (Telegram) turn the autopilot off, pause the dispatcher and cancel every running
  run. Resuming the autopilot needs a passkey; Telegram's `/resume` restarts only the dispatcher.
- **Revert**: every auto-merge can be undone from the view or from the Revert button on its Telegram report (a revert
  commit, pushed like the merge; refused when later commits conflict). The task goes back to Ready held, with a note.
- **Step-up**: allowing agents, turning on autopilot, auto-merge, the Telegram autostart switch, project creation from
  Telegram or resuming needs a passkey check from the last five minutes in a session signed in with a passkey; the browser
  asks for it and repeats the action.
- **Telegram may create projects** (off by default, at most 3 a day): the new-project card in Telegram gets a Create button
  that makes the project like the browser does; its agents start only while the autopilot is on, it is never a work
  project, and auto-merge is never turned on by it.

Telegram reports every auto-merge and every run that needs you.

## Development

```sh
make check   # gofmt, go vet, golangci-lint, go test -race
make ui      # npm ci and build the UI into internal/web/dist (embedded in the binary)
make build   # CGO_ENABLED=0 build to bin/baton
make release VERSION=v1.2.3   # release archives, SBOMs and SHA256SUMS in dist/ (what the release workflow runs)
make notices                  # regenerate THIRD_PARTY_NOTICES.md (CI fails when it is stale)
make example-config           # regenerate config.example.toml
```

Releases are made by pushing a version tag (`v1.2.3`): the release workflow builds darwin and linux for arm64 and amd64,
embeds the tag as `baton version`, and attaches the archives, one CycloneDX SBOM per binary and `SHA256SUMS`. A
development build from a git checkout is named after the nearest tag and commit, outside git `dev`.

- UI: `cd web && npm run dev` (port 7421), `npm run dev:mock` for mock data, `npm test` for Playwright,
  `npm run lint` for eslint.
- `cmd/baton/main.go` only dispatches subcommands; logic lives in `internal/<capability>/`. Every package has table
  tests. Architecture: [docs/design.md](docs/design.md).
- Run `baton help` for the full command list.

## Agent permissions and dependencies

- Claude runs use `--permission-mode dontAsk` with an explicit `--allowedTools` list (`engines.ClaudeAllowed`: Bash, Edit, Write, Read, Glob, Grep, NotebookEdit, TodoWrite, WebFetch, WebSearch, Agent, Skill and the read-only brain tools `brain_read`, `brain_search`, `brain_context`; no other MCP tools). `bypassPermissions` is not used: an organisation policy (`permissions.disableBypassPermissionsMode`) can disable it, and Claude Code then ignores the flag without a warning and runs in `default` mode, where every Bash call that needs approval is denied in `-p`. `--disallowedTools` (`git push`, secret-file reads) still applies and outranks the allow-list. A run that ends without a commit after such denials is blocked with `permission denied for <tool: input, ...>` (at most three, from the result's `permission_denials`, also over the runner on the server; credentials are scrubbed before the 100-byte cut; denied MCP tools are only logged), not with `no commit on branch`.
- An item that names other tasks of its repo in its title or body, as `After T-1`, `After T-1 and T-2` or `Depends: T-1, T-2` (case-insensitive; `D-` ids are ignored), waits until they are Done: the dispatcher does not pick it, `baton run` and the Run button refuse it and name the dependency, and the Board shows "Waiting for T-1" (with "possible cycle" when items wait for each other). There is no override. Items of a satellite's project show no waiting state on the server (their body never leaves the Mac); the Mac still refuses the run. A dependency that is no longer in `BACKLOG.md` (archived) counts as Done.

## Security and contributing

Report vulnerabilities as described in [SECURITY.md](SECURITY.md). See [CONTRIBUTING.md](CONTRIBUTING.md) before sending a change, [docs/extending.md](docs/extending.md) for
adding an engine or a notification channel, and [ROADMAP.md](ROADMAP.md) for what is planned; everyone taking part follows the [Code of Conduct](CODE_OF_CONDUCT.md).

## License

Apache License 2.0, see [LICENSE](LICENSE) and [NOTICE](NOTICE). The licenses of the Go modules, npm packages and fonts
(Inter and JetBrains Mono, SIL OFL 1.1) that a release contains are in [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
