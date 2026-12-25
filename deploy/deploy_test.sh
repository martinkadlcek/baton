#!/usr/bin/env bash
# srvrun changes PATH inside a subshell on purpose (SC2030/SC2031 are about that).
# shellcheck disable=SC2030,SC2031
# Tests for deploy/*.sh against fakes on PATH and temp dirs. Never touches a VM, the
# network, the real HOME or any service. Run: deploy/deploy_test.sh
set -euo pipefail
D="$(cd "$(dirname "$0")" && pwd)"
REPO="$(cd "$D/.." && pwd)"
T="$(mktemp -d)"; trap 'chmod -R u+w "$T" 2>/dev/null; rm -rf "$T"' EXIT
export HOME="$T/home"; mkdir -p "$HOME"

fail() { echo "FAIL: $*" >&2; exit 1; }
has() { grep -qF -- "$2" <<<"$1" || fail "$3: missing '$2' in:
$1"; }
hasnt() { ! grep -qF -- "$2" <<<"$1" || fail "$3: unexpected '$2' in:
$1"; }

# --- fakes ---------------------------------------------------------------------
BIN="$T/bin"; mkdir -p "$BIN"
export FAKE_LOG="$T/fake.log" FAKE_STATE="$T/fake.state"; mkdir -p "$FAKE_STATE"
cat >"$BIN/ssh" <<'S'
#!/bin/sh
echo "ssh $*" >>"$FAKE_LOG"
case "$*" in
  *"uname -m"*) echo aarch64 ;;
  # deploy.sh's rollback probe of baton.prev: no-runner, ok, legacy, old (or anything else).
  *"baton.prev runner --check-features"*) echo "${FAKE_PREV_RUNNER:-ok}"; exit 0 ;;
  *"baton.new runner --check-features"*) [ "${FAKE_NEW_FEATURES:-ok}" = ok ]; exit $? ;;
  *"systemctl disable --now baton-runner.socket"*) [ "${FAKE_DISABLE:-ok}" = ok ]; exit $? ;;
  *"baton.prev ]"*) [ "${FAKE_HAS_PREV:-1}" = 1 ]; exit $? ;;
  # T-56 drain: `baton drain on|off|status`. FAKE_RUNNING is the running-run count each status call
  # reports ("2 1 0": one value per call, the last one repeats); FAKE_DRAIN_ON / FAKE_DRAIN_OFF make the
  # commands fail; the sqlite fallback of drain off is FAKE_DRAIN_SQL.
  # The first deploy has no database yet (FAKE_NO_DB=1): deploy.sh's `test -e state.sqlite` exits 1.
  # FAKE_DB_PROBE=fail makes the probe itself fail (ssh trouble, exit 255).
  *"test -e state.sqlite"*) [ "${FAKE_DB_PROBE:-ok}" = ok ] || exit 255; [ "${FAKE_NO_DB:-0}" != 1 ]; exit $? ;;
  *"drain on"*) [ "${FAKE_DRAIN_ON:-ok}" = ok ]; exit $? ;;
  *"drain off"*) [ "${FAKE_DRAIN_OFF:-ok}" = ok ]; exit $? ;;
  *"UPDATE settings SET value"*) [ "${FAKE_DRAIN_SQL:-ok}" = ok ]; exit $? ;;
  *"drain status"*)
    set -- ${FAKE_RUNNING:-0}
    n=$(cat "$FAKE_STATE/drain-calls" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" >"$FAKE_STATE/drain-calls"
    [ "$n" -le "$#" ] || n=$#
    eval "v=\${$n}"; echo "drain=on running=$v"; exit 0 ;;
  *credentials-dropin.sh*) [ "${FAKE_DROPIN:-ok}" = ok ]; exit $? ;;
  *"VACUUM INTO"*) [ "${FAKE_VACUUM:-ok}" = ok ]; exit $? ;;
  *"systemctl show -p ControlGroup"*) [ "${FAKE_RUNNER_READY:-ok}" = ok ] || echo "baton-runner is not running"; exit 0 ;;
  *healthz*)
    n=$(cat "$FAKE_STATE/health" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" >"$FAKE_STATE/health"
    case "${FAKE_HEALTH:-ok}" in
      ok) exit 0 ;;
      fail) exit 1 ;;
      fail-first) [ "$n" -gt 1 ]; exit $? ;;
    esac ;;
esac
exit 0
S
cat >"$BIN/scp" <<'S'
#!/bin/sh
echo "scp $*" >>"$FAKE_LOG"
S
cat >"$BIN/go" <<'S'
#!/bin/sh
echo "go $* (CGO_ENABLED=$CGO_ENABLED GOOS=$GOOS GOARCH=$GOARCH)" >>"$FAKE_LOG"
out=""; while [ $# -gt 0 ]; do [ "$1" = -o ] && { out="$2"; shift; }; shift; done
[ -z "$out" ] || echo binary >"$out"
S
cat >"$BIN/make" <<'S'
#!/bin/sh
echo "make $*" >>"$FAKE_LOG"
S
cat >"$BIN/age" <<'S'
#!/bin/sh
# fake `age -d -i ID FILE`: the "encrypted" file is the plain tar
echo "age $*" >>"$FAKE_LOG"
while [ $# -gt 0 ]; do case "$1" in -d|-i) [ "$1" = -i ] && shift ;; *) f="$1" ;; esac; shift; done
cat "$f"
S
# Fakes for the read-only probes bootstrap.sh makes; each scenario flips them by env var.
cat >"$BIN/tailscale" <<'S'
#!/bin/sh
echo "tailscale $*" >>"$FAKE_LOG"
case "$1" in status|ip) [ "${FAKE_TS_UP:-0}" = 1 ]; exit $? ;; esac
exit 0
S
cat >"$BIN/systemctl" <<'S'
#!/bin/sh
echo "systemctl $*" >>"$FAKE_LOG"
case "$1" in is-enabled) [ "${FAKE_CF_ENABLED:-0}" = 1 ]; exit $? ;; esac
exit 0
S
cat >"$BIN/dpkg-query" <<'S'
#!/bin/sh
for last; do :; done
if [ "$last" = 'postgresql*' ]; then cat "$FAKE_STATE/pg-pkgs" 2>/dev/null; exit 0; fi
if [ "${FAKE_NETFILTER:-0}" = 1 ]; then printf 'install ok installed'; else exit 1; fi
S
cat >"$BIN/timedatectl" <<'S'
#!/bin/sh
echo "timedatectl $*" >>"$FAKE_LOG"
case "$1" in show) echo "${FAKE_TZ:-Etc/UTC}" ;; esac
exit 0
S
cat >"$BIN/iptables" <<'S'
#!/bin/sh
echo "iptables $*" >>"$FAKE_LOG"
[ "$*" = "-S INPUT" ] || exit 3
case "${FAKE_IPT:-closed}" in fail) exit 1 ;; esac
printf '%s\n' "-P INPUT ACCEPT" "-A INPUT -j ts-input" "-A INPUT -m state --state RELATED,ESTABLISHED -j ACCEPT" \
  "-A INPUT -p icmp -j ACCEPT" "-A INPUT -i lo -j ACCEPT" "-A INPUT -i tailscale0 -p tcp -m tcp --dport 22 -j ACCEPT" \
  "-A INPUT -s 10.0.0.0/8 -p tcp -m tcp --dport 22 -j ACCEPT"
