# Deploying the Baton server

Go-live runbook for the Baton server on a cloud VM (written for an Oracle Cloud free-tier arm64 instance; any Ubuntu
VM works). Do the steps in order; each ends with a check. Steps marked **once** are needed only once per VM and only
need re-running if the VM is rebuilt. Values in `<angle brackets>` and the example names (`baton.example.com`,
`you@example.com`) are placeholders: use your own.

The target (example values; replace them):

| | |
| --- | --- |
| VM | a cloud VM, e.g. an Oracle Cloud free-tier arm64 instance: Ubuntu 26.04 arm64, 2 vCPU / 11 GB RAM / 193 GB disk |
| Tailnet name | `<vm-host>` (already joined to your tailnet; never rename it) |
| SSH from the Mac | `ssh <vm-host>`: user `ubuntu`, passwordless sudo, through Cloudflare Access ssh to `<vm-host>.example.com` |
| Public host | `https://baton.example.com`, served by the tunnel that already runs on the VM (remotely managed, token in `/etc/cloudflared/tunnel.env`) |
| Cloudflare Access | team `<access-team>`, allowed email `you@example.com` |
| Firewall | The image's iptables-persistent stays; no ufw (Oracle Cloud images ship netfilter-persistent and accept tcp/22 from anywhere: close it in the cloud network's security list, step 3) |
| Forgejo | `https://<forgejo-host>` (a host on your tailnet), reached over SSH |

Scripts here, all bash with `set -euo pipefail`, idempotent, `--dry-run` prints every command:

| File | Runs on | What it does |
| --- | --- | --- |
| `bootstrap.sh` | VM, as root, once | users `baton` and `baton-agent`, the permission layout, packages, pinned tools, Syncthing, systemd units (incl. `baton-runner.service`); leaves an existing tunnel, Tailscale node and iptables rules alone (ufw only on a VM without netfilter-persistent) |
| `deploy.sh <host>` | Mac | cross-build, upload, DB copy, atomic swap keeping `baton.prev`, restart (`baton-runner` too when installed, its units enabled again), `/healthz` check, rollback of binary and DB; never starts a binary without `baton runner --check-features` as the runner |
| `restore.sh` | VM | decrypt a backup, restore state and credentials (previous ones kept, put back on failure), restart; `--scratch DIR` for a drill, `--extras DIR` to unpack `config.toml` and the Syncthing identity |
| `restore-drill.sh` | VM, user `baton` (weekly timer) | checks the newest backup: format, size, age, off-host copy; with the optional drill key also decrypts it and runs `restore.sh --scratch --expect-extras` (step 12) |
| `backup-key.sh store\|check\|fetch\|to-vm` | Mac | keeps the backup private key in Vaultwarden through the Bitwarden CLI (`bw`): store it, check that the Vaultwarden copy, the key file and the VM's `backup-age-recipient` are one key pair, copy it to the VM over ssh stdin for a restore |
| `credentials-dropin.sh` | VM, as root | removes the `LoadCredential` drop-ins older versions generated (no unit gets credentials from systemd; Baton reads `/etc/baton/credentials` itself) |
| `syncthing/check-keep-downloaded.sh` | Mac | warns about iCloud files that are not downloaded |
| `deploy_test.sh` | anywhere | tests for all of the above, using fakes only |

Secrets are only ever read from a file path or stdin, never from argv or the environment.
Downloads are pinned by version and sha256 (the table is `checksum_for` in `bootstrap.sh`); nothing is piped into a shell.

On the VM everything that needs root uses `sudo`; Baton itself runs as user `baton`, and the agents it dispatches run as
user `baton-agent` in `baton-runner.service` (see "Agent isolation" below). Below, `B` stands for
`sudo -u baton -H /usr/local/lib/baton/baton`. Use `ssh -t <vm-host>` when a command prompts.

## What you need first

- A Telegram bot token and your chat ID (BotFather), optional until the Connectors step.
- An age key pair for backups, made on the Mac and kept in Vaultwarden:
  `age-keygen -pq=false -o ~/baton-backup.key` prints the public key (`age1...`); `-pq=false` because age 1.4 makes
  post-quantum keys (`age1pq1...`) by default, which the VM's age 1.2.1 cannot use. The private key file
  is needed only for restores. Never copy it to the VM except during a restore.
  Store it with `deploy/backup-key.sh store` (Bitwarden CLI `bw`, logged in to your Vaultwarden; `bw` asks for the
  master password itself, the key passes through files and pipes only). It becomes the secure note
  "Baton backup key (age)", with the public key in its field `recipient`; an item that already holds another key is
  never overwritten without `--replace` and a typed confirmation. After step 10 (`backup-age-recipient` set),
  `deploy/backup-key.sh check` confirms that the VM encrypts to that key; run it again after any key change.
- In Forgejo: SSH enabled (repos must report an `ssh_url`; Baton clones and pushes over SSH only, never with a token in a URL),
  and an organisation `baton` with:
  - a bot user (for example `baton-bot`) that is a **member, not an owner**: put it in a team of `baton` (for example
    `agents`) with Write access to all repositories and "Create repositories" allowed, and no Administrator access.
    Agents run as the same Unix user as Baton and can read its credentials, so the bot must not be able to change the
    organisation, its teams or repo settings. The VM's SSH key goes on the bot user (step 7), not as a per-repo deploy
    key: Baton creates a new repo in the organisation at every home move;
  - branch protection on `main` in every repo of `baton` (Settings, Branches: no force push, no deletion). Forgejo sets
    this per repo, so add it to each repo a home move creates as well. The bot cannot set it (it has no admin rights) and
    cannot read the rules (`/branch_protections` needs admin), so after every `baton home move` (CLI and UI) the server reads the
    default branch's `protected` flag and prints a warning with the manual step when it is off. Baton cannot see whether an
    existing rule also forbids force push and deletion: check that when you create the rule.
- Optional, to adopt repos that already live in other organisations (for example `home`, `team`, `tools`): the same bot user as a member of a team with **Write** in each of those organisations (not
  owner, not administrator; "Create repositories" is not needed there), and `forgejo_adopt_owners = [...]` in the
  server's `config.toml` (step 7). Branch protection on `main` in those repos stays as you set it; Baton's push of
  `main` is a plain fast-forward, so a protection that forbids it blocks the move or the sync instead of being bypassed.
- Optional, to review runs in Forgejo (off by default): `forgejo_pulls = true` in the server's `config.toml` opens a
  pull request per run branch in review, at once for every run already there; webhooks and `on: pull_request`
  workflows react to them. Add `forgejo_reviewers = ["<your login>"]` to let your "Request changes" send a run back
  (`docs/server.md`, "Reviewing a run in Forgejo"; only for repos where everyone with write access is trusted). The token scopes
  of step 7 (`write:repository`, `read:user`) are enough.
- A private backup repo **outside** `baton`: in a separate organisation or under your own user (for example
  `<owner>/baton-backups`), which the bot cannot administer and is not a member of. The VM writes to it with its own deploy
  key (step 10) and `main` is protected there too (no force push, no deletion), so an agent holding the bot's
  credentials cannot delete or rewrite old backups.
- The SHA256 fingerprint of the Forgejo SSH host key, read on the Forgejo host itself
  (`ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`, or the key file of Forgejo's built-in SSH server, which by default offers only RSA, 4096 bits). It pins the host in step 7.

## 1. The VM (once)

The VM instance exists and `ssh <vm-host>` works from the Mac.
Check: `ssh <vm-host> 'lsb_release -ds; uname -m'` prints Ubuntu 26.04 and `aarch64`.

## 2. Bootstrap (once)

Run bootstrap on the VM. It is idempotent, so after a script or version change upload `deploy/` and run it again:

```sh
scp -r deploy <vm-host>:baton-deploy
ssh <vm-host> 'cd baton-deploy && sudo ./bootstrap.sh --dry-run'      # read the plan first
ssh <vm-host> 'cd baton-deploy && sudo ./bootstrap.sh'
```

It detects what the VM already has: the tunnel (`/etc/cloudflared/tunnel.env`), the Tailscale node and the image's
netfilter-persistent (Oracle Cloud images ship it), and leaves all three untouched. It installs `/srv/baton/.config/baton/config.toml` from
`config.toml.tmpl` only if that file does not exist yet, so a filled-in config survives.

`/srv/baton` belongs to user `baton` (agents ran as `baton` before agent isolation, so links planted there by an agent
cannot be ruled out). Bootstrap (and `restore.sh`, `deploy.sh`) therefore never act as root below it: root creates
`/srv/baton` and `/srv/agent` themselves, and every directory and file under `/srv/baton` (the tree, its permissions,
`config.toml`, `.profile`, the Syncthing config edits, the database) is made or changed as user `baton` through `runuser`.
If any of those paths is a symlink, the script stops with "is a symlink" and changes nothing there: find out who made it,
remove it, run again. Recursive permission changes never follow or change a symlink.
Check: the script ends with "Bootstrap finished" and the next-steps list.

Time zone: the systemd timers (`baton-backup.timer`, `baton-weekly.timer`) follow the VM's system time zone. Bootstrap
changes it only when you ask: `--timezone <IANA zone>` or the environment variable `BATON_TIMEZONE` (for example
`sudo ./bootstrap.sh --timezone Europe/Berlin`). Without either, the VM keeps the zone it has (a new Ubuntu image is
`UTC`); bootstrap never resets it. An unknown zone stops the script before anything changes. Set Baton's `[dispatch] time_zone` in `config.toml` to the same zone (unset, Baton uses the host's own zone, UTC when it cannot be told), on the server and on every
satellite: the monthly budget counts months in it.

### Agent test toolchain

Bootstrap also installs what agents need to run tests:

- PostgreSQL from apt with the role `baton-agent` (`LOGIN CREATEDB`, no superuser, createrole, replication or
  bypassrls; peer authentication over the socket, no password). No database is ever touched.
  - A server bootstrap installed itself (marker `/usr/local/lib/baton/versions/postgresql`) is kept on localhost
    only and restarted when that needs a change.
  - A server that was there before (any `postgresql-<number>` package or cluster) is never installed over, started,
    enabled, reconfigured or restarted. If it does not answer or listens beyond loopback, bootstrap warns and skips
    PostgreSQL. It creates or corrects the role only while there is no database besides `postgres` and `template*`,
    because agents are untrusted and the default grants let them connect to other databases. To allow it anyway:
    `sudo BATON_PG_ROLE_ON_SHARED=1 ./bootstrap.sh`.
- Python 3.12 (version pinned in `bootstrap.sh`, installed by the pinned uv) in `/opt/uv-python`, linked as
  `/usr/local/bin/python3.12`. A `python3.12` there that is not such a link is left alone, with a warning.

A test database URL has the form `postgresql:///<name>_test?host=/var/run/postgresql`; the tests create the database
themselves (`createdb <name>_test`). All agent runs share the one role, so any run can read or drop another's test
database: keep only disposable data there.

To remove Python (a later bootstrap run installs the toolchain again):

```sh
sudo systemctl stop baton-runner
# only if `readlink /usr/local/bin/python3.12` points into /opt/uv-python
sudo rm /usr/local/bin/python3.12
sudo rm -rf /opt/uv-python
sudo systemctl start baton-runner
```

Remove PostgreSQL only if bootstrap installed it (`/usr/local/lib/baton/versions/postgresql` exists) and, once the
agents' test databases are dropped, `sudo -u postgres psql -c '\l'` lists nothing besides `postgres`, `template0`
and `template1`. In any other case leave the server and its role alone.

```sh
sudo systemctl stop baton-runner
sudo -u postgres psql -c '\l'                          # drop the agents' test databases, then check again
sudo -u postgres psql -c 'DROP ROLE "baton-agent"'
sudo systemctl disable --now postgresql
sudo apt-get remove 'postgresql*'                      # keeps the data directory
sudo rm /usr/local/lib/baton/versions/postgresql
sudo systemctl start baton-runner
```

## 3. Tailscale and firewall (once)

The node `<vm-host>` is on the tailnet; bootstrap does not run `tailscale up` or rename it. The firewall is the image's
iptables-persistent (as on Oracle Cloud images); bootstrap installs no ufw and changes no rule. It reads
`iptables -S INPUT` and warns when a rule accepts tcp/22 from any address, which Oracle Cloud's image does (the cloud
network's security list may still block it).

To do once (your call; nothing does it automatically): delete the tcp/22 ingress rule from the cloud network's security
list (on Oracle Cloud: console, Networking, Virtual cloud networks, the VCN, Security lists, Ingress rules). SSH keeps working through the
Cloudflare tunnel (`ssh <vm-host>`) and the tailnet. Optionally drop the rule on the VM as well
(`sudo iptables -D INPUT -p tcp -m state --state NEW -m tcp --dport 22 -j ACCEPT && sudo netfilter-persistent save`),
but only after checking that `ssh <vm-host>` still works through the tunnel from a second terminal.
Check: `ssh <vm-host> 'tailscale status | head -3'`, and the VM reaches Forgejo: `ssh <vm-host> 'tailscale ping <forgejo-host>'`.
Syncthing and Forgejo traffic use the tailnet.

