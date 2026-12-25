#!/usr/bin/env bash
# Scripts run as user baton are single-quoted and get their values as "$1"..., never
# interpolated into the script text:
# shellcheck disable=SC2016
# Bootstrap an Ubuntu 24.04 or 26.04 VM for the Baton server role. Run once as root
# (sudo) over SSH from a copy of this deploy/ directory; safe to run again (every step
# checks first).
#
# It adapts to what the VM already has and leaves that alone:
#   - a Cloudflare tunnel (/etc/cloudflared/tunnel.env or an enabled cloudflared.service):
#     no cloudflared user, download, unit or /etc/cloudflared change; add the public
#     hostname to that tunnel in the Cloudflare dashboard instead
#   - netfilter-persistent (Oracle Cloud images): ufw is not installed or enabled, because
#     installing it would remove iptables-persistent; the existing rules stay
#   - a Tailscale node that is already up: no install, no `tailscale up`, no rename
# The system time zone is set to --timezone / $BATON_TIMEZONE when one is given, and left alone
# otherwise (an existing VM keeps its zone; nothing is ever reset to UTC): the systemd timers run
# in it, and it should match Baton's `[dispatch] time_zone` (unset: the host's own zone) and the
# satellite's, because the pooled budget counts days and months in that zone.
#
# /srv/baton belongs to user baton. baton-runner.service runs as user baton-runner, which owns
# /srv/agent, its cgroup subtree and the stored Codex login, and starts every agent process as
# user baton-agent. Root creates /srv/baton and /srv/agent themselves and never follows a path
# below /srv/baton (everything there is made or edited as user baton, via runuser); below
# /srv/agent it acts only after taking /srv/agent from baton-agent while no baton-agent process
# runs (stop baton-runner first). A symlink on any of those paths is refused.
#
# Usage: sudo ./bootstrap.sh [--dry-run] [--timezone ZONE] [--tailscale-authkey-file PATH]
#
#   --dry-run                     print every command instead of running it
#   --timezone ZONE               IANA time zone for the VM, for example Europe/Berlin or UTC
#                                 (default: $BATON_TIMEZONE; without either the system zone is
#                                 kept); checked against the zone database before anything is changed
#   --tailscale-authkey-file PATH one-time Tailscale auth key, read by tailscale from
#                                 the file; it is never put in argv or the environment
#
# Nothing is downloaded without a pinned sha256 (checksum_for below), and nothing is
# piped into a shell. Bump a version and its checksums together.
set -euo pipefail

# --- pinned versions ---------------------------------------------------------
TAILSCALE_VERSION=1.106.6
CLOUDFLARED_VERSION=2026.12.2
SYNCTHING_VERSION=2.2.0
GO_VERSION=1.27.5
NODE_VERSION=26.15.1
GITLEAKS_VERSION=8.30.1
GOLANGCI_LINT_VERSION=2.16.0
UV_VERSION=0.14.0
# Installed by the pinned uv, which checks the download against the sha256 it ships with.
PYTHON_VERSION=3.12.16
CLAUDE_CODE_VERSION=2.1.353
CODEX_VERSION=0.179.0
# apt packages come from the Ubuntu archive and follow its security updates.
# netcat-openbsd: `nc -U` bridges the Syncthing GUI socket for one ssh session (README step 9).
APT_PACKAGES=(ca-certificates curl git ufw unattended-upgrades age sqlite3 jq xz-utils unzip build-essential netcat-openbsd)

TIMEZONE="${BATON_TIMEZONE:-}"   # empty = keep the system zone
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
OS_RELEASE="${BATON_OS_RELEASE:-/etc/os-release}"
TUNNEL_ENV="${BATON_TUNNEL_ENV:-/etc/cloudflared/tunnel.env}"
LIB=/usr/local/lib/baton
VERSIONS="$LIB/versions"
SRV=/srv/baton
CRED_DIR=/etc/baton/credentials
PROFILE_FILE=/etc/profile.d/baton.sh
AGENT_HOME=/srv/agent
RUNNER_CONF=/etc/baton-runner/config.toml
RUNNER_GITCONFIG=/etc/baton-runner/gitconfig
RUNNER_STATE=/var/lib/baton-runner # the runner's own (StateDirectory): the Codex login
OLD_CODEX_AUTH=/etc/baton-runner/codex-auth.json # where root kept the login before
UV=/usr/local/bin/uv
PYTHON_DIR=/opt/uv-python
PYTHON_LINK=/usr/local/bin/python3.12
# Below /srv/agent, owned by baton-runner, setgid: <dir>:<group>. work/ hands run dirs to the
# agents' group; logs/ and out/ only Baton (group baton) reads.
AGENT_DIRS=(work:baton-agent logs:baton out:baton)
TREE_OWNER=baton # owner of the files share_tree changes (tests use their own user)
OLD_RUN_OWNER=baton-agent # owner of the run dirs make_agent_home removes (tests use their own user)
# Directories below $SRV, made as user baton: <dir>:<mode>:<group>. Agents (group
# baton-agent) read repos, the Go module cache and the vault; the rest is baton's only. Baton and Syncthing (both
# user baton) write the vault directly (T-13: the VM is the primary brain); Syncthing keeps
# the vault's trashcan versions in syncthing-versions/vault, outside the vault.
SRV_DIRS=(repos:2750:baton-agent gomod:2750:baton-agent worktrees:0700:baton vault:2750:baton-agent syncthing-versions:0700:baton
  backups:0700:baton .config:0700:baton .config/baton:0700:baton)
# One socket per plugin slot (plugins.Slots).
PLUGIN_SOCKETS=(baton-plugin@{1..16}.socket)
DRY=0
AUTHKEY_FILE=""

while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY=1 ;;
    --tailscale-authkey-file) shift; AUTHKEY_FILE="${1:-}"; [ -n "$AUTHKEY_FILE" ] || { echo "error: --tailscale-authkey-file needs a path" >&2; exit 2; } ;;
    --timezone) shift; TIMEZONE="${1:-}"; [ -n "$TIMEZONE" ] || { echo "error: --timezone needs an IANA zone name, for example UTC or Europe/Berlin" >&2; exit 2; } ;;
    *) echo "usage: $0 [--dry-run] [--timezone ZONE] [--tailscale-authkey-file PATH]" >&2; exit 2 ;;
  esac
  shift
done