[ "${FAKE_IPT:-closed}" = oracle ] && echo "-A INPUT -p tcp -m state --state NEW -m tcp --dport 22 -j ACCEPT"
echo "-A INPUT -j REJECT --reject-with icmp-host-prohibited"
S
chmod +x "$BIN"/*
export PATH="$BIN:$PATH"

# "Root" fakes for real (non-dry) runs of root steps on this machine. runuser runs its
# command marked as user baton; install, chown, chmod, mv, cp, rm and mkdir log who ran
# them (as=root or as=baton), so a test can prove root never touched a path below the
# service user's tree. install and chown drop the owner change (not root here).
RB="$T/rootbin"; mkdir -p "$RB"
cat >"$RB/runuser" <<'S'
#!/bin/sh
echo "runuser $*" >>"$FAKE_LOG"
[ "$1" = -u ] && { [ "$2" = baton ] || [ "$2" = baton-agent ] || [ "$2" = baton-runner ]; } && [ "$3" = -- ] || { echo "fake runuser: want -u baton|baton-agent|baton-runner --" >&2; exit 2; }
as="$2"; shift 3
FAKE_AS="$as" exec "$@"
S
cat >"$RB/id" <<'S'
#!/bin/sh
if [ "$1" = -u ]; then echo 0; exit 0; fi
if [ "$1 $2" = "-nG baton-agent" ] && [ -n "${FAKE_AGENT_GROUPS:-}" ]; then echo "$FAKE_AGENT_GROUPS"; exit 0; fi
exec /usr/bin/id "$@"
S
cat >"$RB/pgrep" <<'S'
#!/bin/sh
echo "pgrep $*" >>"$FAKE_LOG"
[ "${FAKE_AGENT_PROCS:-0}" = 1 ]
S
cat >"$RB/install" <<'S'
#!/bin/sh
echo "as=${FAKE_AS:-root} install $*" >>"$FAKE_LOG"
skip=0
for a do
  shift
  if [ "$skip" = 1 ]; then skip=0; continue; fi
  case "$a" in -o|-g) skip=1; continue ;; esac
  set -- "$@" "$a"
done
exec /usr/bin/install "$@"
S
cat >"$RB/chown" <<'S'
#!/bin/sh
echo "as=${FAKE_AS:-root} chown $*" >>"$FAKE_LOG"
S
# chgrp only records the group each path would get (in $FAKE_STATE/groups): this machine has
# no baton-agent group. A symlink operand is recorded as such, never as its target.
cat >"$RB/chgrp" <<'S'
#!/bin/sh
echo "as=${FAKE_AS:-root} chgrp $*" >>"$FAKE_LOG"
[ "$1" = -h ] && shift
g="$1"; shift
for p do echo "$p $g" >>"$FAKE_STATE/groups"; done
S
for c in chmod mv cp rm mkdir; do
  # shellcheck disable=SC2016 # the $ belong in the generated script
  printf '#!/bin/sh\necho "as=${FAKE_AS:-root} %s $*" >>"$FAKE_LOG"\nexec /bin/%s "$@"\n' "$c" "$c" >"$RB/$c"
done
chmod +x "$RB"/*
# root_touched_below <dir>: prints every logged root command that names a path below dir.
root_touched_below() { grep '^as=root ' "$FAKE_LOG" | grep -F -- "$1/" || true; }
: >"$FAKE_LOG"

echo "== shell syntax and shellcheck"
SCRIPTS=("$D"/bootstrap.sh "$D"/deploy.sh "$D"/restore.sh "$D"/restore-drill.sh "$D"/credentials-dropin.sh "$D"/backup-key.sh "$D"/egress-switch.sh "$D"/syncthing/check-keep-downloaded.sh "$D"/deploy_test.sh)
for s in "${SCRIPTS[@]}"; do bash -n "$s" || fail "syntax $s"; grep -q '^#!/usr/bin/env bash' <<<"$(head -1 "$s")" || fail "shebang $s"; grep -q '^set -euo pipefail' "$s" || fail "no strict mode in $s"; done
if command -v shellcheck >/dev/null 2>&1; then
  shellcheck -x "${SCRIPTS[@]}" || fail "shellcheck"
else
  echo "skip: shellcheck not installed"
fi
PIPE_SH='(curl|wget)[^#]*\|[[:space:]]*(sudo )?(ba)?sh'
if grep -nE "$PIPE_SH" "$D"/bootstrap.sh "$D"/deploy.sh "$D"/restore.sh "$D"/restore-drill.sh "$D"/credentials-dropin.sh >/dev/null; then fail "download piped into a shell"; fi
if grep -nE 'echo[^#]*(KEY|TOKEN|SECRET)=|printenv|^[[:space:]]*env[[:space:]]*$|set -x' "$D"/bootstrap.sh "$D"/deploy.sh "$D"/restore.sh "$D"/restore-drill.sh "$D"/backup-key.sh >/dev/null; then fail "script may print secrets or the environment"; fi

echo "== bootstrap --dry-run"
printf 'ID=ubuntu\nVERSION_ID="24.04"\nPRETTY_NAME="Ubuntu 24.04 LTS"\n' >"$T/os-ubuntu"
printf 'ID=ubuntu\nVERSION_ID="26.04"\nPRETTY_NAME="Ubuntu 26.04.1 LTS"\n' >"$T/os-ubuntu2604"
printf 'ID=ubuntu\nVERSION_ID="22.04"\nPRETTY_NAME="Ubuntu 22.04 LTS"\n' >"$T/os-ubuntu2204"
printf 'ID=debian\nVERSION_ID="12"\nPRETTY_NAME="Debian 12"\n' >"$T/os-debian"
printf 'tskey-auth-SUPERSECRET\n' >"$T/authkey"
# A machine without PostgreSQL, whatever this one has (GitHub's runners come with it).
mkdir -p "$T/nopg"
printf '#!/bin/sh\nexit 1\n' >"$T/nopg/dpkg-query"
printf '#!/bin/sh\n' >"$T/nopg/pg_lsclusters"
chmod +x "$T/nopg/dpkg-query" "$T/nopg/pg_lsclusters"
boot() { PATH="$T/nopg:$PATH" BATON_OS_RELEASE="$T/os-ubuntu" BATON_ARCH="$1" "$D/bootstrap.sh" --dry-run --tailscale-authkey-file "$T/authkey"; }
OUT="$(boot arm64)"
for want in \
  "would: useradd --system --home-dir /srv/baton --no-create-home --shell /bin/bash --user-group baton" \
  "would: install -d -o baton -g baton -m 0711 /srv/baton" \
  "would: useradd --system --home-dir /srv/agent --no-create-home --shell /usr/sbin/nologin --user-group baton-agent" \
  "would: useradd --system --home-dir /var/lib/baton-runner --no-create-home --shell /usr/sbin/nologin --user-group baton-runner" \
  "would: usermod -aG baton-agent baton" \
  "would: check that no process of baton-agent runs (stop baton-runner first)" \
  "would: runuser -u baton-agent -- find -P /srv/agent/work -mindepth 1 -maxdepth 1 -type d -user baton-agent -exec sh -c chmod\\ -R\\ u+w\\ \\\"\\\$@\\\"\\ \\&\\&\\ rm\\ -rf\\ \\\"\\\$@\\\" sh \\{\\} +" \
  "would: runuser -u baton-agent -- rm -f /srv/agent/.codex/auth.json" \
  "would: install -d -o baton-runner -g baton-agent -m 0750 /srv/agent" \
  "would: install -d -o baton-runner -g baton-agent -m 2750 /srv/agent/work" \
  "would: install -d -o baton-runner -g baton -m 2750 /srv/agent/logs" \
  "would: install -d -o baton-runner -g baton -m 2750 /srv/agent/out" \
  "would: install -d -o baton-runner -g baton-runner -m 0700 /var/lib/baton-runner" \
  "would: move /etc/baton-runner/codex-auth.json to /var/lib/baton-runner/codex-auth.json as user baton-runner" \
  "would: write /etc/baton-runner/config.toml (mode 0644, owner root:root)" \
  "would: write /etc/baton-runner/gitconfig (mode 0644, owner root:root)" \
  "Codex logs in for the runner, into a private temp dir, never through /srv/agent" \
  "before a re-run of this script: systemctl stop baton-runner" \
  "/etc/systemd/system/baton-runner.service" "/etc/systemd/system/baton-runner.socket" \
  "would: runuser -u baton -- chgrp -h baton-agent /srv/baton/repos" \
  "would: runuser -u baton -- install -d -m 0700 /srv/baton/syncthing-versions" \
  "would: runuser -u baton -- find -P /srv/baton/repos -xdev -user baton \\( -type d -o -type f -links 1 \\) -exec chgrp -h baton-agent" \
  "would: runuser -u baton -- find -P /srv/baton/repos -xdev -user baton -type f -links 1 -exec chmod" \
  "would: runuser -u baton -- find -P /srv/baton -mindepth 1 -maxdepth 1 \\! -type l -exec chmod o-rwx" \
  "would: runuser -u baton-agent -- env -C / HOME=/nonexistent /usr/local/bin/claude --version" \
  "would: runuser -u baton-agent -- env -C / HOME=/nonexistent /usr/local/bin/codex --version" \
  "systemctl enable --now cloudflared baton-runner.socket baton-runner baton" \
  "would: install -d -o baton -g baton -m 0700 /etc/baton/credentials" \
  "would: ufw default deny incoming" \
  "would: ufw allow in on tailscale0" \
  "would: ufw --force enable" \
  "would: tailscale up --ssh --hostname baton-vm --auth-key=file:$T/authkey" \
  "https://pkgs.tailscale.com/stable/tailscale_1.106.6_arm64.tgz (sha256 76acc25127c51ea02241030e996e986144d8b9e1097140bba84bd37853ed0c28)" \
  "https://github.com/cloudflare/cloudflared/releases/download/2026.12.2/cloudflared-linux-arm64 (sha256 4dcab96c" \
  "syncthing-linux-arm64-v2.2.0.tar.gz (sha256 b318c3e4" \
  "https://go.dev/dl/go1.27.5.linux-arm64.tar.gz (sha256 6646f0fc" \
  "node-v26.15.1-linux-arm64.tar.xz (sha256 47740c47" \
  "gitleaks_8.30.1_linux_arm64.tar.gz (sha256 e4a487ee" \
  "golangci-lint-2.16.0-linux-arm64.tar.gz (sha256 528fd133" \
  "uv-aarch64-unknown-linux-gnu.tar.gz (sha256 8c02faed" \
  "@anthropic-ai/claude-code@2.1.353" "@openai/codex@0.179.0" \
  "/etc/systemd/system/baton.service" "/etc/systemd/system/baton-weekly.timer" "/etc/systemd/system/baton-backup.timer" \
  "/etc/systemd/system/baton-alert@.service" "/etc/systemd/system/baton-health.service" "/etc/systemd/system/baton-health.timer" \
  "/etc/systemd/system/baton-restore-drill.service" "/etc/systemd/system/baton-restore-drill.timer" \
  "would: install -m 0755 $D/restore-drill.sh /usr/local/lib/baton/restore-drill.sh" \
  "would: install -m 0755 $D/egress-switch.sh /usr/local/lib/baton/egress-switch.sh" \
  "/etc/systemd/system/cloudflared.service" "/etc/systemd/system/syncthing@.service" \
  "would: systemctl enable --now syncthing@baton" \
  "/etc/systemd/system/baton-plugin@.socket" "/etc/systemd/system/baton-plugin@.service" \
  "would: systemctl enable --now baton-plugin@1.socket baton-plugin@2.socket" "baton-plugin@16.socket" \
  "relaysEnabled" "Next, in order" \
  "would: runuser -u baton -- install -d -m 2750 /srv/baton/repos" \
  "would: runuser -u baton -- install -d -m 0700 /srv/baton/.config/baton" \
  "would: write /srv/baton/.config/baton/config.toml as user baton" \
  "would: npm install -g --prefix /usr/local --ignore-scripts" \
  "would: runuser -u baton -- env -C /srv/baton HOME=/srv/baton /usr/local/bin/claude --version" \
  "would: runuser -u baton -- env -C /srv/baton HOME=/srv/baton /usr/local/bin/codex --version" \
  "would: write /etc/profile.d/baton.sh" \
  "would: env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends postgresql" \
  "would: keep the new PostgreSQL server on localhost only" \
  'would: psql: CREATE ROLE "baton-agent" LOGIN CREATEDB NOSUPERUSER NOCREATEROLE NOREPLICATION NOBYPASSRLS' \
  "would: env UV_PYTHON_INSTALL_DIR=/opt/uv-python /usr/local/bin/uv python install --no-bin 3.12.16"; do
  has "$OUT" "$want" "bootstrap arm64"
done
# T-13: the VM writes the vault directly; the old brain write queue is not made.
hasnt "$OUT" "brain-queue" "bootstrap makes the old brain write queue"
# An old runner unit names the queue in ReadWritePaths (no "-"): it may go only once the new
# units are installed and loaded, or a runner restart in between fails.
main_line() { grep -nxF "  $1" "$D/bootstrap.sh" | tail -1 | cut -d: -f1; }
[ "$(main_line retire_brain_queue)" -gt "$(main_line install_units)" ] || fail "bootstrap retires brain-queue before install_units"
# Root creates /srv/baton itself and nothing below it.
hasnt "$OUT" "would: install -d -o baton -g baton -m 0711 /srv/baton/" "root creates paths below /srv/baton"
hasnt "$OUT" "/srv/agent/.codex/auth.json /etc/baton-runner" "root copies the Codex login from an agent-writable path"
hasnt "$OUT" "sudo -u baton-agent -H codex login" "Codex logs in through the agent home"
# Root takes /srv/agent over (and only then works below it) after the agents are gone.
order=""
for want in "would: check that no process of baton-agent runs" "would: runuser -u baton-agent -- find -P /srv/agent/work" \
  "would: install -d -o baton-runner -g baton-agent -m 0750 /srv/agent" "would: install -d -o baton-runner -g baton-agent -m 2750 /srv/agent/work"; do
  order+="$(grep -nF -- "$want" <<<"$OUT" | head -1 | cut -d: -f1) "
done
[ "$(tr ' ' '\n' <<<"$order" | grep . | sort -n | tr '\n' ' ')" = "$order" ] || fail "agent home takeover out of order: $order"
hasnt "$OUT" "would: chgrp" "root changes groups"
hasnt "$OUT" "would: find" "root walks a tree"
hasnt "$OUT" "would: install -o baton -g baton -m 0640" "root installs config.toml"
hasnt "$OUT" "sed -i" "root edits the syncthing config in place"
OUT_AMD="$(boot amd64)"
has "$OUT_AMD" "tailscale_1.106.6_amd64.tgz (sha256 c5913f5e" "bootstrap amd64"
has "$OUT_AMD" "gitleaks_8.30.1_linux_x64.tar.gz (sha256 551f6fc8" "bootstrap amd64"
has "$OUT_AMD" "uv-x86_64-unknown-linux-gnu.tar.gz" "bootstrap amd64"
hasnt "$OUT$OUT_AMD" "SUPERSECRET" "bootstrap leaks the auth key"
hasnt "$OUT" "| sh" "bootstrap pipes into a shell"
# Dry run must not change the machine: no marker files, no temp dirs left behind.
[ ! -e /srv/baton/.config/baton/config.toml ] || fail "dry run wrote config"
# Without an auth key file the manual step is printed, with no tailscale up command.
OUT2="$(BATON_OS_RELEASE="$T/os-ubuntu" BATON_ARCH=amd64 "$D/bootstrap.sh" --dry-run)"
has "$OUT2" "run 'tailscale up --ssh --hostname baton-vm'" "no auth key"
hasnt "$OUT2" "would: tailscale up" "no auth key"
# Wrong OS and unknown flags are refused.
if BATON_OS_RELEASE="$T/os-debian" "$D/bootstrap.sh" --dry-run >"$T/o" 2>&1; then fail "accepted Debian"; fi
has "$(cat "$T/o")" "Ubuntu 24.04 or 26.04 required" "os check"
if BATON_OS_RELEASE="$T/os-ubuntu2204" "$D/bootstrap.sh" --dry-run >"$T/o" 2>&1; then fail "accepted Ubuntu 22.04"; fi
has "$(cat "$T/o")" "Ubuntu 24.04 or 26.04 required" "os check 22.04"
OUT="$(BATON_OS_RELEASE="$T/os-ubuntu2604" BATON_ARCH=arm64 "$D/bootstrap.sh" --dry-run)" || fail "rejected Ubuntu 26.04"
has "$OUT" "baton bootstrap: Ubuntu 26.04, arm64" "26.04 accepted"
if BATON_OS_RELEASE="$T/os-ubuntu" "$D/bootstrap.sh" --bogus >"$T/o" 2>&1; then fail "accepted --bogus"; fi

# The git version decides who checks bundle objects; both answers are printed, never fatal.
mkdir -p "$T/gitbin"
printf '#!/bin/sh\necho "git version 2.43.0"\n' >"$T/gitbin/git"; chmod +x "$T/gitbin/git"
OUT="$(PATH="$T/gitbin:$PATH" BATON_OS_RELEASE="$T/os-ubuntu" BATON_ARCH=arm64 "$D/bootstrap.sh" --dry-run)" || fail "old git is fatal"
has "$OUT" "note: git version 2.43.0 is older than 2.46; Baton checks every agent bundle's objects itself" "old git"
printf '#!/bin/sh\necho "git version 2.53.0"\n' >"$T/gitbin/git"
OUT="$(PATH="$T/gitbin:$PATH" BATON_OS_RELEASE="$T/os-ubuntu2604" BATON_ARCH=arm64 "$D/bootstrap.sh" --dry-run)"
has "$OUT" "ok: git version 2.53.0 checks bundle objects on fetch" "new git"

echo "== bootstrap: adapts to an existing VM"
bootx() { BATON_OS_RELEASE="$T/os-ubuntu2604" BATON_ARCH=arm64 BATON_TUNNEL_ENV="${TENV:-$T/no-tunnel.env}" "$D/bootstrap.sh" --dry-run "$@"; }
# Plain VM: today's behaviour (own tunnel, ufw, tailscale), plus the time zone.
OUT="$(bootx)"
for want in "would: useradd --system --no-create-home --shell /usr/sbin/nologin --user-group cloudflared" \
  "would: install -d -o root -g cloudflared -m 0750 /etc/cloudflared" "cloudflared-linux-arm64 (sha256" "/etc/systemd/system/cloudflared.service" \
  "git ufw" "would: ufw --force enable" "tailscale_1.106.6_arm64.tgz" "Cloudflare Tunnel: tunnel login"; do
  has "$OUT" "$want" "plain VM"
done
# No --timezone and no BATON_TIMEZONE: the system zone is kept, whatever it is (never reset to UTC).
for z in UTC Europe/Prague ""; do
  OUT="$(FAKE_TZ=$z bootx)"
  hasnt "$OUT" "timedatectl set-timezone" "tz kept ($z)"
  has "$OUT" "ok: time zone is not set by bootstrap" "tz kept ($z)"
done
# Time zone already right: no change.
OUT="$(FAKE_TZ=Europe/Berlin bootx --timezone Europe/Berlin)"
hasnt "$OUT" "timedatectl set-timezone" "tz idempotent"
has "$OUT" "ok: time zone Europe/Berlin" "tz idempotent"
# Time zone is a parameter: --timezone, or BATON_TIMEZONE; the flag wins; without either it is left alone.
OUT="$(bootx --timezone Europe/Berlin)"
has "$OUT" "would: timedatectl set-timezone Europe/Berlin" "--timezone flag"
OUT="$(BATON_TIMEZONE=America/New_York bootx)"
has "$OUT" "would: timedatectl set-timezone America/New_York" "BATON_TIMEZONE"
OUT="$(BATON_TIMEZONE=America/New_York bootx --timezone Asia/Tokyo)"
has "$OUT" "would: timedatectl set-timezone Asia/Tokyo" "flag beats env"
hasnt "$OUT" "America/New_York" "flag beats env"
for badtz in Mars/Olympus_Mons "../etc/passwd" "/etc/passwd" "Europe" "UTC;reboot"; do
  if BATON_OS_RELEASE="$T/os-ubuntu2604" BATON_ARCH=arm64 "$D/bootstrap.sh" --dry-run --timezone "$badtz" >"$T/o" 2>&1; then fail "invalid time zone '$badtz' accepted"; fi
  has "$(cat "$T/o")" "unknown time zone '$badtz'" "invalid time zone '$badtz'"
  hasnt "$(cat "$T/o")" "would:" "invalid time zone '$badtz' changes nothing"
done
if BATON_OS_RELEASE="$T/os-ubuntu2604" "$D/bootstrap.sh" --dry-run --timezone >"$T/o" 2>&1; then fail "--timezone without a value accepted"; fi
has "$(cat "$T/o")" "--timezone needs an IANA zone name" "--timezone without a value"
if BATON_TIMEZONE=Nowhere/City BATON_OS_RELEASE="$T/os-ubuntu2604" "$D/bootstrap.sh" --dry-run >"$T/o" 2>&1; then fail "invalid BATON_TIMEZONE accepted"; fi
has "$(cat "$T/o")" "unknown time zone 'Nowhere/City'" "invalid BATON_TIMEZONE"
# Existing tunnel (tunnel.env present): untouched, dashboard hint printed.
printf 'placeholder\n' >"$T/tunnel.env"
check_tunnel() {
  has "$1" "add the public hostname to that tunnel in the Cloudflare dashboard (service http://127.0.0.1:7420)" "$2"
  for bad in "useradd --system --no-create-home --shell /usr/sbin/nologin" "-g cloudflared" "cloudflared-linux" \
    "/etc/systemd/system/cloudflared.service" "install -m 0755 /tmp/baton-bootstrap.XXXXXX/cloudflared"; do
    hasnt "$1" "$bad" "$2"
  done
  has "$1" "/etc/systemd/system/baton.service" "$2 still installs baton"
  hasnt "$1" "Cloudflare Tunnel: tunnel login" "$2"
}
OUT="$(TENV="$T/tunnel.env" bootx)"; check_tunnel "$OUT" "tunnel.env"
# cloudflared.service already enabled counts as an existing tunnel as well.
OUT="$(FAKE_CF_ENABLED=1 bootx)"; check_tunnel "$OUT" "enabled unit"
# netfilter-persistent: no ufw at all, existing rules kept.
OUT="$(FAKE_NETFILTER=1 bootx)"
hasnt "$OUT" "git ufw" "netfilter apt list"
hasnt "$OUT" "would: ufw" "netfilter"
hasnt "$OUT" "ufw --force enable" "netfilter"
has "$OUT" "the existing iptables rules are not changed" "netfilter"
hasnt "$OUT" "deny by default, tailscale0 allowed" "netfilter: no unchecked claim"
has "$OUT" "ok: no INPUT rule accepts tcp/22 from any address" "netfilter: 22 closed"
# Oracle's default image accepts tcp/22 from anywhere: warn with the fix, change nothing.
: >"$FAKE_LOG"
OUT="$(FAKE_NETFILTER=1 FAKE_IPT=oracle bootx)"
has "$OUT" "warning: iptables INPUT accepts SSH (tcp/22) from any address" "netfilter: 22 open"
has "$OUT" "-A INPUT -p tcp -m state --state NEW -m tcp --dport 22 -j ACCEPT" "netfilter: shows the rule"
has "$OUT" "VCN security list" "netfilter: names the fix"
hasnt "$OUT" "-i tailscale0 -p tcp" "netfilter: tailnet-only 22 is fine"
hasnt "$OUT" "-s 10.0.0.0/8" "netfilter: source-limited 22 is fine"
[ "$(grep '^iptables ' "$FAKE_LOG" | grep -vc '^iptables -S INPUT$')" = 0 ] || fail "bootstrap changed iptables: $(grep '^iptables ' "$FAKE_LOG")"
OUT="$(FAKE_NETFILTER=1 FAKE_IPT=fail bootx)"
has "$OUT" "could not read 'iptables -S INPUT'" "netfilter: unreadable rules"
has "$OUT" "apt-get install -y -qq --no-install-recommends ca-certificates curl git unattended-upgrades" "netfilter apt list keeps the rest"
# Tailscale already up: no install, no up, no hostname.
OUT="$(FAKE_TS_UP=1 bootx --tailscale-authkey-file "$T/authkey")"
hasnt "$OUT" "tailscale_1.106.6" "tailscale up"
hasnt "$OUT" "would: tailscale up" "tailscale up"
hasnt "$OUT" "--hostname baton-vm" "tailscale up"
hasnt "$OUT" "enable --now tailscaled" "tailscale up"
has "$OUT" "already on the tailnet" "tailscale up"
# A whole VM: all of the above together.
OUT="$(FAKE_TS_UP=1 FAKE_NETFILTER=1 FAKE_CF_ENABLED=1 bootx)"
check_tunnel "$OUT" "oracle VM"
hasnt "$OUT" "git ufw" "oracle VM"
hasnt "$OUT" "would: ufw" "oracle VM"
hasnt "$OUT" "would: tailscale up" "oracle VM"
# The checksum table covers every pinned tool for both architectures.
for tool in tailscale cloudflared syncthing go node gitleaks golangci-lint uv; do
  for arch in amd64 arm64; do
    grep -qE "^    $tool-$arch\) echo [0-9a-f]{64} ;;" "$D/bootstrap.sh" || fail "no checksum for $tool-$arch"
  done
done
# Versions are pinned at the top of the file.
grep -q '^TAILSCALE_VERSION=' <<<"$(head -60 "$D/bootstrap.sh")" || fail "versions not at the top"

echo "== bootstrap: as root, never follows a path below /srv/baton"
# Real (non-dry) runs of single bootstrap steps, sourced, against a temp tree. Through
# the root fakes the log shows which user ran each command.
SRVT="$T/srv"
srvrun() { # srvrun <step...>: run bootstrap steps with SRV=$SRVT and PROFILE_FILE=$T/profile.d/baton.sh
  local steps="$*"
  # shellcheck disable=SC1091,SC2034 # bootstrap.sh is checked on its own; SRV, PROFILE_FILE and DRY are its globals
  ( set --; PATH="$RB:$PATH"; . "$D/bootstrap.sh"; SRV="$SRVT"; PROFILE_FILE="$T/profile.d/baton.sh"; DRY=0
    AGENT_HOME="$T/agent"; RUNNER_CONF="$T/etc/baton-runner/config.toml"; RUNNER_GITCONFIG="$T/etc/baton-runner/gitconfig"
    RUNNER_STATE="$T/var/lib/baton-runner"; OLD_CODEX_AUTH="$T/etc/baton-runner/codex-auth.json"
    TREE_OWNER="$(id -un)"; OLD_RUN_OWNER="$(id -un)"
    for s in $steps; do "$s"; done )
}
syncthing_cfg() { # what syncthing generate writes (abridged): the GUI on loopback TCP
  printf '<configuration>\n<device id="X"><address>dynamic</address></device>\n<gui enabled="true" tls="false">\n<address>%s</address>\n<apikey>k</apikey>\n</gui>\n' "${1:-127.0.0.1:8384}"
  printf '<globalAnnounceEnabled>true</globalAnnounceEnabled><localAnnounceEnabled>true</localAnnounceEnabled>\n<relaysEnabled>true</relaysEnabled><natEnabled>true</natEnabled><urAccepted>0</urAccepted>\n</configuration>\n'
}
rm -rf "$SRVT"; : >"$FAKE_LOG"
srvrun make_srv_tree >"$T/o" 2>&1 || fail "fresh tree: $(cat "$T/o")"
for d in repos worktrees vault syncthing-versions backups .config/baton; do [ -d "$SRVT/$d" ] && [ ! -L "$SRVT/$d" ] || fail "no $SRVT/$d"; done
[ ! -e "$SRVT/brain-queue" ] || fail "a fresh tree has the old brain-queue"
mkdir -p "$SRVT/.config/syncthing"; syncthing_cfg >"$SRVT/.config/syncthing/config.xml"
srvrun install_baton_config install_baton_profile setup_syncthing >"$T/o" 2>&1 || fail "steps: $(cat "$T/o")"
cmp -s "$SRVT/.config/baton/config.toml" "$D/config.toml.tmpl" || fail "config.toml is not the template"
C="$(cat "$SRVT/.config/syncthing/config.xml")"
for want in "<globalAnnounceEnabled>false<" "<localAnnounceEnabled>false<" "<relaysEnabled>false<" "<natEnabled>false<" "<urAccepted>-1</urAccepted>" \
  "<address>$SRVT/.config/syncthing/gui.sock</address>" "<address>dynamic</address>"; do
  has "$C" "$want" "syncthing config"
done
hasnt "$C" "127.0.0.1:8384" "syncthing GUI still on loopback TCP"
# A GUI on any other TCP address is refused: agents share the host's network.
syncthing_cfg 0.0.0.0:8384 >"$SRVT/.config/syncthing/config.xml"
if srvrun setup_syncthing >"$T/o" 2>&1; then fail "setup_syncthing accepted a GUI on 0.0.0.0:8384"; fi
has "$(cat "$T/o")" "GUI" "setup_syncthing names the GUI address"
syncthing_cfg >"$SRVT/.config/syncthing/config.xml"
srvrun setup_syncthing >"$T/o" 2>&1 || fail "setup_syncthing: $(cat "$T/o")"
# shellcheck disable=SC2016 # literal $PATH
has "$(cat "$SRVT/.profile")" "export PATH=\"\$PATH:$SRVT/go/bin\"" "baton .profile appends go/bin"
has "$(cat "$FAKE_LOG")" "runuser -u baton -- install -d -m 2750 $SRVT/repos" "subdirs made as baton"
[ -z "$(root_touched_below "$SRVT")" ] || fail "root touched a path below the tree: $(root_touched_below "$SRVT")"
# Again: nothing changes, nothing is appended twice, a filled-in config.toml stays.
printf 'role = "server" # filled in\n' >"$SRVT/.config/baton/config.toml"
srvrun make_srv_tree install_baton_config install_baton_profile setup_syncthing >"$T/o" 2>&1 || fail "re-run: $(cat "$T/o")"
[ "$(grep -c 'go/bin' "$SRVT/.profile")" = 1 ] || fail ".profile line appended twice"
has "$(cat "$SRVT/.config/baton/config.toml")" "filled in" "config.toml kept on re-run"
# A symlink planted anywhere on those paths is refused, and its target stays untouched.
planted() { # planted <link below $SRVT> <step>: plant link -> $T/victim, expect refusal
  rm -rf "$SRVT" "$T/victim"; mkdir -p "$SRVT/.config/baton" "$SRVT/.config/syncthing" "$T/victim"
  syncthing_cfg >"$T/victim/config.xml"; cp "$T/victim/config.xml" "$T/victim.orig"
  rm -rf "${SRVT:?}/$1"; ln -s "$T/victim${3:-}" "$SRVT/$1"
  if srvrun "$2" >"$T/o" 2>&1; then fail "$2 followed the planted symlink $1"; fi
  has "$(cat "$T/o")" "is a symlink" "$2 refuses $1"
  [ -z "$(find "$T/victim" -mindepth 1 ! -name config.xml)" ] || fail "$2 wrote into the symlink target of $1: $(ls -A "$T/victim")"
  cmp -s "$T/victim/config.xml" "$T/victim.orig" || fail "$2 changed the symlink target of $1"
}
planted .config make_srv_tree
planted repos make_srv_tree
planted .config/baton/config.toml install_baton_config /config.xml
planted .config/baton install_baton_config
planted .config/syncthing/config.xml setup_syncthing /config.xml
planted .config/syncthing setup_syncthing
planted .profile install_baton_profile /config.xml
# /srv/baton itself being a symlink is refused before anything else.
rm -rf "$SRVT" "$T/victim"; mkdir -p "$T/victim"; ln -s "$T/victim" "$SRVT"
if srvrun make_srv_tree >"$T/o" 2>&1; then fail "followed /srv/baton as a symlink"; fi
has "$(cat "$T/o")" "is a symlink" "srv symlink"
[ -z "$(ls -A "$T/victim")" ] || fail "wrote through the /srv/baton symlink"
rm -f "$SRVT"
# The global profile holds only root-owned dirs, and an old one with /srv/baton is rewritten.
mkdir -p "$T/profile.d"
# shellcheck disable=SC2016 # literal $PATH
printf 'export PATH="/usr/local/go/bin:/srv/baton/go/bin:$PATH"\n' >"$T/profile.d/baton.sh"
srvrun install_profile >"$T/o" 2>&1 || fail "install_profile: $(cat "$T/o")"
P="$(cat "$T/profile.d/baton.sh")"
hasnt "$P" "/srv/baton" "global profile"
# shellcheck disable=SC2016 # literal $PATH
has "$P" 'PATH="$PATH:/usr/local/go/bin"' "global profile appends the go toolchain"
hasnt "$P" 'PATH="/' "global profile prepends"

echo "== bootstrap: permission layout for the agent user"
# mode_of <path>: octal mode with the special bits (4 digits), on Linux and macOS alike.
mode_of() { perl -e 'printf "%04o", (lstat $ARGV[0])[2] & 07777' "$1"; }
# group_of <path>: the group bootstrap gave it (fake chgrp records it), else baton.
group_of() { awk -v p="$1" '$1 == p { g = $2 } END { print (g == "" ? "baton" : g) }' "$FAKE_STATE/groups" 2>/dev/null || echo baton; }
# agent_can <r|w> <path below $SRVT>: would user baton-agent (not the owner, member of group
# baton-agent only) get that access? Every directory on the way needs x for its class.
agent_can() {
  local want="$1" p="$2" cur="$SRVT" rest part m bits parts
  rest="${p#"$SRVT"/}"; IFS=/ read -r -a parts <<<"$rest"
  for part in "${parts[@]}"; do
    m="$(mode_of "$cur")"
    if [ "$(group_of "$cur")" = baton-agent ]; then bits=$(( (8#$m >> 3) & 7 )); else bits=$(( 8#$m & 7 )); fi
    (( bits & 1 )) || return 1
    cur="$cur/$part"
  done
  [ ! -L "$cur" ] || return 1
  m="$(mode_of "$cur")"
  if [ "$(group_of "$cur")" = baton-agent ]; then bits=$(( (8#$m >> 3) & 7 )); else bits=$(( 8#$m & 7 )); fi
  case "$want" in r) (( bits & 4 )) ;; w) (( bits & 2 )) ;; esac
}
rm -rf "$SRVT" "$T/victim2"; : >"$FAKE_LOG"; : >"$FAKE_STATE/groups"
srvrun make_srv_tree >"$T/o" 2>&1 || fail "tree: $(cat "$T/o")"
# What an older VM has: content made while agents ran as baton, some of it world-readable,
# and links an agent may have planted.
mkdir -p "$SRVT/repos/alpha/.git/objects/ab" "$SRVT/vault/02_Projects" "$SRVT/.ssh" "$SRVT/go/pkg" "$SRVT/runs/r-1"
printf 'ref: refs/heads/main\n' >"$SRVT/repos/alpha/.git/HEAD"; chmod 0600 "$SRVT/repos/alpha/.git/HEAD"
printf 'x' >"$SRVT/repos/alpha/.git/objects/ab/cd"; chmod 0444 "$SRVT/repos/alpha/.git/objects/ab/cd"; chmod 0700 "$SRVT/repos/alpha/.git/objects/ab"
printf 'note\n' >"$SRVT/vault/02_Projects/n.md"
# The old brain write queue (before T-13), with a write still in it.
mkdir -p "$SRVT/brain-queue"; chmod 2770 "$SRVT/brain-queue"
printf 'q\n' >"$SRVT/brain-queue/q1.json"; chmod 0640 "$SRVT/brain-queue/q1.json"
for f in state.sqlite state.sqlite-wal .config/baton/config.toml .ssh/id_ed25519 backups/b.age go/pkg/cache.txt runs/r-1/agent.log .profile; do
  printf 'secret\n' >"$SRVT/$f"; chmod 0644 "$SRVT/$f"
done
chmod 0755 "$SRVT/.ssh" "$SRVT/go" "$SRVT/go/pkg" "$SRVT/runs" "$SRVT/runs/r-1"
printf 'victim\n' >"$T/victim2"; chmod 0644 "$T/victim2"
ln -s "$SRVT/state.sqlite" "$SRVT/repos/alpha/evil-db"
ln -s "$T/victim2" "$SRVT/vault/evil"
srvrun share_srv retire_brain_queue >"$T/o" 2>&1 || fail "share_srv: $(cat "$T/o")"
[ "$(mode_of "$SRVT")" = 0711 ] || fail "/srv/baton mode $(mode_of "$SRVT"), want 0711"
for e in repos:2750:baton-agent gomod:2750:baton-agent vault:2750:baton-agent syncthing-versions:0700:baton .config:0700:baton backups:0700:baton .ssh:0700:baton worktrees:0700:baton; do
  IFS=: read -r d m g <<<"$e"
  [ "$(mode_of "$SRVT/$d")" = "$m" ] || fail "$d mode $(mode_of "$SRVT/$d"), want $m"
  [ "$(group_of "$SRVT/$d")" = "$g" ] || fail "$d group $(group_of "$SRVT/$d"), want $g"
done
for f in state.sqlite state.sqlite-wal; do [ "$(mode_of "$SRVT/$f")" = 0600 ] || fail "$f mode $(mode_of "$SRVT/$f")"; done
for f in repos/alpha/.git/HEAD repos/alpha/.git/objects/ab/cd vault/02_Projects/n.md; do
  agent_can r "$SRVT/$f" || fail "the agent cannot read $f ($(mode_of "$SRVT/$f"), group $(group_of "$SRVT/$f"))"
done
# A queue with files in it is kept for the owner to check, closed to agents; an empty one goes.
[ -f "$SRVT/brain-queue/q1.json" ] || fail "share_srv removed a queued brain write"
[ "$(mode_of "$SRVT/brain-queue")" = 0700 ] || fail "brain-queue mode $(mode_of "$SRVT/brain-queue"), want 0700"
has "$(cat "$T/o")" "kept $SRVT/brain-queue" "share_srv names the kept brain-queue"
for f in brain-queue brain-queue/q1.json; do
  if agent_can r "$SRVT/$f"; then fail "the agent can read $f"; fi
  if agent_can w "$SRVT/$f"; then fail "the agent can write $f"; fi
done
for f in repos/alpha/.git/HEAD repos/alpha vault/02_Projects/n.md; do
  if agent_can w "$SRVT/$f"; then fail "the agent can write $f"; fi
done
for f in state.sqlite state.sqlite-wal .config/baton/config.toml .ssh/id_ed25519 backups/b.age go/pkg/cache.txt runs/r-1/agent.log .profile; do
  if agent_can r "$SRVT/$f"; then fail "the agent can read Baton's $f"; fi
done
# Planted links: neither the links nor their targets were changed.
G="$(cat "$FAKE_STATE/groups")"
for l in "$SRVT/repos/alpha/evil-db" "$SRVT/vault/evil" "$SRVT/state.sqlite" "$T/victim2"; do
  if grep -qF -- "$l " <<<"$G"; then fail "chgrp reached $l"; fi
done
[ "$(mode_of "$T/victim2")" = 0644 ] || fail "a link target outside the tree was changed"
[ -z "$(root_touched_below "$SRVT")" ] || fail "root touched a path below the tree: $(root_touched_below "$SRVT")"
has "$(cat "$FAKE_LOG")" "as=baton chmod" "permissions changed as baton"
# Again: the same layout, nothing new.
cp "$FAKE_STATE/groups" "$T/groups.1"
srvrun make_srv_tree share_srv >"$T/o" 2>&1 || fail "share_srv re-run: $(cat "$T/o")"
[ "$(mode_of "$SRVT/repos")" = 2750 ] && [ "$(mode_of "$SRVT/state.sqlite")" = 0600 ] || fail "re-run changed the layout"
# A symlinked repos dir is refused before anything is changed.
rm -rf "$T/victim3"; mkdir -p "$T/victim3"; chmod 0700 "$T/victim3"
mv "$SRVT/repos" "$T/repos.real"; ln -s "$T/victim3" "$SRVT/repos"
if srvrun share_srv >"$T/o" 2>&1; then fail "share_srv followed a symlinked repos"; fi
has "$(cat "$T/o")" "is a symlink" "share_srv refuses a linked repos"
[ "$(mode_of "$T/victim3")" = 0700 ] || fail "share_srv changed the target of a linked repos"
rm -f "$SRVT/repos"; mv "$T/repos.real" "$SRVT/repos"
# The old brain-queue: a symlink is refused; once its writes are dealt with, the empty dir goes.
rm -f "$SRVT/brain-queue/q1.json"; rmdir "$SRVT/brain-queue"; ln -s "$T/victim3" "$SRVT/brain-queue"
if srvrun retire_brain_queue >"$T/o" 2>&1; then fail "retire_brain_queue followed a symlinked brain-queue"; fi
has "$(cat "$T/o")" "is a symlink" "share_srv refuses a linked brain-queue"
[ -d "$T/victim3" ] && [ "$(mode_of "$T/victim3")" = 0700 ] || fail "share_srv changed the target of a linked brain-queue"
rm -f "$SRVT/brain-queue"; mkdir "$SRVT/brain-queue"
srvrun retire_brain_queue >"$T/o" 2>&1 || fail "retire_brain_queue with an empty brain-queue: $(cat "$T/o")"
[ ! -e "$SRVT/brain-queue" ] || fail "share_srv kept an empty brain-queue"
# A hard link in a shared tree (an agent that ran as baton could link Baton's database into a
# repo) is refused before anything changes: chgrp/chmod would reach the other name too.
chmod 0600 "$SRVT/state.sqlite"; ln "$SRVT/state.sqlite" "$SRVT/vault/02_Projects/db.md"
chmod 0640 "$SRVT/repos/alpha/.git/HEAD"
if srvrun share_srv >"$T/o" 2>&1; then fail "share_srv went on with a hard link in the vault"; fi
has "$(cat "$T/o")" "hard links" "share_srv refuses hard links"
has "$(cat "$T/o")" "$SRVT/vault/02_Projects/db.md" "share_srv names the hard link"
[ "$(mode_of "$SRVT/state.sqlite")" = 0600 ] || fail "share_srv changed a hard-linked file"
[ "$(mode_of "$SRVT/repos/alpha/.git/HEAD")" = 0640 ] || fail "share_srv changed the repos before refusing"
rm -f "$SRVT/vault/02_Projects/db.md"
srvrun share_srv >"$T/o" 2>&1 || fail "share_srv after the link went: $(cat "$T/o")"

echo "== bootstrap: agent home and runner config"
rm -rf "${T:?}/agent" "${T:?}/etc" "${T:?}/var"; : >"$FAKE_LOG"
# What the agent user left when it owned /srv/agent: a run dir with Go's read-only module
# cache, and its own Codex login.
mkdir -p "$T/agent/work/r-1-old/go/pkg/mod/m@v1" "$T/agent/.codex" "$T/agent/logs/r-1-old"
chmod 0555 "$T/agent/work/r-1-old/go/pkg/mod/m@v1" "$T/agent/work/r-1-old/go/pkg/mod"
echo '{}' >"$T/agent/.codex/auth.json"
srvrun make_agent_home install_runner_config install_runner_gitconfig >"$T/o" 2>&1 || fail "agent home: $(cat "$T/o")"
[ "$(mode_of "$T/agent")" = 0750 ] || fail "agent home mode $(mode_of "$T/agent")"
[ ! -e "$T/agent/work/r-1-old" ] || fail "an old run dir survived the takeover"
[ ! -e "$T/agent/.codex/auth.json" ] || fail "the agent's old Codex login survived"
[ -d "$T/agent/logs/r-1-old" ] || fail "old logs were removed"
L="$(cat "$FAKE_LOG")"
has "$L" "pgrep -u baton-agent" "agent home: no agent may run"
has "$L" "as=root install -d -o baton-runner -g baton-agent -m 0750 $T/agent" "agent home taken by baton-runner"
for e in work:baton-agent logs:baton out:baton; do
  has "$L" "as=root install -d -o baton-runner -g ${e#*:} -m 2750 $T/agent/${e%%:*}" "agent home: ${e%%:*} owned by baton-runner, group ${e#*:}, setgid"
done
has "$L" "as=baton-agent rm -f $T/agent/.codex/auth.json" "the old login is removed as baton-agent"
RC_="$(cat "$T/etc/baton-runner/config.toml")"
for want in 'role = "server"' 'agent_home = "'"$T/agent"'"' 'runner_socket = "/run/baton-runner.sock"' 'baton_user = "baton"' 'repos_dir = "'"$SRVT/repos"'"' \
  'agent_user = "baton-agent"' 'data_dir = "'"$T/var/lib/baton-runner"'"'; do
  has "$RC_" "$want" "runner config"
done
has "$(cat "$FAKE_LOG")" "chown root:root $T/etc/baton-runner/config.toml.tmp" "runner config owned by root"
GC_="$(cat "$T/etc/baton-runner/gitconfig")"
for want in "hooksPath = /dev/null" "fsmonitor = false"; do has "$GC_" "$want" "runner gitconfig"; done
has "$(cat "$FAKE_LOG")" "chown root:root $T/etc/baton-runner/gitconfig.tmp" "runner gitconfig owned by root"
[ "$(mode_of "$T/etc/baton-runner/config.toml")" = 0644 ] || fail "runner config mode"
# Again: idempotent.
srvrun make_agent_home >"$T/o" 2>&1 || fail "make_agent_home re-run: $(cat "$T/o")"
# A running agent stops it before anything changes.
: >"$FAKE_LOG"
if FAKE_AGENT_PROCS=1 srvrun make_agent_home >"$T/o" 2>&1; then fail "make_agent_home went on while agents run"; fi
has "$(cat "$T/o")" "systemctl stop baton-runner" "running agents: names the fix"
hasnt "$(cat "$FAKE_LOG")" "install -d" "running agents: nothing changed"
# A linked work dir is refused.
mv "$T/agent/work" "$T/work.real"; mkdir -p "$T/victim5"; ln -s "$T/victim5" "$T/agent/work"
if srvrun make_agent_home >"$T/o" 2>&1; then fail "make_agent_home took a symlinked work dir"; fi
has "$(cat "$T/o")" "is a symlink" "work symlink refused"
rm -f "$T/agent/work"; mv "$T/work.real" "$T/agent/work"
rm -rf "$T/agent" "$T/victim4"; mkdir -p "$T/victim4"; ln -s "$T/victim4" "$T/agent"
if srvrun make_agent_home >"$T/o" 2>&1; then fail "make_agent_home followed a symlink"; fi
has "$(cat "$T/o")" "is a symlink" "agent home symlink"
rm -f "$T/agent"

echo "== bootstrap: the Codex login moves to the runner"
mkdir -p "$T/etc/baton-runner"; : >"$FAKE_LOG"
OLD="$T/etc/baton-runner/codex-auth.json"; NEW="$T/var/lib/baton-runner/codex-auth.json"
printf '%s' 'claude-token-not-a-login' >"$OLD"
if srvrun migrate_codex_login >"$T/o" 2>&1; then fail "a non-login moved to the runner"; fi
has "$(cat "$T/o")" "is not a Codex login" "non-login refused"
[ ! -e "$NEW" ] || fail "a non-login was copied"
rm -f "$OLD"; ln -s "$T/victim2" "$OLD"
if srvrun migrate_codex_login >"$T/o" 2>&1; then fail "a linked login moved"; fi
has "$(cat "$T/o")" "not a regular file" "linked login refused"
rm -f "$OLD"; printf '%s' '{"OPENAI_API_KEY":null,"tokens":{"refresh_token":"r"}}' >"$OLD"
srvrun migrate_codex_login >"$T/o" 2>&1 || fail "login migration: $(cat "$T/o")"
[ "$(cat "$NEW")" = '{"OPENAI_API_KEY":null,"tokens":{"refresh_token":"r"}}' ] || fail "login not moved"
[ "$(mode_of "$NEW")" = 0600 ] || fail "moved login mode $(mode_of "$NEW")"
[ ! -e "$OLD" ] || fail "old login left in /etc/baton-runner"
has "$(cat "$FAKE_LOG")" "runuser -u baton-runner -- sh -c" "login written as baton-runner"
srvrun migrate_codex_login >"$T/o" 2>&1 || fail "login migration again: $(cat "$T/o")"

echo "== bootstrap: the hard-link check reports every link and a failed search"
rm -rf "$T/hl"; mkdir -p "$T/hl/a" "$T/hl/b"; echo x >"$T/hl/x"
ln "$T/hl/x" "$T/hl/a/x1"; ln "$T/hl/x" "$T/hl/b/x2"
srvrun_hl() {
  # shellcheck disable=SC1091,SC2034 # as in srvrun
  ( set --; PATH="$RB:$PATH"; . "$D/bootstrap.sh"; SRV="$T/hl"; DRY=0; refuse_hardlinks "$T/hl/a" "$T/hl/b" )
}
if srvrun_hl >"$T/o" 2>&1; then fail "hard links accepted"; fi
if ! grep -qx "$T/hl/a/x1" "$T/o" || ! grep -qx "$T/hl/b/x2" "$T/o"; then fail "hard links not listed one per line: $(cat "$T/o")"; fi
rm -f "$T/hl/a/x1" "$T/hl/b/x2"; mkdir -p "$T/hl/b/locked"; chmod 000 "$T/hl/b/locked"
if srvrun_hl >"$T/o" 2>&1; then fail "a search that could not see everything passed"; fi
has "$(cat "$T/o")" "could not check $T/hl/b for hard links" "failed search reported"
chmod 755 "$T/hl/b/locked"

echo "== bootstrap: Baton's config follows the runner socket, agents stay out of group baton"
rm -rf "$SRVT"; mkdir -p "$SRVT/.config/baton"
sed 's/^runner_socket = .*/runner_socket = "\/run\/baton-runner\/runner.sock"/' "$D/config.toml.tmpl" >"$SRVT/.config/baton/config.toml"
printf 'public_host = "filled.example"\n' >>"$SRVT/.config/baton/config.toml"
: >"$FAKE_LOG"
srvrun migrate_baton_config >"$T/o" 2>&1 || fail "migrate_baton_config: $(cat "$T/o")"
C="$(cat "$SRVT/.config/baton/config.toml")"
has "$C" 'runner_socket = "/run/baton-runner.sock"' "socket path migrated"
hasnt "$C" "/run/baton-runner/runner.sock" "old socket path left"
has "$C" 'public_host = "filled.example"' "filled-in config kept"
[ -z "$(root_touched_below "$SRVT")" ] || fail "root edited Baton's config: $(root_touched_below "$SRVT")"
srvrun migrate_baton_config >"$T/o" 2>&1 || fail "migrate_baton_config again"
has "$(cat "$T/o")" "ok: $SRVT/.config/baton/config.toml" "migration idempotent"
rm -f "$SRVT/.config/baton/config.toml"; ln -s "$T/victim2" "$SRVT/.config/baton/config.toml"
if srvrun migrate_baton_config >"$T/o" 2>&1; then fail "migrate_baton_config followed a symlink"; fi
has "$(cat "$T/o")" "is a symlink" "config symlink refused"
# baton-agent in group baton could connect to the runner, in group baton-runner write its
# cgroups and the Codex login: both refused.
for g in baton baton-runner; do
  if FAKE_AGENT_GROUPS="baton-agent $g" srvrun check_agent_groups >"$T/o" 2>&1; then fail "baton-agent in group $g accepted"; fi
  has "$(cat "$T/o")" "gpasswd -d baton-agent $g" "group check names the fix ($g)"
