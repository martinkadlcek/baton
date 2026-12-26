# Quickstart: Baton on your own computer in 5 minutes

This path runs Baton in the `local` role: one process on `127.0.0.1`, no server, no account, no Telegram, no
Obsidian vault. You can look at everything first with a sample project that starts no agent, then point Baton at your
own projects. It works the same on macOS and Linux; CI runs this path (steps 1 and 2) on both.

## What you need

For a release binary (Option A below) you need `curl` and `tar`, git for your projects, and optionally the tools marked
"recommended" and "optional". To build from source (Option B) also:

| Tool | Why | Check |
| --- | --- | --- |
| Go 1.27.5 or newer | builds the `baton` binary (`go.mod` names the version; with `GOTOOLCHAIN=auto`, the default, Go fetches it) | `go version` |
| Node 20.19+ or 22.12+ with npm | builds the web UI that is embedded in the binary | `node -v` |
| git, make | clone, build, and Baton works on git repositories | `git --version` |
| gitleaks (recommended) | the secret check of the quality gate; without it `baton check` prints `skip gitleaks` and commits are not scanned | `gitleaks version` |
| Claude Code or Codex CLI (optional) | only to run agents; the UI, the backlog and the demo work without them | `claude --version` |

## 1. Install

### Option A: a release binary (macOS or Linux, no Go or Node needed)

Releases are on the repository's Releases page: one archive per system, `baton_<version>_<os>_<arch>.tar.gz` with
`os` = `darwin` or `linux` and `arch` = `arm64` or `amd64` (`uname -m` says `arm64`/`aarch64` or `x86_64`), a
`SHA256SUMS` file, and a CycloneDX SBOM (`.cdx.json`) per archive.

```sh
v=0.4.0; os=darwin; arch=arm64       # the version and your system
curl -fsSLO https://github.com/martinkadlcek/baton/releases/download/v$v/baton_${v}_${os}_${arch}.tar.gz
curl -fsSLO https://github.com/martinkadlcek/baton/releases/download/v$v/SHA256SUMS
grep " baton_${v}_${os}_${arch}.tar.gz\$" SHA256SUMS | (sha256sum -c - 2>/dev/null || shasum -a 256 -c -)
tar -xzf baton_${v}_${os}_${arch}.tar.gz
mkdir -p ~/.local/bin && cp baton_${v}_${os}_${arch}/baton ~/.local/bin/    # and put ~/.local/bin on your PATH
baton version
```

On macOS a browser download carries a quarantine flag (Gatekeeper); `curl` does not set it, and `xattr -d
com.apple.quarantine baton` clears it for a file you downloaded by other means. The binary is not signed or
notarised. Replace `bin/baton` by `baton` in the commands below.

### Option B: build from source

```sh
git clone <repository-url> baton
cd baton
make ui      # npm ci and build the UI into internal/web/dist
make build   # bin/baton
```

`make build` alone also works, but then the UI is missing: the page answers ``UI not built: run `make ui` and rebuild baton``.
Put the binary on your `PATH` if you like (`cp bin/baton ~/.local/bin/`); the examples below use `bin/baton`.

## 2. Check, create the demo, start

```sh
bin/baton doctor
bin/baton demo
bin/baton serve
```

- `doctor` lists what is installed. On a fresh machine it prints warnings; the ones about `skills linked`, `agents linked`,
  `workflow block`, `MCP registered`, `hooks (Claude)` and the brain vault belong to the optional Claude Code and Codex
  integration (installed by `install.sh` on a Mac) and can be ignored for now.
- `demo` creates `~/baton-demo` (`--dir DIR` picks another empty folder): a tiny Python project, its own git repository
  with one commit, and a `BACKLOG.md` with a decision, ready, in progress, blocked and done items. It registers the
  project, so it shows up tracked. It starts no agent: none of its Ready items is owned by `@agent`, and the dispatcher
  starts only those. Running it again keeps the folder as it is. It refuses the server and satellite roles, a folder under
  one of your roots (the sample lives outside them), a folder that is not empty and not the sample, a symbolic link,
  and a second project named `baton-demo`.
- `serve` runs in the foreground (Ctrl-C stops it) and prints `baton UI on http://127.0.0.1:7420`. Open that address.
  The **Setup** page lists what is still missing (an engine, a tracked project) and says what to do; the brain vault
  is optional there. **Tasks** shows the
  demo's backlog; you can answer the decision, move items and add new ones there, or on the command line:

```sh
bin/baton list --project baton-demo
bin/baton move T-4 doing --project baton-demo
bin/baton decide D-3 "a" --project baton-demo
```

Nothing is sent anywhere. Baton binds only `127.0.0.1`.

**A new install starts with the dispatcher paused.** The first `baton serve` on a brand-new state database, with no
`[dispatch] enabled` line in `config.toml`, pauses the dispatcher, so that nothing can spend money with the built-in
budgets (step 4) before you have seen them. Setup shows `Paused (new install: check budgets in Setup, then Resume)`. Look
at Settings, Spending, then press Resume (dispatch panel in Settings, or in Activity, Agents), or run `bin/baton dispatch resume`.
It happens once: an existing install, and a config that says `enabled = true` or `enabled = false`, are never touched.
While it is paused you can still press Run or use `baton run` yourself.

## 3. Your first real project

Baton only knows folders under a **root** listed in `~/.config/baton/config.toml`. The built-in root is
`~/code` (profile `private`); for any other place, create the file (it does not exist yet) with your own:

```toml
[[roots]]
path = "~/code"          # the folder that holds your project folders
profile = "private"

[dispatch]
enabled = false          # agents start only when you press Run (see step 4); remove this line to let them start by themselves
```

Setting `roots` replaces the built-in ones. Then, in a git repository below that folder:

```sh
bin/baton init ~/code/myproject
```

`init` creates `BACKLOG.md` (if there is none), installs the pre-commit quality gate (`baton check --staged`), and tracks
the project. Without a matching root it stops and prints the `[[roots]]` lines to add. Restart `baton serve` after editing
the config. `bin/baton add --project myproject "first task"` or **New task** in the UI puts work on the backlog; the
format is in `kit/skills/backlog/SKILL.md`.

## 4. Run an agent (this is where money is spent)

Install Claude Code (`npm install -g @anthropic-ai/claude-code`, then run `claude` once to log in) or Codex
(`npm install -g @openai/codex && codex login`). Baton runs them with their own login; it stores no key for them.

```sh
bin/baton add --project myproject --owner agent --size s "Add a --version flag"
bin/baton run myproject T-1          # add put it in Ready; or press Run in Tasks
```

The agent works in its own git worktree on a branch `baton/T-1-...`, under `~/.local/share/baton/worktrees`, never in
your checkout. When it has committed, the gate runs and the item moves to **In review**. Look at it with
`bin/baton review myproject T-1 --diff` (or the Review view), then `bin/baton merge myproject T-1`, `bin/baton sendback
myproject T-1 "feedback"` or `bin/baton discard myproject T-1`. A merge is a local merge commit made with your repo's git
identity (or `[git] name` and `email` in the config); Baton never pushes.

Once the dispatcher is on (the built-in default, after you Resume a new install) Baton also starts every Ready item
owned by `@agent` on its own, within about 30 seconds. Keep `enabled = false` until you trust it.

**What it costs.** Baton counts API-equivalent dollars from the agents' usage logs (`bin/baton cost`); whether that is
an actual bill depends on how Claude Code or Codex is logged in (API key or subscription). The caps that stop runaway work
are enforced by Baton and passed to the agent, and the built-in values are generous. Lower them in the UI (Settings,
Spending) or in `config.toml`:

| Cap | Built-in | Key |
| --- | --- | --- |
| one run, by size `s` / `m` / `l` | $3 / $8 / $15 | `[dispatch.cap_usd]` `s`, `m`, `l` |
| all runs per day | $50 | `[dispatch] daily_usd` |
| one project per day | $20 | `[dispatch] project_daily_usd` |
| all runs per month | $300 | `[dispatch] monthly_usd` |

A run whose cost cannot be read (it crashed, or its usage is not ingested yet) is counted at its cap, so the budget never
treats it as free; a run that fails to start because the agent is not installed therefore shows `$3.00` until it is
sorted out. `bin/baton dispatch status` shows today's spend and the queue; `bin/baton dispatch pause` stops new starts.

## Where things live

| What | Where |
| --- | --- |
| configuration | `~/.config/baton/config.toml` (optional), `~/.config/baton/prices.toml` (written on first start) |
| state: database, run logs, agent worktrees, locks | `~/.local/share/baton` (`state.sqlite`, `runs/`, `worktrees/`, `locks/`) |
| your backlog | `BACKLOG.md` in each project, a plain file you can read and edit |
| quality gate hook | `.git/hooks/pre-commit` of each initialised project |