## 4. Cloudflare: public hostname, Access app and service token, server config

The tunnel already runs; Baton reuses it. Nothing is created with `cloudflared` on the VM.

In the Cloudflare Zero Trust dashboard:

1. Networks, Tunnels, the existing tunnel, Public hostnames: add `baton.example.com` with service `http://127.0.0.1:7420`.
2. Access, Applications: add one self-hosted application for `baton.example.com`.
3. Policy 1, action Allow: include Emails `you@example.com`. Login methods: one-time PIN or Google.
4. Service token: Access, Service Auth, create a token named `baton-mac`. Copy the Client ID and Client Secret now
   (the secret is shown once) into your password manager.
5. Policy 2 on the same application, action Service Auth: include that service token. One application means one AUD tag.
   Baton itself accepts a service-token assertion only on `/api/sat/*`.
6. Copy the application's Audience (AUD) tag and the service token's Client ID. The Client ID is not a secret and goes in
   `access_service_client_id`; the Client Secret only goes on the Mac (step 8).

Fill in the server config (the template has `@...@` placeholders; secret values never go in this file):

```sh
ssh -t <vm-host> 'sudo -u baton -H nano /srv/baton/.config/baton/config.toml'
#   public_host = "baton.example.com"             access_team = "<access-team>"
#   access_aud = "<AUD tag>"                  allowed_email = "you@example.com"
#   access_service_client_id = "<Client ID>"  forgejo_url = "https://<forgejo-host>"
#   top level: vault_name = "<your Obsidian vault name>"   # so obsidian:// links open the Mac's vault
```

The template also documents, as comments, the optional top-level keys `work_profile_name`, `owner_handle`, `vault_name`,
`brain_lock_dir` and `[dispatch] time_zone`. Leave the defaults unless you need otherwise; `vault_name` is the one to set
on the server, because `vault_path` there (`/srv/baton/vault`) does not carry the vault's name on the Mac.

`[git] name` and `email` are the identity of every commit Baton makes itself in a repo with no `user.name` and
`user.email` of its own, which on the VM is every repo: the merge commit of Merge, the bookkeeping commits of
`BACKLOG.md`, the rebase that replays them, retro commits, and the agents' commits (the runner sets them in its clone).
A repo's own identity wins. They are passed to git per command (`-c user.name=... -c user.email=...`); Baton never
writes them into a repo's config. In the server role both are required: `baton serve` refuses to start without them
or with an unfilled `@GIT_NAME@` or `@GIT_EMAIL@`, so a missing identity shows at deploy time, not at the first
merge. A config installed before this key existed has no `[git]` table: add it **before** deploying this version, with
`sudo -u baton -H nano /srv/baton/.config/baton/config.toml`, then restart `baton`. In a repo with no identity and no
`[git]`, a commit fails with a message naming the keys.

Do not start the service yet; it needs the binary (step 5).

## 5. First deploy

From the Mac, in the baton repo:

```sh
BATON_DEPLOY_USER=ubuntu deploy/deploy.sh --dry-run <vm-host>      # read the plan
BATON_DEPLOY_USER=ubuntu deploy/deploy.sh <vm-host>
```

`deploy.sh` cross-builds for the VM's architecture (detected over SSH, here arm64), uploads to the `ubuntu` home, installs it
as `baton.new` with `sudo -n`, runs `baton.new version`, copies the database as user baton
(`VACUUM INTO /srv/baton/state.sqlite.pre-deploy-<time>`; if that fails nothing is swapped), swaps atomically (`baton`
becomes `baton.prev` first), restarts, and polls `/healthz` for 30 s.

Any failure after the swap (drop-in refresh, restart, `/healthz`) puts `baton.prev` back, restarts and exits non-zero. If the
new binary had already been started, it may have migrated the database, so baton is stopped first, the new version's
database is kept as `state.sqlite.failed-deploy-<time>` (with its `-wal`/`-shm`) and the pre-deploy copy is put back.
The first deploy has no `baton.prev`; a failure then is left for you to read in `journalctl -u baton`.
With the runner unit installed, `baton.new` must also pass `baton runner --check-features` before the swap (the unit runs
the same check as `ExecStartPre`). A rollback first checks `baton.prev` that way: one that fails (from before the
three-user runner, whose agents would keep `CAP_SETUID`/`CAP_SETGID` under the current unit, or a three-user build from
before the flag) is never started as the runner. `baton-runner.socket` and `baton-runner` are stopped and disabled before
the swap, only `baton` is restarted, and the deploy prints the drop-in that lets you run that binary by hand.
The `pre-deploy` copies stay in `/srv/baton`; delete old ones by hand when you no longer need them.

Then enable the services. cloudflared already runs, so only the runner and Baton are enabled:

```sh
ssh <vm-host> 'sudo systemctl enable --now baton-runner.socket baton-runner baton'
```

Check: `https://baton.example.com` asks for the Cloudflare Access login; `ssh <vm-host> 'curl -s http://127.0.0.1:7420/healthz'` answers.
A request that bypasses Cloudflare (for example over the tailnet) gets 403 everywhere except `/healthz`.

## 6. `baton auth enroll`

On the VM: `B auth enroll` prints a one-time URL valid for 10 minutes.
Open it in the browser after passing Access, register the passkey and the TOTP fallback. Save the recovery codes.
Check: log out and in again with the passkey.

Put a `baton` wrapper in `/usr/local/bin` if you want it on PATH: `sudo ln -s /usr/local/lib/baton/baton /usr/local/bin/baton`.

## 7. Connectors: set and test

The easiest way is the **Setup** page (Settings, Setup; a "Finish setup" link at the top of every page until each required step is done), or Settings, Connectors.
Each card says what the connector is for, where to get the key (links, required scopes, steps), and has a
write-only paste field (changing connectors needs a session signed in with a passkey; a TOTP or recovery-code
session can test but not change them, and every secret change, like a change of the Telegram chat ID or the backup
directory, sends a Telegram alert and an audit entry with the old and new value): the value goes to the server once, lands in `/etc/baton/credentials/<name>` (mode 0600,
exactly like `baton connector set`), is never shown again, and each change writes an audit event without the value.
This needs `ReadWritePaths=/srv/baton /etc/baton/credentials` in `baton.service` (the shipped unit has it; an older
unit makes the page say so). Baton reads that directory directly, so no restart is needed. No unit has
`LoadCredential=`: systemd would read those files as root at every start, and the web process can write the directory,
so a planted symlink would become a root file read. Remove (with a confirmation) leaves an empty file, which Baton
treats as removed. Helpers on the cards: Telegram "Find my chat ID"
(shows a one-time word, valid 15 minutes; send it to the bot and only the chat that sent it is offered, since anyone
can message a bot), Forgejo "Generate or show SSH key" and host-key pinning (paste the fingerprint from
Forgejo's admin page; Baton scans ports 22 and 2222 and offers the one that matches for confirmation).

The same from a terminal, as user baton with stdin:

```sh
B connector set telegram       # the bot token, typed at the hidden prompt (ssh -t) or piped on stdin
B connector set claude         # see below
B connector set forgejo        # API token of the Forgejo bot user (scopes: write:repository, write:organization, read:user)
B connector set backup         # the age1... PUBLIC key from the prerequisites (stored as backup-age-recipient)
B connector list
B connector test <name>        # or the Test button on the Connectors page
```

The token scopes only cap what the token may do; the bot's team membership decides the rest. Forgejo's API needs
`write:organization` to create a repo in an organisation, and because the bot is a team member without admin rights
(prerequisites), the token can create repos in `baton` and write to them, but not change the organisation or its teams.

Claude login: run `claude setup-token` on the Mac and paste the token into the Claude card, or pipe it to the VM
without it touching argv, for example `pbpaste | ssh <vm-host> 'sudo -u baton -H /usr/local/lib/baton/baton connector set claude'`.
Codex login: the runner (user `baton-runner`) keeps it in `/var/lib/baton-runner/codex-auth.json` (0600) and gives each
Codex run a copy in its own HOME without the refresh token (only the access token and id token), so an agent can neither
rotate the stored login nor keep a lasting credential. Nothing of the login ever comes back from a run. The runner keeps
the login fresh itself: Codex (0.145) refreshes a ChatGPT login when the access token's JWT `exp` is at most 5 minutes
away (without `exp`: when `last_refresh` is more than 8 days old), and refresh tokens are single-use. Before a Codex run
whose access token would expire within the run's timeout plus 30 minutes (at least 1 hour), the runner, as
`baton-runner` and outside any run, runs `codex app-server` with a private `CODEX_HOME` holding a copy and asks
`account/read` with `refreshToken: true` (no thread, no repository), then stores the result atomically if it is a new
login of the same account ("refreshed the codex login" in `journalctl -u baton-runner`). If that fails while the access
token is still valid, the run goes ahead with a warning; once it has expired, Codex runs fail with "log in again for the
runner". The refresh has its own 2-minute bound and keeps tokens Codex wrote even when a run is cancelled meanwhile.
Accepted: an agent can copy its run's access token and use it until it expires; with an API key login every Codex run
gets the full key. The web process cannot do this login (it runs as `baton`, which by design cannot write the runner's
files), so the Codex card shows these commands with a Copy button. Log in as `baton-runner` into a private temp dir; neither root nor `baton-agent` touches the login, and
nothing goes through `/srv/agent`:

```sh
ssh -t <vm-host>
sudo -u baton-runner sh -eu          # a shell as the runner; what follows runs as baton-runner only
t="$(mktemp -d)"                     # 0700, baton-runner's; agents have a /tmp of their own (PrivateTmp)
printf 'cli_auth_credentials_store = "file"\n' >"$t/config.toml"
CODEX_HOME="$t" HOME="$t" codex login --device-auth
install -m 0600 "$t/auth.json" /var/lib/baton-runner/codex-auth.json.new
mv -f /var/lib/baton-runner/codex-auth.json.new /var/lib/baton-runner/codex-auth.json
rm -rf "$t"; exit
```

No run can overwrite the new login. Log in again only when Codex runs fail with an expired or revoked login. Claude needs no login there: Baton sends the `claude` token with each run.

The Forgejo SSH key with a pinned host key (on the VM, `ssh -t <vm-host>`). Baton never puts the API token in a git URL or
`.git/config`; git talks to Forgejo over SSH with this key only.

Which port: on the Forgejo host both 22 and 2222 answer SSH; one is the host's own sshd, the other Forgejo's built-in SSH
server. **Confirm which one is Forgejo's before pinning anything:** use the port whose host key fingerprint is the one the
Forgejo admin page shows (compare it with `ssh-keyscan -p <port> -t ed25519 <forgejo-host> | ssh-keygen -lf -`).
The commands below assume you set `PORT` to that port. The `ssh_url` points at any repo in `baton` (create an empty
`baton/ssh-check` if there is none yet); the backup repo is outside `baton` and uses its own key (step 10).

```sh
sudo -u baton -H ssh-keygen -t ed25519 -f /srv/baton/.ssh/id_ed25519 -N '' -C <vm-host>
# add /srv/baton/.ssh/id_ed25519.pub as an SSH key of the Forgejo bot user (user settings, SSH keys; not a deploy key)
HOST=<forgejo-host> PORT=<22 or 2222, see above> FP='SHA256:<fingerprint from the prerequisites>'
KH=$([ "$PORT" = 22 ] && echo "$HOST" || echo "[$HOST]:$PORT")
# keep only the key whose fingerprint is $FP (the host may offer several types)
ssh-keyscan -p "$PORT" -t ed25519,ecdsa,rsa "$HOST" 2>/dev/null | while read -r L; do
  printf '%s\n' "$L" | ssh-keygen -lf - | grep -qF " $FP " && printf '%s\n' "$L"
done > /tmp/fg.key
[ -s /tmp/fg.key ] || { echo "no host key with that fingerprint: do not continue"; exit 1; }
sudo -u baton -H sh -c "cat /tmp/fg.key >> /srv/baton/.ssh/known_hosts" && rm /tmp/fg.key
B connector config forgejo owner=baton ssh_url=ssh://git@$HOST:$PORT/baton/ssh-check.git ssh_host_fp="$FP"
B connector test forgejo        # checks the token, that known_hosts holds exactly $FP, and git ls-remote over SSH
```

Baton and `baton backup` read `/etc/baton/credentials` directly as user baton, so adding or removing a credential needs
no restart and no unit change. A VM set up before 2026-12-19 still has `LoadCredential` drop-ins: rerun `bootstrap.sh`
(or `sudo /usr/local/lib/baton/credentials-dropin.sh` after installing the new script) to remove them. Check: every connector you use shows "ok" after its Test.

### Engines besides Claude and Codex (optional)

Agents run as `baton-agent` with the binaries on the service PATH. Install each engine root-owned in `/usr/local`, so
no agent can replace it, pinned like Claude Code and Codex (npm verifies integrity; `--ignore-scripts`):

```sh
sudo npm install -g --prefix /usr/local --ignore-scripts --no-audit --no-fund @google/gemini-cli@<version> opencode-ai@<version>
sudo -u baton-agent env -C / HOME=/nonexistent /usr/local/bin/gemini --version
sudo -u baton-agent env -C / HOME=/nonexistent /usr/local/bin/opencode --version
```

Antigravity CLI (`agy`): install Google's release binary as root to `/usr/local/bin/agy` (mode 0755) and check it the
same way. If `opencode` does not start after `--ignore-scripts` (it fetches a platform binary in its install script),
install its release binary to `/usr/local/bin/opencode` instead. A binary elsewhere goes into `[engines.bins]` in
`config.toml` for Baton and the runner, for example `opencode = "/opt/opencode/bin/opencode"`.

Keys, as user baton like the other credentials (then refresh the drop-ins and restart, as below):

```sh
B connector set gemini         # Gemini API key (AI Studio); Gemini CLI and Antigravity on the VM use it
B connector set deepseek       # DeepSeek API key: the deepseek profile and opencode deepseek/...
B connector set openrouter     # OpenRouter API key: the openrouter profile and opencode openrouter/...
B connector test gemini        # free: lists models; deepseek and openrouter likewise
```

The VM uses keys only. The runner never hands an interactive Google or Antigravity login to a run (a run could keep or
replace its refresh token, the reason the Codex login is never read back): Gemini runs with `GEMINI_API_KEY`, and
Antigravity in its Gemini API key mode (the runner writes `{"modelProvider":"gemini"}` into the run's fresh
`~/.gemini/antigravity-cli/settings.json`). Turn engines on and set the routing in the Models view. The runner refuses
an engine variable that does not belong to the run's engine and profile, and a profile run never gets the Claude token.
Antigravity is experimental: it runs under a pseudo-terminal with an idle (10 min) and hard (60 min) limit, since
`agy -p` has been reported to hang without a TTY.

Spend limits: Gemini CLI and Antigravity report usage only when a run ends, so Baton cannot stop them at a run's cap.
Before routing work to them, set a spend limit on the Gemini API key's project in Google AI Studio (billing, budget
cap), then enter that amount on the engine's card in Models ("key limit set at provider"); without it the dispatcher
skips them. A key limit on DeepSeek or OpenRouter (OpenRouter: per-key credit limit) is recommended too; Baton's cost
watchdog stops their runs at the cap only when `prices.toml` knows the model. Every Claude run on the VM loads only
the user settings the runner writes into its fresh HOME, never the repository's `.claude` settings.