say() { printf '%s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
do_() { # do_ <cmd...>: run it, or in --dry-run print it
  if [ "$DRY" = 1 ]; then printf 'would:'; printf ' %q' "$@"; printf '\n'; else "$@"; fi
}
as_baton() { do_ runuser -u baton -- "$@"; } # as_baton <cmd...>: run it as user baton
as_agent() { do_ runuser -u baton-agent -- "$@"; } # as_agent <cmd...>: run it as user baton-agent
as_runner() { do_ runuser -u baton-runner -- "$@"; } # as_runner <cmd...>: run it as user baton-runner

# refuse_links <path below $SRV>...: dies when $SRV or any component of a path below it
# is a symlink. A link planted by an agent would otherwise point a root step at any file.
refuse_links() {
  local p rest cur part parts
  [ ! -L "$SRV" ] || die "$SRV is a symlink; refusing to touch it as root"
  for p in "$@"; do
    rest="${p#"$SRV"/}"
    [ "$rest" != "$p" ] || die "internal: $p is not below $SRV"
    IFS=/ read -r -a parts <<<"$rest"
    cur="$SRV"
    for part in "${parts[@]}"; do
      cur="$cur/$part"
      [ ! -L "$cur" ] || die "$cur is a symlink; refusing to go on (a link below $SRV could turn a root step against another file). Check where it points, remove it, run again"
    done
  done
}

# checksum_for <tool> prints the sha256 of the pinned archive for $ARCH.
checksum_for() {
  case "$1-$ARCH" in
    tailscale-amd64) echo c5913f5e0ffe507759df6bdc318c6668b808dd798dd48ccdb085403c3b702eb7 ;;
    tailscale-arm64) echo 76acc25127c51ea02241030e996e986144d8b9e1097140bba84bd37853ed0c28 ;;
    cloudflared-amd64) echo 758796d8fdea3c095a6899865e50a7a80b99d12d63a6e0e881ac14dcb1da51c2 ;;
    cloudflared-arm64) echo 4dcab96c353485a9b7f3919c2762f2875560553469460c821a696b6f16e2d947 ;;
    syncthing-amd64) echo 7482a95771c7ac7adf1b59dd1c471ca11ab54387c35557a209d09a7b363dcda4 ;;
    syncthing-arm64) echo b318c3e4952685cc339587a5039a704e5f6c74fe39dd734b5623306f83ae4a36 ;;
    go-amd64) echo 174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91 ;;
    go-arm64) echo 6646f0fca41f88090aef3ebbfc2b93a80b33c329f16f8a140302809eea0ebbdb ;;
    node-amd64) echo 382e7f8a496c242fcfa2063d23d7904cb5b0629a6cb059e26548f047511e41ae ;;
    node-arm64) echo 47740c479c839dec174bfffccda8207540211c4d33031759fa168472f2fa6420 ;;
    gitleaks-amd64) echo 551f6fc83ea457d62a0d98237cbad105af8d557003051f41f3e7ca7b3f2470eb ;;
    gitleaks-arm64) echo e4a487ee7ccd7d3a7f7ec08657610aa3606637dab924210b3aee62570fb4b080 ;;
    golangci-lint-amd64) echo 9bb2f6f4a1d527a30f4dbf185efcb6435e86578f3bef62eb0a476467ca15e758 ;;
    golangci-lint-arm64) echo 528fd13315d32c624407cbd1f8e0193cbb469c3911ff5c998fbc5a40091e1066 ;;
    uv-amd64) echo 5ef099434875a9c9178db4c6d058b829f9b0619aaf9258ee38dec848acc216b9 ;;
    uv-arm64) echo 8c02faed8eca1fba99194a9ee56c4795ff78d894bb28559cc2898257d7a88fef ;;
    *) die "no pinned checksum for $1 on $ARCH" ;;
  esac
}

detect_arch() {
  local m="${BATON_ARCH:-}"
  [ -n "$m" ] || m="$(dpkg --print-architecture 2>/dev/null || uname -m)"
  case "$m" in
    amd64|x86_64) ARCH=amd64 ;;
    arm64|aarch64) ARCH=arm64 ;;
    *) die "unsupported architecture $m (amd64 and arm64 only)" ;;
  esac
}

check_host() {
  [ -r "$OS_RELEASE" ] || die "$OS_RELEASE not readable"
  # shellcheck disable=SC1090
  . "$OS_RELEASE"
  case "${ID:-}-${VERSION_ID:-}" in
    ubuntu-24.04|ubuntu-26.04) ;;
    *) die "Ubuntu 24.04 or 26.04 required, found ${PRETTY_NAME:-unknown}" ;;
  esac
  if [ "$DRY" = 0 ] && [ "$(id -u)" != 0 ]; then die "run as root"; fi
  if [ -n "$AUTHKEY_FILE" ] && [ "$DRY" = 0 ]; then
    [ -f "$AUTHKEY_FILE" ] || die "auth key file $AUTHKEY_FILE not found"
  fi
}

# What the VM already runs. Read-only probes, also used by --dry-run.
tunnel_exists() {
  [ -e "$TUNNEL_ENV" ] || systemctl is-enabled --quiet cloudflared.service 2>/dev/null
}
netfilter_persistent_installed() {
  grep -q 'install ok installed' <<<"$(dpkg-query -W -f='${Status}' netfilter-persistent 2>/dev/null)"
}
tailscale_is_up() { tailscale status >/dev/null 2>&1; }

# write_file <path> <mode> <owner:group>: content on stdin; skips when identical.
write_file() {
  local path="$1" mode="$2" own="$3" content
  content="$(cat)"
  if [ "$DRY" = 1 ]; then say "would: write $path (mode $mode, owner $own)"; return 0; fi
  if [ -f "$path" ] && [ "$(cat "$path")" = "$content" ]; then return 0; fi
  mkdir -p "$(dirname "$path")"
  printf '%s\n' "$content" >"$path.tmp"
  chmod "$mode" "$path.tmp"
  chown "$own" "$path.tmp"
  mv -f "$path.tmp" "$path"
  say "wrote $path"
}

# fetch <url> <sha256> <dest>: https only, checksum verified before anything uses it.
fetch() {
  local url="$1" sum="$2" dest="$3"
  if [ "$DRY" = 1 ]; then say "would: download $url (sha256 $sum) to $dest"; return 0; fi
  curl -fsSL --proto '=https' --tlsv1.2 --retry 3 -o "$dest" "$url"
  if ! printf '%s  %s\n' "$sum" "$dest" | sha256sum -c --quiet -; then
    rm -f "$dest"
    die "checksum mismatch for $url"
  fi
}

installed_is() { [ -f "$VERSIONS/$1" ] && [ "$(cat "$VERSIONS/$1")" = "$2" ]; }
mark_installed() { printf '%s' "$2" | write_file "$VERSIONS/$1" 0644 root:root; }

apt_packages() {
  local pkgs=() p
  for p in "${APT_PACKAGES[@]}"; do
    # ufw would make apt remove iptables-persistent, so it is not installed next to it.
    if [ "$p" = ufw ] && [ "$HAVE_NETFILTER" = 1 ]; then continue; fi
    pkgs+=("$p")
  done
  do_ env DEBIAN_FRONTEND=noninteractive apt-get update -qq
  do_ env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends "${pkgs[@]}"
}

# Git 2.46 and later check the objects of an agent's bundle while fetching it; with an
# older git (Ubuntu 24.04 ships 2.43) Baton checks them itself, which is slower.
check_git_version() {
  local v maj min
  v="$(git --version 2>/dev/null || true)"
  if [[ "$v" =~ ^git\ version\ ([0-9]+)\.([0-9]+) ]]; then maj="${BASH_REMATCH[1]}"; min="${BASH_REMATCH[2]}"; else maj=0; min=0; fi
  if [ "$maj" -gt 2 ] || { [ "$maj" = 2 ] && [ "$min" -ge 46 ]; }; then say "ok: $v checks bundle objects on fetch"; return 0; fi
  say "note: ${v:-git} is older than 2.46; Baton checks every agent bundle's objects itself (git unpack-objects --strict)"
}

