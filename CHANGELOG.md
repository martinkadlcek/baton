# Changelog

All notable changes to this project are documented in this file. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.4.0] - 2026-12-26

### Added

- Plugins (server role): give agents the tools of any MCP server, by its address, its npm or PyPI package or a git
  repository. Nothing is allowed until you approve the tools and the projects with your passkey; packages run in a
  sandbox without a network except the hosts you see, agents never see the plugin's keys, and a plugin that changes its
  tools is stopped. A plugin can also be a trigger that proposes held tasks on a schedule (example: new GitHub issues) or
  a channel that carries Baton's notifications (example: Pushover). It can bring skills, guides your agents read when a
  task fits, also straight from a repository that only has a `SKILL.md`, and routine templates that fill the form of a new
  routine. The Plugins page shows a public list, and `baton plugin new` and `check` help you write one. See `docs/plugins.md`. An existing server needs the installer run once (`deploy/README.md`).

### Changed

- The README is one page. The reference moved to `docs/manual.md` and `docs/server.md`.

## [0.3.0] - 2026-12-25

### Added

- Notification channels Mattermost and Gotify.
- Reviews from Telegram: `/review` shows the results that wait for you one by one. With the new switch on the Telegram
  card (off by default, passkey) you can merge approved ones with a second tap, revert, send work back and retry
  failed tasks there. The summary has buttons to review and to mute until tomorrow. If your chat was set up with an older
  version, pick it again on the Telegram card first: the switch needs to know which user may press the buttons.
- Server role: a result the AI reviewer wants changed goes back to its agent once with the findings, and an approved one
  that conflicts with its base branch goes back once for a rebase (`[dispatch] review_fix_runs`, 0 turns both off).

### Changed

- A run that used its whole time limit is blocked as too big for one run instead of being started again unchanged.
- Fewer messages in Telegram and the other channels: runs ready for review and proposed lessons come as one summary
  (half an hour after the last one, two hours after the first at most), and a plan routine that filed tasks no longer
  sends a message; the daily digest counts those tasks and the ones that need you. Failures and other decisions are still told at once.

## [0.2.0] - 2026-12-23

### Added

- Server role: a built-in weekly routine, *Unused projects*, asks you as a decision whether a project nobody touched for
  60 days is still needed (keep, pause, merge or archive), at most three a week. It runs no agent and changes nothing by
  itself. It starts paused: turn it on in Automation > Routines.
- Lessons after every agent run (server role): a run without tools reads each finished run and proposes lessons for
  the vault and skills for the kit as decisions; nothing is written before the owner approves (`[dispatch] lessons`).
- Server role, off by default (`[server] forgejo_pulls`): a Forgejo pull request per run branch in review, closed when
  the run is merged or discarded. A "Request changes" by a login in `[server] forgejo_reviewers` sends the item back
  with the review as its note and holds the autopilot's merge. Turning it on opens a pull request for every run already
  in review, and webhooks and `on: pull_request` workflows react to them.
- One-off scheduling: a start time on a task (`Start-at:` in `BACKLOG.md`) and reminder messages, from the item panel,
  the Routines view and the chat (browser and Telegram).
- Notification channels besides Telegram: Discord, Slack, ntfy, Matrix and a generic JSON webhook, any number at once.
- Server role: Baton fetches the Go modules of a project before a run and agents read them from a shared, read-only
  cache, so their Go builds and tests work behind the egress allowlist. `vuln.go.dev` and `nodejs.org` are allowed.

### Changed

- A simpler web UI: eight named sections (seven without Ask, which is server only) instead of fourteen icons, a Today page that starts with what needs you, one
  **New task** button (or `/`) instead of a bar on every page, and no side panel. Every old address still works. The
  Network view with its project graph is gone; Today lists the projects at work and those whose last gate failed; Projects lists all.

### Fixed

- Alerts about a paused git sync and a waiting session no longer name a work project in Telegram and the other channels.
- Settings: a connector card no longer covers the buttons of the card beside it.
- `make ui` refuses a linked `web/node_modules` instead of emptying the folder it points to.
- *Merge all approved* no longer offers runs that Merge then refuses (checked before Baton recorded the gated commit);
  each has its own Merge that names the commit to confirm.
