# The server role

Baton on a Linux server, with your Mac as an optional satellite. To set one up, follow the runbook
[deploy/README.md](../deploy/README.md); this page explains what the server does. Everything else is in the [manual](manual.md).

## How it works

The server role runs Baton on a VM behind Cloudflare Access or its own passkey login (role `server`, see [Identity](#identity-cloudflare-access-or-batons-own-passkey-login-t-54)), with the Mac as a satellite (role `satellite`) that
pushes usage, sessions and backlog state and proxies the backlog of server-homed projects. Projects move to the server
with `baton home move`; the server syncs them with Forgejo over SSH. Work-profile projects send only daily totals unless
`baton home upload <project> on`. The role is `role` in `config.toml`; the default, `local`, is the single-computer setup in the [manual](manual.md).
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

## Identity: Cloudflare Access or Baton's own passkey login (T-54)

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

## Reviewing a run in Forgejo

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

## Adopting existing Forgejo repos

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

### Base branch and adopting a repo without a Mac copy (T-49)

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