# valid_timezone <zone>: an IANA zone name known to this system (zone database file, else timedatectl).
valid_timezone() {
  local z="$1"
  [[ "$z" =~ ^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+)*$ ]] || return 1
  if [ -d /usr/share/zoneinfo ]; then [ -f "/usr/share/zoneinfo/$z" ]; return; fi
  grep -qxF -- "$z" < <(timedatectl list-timezones 2>/dev/null)
}

set_timezone() {
  if [ -z "$TIMEZONE" ]; then say "ok: time zone is not set by bootstrap (kept: $(timedatectl show -p Timezone --value 2>/dev/null || echo unknown))"; return 0; fi
  local cur
  cur="$(timedatectl show -p Timezone --value 2>/dev/null || true)"
  if [ "$cur" = "$TIMEZONE" ]; then say "ok: time zone $TIMEZONE"; return 0; fi
  do_ timedatectl set-timezone "$TIMEZONE"
}

make_users() {
  if id baton >/dev/null 2>&1; then say "ok: user baton exists"; else
    do_ useradd --system --home-dir "$SRV" --no-create-home --shell /bin/bash --user-group baton
  fi
  # Agents run as baton-agent: no access to Baton's secrets, config or database.
  if id baton-agent >/dev/null 2>&1; then say "ok: user baton-agent exists"; else
    do_ useradd --system --home-dir "$AGENT_HOME" --no-create-home --shell /usr/sbin/nologin --user-group baton-agent
  fi
  # The runner: owns the agent home's dirs, its cgroups and the Codex login; in no other group.
  if id baton-runner >/dev/null 2>&1; then say "ok: user baton-runner exists"; else
    do_ useradd --system --home-dir "$RUNNER_STATE" --no-create-home --shell /usr/sbin/nologin --user-group baton-runner
  fi
  # Baton reads logs and bundles through group baton (logs/, out/); runs from before the runner
  # had its own user left theirs in group baton-agent.
  if grep -qx baton-agent <<<"$(id -nG baton 2>/dev/null | tr ' ' '\n')"; then say "ok: baton is in group baton-agent"; else
    do_ usermod -aG baton-agent baton
  fi
  if [ "$HAVE_TUNNEL" = 1 ]; then :; elif id cloudflared >/dev/null 2>&1; then say "ok: user cloudflared exists"; else
    do_ useradd --system --no-create-home --shell /usr/sbin/nologin --user-group cloudflared
  fi
  do_ install -d -o root -g root -m 0755 /etc/baton
  do_ install -d -o baton -g baton -m 0700 "$CRED_DIR"
  do_ install -d -o root -g root -m 0755 "$LIB" "$VERSIONS"
  if [ "$HAVE_TUNNEL" = 0 ]; then do_ install -d -o root -g cloudflared -m 0750 /etc/cloudflared; fi
}

# /srv/baton: owned by baton, 0711 (traverse only: baton-agent reaches repos and the vault
# through their group, nothing else). Root makes /srv/baton itself (its parent
# /srv is root's, so that path cannot be swapped); the directories below it are made and
# set by user baton, which is a member of group baton-agent.
make_srv_tree() {
  local e d mode grp paths=()
  for e in "${SRV_DIRS[@]}"; do paths+=("$SRV/${e%%:*}"); done
  refuse_links "${paths[@]}"
  do_ install -d -o baton -g baton -m 0711 "$SRV"
  for e in "${SRV_DIRS[@]}"; do
    IFS=: read -r d mode grp <<<"$e"
    as_baton install -d -m "$mode" "$SRV/$d"
    as_baton chgrp -h "$grp" "$SRV/$d"
    as_baton chmod "$mode" "$SRV/$d"
  done
}

# share_tree <dir> <dir mode> <file mode>: what is already in dir (repos, vault made
# before agents had their own user) goes to group baton-agent with the given modes, as user
# baton. Symlinks are never followed or changed (find -P, ! -type l, chgrp -h): a link an
# agent planted while it still ran as baton cannot turn this against another file. Only
# baton's own files with a single name are changed (-user, -links 1): a hard link would make
# the change reach the file's other name, e.g. Baton's database (refuse_hardlinks stops first).
share_tree() {
  local d="$1" dmode="$2" fmode="$3"
  refuse_links "$d"
  as_baton find -P "$d" -xdev -user "$TREE_OWNER" \( -type d -o -type f -links 1 \) -exec chgrp -h baton-agent {} +
  as_baton find -P "$d" -xdev -user "$TREE_OWNER" -type d -exec chmod "$dmode" {} +
  as_baton find -P "$d" -xdev -user "$TREE_OWNER" -type f -links 1 -exec chmod "$fmode" {} +
}

# refuse_hardlinks <dir>...: dies listing every regular file below the dirs that has more than
# one name, before share_tree changes anything. Break each link by hand (or remove the file).
refuse_hardlinks() {
  local d out errf found=""
  [ "$DRY" = 1 ] && return 0
  errf="$(mktemp)"
  for d in "$@"; do
    refuse_links "$d"
    [ -d "$d" ] || continue
    # A find that cannot search everything (permission denied) stops here, saying why.
    if ! out="$(as_baton find -P "$d" -xdev -type f -links +1 -print 2>"$errf")"; then
      out="$(head -c 2000 "$errf" 2>/dev/null)"; rm -f "$errf"
      die "could not check $d for hard links as user baton: $out"
    fi
    [ -z "$out" ] || found+="${found:+$'\n'}$out"
  done
  rm -f "$errf"
  [ -z "$found" ] || die "hard links in the shared trees; check each one (an agent may have linked a file of Baton's), then copy it to break the link (cp -p f f.new && mv f.new f) or remove it, and run again:
$found"
}

# lock_baton_only: everything else directly below /srv/baton (the database, .config, backups,
# .ssh, the caches agents filled while they ran as baton) loses every "other" permission, so
# baton-agent, which only has the traverse bit on /srv/baton, can open none of it. The
# database files and the SSH and config dirs are also set to owner-only.
lock_baton_only() {
  local d
  refuse_links "$SRV/.ssh" "$SRV/.config" "$SRV/backups"
  as_baton find -P "$SRV" -mindepth 1 -maxdepth 1 ! -type l -exec chmod o-rwx {} +
  as_baton find -P "$SRV" -maxdepth 1 -type f -name 'state.sqlite*' -exec chmod 0600 {} +
  for d in .ssh .config backups; do
    if [ -d "$SRV/$d" ] || [ "$DRY" = 1 ]; then as_baton chmod u=rwx,go=,g-s "$SRV/$d"; fi
  done
}

# retire_brain_queue: the brain write queue of the old design, where agents enqueued brain
# writes for the Mac to apply, is gone (T-13: the VM writes the vault directly). An empty one
# is removed; one with files in it is closed to agents (0700) and kept for the owner to check.
# Runs after install_units: an older runner unit names the queue in ReadWritePaths.
retire_brain_queue() {
  local q="$SRV/brain-queue"
  refuse_links "$q"
  [ -d "$q" ] || return 0
  if [ "$DRY" = 1 ]; then say "would: remove $q if empty, else close it to agents (0700) and keep it"; return 0; fi
  if as_baton rmdir "$q" 2>/dev/null; then say "ok: removed the old, empty $q"; return 0; fi
  as_baton chmod u=rwx,go=,g-s "$q" # GNU chmod 0700 would keep a setgid bit
  say "warning: kept $q (old brain write queue, not empty), closed to agents; check what is in it, then remove it"
}