## 8. Satellite: pair and join

A new machine (a Mac, or any machine that should run Baton as a satellite) joins with a one-time pairing code.
Order: Access service token first (Cloudflare Access must let the machine through), then the code.

1. In the server's UI: Settings, Devices (or Setup), **Add device**, give it a name. The server shows a pairing code (valid
   10 minutes, single use, only its hash is stored) and the exact command for the new machine.
2. On the new machine, store the Access service token from step 4 (Client ID and Client Secret on two lines, on stdin, never
   as arguments). This works before the config names the server:

   ```sh
   printf '%s\n%s\n' "$(pbpaste)" "$(security find-generic-password -w -s <your entry>)" | baton satellite access
   #   ^ any way that pipes the baton-mac Access Client ID and Client Secret on two lines
   ```

3. Join with the command the server showed:

   ```sh
   baton satellite join --server https://baton.example.com --code ABCDE-FGH12
   launchctl kickstart -k gui/$(id -u)/com.baton.serve   # restart the Mac's serve in the satellite role
   ```

   `join --code` checks `~/.config/baton/config.toml` first: it creates it (`role = "satellite"`, `[satellite]` with
   `server_url` and `device`) when it is missing, keeps it when it already names this server, adds `role` and `[satellite]`
   when the file has neither, and otherwise stops before using the code and prints the lines to put in it. Then it trades
   the code for the device token at `/api/sat/pair` (behind the Access service token; a redirect means Access refused it:
   run `baton satellite access` first), stores the token in the Keychain and checks the connection. The token is never
   printed. Ten failed codes within 15 minutes lock pairing for 15 minutes.

Fallback (older binaries, or no browser at hand): on the VM `B satellite pair <device-name>` prints the device token once.
On the Mac set `role = "satellite"` and `[satellite] server_url`, `device` in `~/.config/baton/config.toml`, then
`pbpaste | baton satellite join` (token on stdin) and `baton satellite access` as above.

`access` and `join` each end with a connection check once the machine is configured. Check: Settings, Devices on the VM
lists the device as online, and the health strip lists it under satellites. Revoke it there (or `B satellite revoke <id>`)
when a machine is retired; every pairing, code and revoke is in the activity log.

### Headless Mac (no local UI)

With `headless = true` under `[satellite]` the Mac's `baton serve` (launchd `com.baton.serve`) opens no HTTP
listener: there is no UI on 127.0.0.1:7420, and you use https://baton.example.com. Everything else keeps running:

- agents for Mac-homed projects (work-profile projects included, whose code stays on the Mac; the work profile is the root profile named by `work_profile_name`, default `work`) still run locally through the
  dispatcher; server-homed projects are skipped as before. Control them as before: `baton dispatch pause|resume|status`
  on the Mac, and Run, Merge, Send back, Discard and decisions from the server's UI (applied through the sync);
- ingest of Claude Code and Codex sessions, the outbox sync of usage, brain events, sessions and work-profile totals, and
  recovery of runs a stopped serve left behind;
- `baton mcp`, `baton hook` and the backlog CLI, which never needed the listener.

`headless` is refused in any role but `satellite`. A lock on `<data_dir>/serve.lock` keeps one serve per data dir (in
every role); a headless serve also refuses to start while something still holds the port (an older serve).
At start the serve logs one line, `baton serve runs headless: no local UI; ...`, and `baton doctor` shows the mode on
its `role` line.

```sh
# ~/.config/baton/config.toml on the Mac, under the existing [satellite] table:
#   headless = true
launchctl kickstart -k gui/$(id -u)/com.baton.serve
baton doctor | grep role             # satellite, headless: no local UI ...
```

### History backfill (once)

The regular export starts at the end of the usage and brain tables, so history from before the satellite joined is
not sent. `baton satellite backfill` sends it once, through the same outbox, redaction and server ingest:

- usage rows and brain events of private projects, of work-profile projects with uploads on, and of sessions outside any
  project;
- agent runs that ended more than 7 days ago, with their summary metadata: project, item, tool, model, size, state,
  reason and summary (redacted as always), gates passed/failed, cost, start and end, branch name. Never diffs, code,
  worktrees or gate output. Newer and running runs are the regular export's (class `live-export` in the report): the
  serve sends them, with the same metadata, when it restarts on the new binary. Runs of server-homed projects stay on
  the Mac (as in the regular export);
- Work-profile projects with uploads off send no rows: their past days go up as day totals (session cost, number of runs,
  run cost) under a per-project pseudonym; today's totals go with every push;
- rows of a project no longer registered on the Mac are skipped.

The server stores each row once (usage by message key, brain events by the Mac's row id, runs by run id, totals by
project and day), so running it again changes nothing. Brain events an older Mac sent without an id are matched, not
duplicated. The server must run this version first: the backfill asks it (`features: backfill-v1`) and refuses an
older server, which would store brain events twice. The server shows the runs under Costs, "Agent runs"
(`GET /api/runs`); replayed brain events older than an hour do not appear in the Activity feed.

```sh
baton satellite backfill --dry-run                    # counts per table and project class; queues nothing
baton satellite backfill                              # queues and sends; prints what is still queued, if any
baton satellite backfill --since 2026-12-18           # optional: only history from that day on (local time)
```

Items the backfill could not send stay in the outbox; the running serve sends them.

## 9. Syncthing pairing and iCloud "Keep Downloaded"

Details and the folder table are in `syncthing/NOTES.md`.

1. Mac, first: Finder, right-click your Obsidian vault folder in iCloud Drive, Keep Downloaded. Verify with
   `deploy/syncthing/check-keep-downloaded.sh <vault dir>` (or set `BATON_VAULT`; exit 0 means no placeholder files). Do not pair before this passes.
2. Open the VM's GUI from the Mac. The GUI is a unix socket in baton's 0700 config dir, so neither `ssh -L` as
   ubuntu nor root over SSH (refused) can reach it, and a TCP bridge on the VM would be open to agents (they share its
   loopback). Instead each connection runs `nc -U` as user baton over its own ssh, and only the Mac listens:
   `socat TCP-LISTEN:8384,bind=127.0.0.1,reuseaddr,fork EXEC:'ssh -T <vm-host> sudo -n -u baton nc -U /srv/baton/.config/syncthing/gui.sock'`
   (`brew install socat` once; `nc` comes from bootstrap), then http://127.0.0.1:8384; Ctrl-C ends it. Set a GUI password.
   The syncthing connector reaches the same socket: `baton connector config syncthing url=unix:///srv/baton/.config/syncthing/gui.sock`.
3. Exchange device IDs with the Mac's Syncthing. Set each device address to the other side's `tcp://<tailscale-ip>:22000`.
4. Add folder `vault`: **Send & Receive on both sides** (Mac iCloud vault <-> `/srv/baton/vault`; live since 2026-12-19,
   T-13: the VM is the primary brain because the Mac is not always on). Use `syncthing/stignore` as `.stignore` in `vault`.
   Give the folder trashcan versioning, 30 days, with the versions **outside** the vault (Mac
   `~/Library/Application Support/Syncthing/versions-vault`, VM `/srv/baton/syncthing-versions/vault`), so a bad sync on
   one side can be undone. Syncthing runs tailnet-only (no discovery, no relays). On the VM, also tick the folder's
   Advanced, Ignore Permissions: otherwise Syncthing applies the Mac's modes, which clears the setgid bit on new
   folders, so later files in them lose group `baton-agent`. Check after a new project folder arrives:
   `stat -c '%A %G' /srv/baton/vault/02_Projects/<new>` shows `drwxr-s---`-like bits and group `baton-agent`.
5. The VM writes the vault directly; there is no brain write queue any more (T-13). Baton (user `baton`) writes notes
   with the brain rules: a flock per note in ``brain_lock_dir` (set it to the lock dir your other brain tools use)`, atomic replace, never `09_Archive/`,
   and a refusal next to a conflict copy (`*.sync-conflict-*` or iCloud's `Name 2.md`). Dispatched agents have no brain
   MCP: their prompt names the project's note as a file in `/srv/baton/vault`, which they may read and not write.
   If the old `brain-queue` folder is still set up, remove it from Syncthing on both sides; the next bootstrap removes
   the empty `/srv/baton/brain-queue` (one with files in it is closed to agents and kept for you to check).
   Limit: a phone edit goes iCloud -> Mac -> VM, so it reaches the VM only while the Mac is on.

Check: a new note on the Mac appears in `/srv/baton/vault` within a minute; Connectors, Syncthing shows "idle".

## 10. Backups

The backup repo lives outside the `baton` organisation (prerequisites), so the bot's key cannot reach it. The VM gets a
second key, added to that one repo as a deploy key with write access (repo Settings, Deploy keys). Forgejo does not
accept the bot's key as a deploy key, and a deploy key reaches only its repo. On the VM (`HOST`, `PORT` as in step 7;
`known_hosts` already pins the host key):

```sh
sudo -u baton -H ssh-keygen -t ed25519 -f /srv/baton/.ssh/backups_ed25519 -N '' -C <vm-host>-backups
# add /srv/baton/.ssh/backups_ed25519.pub as a deploy key with write access on the backup repo only
REPO=ssh://git@$HOST:$PORT/<owner>/baton-backups.git
SSHCMD='ssh -i /srv/baton/.ssh/backups_ed25519 -o IdentitiesOnly=yes'
sudo -u baton -H env GIT_SSH_COMMAND="$SSHCMD" git clone "$REPO" /srv/baton/backups
sudo -u baton -H git -C /srv/baton/backups config core.sshCommand "$SSHCMD"
sudo systemctl enable --now baton-backup.timer baton-weekly.timer
B backup --to /srv/baton/backups     # first one by hand
```

Protect `main` on the backup repo (no force push, no deletion); Baton never writes `main`. The branch protection must
not match `backups-*`: the deploy key creates those and deletes the old ones (below). That makes the newest weeks
deletable by whoever holds the deploy key, which is user `baton` on the VM (`/srv/baton/.ssh` is closed to the runner
and the agents); the accepted trade-off for a repo that does not grow forever.