done
FAKE_AGENT_GROUPS="baton-agent" srvrun check_agent_groups >"$T/o" 2>&1 || fail "group check: $(cat "$T/o")"

echo "== bootstrap: agent test toolchain (T-48)"
TC="$T/toolchain"; mkdir -p "$TC/bin"
cat >"$TC/bin/runuser" <<'S'
#!/bin/sh
echo "runuser $*" >>"$FAKE_LOG"
[ "$1 $2 $3" = "-u postgres --" ] || { echo "fake runuser: want -u postgres --" >&2; exit 2; }
shift 3; exec "$@"
S
cat >"$TC/bin/apt-get" <<'S'
#!/bin/sh
echo "apt-get $*" >>"$FAKE_LOG"
echo "postgresql install ok installed" >"$FAKE_STATE/pg-pkgs"
echo localhost >"$FAKE_STATE/pg-listen"; touch "$FAKE_STATE/pg-up"
S
cat >"$TC/bin/systemctl" <<'S'
#!/bin/sh
echo "systemctl $*" >>"$FAKE_LOG"
[ "$1" != restart ] || touch "$FAKE_STATE/pg-up"
S
cat >"$TC/bin/pg_lsclusters" <<'S'
#!/bin/sh
cat "$FAKE_STATE/pg-clusters" 2>/dev/null || true
S
cat >"$TC/bin/psql" <<'S'
#!/bin/sh
for sql; do :; done
echo "psql $sql" >>"$FAKE_LOG"
[ -e "$FAKE_STATE/pg-up" ] || { echo "fake psql: no server" >&2; exit 2; }
want='"baton-agent" LOGIN CREATEDB NOSUPERUSER NOCREATEROLE NOREPLICATION NOBYPASSRLS'
case "$sql" in
  "SHOW listen_addresses") cat "$FAKE_STATE/pg-listen" ;;
  "ALTER SYSTEM SET listen_addresses = 'localhost'") echo localhost >"$FAKE_STATE/pg-listen" ;;
  SELECT*pg_roles*) cat "$FAKE_STATE/pg-role" 2>/dev/null || true ;;
  SELECT*pg_database*) cat "$FAKE_STATE/pg-dbs" 2>/dev/null || true ;;
  "CREATE ROLE $want"|"ALTER ROLE $want") echo 't|t|f|f|f|f' >"$FAKE_STATE/pg-role" ;;
  *) echo "fake psql: unexpected statement: $sql" >&2; exit 1 ;;