share_srv() {
  refuse_hardlinks "$SRV/repos" "$SRV/vault"
  share_tree "$SRV/repos" g+rxs,g-w,o-rwx g+r,g-w,o-rwx
  share_tree "$SRV/vault" g+rxs,g-w,o-rwx g+r,g-w,o-rwx
  lock_baton_only
}

# No process of baton-agent may run while root changes /srv/agent: an agent could swap a path
# for a link between check and use. Stopping baton-runner ends every agent.
check_no_agents() {
  if [ "$DRY" = 1 ]; then say "would: check that no process of baton-agent runs (stop baton-runner first)"; return 0; fi
  if pgrep -u baton-agent >/dev/null 2>&1; then
    die "processes of baton-agent are running; stop the runner (systemctl stop baton-runner) and run again"
  fi
}

# /srv/agent: home of baton-agent, owned by baton-runner, group baton-agent, 0750: agents and
# Baton (a member of baton-agent) only pass through. Below it, owned by baton-runner, setgid:
# work/ (group baton-agent: the runner makes each run dir there, the agent user fills it),
# logs/ and out/ (group baton: only Baton reads them). On a VM where /srv/agent was the agent
# user's, the run dirs it left (Go's read-only module caches kept them) and its old Codex login
# are removed as baton-agent first, then root takes /srv/agent and the three dirs over; earlier
# logs and bundles keep their owner and stay readable for Baton through group baton-agent.
make_agent_home() {
  local e d g p
  [ ! -L "$AGENT_HOME" ] || die "$AGENT_HOME is a symlink; refusing to touch it as root"
  check_no_agents
  if [ -d "$AGENT_HOME/work" ] && [ ! -L "$AGENT_HOME/work" ] || [ "$DRY" = 1 ]; then
    # As baton-agent: it can only remove what it owns; links are not followed (find -P, chmod -R
    # does not follow links it meets).
    # One shell per batch: chmod before rm (two -exec batches may run in either order).
    as_agent find -P "$AGENT_HOME/work" -mindepth 1 -maxdepth 1 -type d -user "$OLD_RUN_OWNER" \
      -exec sh -c 'chmod -R u+w "$@" && rm -rf "$@"' sh {} + || say "note: some old run dirs in $AGENT_HOME/work could not be removed"
  fi
  if [ -e "$AGENT_HOME/.codex/auth.json" ] || [ "$DRY" = 1 ]; then
    as_agent rm -f "$AGENT_HOME/.codex/auth.json"
  fi
  do_ install -d -o baton-runner -g baton-agent -m 0750 "$AGENT_HOME"
  for e in "${AGENT_DIRS[@]}"; do
    IFS=: read -r d g <<<"$e"
    p="$AGENT_HOME/$d"
    if [ -L "$p" ] || { [ -e "$p" ] && [ ! -d "$p" ]; }; then
      die "$p is a symlink or not a directory; check it, remove it and run again"
    fi
    do_ install -d -o baton-runner -g "$g" -m 2750 "$p"
  done
}

# The stored Codex login is the runner's: $RUNNER_STATE/codex-auth.json, 0600 baton-runner. A
# login root kept in /etc/baton-runner before moves there once, after a check that it is a
# Codex login (it was copied from a path agents could write, so it could hold another file).
migrate_codex_login() {
  local new="$RUNNER_STATE/codex-auth.json"
  do_ install -d -o baton-runner -g baton-runner -m 0700 "$RUNNER_STATE"
  if [ "$DRY" = 1 ]; then say "would: move $OLD_CODEX_AUTH to $new as user baton-runner (only a valid Codex login, only if $new is missing)"; return 0; fi
  [ -e "$OLD_CODEX_AUTH" ] || [ -L "$OLD_CODEX_AUTH" ] || return 0
  if [ -L "$OLD_CODEX_AUTH" ] || [ ! -f "$OLD_CODEX_AUTH" ]; then
    die "$OLD_CODEX_AUTH is not a regular file; remove it and log Codex in again (deploy/README.md, Codex login)"
  fi
  if runuser -u baton-runner -- test -e "$new"; then
    rm -f "$OLD_CODEX_AUTH"
    say "ok: $new exists; removed $OLD_CODEX_AUTH"
    return 0
  fi
  if ! jq -e 'type == "object" and ((.tokens | type) == "object" or (.OPENAI_API_KEY | type) == "string")' "$OLD_CODEX_AUTH" >/dev/null 2>&1; then
    die "$OLD_CODEX_AUTH is not a Codex login; remove it and log Codex in again (deploy/README.md, Codex login)"
  fi
  runuser -u baton-runner -- sh -c 'umask 077; cat >"$1.tmp" && mv -f "$1.tmp" "$1"' sh "$new" <"$OLD_CODEX_AUTH"
  rm -f "$OLD_CODEX_AUTH"
  say "moved the Codex login to $new"
}

# The runner's config is root's: no agent, nor the runner, can change whom it serves.
install_runner_config() {
  write_file "$RUNNER_CONF" 0644 root:root <<E
# baton runner (baton-runner.service, user baton-runner; agents run as baton-agent). Written by bootstrap.sh.
role = "server"
data_dir = "$RUNNER_STATE"
[server]
repos_dir = "$SRV/repos"
agent_home = "$AGENT_HOME"
runner_socket = "/run/baton-runner.sock"
baton_user = "baton"
agent_user = "baton-agent"
E
}

# The global git config of the runner's own git calls (clone, branch, bundle) and its HOME's
# directory: root's, so no agent can give it hooks, an fsmonitor or anything else.
install_runner_gitconfig() {
  write_file "$RUNNER_GITCONFIG" 0644 root:root <<'E'
# Git config for baton runner's own git calls (GIT_CONFIG_GLOBAL). Written by bootstrap.sh.
[core]
	hooksPath = /dev/null
	fsmonitor = false
E
}

install_baton_config() {
  local dst="$SRV/.config/baton/config.toml"
  refuse_links "$dst"
  if [ -e "$dst" ]; then say "ok: $dst exists (not touched)"; return 0; fi
  if [ "$DRY" = 1 ]; then say "would: write $dst as user baton from $HERE/config.toml.tmpl (mode 0640, only if missing)"; return 0; fi
  # Root reads the template; user baton creates the file (set -C: never over an existing one).
  runuser -u baton -- sh -c 'set -C; umask 0137; cat >"$1"' sh "$dst" <"$HERE/config.toml.tmpl"
  say "wrote $dst"
}