`baton backup` snapshots `state.sqlite` with `VACUUM INTO` into a 0700 temp dir and tars it with
`credentials/*`, `config/config.toml` (the server config, which holds no secrets) and the Syncthing device identity
(`syncthing/cert.pem`, `key.pem`, `config.xml`, and the GUI's `https-*.pem` if present; read from `--syncthing`, default
`~/.config/syncthing`; a missing file is skipped; in the server role a `config.toml` that cannot be read fails the backup, elsewhere a missing one means the defaults were in use and nothing is archived). The tar streams into the
`age` binary, which encrypts it to the `backup-age-recipient` credential (and, when set, the optional
`backup-drill-recipient`, see step 12); the plaintext is removed on every path and no key or path reaches argv. The
archive `baton-<UTC time>.age` stays in the working tree (the 14 newest, `--keep`) for a quick local restore.

*Backup repo growth.* Committing a full encrypted database every night to one branch grows the repo for ever (an
encrypted file does not delta-compress, and `main` cannot be squashed or force-pushed). Baton commits to one **orphan
branch per ISO week** instead: `backups-2026-W51`, `backups-2026-W52`, and so on (UTC, like the file names). The
first backup of a week starts a branch with no parent; later ones in that week add a commit to it, so a branch holds at
most seven archives and nothing is ever rewritten or forced. A mid-week clone (a rebuilt VM, a restored directory)
fetches that week's branch from the remote and continues it, so its push stays a fast-forward.

**Decision for the owner: deleting old weeks.** By default **nothing is deleted** (`[backup] prune_weeks = 0`): the VM only
ever appends to the backup repo, so a compromised VM cannot remove history through its deploy key beyond what a push
of new branches can do, and the repo grows by about one week of archives per week (an encrypted database does not
compress; at tens of MB per archive that is hundreds of MB a week, so decide before it is large). The alternative is
`prune_weeks = N` (at least 2; the command-line `--prune-weeks N` overrides it): after every push `baton backup`
deletes the branches beyond the newest N on the remote with a plain `git push origin --delete` (which the protection of
`main` does not touch) and in the local clone, expires the reflog and runs `git gc --prune=now` there. The trade-off:
the deploy key can then delete old backups (an attacker on the VM could delete them all but the newest), in exchange for
a bounded repo. The remote's objects of a deleted branch go with the next repository GC of Forgejo (its `git_gc_repos`
cron job; run it from Site administration, Monitoring, if you want the space back at once). A failed delete is an error
of the unit, after today's backup is already pushed. If you turn it on, also set `BATON_DRILL_MAX_WEEKS` for the
restore drill to N+1 (a drop-in on `baton-restore-drill.service`), otherwise the drill does not count branches. It stages
only that week's `baton-*.age` files (new ones and rotated-out deletions) and `.gitignore`, to which it adds `*.partial`,
so a half-written file, a stray file or an older week's archive never gets into the commit.

Restore from a week that still exists: `git -C /srv/baton/backups fetch origin backups-2026-W51 && git -C /srv/baton/backups show FETCH_HEAD:baton-<time>.age >~/b.age`,
then step 12. The one-time transition: the clone may still be on `main` with the old history; the first run switches it
to the week's branch and leaves `main` as it is (the old history there stays, it is not extended). If you want it gone,
recreate the repo or delete the files from `main` once by hand.
Repos need no backup (Forgejo has them) and neither does the vault (Mac and iCloud).
Check: `systemctl list-timers 'baton-*'`; the Forgejo repo shows the week's branch with the new commit (and, with
`prune_weeks` set, at most that many `backups-*` branches); `journalctl -u baton-backup` is clean.
A failed backup sends an alert, and `baton health` alerts when the newest backup is older than 36 hours (see Alerts, health checks and retention).

## 11. First home move, first agent run

On the Mac: `baton home move baton` previews, then asks for confirmation (or pass `--yes`). It refuses on an active run,
a dirty tree, a merge in progress or gitleaks findings, pushes `main` and local non-`baton/*` branches, and registers the
project on the server, which clones it.

Projects whose remote is already a repo of an adopted organisation (`forgejo_adopt_owners`, step 7) are adopted, not
duplicated: the preview says `adopt existing repo home/<name>`, the bot only needs Write there, and the push is
atomic and never forced (a repo that has diverged from the Mac makes the move fail with nothing marked homed:
reconcile `main`, then run it again). `--create` makes a new `baton/<name>` instead. Adopted clones live in
`/srv/baton/repos/<owner>@<name>`. To re-point a project that was already moved as `baton/<x>`, on the server as user
baton: `B home rekey <x> <owner>/<repo>` previews; add `--yes` to apply. It pushes without force, switches the
clone's `forgejo` remote and the key, and archives the old `baton/<x>` repo only if the bot is admin there; as a Write
member it is not, so it prints the step to do by hand (Forgejo: the old repo, Settings, Archive this repository). The
Mac follows on its next poll (its `forgejo` remote is re-pointed; check with `git remote get-url forgejo`).

Then create one small item (`baton add --owner agent --size s "..."` on the server UI or CLI), move it to Ready from the browser,
and watch the run finish on the VM. Review it, press Merge, and on the Mac run `git pull`. Only your browser session can start VM work.
Check: the Merge commit shows up in Forgejo and in the Mac's working tree after `git pull`.

## 12. Restore drill (do it once by hand, then it runs every week)

**By hand, once.** On the VM (or any machine with `age`, `tar`, `sqlite3`), with the private key copied there temporarily
(from the Mac: `deploy/backup-key.sh to-vm <vm-host>`, which takes it from Vaultwarden and writes `~/baton-backup.key`, 0600,
over ssh stdin), and `deploy/` uploaded as in step 2 (`~/baton-deploy`):

```sh
sudo -u baton -H git -C /srv/baton/backups pull --ff-only   # uses the deploy key (core.sshCommand)
sudo sh -c 'ls -1 /srv/baton/backups/baton-*.age | tail -1'
sudo ~/baton-deploy/restore.sh --identity ~/baton-backup.key --scratch ~/drill --expect-extras /srv/baton/backups/<newest>.age
```

`--scratch` unpacks into a 0700 directory, runs `PRAGMA integrity_check`, checks that the database has Baton's
migration table, lists table count and credential names (never values), says whether `config.toml` and the Syncthing
identity are in the archive (`--expect-extras` makes a missing one an error; backups from before T-55 have neither), and
touches nothing else. `--extras DIR` also copies `config/` and `syncthing/` out of the archive into `DIR` (0700) so you
can put them back by hand on a new VM (`config.toml` under `/srv/baton/.config/baton/`; `cert.pem`, `key.pem` and
`config.xml` under `/srv/baton/.config/syncthing/` while `syncthing@baton` is stopped; the same device ID then needs no
re-pairing). Delete the scratch dir and the private key afterwards (`shred -u`).