esac
S
cat >"$TC/bin/uv" <<'S'
#!/bin/sh
echo "uv $* dir=$UV_PYTHON_INSTALL_DIR umask=$(umask)" >>"$FAKE_LOG"
[ "$1 $2 $3" = "python install --no-bin" ] || exit 2
d="$UV_PYTHON_INSTALL_DIR/cpython-$4-linux-aarch64-gnu/bin"
mkdir -p "$d" && printf '#!/bin/sh\n' >"$d/python3.12" && chmod +x "$d/python3.12"
S
chmod +x "$TC"/bin/*
toolchain() { # toolchain <dry 0|1> <step...>: run the steps against $TC
  local dry="$1"; shift
  local steps="$*"
  # shellcheck disable=SC1091,SC2034 # as in srvrun
  ( set --; PATH="$TC/bin:$RB:$PATH"; . "$D/bootstrap.sh"; DRY="$dry"; ARCH=arm64; VERSIONS="$TC/versions"
    UV="$TC/bin/uv"; PYTHON_DIR="$TC/opt"; PYTHON_LINK="$TC/python3.12"
    for s in $steps; do "$s"; done )
}
# changes: the logged calls that change something.
changes() { grep -E '^(apt-get|uv) |^psql (ALTER|CREATE|DROP)|^systemctl ' "$FAKE_LOG" || true; }
pg_snapshot() { cat "$FAKE_STATE"/pg-* "$TC/versions/postgresql" 2>/dev/null; ls "$FAKE_STATE" "$TC/versions" 2>/dev/null || true; }
# pg_case <own 0|1> <up 0|1> <listen> <role> <dbs>: a server that exists.
pg_case() {
  rm -rf "$FAKE_STATE"/pg-* "$TC/versions"
  echo "postgresql install ok installed" >"$FAKE_STATE/pg-pkgs"
  [ "$1" = 0 ] || { mkdir -p "$TC/versions"; printf bootstrap >"$TC/versions/postgresql"; }
  [ "$2" = 0 ] || touch "$FAKE_STATE/pg-up"
  echo "$3" >"$FAKE_STATE/pg-listen"
  [ -z "$4" ] || echo "$4" >"$FAKE_STATE/pg-role"
  [ -z "$5" ] || echo "$5" >"$FAKE_STATE/pg-dbs"
}
# pg_run <label> <expected changes> <output fragment>: a dry run changes nothing and announces
# every change; the real run makes exactly the expected ones.
pg_run() {
  local before line
  before="$(pg_snapshot)"; : >"$FAKE_LOG"
  toolchain 1 install_postgresql >"$T/o" 2>&1 || fail "$1 dry run: $(cat "$T/o")"
  [ -z "$(changes)" ] && [ "$(pg_snapshot)" = "$before" ] || fail "$1: dry run changed something: $(cat "$FAKE_LOG")"
  has "$(cat "$T/o")" "$3" "$1 dry run"
  while IFS= read -r line; do
    case "$line" in
      "psql "*) has "$(cat "$T/o")" "would: psql: ${line#psql }" "$1 dry run announces" ;;
      "systemctl "*) has "$(cat "$T/o")" "would: $line" "$1 dry run announces" ;;
      "apt-get "*) has "$(cat "$T/o")" "would: env DEBIAN_FRONTEND=noninteractive $line" "$1 dry run announces" ;;
    esac
  done <<<"$2"
  : >"$FAKE_LOG"
  toolchain 0 install_postgresql >"$T/o" 2>&1 || fail "$1: $(cat "$T/o")"
  [ "$(changes)" = "$2" ] || fail "$1: changes were: $(changes)"
  has "$(cat "$T/o")$(changes)" "$3" "$1"
}
ATTRS='"baton-agent" LOGIN CREATEDB NOSUPERUSER NOCREATEROLE NOREPLICATION NOBYPASSRLS'
OK='t|t|f|f|f|f'
# No server at all: installed, marked as ours, role created; the next run changes nothing.
rm -rf "$FAKE_STATE"/pg-* "$TC/versions"
pg_run "fresh install" "apt-get install -y -qq --no-install-recommends postgresql
psql CREATE ROLE $ATTRS" "CREATE ROLE"
[ -f "$TC/versions/postgresql" ] || fail "no marker after install"
pg_run "second run" "" "ok: PostgreSQL role baton-agent"
# Our own server, drifted (reachable from outside, role changed, other databases): fixed.
pg_case 1 1 '*' 't|f|t|f|f|f' shop
pg_run "own drifted" "psql ALTER SYSTEM SET listen_addresses = 'localhost'
systemctl restart postgresql
psql ALTER ROLE $ATTRS" "listen_addresses is '*'"
pg_case 1 0 localhost "$OK" ""
pg_run "own stopped" "systemctl enable postgresql
systemctl restart postgresql" "systemctl restart postgresql"
# A server that was there before: never started, enabled, reconfigured or restarted.
pg_case 0 1 '*' "" ""
pg_run "foreign on *" "" "it listens beyond loopback (listen_addresses '*')"
pg_case 0 0 localhost "" ""
pg_run "foreign stopped" "" "it does not answer"
pg_case 0 1 localhost "" shop
pg_run "foreign with databases, no role" "" "BATON_PG_ROLE_ON_SHARED=1"
pg_case 0 1 localhost 't|t|f|f|t|f' shop
pg_run "foreign with databases, role differs" "" "BATON_PG_ROLE_ON_SHARED=1"
pg_case 0 1 localhost "$OK" shop
pg_run "foreign, role as wanted" "" "ok: PostgreSQL role baton-agent"
pg_case 0 1 localhost "" ""
pg_run "foreign, empty" "psql CREATE ROLE $ATTRS" "CREATE ROLE"
[ ! -e "$TC/versions/postgresql" ] || fail "a foreign server was marked as ours"
pg_case 0 1 localhost 't|t|f|f|f|t' ""
pg_run "foreign, empty, role differs" "psql ALTER ROLE $ATTRS" "ALTER ROLE"
pg_case 0 1 localhost "" shop
export BATON_PG_ROLE_ON_SHARED=1
pg_run "foreign with databases, opted in" "psql CREATE ROLE $ATTRS" "CREATE ROLE"
unset BATON_PG_ROLE_ON_SHARED
# Without the meta package: a versioned package, or only a cluster, is a server too.
pg_case 0 1 localhost "$OK" ""; echo "postgresql-16 hold ok installed" >"$FAKE_STATE/pg-pkgs"
pg_run "versioned package only" "" "ok: PostgreSQL role baton-agent"
pg_case 0 0 localhost "" ""; rm -f "$FAKE_STATE/pg-pkgs"; echo "16 main 5432 down postgres /var/lib/postgresql/16/main" >"$FAKE_STATE/pg-clusters"
pg_run "cluster only" "" "it does not answer"
# A removed package (config files left) and client packages are no server.
pg_case 0 0 localhost "" ""
printf '%s\n' "postgresql-16 deinstall ok config-files" "postgresql-client-16 install ok installed" >"$FAKE_STATE/pg-pkgs"
pg_run "no server package" "apt-get install -y -qq --no-install-recommends postgresql
psql CREATE ROLE $ATTRS" "CREATE ROLE"
rm -rf "$FAKE_STATE"/pg-* "$TC/versions"

# Python: fresh install, second run, and what was made by hand.
PYT="$TC/opt/cpython-3.12.16-linux-aarch64-gnu/bin/python3.12"
link_id() { perl -e 'my @s = lstat $ARGV[0] or die; print "$s[1] ", readlink($ARGV[0])' "$TC/python3.12"; }
: >"$FAKE_LOG"
toolchain 1 install_python >"$T/o" 2>&1 || fail "python dry run: $(cat "$T/o")"
if [ -n "$(changes)" ] || [ -e "$TC/opt" ] || [ -L "$TC/python3.12" ]; then fail "python dry run changed something"; fi
( umask 077; toolchain 0 install_python ) >"$T/o" 2>&1 || fail "python install: $(cat "$T/o")"
has "$(cat "$FAKE_LOG")" "uv python install --no-bin 3.12.16 dir=$TC/opt umask=0022" "python install"
[ "$(readlink "$TC/python3.12")" = "$PYT" ] || fail "no python link"
ln -s "cpython-3.12.16-linux-aarch64-gnu" "$TC/opt/cpython-3.12-linux-aarch64-gnu"
for by_hand in "$PYT" "$TC/opt/cpython-3.12-linux-aarch64-gnu/bin/python3.12"; do
  ln -sfn "$by_hand" "$TC/python3.12"; before_link="$(link_id)"
  for dry in 1 0; do
    : >"$FAKE_LOG"
    toolchain "$dry" install_python >"$T/o" 2>&1 || fail "python by hand: $(cat "$T/o")"
    [ -z "$(changes)" ] && [ "$(link_id)" = "$before_link" ] || fail "python made by hand was touched ($by_hand, dry=$dry)"
    hasnt "$(cat "$T/o")" "would:" "python by hand"
  done
done
# A python3.12 that is not our link (a file, a link elsewhere) is kept, with a warning.
for kind in file link; do
  rm -f "$TC/python3.12"
  if [ "$kind" = file ]; then echo foreign >"$TC/python3.12"; else ln -s /nonexistent/python3.12 "$TC/python3.12"; fi
  toolchain 0 install_python >"$T/o" 2>&1 || fail "foreign $kind: $(cat "$T/o")"
  has "$(cat "$T/o")" "warning: $TC/python3.12 exists and is not a link into $TC/opt; left alone" "foreign $kind"
  if [ "$kind" = file ]; then if [ -L "$TC/python3.12" ] || [ "$(cat "$TC/python3.12")" != foreign ]; then fail "foreign file replaced"; fi
  else [ "$(readlink "$TC/python3.12")" = /nonexistent/python3.12 ] || fail "foreign link replaced"; fi
done

echo "== deploy --dry-run"
: >"$FAKE_LOG"
OUT="$(BATON_DEPLOY_USER=root "$D/deploy.sh" --dry-run baton-vm)"
for want in \
  "would: make -C $REPO ui" \
  "would: env CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -C $REPO -trimpath" \
  "would: scp -q -o BatchMode=yes /tmp/baton-deploy.XXXXXX/baton root@baton-vm:/usr/local/lib/baton/baton.new" \
  "ln -f baton baton.prev" "mv -f baton.new baton" \
  "would: ssh -o BatchMode=yes root@baton-vm 'systemctl reset-failed baton baton-runner >/dev/null 2>&1 || true; { ! systemctl cat baton-runner.service >/dev/null 2>&1 || { systemctl enable --now baton-runner.socket && systemctl enable baton-runner.service && systemctl restart baton-runner; }; } && systemctl restart baton'" \
  "http://127.0.0.1:7420/healthz" "runuser -u baton -- sh -c" "VACUUM INTO" "state.sqlite.pre-deploy-"; do
  has "$OUT" "$want" "deploy dry-run"
done
if [ "$(grep -c '^would: scp' <<<"$OUT")" != 1 ]; then fail "dry run should print exactly one scp"; fi
[ ! -s "$FAKE_LOG" ] || [ "$(grep -vc '^ssh .*uname -m' "$FAKE_LOG")" = 0 ] || fail "dry run executed something besides the arch probe: $(cat "$FAKE_LOG")"
OUT="$(BATON_DEPLOY_USER=ubuntu "$D/deploy.sh" --dry-run vm.example.com)"
has "$OUT" "would: scp -q -o BatchMode=yes /tmp/baton-deploy.XXXXXX/baton ubuntu@vm.example.com:baton.upload" "non-root upload to home"
hasnt "$OUT" "ubuntu@vm.example.com:/usr/local/lib/baton" "non-root upload to home"
has "$OUT" "sudo -n install -m 0644 -o root -g root baton.upload /usr/local/lib/baton/baton.new" "non-root sudo install"
for want in "baton.new version" "VACUUM INTO" "ln -f baton baton.prev" "credentials-dropin.sh" "systemctl restart baton"; do
  line="$(grep -F -- "$want" <<<"$OUT" | head -1)"
  has "$line" "sudo -n" "non-root: '$want' needs sudo -n"
done
hasnt "$OUT" "vm.example.com 'systemctl" "non-root: bare systemctl"
OUT_ROOT="$(BATON_DEPLOY_USER=root "$D/deploy.sh" --dry-run vm.example.com)"
hasnt "$OUT_ROOT" "sudo" "root deploy must not use sudo"
hasnt "$OUT_ROOT" "baton.upload" "root deploy uploads directly"
OUT_DEF="$(env -u BATON_DEPLOY_USER "$D/deploy.sh" --dry-run vm.example.com)"
has "$OUT_DEF" "root@vm.example.com" "default user stays root"
hasnt "$OUT_DEF" "sudo" "default user stays root"
if "$D/deploy.sh" --dry-run 'bad host;rm' >/dev/null 2>&1; then fail "accepted a hostile host name"; fi
if "$D/deploy.sh" --dry-run >/dev/null 2>&1; then fail "accepted no host"; fi

echo "== deploy: success path"
export BATON_SKIP_UI=1 BATON_DRAIN_POLL=0
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health" "$FAKE_STATE/drain-calls"
FAKE_HEALTH=ok "$D/deploy.sh" baton-vm >"$T/o" 2>&1 || fail "deploy failed: $(cat "$T/o")"
LOG="$(cat "$FAKE_LOG")"
has "$LOG" "GOARCH=arm64" "deploy success"
has "$LOG" "CGO_ENABLED=0" "deploy success"
has "$LOG" "scp -q -o BatchMode=yes" "deploy success"
hasnt "$LOG" "baton.prev baton.new" "no rollback on success"
# before <a> <b>: the first log line with a comes before the first with b.
before() {
  local la lb
  la="$(grep -nF -- "$1" "$FAKE_LOG" | head -1 | cut -d: -f1)"; lb="$(grep -nF -- "$2" "$FAKE_LOG" | head -1 | cut -d: -f1)"
  { [ -n "$la" ] && [ -n "$lb" ] && [ "$la" -lt "$lb" ]; } || fail "order: '$1' should come before '$2' in: $(cat "$FAKE_LOG")"
}
# Order: build, scp, version check, DB copy, swap, restart, health.
for pair in "go build|scp" "scp|baton.new version" "baton.new version|VACUUM INTO" "VACUUM INTO|ln -f baton baton.prev" \
  "ln -f baton baton.prev|systemctl restart baton" "systemctl restart baton|healthz"; do
  before "${pair%%|*}" "${pair#*|}"
done
has "$LOG" "seq 1 30" "health polls for 30 s"
has "$LOG" "runuser -u baton -- sh -c" "DB copy runs as user baton"
hasnt "$LOG" "systemctl stop baton" "no DB restore on success"
# A runner a rollback disabled comes back, also after a reboot: the deploy enables its units
# before restarting it, and only after the new binary passed the feature check.
before "baton.new runner --check-features" "systemctl enable --now baton-runner.socket && systemctl enable baton-runner.service && systemctl restart baton-runner"
before "ln -f baton baton.prev" "systemctl enable --now baton-runner.socket"
# A crash loop that hit the start limit would refuse the restart: reset it first, in the same command.
has "$LOG" "systemctl reset-failed baton baton-runner" "deploy resets a start-limit failure before restarting"
hasnt "$LOG" "failed-deploy" "no DB restore on success"
# The 5-minute health check starts only after the new binary answered /healthz, and only when its unit is installed.
has "$LOG" "systemctl cat baton-health.timer" "deploy checks for the health timer"
has "$LOG" "systemctl enable --now baton-health.timer" "deploy enables the health timer"
before "healthz" "systemctl enable --now baton-health.timer"
# The runner must be running with its controllers: checked after /healthz, reported loudly, never a rollback.
has "$LOG" "systemctl show -p ControlGroup --value baton-runner" "deploy checks the runner after /healthz"
before "healthz" "systemctl show -p ControlGroup"
hasnt "$(cat "$T/o")" "WARNING" "a ready runner gives no warning"

echo "== deploy: drain (T-56)"
# On, then wait for running=0 (polled), all before the database copy and the swap; off after /healthz.
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health" "$FAKE_STATE/drain-calls"
FAKE_RUNNING="2 1 0" "$D/deploy.sh" baton-vm >"$T/o" 2>&1 || fail "deploy with runs to wait for failed: $(cat "$T/o")"
LOG="$(cat "$FAKE_LOG")"
[ "$(grep -c 'drain status' "$FAKE_LOG")" = 3 ] || fail "the drain should be polled until running=0 (3 looks): $LOG"
has "$(cat "$T/o")" "2 run(s) still running" "the wait says what it waits for"
has "$(cat "$T/o")" "drain is off: agent runs start again" "drain off reported"
has "$LOG" "HOME=/srv/baton /usr/local/lib/baton/baton.new drain on" "drain on with the new binary as user baton"
has "$LOG" "runuser -u baton -- sh -c" "drain commands run as user baton"
for pair in "baton.new version|drain on" "drain on|drain status" "drain status|VACUUM INTO" "VACUUM INTO|ln -f baton baton.prev" \
  "systemctl restart baton|healthz" "healthz|baton drain off"; do
  before "${pair%%|*}" "${pair#*|}"
done
has "$LOG" "HOME=/srv/baton /usr/local/lib/baton/baton drain off" "drain off with the installed binary"

# --force: the drain is still on, the wait is skipped, the deploy goes on, the drain ends.
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health" "$FAKE_STATE/drain-calls"
FAKE_RUNNING=5 "$D/deploy.sh" --force baton-vm >"$T/o" 2>&1 || fail "forced deploy failed: $(cat "$T/o")"
LOG="$(cat "$FAKE_LOG")"
has "$LOG" "drain on" "forced deploy still drains"
hasnt "$LOG" "drain status" "forced deploy does not wait"
has "$(cat "$T/o")" "not waiting for running runs (--force)" "forced deploy says so"
before "drain on" "ln -f baton baton.prev"
before "healthz" "baton drain off"

# Runs still going after the wait: nothing is swapped, the drain is turned off, the deploy fails.
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health" "$FAKE_STATE/drain-calls"
if FAKE_RUNNING=3 "$D/deploy.sh" --drain-wait 0 baton-vm >"$T/o" 2>&1; then fail "deploy went on with runs still running"; fi
LOG="$(cat "$FAKE_LOG")"
has "$(cat "$T/o")" "runs are still running after 0 min; nothing was swapped" "timeout message"
hasnt "$LOG" "ln -f baton baton.prev" "nothing is swapped when runs are still running"
hasnt "$LOG" "VACUUM INTO" "no database copy when the deploy stops"
hasnt "$LOG" "systemctl restart baton" "no restart when the deploy stops"
has "$LOG" "baton drain off" "the drain is turned off when the deploy stops before the swap"
has "$LOG" "rm -f /usr/local/lib/baton/baton.new" "the uploaded binary is removed"

# The drain cannot be turned on: stop (nothing changed), unless --force.
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health" "$FAKE_STATE/drain-calls"
if FAKE_DRAIN_ON=fail "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "deploy went on without a drain"; fi
has "$(cat "$T/o")" "could not turn the drain on" "drain on failure message"
hasnt "$(cat "$FAKE_LOG")" "ln -f baton baton.prev" "nothing is swapped without a drain"
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health" "$FAKE_STATE/drain-calls"
FAKE_DRAIN_ON=fail "$D/deploy.sh" --force baton-vm >"$T/o" 2>&1 || fail "forced deploy without a drain failed: $(cat "$T/o")"
has "$(cat "$T/o")" "going on because of --force" "forced deploy warns about the drain"

# The first deploy has no database yet: nothing to drain (baton drain would fail on the missing table),
# so the deploy goes on without it, with and without --force, and no drain-off is attempted.
for fl in "" "--force"; do
  : >"$FAKE_LOG"; rm -f "$FAKE_STATE/health" "$FAKE_STATE/drain-calls"
  # shellcheck disable=SC2086
  FAKE_NO_DB=1 FAKE_DRAIN_ON=fail FAKE_DRAIN_OFF=fail FAKE_DRAIN_SQL=fail "$D/deploy.sh" $fl baton-vm >"$T/o" 2>&1 || fail "first deploy ($fl) without a database failed: $(cat "$T/o")"
  has "$(cat "$T/o")" "no database yet, nothing to drain" "first deploy ($fl) says why it does not drain"
  hasnt "$(cat "$T/o")" "WARNING" "first deploy ($fl) gives no warning"
  LOG="$(cat "$FAKE_LOG")"
  hasnt "$LOG" "drain on" "first deploy ($fl) does not turn the drain on"
  hasnt "$LOG" "drain status" "first deploy ($fl) does not wait"
  hasnt "$LOG" "drain off" "first deploy ($fl) does not turn the drain off"
  hasnt "$LOG" "UPDATE settings" "first deploy ($fl) does not touch the settings table"
  has "$LOG" "ln -f baton baton.prev" "first deploy ($fl) swaps the binary"
  has "$LOG" "systemctl restart baton" "first deploy ($fl) restarts"
done
# A probe that cannot run (ssh or sudo trouble) is not "no database": stop, nothing swapped.
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health" "$FAKE_STATE/drain-calls"
if FAKE_DB_PROBE=fail "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "deploy went on although the database could not be looked for"; fi
has "$(cat "$T/o")" "could not look for the database" "database probe failure message"
hasnt "$(cat "$FAKE_LOG")" "ln -f baton baton.prev" "nothing is swapped when the database probe fails"

# Rollback: the drain is turned off after the previous version serves again; an old binary without the
# command gets the setting changed in the database.
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health" "$FAKE_STATE/drain-calls"
if FAKE_HEALTH=fail-first "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "deploy should exit non-zero after a rollback"; fi
before "ln -f baton.prev baton.new && mv -f baton.new baton" "baton drain off"
has "$(cat "$T/o")" "drain is off: agent runs start again" "drain off after a rollback"
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health" "$FAKE_STATE/drain-calls"
if FAKE_HEALTH=fail-first FAKE_DRAIN_OFF=fail "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "deploy should exit non-zero after a rollback"; fi
has "$(cat "$FAKE_LOG")" "UPDATE settings SET value" "an old binary's drain is turned off in the database"
has "$(cat "$T/o")" "drain is off: agent runs start again" "drain off through the database"
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health" "$FAKE_STATE/drain-calls"
FAKE_DRAIN_OFF=fail FAKE_DRAIN_SQL=fail "$D/deploy.sh" baton-vm >"$T/o" 2>&1 || fail "a drain that cannot be turned off must not fail the deploy"
has "$(cat "$T/o")" "WARNING: could not turn the drain off" "a stuck drain is reported loudly"

# Flags, and the dry run shows the whole drain plan.
OUT="$("$D/deploy.sh" --dry-run --drain-wait 3 baton-vm)"
has "$OUT" "baton.new drain on" "dry run: drain on"
has "$OUT" "would: wait up to 3 min for running=0" "dry run: the wait"
has "$OUT" "baton drain off" "dry run: drain off"
OUT="$("$D/deploy.sh" --dry-run --force baton-vm)"
has "$OUT" "would: not wait for running runs (--force)" "dry run: force"
for bad in "--drain-wait" "--drain-wait abc" "--drain-wait -1" "--drain-wait 1.5"; do
  # shellcheck disable=SC2086 # the flag and its value are separate words on purpose
  if "$D/deploy.sh" --dry-run $bad baton-vm >/dev/null 2>&1; then fail "accepted '$bad'"; fi
done
if BATON_DRAIN_POLL=x "$D/deploy.sh" --dry-run baton-vm >/dev/null 2>&1; then fail "accepted a bad BATON_DRAIN_POLL"; fi

echo "== deploy: a runner that is down is a loud warning, not a rollback"
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health"
FAKE_RUNNER_READY=down "$D/deploy.sh" vmhost >"$T/o" 2>&1 || fail "a down runner must not fail or roll back the deploy"
has "$(cat "$T/o")" "WARNING: baton-runner is not running" "deploy warns about a runner that is down"
hasnt "$(cat "$FAKE_LOG")" "baton.prev baton" "no rollback for a down runner"

echo "== deploy: non-root user runs every root command through sudo -n"
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health"
BATON_DEPLOY_USER=ubuntu FAKE_HEALTH=fail-first "$D/deploy.sh" vm.example.com >"$T/o" 2>&1 && fail "deploy should exit non-zero after a rollback"
LOG="$(cat "$FAKE_LOG")"
has "$LOG" "scp -q -o BatchMode=yes" "non-root deploy"
has "$LOG" "ubuntu@vm.example.com:baton.upload" "non-root deploy uploads to home"
# Every ssh call except the arch probe, the prev probe and the health poll is a sudo -n call.
while IFS= read -r l; do
  case "$l" in *"uname -m"*|*"baton.prev ]"*|*healthz*) continue ;; esac
  has "$l" "sudo -n" "non-root ssh without sudo: $l"
done < <(grep '^ssh ' "$FAKE_LOG")
has "$LOG" "ln -f baton.prev baton.new" "non-root rollback"
hasnt "$LOG" "baton-health.timer" "a deploy that rolled back never enables the health timer"
[ "$(grep -c 'sudo -n sh -c .*systemctl restart baton-runner; }; } && systemctl restart baton' "$FAKE_LOG")" = 2 ] || fail "non-root: both restarts should use sudo -n"

echo "== deploy: rollback when /healthz does not answer"
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health"
if FAKE_HEALTH=fail-first "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "deploy should exit non-zero after a rollback"; fi
has "$(cat "$T/o")" "rolling back" "rollback message"
has "$(cat "$T/o")" "rolled back to baton.prev" "rollback result"
LOG="$(cat "$FAKE_LOG")"
has "$LOG" "ln -f baton.prev baton.new && mv -f baton.new baton" "rollback swap"
[ "$(grep -c 'systemctl restart baton' "$FAKE_LOG")" = 2 ] || fail "service should restart twice (deploy and rollback)"
[ "$(grep -c healthz "$FAKE_LOG")" = 2 ] || fail "health should be checked after the deploy and after the rollback"

# The new binary ran, so the pre-deploy DB copy is put back while baton is stopped.
for pair in "VACUUM INTO|ln -f baton baton.prev" "systemctl restart baton|systemctl stop baton" \
  "systemctl stop baton|state.sqlite.failed-deploy-" "state.sqlite.failed-deploy-|ln -f baton.prev baton.new"; do
  before "${pair%%|*}" "${pair#*|}"
done
DBR="$(grep -F 'state.sqlite.failed-deploy-' "$FAKE_LOG")"
has "$DBR" "runuser -u baton -- sh -c" "DB restore runs as user baton"
has "$DBR" "cp state.sqlite.pre-deploy-" "DB restore copies the pre-deploy DB back"
has "$DBR" "-wal -shm" "DB restore moves the WAL files with the DB"

echo "== deploy: a failure after the swap rolls back (trap)"
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health"
if FAKE_DROPIN=fail "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "deploy should fail when the drop-in step fails"; fi
LOG="$(cat "$FAKE_LOG")"
has "$(cat "$T/o")" "rolling back" "dropin failure"
has "$(cat "$T/o")" "rolled back to baton.prev" "dropin failure"
before "ln -f baton baton.prev" "ln -f baton.prev baton.new"
[ "$(grep -c 'systemctl restart baton' "$FAKE_LOG")" = 1 ] || fail "dropin failure: only the rollback restart expected"
hasnt "$LOG" "systemctl stop baton" "dropin failure: the new binary never ran, the DB stays"
hasnt "$LOG" "failed-deploy" "dropin failure: the new binary never ran, the DB stays"

echo "== deploy: a failed DB copy stops before the swap"
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health"
if FAKE_VACUUM=fail "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "deploy should fail when the DB copy fails"; fi
has "$(cat "$T/o")" "nothing was swapped" "vacuum failure"
hasnt "$(cat "$FAKE_LOG")" "ln -f baton baton.prev" "vacuum failure: no swap"
hasnt "$(cat "$FAKE_LOG")" "systemctl restart" "vacuum failure: no restart"
has "$(cat "$FAKE_LOG")" "rm -f /usr/local/lib/baton/baton.new" "vacuum failure removes baton.new"

echo "== deploy: first deploy has nothing to roll back to"
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health"
if FAKE_HEALTH=fail FAKE_HAS_PREV=0 "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "first failed deploy should exit non-zero"; fi
has "$(cat "$T/o")" "no baton.prev to roll back to" "first deploy"
[ "$(grep -c 'systemctl restart baton' "$FAKE_LOG")" = 1 ] || fail "no rollback restart expected"

echo "== deploy: a rollback never starts a baton.prev without the runner's features"
# old: from before the three-user runner; legacy: three-user, before --check-features;
# garbage: the probe answered nothing usable (counts as old).
for state in old legacy garbage; do
  : >"$FAKE_LOG"; rm -f "$FAKE_STATE/health"
  if FAKE_HEALTH=fail-first FAKE_PREV_RUNNER="$state" "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "$state: deploy should exit non-zero after a rollback"; fi
  OUT="$(cat "$T/o")"; LOG="$(cat "$FAKE_LOG")"
  has "$LOG" "systemctl disable --now baton-runner.socket baton-runner.service" "$state: runner disabled"
  # The runner is stopped before baton.prev is put in place, and never restarted after.
  before "systemctl disable --now baton-runner.socket" "ln -f baton.prev baton.new"
  [ "$(grep -c 'systemctl restart baton-runner' "$FAKE_LOG")" = 1 ] || fail "$state: the runner must be restarted only by the deploy"
  [ "$(grep -c 'systemctl enable --now baton-runner.socket' "$FAKE_LOG")" = 1 ] || fail "$state: the runner must be enabled only by the deploy, never after the rollback"
  before "systemctl enable --now baton-runner.socket" "systemctl disable --now baton-runner.socket"
  [ "$(grep -c 'systemctl restart baton' "$FAKE_LOG")" = 2 ] || fail "$state: baton should restart twice (deploy and rollback)"
  has "$OUT" "baton-runner.socket and baton-runner are stopped and disabled" "$state: message"
  has "$OUT" "rolled back to baton.prev" "$state: baton serves again"
  has "$OUT" "systemctl daemon-reload && systemctl enable --now baton-runner.socket baton-runner" "$state: manual steps"
  has "$OUT" "Remove /etc/systemd/system/baton-runner.service.d/rollback.conf" "$state: manual steps"
  if [ "$state" = legacy ]; then
    has "$OUT" "printf '[Service]\nExecStartPre=\n'" "legacy: only the feature check is lifted"
    hasnt "$OUT" "User=baton-agent" "legacy: no old-runner drop-in"
  else
    has "$OUT" "predates the three-user runner" "$state: why"
    has "$OUT" "User=baton-agent\nGroup=baton-agent\nCapabilityBoundingSet=\nAmbientCapabilities=\nStateDirectory=\nExecStartPre=" "$state: old-runner drop-in"
    has "$OUT" "chown -R baton-agent:baton-agent /srv/agent" "$state: old-runner home"
  fi
done
# A failed disable is reported; baton still gets baton.prev back.
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health"
if FAKE_HEALTH=fail-first FAKE_PREV_RUNNER=old FAKE_DISABLE=fail "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "deploy should exit non-zero"; fi
has "$(cat "$T/o")" "could not stop baton-runner" "disable failure reported"
has "$(cat "$FAKE_LOG")" "ln -f baton.prev baton.new" "disable failure: baton.prev still back"
# A baton.prev with the features, or a VM without the runner unit: the usual restart.
for state in ok no-runner; do
  : >"$FAKE_LOG"; rm -f "$FAKE_STATE/health"
  if FAKE_HEALTH=fail-first FAKE_PREV_RUNNER="$state" "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "$state: deploy should exit non-zero"; fi
  hasnt "$(cat "$FAKE_LOG")" "systemctl disable" "$state: runner not disabled"
  [ "$(grep -c 'systemctl restart baton-runner' "$FAKE_LOG")" = 2 ] || fail "$state: deploy and rollback restart the runner"
  hasnt "$(cat "$T/o")" "rollback.conf" "$state: no manual steps"
done

echo "== deploy: a new binary without the runner's features is not swapped in"
: >"$FAKE_LOG"; rm -f "$FAKE_STATE/health"
if FAKE_NEW_FEATURES=fail "$D/deploy.sh" baton-vm >"$T/o" 2>&1; then fail "deploy should fail when baton.new lacks the runner's features"; fi
has "$(cat "$T/o")" "fails 'baton runner --check-features'; nothing was swapped" "new binary check"
has "$(cat "$FAKE_LOG")" "systemctl cat baton-runner.service >/dev/null 2>&1 || /usr/local/lib/baton/baton.new runner --check-features" "new binary checked only with the runner unit"
hasnt "$(cat "$FAKE_LOG")" "ln -f baton baton.prev" "new binary check: no swap"
has "$(cat "$FAKE_LOG")" "rm -f /usr/local/lib/baton/baton.new" "new binary check removes baton.new"

echo "== credentials-dropin (removes the old LoadCredential drop-ins, writes none)"
UD="$T/units"
for u in baton.service baton-backup.service; do
  mkdir -p "$UD/$u.d"; printf '[Service]\nLoadCredential=claude:/etc/baton/credentials/claude\n' >"$UD/$u.d/credentials.conf"
done
printf '[Service]\nEnvironment=KEEP=1\n' >"$UD/baton.service.d/other.conf"
OUT="$(BATON_UNIT_DIR="$UD" "$D/credentials-dropin.sh" --dry-run)"
has "$OUT" "would: remove $UD/baton.service.d/credentials.conf" "dropin dry-run"
[ -f "$UD/baton.service.d/credentials.conf" ] || fail "dropin dry-run removed files"
OUT="$(BATON_UNIT_DIR="$UD" "$D/credentials-dropin.sh" 2>&1)"
for u in baton.service baton-backup.service; do
  [ ! -e "$UD/$u.d/credentials.conf" ] || fail "old drop-in of $u not removed"
  has "$OUT" "removed $UD/$u.d/credentials.conf" "dropin removal of $u"
done
[ -f "$UD/baton.service.d/other.conf" ] || fail "dropin removed another drop-in"
[ ! -e "$UD/baton-backup.service.d" ] || fail "empty drop-in dir of baton-backup.service left"
OUT="$(BATON_UNIT_DIR="$UD" "$D/credentials-dropin.sh")"
has "$OUT" "has no credentials drop-in" "dropin idempotent"
if grep -qE '^[^#]*printf.*LoadCredential' "$D/credentials-dropin.sh"; then fail "credentials-dropin.sh still writes LoadCredential"; fi

echo "== restore"
OUT="$("$D/restore.sh" --dry-run --identity "$T/id.txt" "$T/b.age")"
for want in "age -d -i $T/id.txt $T/b.age | tar -xf - -C /tmp/baton-restore" "would: systemctl stop baton" \
  "would: cp -a /etc/baton/credentials /etc/baton/credentials.pre-restore-" "would: chmod 0700 /etc/baton/credentials.pre-restore-" \
  "would: write /srv/baton/state.sqlite as user baton from /tmp/baton-restore.XXXXXX/state.sqlite" \
  "state.sqlite.pre-restore-" "would: /usr/local/lib/baton/credentials-dropin.sh" "would: systemctl start baton" "/etc/baton/credentials"; do
  has "$OUT" "$want" "restore dry-run"
done
hasnt "$OUT" "would: install -o baton -g baton -m 0600 /tmp/baton-restore.XXXXXX/state.sqlite /srv/baton/state.sqlite" "root writes the DB below /srv/baton"
hasnt "$OUT" "would: rm -f /srv/baton/state.sqlite-wal" "restore drops the WAL"
if "$D/restore.sh" --dry-run "$T/b.age" >/dev/null 2>&1; then fail "restore accepted a missing --identity"; fi
if command -v sqlite3 >/dev/null 2>&1 && command -v tar >/dev/null 2>&1; then
  P="$T/payload"; mkdir -p "$P/credentials" "$P/config" "$P/syncthing"
  sqlite3 "$P/state.sqlite" 'CREATE TABLE t(x); INSERT INTO t VALUES(1); CREATE TABLE goose_db_version(id);'
  printf 'secretvalue' >"$P/credentials/claude"
  printf 'role = "server"\n' >"$P/config/config.toml"
  printf 'cert-pem' >"$P/syncthing/cert.pem"; printf 'syncthing-key-value' >"$P/syncthing/key.pem"; printf '<configuration/>' >"$P/syncthing/config.xml"
  (cd "$P" && tar -cf "$T/b.age" state.sqlite credentials config syncthing)
  printf 'AGE-SECRET-KEY-fake\n' >"$T/id.txt"
  : >"$FAKE_LOG"
  OUT="$("$D/restore.sh" --identity "$T/id.txt" --scratch "$T/drill" "$T/b.age")"
  has "$OUT" "integrity_check: ok" "drill"
  has "$OUT" "  claude" "drill lists credentials"
  hasnt "$OUT" "secretvalue" "drill must not print credential values"
  has "$OUT" "config.toml: present" "drill reports config.toml"
  has "$OUT" "syncthing/key.pem: present" "drill reports the Syncthing identity"
  hasnt "$OUT" "syncthing-key-value" "drill must not print the Syncthing key"
  # The scheduled drill expects config.toml and the identity: a backup that has them passes, one without fails.
  "$D/restore.sh" --identity "$T/id.txt" --scratch "$T/drillx" --expect-extras "$T/b.age" >/dev/null || fail "drill --expect-extras refused a complete backup"
  OUT="$("$D/restore.sh" --identity "$T/id.txt" --scratch "$T/drilly" --extras "$T/extras" "$T/b.age")"
  [ "$(cat "$T/extras/syncthing/key.pem")" = syncthing-key-value ] && [ "$(cat "$T/extras/config/config.toml")" = 'role = "server"' ] || fail "--extras did not copy the files"
  m="$(stat -c %a "$T/extras/syncthing/key.pem" 2>/dev/null || stat -f %Lp "$T/extras/syncthing/key.pem")"; [ "$m" = 600 ] || fail "extras key mode $m, want 600"
  m="$(stat -c %a "$T/extras" 2>/dev/null || stat -f %Lp "$T/extras")"; [ "$m" = 700 ] || fail "extras dir mode $m, want 700"
  hasnt "$OUT" "syncthing-key-value" "extras must not print the key"
  [ "$(sqlite3 "$T/drill/state.sqlite" 'SELECT x FROM t')" = 1 ] || fail "drill DB content"
  m="$(stat -c %a "$T/drill" 2>/dev/null || stat -f %Lp "$T/drill")"; [ "$m" = 700 ] || fail "scratch dir mode $m, want 700"
  has "$(cat "$FAKE_LOG")" "age -d -i $T/id.txt $T/b.age" "age gets the identity as a path"
  hasnt "$(cat "$FAKE_LOG")" "AGE-SECRET-KEY" "identity content never in argv"
  # An old backup without config and identity passes a plain drill and fails --expect-extras.
  mkdir -p "$T/payload0/credentials"; cp "$P/state.sqlite" "$T/payload0/"; printf x >"$T/payload0/credentials/claude"
  (cd "$T/payload0" && tar -cf "$T/old.age" state.sqlite credentials)
  "$D/restore.sh" --identity "$T/id.txt" --scratch "$T/drillo" "$T/old.age" >/dev/null || fail "plain drill refused an old backup"
  if "$D/restore.sh" --identity "$T/id.txt" --scratch "$T/drillo2" --expect-extras "$T/old.age" >/dev/null 2>&1; then fail "--expect-extras accepted a backup without config and identity"; fi
  # A database without Baton's migration table is not a backup.
  mkdir -p "$T/payload1/credentials"; sqlite3 "$T/payload1/state.sqlite" 'CREATE TABLE t(x);'; printf x >"$T/payload1/credentials/claude"
  (cd "$T/payload1" && tar -cf "$T/empty.age" state.sqlite credentials)
  if "$D/restore.sh" --identity "$T/id.txt" --scratch "$T/drill1" "$T/empty.age" >/dev/null 2>&1; then fail "drill accepted a database without the migration table"; fi
  # A credential with an odd name in the archive is refused.
  mkdir -p "$T/payload2/credentials"; cp "$P/state.sqlite" "$T/payload2/"; printf x >"$T/payload2/credentials/Evil_Name"
  (cd "$T/payload2" && tar -cf "$T/evil.age" state.sqlite credentials)
  if "$D/restore.sh" --identity "$T/id.txt" --scratch "$T/drill2" "$T/evil.age" >/dev/null 2>&1; then fail "restore accepted an invalid credential name"; fi
  # A corrupt database is refused.
  mkdir -p "$T/payload3"; head -c 4096 /dev/urandom >"$T/payload3/state.sqlite"
  (cd "$T/payload3" && tar -cf "$T/bad.age" state.sqlite)
  if "$D/restore.sh" --identity "$T/id.txt" --scratch "$T/drill3" "$T/bad.age" >/dev/null 2>&1; then fail "restore accepted a corrupt database"; fi

  echo "== restore: real run, through the root fakes"
  RS="$T/rsrv"; RC="$T/retc/credentials"; RL="$T/rlib"
  mkdir -p "$RL"
  cat >"$RL/credentials-dropin.sh" <<'S'
#!/bin/sh
echo "dropin" >>"$FAKE_LOG"
[ -z "${FAKE_DROPIN_FAIL:-}" ]
S
  # shellcheck disable=SC2016 # the $ belong in the generated script
  printf '#!/bin/sh\necho "curl $*" >>"$FAKE_LOG"\nexit "${FAKE_CURL_RC:-0}"\n' >"$RB/curl"
  chmod +x "$RL/credentials-dropin.sh" "$RB/curl"
  restore_world() {
    rm -rf "$RS" "$T/retc"; mkdir -p "$RS" "$RC"
    printf 'old-db' >"$RS/state.sqlite"; printf 'old-wal' >"$RS/state.sqlite-wal"; printf 'old-shm' >"$RS/state.sqlite-shm"
    printf 'oldvalue' >"$RC/claude"; printf 'keepme' >"$RC/telegram-token"
    : >"$FAKE_LOG"
  }
  rrestore() { PATH="$RB:$PATH" BATON_SRV="$RS" BATON_CRED_DIR="$RC" BATON_LIB="$RL" BATON_HEALTH_SECONDS=1 "$D/restore.sh" --identity "$T/id.txt" "$T/b.age"; }
  restore_world
  rrestore >"$T/o" 2>&1 || fail "restore failed: $(cat "$T/o")"
  [ "$(sqlite3 "$RS/state.sqlite" 'SELECT x FROM t')" = 1 ] || fail "restored DB content"
  [ ! -e "$RS/state.sqlite-wal" ] && [ ! -e "$RS/state.sqlite-shm" ] || fail "old WAL files left next to the restored DB"
  for suf in "" -wal -shm; do
    f=""; for x in "$RS"/state.sqlite.pre-restore-*[0-9]"$suf"; do [ -e "$x" ] && f="$x"; done
    [ -n "$f" ] || fail "no pre-restore copy for state.sqlite$suf: $(ls "$RS")"
    [ "$(cat "$f")" = "old${suf:-"-db"}" ] || fail "pre-restore copy $f has the wrong content"
  done
  [ "$(cat "$RC/claude")" = secretvalue ] || fail "credential not restored"
  [ "$(cat "$RC/telegram-token")" = keepme ] || fail "credential missing from the backup was dropped"
  CC=""; for x in "$RC".pre-restore-*; do [ -d "$x" ] && CC="$x"; done
  [ -n "$CC" ] && [ "$(cat "$CC/claude")" = oldvalue ] || fail "no credentials copy before the restore"
  m="$(stat -c %a "$CC" 2>/dev/null || stat -f %Lp "$CC")"; [ "$m" = 700 ] || fail "credentials copy mode $m, want 700"
  has "$(grep '^as=root chown' "$FAKE_LOG")" "root:root $CC" "credentials copy owned by root"
  [ -z "$(root_touched_below "$RS")" ] || fail "restore: root touched a path below the service tree: $(root_touched_below "$RS")"
  before "cp -a $RC" "systemctl stop baton"
  hasnt "$(cat "$T/o")" "secretvalue" "restore prints a credential"

  check_rolled_back() { # check_rolled_back <what>: the previous DB, WAL and credentials are back, baton started
    has "$(cat "$T/o")" "rolled back" "$1"
    [ "$(cat "$RS/state.sqlite")" = old-db ] && [ "$(cat "$RS/state.sqlite-wal")" = old-wal ] && [ "$(cat "$RS/state.sqlite-shm")" = old-shm ] \
      || fail "$1: previous DB not back: $(ls "$RS")"
    [ "$(cat "$RC/claude")" = oldvalue ] || fail "$1: previous credentials not back"
    ls "$RS"/state.sqlite.failed-restore-* >/dev/null 2>&1 || fail "$1: the restored DB should be kept as failed-restore"
    [ "$(sed -n '$p' <(grep '^systemctl ' "$FAKE_LOG"))" = "systemctl start baton" ] || fail "$1: baton not started last: $(grep '^systemctl ' "$FAKE_LOG")"
    [ -z "$(root_touched_below "$RS")" ] || fail "$1: root touched a path below the service tree"
  }
  restore_world
  if FAKE_DROPIN_FAIL=1 rrestore >"$T/o" 2>&1; then fail "restore should fail when the drop-in step fails"; fi
  check_rolled_back "dropin failure"
  restore_world
  if FAKE_CURL_RC=1 rrestore >"$T/o" 2>&1; then fail "restore should fail when /healthz does not answer"; fi
  check_rolled_back "health failure"
  # A failure before baton is stopped changes nothing.
  restore_world
  if PATH="$RB:$PATH" BATON_SRV="$RS" BATON_CRED_DIR="$RC" BATON_LIB="$RL" "$D/restore.sh" --identity "$T/id.txt" "$T/bad.age" >"$T/o" 2>&1; then fail "restore accepted a corrupt DB"; fi
  hasnt "$(cat "$FAKE_LOG")" "systemctl stop" "corrupt backup: baton must keep running"
  [ "$(cat "$RS/state.sqlite")" = old-db ] || fail "corrupt backup: DB touched"
else
  echo "skip: sqlite3 or tar missing, drill test not run"
fi

echo "== restore-drill (the weekly check of the newest backup)"
DR="$T/drill-world"; rm -rf "$DR"; mkdir -p "$DR/backups" "$DR/bin"
# A fake restore.sh: records its arguments, fails on demand, never prints the key.
cat >"$DR/bin/restore.sh" <<'S'
#!/bin/sh
echo "restore $*" >>"$FAKE_LOG"
[ -z "${FAKE_RESTORE_FAIL:-}" ]
S
chmod +x "$DR/bin/restore.sh"
# make_archive <name> <bytes>: a file that looks like age's output (header + recipient stanza) of that size.
make_archive() {
  { printf 'age-encryption.org/v1\n-> X25519 abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG\nstanzabody\n--- mac\n'; head -c "$2" /dev/zero; } >"$DR/backups/$1"
}
drill() { BATON_BACKUPS="$DR/backups" BATON_DRILL_IDENTITY="$DR/identity" BATON_RESTORE="$DR/bin/restore.sh" "$D/restore-drill.sh" 2>&1; }
dnow="$(date -u +%Y%m%d)"
: >"$FAKE_LOG"
if drill >"$T/o"; then fail "drill passed without any archive"; fi
has "$(cat "$T/o")" "no backup archive" "drill without archives"
make_archive "baton-$dnow-030000.age" 4000
OUT="$(drill)" || fail "drill failed on a good archive: $OUT"
has "$OUT" "restore drill passed" "drill without a key"
has "$OUT" "the decrypt step was skipped" "drill without a key says what it did not check"
[ -e "$DR/backups/.restore-drill-ok" ] || fail "a passing drill leaves no stamp"
hasnt "$(cat "$FAKE_LOG")" "restore " "no key: restore.sh must not run"
# A drill key: restore.sh is run on the newest archive, by path, with --scratch and --expect-extras; the scratch dir goes away.
printf 'AGE-SECRET-KEY-fake\n' >"$DR/identity"
OUT="$(drill)" || fail "drill with a key failed: $OUT"
has "$(cat "$FAKE_LOG")" "restore --identity $DR/identity --scratch /tmp/baton-drill." "drill runs restore.sh --scratch with the key's path"
has "$(cat "$FAKE_LOG")" "--expect-extras $DR/backups/baton-$dnow-030000.age" "drill expects config and identity in the newest archive"
hasnt "$OUT$(cat "$FAKE_LOG")" "AGE-SECRET-KEY" "the key content is never printed or passed"
ls -d /tmp/baton-drill.* >/dev/null 2>&1 && fail "the drill left its scratch dir"
rm -f "$DR/backups/.restore-drill-ok"
if FAKE_RESTORE_FAIL=1 drill >"$T/o"; then fail "drill passed although restore.sh failed"; fi
[ ! -e "$DR/backups/.restore-drill-ok" ] || fail "a failing drill left a stamp"
ls -d /tmp/baton-drill.* >/dev/null 2>&1 && fail "the failed drill left its scratch dir"
rm -f "$DR/identity"
# Not an age file, too small, much smaller than the day before, too old.
printf 'not encrypted at all\n' >"$DR/backups/baton-$dnow-040000.age"; head -c 5000 /dev/zero >>"$DR/backups/baton-$dnow-040000.age"
if drill >"$T/o"; then fail "drill accepted a file that is not an age file"; fi
has "$(cat "$T/o")" "not an age file" "drill: not age"
make_archive "baton-$dnow-040000.age" 100
if drill >"$T/o"; then fail "drill accepted a tiny file"; fi
make_archive "baton-$dnow-040000.age" 1000
if drill >"$T/o"; then fail "drill accepted an archive less than half the size of the one before"; fi
has "$(cat "$T/o")" "less than half" "drill: shrunk"
rm "$DR/backups/baton-$dnow-040000.age"
touch -t 202001010000 "$DR/backups/baton-$dnow-030000.age"
if drill >"$T/o"; then fail "drill accepted an old archive"; fi
has "$(cat "$T/o")" "older than" "drill: old"
touch "$DR/backups/baton-$dnow-030000.age"
# The off-host copy: a remote with the week's branch at the same commit passes; missing, behind or too many branches fail.
if command -v git >/dev/null 2>&1; then
  export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
  G() { git -C "$DR/backups" -c user.name=t -c user.email=t@t "$@"; }
  git init -q --bare "$DR/remote.git"; git -C "$DR/backups" init -q -b main
  G remote add origin "$DR/remote.git"
  wk="$(date -u +%G-W%V)"
  G checkout -q --orphan "backups-$wk"; G add "baton-$dnow-030000.age"; G commit -q -m b
  if drill >"$T/o"; then fail "drill passed with the archive only on this host"; fi
  has "$(cat "$T/o")" "the remote has no branch backups-$wk" "drill: not pushed"
  G push -q origin "backups-$wk"
  OUT="$(drill)" || fail "drill failed with the archive on the remote: $OUT"
  has "$OUT" "off-host copy: ok" "drill: pushed"
  : >"$DR/backups/f"; G add f; G commit -q -m more
  if drill >"$T/o"; then fail "drill passed with the remote behind the local branch"; fi
  has "$(cat "$T/o")" "different commit" "drill: behind"
  G push -q origin "backups-$wk"
  for i in 1 2 3 4 5 6 7 8 9; do G push -q origin "HEAD:refs/heads/backups-2001-W0$i"; done
  # Nothing is deleted by default, so the number of weeks is not checked; with a limit set it is.
  OUT="$(drill)" || fail "drill failed with many weekly branches and no limit: $OUT"
  if BATON_DRILL_MAX_WEEKS=8 drill >"$T/o"; then fail "drill passed with too many weekly branches on the remote"; fi
  has "$(cat "$T/o")" "weekly backup branches" "drill: not pruned"
  unset GIT_CONFIG_NOSYSTEM GIT_CONFIG_GLOBAL
else
  echo "skip: git missing, the off-host part of the drill test did not run"
fi

echo "== backup-key (Vaultwarden through a fake bw)"
KB="$T/keybin"; mkdir -p "$KB"
# Fake bw: items are JSON files in $FAKE_BW; encode is base64. Logs each call and whether it got a session.
cat >"$KB/bw" <<'S'
#!/usr/bin/env bash
set -euo pipefail
V="$FAKE_BW"
echo "bw $1 session=${BW_SESSION:+yes}" >>"$FAKE_LOG"
HAD="${BW_SESSION:+yes}"; unset BW_SESSION # the fake's own jq calls are not the script's
case "$1" in
  status) [ "$HAD" = yes ] && echo '{"status":"unlocked"}' || echo '{"status":"locked"}' ;;
  unlock) [ "$(cat)" = "${FAKE_TTY_OK:-}" ] && [ -n "${FAKE_TTY_OK:-}" ] && echo SESS || exit 1 ;;
  config) echo https://vault.example ;;
  sync|lock) ;;
  encode) base64 ;;
  list) [ "${FAKE_LIST_FAIL:-}" != 1 ] || exit 1; jq -s '.' "$V"/*.json 2>/dev/null || echo '[]' ;;
  get)
    case "$2" in
      template) echo '{"type":1,"name":"","notes":null,"organizationId":null,"login":{"username":null},"fields":[]}' ;;
      item) cat "$V/$3.json" ;;
    esac ;;
  create) id="id$RANDOM$RANDOM"; base64 -d | jq --arg id "$id" '.id=$id' >"$V/$id.json" ;;
  # Write aside, then rename: the caller pipes "get item" of the same file into edit.
  edit) base64 -d | jq --arg id "$3" '.id=$id' >"$V/.$3.tmp" && mv "$V/.$3.tmp" "$V/$3.json" ;;
  *) exit 9 ;;
esac
S
# Fake age-keygen -y: a "public key" derived from the key line.
cat >"$KB/age-keygen" <<'S'
#!/usr/bin/env bash
[ "$1" = -y ] || exit 9
echo "age-keygen session=${BW_SESSION:+yes}" >>"$FAKE_LOG"
line="$(grep '^AGE-SECRET-' "${2:-/dev/stdin}")" || exit 1
echo "age1$(printf '%s' "$line" | cksum | cut -d' ' -f1)"
S
# jq: the real one, logging whether it got the session.
REALJQ="$(command -v jq)"
# shellcheck disable=SC2016 # the $ belong in the generated script
printf '#!/usr/bin/env bash\necho "jq session=${BW_SESSION:+yes}" >>"$FAKE_LOG"\nexec %s "$@"\n' "$REALJQ" >"$KB/jq"
cat >"$KB/ssh" <<'S'
#!/usr/bin/env bash
echo "ssh session=${BW_SESSION:+yes} $*" >>"$FAKE_LOG"
case "$*" in
  *backup-age-recipient*) cat "$FAKE_RECIPIENT" ;;
  *baton-backup.key*)
    # Runs the remote command for real, under a fake VM home.
    out="$(HOME="$FAKE_VMHOME" bash -c "${*: -1}")" || exit $?
    if [ -n "${FAKE_VM_PUB:-}" ]; then echo "$FAKE_VM_PUB"; else echo "$out"; fi ;;
  *) exit 9 ;;
esac
S
chmod +x "$KB"/*
printf 'AGE-SECRET-%s-1FAKEONE\n' KEY >"$T/k1"
printf 'AGE-SECRET-%s-1FAKETWO\n' KEY >"$T/k2"
kpub() { PATH="$KB:$PATH" FAKE_LOG=/dev/null age-keygen -y "$1"; }
newvault() { rm -rf "$T/bw"; mkdir -p "$T/bw"; : >"$FAKE_LOG"; }
item() { jq -n --arg id "$1" --arg name "$2" --arg notes "$3" --argjson type "${4:-2}" --argjson org "${5:-null}" \
  '{id:$id,name:$name,notes:$notes,type:$type,organizationId:$org,fields:[]}' >"$T/bw/$1.json"; }
nitems() { find "$T/bw" -name '*.json' | wc -l | tr -d ' '; }
notes_of() { jq -r 'select(.name=="Baton backup key (age)" and .organizationId==null) | .notes' "$T"/bw/*.json; }
bk() { PATH="$KB:$PATH" FAKE_BW="$T/bw" BW_SESSION=s FAKE_RECIPIENT="$T/recip" FAKE_VMHOME="$T/vmhome" BATON_TTY="$T/tty" "$D/backup-key.sh" "$@"; }
mkdir -p "$T/vmhome"
kpub "$T/k1" >"$T/recip"; : >"$T/tty"

newvault
OUT="$(bk store --file "$T/k1" 2>&1)" || fail "store: $OUT"
has "$OUT" "created item" "store creates"; has "$OUT" "verified" "store reads back"
[ "$(nitems)" = 1 ] || fail "store: one item"
[ "$(jq -r .type "$T"/bw/*.json)" = 2 ] || fail "store: secure note"
[ "$(notes_of)" = "$(cat "$T/k1")" ] || fail "store: key in notes"
[ "$(jq -r '.fields[] | select(.name=="recipient") | .value' "$T"/bw/*.json)" = "$(cat "$T/recip")" ] || fail "store: recipient field"
[ "$(jq -r .login "$T"/bw/*.json)" = null ] || fail "store: no login part"
hasnt "$(cat "$FAKE_LOG")" "FAKEONE" "key never in argv"
hasnt "$(grep -v '^bw ' "$FAKE_LOG")" "session=yes" "only bw gets the session (store)"
OUT="$(bk store --file "$T/k1" 2>&1)" || fail "store again: $OUT"
has "$OUT" "already stored" "same key is not rewritten"
[ "$(nitems)" = 1 ] || fail "store again: still one item"

# Another key in the item: refused without --replace, refused without the typed confirmation, replaced with it.
if OUT="$(bk store --file "$T/k2" 2>&1)"; then fail "store over another key passed"; fi
has "$OUT" "holds another key" "store names the other key"
[ "$(notes_of)" = "$(cat "$T/k1")" ] || fail "refused store kept the old key"
echo nope >"$T/tty"
if OUT="$(bk store --file "$T/k2" --replace 2>&1)"; then fail "replace without confirmation passed"; fi
[ "$(notes_of)" = "$(cat "$T/k1")" ] || fail "unconfirmed replace kept the old key"
echo replace >"$T/tty"
OUT="$(bk store --file "$T/k2" --replace 2>&1)" || fail "confirmed replace: $OUT"
[ "$(notes_of)" = "$(cat "$T/k2")" ] || fail "confirmed replace wrote the new key"
[ "$(nitems)" = 2 ] || fail "replace keeps the old item"
[ "$(jq -r 'select(.name|startswith("Baton backup key (age) replaced ")) | .notes' "$T"/bw/*.json)" = "$(cat "$T/k1")" ] || fail "the old key is kept, renamed"
: >"$T/tty"

# A failed search must not create a second copy.
newvault; item a1 "Baton backup key (age)" "$(cat "$T/k1")"
if OUT="$(FAKE_LIST_FAIL=1 bk store --file "$T/k1" 2>&1)"; then fail "store with a failing list passed"; fi
has "$OUT" "bw list failed" "failing list is named"
[ "$(nitems)" = 1 ] || fail "failing list created an item"

# Only the exact name in the personal vault counts; two of them, a non-note, or an empty note are refused.
newvault; item a1 "Baton backup key (age) old" "$(cat "$T/k2")"; item a2 "Baton backup key (age)" "$(cat "$T/k2")" 2 '"org1"'
OUT="$(bk store --file "$T/k1" 2>&1)" || fail "store beside near-names: $OUT"
has "$OUT" "created item" "near-name and org items are ignored"
[ "$(jq -r .notes "$T/bw/a1.json")" = "$(cat "$T/k2")" ] || fail "near-name item untouched"
[ "$(jq -r .notes "$T/bw/a2.json")" = "$(cat "$T/k2")" ] || fail "org item untouched"
newvault; item a1 "Baton backup key (age)" "$(cat "$T/k1")"; item a2 "Baton backup key (age)" "$(cat "$T/k1")"
if OUT="$(bk check --file "$T/k1" 2>&1)"; then fail "two items passed"; fi
has "$OUT" "2 items named" "two items are refused"
newvault; item a1 "Baton backup key (age)" "$(cat "$T/k1")" 1
if OUT="$(bk store --file "$T/k1" 2>&1)"; then fail "non-note item passed"; fi
has "$OUT" "not a secure note" "a login item is not touched"
newvault; item a1 "Baton backup key (age)" ""
if bk fetch >/dev/null 2>"$T/err"; then fail "fetch of an empty note passed"; fi
has "$(cat "$T/err")" "holds no age key" "an empty note is refused"

# check, fetch, to-vm.
newvault; item a1 "Baton backup key (age)" "$(cat "$T/k1")"
OUT="$(bk check --file "$T/k1" 2>&1)" || fail "check ok: $OUT"
has "$OUT" "ok: backups the VM writes" "check ok"
has "$(cat "$FAKE_LOG")" "ssh session= -n" "check's ssh reads no stdin"
has "$(cat "$FAKE_LOG")" "-- baton-vm sudo -n cat" "check ends ssh options and never prompts for sudo"
if OUT="$(bk check --file "$T/k2" 2>&1)"; then fail "check: key file mismatch passed"; fi
has "$OUT" "MISMATCH: key file" "check names the key file mismatch"
kpub "$T/k2" >"$T/recip"
if OUT="$(bk check --file "$T/k1" 2>&1)"; then fail "check: VM mismatch passed"; fi
has "$OUT" "MISMATCH: the VM encrypts" "check names the VM mismatch"
kpub "$T/k1" >"$T/recip"
[ "$(bk fetch 2>/dev/null)" = "$(cat "$T/k1")" ] || fail "fetch into a pipe"
if command -v script >/dev/null 2>&1; then
  if [ "$(uname)" = Darwin ]; then TOUT="$(script -q /dev/null env PATH="$KB:$PATH" FAKE_BW="$T/bw" BW_SESSION=s "$D/backup-key.sh" fetch 2>&1 || true)"
  else TOUT="$(script -qec "env PATH='$KB:$PATH' FAKE_BW='$T/bw' BW_SESSION=s '$D/backup-key.sh' fetch" /dev/null 2>&1 || true)"; fi
  if grep -q "tcgetattr\|ioctl" <<<"$TOUT"; then echo "skip: no terminal for script(1)"; else
    has "$TOUT" "refusing to print" "fetch refuses a terminal"; hasnt "$TOUT" "FAKEONE" "fetch printed nothing to the terminal"; fi
fi
: >"$FAKE_LOG"
OUT="$(bk to-vm vmhost 2>&1)" || fail "to-vm: $OUT"
cmp -s "$T/vmhome/baton-backup.key" "$T/k1" || fail "to-vm copies the key over ssh stdin"
[ "$(stat -c %a "$T/vmhome/baton-backup.key" 2>/dev/null || stat -f %Lp "$T/vmhome/baton-backup.key")" = 600 ] || fail "to-vm key is 0600"
[ -z "$(find "$T/vmhome" -name '.baton-backup.key.*')" ] || fail "to-vm leaves no temp file"
has "$(cat "$FAKE_LOG")" "umask 077" "to-vm writes with umask 077"
has "$(cat "$FAKE_LOG")" "-- vmhost" "to-vm ends ssh options before the host"
hasnt "$(cat "$FAKE_LOG")" "FAKEONE" "key never in argv (to-vm)"
hasnt "$(grep -v '^bw ' "$FAKE_LOG")" "session=yes" "only bw gets the session (to-vm)"
if OUT="$(bk to-vm vmhost 2>&1)"; then fail "to-vm over an existing file passed"; fi
has "$OUT" "exists; remove it first" "to-vm refuses an existing file"
cmp -s "$T/vmhome/baton-backup.key" "$T/k1" || fail "a refused to-vm leaves the existing file alone"
rm -f "$T/vmhome/baton-backup.key"
if OUT="$(FAKE_VM_PUB=age1other bk to-vm vmhost 2>&1)"; then fail "to-vm with a wrong copy passed"; fi
has "$OUT" "does not match" "to-vm verifies the copy"
rm -f "$T/vmhome/baton-backup.key"
printf '#!/bin/sh\nexit 1\n' >"$T/vmbin-age"; mkdir -p "$T/vmbin"; mv "$T/vmbin-age" "$T/vmbin/age-keygen"; chmod +x "$T/vmbin/age-keygen"
if OUT="$(PATH="$T/vmbin:$KB:$PATH" FAKE_BW="$T/bw" BW_SESSION=s FAKE_VMHOME="$T/vmhome" BATON_TTY="$T/tty" "$D/backup-key.sh" to-vm vmhost 2>&1)"; then fail "to-vm with a broken age-keygen passed"; fi
[ -z "$(find "$T/vmhome" -name '*baton-backup.key*')" ] || fail "a failed to-vm leaves no key on the VM"
if OUT="$(bk to-vm -oProxyCommand=x 2>&1)"; then fail "option as host passed"; fi
has "$OUT" "bad host" "a host starting with - is refused"

# Locked vault: unlock through the terminal, lock again on exit; no terminal answer, no unlock.
: >"$FAKE_LOG"; echo pw >"$T/tty"
OUT="$(PATH="$KB:$PATH" FAKE_BW="$T/bw" FAKE_TTY_OK=pw FAKE_RECIPIENT="$T/recip" BATON_TTY="$T/tty" "$D/backup-key.sh" check --file "$T/k1" 2>&1)" || fail "locked check: $OUT"
has "$(cat "$FAKE_LOG")" "bw unlock" "a locked vault is unlocked"
has "$(cat "$FAKE_LOG")" "bw lock session=yes" "the vault is locked again"
hasnt "$(grep -v '^bw ' "$FAKE_LOG")" "session=yes" "only bw gets the session (unlocked here)"
: >"$FAKE_LOG"
bk check --file "$T/k1" >/dev/null 2>&1 || fail "check with a session"
hasnt "$(cat "$FAKE_LOG")" "bw lock" "a vault the script did not unlock stays unlocked"
: >"$T/tty"
if OUT="$(PATH="$KB:$PATH" FAKE_BW="$T/bw" FAKE_TTY_OK=pw BATON_TTY="$T/tty" "$D/backup-key.sh" check --file "$T/k1" 2>&1)"; then fail "unlock without an answer passed"; fi
has "$OUT" "unlock failed" "a failed unlock is named"
if OUT="$(bk store --file 2>&1)"; then fail "--file without a value accepted"; fi
has "$OUT" "Usage:" "usage on --file without a value"
if OUT="$(bk bogus 2>&1)"; then fail "bad command accepted"; fi
has "$OUT" "Usage:" "usage on a bad command"

echo "== keep-downloaded check"
V="$T/vault"; mkdir -p "$V/notes"; : >"$V/notes/a.md"
"$D/syncthing/check-keep-downloaded.sh" "$V" >/dev/null || fail "clean vault flagged"
: >"$V/notes/.b.md.icloud"
if "$D/syncthing/check-keep-downloaded.sh" "$V" >"$T/o" 2>&1; then fail "placeholder not flagged"; fi
has "$(cat "$T/o")" "Keep Downloaded" "keep-downloaded hint"
# The vault is an argument or $BATON_VAULT; there is no built-in default path.
if BATON_VAULT="$V" "$D/syncthing/check-keep-downloaded.sh" >"$T/o" 2>&1; then fail "BATON_VAULT placeholder not flagged"; fi
has "$(cat "$T/o")" "$V" "BATON_VAULT is used"
rm "$V/notes/.b.md.icloud"
BATON_VAULT="$V" "$D/syncthing/check-keep-downloaded.sh" >/dev/null || fail "BATON_VAULT clean vault flagged"
if env -u BATON_VAULT "$D/syncthing/check-keep-downloaded.sh" >"$T/o" 2>&1; then fail "no vault given should fail"; fi
has "$(cat "$T/o")" "usage:" "keep-downloaded usage"

echo "== systemd units and templates"
BS="$D/systemd/baton.service"
for want in "User=baton" "NoNewPrivileges=yes" "ProtectSystem=strict" "PrivateTmp=yes" "ReadWritePaths=/srv/baton /etc/baton/credentials" "Restart=on-failure" \
  "ExecStart=/usr/local/lib/baton/baton serve" "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6"; do
  grep -qxF "$want" "$BS" || fail "baton.service lacks '$want'"
done
if grep -qE '^(LoadCredential|SetCredential)' "$BS"; then fail "baton.service has systemd read credentials as root"; fi
grep -q 'LoadCredential=: systemd would read those files as root' "$BS" || fail "baton.service does not explain why it has no LoadCredential"
for u in baton-backup.service baton-weekly.service; do
  if grep -qE '^(LoadCredential|SetCredential)' "$D/systemd/$u"; then fail "$u has systemd read credentials as root"; fi
done
for u in baton.service baton-weekly.service baton-backup.service; do
  for want in "ProtectProc=invisible" "ProcSubset=pid" "InaccessiblePaths=-/etc/cloudflared -/var/lib/tailscale -/home/ubuntu -/root" \
    "Environment=PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/srv/baton/go/bin"; do
    grep -qxF "$want" "$D/systemd/$u" || fail "$u lacks '$want'"
  done
  [ "$(grep -c '^Environment=PATH=' "$D/systemd/$u")" = 1 ] || fail "$u: one PATH line expected"
done
grep -qxF "ExecStart=/usr/local/bin/syncthing serve --no-browser --no-restart --home=/srv/baton/.config/syncthing --gui-address=unix:///srv/baton/.config/syncthing/gui.sock" \
  "$D/systemd/syncthing@.service" || fail "syncthing@.service: GUI not on the unix socket"
for u in baton-weekly.service baton-backup.service syncthing@.service cloudflared.service; do
  grep -qxF "NoNewPrivileges=yes" "$D/systemd/$u" || fail "$u lacks NoNewPrivileges"
  grep -qxF "ProtectSystem=strict" "$D/systemd/$u" || fail "$u lacks ProtectSystem=strict"
done
grep -q '^ExecStart=/usr/local/lib/baton/baton backup --to /srv/baton/backups' "$D/systemd/baton-backup.service" || fail "backup service command"
# The runner: agents as baton-agent, sandboxed, no credentials, Baton's secrets unreachable.
RU="$D/systemd/baton-runner.service"
for want in "User=baton-runner" "Group=baton-runner" "Environment=HOME=/etc/baton-runner" "WorkingDirectory=/srv/agent" \
  "AmbientCapabilities=CAP_SETUID CAP_SETGID" "CapabilityBoundingSet=CAP_SETUID CAP_SETGID" \
  "StateDirectory=baton-runner" "StateDirectoryMode=0700" "RestrictSUIDSGID=yes" \
  "ExecStart=/usr/local/lib/baton/baton runner --config /etc/baton-runner/config.toml" \
  "Requires=baton-runner.socket" "After=network-online.target baton-runner.socket" "KillMode=control-group" \
  "Delegate=yes" "ProtectControlGroups=private" "NoNewPrivileges=yes" "ProtectSystem=strict" "ProtectHome=yes" \
  "ReadWritePaths=/srv/agent" "ProtectProc=invisible" "PrivateTmp=yes" \
  "Environment=PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin" "UMask=0027"; do
  grep -qxF "$want" "$RU" || fail "baton-runner.service lacks '$want'"
done
if grep -q 'brain-queue' "$RU"; then fail "baton-runner.service still reaches the old brain-queue"; fi
# T-55: the runner and everything it starts are capped as a whole (a run that eats the host must hit
# the runner's cgroup, not baton or syncthing or postgres), and the OOM killer prefers it over baton.
for want in "MemoryHigh=6G" "MemoryMax=7G" "TasksMax=8192" "CPUWeight=50" "OOMScoreAdjust=500"; do
  grep -qxF "$want" "$RU" || fail "baton-runner.service lacks '$want' (T-55)"
done
grep -qxF "OOMScoreAdjust=-500" "$BS" || fail "baton.service lacks OOMScoreAdjust=-500 (T-55)"
# The weekly restore drill: a timer, a unit that reports its failure, hardened, running the script from the root-owned lib dir.
RD="$D/systemd/baton-restore-drill.service"
for want in "User=baton" "Type=oneshot" "ExecStart=/usr/local/lib/baton/restore-drill.sh" "OnFailure=baton-alert@%n.service" "NoNewPrivileges=yes" \
  "ProtectSystem=strict" "ReadWritePaths=/srv/baton/backups" "ProtectHome=yes" "PrivateTmp=yes" "CapabilityBoundingSet=" "UMask=0077"; do
  grep -qxF "$want" "$RD" || fail "baton-restore-drill.service lacks '$want'"
done
if grep -qE '^(LoadCredential|SetCredential|EnvironmentFile)' "$RD"; then fail "baton-restore-drill.service hands out credentials"; fi
# The slots of plugins: code of strangers runs there, so what keeps it apart must stay in the unit.
for want in DynamicUser=yes PrivateNetwork=yes NoNewPrivileges=yes ProtectSystem=strict ProtectHome=yes PrivateTmp=yes PrivateDevices=yes; do
  grep -qx "$want" "$D/systemd/baton-plugin@.service" || fail "plugin slot: $want is missing"
done
grep -qx 'SocketMode=0660' "$D/systemd/baton-plugin@.socket" || fail "plugin slot: anyone may connect"
grep -qx 'SocketGroup=baton' "$D/systemd/baton-plugin@.socket" || fail "plugin slot: not only baton may connect"
grep -qx 'const Slots = 16.*' "$D/../internal/plugins/store.go" || grep -q 'Slots *= 16' "$D/../internal/plugins/store.go" || fail "plugins.Slots is not the 16 sockets of bootstrap.sh"
grep -q '^OnCalendar=Mon' "$D/systemd/baton-restore-drill.timer" || fail "restore drill timer: weekly"
grep -qx 'Persistent=true' "$D/systemd/baton-restore-drill.timer" || fail "restore drill timer: persistence"
grep -qx 'WantedBy=timers.target' "$D/systemd/baton-restore-drill.timer" || fail "restore drill timer: not installable"
# The feature check runs first, as the only ExecStartPre: a binary that would hand the
# capabilities on to its agents never starts.
[ "$(grep -c '^ExecStartPre=' "$RU")" = 1 ] || fail "baton-runner.service: one ExecStartPre expected"
grep -qxF "ExecStartPre=/usr/local/lib/baton/baton runner --check-features" "$RU" || fail "baton-runner.service lacks the feature check"
[ "$(grep -n '^ExecStartPre=' "$RU" | cut -d: -f1)" -lt "$(grep -n '^ExecStart=' "$RU" | cut -d: -f1)" ] || fail "baton-runner.service: feature check after ExecStart"
INACC="$(grep '^InaccessiblePaths=' "$RU")"
for p in /etc/baton /etc/cloudflared /var/lib/tailscale /run/tailscale /srv/baton/.config /srv/baton/state.sqlite /srv/baton/state.sqlite-wal \
  /srv/baton/state.sqlite-shm /srv/baton/backups /srv/baton/.ssh; do
  grep -qE "(^|=| )-$p( |$)" <<<"$INACC" || fail "baton-runner.service: $p is not inaccessible"
done
# T-74: the vault is an allowlist that fails closed: an empty read-only tmpfs over it, exactly the
# readable folders bound back read-only, the digests masked; nothing else of the vault is bound.
grep -qxF "TemporaryFileSystem=/srv/baton/vault:ro" "$RU" || fail "baton-runner.service: the vault is not hidden under a read-only tmpfs (T-74)"
grep -qxF "BindReadOnlyPaths=-/srv/baton/vault/02_Projects -/srv/baton/vault/04_Methodology -/srv/baton/vault/06_Knowledge" "$RU" ||
  fail "baton-runner.service: the readable vault folders are not exactly 02_Projects, 04_Methodology, 06_Knowledge (T-74)"
grep -qE "(^|=| )-/srv/baton/vault/06_Knowledge/Digests( |$)" <<<"$INACC" || fail "baton-runner.service: the digests are not inaccessible (T-74)"
[ "$(grep -c '^BindReadOnlyPaths=' "$RU")" = 1 ] || fail "baton-runner.service: one BindReadOnlyPaths line expected (T-74)"
VAULTLINES="$(grep -E '^(BindPaths|BindReadOnlyPaths|ReadWritePaths|ReadOnlyPaths)=.*/srv/baton/vault' "$RU" || true)"
[ "$VAULTLINES" = "BindReadOnlyPaths=-/srv/baton/vault/02_Projects -/srv/baton/vault/04_Methodology -/srv/baton/vault/06_Knowledge" ] ||
  fail "baton-runner.service: another vault path is exposed (T-74): $VAULTLINES"