# An older template put the runner socket at /run/baton-runner/runner.sock, in a directory the
# agent user owned. That exact line in Baton's (filled-in) config moves to the socket systemd now
# owns; nothing else in the file changes. Edited by user baton (a copy, then a rename).
migrate_baton_config() {
  local dst="$SRV/.config/baton/config.toml"
  refuse_links "$dst"
  if [ "$DRY" = 1 ]; then say "would: set runner_socket to /run/baton-runner.sock in $dst as user baton (only the old default line)"; return 0; fi
  [ -e "$dst" ] || return 0
  runuser -u baton -- sh -c '
    f="$1"
    sed "s#^runner_socket = \"/run/baton-runner/runner.sock\"#runner_socket = \"/run/baton-runner.sock\"#" "$f" >"$f.baton-tmp" && chmod 0640 "$f.baton-tmp" || exit 1
    if cmp -s "$f" "$f.baton-tmp"; then rm -f "$f.baton-tmp"; echo "ok: $f names the runner socket"; else mv -f "$f.baton-tmp" "$f"; echo "wrote $f (runner_socket = /run/baton-runner.sock)"; fi
  ' sh "$dst"
}

# Only group baton may connect to the runner socket and read logs and bundles, and only
# baton-runner may write its cgroups and the Codex login. The agent user must be in neither group.
check_agent_groups() {
  local g
  for g in baton baton-runner; do
    # A here-string, not a pipe into grep -q: under pipefail an early grep exit could make
    # the pipeline fail by SIGPIPE and hide a real membership.
    if grep -qx -- "$g" <<<"$(id -nG baton-agent 2>/dev/null | tr ' ' '\n')"; then
      die "user baton-agent is in group $g, so agents could reach what only $g may (runner socket, logs, cgroups, Codex login). Remove it (gpasswd -d baton-agent $g) and run again"
    fi
  done
  say "ok: baton-agent is in neither group baton nor baton-runner"
}

# Baton's own login shells (sudo -iu baton) also find what agents `go install`; it is
# appended after the system dirs. The units set the same PATH for the services.
install_baton_profile() {
  local f="$SRV/.profile" line
  line="export PATH=\"\$PATH:$SRV/go/bin\""
  refuse_links "$f"
  if [ "$DRY" = 1 ]; then say "would: append '$line' to $f as user baton (once)"; return 0; fi
  runuser -u baton -- sh -c 'if grep -qxF "$2" "$1" 2>/dev/null; then echo "ok: $1 sets PATH"; else umask 077; printf "%s\n" "$2" >>"$1"; echo "wrote $1"; fi' sh "$f" "$line"
}

install_tailscale() {
  local v="$TAILSCALE_VERSION" f work
  f="tailscale_${v}_${ARCH}.tgz"
  if [ "$HAVE_TAILSCALE" = 1 ]; then say "ok: tailscale already installed and up (left untouched)"; return 0; fi
  if installed_is tailscale "$v"; then say "ok: tailscale $v"; return 0; fi
  work="$WORK/tailscale"
  do_ mkdir -p "$work"
  fetch "https://pkgs.tailscale.com/stable/$f" "$(checksum_for tailscale)" "$WORK/$f"
  do_ tar -xzf "$WORK/$f" -C "$work" --strip-components=1
  do_ install -m 0755 "$work/tailscale" /usr/bin/tailscale
  do_ install -m 0755 "$work/tailscaled" /usr/sbin/tailscaled
  do_ install -m 0644 "$work/systemd/tailscaled.service" /etc/systemd/system/tailscaled.service
  [ -f /etc/default/tailscaled ] || do_ install -m 0644 "$work/systemd/tailscaled.defaults" /etc/default/tailscaled
  mark_installed tailscale "$v"
}

install_cloudflared() {
  local v="$CLOUDFLARED_VERSION"
  if [ "$HAVE_TUNNEL" = 1 ]; then
    say "ok: existing Cloudflare tunnel found; cloudflared, its unit and /etc/cloudflared are left untouched"
    say "note: add the public hostname to that tunnel in the Cloudflare dashboard (service http://127.0.0.1:7420)"
    return 0
  fi
  if installed_is cloudflared "$v"; then say "ok: cloudflared $v"; return 0; fi
  fetch "https://github.com/cloudflare/cloudflared/releases/download/$v/cloudflared-linux-$ARCH" \
    "$(checksum_for cloudflared)" "$WORK/cloudflared"
  do_ install -m 0755 "$WORK/cloudflared" /usr/local/bin/cloudflared
  mark_installed cloudflared "$v"
}

install_syncthing() {
  local v="$SYNCTHING_VERSION" f
  f="syncthing-linux-$ARCH-v$v"
  if installed_is syncthing "$v"; then say "ok: syncthing $v"; return 0; fi
  fetch "https://github.com/syncthing/syncthing/releases/download/v$v/$f.tar.gz" "$(checksum_for syncthing)" "$WORK/$f.tar.gz"
  do_ tar -xzf "$WORK/$f.tar.gz" -C "$WORK" "$f/syncthing"
  do_ install -m 0755 "$WORK/$f/syncthing" /usr/local/bin/syncthing
  mark_installed syncthing "$v"
}

install_go() {
  local v="$GO_VERSION" f
  f="go$v.linux-$ARCH.tar.gz"
  if installed_is go "$v"; then say "ok: go $v"; return 0; fi
  fetch "https://go.dev/dl/$f" "$(checksum_for go)" "$WORK/$f"
  do_ rm -rf /usr/local/go
  do_ tar -xzf "$WORK/$f" -C /usr/local
  mark_installed go "$v"
}

install_node() {
  local v="$NODE_VERSION" a f
  a=x64; [ "$ARCH" = arm64 ] && a=arm64
  f="node-v$v-linux-$a"
  if installed_is node "$v"; then say "ok: node $v"; return 0; fi
  fetch "https://nodejs.org/dist/v$v/$f.tar.xz" "$(checksum_for node)" "$WORK/$f.tar.xz"
  do_ tar -xJf "$WORK/$f.tar.xz" -C /usr/local --strip-components=1 \
    --exclude=CHANGELOG.md --exclude=LICENSE --exclude=README.md
  mark_installed node "$v"
}

install_gitleaks() {
  local v="$GITLEAKS_VERSION" a f
  a=x64; [ "$ARCH" = arm64 ] && a=arm64
  f="gitleaks_${v}_linux_$a.tar.gz"
  if installed_is gitleaks "$v"; then say "ok: gitleaks $v"; return 0; fi
  fetch "https://github.com/gitleaks/gitleaks/releases/download/v$v/$f" "$(checksum_for gitleaks)" "$WORK/$f"
  do_ mkdir -p "$WORK/gitleaks"
  do_ tar -xzf "$WORK/$f" -C "$WORK/gitleaks" gitleaks
  do_ install -m 0755 "$WORK/gitleaks/gitleaks" /usr/local/bin/gitleaks
  mark_installed gitleaks "$v"
}

install_golangci_lint() {
  local v="$GOLANGCI_LINT_VERSION" f
  f="golangci-lint-$v-linux-$ARCH"
  if installed_is golangci-lint "$v"; then say "ok: golangci-lint $v"; return 0; fi
  fetch "https://github.com/golangci/golangci-lint/releases/download/v$v/$f.tar.gz" "$(checksum_for golangci-lint)" "$WORK/$f.tar.gz"
  do_ tar -xzf "$WORK/$f.tar.gz" -C "$WORK" "$f/golangci-lint"
  do_ install -m 0755 "$WORK/$f/golangci-lint" /usr/local/bin/golangci-lint
  mark_installed golangci-lint "$v"
}