**Every week.** `baton-restore-drill.timer` (Mondays 05:30 in the host's time zone, `Persistent=true`) runs
`baton-restore-drill.service` as user `baton`, which runs `/usr/local/lib/baton/restore-drill.sh` on the newest archive.
The backup private key is deliberately not on the VM, so the drill does what it can without it and does the full
`restore.sh --scratch --expect-extras` only when a **drill key** is installed:

- Always: the newest archive is at most 3 days old, starts with age's header and an X25519 recipient stanza, is not
  tiny and not less than half the size of the one before it; when the clone has an `origin`, the remote's branch of that
  archive's week is at the same commit as the local one (the archive is off the host) and the remote has no more than
  8 `backups-*` branches (old weeks are being deleted).
- With a drill key: the script decrypts the archive into a 0700 directory in the unit's private `/tmp` and runs
  `restore.sh --scratch --expect-extras` on it (integrity, migration table, credentials, `config.toml`, Syncthing identity).
  The directory is removed on every exit path.

On success it touches `/srv/baton/backups/.restore-drill-ok`. A failure makes the unit fail: `baton-alert@.service` records
the alert (Health strip, Telegram), and `baton health` clears it once the unit is healthy; `baton health` also alerts
(`restore-drill-age`) when the stamp is older than `[health] restore_drill_max_age_days` (default 10; no stamp at all means
the timer is not installed and is not checked). Enable it once: `sudo systemctl enable --now baton-restore-drill.timer`;
test it: `sudo systemctl start baton-restore-drill` and `journalctl -u baton-restore-drill -n 30`.

*The drill key is optional and a security decision.* Without it the weekly drill cannot prove that the newest backup
decrypts (the age header only says it is shaped like one). To get that proof, create a second key pair
(`age-keygen -o drill.key`, which prints the public key), write the public key into
`/etc/baton/credentials/backup-drill-recipient` and the private key file into `/etc/baton/credentials/backup-drill-identity`,
both as user `baton` with mode 0600 (`sudo -u baton -H sh -c 'umask 077; cat >/etc/baton/credentials/backup-drill-identity' <drill.key`;
there is no connector for them, and the public key is no secret). New backups are then encrypted to both keys. Anyone who can read that file and the backup repo can then decrypt the backups, which the main key's
absence from the VM prevented; the VM already holds the same secrets in `/etc/baton/credentials`, so a compromise of user
`baton` loses nothing more, but a compromise of Forgejo plus a copy of that file would. Remove the credential and the
recipient to go back. The default is off.

A real restore on a fresh, bootstrapped VM (deploy the binary first so `/usr/local/lib/baton/baton` exists):

```sh
sudo ./restore.sh --dry-run --identity ~/baton-backup.key ~/baton-xxxx.age     # read the plan
sudo ./restore.sh --identity ~/baton-backup.key ~/baton-xxxx.age
```

It first copies `/etc/baton/credentials` to `/etc/baton/credentials.pre-restore-<time>` (root, 0700), then stops baton, moves
the current `state.sqlite` with its `-wal` and `-shm` to `state.sqlite.pre-restore-<time>` (plus `-wal`, `-shm`, so the copy
still opens with everything that was in the WAL), writes the database and credentials as user baton (0600), regenerates
the drop-ins, starts baton and waits for `/healthz`. If anything fails after the stop, including `/healthz`, it puts the
previous database and credentials back, keeps the restored ones as `*.failed-restore-<time>`, starts baton and exits
non-zero. Credentials that are not in the backup stay as they are. Delete the `pre-restore` copies once the restored
service is fine (the credentials copy holds secrets). Cloudflare and Tailscale joins are
not in the backup: on a new VM join the tailnet and add the public hostname to a tunnel again (steps 3 and 4), then re-pair Syncthing.

## Updating

- New binary: `BATON_DEPLOY_USER=ubuntu deploy/deploy.sh <vm-host>`. Roll back by hand: `ssh <vm-host> 'cd /usr/local/lib/baton && sudo ln -f baton.prev baton.new && sudo mv -f baton.new baton && sudo systemctl restart baton-runner baton'`.
  `baton-runner` starts only a binary that passes `baton runner --check-features`; for one from before that, see
  "Apply on the existing VM", Rollback.
  To also go back to the database from before a deploy: stop baton, then as user baton move `state.sqlite` (and `-wal`,
  `-shm`) aside and copy `state.sqlite.pre-deploy-<time>` to `state.sqlite`, then start baton.
- New units (alerts, health check): see "Alerts, health checks and retention", Install on the VM.
- Tool or unit changes: bump the version and checksums in `bootstrap.sh`, upload `deploy/` again (step 2) and rerun it (every step checks first).
- Tests for these scripts: `deploy/deploy_test.sh`. `systemd-analyze verify` runs inside it when available.

### Update: where agents run, spending limits, plan limits (2026-12-19)

- VM: deploy the new binary as above. Migration 00012 (plan limits table, monthly columns of the pooled
  spend, a device column on usage with a backfill) runs on start. No config change: the `[dispatch]`
  values stay the defaults; overrides are set in Settings > Spending and audited as `settings` events.
- Mac: install the same build, then run `baton hooks install` once. It sets Claude Code's `statusLine` to
  `baton statusline`, keeping the previous command in `~/.local/share/baton/statusline-previous.json` and
  running it with the same input, so the status line looks as before. `baton hooks uninstall` restores the
  previous value. `baton hooks status` shows it. Until the Mac runs the new build, the server shows no
  Claude plan limits (VM runs use `claude -p`, which has no status line) and treats the Mac's monthly
  spend as 0. Settings > Spending names a satellite that sends no month spend.
- Months for the monthly budget start at midnight in `[dispatch] time_zone` (default: the host's own zone) on
  both sides; the server sends its zone to the Mac. Set it only if the default is wrong, and make it match the VM's
  system time zone (step 2).
- Migration numbering: an early build of this branch numbered the visibility migration 00011, which main
  uses for `sat_brain_seen`. No deployed server or satellite ever ran it. A development database that did would skip
  main's 00011 and fail on 00012, so `state.Open` detects exactly that state (version 11 applied,
  `plan_limits` present, `sat_brain_seen` missing, no version 12), creates `sat_brain_seen` and records
  00012 as applied in one transaction, and logs a warning. Nothing else is touched.
- Work profile: switching uploads off for a project (or untracking or removing it) on the Mac makes the Mac
  withdraw it; the server then deletes every row it held for that project (titles, runs, file names).
  The first export after updating the Mac also withdraws what an older build sent for projects that are
  no longer sent. Moving a project to the server keeps the Mac's run history for it.
- Plan limits: Costs > Plan limits > Clear deletes one reading (audited). It does not stop a
  device that keeps sending bad readings; the next batch records them again. If a device misbehaves,
  revoke it (Settings > Devices), then Clear its readings.

### Update: Ask, the orchestrator chat (T-32)

- VM: deploy the new binary as above. Migration 00020 (`orchestrator_messages`) runs on start. Optional
  `[orchestrator]` keys (`model`, `per_message_usd` (per model call; a message may take two), `daily_usd`; defaults sonnet, 0.20, 5.00) are in
  `config.toml.tmpl`; no change is needed to use the defaults. The chat uses the `claude-token` connector like
  `baton retro`; with no token or when the call fails, Baton still files messages as typed. The model calls'
  transcripts land in the `baton` user's `~/.claude/projects` and are ingested like retro's, so Costs shows them
  as unassigned.
- Mac: install the same build to let the server add tasks to Mac projects (the satellite command `add`); an older
  Mac answers "refused" and the card shows it as failed. Nothing else changes on the Mac.
- A project made by Ask starts with agents held (`dispatch_hold`): allow it on the Projects page. The bot cannot set
  branch protection (not an admin); the card says so when `main` is not protected.

### Update: agent tools (T-74)

- On by default in the server role: agents on the VM get Baton's MCP server `batonrun` on `127.0.0.1:7423`
  (`[agent_tools]` in `config.toml.tmpl`; `enabled = false` turns it off, `listen` moves it, loopback only). They can
  search and read notes in `02_Projects`, `04_Methodology` and `06_Knowledge` (not `Digests`), file held follow-up
  tasks (`#held`, `#agent-proposed`, at most 5 a run) and propose decisions (at most 2) in their own project. Runs on a
  provider profile (DeepSeek, OpenRouter) get no brain tools and no vault file named in their prompt (the readable
  folders stay readable on disk for them); Codex runs keep the brain tools. The Activity events of kind `agent_tool`
  show every call, refused ones with a reason code.
- The runner unit now shows agents only those three vault folders (a read-only tmpfs over `/srv/baton/vault`, the
  folders bound back read-only, `06_Knowledge/Digests` masked).
- Preflight on the VM, before installing the unit: `sudo test -d /srv/baton/vault/06_Knowledge/Digests && echo ok`.
  `/srv/baton/vault` must be the vault (`vault_path` in `/srv/baton/config.toml`), and the digests folder must exist
  (`sudo -u baton mkdir -p /srv/baton/vault/06_Knowledge/Digests` if not): systemd skips a missing one, and the runner
  then does not report the allowlist, so Baton names no vault file to agents and raises the alert `vault-allowlist`. Notes that mention a restricted term inside the three folders stay readable by agents (accepted risk,
  decision D-15).
- Deploy the new binary, then upload `deploy/` and install the new runner unit, `sudo systemctl daemon-reload`, and
  restart `baton-runner` and `baton`.
- Check:
  - `ss -ltnp | grep 7423` shows `baton` listening on 127.0.0.1 only.
  - The allowlist applies to the agents: `pid=$(systemctl show -p MainPID --value baton-runner); sudo nsenter -t "$pid" -m -- ls /srv/baton/vault`
    lists only `02_Projects`, `04_Methodology` and `06_Knowledge`, and `... ls /srv/baton/vault/06_Knowledge/Digests`
    fails with "Permission denied"; during a run, `sudo readlink /proc/$pid/ns/mnt /proc/<agent pid>/ns/mnt` prints
    the same namespace twice.
  - `sudo grep /srv/baton/vault /proc/$pid/mountinfo` shows the tmpfs (`ro`) and the binds; no ops alert
    `vault-allowlist` after the first run (the alert means Baton names no vault file to agents: the unit is not
    in place, the digests folder is missing, or `vault_path` in `config.toml` is not `/srv/baton/vault`).
  - After the first run, Activity lists its calls (events of kind `agent_tool`); the journal of `baton` has no
    `agent tools stopped`.
- If the listener fails, Baton raises the ops alert `agent-tools` and runs go on without the tools until `baton`
  restarts, which clears it.

### Update: plugins (T-114)

What plugins are and what they may do: [docs/plugins.md](../docs/plugins.md).

- Needs the agent tools (above). One database migration, applied at the first start of the new binary.
- Order: deploy the new binary, upload `deploy/`, run the installer (section 2) once: it installs `baton-plugin@.socket` and
  `baton-plugin@.service`, enables the sockets of 16 slots and updates `baton.service` (its new
  `RuntimeDirectory=baton-plugin-gates`). Then `sudo systemctl restart baton`. Without this step only plugins that are
  addresses work, and the page says so.
- Check: `systemctl list-sockets 'baton-plugin@*'` lists 16 sockets, `ls -ld /run/baton-plugin /run/baton-plugin-gates`
  shows the second one as `drwxr-x--- baton baton`, and the journal of `baton` does not say `plugin slots are not installed`.
- A slot is a unit that starts when Baton uses its plugin and ends ten minutes after the last call; `systemctl status
  baton-plugin@1` shows it. Of the plugin's error output Baton keeps the last
  4 KB, without its keys: on the page when a check fails, in the journal of `baton` when a call cannot start it.
- Going back to an older Baton: `sudo systemctl disable --now baton-plugin@{1..16}.socket`. Files of git plugins are in
  `/srv/baton/plugins`; keys are in the credentials store as `plugin-<name>--<key>` (small letters, dashes for underscores).
- After a change to the units run `deploy/plugin_sandbox_test.sh` on a throwaway machine, never on the server: it tries
  to break out of a slot.

## Agent isolation

Dispatched agents run as user `baton-agent`, never as `baton`, which holds the server's secrets (TOTP secret, pepper,
Claude, Forgejo and Telegram tokens) and writes the login database. The runner that starts them is a third user,
`baton-runner`, which agents cannot signal, freeze or impersonate.

| Path | Owner, mode | Agents |
| --- | --- | --- |
| `/srv/baton` | `baton`, 0711 | traverse only |
| `/srv/baton/repos`, `/srv/baton/vault` | `baton:baton-agent`, 2750 (files 0640; new vault files 0644) | read, never write: the runner unit leaves only `/srv/agent` writable, whatever the file modes (Baton and Syncthing, as `baton`, write the vault) |
| `gomod` | `baton`, group `baton-agent`, 2750 | read only |
| `state.sqlite*`, `.config`, `backups`, `.ssh`, `syncthing-versions`, everything else in `/srv/baton` | `baton` only (no "other" bits) | none |
| `/etc/baton/credentials` | `baton`, 0700 | none |
| `/srv/agent` (home of `baton-agent`) | `baton-runner:baton-agent`, 0750 | traverse only |
| `/srv/agent/work` | `baton-runner:baton-agent`, 2750; each `work/<run>` 0770 | their own run dir |
| `/srv/agent/logs`, `/srv/agent/out` | `baton-runner:baton`, 2750 (files 0640) | none; Baton reads them |
| `/var/lib/baton-runner` (Codex login) | `baton-runner`, 0700 (file 0600) | none |
| `/etc/baton-runner` (config, gitconfig) | `root`, 0755 (files 0644) | read |
| the runner's cgroup subtree | `baton-runner`, kernel default modes | none |

`baton serve` sends each run to `baton runner` (`baton-runner.service`, user `baton-runner`, only `CAP_SETUID` and
`CAP_SETGID`, which it drops from its inheritable and ambient sets at start) over `/run/baton-runner.sock`, which systemd
creates from `baton-runner.socket` (root, group `baton`, 0660; `baton-agent` is not in group `baton`). The runner accepts
only Baton's uid (SO_PEERCRED). Every process of a run (git, Claude or Codex, the gate, the helper) starts as
`baton-agent` (uid, gid, no supplementary group) directly in the cgroup `run-<run>` of the runner's delegated subtree.
The runner owns that subtree, so agents cannot freeze or kill the runner or another run, move themselves out of their
cgroup or create cgroups; cancel and timeouts write `cgroup.kill`. Run flow: the runner makes `work/<run>`; as
`baton-agent` it clones the project read-only from `/srv/baton/repos/<name>` into `work/<run>/repo`, sets up a fresh
HOME (`work/<run>/home`, with a copy of the Codex login for Codex runs), runs the agent with a clean environment (its
own temp and Go dirs, `GOFLAGS=-modcacherw`, the push guard), kills the cgroup, runs the gate there (`baton runner
helper gate`), and git writes the bundle to the runner's stdout, which the runner stores as `out/<run>.bundle`. The
helper then exports the session logs (regular files only, at most 64 MiB per run, never the Codex login) to
`logs/<run>/{claude,codex}`, and removes the run dir. At start and after every run the runner also removes, in the
background, any `work/<run>` no run owns (left by a stopped runner or a failed cleanup), as `baton-agent` through the
helper, then the dir; what it cannot remove it logs ("run dir left behind") and tries again after 1 minute, doubling up
to 1 hour. Baton copies the bundle, checks it, fetches only
`refs/heads/<run branch>` into its own repo and pushes it to Forgejo; Review and Merge use Baton's repo. Logs:
`/srv/agent/logs/<run>/agent.log`; the runner's own: `journalctl -u baton-runner`. Baton and the weekly job run with
`UMask=0027`, so what they add to the repos stays readable for the agents' group.

Tailscale (the owner, in the admin console): give the VM node a tag (for example `tag:baton-vm`) so it carries no user
identity, and allow it nothing in the ACL beyond what Syncthing and SSH need. The runner unit already denies agents
the tailnet; the tag limits what anything else on the VM can reach.

### Apply on the existing VM (third user, after the second deep review)

Bootstrap takes `/srv/agent` over from `baton-agent` and refuses while any `baton-agent` process runs, so stop the
runner first (and Baton and the socket, so nothing starts a run or the old runner meanwhile). On the Mac, from the repo:

```sh
scp -r deploy <vm-host>:baton-deploy
ssh <vm-host> 'sudo systemctl stop baton baton-runner.socket baton-runner'
ssh <vm-host> 'cd baton-deploy && sudo ./bootstrap.sh --dry-run'    # read the plan
ssh <vm-host> 'cd baton-deploy && sudo ./bootstrap.sh'              # user baton-runner, /srv/agent takeover, Codex login move, unit
BATON_DEPLOY_USER=ubuntu deploy/deploy.sh <vm-host>                 # new binary; restarts baton-runner (and its socket) and baton
ssh <vm-host> 'journalctl -u baton-runner -b --no-pager | grep -E "self-check passed|listening"'
```

Bootstrap removes the run dirs earlier runs left (Go's read-only module caches kept them, with a copy of the Codex
login) and `/srv/agent/.codex/auth.json` as `baton-agent`, and moves `/etc/baton-runner/codex-auth.json` to
`/var/lib/baton-runner/codex-auth.json` when it parses as a Codex login (otherwise it stops; remove the file and log in
again, step 7). Earlier logs and bundles keep their owner and stay readable for Baton through group `baton-agent`.
The runner refuses to start, with the reason in its journal, when the binary fails `baton runner --check-features`
(`ExecStartPre`), the cgroup subtree is not writable, `work/`, `logs/` or `out/` is not shared as in the table, or the
probe as `baton-agent` finds a capability, no `NoNewPrivs: 1`, an extra group or a writable cgroup file. The unit with
the feature check refuses the binary the VM runs before this deploy, so run `deploy.sh` right after bootstrap, as above.
Rollback: `deploy.sh` does not start a `baton.prev` without the feature check as the runner; it stops and disables
`baton-runner.socket` and `baton-runner` and prints the drop-in. For a binary from before the three-user runner (it
does not run as `baton-runner`) that is `User=baton-agent`, `Group=baton-agent`, empty `CapabilityBoundingSet=`,
`AmbientCapabilities=`, `StateDirectory=` and `ExecStartPre=` in
`/etc/systemd/system/baton-runner.service.d/rollback.conf`, and `chown -R baton-agent:baton-agent /srv/agent` while the
runner is stopped; for a three-user build from before the flag, only `ExecStartPre=`. Remove the drop-in before the next
deploy; that deploy enables both units again.

### Checks on the VM

Each line is one check; run them as an admin on the VM after applying. `R=/sys/fs/cgroup/system.slice/baton-runner.service`.

