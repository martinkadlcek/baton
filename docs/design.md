# Baton design overview

A short map of how Baton is built. The [README](../README.md) says what it is for, the [manual](manual.md) how to run it.

## Shape

- One Go binary, `baton` (Go 1.27, `CGO_ENABLED=0`, SQLite through `modernc.org/sqlite`). The React UI in `web/` is
  built into `internal/web/dist` and embedded.
- `cmd/baton/main.go` only dispatches subcommands; each command file in `cmd/baton` wires dependencies and calls into
  `internal/<capability>/`. Packages talk through exported functions, never each other's tables.
- State lives in one SQLite database in `data_dir` (WAL, foreign keys, busy timeout), migrated with embedded goose
  migrations. Configuration is `~/.config/baton/config.toml`, read once at start and validated per role.
- Secrets never enter the database, config, logs, events or argv: they live in a credentials store.

## Roles

| Role | Where | What runs |
|---|---|---|
| `local` | one Mac | UI and API, dispatcher (agents in-process), ingest, weekly job |
| `server` | a Linux VM | UI and API behind Cloudflare Access, dispatcher (agents through `baton runner`), Forgejo sync |
| `satellite` | a Mac paired with a server | dispatcher for Mac-homed projects, ingest, outbox push and command poll; optionally no local UI (`headless`) |

Every role binds `127.0.0.1` only. On the server, cloudflared reaches Baton locally.

## Packages by capability

| Package | Responsibility |
|---|---|
| `config` | typed config with defaults and per-role validation |
| `state` | the SQLite database and its migrations |
| `projects` | discovery under the configured roots, the project registry, tracking |
| `backlog` | lossless parser and writer for `BACKLOG.md` |
| `actions` | backlog operations shared by the CLI, MCP server and HTTP API (events, brain entries) |
| `events`, `settings` | activity log with in-process fan-out; small runtime switches and cursors |
| `gate`, `checkrun` | plan and run a project's quality checks, the pre-commit hook, gate results |
| `audit` | read-only standards checks that turn into backlog proposals |
| `usage`, `planlimits`, `spending` | usage ingest and API-equivalent cost; plan-limit windows; budgets and caps |
| `agents` | live Claude Code and Codex sessions from hook events and rollout logs; status line |
| `engines` | agent CLI adapters: headless command line, environment, output parsing, usage and cost |
| `routing` | which engine, profile and model does work of a given size and role, with fallbacks |
| `dispatch` | eligible items, worktrees, runs, caps, timeouts, retries |
| `runner` | `baton runner`: the server's agent runner, as a separate user |
| `review` | show, merge (locally), send back or discard a finished run |
| `gitsync`, `gitenv` | server-homed repos in step with Forgejo; clean git environments for hooks |
| `satellite` | Mac-to-server link: outbox, redaction, commands, pairing, project homes |
| `auth` | server login: Access JWT verification, passkey (WebAuthn) sessions, TOTP fallback |
| `connectors`, `credentials` | external connections and their guides; the secret store (0600 files or Keychain) |
| `brain`, `knowledge` | vault reads and writes with locks; brain use for the Brain view |
| `retro` | weekly metrics and kit-change proposals as decisions |
| `lessons` | reads each finished run once; proposes lessons and skills as decisions |
| `mcpserver` | MCP tools for agents: backlog, gate, cost, project facts |
| `notify` | macOS notifications |
| `web` | HTTP API under `/api/` and the embedded UI |

## A dispatched run

1. **Eligible.** The dispatcher looks at tracked projects for Ready items owned by `@agent` with a size, within the
   daily budget, concurrency, per-project limit, unreviewed-run limit and plan limits.
2. **Route.** `routing` picks the first target of the item's size route that is enabled, set up, under its plan limit
   and priced (or has a recorded key limit). Skipped choices and the reason are stored with the run.
3. **Run.**
   - Local and satellite roles: a git worktree and branch per run; the engine runs in-process with only its own
     credential in the environment.
   - Server role: Baton sends the run to `baton runner` over a unix socket. The runner (user `baton-runner`) clones
     the project and runs the agent and the gate as user `baton-agent` in a fresh home, then returns a git bundle.
     Baton verifies that the bundle holds only the run branch and imports it; it never runs git inside the agent's
     directory.
4. **Watch.** Output is parsed as it arrives; a cost watchdog prices streamed usage and stops the run at its cap.
   Logs and summaries are scrubbed of the run's credentials.
5. **Gate.** The quality gate runs on the branch. Transient failures (timeout, rate limit, network, an engine
   ended by a signal or an infrastructure error before any commit) are retried once; gate, test, auth and budget failures are not.
6. **Review.** The item moves to In review (or Blocked with the reason and the agent's last message). The owner
   merges, sends back with feedback, or discards. Merge is a local merge commit including the `BACKLOG.md` update; on
   the server, Baton then pushes to Forgejo over SSH, never forced.
7. **Learn** (server role). A tool-less run reads the finished run and may propose lessons for the vault and a skill for
   the kit, as decisions in Baton's own backlog. The owner's approval writes exactly the text he saw.

## Satellite sync

- The Mac writes what changed (usage, sessions, runs, backlog state, gate results, plan limits) into a SQLite outbox
  and pushes it in batches; it polls the server for commands (answer, move, run, merge, send back, discard, pause)
  and reports their results.
- Before anything leaves the Mac it is redacted by project scope. Projects in the work profile (`work_profile_name`)
  send only day totals under a stable pseudonym unless uploads are switched on for that project; unknown projects send
  nothing. A Mac run's review on the server shows file names, line counts and checks; the diff stays on the Mac.
- A device token authenticates the Mac (behind an Access service token). It can sync and proxy backlog edits but
  cannot start work: only the owner's browser session can.
- Projects can move to the server with `baton home move` (preview, then one push); work-profile projects stay on the
  Mac.

## Security boundaries

- **Network:** loopback only; Cloudflare Access in front of the server; the UI accepts writes only from its own origin
  with JSON bodies.
- **Identity:** server writes need the owner's session (passkey, or TOTP as fallback); secret changes need a passkey
  session and send an alert; pairing codes are single use, hashed and short-lived.
- **Secrets:** write-only from the CLI (stdin) or a connector card; stored only in the credentials store; every change
  audited without the value.
- **Agents:** on the server a separate user with no access to Baton's secrets, config or database; per-engine
  credentials only; repository config cannot redirect a key (pinned endpoints, user settings only, no project MCP
  config).
- **Git:** on the Mac Baton never pushes except `baton home move`; on the server only to Forgejo over SSH, never
  forced.
- **Vault:** per-file locks shared with other tools, atomic replace, no writes into the archive area, refusal when a
  sync conflict copy exists.

## CLI-only actions

Every acting CLI command has a button where it belongs in the UI. These stay in the CLI, and why:

- `baton backup` and `restore`: they need root and the backup's private key, which stay off the server's web process.
- `retro`, `apply`, `revert`, `followups`: the weekly job runs them; they run Claude against the owner's local kit.
- `init`, `baseline`, `scan`, `track --all-git`, `audit run`: they write into project folders on the Mac; the UI shows
  the command.
- `hooks install`: it edits `~/.claude/settings.json`.
- `auth reset-totp` and `auth enroll`: a lost second factor must not be recoverable from the browser.
- `dispatch tick`: debugging only.
- `plugin new` and `check`: for the author of a plugin, in a folder on their own machine; `--run` runs it without the sandbox.
- `satellite pair`: superseded by Add device.
- Codex login on the server: it belongs to the runner user, which Baton cannot write to; the connector card shows the
  commands.