install_uv() {
  local v="$UV_VERSION" a f
  a=x86_64; [ "$ARCH" = arm64 ] && a=aarch64
  f="uv-$a-unknown-linux-gnu"
  if installed_is uv "$v"; then say "ok: uv $v"; return 0; fi
  fetch "https://github.com/astral-sh/uv/releases/download/$v/$f.tar.gz" "$(checksum_for uv)" "$WORK/$f.tar.gz"
  do_ tar -xzf "$WORK/$f.tar.gz" -C "$WORK" "$f/uv" "$f/uvx"
  do_ install -m 0755 "$WORK/$f/uv" /usr/local/bin/uv
  do_ install -m 0755 "$WORK/$f/uvx" /usr/local/bin/uvx
  mark_installed uv "$v"
}

# pg_sql <statement>: run it as the PostgreSQL superuser over the local socket.
pg_sql() { (cd / && runuser -u postgres -- psql -X -v ON_ERROR_STOP=1 -d postgres -Atqc "$1"); }

# loopback_only <listen_addresses>: true when no listed address is reachable from outside.
loopback_only() {
  local a list
  IFS=, read -r -a list <<<"$1"
  for a in ${list[@]+"${list[@]}"}; do
    case "${a// /}" in ''|localhost|127.0.0.1|::1) ;; *) return 1 ;; esac
  done
}

# A PostgreSQL server is here when the meta package or any postgresql-<number> is installed,
# or a cluster exists.
pg_present() {
  grep -qE '^postgresql(-[0-9]+)? [a-z]+ [a-z-]+ (installed|unpacked|half-configured|half-installed|triggers-awaited|triggers-pending)$' \
    <<<"$(dpkg-query -W -f='${Package} ${Status}\n' 'postgresql*' 2>/dev/null)" && return 0
  command -v pg_lsclusters >/dev/null 2>&1 && [ -n "$(pg_lsclusters -h 2>/dev/null)" ]
}

# pg_do <statement>: a change; in --dry-run only printed.
pg_do() { if [ "$DRY" = 1 ]; then say "would: psql: $1"; else pg_sql "$1" >/dev/null; fi; }

# pg_give_up <own 0|1> <reason>: a server that was there before is only warned about and the
# rest of bootstrap goes on; a failure of our own server stops the script.
pg_give_up() {
  [ "$1" = 0 ] || die "PostgreSQL: $2"
  say "warning: PostgreSQL was here before bootstrap: $2. PostgreSQL step skipped, nothing changed (deploy/README.md, Agent test toolchain)"
}

# PostgreSQL for the agents' tests. Not in APT_PACKAGES: `apt-get install` of an installed
# package may upgrade it, which restarts the server. Only a server this script installed itself
# (marker $VERSIONS/postgresql) is ever started, enabled, reconfigured or restarted. On any other
# one the only possible change is the role "baton-agent" (peer auth over the socket, no password),
# and only while no database of someone else could be there, or with BATON_PG_ROLE_ON_SHARED=1:
# agents are untrusted and the default grants let them connect to other databases. No database is
# ever touched. --dry-run reads the same state and prints the changes instead of making them.
install_postgresql() {
  local want="LOGIN CREATEDB NOSUPERUSER NOCREATEROLE NOREPLICATION NOBYPASSRLS" own=0 cur dbs
  [ ! -f "$VERSIONS/postgresql" ] || own=1
  if ! pg_present; then
    do_ env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends postgresql
    mark_installed postgresql bootstrap
    if [ "$DRY" = 1 ]; then
      say "would: keep the new PostgreSQL server on localhost only"
      pg_do "CREATE ROLE \"baton-agent\" $want"
      return 0
    fi
    own=1
  fi
  if ! cur="$(pg_sql 'SHOW listen_addresses' 2>/dev/null)"; then
    if [ "$own" = 0 ]; then pg_give_up 0 "it does not answer (stopped, or this dry run is not root)"; return 0; fi
    do_ systemctl enable postgresql
    do_ systemctl restart postgresql
    if [ "$DRY" = 1 ]; then say "note: our PostgreSQL did not answer (stopped, or this dry run is not root), so its settings and role were not read"; return 0; fi
    cur="$(pg_sql 'SHOW listen_addresses')" || die "cannot query PostgreSQL as user postgres"
  fi
  if loopback_only "$cur"; then say "ok: PostgreSQL listen_addresses is '$cur' (loopback only)"; else
    if [ "$own" = 0 ]; then pg_give_up 0 "it listens beyond loopback (listen_addresses '$cur')"; return 0; fi
    say "PostgreSQL listen_addresses is '$cur'"
    pg_do "ALTER SYSTEM SET listen_addresses = 'localhost'"
    do_ systemctl restart postgresql
    if [ "$DRY" = 0 ]; then
      cur="$(pg_sql 'SHOW listen_addresses')" || die "cannot query PostgreSQL after the restart"
      loopback_only "$cur" || die "PostgreSQL still listens on '$cur'; set listen_addresses = 'localhost' by hand"
    fi
  fi
  cur="$(pg_sql "SELECT rolcanlogin, rolcreatedb, rolsuper, rolcreaterole, rolreplication, rolbypassrls FROM pg_roles WHERE rolname = 'baton-agent'")" \
    || { pg_give_up "$own" "cannot read its roles"; return 0; }
  if [ "$cur" = 't|t|f|f|f|f' ]; then say "ok: PostgreSQL role baton-agent ($want)"; return 0; fi
  if [ "$own" = 0 ] && [ "${BATON_PG_ROLE_ON_SHARED:-0}" != 1 ]; then
    dbs="$(pg_sql "SELECT datname FROM pg_database WHERE datname <> 'postgres' AND datname NOT LIKE 'template%'")" \
      || { pg_give_up 0 "cannot list its databases"; return 0; }
    if [ -n "$dbs" ]; then
      pg_give_up 0 "it holds other databases, which agents could connect to, and role baton-agent is missing or differs; to allow it anyway run with BATON_PG_ROLE_ON_SHARED=1"
      return 0
    fi
  fi
  if [ -z "$cur" ]; then pg_do "CREATE ROLE \"baton-agent\" $want"; else
    say "PostgreSQL role baton-agent differs (login|createdb|super|createrole|replication|bypassrls = $cur)"
    pg_do "ALTER ROLE \"baton-agent\" $want"
  fi
}