- Users: `id baton-runner` lists only group `baton-runner`; `id baton-agent` lists neither `baton` nor `baton-runner`.
- Runner identity: `ps -o user=,pid= -p "$(systemctl show -p MainPID --value baton-runner)"` prints `baton-runner`;
  `grep -E 'Cap(Inh|Eff|Amb)' /proc/$(systemctl show -p MainPID --value baton-runner)/status` prints `CapInh` and
  `CapAmb` 0 and `CapEff 00000000000000c0` (setgid, setuid). `journalctl -u baton-runner -b | grep 'self-check passed'`.
  `sudo -u baton-runner /usr/local/lib/baton/baton runner --check-features` prints the features;
  `systemctl show -p ExecStartPre baton-runner` names `runner --check-features`.
- Cgroup ownership: `stat -c '%U %a %n' $R $R/cgroup.procs $R/runner/cgroup.procs $R/runner/cgroup.freeze $R/runner/cgroup.kill`
  shows `baton-runner` with 755/644/644/644/200. As the agent user each of these fails with "Permission denied":
  `sudo -u baton-agent sh -c "echo 1 > $R/runner/cgroup.freeze"`, `sudo -u baton-agent sh -c "echo 1 > $R/runner/cgroup.kill"`,
  `sudo -u baton-agent sh -c "echo \$\$ > $R/cgroup.procs"`, `sudo -u baton-agent mkdir $R/escape`.
- During a run: `systemd-cgls -u baton-runner.service` shows the runner alone in `runner` and the agent in `run-<id>`;
  `ps -o user=,pid=,args= -u baton-agent` lists the agent's processes as `baton-agent`, and `grep CapEff /proc/<pid>/status`
  of one of them prints 0 and `grep NoNewPrivs /proc/<pid>/status` prints 1. Sweep: as root while idle,
  `mkdir $R/escape && sh -c "echo \$\$ > $R/escape/cgroup.procs; exec setpriv --reuid=baton-agent --regid=baton-agent --init-groups setsid sleep 3600" &`;
  after the next run (or `systemctl restart baton-runner`), `pgrep -u baton-agent sleep` prints nothing and `$R/escape` is gone.
- Layout: `stat -c '%U:%G %A %n' /srv/agent /srv/agent/work /srv/agent/logs /srv/agent/out /var/lib/baton-runner /var/lib/baton-runner/codex-auth.json`
  matches the table; `sudo -u baton-agent ls /srv/agent/out /srv/agent/logs` and `sudo -u baton-agent cat /var/lib/baton-runner/codex-auth.json`
  fail; `sudo -u baton ls /srv/agent/out /srv/agent/logs` works.
- Run dirs: after a run of a Go project, `ls -A /srv/agent/work` is empty and `journalctl -u baton-runner | grep 'run dir left behind'`
  prints nothing. Leftovers: while idle, `sudo install -d -o baton-runner -g baton-agent -m 0770 /srv/agent/work/r-1-0` and
  `sudo -u baton-agent touch /srv/agent/work/r-1-0/x`; after `systemctl restart baton-runner` the dir is gone and the
  journal shows "removing a run dir left behind".
- Codex login: `sudo -u baton-runner codex --version` and `command -v codex` as baton-runner work (the refresh uses it). In
  a Codex run, `$HOME/.codex/auth.json` has an empty `refresh_token`. When the access token nears its `exp`, the next
  Codex run logs "refreshed the codex login" first, `/var/lib/baton-runner` holds only `codex-auth.json` afterwards, and
  the run works without a new login.
- Secrets: `sudo -u baton-agent cat /srv/baton/state.sqlite /srv/baton/.config/baton/config.toml /etc/baton/credentials/claude-token`
  fails three times; `sudo -u baton-agent git -C /srv/baton/repos/<name> log -1` works.
- Socket: `stat -c '%U:%G %a' /run/baton-runner.sock` prints `root:baton 660`;
  `sudo -u baton-agent python3 -c 'import socket; socket.socket(socket.AF_UNIX).connect("/run/baton-runner.sock")'`
  fails with "Permission denied". `journalctl -u baton-runner -b | grep activated=true`.
- Fresh HOME: two runs in a row; the second's `agent.log` shows no trace of a file the first wrote to `$HOME`.
  `cat /etc/baton-runner/gitconfig` shows `hooksPath = /dev/null`.
- Network (as root): `mkdir $R/netcheck; sh -c "echo \$\$ > $R/netcheck/cgroup.procs; exec setpriv --reuid=baton-agent --regid=baton-agent --init-groups sh -c 'curl -sS -m5 http://169.254.169.254/ ; curl -sS -m5 http://100.100.100.100/ ; curl -sS -m5 -o /dev/null -w %{http_code} https://api.anthropic.com/'"; rmdir $R/netcheck`
  prints two connection errors and then an HTTP code. `resolvectl status` and `/etc/resolv.conf` point at 127.0.0.53
  (not 100.100.100.100), otherwise agents have no DNS.
- Syncthing: `ss -ltn | grep 8384` prints nothing; `ls -l /srv/baton/.config/syncthing/gui.sock` exists; Connectors,
  Syncthing shows "idle".
- git: bootstrap prints `ok: git version 2.53.0 checks bundle objects on fetch`.
- End to end: a run started in the browser reaches In review, its log is under `/srv/agent/logs/<run>/`, its cost shows
  in Costs, and `/srv/agent/out` is empty afterwards. Cancel a run that has a commit: its branch is imported at once
  (no Baton restart needed).

## Alerts, health checks and retention

What tells you something broke, and what keeps the disk and the database from filling up.

**Alerts.** `baton alert --unit NAME [--message TEXT]` records a problem: an `alert` event, a row in `ops_alerts` and,
when the Telegram connector is set up, a Telegram message. Without Telegram (no bot token or chat ID) it only logs the
reason; the alert is still recorded and the Health strip shows it (a red "Problem" item, `alerts` in `GET /api/system`)
until it is cleared. The other notification channels (Discord, Slack, Mattermost, ntfy, Gotify, Matrix, webhook) get the message too. Five units run it when they fail, through `OnFailure=baton-alert@%n.service`: `baton`,
`baton-runner`, `baton-backup`, `baton-weekly` (the weekly job runs its steps one after the other and fails at the
end if any step failed) and `baton-health`. `baton` and `baton-runner` also have `StartLimitIntervalSec=5min` /
`StartLimitBurst=10`: a crash loop (more than 10 starts in 5 minutes) ends in "failed" and so reaches `OnFailure=`;
`deploy.sh` runs `systemctl reset-failed baton baton-runner` before its restarts, so a unit that hit the limit does not
refuse the deploy's restart. If the database is broken or full, `baton alert` still sends Telegram and a line without details to the other channels except Matrix (chat ID from the
connector's setting, read through a read-only handle, else `server.telegram_chat`) and exits 1 because nothing was
recorded; such a notification goes out at most once an hour per alert (`<data_dir>/alert-throttle.json`), so a failing
5-minute timer does not message you every 5 minutes (if that file cannot be written either, it sends). `baton-alert@.service` runs as user `baton` (it writes the database and reads the Telegram
credentials), hardened like `baton-backup.service`, and has no `OnFailure=` of its own.

**Health check.** `baton-health.timer` runs `baton health` 3 minutes after boot and every 5 minutes after that. It
checks that `baton.service`, `baton-runner.socket`, `cloudflared.service` and `syncthing@baton.service` are active
(a unit that is not installed is skipped), that `baton-runner`, `baton-backup`, `baton-weekly`, `baton-health` and `baton-restore-drill` are
not in the failed state, that none of them is restarting after failures (systemd shows that as "activating" with the
sub-state auto-restart, which is how a crash loop looks before the start limit is reached), that none restarted 3 or
more times since the previous run (`NRestarts`, kept in the database between runs; a slow crash loop looks active
whenever it is looked at; it has its own alert, `<unit>:restarts`, which closes only after 2 runs in a row without growth, so a slow loop does not flap), that `/` and `/srv` are below `[health] disk_percent` (default 85; one report when both are one filesystem), that the newest
`baton-<time>.age` in the backup directory is not older than `[health] backup_max_age_hours` (default 36; only when the
directory holds backups, `0` turns it off), and that `http://127.0.0.1:7420/healthz` answers 200 (not asked while the
`baton` unit is down). `/healthz` itself answers only `{"status":"ok"}` (200) or `{"status":"error"}` (503): it is the one
route that needs no login, so it no longer shows the version, the connector counts or the sync age (T-55; an external
monitor that read those keys must use `baton health` or the UI instead). It alerts only when a problem appears and says "recovered" once when it is gone; a problem that
stays is silent, and the alert of a failed unit is cleared by the first run that finds the unit healthy again. Alerts
with a name the check does not examine (a manual `--unit test`) stay until `baton alert --unit test --clear`.
It also looks inside Baton (only while the `baton` unit is up; each has its own alert name and clears when it passes):
`runner` (the runner's unix socket answers an alive request), `dispatcher` (the dispatcher ticked within
`[health] dispatcher_stale_min`, default 10), `telegram-poller` (the poller reported within 15 minutes, when the Telegram
chat is set up), `runs-overdue` (no run is still "running" `[health] run_overdue_min`, default 30, past its deadline: its
size timeout plus the check timeout), `forgejo-sync` (the last fully successful sync round is not older than
`[health] sync_lag_min`, default 30, and fewer than 3 rounds in a row failed: that is how a failing push to Forgejo shows),
`restore-drill-age` (step 12) and the failed state of `baton-restore-drill`. They read the heartbeats Baton writes into its
database and ask the runner socket directly; there is deliberately no `/healthz-internal` HTTP route (loopback is shared with
the agents, and the Access middleware exempts only `/healthz`). `0` turns a limit off. A panic in a goroutine of Baton raises an alert
`panic:<name>` that `baton health` clears after 24 hours (see Resource limits and panics below).
`baton health --dry-run` prints the problems and records nothing. `baton-health.service` runs as user `baton` with the
alert unit's hardening, except `ProtectProc=` and `ProcSubset=`: `systemctl show` (any user may ask systemd for a unit's
state) looks at `/proc/1`, which `ProtectProc=invisible` hides. It exits 0 with problems; a failing
`baton-health.service` (`systemctl --failed`) means it could not read the config or write the database.

**Install on the VM.** Deploy the binary first (`deploy.sh`, above), then upload `deploy/` and rerun `bootstrap.sh`
(see Updating: it installs `baton-alert@.service`, `baton-health.service` and `.timer`, rewrites the `OnFailure=` lines
in the four units and reloads systemd; it enables the health timer when the installed binary has `baton health`).
Every later `deploy.sh` enables `baton-health.timer` after `/healthz` answers, when the unit exists. The weekly unit
runs `baton prune` first, so a binary from before it makes the next weekly run fail and alert: deploy the binary first.

**Test an alert.** On the VM:

```sh
sudo -u baton -H /usr/local/lib/baton/baton health --dry-run          # what the check sees; records nothing
sudo systemctl start baton-alert@baton-backup.service               # a failure report for a healthy unit
sudo -u baton -H /usr/local/lib/baton/baton alert --unit test --message "test alert"   # an alert nothing clears
sudo -u baton -H /usr/local/lib/baton/baton alert --unit test --clear
```

The second one shows a Problem in the UI and, with Telegram set up, a message; within 5 minutes `baton-health`
finds `baton-backup` healthy, clears it and sends "recovered" (`sudo systemctl start baton-health` runs the check now).
Check: `journalctl -u 'baton-alert@*' -u baton-health -n 20` and `systemctl list-timers 'baton-*'`.

**Retention.** Nothing else is deleted, so these bound the growth (`[retention]` in the Baton config; `0` keeps all):

- `event_days` (default 90): the weekly job runs `baton prune`, which deletes `events` and `brain_events` rows older
  than that (always keeping the newest row of each table, so ids never restart), then truncates the WAL, and runs
  `VACUUM` only when at least 20% of the database's pages are free. VACUUM needs free disk of about the database's
  size and holds the write lock while it runs, so Baton's writers wait for it (seconds for a database of a few hundred
  MB; Baton's busy timeout is 5 s). It records a `retention` event with the counts. `sat_brain_seen` (a few bytes per satellite event) and the other tables are not pruned,
  except those below. A step that fails does not stop the others; `baton prune` then exits 1 and the weekly unit alerts.
