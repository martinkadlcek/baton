# Adding a notification channel or an engine

Both are one adapter plus a few table entries. Open an issue first so nobody does the same work twice.

Tools for agents need no change to Baton: write or reuse an MCP server, see [plugins.md](plugins.md).
Neither does a guide for agents (a skill) or a routine template, nor something that proposes tasks (a trigger) or carries notifications somewhere new (a channel): both can be
plugins, with working examples in [examples/plugins](../examples/plugins).

## A notification channel

A channel only sends. Baton never reads anything back from it, so it can never start, approve or change work. A channel
that also listens is a separate design with its own identity checks; please do not add one in a pull request without an
agreed issue.

1. `internal/notify/channels.go`: add the kind to `ChannelKinds` and a case to `Channel.request` that builds the HTTP
   call. Turn off mentions, markup and link previews: message text can come from an agent. `Send` already cuts the text,
   sets a timeout, refuses redirects and keeps the address out of errors.
2. `internal/connectors/channels.go`: the kind is registered from `ChannelKinds`. By default its secret is the address it
   posts to; check that address in `channelURLCheck` when the service has a fixed host. A channel with a token and
   settings follows `gotify` (and names its server in `tokenServerKey`, so a token never goes to a new server).
3. `internal/connectors/guides.go`: the card's title, purpose and steps, as short as you can make them.
4. `web/src/mockSetup.ts`: the same card for the mock UI.
5. Tests: a case in `internal/notify/channels_test.go` (what is sent) and in `internal/connectors/channels_test.go`
   (addresses that must be refused); the name in `web/tests/setup.spec.ts`.
6. `docs/server.md` ("Other notification channels") and `CHANGELOG.md`.

## An engine

An engine is a coding-agent CLI that runs without a person: it takes a prompt, works in the current folder and exits.

1. `internal/engines/<name>.go`: a type with `Run(ctx, RunSpec) Result` (the `Runner` interface). `opencode.go` is the
   shortest complete example: the arguments, a parser for the JSON the CLI prints, and what its errors mean. Send the
   prompt on stdin where the CLI allows it, never a secret in an argument.
2. `internal/engines/engines.go`: its id, an `Info` entry (`Experimental: true` until people have used it) and a case in
   `For`. Set `StreamsUsage` only when it reports tokens or cost while it runs; that lets Baton stop it at the run's cap.
3. `internal/engines/env.go`: which variables hold its key and which model it must stay on. A run gets only its own
   engine's credentials.
4. `internal/engines/probe.go`: how the Models page checks that it is installed and signed in.
5. `internal/connectors`: a connector for its key, unless it uses one that exists.
6. Tests: real output of the CLI in `internal/engines/testdata` with anything personal removed, and cases beside the ones
   for the other engines in `parse_test.go`, `run_test.go` and `env_test.go`.

Say in the pull request which version of the CLI you tested and how it behaves when it fails, runs out of quota or is
asked for a permission: an engine that hangs or reports success after an error costs its user money.

`make check` and `cd web && npm test` must pass.