Baton reads `HOME` only (no XDG variables). To try it without touching your real home, run every command with
`HOME=$(mktemp -d)`; that is how this guide was checked.

## Upgrade

With a release binary: stop `baton serve`, replace the binary with the new release's (Option A above; check the
`SHA256SUMS` again), read the release notes (`CHANGELOG.md`) for anything marked as needing action, start `baton serve`.
From source:

```sh
# stop baton serve (Ctrl-C), then:
mkdir -p ~/baton-state-backup && cp ~/.local/share/baton/state.sqlite* ~/baton-state-backup/   # optional copy of the database
git pull
make ui && make build
bin/baton serve
```

The database is migrated when Baton starts. A project's pre-commit hook remembers the path of the `baton` binary that ran
`init` (and falls back to `baton` on the `PATH`); if you move the binary, run `bin/baton init <project>` again to refresh it.

## Uninstall

1. Stop `baton serve`.
2. In each project you ran `init` in: delete `.git/hooks/pre-commit` (if `.git/hooks/baton-chained/pre-commit` exists,
   it was your own hook; move it back to `.git/hooks/pre-commit`), and run `git worktree prune` after the next step.
   Branches named `baton/...` are ordinary branches: `git branch -D` them when you no longer need them.
3. Delete `~/.config/baton` and `~/.local/share/baton`, the binary, the demo (`rm -rf ~/baton-demo`) and the clone (if you
   built from source).
   `BACKLOG.md` files stay: they are yours.

If you used `install.sh` on a Mac, run `./install.sh --uninstall` first; it restores what it changed.

## Troubleshooting

| You see | Cause and fix |
| --- | --- |
| `listen tcp 127.0.0.1:7420: bind: address already in use` | another program holds the port: `bin/baton serve --port 7430`, or set `port = 7430` in `config.toml` |
| `another baton serve is running on ...` | one Baton per data folder; stop the other one |
| page says ``UI not built: run `make ui` and rebuild baton`` | run `make ui`, then `make build`, then start the new binary |
| `skip gitleaks  gitleaks not installed` | install gitleaks (`brew install gitleaks`, or a release binary on Linux); until then nothing scans for secrets |
| `baton demo` says it only runs in the local role, is inside a root, or that a project named `baton-demo` exists | the demo is for a local install, lives outside `[[roots]]`, and exists once: use the registered one (`baton projects`), or `baton demo --dir <its folder>` to recreate it there |
| `... is not under a baton root` | add the folder that holds your projects to `[[roots]]` in `config.toml` (step 3) |
| `go: go.mod requires go >= 1.27.5` | install a newer Go |
| a run fails with `executable file not found in $PATH` | the agent CLI is not installed or not on the `PATH` of the shell that started `baton serve` |
| Brain page says `no brain vault on this computer` | expected without Obsidian; the brain is optional. To use one, set `vault_path` in `config.toml` |
| `make check` fails in `TestSPAFallback` | run `make ui` first: the test needs the built UI (only matters if you change Baton itself) |

## Linux

Everything above works the same: the release archives for `linux` (amd64, arm64) hold the same binary, and a source
build is `make ui && make build`. CI builds the quickstart path on Ubuntu and macOS and runs `baton doctor`, `baton demo`,
`baton list` and `baton serve` (it answers on `127.0.0.1`) on both, so these steps are tested; everything after step 2
(real projects, agents) has been used mostly on macOS. Differences: `install.sh` and the launchd jobs are macOS only, so
start `baton serve` yourself; a systemd user unit is the usual way:

```ini
# ~/.config/systemd/user/baton.service    (systemctl --user enable --now baton; loginctl enable-linger $USER)
[Unit]
Description=Baton

[Service]
ExecStart=%h/.local/bin/baton serve
Restart=on-failure

[Install]
WantedBy=default.target
```

There are no desktop notifications (they use macOS `osascript`; Baton quietly skips them) and `baton doctor` skips its
launchd checks. A server that several people or a phone reach is the `server` role, not this guide: see `deploy/README.md`.

## Where to look next

[The manual](manual.md) (commands, configuration, safety), `config.example.toml` (every configuration key with its default),
`THIRD_PARTY_NOTICES.md`, `SECURITY.md`, `CONTRIBUTING.md`.
