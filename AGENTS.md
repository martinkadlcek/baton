# Baton

Orchestrator for coding-agent CLIs (Claude Code, Codex, Gemini CLI, Antigravity, OpenCode) over the owner's repositories.
Architecture: `docs/design.md`. User documentation: `README.md` (one page, keep it short), `docs/quickstart.md`, `docs/manual.md`, `docs/server.md`; server runbook: `deploy/README.md`.
This file is the contributor guide for people and for coding agents working on this repository. `CONTRIBUTING.md` says how to
send a change.

## Rules for working on this repo
- Go 1.27, `CGO_ENABLED=0`, standard library first; approved dependencies only (see `go.mod`). A new Go or npm dependency needs
  an issue first.
- `cmd/baton/main.go` only dispatches subcommands; logic lives in `internal/<capability>/`. Business logic does not depend on
  HTTP handlers, the UI, database drivers or a vendor API; each external system has one adapter package.
- Every package has table tests; a bug fix comes with a regression test; never weaken a test to make it pass.
  `make check` (gofmt, go vet, golangci-lint, go test -race) must pass before a pull request.
- UI: `web/` (React + Vite + TypeScript strict), built into `internal/web/dist` and embedded: `make ui`. `npm test` in `web/` runs
  Playwright against the mock UI (`VITE_MOCK=1`); set `BATON_PW_PORT` when port 7421 is taken.
- Never bind anything but 127.0.0.1, in every role (local, server, satellite); a server sits behind a reverse proxy or tunnel on
  the same machine. Ports: 7420 UI and API, 7421 Vite dev server, 7422 agent egress proxy, 7423 agent tools.
- Installation-specific names live in the configuration, never in code: `work_profile_name`, `restricted_terms`, `owner_handle`,
  `vault_name`, `brain_lock_dir`, `excludes`, `[[roots]]`, `[[audit.identity]]`, `[[git.name_rule]]`, `[dispatch] time_zone`.
  Tests, mock data, fixtures and docs use example names and `example.com` addresses; no real person, company, host or path.
  `config.example.toml` is generated from the configuration structs (`make example-config`); a test keeps it in sync.
- Local and satellite roles: Baton never pushes. It commits in a project repository only when the owner clicks Merge on a reviewed
  agent branch. `baton home move` pushes once, after the owner confirms the preview.
- Server role: Baton pushes only to the configured Forgejo remote, over SSH, never with a token in a URL or `.git/config`, and
  never force. Agents run only as a separate unprivileged user, started by `baton runner` through a unix socket; Baton never
  runs git inside an agent's directory and takes an agent's work only as a verified bundle holding the run branch alone.
  Agents have no direct network: they reach only Baton's allowlisting proxy.
- Agents may propose decisions; only the owner answers them.
- Secrets live only in the credentials store (mode 0600 file or the OS keychain), never in SQLite, logs, events, argv, a response,
  code, tests, fixtures or docs. Every change is audited without the value. TLS verification is never disabled.
- Every acting CLI command has a visible button where it belongs in the UI; destructive ones confirm with one plain sentence of
  what happens (`ConfirmButton`).
- Vault writes follow the brain rules: flock in the lock directory (`brain_lock_dir`), atomic replace, never `09_Archive/`, refuse
  when a sync-conflict copy exists.
- Production deployments change only through `deploy/deploy.sh` after a backup, outside busy windows; nothing is deleted on a
  server, it is disabled.
- Docs are short and true: never describe planned behaviour as done. An API change is not done until its documentation is updated.
- Commit only when asked, on a branch; small scoped changes; never overwrite someone else's changes.

## Release and the public tree
Releases are built by `.github/workflows/release.yml` from a version tag (`v1.2.3`); `make release VERSION=v1.2.3` builds the same
archives, checksums and SBOM locally. `THIRD_PARTY_NOTICES.md` is generated (`make notices`); CI fails when it is stale. CI also runs
a denylist check on pushes to `main` (its list of terms is a repository secret, not a file in the repository); it reports a place and a
short id, never the term. If it flags a harmless word, the maintainer adds a reviewed exception.