# Python for the agents' tests, in a root-owned directory every user can read. Our link is one
# that points into $PYTHON_DIR; anything else at $PYTHON_LINK is someone's and stays.
install_python() {
  local v="$PYTHON_VERSION" a target
  a=x86_64; [ "$ARCH" = arm64 ] && a=aarch64
  target="$PYTHON_DIR/cpython-$v-linux-$a-gnu/bin/python3.12"
  if [ -x "$target" ]; then say "ok: python $v in $PYTHON_DIR"; else
    ( umask 022 # agents must be able to read it, whatever root's umask is
      do_ install -d -m 0755 "$PYTHON_DIR"
      do_ env UV_PYTHON_INSTALL_DIR="$PYTHON_DIR" "$UV" python install --no-bin "$v" )
  fi
  if [ -L "$PYTHON_LINK" ] && [[ "$(readlink "$PYTHON_LINK")" == "$PYTHON_DIR"/* ]]; then
    if [ "$PYTHON_LINK" -ef "$target" ]; then say "ok: $PYTHON_LINK"; return 0; fi
  elif [ -e "$PYTHON_LINK" ] || [ -L "$PYTHON_LINK" ]; then
    say "warning: $PYTHON_LINK exists and is not a link into $PYTHON_DIR; left alone"
    return 0
  fi
  do_ ln -sfn "$target" "$PYTHON_LINK"
}

# The two agent CLIs come from the npm registry (integrity-checked by npm), pinned by version.
# --ignore-scripts: no package install script runs as root. Both CLIs start without them
# (checked below, as user baton). What stays: the package code itself is installed as
# root, and dependencies below the two pinned packages follow the ranges they declare
# (a global install has no lockfile); see deploy/README.md.
install_agents() {
  if installed_is claude-code "$CLAUDE_CODE_VERSION" && installed_is codex "$CODEX_VERSION"; then
    say "ok: claude-code $CLAUDE_CODE_VERSION, codex $CODEX_VERSION"
    return 0
  fi
  do_ npm install -g --prefix /usr/local --ignore-scripts --no-audit --no-fund \
    "@anthropic-ai/claude-code@$CLAUDE_CODE_VERSION" "@openai/codex@$CODEX_VERSION"
  local c
  for c in claude codex; do
    as_baton env -C "$SRV" HOME="$SRV" "/usr/local/bin/$c" --version \
      || die "$c does not start after npm install --ignore-scripts; it may need its install script now (deploy/README.md, Updating)"
    as_agent env -C / HOME=/nonexistent "/usr/local/bin/$c" --version \
      || die "$c does not start as baton-agent"
  done
  mark_installed claude-code "$CLAUDE_CODE_VERSION"
  mark_installed codex "$CODEX_VERSION"
}

# Every login shell reads this, root's too, so it names root-owned directories only and
# appends them. An older version put /srv/baton/go/bin (agent-writable) first; it is
# rewritten here.
install_profile() {
  write_file "$PROFILE_FILE" 0644 root:root <<'E'
case ":$PATH:" in *:/usr/local/go/bin:*) ;; *) PATH="$PATH:/usr/local/go/bin" ;; esac
export PATH
E
}

hardening() {
  write_file /etc/apt/apt.conf.d/20auto-upgrades 0644 root:root <<'E'
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
E
  # Key login only. Tailscale SSH replaces sshd once the node is on the tailnet.
  write_file /etc/ssh/sshd_config.d/10-baton.conf 0644 root:root <<'E'
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin prohibit-password
E
  do_ systemctl reload ssh
}

install_units() {
  local u
  local units=(baton.service baton-runner.socket baton-runner.service baton-weekly.service baton-weekly.timer baton-backup.service baton-backup.timer baton-alert@.service baton-health.service baton-health.timer baton-restore-drill.service baton-restore-drill.timer baton-plugin@.socket baton-plugin@.service syncthing@.service)
  [ "$HAVE_TUNNEL" = 1 ] || units+=(cloudflared.service)
  for u in "${units[@]}"; do
    do_ install -m 0644 "$HERE/systemd/$u" "/etc/systemd/system/$u"
  done
  do_ install -m 0755 "$HERE/credentials-dropin.sh" "$LIB/credentials-dropin.sh"
  # The weekly restore drill (baton-restore-drill.service) runs these as user baton from root-owned paths.
  do_ install -m 0755 "$HERE/restore.sh" "$LIB/restore.sh"
  do_ install -m 0755 "$HERE/restore-drill.sh" "$LIB/restore-drill.sh"
  # The emergency switch of the agents' network restriction (T-56), run by hand as root.
  do_ install -m 0755 "$HERE/egress-switch.sh" "$LIB/egress-switch.sh"
  do_ "$LIB/credentials-dropin.sh"
  do_ systemctl daemon-reload
  # The slots of plugins (docs/plugins.md): sockets only, nothing runs until baton uses a plugin.
  do_ systemctl enable --now "${PLUGIN_SOCKETS[@]}"
  # The health check runs only with a binary that has `baton health` (deploy.sh enables it after a deploy otherwise).
  if [ -x "$LIB/baton" ] && grep -q '^  health ' <<<"$("$LIB/baton" help 2>&1 || true)"; then
    do_ systemctl enable --now baton-health.timer
  fi
}

# Syncthing for user baton, over the tailnet only: relays, global discovery, NAT
# traversal and local discovery off; telemetry off; the GUI stays on 127.0.0.1.
# The config is edited by user baton (a copy, then a rename), never by root in place.
# The GUI and REST API listen on a unix socket in baton's 0700 config dir (agents share the
# host's loopback, so a TCP GUI without a password would be theirs). syncthing@.service sets the
# same address with --gui-address; the connector dials it (url unix:///srv/baton/.config/syncthing/gui.sock).
setup_syncthing() {
  local home="$SRV/.config/syncthing" cfg tag edits=() sock
  cfg="$home/config.xml"
  sock="$home/gui.sock"
  refuse_links "$cfg"
  if [ ! -e "$cfg" ]; then
    as_baton install -d -m 0700 "$home"
    as_baton /usr/local/bin/syncthing generate --home="$home" # v2 creates no default folder; the v1 flag is gone
  fi
  if [ "$DRY" = 1 ]; then
    say "would: set globalAnnounceEnabled, localAnnounceEnabled, relaysEnabled, natEnabled to false, urAccepted to -1"
    say "would: move the GUI from 127.0.0.1:8384 to the unix socket $sock in $cfg, as user baton"
    return 0
  fi
  for tag in globalAnnounceEnabled localAnnounceEnabled relaysEnabled natEnabled; do
    edits+=(-e "s#<$tag>true</$tag>#<$tag>false</$tag>#")
  done
  edits+=(-e 's#<urAccepted>[-0-9]*</urAccepted>#<urAccepted>-1</urAccepted>#')
  edits+=(-e "s#<address>127\.0\.0\.1:8384</address>#<address>$sock</address>#")
  runuser -u baton -- sh -c '
    f="$1"; sock="$2"; shift 2
    sed "$@" "$f" >"$f.baton-tmp" && chmod 0600 "$f.baton-tmp" || exit 1
    gui="$(awk "/<gui[ >]/{g=1} g && /<address>/{sub(/.*<address>/,\"\"); sub(/<\/address>.*/,\"\"); print} /<\/gui>/{g=0}" "$f.baton-tmp")"
    if [ "$gui" != "$sock" ]; then
      rm -f "$f.baton-tmp"
      echo "error: the Syncthing GUI listens on \"$gui\" in $f; set its address to 127.0.0.1:8384 (or $sock) and run again" >&2
      exit 1
    fi
    if cmp -s "$f" "$f.baton-tmp"; then rm -f "$f.baton-tmp"; echo "ok: $f is set for the tailnet, GUI on $sock"; else mv -f "$f.baton-tmp" "$f"; echo "wrote $f (restart syncthing@baton)"; fi
  ' sh "$cfg" "$sock" "${edits[@]}"
}

# check_public_ssh warns when INPUT accepts tcp/22 from any address (Oracle's image does).
# It only reads the rules; changing them stays a human decision.
check_public_ssh() {
  local rules open
  if ! rules="$(iptables -S INPUT 2>/dev/null)"; then
    say "note: could not read 'iptables -S INPUT' (needs root); check by hand that tcp/22 is not open to the internet"
    return 0
  fi
  open="$(printf '%s\n' "$rules" | grep -E -- '^-A INPUT .*-j ACCEPT' \
    | grep -E -- '--dports? ([0-9]+,)*22(,[0-9]+)*( |$)' | grep -vE -- ' -i (lo|tailscale0) | -s ' || true)"
  if [ -z "$open" ]; then say "ok: no INPUT rule accepts tcp/22 from any address"; return 0; fi
  say "warning: iptables INPUT accepts SSH (tcp/22) from any address:"
  printf '%s\n' "$open" | sed 's/^/    /'
  say "  Fix: delete the tcp/22 ingress rule from the Oracle VCN security list (Networking, Virtual cloud networks,"
  say "  the VCN, Security lists, Ingress rules). SSH then reaches the VM only through the Cloudflare tunnel and the"
  say "  tailnet. Optionally drop it on the VM too: iptables -D INPUT <the rule above, without -A INPUT> && netfilter-persistent save."
  say "  This script changes no firewall rule."
}

firewall() {
  if [ "$HAVE_NETFILTER" = 1 ]; then
    say "ok: netfilter-persistent is installed; ufw is not used and the existing iptables rules are not changed"
    check_public_ssh
    return 0
  fi
  do_ ufw default deny incoming
  do_ ufw default allow outgoing
  do_ ufw allow in on tailscale0
  # Enabling before the node is on the tailnet would lock out SSH, so wait for it.
  if [ "$DRY" = 1 ]; then
    say "would: ufw --force enable (only once tailscale is up; otherwise re-run this script after tailscale up)"
  elif tailscale ip -4 >/dev/null 2>&1; then
    do_ ufw --force enable
  else
    say "note: tailscale is not up yet; ufw stays disabled. Run 'tailscale up --ssh --hostname baton-vm', then run this script again."
  fi
}

join_tailnet() {
  if [ "$HAVE_TAILSCALE" = 1 ]; then say "ok: already on the tailnet (no tailscale up, hostname unchanged)"; return 0; fi
  do_ systemctl enable --now tailscaled
  if [ -n "$AUTHKEY_FILE" ]; then
    # tailscale reads the key from the file itself; the key never appears in argv.
    do_ tailscale up --ssh --hostname baton-vm "--auth-key=file:$AUTHKEY_FILE"
  else
    say "note: no --tailscale-authkey-file; run 'tailscale up --ssh --hostname baton-vm' and open the printed URL"
  fi
}

next_steps() {
  local n=1
  say ""
  say "Bootstrap finished. Next, in order (details in deploy/README.md):"
  if [ "$HAVE_TAILSCALE" = 0 ]; then
    say "  $n. tailscale up --ssh --hostname baton-vm   (if not done)$([ "$HAVE_NETFILTER" = 1 ] || printf ', then run this script again to enable ufw')"
    n=$((n + 1))
  fi
  if [ "$HAVE_TUNNEL" = 1 ]; then
    say "  $n. Cloudflare dashboard: add the public hostname to the existing tunnel, service http://127.0.0.1:7420"
  else
    say "  $n. Cloudflare Tunnel: tunnel login, create, route dns; render /etc/cloudflared/config.yml"
  fi
  n=$((n + 1))
  say "  $n. Edit /srv/baton/.config/baton/config.toml (public host, Access team and AUD, allowed email,"
  say "     Access service token Client ID, Forgejo URL)"
  n=$((n + 1))
  if [ "$HAVE_TUNNEL" = 1 ]; then
    say "  $n. From the Mac: deploy/deploy.sh <tailscale-host>, then on the VM: systemctl enable --now baton-runner.socket baton-runner baton"
  else
    say "  $n. From the Mac: deploy/deploy.sh baton-vm, then on the VM: systemctl enable --now cloudflared baton-runner.socket baton-runner baton"
  fi
  say "     (before a re-run of this script: systemctl stop baton-runner; after it: systemctl restart baton-runner baton;"
  say "     the runner unit starts only a binary that passes 'baton runner --check-features': deploy one first)"
  n=$((n + 1))
  say "  $n. As user baton: baton auth enroll; baton connector set <name> for each connector;"
  say "     SSH key for the Forgejo bot user and known_hosts pinned to the forgejo ssh_host_fp"
  say "     Codex logs in for the runner, into a private temp dir, never through /srv/agent (deploy/README.md, Codex login);"
  say "     the login lands in $RUNNER_STATE/codex-auth.json (0600 baton-runner), the runner keeps it refreshed"
  n=$((n + 1))
  say "  $n. Pair the satellite, pair Syncthing (iCloud \"Keep Downloaded\" on the Mac), first home move"
  n=$((n + 1))
  say "  $n. Backups: clone the backup repo (outside org baton, own deploy key) into /srv/baton/backups, set the"
  say "     backup-age-recipient credential, systemctl enable --now baton-backup.timer baton-weekly.timer baton-restore-drill.timer, then the restore drill"
  say "     (deploy.sh enables baton-health.timer, the 5-minute health check; enable it by hand if you did not deploy: systemctl enable --now baton-health.timer)"
}

main() {
  [ -z "$TIMEZONE" ] || valid_timezone "$TIMEZONE" || die "unknown time zone '$TIMEZONE': use an IANA name such as UTC or Europe/Berlin (--timezone ZONE or BATON_TIMEZONE; list: timedatectl list-timezones)"
  check_host
  detect_arch
  HAVE_TUNNEL=0; tunnel_exists && HAVE_TUNNEL=1
  HAVE_NETFILTER=0; netfilter_persistent_installed && HAVE_NETFILTER=1
  HAVE_TAILSCALE=0; tailscale_is_up && HAVE_TAILSCALE=1
  if [ "$DRY" = 1 ]; then WORK=/tmp/baton-bootstrap.XXXXXX; else
    WORK="$(mktemp -d /tmp/baton-bootstrap.XXXXXX)"
    trap 'rm -rf "$WORK"' EXIT
  fi
  say "baton bootstrap: Ubuntu ${VERSION_ID}, $ARCH$([ "$DRY" = 1 ] && printf ' (dry run)')"
  set_timezone
  apt_packages
  check_git_version
  make_users
  make_srv_tree
  share_srv
  check_agent_groups
  make_agent_home
  migrate_codex_login
  hardening
  install_tailscale
  install_cloudflared
  install_syncthing
  install_go
  install_node
  install_gitleaks
  install_golangci_lint
  install_uv
  install_postgresql
  install_python
  install_agents
  install_profile
  install_baton_profile
  install_baton_config
  migrate_baton_config
  install_runner_config
  install_runner_gitconfig
  install_units
  retire_brain_queue
  setup_syncthing
  join_tailnet
  firewall
  do_ systemctl enable --now unattended-upgrades
  do_ systemctl enable --now "syncthing@baton"
  next_steps
}

# Sourced by deploy_test.sh to run single steps; run as a script, it does everything.
if [ "${BASH_SOURCE[0]}" = "$0" ]; then main; fi