- Approving a proposal that adds a file in a new folder of the kit no longer fails with "uncommitted changes".
- The Mac installer waits for the old Baton to stop before it starts the new one, and says so when it cannot.
- Server role: a failed unit whose name has a dash (`baton-weekly`) now reaches the alert command with its real name.
- Moving a project to the server pushes its main branch first, so Forgejo makes it the default branch.

## [0.1.0] - 2026-12-22

First public release.

### Added

- Backlog: one `BACKLOG.md` per repository, from the CLI, the MCP server and the web UI; decisions only the owner
  answers.
- Quality gate: `baton check` (gitleaks, disabled-TLS detection, linters, tests) as a pre-commit hook and on demand;
  `baton audit` against the standards, including configurable git identity rules (`[[audit.identity]]`).
- Cost report in API-equivalent USD from Claude Code and Codex logs and the usage other engines report.
- Plan limits: Claude and Codex 5-hour and weekly windows; the dispatcher waits at 90 %.
- Dispatcher: unattended `@agent` items in git worktrees with a daily budget, per-size caps and timeouts, one retry of
  transient failures, and a review branch that merges only on the owner's click.
- Engines: Claude Code, Codex, Gemini CLI, Antigravity CLI (experimental) and OpenCode, plus Claude Code profiles for
  DeepSeek and OpenRouter; routing per size with ordered fallbacks; per-engine credential isolation.
- Brain: project notes in a Markdown vault, with a lock directory shared with other tools.
- Server and satellite roles: a Linux server behind Cloudflare Access with passkey login, agents isolated as a separate
  user through `baton runner`, a Mac satellite that syncs usage, sessions and backlog state, and work projects that
  send only day totals.
- Guided setup: Setup page, connector cards with write-only secret fields, Add device pairing.
- Weekly retro that proposes kit changes as decisions with a metric and a revert condition.
- Configuration for time zone (`[dispatch] time_zone`, default the host's own zone, else UTC), work profile (`work_profile_name`), owner handle
  (`owner_handle`), vault name and brain lock directory.
- Upgrading an installation that predates these settings is fail safe: a database written before `work_profile_name`
  existed refuses to start until the key is set in the file (nothing is guessed or renamed; the marker is sticky), a
  scan never turns a work project into a non-work one (`baton profile ... --yes` does, on purpose), projects outside the
  configured `[[roots]]` are kept as they are, and missing vault, lock folder, owner handle and git name rules are
  warned about at start, in `baton doctor` and, in the server role, as generic ops alerts. Any `#needs-*` tag keeps a
  task away from the autopilot, bulk merge, Telegram and the dispatcher. `bootstrap.sh` no longer sets a time zone unless asked.
- Autopilot: opt-in automatic merging per project after the gate and a separate review run, routines on a schedule, and
  Telegram with a stop command. A circuit breaker stops automatic starts when the platform fails.
- Ask: a chat that turns a request into tasks, with past conversations, search and a model per message.
- Owner comments on tasks, a live log of a running agent with credentials masked, searchable run history, and success
  rate, time and cost per project and engine.
- The web UI can be installed as an app.
- Release builds: `make release VERSION=vX.Y.Z` (and the tag-triggered release workflow) builds darwin and linux for
  arm64 and amd64 with the version from the tag, a CycloneDX SBOM per binary and `SHA256SUMS`.
- `THIRD_PARTY_NOTICES.md` (Go modules, npm production packages, embedded fonts) and `config.example.toml` (every
  configuration key with its default), both generated (`make notices`, `make example-config`) and checked in CI.
- CI: a denylist job (private list in a repository secret, redacted output, pushes to main only) that keeps personal names, hosts and paths out of the repository, the quickstart path
  on Ubuntu and macOS, `CODE_OF_CONDUCT.md`, issue and pull request templates and Renovate.
- `docs/screenshots`: screenshots of the mock UI (example data), regenerated with `npm run screenshots` in `web/`.

### Changed

- The routines view and its help text say "the dispatcher's time zone" instead of a fixed zone.
- Tests, mock data and docs use neutral example names only.
- Everything that keeps a work profile out of Telegram, the chat model, the daily digest, routine messages, the
  agents' brain tools, adoption and new project names now follows `work_profile_name` and the new `restricted_terms`;
  nothing is built in. Without `work_profile_name` every profile but `private` is treated as work.
- `[[git.name_rule]]` forces the commit name for matching repos; the `needs-<handle>` tag is `needs-owner`
  (the old handle's tag is still read).
- A changed `work_profile_name` is applied to the stored projects and pseudonyms once, at the next start.