if grep -qE '^(LoadCredential|SetCredential|EnvironmentFile)' "$RU"; then fail "baton-runner.service hands out credentials"; fi
# The runner gets exactly the two capabilities it needs to start processes as baton-agent.
[ "$(grep -c '^\(AmbientCapabilities\|CapabilityBoundingSet\)=' "$RU")" = 2 ] || fail "baton-runner.service: one capability line each expected"
if grep -qE '^(User|Group)=(root|baton|baton-agent)$' "$RU"; then fail "baton-runner.service runs as root, baton or baton-agent"; fi
[ "$(grep -c '^ProtectControlGroups=' "$RU")" = 1 ] || fail "baton-runner.service: one ProtectControlGroups line expected"
# T-56: agents reach loopback only (DNS through resolved, test servers, Baton's allowlisting proxy);
# every other address is denied, so the proxy is the only way out and the tailnet, the cloud metadata
# service, link-local and private networks stay out of reach too.
grep -qxF "IPAddressAllow=localhost" "$RU" || fail "baton-runner.service: loopback not allowed"
[ "$(grep -c '^IPAddressDeny=' "$RU")" = 1 ] || fail "baton-runner.service: one IPAddressDeny line expected"
grep -qxF "IPAddressDeny=any" "$RU" || fail "baton-runner.service does not deny every address but loopback"
grep -qE '^IPAddressAllow=' "$RU" && [ "$(grep -c '^IPAddressAllow=' "$RU")" = 1 ] || fail "baton-runner.service: allow only loopback"
# The socket is systemd's (root-owned, in root's /run), so the agent user can neither replace it nor connect.
if grep -qE '^RuntimeDirectory' "$RU"; then fail "baton-runner.service makes an agent-owned runtime dir for its socket"; fi
RS_="$D/systemd/baton-runner.socket"
for want in "ListenStream=/run/baton-runner.sock" "SocketUser=root" "SocketGroup=baton" "SocketMode=0660" "WantedBy=sockets.target"; do
  grep -qxF "$want" "$RS_" || fail "baton-runner.socket lacks '$want'"