- `usage_rollup_days` (default 30): `usage` rows (one per model message, about 17,000 a day when busy) older than that
  are folded into one row per tool, session, project, model, device, day and priced/unpriced (the day is the budget's: `[dispatch] time_zone`, default the host's zone). The row that stays is
  the group's oldest, updated in place with the summed tokens and cost (`msg_key` becomes `rollup:<day>:<model>:...`), so
  every total in Costs is exact and the satellite's export cursor, which reads only rowids above it, never sends it again.
  The fold runs in chunks of 100 groups, each in a transaction that takes the write lock first (`BEGIN IMMEDIATE`) and reads
  its rows under it, retried a few times when the database is busy, so `baton serve` writing at the same time neither makes it
  fail with `SQLITE_BUSY_SNAPSHOT` nor waits long; a chunk that fails leaves the earlier chunks folded and the next run goes on.
  The message count of old days is lost (nothing reads it). On a satellite only rows it has already sent to the server are
  folded (none before the first export). Limit: reading an old transcript again from the start (a deliberate re-ingest, or
  `baton satellite backfill` of history older than this window after the roll-up) would count its messages a second
  time, so run a backfill before the data is 30 days old.
- `gate_run_days` (default 90): `gate_runs` rows older than that; each project's latest run stays however old, since the project view, the MCP gate status and the satellite export read it.
- `session_days` (default 90): `sessions` and `agent_sessions` that ended or were last seen earlier, and acknowledged
  `sat_commands`. Pending commands are never pruned, and each project's latest `sessions` row stays (it is the project's "last activity").
- `outbox_max` (default 50000, satellite): `sat_outbox` normally drains as the server stores items; after a long outage
  the oldest **usage, session and brain-event** rows beyond the cap are deleted. A withdraw (the privacy promise that the server forgets a
  project) and the state snapshots (project, item, run, gate, spend, totals, plan limit) are never dropped, so the queue may stay above the cap.
  The server loses only those events, never the Mac's own state. A drop is an event on the Mac and one small `dropped` item
  (counts only) that the server turns into the health-strip alert `mac-dropped:<device>` (gone by itself after 7 days) and an event. The cap is enforced by the
  Mac's push loop itself (every 15 s, also while the server is unreachable, with a warning in the log), not only by `baton prune`,
  which the Mac's weekly LaunchAgent runs as its first step (`com.baton.weekly`: prune, scan, ingest, audit, followups, retro).
  Redeploying a Mac: re-run `install.sh` so the weekly plist gets the new step.
