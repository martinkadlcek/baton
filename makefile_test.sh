#!/usr/bin/env bash
# Regression test for #5: make ui must refuse a symlinked web/node_modules
# (npm ci would empty the folder behind the link) and work as before otherwise.
# Runs the Makefile in a temp dir with a stub npm, so nothing real is touched.
set -euo pipefail
REPO="$(cd "$(dirname "$0")" && pwd)"
T="$(mktemp -d)"; trap 'rm -rf "$T"' EXIT
mkdir -p "$T/web" "$T/shared" "$T/stub"
cp "$REPO/Makefile" "$T/Makefile"
printf '#!/bin/sh\necho "npm $*" >> "%s/npm.log"\n' "$T" >"$T/stub/npm"
chmod +x "$T/stub/npm"
export PATH="$T/stub:$PATH"

# Symlinked node_modules: stops with a clear message, npm never runs,
# and the folder behind the link keeps its contents.
echo keep >"$T/shared/sentinel"
ln -s "$T/shared" "$T/web/node_modules"
if out="$(cd "$T" && make ui 2>&1)"; then
  echo "makefile_test: make ui succeeded with a symlinked web/node_modules" >&2
  exit 1
fi
case "$out" in
  *"web/node_modules is a link"*) ;;
  *) echo "makefile_test: unclear message: $out" >&2; exit 1 ;;
esac
[ ! -e "$T/npm.log" ] || { echo "makefile_test: npm ran despite the symlink" >&2; exit 1; }
[ -f "$T/shared/sentinel" ] || { echo "makefile_test: shared folder was emptied" >&2; exit 1; }

# Real folder: works as before, npm ci then npm run build.
rm "$T/web/node_modules"
mkdir "$T/web/node_modules"
(cd "$T" && make ui >/dev/null)
[ "$(cat "$T/npm.log")" = "npm ci
npm run build" ] || { echo "makefile_test: unexpected npm calls: $(cat "$T/npm.log")" >&2; exit 1; }

echo "makefile_test: ok"