done
grep -q '^runner_socket = "/run/baton-runner.sock"' "$D/config.toml.tmpl" || fail "config template: runner_socket"
if grep -q 'baton-runner' "$D/credentials-dropin.sh"; then fail "credentials-dropin.sh gives the runner credentials"; fi
for want in "After=network-online.target tailscaled.service baton-runner.socket baton-runner.service" "Wants=network-online.target baton-runner.socket baton-runner.service" "UMask=0027"; do
  grep -qxF "$want" "$BS" || fail "baton.service lacks '$want'"
done
grep -qxF "UMask=0027" "$D/systemd/baton-weekly.service" || fail "baton-weekly.service: new repo objects must stay group-readable"
grep -q '^OnCalendar=' "$D/systemd/baton-backup.timer" || fail "backup timer schedule"
grep -q '^Persistent=true' "$D/systemd/baton-backup.timer" || fail "backup timer persistence"
grep -q '^OnCalendar=Sun' "$D/systemd/baton-weekly.timer" || fail "weekly timer"
# Alerts: every unit that matters reports its failure, the alert unit itself does not (no loop).
for u in baton.service baton-runner.service baton-backup.service baton-weekly.service; do
  grep -qxF "OnFailure=baton-alert@%n.service" "$D/systemd/$u" || fail "$u lacks OnFailure=baton-alert@%n.service"