- `agent_file_days` (default 30): the runner removes `/srv/agent/logs/<run>` and `/srv/agent/out/<run>.bundle` of
  finished runs older than that (by the entry's modification time), at start and after every run. They are owned by
  `baton-runner` (Baton only reads them through the group), so the runner does it, not the weekly job. A run that is
  running or being cleaned up is never touched; entries not named like a run's, and links, are left alone. The runner
  reads the key from `/etc/baton-runner/config.toml` (root's file; add a `[retention]` table there to change it, then
  `systemctl restart baton-runner`). The log path an old Blocked note names then no longer exists.

## Resource limits, panics, commands and the watchdog (T-55)

Baton is about to run agents without a person watching; this is what stops one bad run, one bad goroutine or a quiet
outage from taking the VM down unnoticed.

**Resource limits.** `baton-runner.service` (everything agents start lives in its cgroup tree) has `MemoryHigh=6G`
(throttle), `MemoryMax=7G` (OOM kill inside it), `TasksMax=8192` and `CPUWeight=50`, so on the 2 vCPU / 11 GB VM a runaway
run hits the runner's limits before it reaches `baton`, Syncthing, cloudflared or PostgreSQL, and `OOMScoreAdjust=500`
makes the kernel pick it first; `baton.service` has `OOMScoreAdjust=-500`. Per run, the runner (its unit has `Delegate=yes`
and `ProtectControlGroups=private`, so it owns a cgroup subtree) puts each run in its own `run-<id>` cgroup, started with
`CLONE_INTO_CGROUP`, and writes `memory.max` (`[server] run_memory_mb`, default 3072), `memory.oom.group=1` (an OOM kill takes
the run's processes together), `memory.swap.max=0` and `pids.max` (`run_pids_max`, default 2048) before the run's first process
exists. At start the runner enables `+memory +pids` in the delegated cgroup's `cgroup.subtree_control`; if the kernel
does not offer a controller it refuses to start and names the key to set to `0` (which turns that limit off). A run killed
by its memory limit fails with "(the run hit its memory limit of 3072 MB: N process(es) killed by the kernel)" appended to its error. The runner reads these keys from
`/etc/baton-runner/config.toml`'s `[server]` table (bootstrap writes none: the defaults apply). Check on the VM:
`systemctl show baton-runner -p MemoryMax -p TasksMax`, and while a run is going
`cat /sys/fs/cgroup/system.slice/baton-runner.service/run-*/memory.max`. Limits apply when the runner restarts
(`deploy.sh` restarts it; a run in progress is killed by a restart anyway).
The dispatcher also starts no run (and no routine, "Run now" included) while the VM is short of resources: free disk of
`/srv/baton` and the agent home below `[dispatch] min_free_disk_percent` (default 10) or available memory below
`min_mem_available_mb` (default 1536). The reason shows as the dispatcher's status ("host short of resources: ...") and in the log
once per change; the checks run in the server role only (a Mac has its own pressure and is not gated), and `0` turns each off.
The memory number is `MemAvailable` from `/proc/meminfo`. `baton.service` has `ProcSubset=pid`, which hides that file, so
the fallback is the sum of `MemFree + Active(file) + Inactive(file) + SReclaimable` over
`/sys/devices/system/node/node*/meminfo` (`/sys` stays readable under `ProtectKernelTunables`; that sum is how the kernel
derives MemAvailable, without its watermark term, so it reads a little high). Moving the gate into the runner would not help
(its unit has the same restriction), and the cgroup files are no substitute (the root cgroup has no `memory.current`). If
neither source can be read, the status says "memory check unavailable (...)" and the log warns once: runs start without the
memory gate rather than never, and the disk probe fails the same way. Check on the VM, once after deploying:
`sudo systemd-run --wait --pipe -p User=baton -p ProcSubset=pid -p ProtectProc=invisible -p ProtectKernelTunables=yes cat /sys/devices/system/node/node0/meminfo`
prints the node's memory (this is the one thing the tests cannot prove, since systemd does not run on the dev Mac).

**Panics.** Every goroutine Baton starts (the dispatcher's runs, the Telegram bot, routines, the serve loops, the runner's
connections, the satellite's command appliers) runs under `safego`: a panic is recovered, logged with its stack, raised as
an alert `panic:<name>` (at most one a minute per name; Telegram when set up; `baton health` clears it after 24 hours),
and the owner reacts: a dispatched run is marked failed with the reason "internal error (panic)", an HTTP handler
answers 500, a serve loop restarts after 5 s doubling to 1 minute. The process does not die.

**Satellite commands.** What the owner clicked expires fast, what they wrote keeps. A command that acts on the state of a
moment (Run, Merge, Send back, Discard, a home move or dispatch toggle) expires after **30 minutes** (a home move's
preview still has its own shorter limit); the server acks one the Mac never fetched in that time with
`expired: not applied`, so a Mac that comes back from a long sleep never replays a merge from yesterday. A task or answer
that the owner typed (`add`, `add_held` from the web or Telegram, `decide`) is content, not a click on a state: it lasts
**7 days**, so a task filed from Telegram while the Mac sleeps over lunch is still added when it wakes.

**HTTP.** `baton serve` sets `ReadHeaderTimeout` 10 s, `ReadTimeout` 60 s, `WriteTimeout` 10 min, `IdleTimeout` 2 min and a
64 KiB header cap; the live-event stream clears its write deadline itself, so it is not cut. Every response carries a
`Content-Security-Policy` (`default-src 'self'`, no inline script, `frame-ancestors 'none'`; styles allow inline for the
UI's component styles), `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`,
`Cross-Origin-Opener-Policy: same-origin` and a restrictive `Permissions-Policy`.

**Mac watchdog.** Every alert above comes from the VM, so a dead VM, a dead Baton or a broken tunnel says nothing. The
satellite (the Mac's `baton serve`) therefore watches the server: when no request to it has been answered for
`[satellite] watchdog_min` (default 10, `0` = off; an answer with an error below 500 counts as the server being there),
it shows a macOS notification "Baton server silent", repeats it every 6 hours while it lasts, and says when the server answers
again. A sleeping Mac restarts the count at wake-up, and an unpaired Mac watches nothing. The Mac's log now says
"server unreachable, queueing" at warning level once, every 10 minutes while it lasts, and "reachable again" at the end.
Telegram is added **only** if this Mac has its own bot: create a second bot with BotFather (the server's bot token never
goes to the Mac), `baton connector set` is not used; store its token in the Keychain
(`security add-generic-password -s baton -a watchdog-telegram-token -w` prompts for it; the service name is the one
`baton connector set` uses) and set `watchdog_telegram_chat = "<chat id>"` in `[satellite]` of the Mac's `config.toml`. The
token is read when an alert is sent, the chat ID with the rest of the config when `baton serve` starts: restart the
Mac's serve job (`launchctl kickstart -k gui/$(id -u)/com.baton.serve`) after editing the config; a token equal to the server's `telegram-token` is refused. With neither,
the notification is all there is. The Mac does not alert for a Mac that is asleep or off: for that, the VM's
Telegram alerts and `baton health` stay the signal.

**Apply on the existing VM.** None of this needs a config change (defaults apply). Deploy the binary (`deploy.sh`), then
upload `deploy/` and rerun `bootstrap.sh` (installs the changed `baton.service` and `baton-runner.service`, the restore drill
units and `restore.sh`/`restore-drill.sh` under `/usr/local/lib/baton`, then `systemctl daemon-reload`), then
`sudo systemctl restart baton-runner` (limits) and `sudo systemctl enable --now baton-restore-drill.timer`. The first backup
afterwards creates the week's branch. No migration is needed.

## Dispatch and security hardening (T-56)

Agents now run unattended (autopilot, Telegram autostart, routines), so a broken engine, an outage or a hostile page must not
empty the Ready column, burn the budget or reach the rest of the network.

**Circuit breaker.** A failed run is classified. *Infrastructure* (the engine or its API: rate limit, 5xx, overloaded,
crash; the runner unreachable; the network or Forgejo; the host killing it for memory) puts the item back in Ready with a note,
retried after 5 to 15 minutes (random), at most 3 times, then Blocked. *Task* failures (gates failed, the agent gave up, review
rejected, the run's own memory limit) Block as before. Per project, 3 failures in a row skip the project for an hour (the reason
is in the dispatcher panel and the Projects view). Across projects, 3 infrastructure failures within 30 minutes trip the global
breaker: the dispatcher, routines, the autopilot and Telegram `/run` start nothing (the owner's browser Run still works), one
Telegram alert goes out, and Baton probes the runner and the model API after 5 minutes (doubling to 1 hour) and resets itself
when both answer. Manual reset: the Reset button in the dispatcher panel (the owner's identity), Telegram `/resume`, or on the VM
`sudo -u baton baton breaker reset` (`baton breaker status` shows the state). Tunables: `[dispatch.breaker]` in `config.toml.tmpl`.

**Drain.** `sudo -u baton baton drain on|off|status` (status prints `drain=on running=N`). While on, nothing starts: the
dispatcher, routines, the autopilot, Telegram `/run` and the owner's Run (which says so). `deploy.sh` turns it on, waits up to
`--drain-wait MINUTES` (default 10) for zero running runs, swaps the binary, and turns it off after the health check passes or
after a rollback; `--force` skips the wait (running runs are then killed by the runner restart). A run a restart does interrupt
is put back in Ready once (a note says so); interrupted a second time it is Blocked with the reason. If a deploy dies with the
drain on, `baton drain off` clears it; the dispatcher status says "draining" meanwhile.

**Budget.** Defaults: daily $50, monthly $300, per project per day $20 (Settings > Spending edits all three and a per-project
override; `[dispatch] monthly_usd`, `project_daily_usd` set the defaults; 0 = none). Days and months are counted in the server's
time zone (`spending.Location`). If spend cannot be read the dispatcher starts nothing and says why (it used to read a busy
database as $0). Telegram alerts once per period at 50, 80 and 100 percent of the daily and monthly caps, and once when the
budget halts dispatch.

**Remote branch cleanup.** After Merge or Discard the run branch (`baton/<item>-...` only, never `main` or another branch)
is deleted on Forgejo with a plain `git push forgejo --delete`. A merged branch is deleted once Forgejo's base holds its tip;
failures are logged, retried by the sync loop and never block anything.

**Agent network.** `baton-runner.service` has `IPAddressDeny=any` and `IPAddressAllow=localhost`: an agent can reach only
loopback, so there is no direct route to the internet, the tailnet, the cloud metadata service or the LAN. Agents get
`HTTPS_PROXY`/`HTTP_PROXY` (and lowercase, `ALL_PROXY`, `NO_PROXY=localhost,127.0.0.1,::1`) pointing at Baton's allowlisting
CONNECT proxy on `127.0.0.1:7422` (`[egress] listen`). The proxy allows by host name: `[egress] allow` (the built-in list:
`*.anthropic.com`, `api.openai.com`, `auth.openai.com`, `chatgpt.com`, `*.chatgpt.com`, `generativelanguage.googleapis.com`,
`registry.npmjs.org`, `pypi.org`, `files.pythonhosted.org`, `proxy.golang.org`, `sum.golang.org`, `github.com`,
`codeload.github.com`, `objects.githubusercontent.com`, `vuln.go.dev`, `nodejs.org`; setting `allow` replaces it), plus the hosts of the engine profiles'
base URLs and the Forgejo host from `[server] forgejo_url` (that URL's port and the port of the Forgejo connector's `ssh_url`, read at start; 22 and 2222 while `ssh_url` is not set) only with `allow_forgejo = true` (default off: agents could not reach the tailnet before T-56 and Baton moves their work as bundles). It resolves the name itself,
refuses a loopback, private, link-local, CGNAT or metadata address (also inside a NAT64, 6to4 or IPv4-compatible IPv6
address; so a name that points inward is refused; only the Forgejo host may be private or on the tailnet, never loopback or link-local) and dials the address it checked. IP literals are refused. A denied CONNECT is logged with the host only,
counted (shown in the dispatcher panel; `baton egress list` prints the rules, `baton egress check [--proxy URL] host...`
tries hosts against them), and raised as an event at most once per host and hour. Plain HTTP is proxied the same way.

WebFetch and WebSearch are withheld from unattended runs (Claude's `--disallowedTools`); a project can opt in in the Projects
view ("Web tools off/on"; allowing needs a session signed in with a passkey, withholding does not). A run of an opted-in
project gets a per-run proxy credential that lets it reach any public host on 80/443 (never a private address), valid for
that run only. Codex's own web search is off in `codex exec` and not otherwise restricted here.

What does not work, by design: git over SSH to anything but the VM's Forgejo (agents have no keys and do not push; the
proxy speaks HTTP CONNECT and no `ProxyCommand` is configured, so an agent that must `git clone` over SSH fails: use HTTPS to
an allowed host); Go modules whose vanity import path leads to a host off the list (`GOFLAGS=-mod=mod` fetches of private or
exotic hosts, direct `GOPROXY=direct` fallbacks); any package index or download host not in the list (add it to
`[egress] allow` and restart `baton`). Residual risks, accepted: DNS still goes through systemd-resolved on `127.0.0.53`
(loopback is allowed), so DNS tunnelling is possible; other loopback services (Baton's own port 7420 and the proxy) are
reachable by agents, which is why the proxy token of a web-enabled run is per-run and why 7420 needs Access or a session; the
proxy token is visible to processes of the same agent uid. The same holds for the agent tools on `127.0.0.1:7423`
(`[agent_tools]`, T-74, see "Update: agent tools"): each run gets its own token in `BATON_MCP_TOKEN`, valid while the run
lasts, for read-only brain tools and held follow-up tasks and decisions in its own project; a concurrent run of the same uid
could read it from `/proc`. A Baton binary from before T-56 behind the new unit has no network
at all (it knows no proxy): after rolling back the binary, run `deploy/egress-switch.sh off` on the VM.

**Go modules.** `proxy.golang.org` redirects large modules to `storage.googleapis.com`, which stays off the list because
anyone can store files there. Before a run Baton therefore downloads the modules named by the `go.mod` files of the run's
base commit into `/srv/baton/gomod` (made by `bootstrap.sh`: rerun it when you update from an older version; group
`baton-agent`, readable and not writable for agents). A run's `GOPROXY` asks the public proxy first, so agents see new
versions, and takes from that folder what the egress proxy refuses. Go still checks every module against `go.sum`. A
large module that only the agent's own branch adds fails until it is merged. A `go.mod` that wants a newer Go than the
server has is not fetched (update Go in `/usr/local/go`). A failed download is logged (`Go modules not all fetched`), not
retried for 30 minutes, and the run starts anyway; below 15 % free disk space nothing is downloaded. To make room, delete
`/srv/baton/gomod/cache` while no run is active, not the folder itself.

**Emergency switch.** If the proxy blocks something urgent: set `[egress] enabled = false` in `/srv/baton/config.toml` and run
`sudo /usr/local/lib/baton/egress-switch.sh off` (writes a drop-in that restores the former private-range deny list, so agents
go direct again; restarts `baton-runner`), then restart `baton`. The web-tools policy does not depend on the proxy: WebFetch and WebSearch stay withheld from projects that did not opt in. `egress-switch.sh on` removes the drop-in and
`egress-switch.sh status` says which it is. Both settings default to on in the server role.

**The agent's Claude token.** Agent runs get `CLAUDE_CODE_OAUTH_TOKEN` in their environment (from the credentials store, the
`claude` connector; it is the token `claude setup-token` makes: a long-lived login scoped to the Claude subscription's
inference, not to the account settings or billing). An agent can read its own environment, so treat the token as exposed to
anything an agent can reach, which is what the network allowlist limits. Rotate it when a run did something unexpected, when
the allowlist was opened, and at least every quarter: run `claude setup-token` on the Mac (this issues a new token) and replace
it on the VM with `pbpaste | ssh <vm-host> 'sudo -u baton -H /usr/local/lib/baton/baton connector set claude'`, then revoke the
old one in the Claude account's settings (Claude Code sessions). Codex's login is refreshed by the runner and never given to a
run in full (see step 7). Nothing needs a restart: the next run reads the new value.

**Apply on the existing VM (T-56).** Order matters, because the new unit denies every address but loopback and only the new
binary speaks to the proxy:

```sh
BATON_DEPLOY_USER=ubuntu deploy/deploy.sh <vm-host>                 # new binary first (migration 00025 runs on start; drain waits for running runs)
scp -r deploy <vm-host>:baton-deploy
ssh <vm-host> 'cd baton-deploy && sudo ./bootstrap.sh --dry-run'    # read the plan: runner unit, egress-switch.sh
ssh <vm-host> 'cd baton-deploy && sudo ./bootstrap.sh'              # installs baton-runner.service (IPAddressDeny=any) and egress-switch.sh, daemon-reload
ssh <vm-host> 'sudo systemctl restart baton-runner'                 # applies the unit (the runner starts no run while it restarts)
ssh <vm-host> 'sudo -u baton /usr/local/lib/baton/baton egress list'
ssh <vm-host> 'sudo -u baton /usr/local/lib/baton/baton egress check api.anthropic.com registry.npmjs.org example.org'
```

Review `[egress]` and `[dispatch]` in `/srv/baton/config.toml` (nothing is required: the defaults apply). Then check from an
agent's side, once, as the first run's proof (a Ready size:s task that runs `curl -sI https://api.anthropic.com` and
`curl -sI https://example.org` as its test is enough; the second must fail with a 403 from the proxy):
`sudo systemd-run --wait --pipe -p User=baton-agent -p IPAddressDeny=any -p IPAddressAllow=localhost curl -m 5 -sI https://api.anthropic.com`
must fail (no direct route), and with `HTTPS_PROXY=http://127.0.0.1:7422` set it must answer. Then run one task each with
Claude, Codex, one that does `npm ci`, `pip install` or `uv sync`, and `go mod download`, and watch `journalctl -u baton` for
`egress: request denied` lines (host only) and the Activity events of kind egress: a legitimate host shows up there, and goes into `[egress] allow`. The tests cannot prove the
engines' behaviour behind the proxy on the real VM; this is that check. Rollback to a binary from before T-56 needs
`egress-switch.sh off` (above) before agents can reach anything.

## Hardening notes

- **Runner unit.** `baton-runner.service` runs as `baton-runner` (starting agents as `baton-agent`). Its only
  capabilities are the two that switch users (setuid, setgid: bounding and ambient set; the runner drops them from
  what it hands down). It gets no LoadCredential, and has `NoNewPrivileges=yes`, `ProtectSystem=strict` (only `/srv/agent` and its state dir writable), `ProtectProc=invisible`, `PrivateTmp=yes` and
  `InaccessiblePaths=` for `/etc/baton`, `/etc/cloudflared`, `/var/lib/tailscale`, `/srv/baton/.config`,
  `/srv/baton/state.sqlite` (and `-wal`, `-shm`), `/srv/baton/backups`, `/srv/baton/.ssh`, `/home/ubuntu` and `/root`.
  The vault is an allowlist (T-74): a read-only tmpfs over `/srv/baton/vault`, with `02_Projects`, `04_Methodology` and
  `06_Knowledge` bound back read-only and `06_Knowledge/Digests` inaccessible.
  Stopping it kills every agent (`KillMode=control-group`); each run has its own cgroup (`Delegate=yes`,
  `ProtectControlGroups=private`; systemd before 257, so Ubuntu 24.04, ignores `private` and agents then see the
  host's cgroup tree, which file permissions keep read-only for them: prefer 26.04). Its PATH holds root-owned dirs only; a run appends its own `go/bin`. Network:
  loopback and the internet only (`IPAddressAllow=localhost`; the tailnet, link-local and metadata, RFC 1918 and
  fc00::/7 denied), and `/run/tailscale` is inaccessible.
- **Units.** `baton.service`, `baton-weekly.service`, `baton-backup.service`, `baton-alert@.service` and `baton-health.service` run as `baton` with `ProtectSystem=strict`
  (only `/srv/baton` writable), `ProtectHome=yes`, `ProtectProc=invisible` (other users' processes are hidden),
  `ProcSubset=pid` and `InaccessiblePaths=-/etc/cloudflared -/var/lib/tailscale -/home/ubuntu -/root` (the tunnel token,
  the Tailscale node key and the admin homes). `ProcSubset=pid` hides `/proc/sys`, `/proc/cpuinfo`, `/proc/meminfo` and
  `/proc/stat`; `/proc/self` stays, which is what Go, git and Chromium mostly need. Node's `os.cpus()` returns an empty list
  under it, which some build tools use to size worker pools. It has not been tried with every agent tool yet. If one
  breaks, relax only that setting and keep the rest:
  `sudo systemctl edit baton` and add `[Service]` and `ProcSubset=all`, then `sudo systemctl restart baton`.
- **PATH.** The units set `PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/srv/baton/go/bin`: binaries agents
  `go install` into `/srv/baton/go/bin` come last and cannot shadow a system tool. `/etc/profile.d/baton.sh`, which every
  login shell reads (root's too), only appends `/usr/local/go/bin`; baton's own login shells get `/srv/baton/go/bin`
  from `/srv/baton/.profile`. An older bootstrap put `/srv/baton/go/bin` first in the global profile; a re-run rewrites it.
- **Agent CLIs.** `npm install -g --ignore-scripts` installs Claude Code and Codex at pinned versions without running any
  package install script as root, then checks that both start (`--version`, as users baton and baton-agent). What stays: the package code is
  installed by root, and dependencies below the two pinned packages follow the version ranges those packages declare
  (a global npm install has no lockfile), so a compromised dependency release could still land at install time. If a new
  version needs its install script (the `--version` check fails), install that version by hand and record it here.

## Appendix: a fresh VM elsewhere

Not needed when the VM already has Tailscale and a tunnel (as in the steps above). For a new Ubuntu 24.04 or 26.04 VM (arm64 or amd64, 2 vCPU, 8 GB RAM, 60 GB disk at least)
with nothing on it:

1. Create the instance with your SSH public key, allow inbound TCP 22 in the provider's firewall, and upload and run
   `bootstrap.sh` as root as in step 2, adding `--tailscale-authkey-file <path>` with a one-time auth key (the script reads it
   from the file and never puts it in argv; delete the file afterwards). Without the key file it prints the manual
   `tailscale up --ssh --hostname <name>` step.
2. Without netfilter-persistent, bootstrap installs ufw and enables it only once the node is on the tailnet (deny incoming,
   allow in on `tailscale0`); re-run it after `tailscale up`. Then close port 22 in the provider's firewall too.
3. Without an existing tunnel, create one on the VM as root (`cloudflared tunnel login` prints a URL; open it on the Mac):

   ```sh
   cloudflared tunnel login
   cloudflared tunnel create baton                      # prints the tunnel ID and writes /root/.cloudflared/<ID>.json
   cloudflared tunnel route dns baton <public host>
   ID=<tunnel id>; HOST=<public host>
   install -m 0640 -o root -g cloudflared /root/.cloudflared/$ID.json /etc/cloudflared/$ID.json
   sed -e "s/@TUNNEL_ID@/$ID/g" -e "s/@HOSTNAME@/$HOST/g" ~/baton-deploy/cloudflared/config.yml.tmpl \
     | install -m 0640 -o root -g cloudflared /dev/stdin /etc/cloudflared/config.yml
   shred -u /root/.cloudflared/cert.pem                  # the account-wide login cert is not needed again
   ```

   Then continue with the Access application in step 4 and enable both units in step 5: `systemctl enable --now cloudflared baton`.
