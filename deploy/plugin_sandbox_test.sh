#!/usr/bin/env bash
# Tries to break out of the plugin sandbox (baton-plugin@.service) on a THROWAWAY Linux machine with systemd:
# it makes users, files and units, so never run it on a server that matters. From a checkout, with Go:
#
#   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o out/baton ./cmd/baton
#   CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go test -c -o out/plugins.test ./internal/plugins
#   copy out/, deploy/systemd/ and this script to the machine, then there:
#   sudo ./plugin_sandbox_test.sh --throwaway <dir with baton and plugins.test> <dir with the units>
set -euo pipefail
[ "${1:-}" = --throwaway ] && [ $# -eq 3 ] || { sed -n '2,10p' "$0" >&2; exit 2; }
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 2; }
[ ! -e /srv/baton/state.sqlite ] || { echo "this machine runs Baton; use a throwaway one" >&2; exit 2; }
bin="$2" units="$3"
id baton >/dev/null 2>&1 || useradd --system --user-group --no-create-home --shell /usr/sbin/nologin baton
install -d -m 0755 /usr/local/lib/baton
install -m 0755 "$bin/baton" /usr/local/lib/baton/baton
install -m 0755 "$bin/plugins.test" /usr/local/lib/baton/plugins.test
# what a plugin must not see, readable for everyone so that only the sandbox hides it
install -d -m 0755 /srv/baton /etc/baton /etc/baton-runner /home/baton-secret
for f in /srv/baton/secret /etc/baton/secret /etc/baton-runner/secret /home/baton-secret/secret; do echo SECRET >"$f"; chmod 0644 "$f"; done
install -d -o baton -g baton -m 0750 /run/baton-plugin-gates
install -m 0644 "$units/baton-plugin@.socket" "$units/baton-plugin@.service" /etc/systemd/system/
systemctl daemon-reload
systemd-analyze verify /etc/systemd/system/baton-plugin@.service || exit 1
systemctl stop 'baton-plugin@*.socket' 'baton-plugin@*.service' 2>/dev/null || true
systemctl enable --now baton-plugin@{1..16}.socket
# a stand-in for Baton on the host's loopback
python3 -m http.server 7420 --bind 127.0.0.1 --directory /srv/baton >/dev/null 2>&1 &
trap 'kill %1 2>/dev/null || true' EXIT
# With node and uv installed it also runs a real package of npm and of PyPI (needs the internet).
umask 0027 # as baton.service
runuser -u baton -- env BATON_SANDBOX_TEST=1 HOME=/tmp /usr/local/lib/baton/plugins.test -test.run '^TestSandbox' -test.v
systemctl list-units --failed --no-legend 'baton-plugin@*' | grep . && { echo "a slot is left in failed" >&2; exit 1; }
echo "plugin sandbox: ok"