done
AL="$D/systemd/baton-alert@.service"
for want in "User=baton" "Group=baton" "Type=oneshot" "ExecStart=/usr/local/lib/baton/baton alert --unit %i" "NoNewPrivileges=yes" "ProtectSystem=strict" \
  "ReadWritePaths=/srv/baton" "ProtectHome=yes" "ProtectProc=invisible" "PrivateTmp=yes" "RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6" "CapabilityBoundingSet="; do
  grep -qxF "$want" "$AL" || fail "baton-alert@.service lacks '$want'"
done
if grep -qE '^(OnFailure|LoadCredential|SetCredential|EnvironmentFile)' "$AL"; then fail "baton-alert@.service loops or hands out credentials"; fi
# The health check: as user baton, every 5 minutes, hardened like the alert unit except /proc (systemctl show needs it).
HL="$D/systemd/baton-health.service"
for want in "User=baton" "Type=oneshot" "ExecStart=/usr/local/lib/baton/baton health" "NoNewPrivileges=yes" "ProtectSystem=strict" "ReadWritePaths=/srv/baton" \
  "ProtectHome=yes" "PrivateTmp=yes" "CapabilityBoundingSet="; do
  grep -qxF "$want" "$HL" || fail "baton-health.service lacks '$want'"
done
if grep -qE '^(ProtectProc|ProcSubset|LoadCredential|SetCredential)=' "$HL"; then fail "baton-health.service: ProtectProc would hide /proc/1 from systemctl"; fi
grep -qxF "OnFailure=baton-alert@%n.service" "$HL" || fail "baton-health.service lacks OnFailure"
for u in baton.service baton-runner.service; do
  grep -qxF "StartLimitIntervalSec=5min" "$D/systemd/$u" || fail "$u: a crash loop must end in failed (start limit interval)"
  grep -qxF "StartLimitBurst=10" "$D/systemd/$u" || fail "$u: a crash loop must end in failed (start limit burst)"
