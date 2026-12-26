# Baton

**Give your coding agents a backlog, a budget and a gate they cannot talk their way past.**

Baton runs Claude Code, Codex, Gemini CLI, Antigravity CLI and OpenCode over your git repositories. It takes a task from
a `BACKLOG.md`, starts the right agent in its own worktree, checks the result itself, and leaves you a branch to merge.
You can be asleep, or on the phone.

![Today: what needs you, what is running, the week](docs/screenshots/today.png)

## Why Baton

- **Checked, not claimed.** Secret scan, linters and tests run outside the agent. Only the commit that was checked can
  be merged.
- **It stops at your limit.** Caps per run, project, day and month. If the spend cannot be read, nothing starts.
- **You stay in charge.** Agents propose decisions, you answer them. Nothing merges on its own unless you switch that on
  for a project.
- **Review from your phone** (server role). See each result in Telegram; with one switch on, merge it, send it back or revert it there.
- **Plug in what you need** (server role). MCP servers, triggers, notification channels, skills and routine templates, each in a
  sandbox or as plain text, and each allowed by you. See [plugins](docs/plugins.md).
- **Your tools, your machine.** One Go binary, a local web UI, plain Markdown and SQLite. No hosted service.

It is not a personal assistant like OpenClaw or Hermes Agent; it does only the coding part. The
[comparison](docs/comparison.md) also says what they do better.

## Try it

`baton demo` creates a sample project and starts no agent. You need no server and no account.

Download a binary for macOS or Linux as the [quickstart](docs/quickstart.md) shows (five minutes), or build it with
Go 1.27 and Node:

```sh
make ui && make build
bin/baton demo
```

To install it on a Mac, with the background jobs and the hooks for Claude Code and Codex:

```sh
./install.sh --dry-run    # show what would change
./install.sh
```

Then open <http://127.0.0.1:7420>; the Setup page walks you through the rest.

## How it runs

| Role | Where | What you get |
| --- | --- | --- |
| `local` | your computer | everything on `127.0.0.1`; agents run with your own permissions |
| `server` | a Linux server | works while you sleep: Telegram, autopilot, routines, plugins; agents run as a separate user behind a network allowlist |
| `satellite` | your Mac, beside a server | the server also shows the Mac's projects |

One person owns an installation. This is an early release (0.4), so expect changes between versions.

## A look around

| Tasks | Agents |
| --- | --- |
| ![Tasks: the backlog by status](docs/screenshots/board.png) | ![Agents: live sessions and what waits for you](docs/screenshots/agents.png) |
| **Costs** | **Plugins** |
| ![Costs: spend per project, tool and day](docs/screenshots/costs.png) | ![Plugins: what is installed and the public list](docs/screenshots/plugins.png) |

## Documentation

| | |
| --- | --- |
| [Quickstart](docs/quickstart.md) | install, first project, upgrade, uninstall, troubleshooting |
| [Manual](docs/manual.md) | the UI, every command, configuration, engines, safety |
| [Server role](docs/server.md) | sign-in, Forgejo, Ask, Telegram, autopilot; the [setup runbook](deploy/README.md) |
| [Plugins](docs/plugins.md) | add one, or write your own |
| [Design](docs/design.md) and [extending](docs/extending.md) | how Baton is built, adding an engine or a channel |
| [Changelog](CHANGELOG.md) and [roadmap](ROADMAP.md) | what changed and what is planned |

## Safety

- Baton listens on `127.0.0.1` only. On a server, a tunnel or proxy and a passkey login stand in front of it.
- On your own computer Baton never pushes, except when you confirm moving a project to your server. On the server it
  pushes only to your Forgejo, never forced.
- Secrets live in the credentials store, never in the database, logs or prompts. Each agent gets only its own key.

Details are in the [manual](docs/manual.md#safety). Report a vulnerability as [SECURITY.md](SECURITY.md) describes.

## Contributing

Ideas, bug reports and plugins are welcome: read [CONTRIBUTING.md](CONTRIBUTING.md) and the
[Code of Conduct](CODE_OF_CONDUCT.md). `make check` runs the checks.

## License

Apache License 2.0, see [LICENSE](LICENSE) and [NOTICE](NOTICE). Third-party licenses:
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