done
grep -qx 'OnUnitActiveSec=5min' "$D/systemd/baton-health.timer" || fail "health timer: every 5 minutes"
grep -qx 'WantedBy=timers.target' "$D/systemd/baton-health.timer" || fail "health timer: not installable"
# The weekly job: prune first, a failing step does not stop the next, but the unit fails (OnFailure fires).
WK="$D/systemd/baton-weekly.service"
if grep -q '^ExecStart=-' "$WK"; then fail "baton-weekly.service ignores failing steps: no alert would ever fire"; fi
[ "$(grep -c '^ExecStart=' "$WK")" = 1 ] || fail "baton-weekly.service: one ExecStart expected"
# shellcheck disable=SC2016
for want in "baton prune || rc=1" "baton scan || rc=1" "baton ingest || rc=1" "baton audit --all || rc=1" "baton followups || rc=1" "baton retro || rc=1" 'exit $$rc'; do
  grep -qF -- "$want" "$WK" || fail "baton-weekly.service lacks '$want'"
done
WKX="$(grep '^ExecStart=' "$WK")"
WKP="${WKX%%baton prune*}"; WKS="${WKX%%baton scan*}"
[ "${#WKP}" -lt "${#WKS}" ] || fail "baton-weekly.service: prune must come first"
for key in '^\[retention\]' '^event_days' '^agent_file_days' '^\[health\]' '^disk_percent' '^backup_max_age_hours'; do
  grep -q "$key" "$D/config.toml.tmpl" || fail "config template does not document $key"
done
# The timers follow the system time zone (set by bootstrap.sh): no zone name on the OnCalendar lines.
for tm in baton-backup baton-weekly; do
  if grep -E '^OnCalendar=.*[A-Za-z]+/[A-Za-z_]+' "$D/systemd/$tm.timer" >/dev/null; then fail "$tm.timer pins a time zone"; fi
  if grep -E '^OnCalendar=.* (UTC|[A-Z]{3,5})$' "$D/systemd/$tm.timer" >/dev/null; then fail "$tm.timer pins a time zone"; fi
done
grep -q 'service: http://127.0.0.1:7420' "$D/cloudflared/config.yml.tmpl" || fail "cloudflared origin"
grep -q '@TUNNEL_ID@' "$D/cloudflared/config.yml.tmpl" || fail "cloudflared tunnel placeholder"
grep -q '@HOSTNAME@' "$D/cloudflared/config.yml.tmpl" || fail "cloudflared hostname placeholder"
grep -q '^role = "server"' "$D/config.toml.tmpl" || fail "config template role"
# The template and the runbook hold placeholders only: any e-mail address is on an example domain.
for f in "$D/config.toml.tmpl" "$D/README.md"; do
  if grep -oE '[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}' "$f" | grep -vE '@example\.(com|net|org)$|@[a-z-]+\.(service|timer)$' | grep . >/dev/null; then
    fail "$f has an e-mail address outside example.com/example.net"
  fi
done
for ph in PUBLIC_HOST ACCESS_TEAM ACCESS_AUD ALLOWED_EMAIL ACCESS_SERVICE_CLIENT_ID FORGEJO_URL; do
  grep -q "\"@${ph}@\"" "$D/config.toml.tmpl" || fail "config template lost its placeholder @${ph}@"
done
# New config keys are documented in the template, and the top-level ones stay above the first [table].
for key in work_profile_name owner_handle vault_name brain_lock_dir time_zone; do
  grep -q "^# *$key = " "$D/config.toml.tmpl" || fail "config template does not document $key"
done
first_table="$(grep -n '^\[' "$D/config.toml.tmpl" | head -1 | cut -d: -f1)"
for key in work_profile_name owner_handle vault_name brain_lock_dir; do
  kl="$(grep -n "^# *$key = " "$D/config.toml.tmpl" | head -1 | cut -d: -f1)"
  [ "$kl" -lt "$first_table" ] || fail "config template documents $key below a [table]"
done
for needle in '`--timezone' 'BATON_TIMEZONE' '[dispatch] time_zone'; do
  grep -qF -- "$needle" "$D/README.md" || fail "README does not document $needle"
done
if grep -rnE 'tskey-|AGE-SECRET-KEY|BEGIN (OPENSSH|RSA|PRIVATE)' "$D" --include='*' -I | grep -v 'deploy_test.sh' | grep . >/dev/null; then fail "a secret-looking string is in deploy/"; fi
if command -v systemd-analyze >/dev/null 2>&1; then
  VOUT="$(systemd-analyze verify --man=no "$D"/systemd/baton*.service "$D"/systemd/baton*.socket "$D"/systemd/baton*.timer 2>&1 || true)"
  # systemd before 257 (Ubuntu 24.04) knows ProtectControlGroups only as a boolean and ignores "private"
  # (deploy/README.md, Agent isolation); only that line is accepted, and only there.
  if [ "$(systemd-analyze --version | awk 'NR == 1 { print $2 }')" -lt 257 ]; then
    CGLINE="$(grep -nxF 'ProtectControlGroups=private' "$D/systemd/baton-runner.service" | cut -d: -f1)"
    VOUT="$(grep -vF "baton-runner.service:$CGLINE: Failed to parse boolean value, ignoring: private" <<<"$VOUT" || true)"
    echo "note: this systemd ignores ProtectControlGroups=private"
  fi
  if grep -qE 'Unknown (key|section)|Invalid|Failed to parse' <<<"$VOUT"; then fail "systemd-analyze verify: $VOUT"; fi
else
  echo "skip: systemd-analyze not available"
fi

echo "== egress-switch (T-56)"
ES="$D/egress-switch.sh"
EDIR="$T/egress.d"; : >"$FAKE_LOG"
cat >"$BIN/systemctl" <<'S'
#!/bin/sh
echo "systemctl $*" >>"$FAKE_LOG"
S
chmod +x "$BIN/systemctl"
has "$(PATH="$BIN:$PATH" EGRESS_DROPIN_DIR="$EDIR" "$ES" status)" "ON (no drop-in)" "status before off"
PATH="$BIN:$PATH" EGRESS_DROPIN_DIR="$EDIR" "$ES" off >"$T/o" 2>&1 || fail "egress-switch off: $(cat "$T/o")"
DI="$(cat "$EDIR/egress-off.conf")"
has "$DI" "[Service]" "drop-in section"
has "$DI" "IPAddressDeny=
" "the deny list is reset first"
for net in 100.64.0.0/10 fd7a:115c:a1e0::/48 169.254.0.0/16 fe80::/10 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 fc00::/7; do
  has "$DI" "$net" "off restores the former deny list"
done
hasnt "$DI" "IPAddressDeny=any" "off must not deny everything"
before "systemctl daemon-reload" "systemctl restart baton-runner"
has "$(PATH="$BIN:$PATH" EGRESS_DROPIN_DIR="$EDIR" "$ES" status)" "OFF" "status after off"
PATH="$BIN:$PATH" EGRESS_DROPIN_DIR="$EDIR" "$ES" on >"$T/o" 2>&1 || fail "egress-switch on: $(cat "$T/o")"
[ ! -e "$EDIR/egress-off.conf" ] || fail "on left the drop-in"
PATH="$BIN:$PATH" EGRESS_DROPIN_DIR="$EDIR" "$ES" on >/dev/null 2>&1 || fail "on twice"
if "$ES" maybe >/dev/null 2>&1; then fail "egress-switch accepted a bad word"; fi
OUT="$(EGRESS_DRY=1 EGRESS_DROPIN_DIR="$T/none" "$ES" off)"
has "$OUT" "would write" "dry run"
[ ! -e "$T/none" ] || fail "dry run created the drop-in dir"
rm -f "$BIN/systemctl"

echo "deploy_test: ok"
