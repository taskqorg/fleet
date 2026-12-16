#!/bin/sh
# Run as the operator from an already verified, root-owned release directory.
# FLEET_VERIFIER_BASE, SYSTEMD_DIR and NODE default to the PDS18 paths; tests point them elsewhere.
set -eu
cd "$(dirname "$0")/../.."
release=$(pwd -P)
base=${FLEET_VERIFIER_BASE:-/opt/fleet-design-verifier}
units=${SYSTEMD_DIR:-/etc/systemd/system}
node=${NODE:-/usr/bin/node}
case "$release" in
  "$base"/releases/v*) ;;
  *) echo 'Extract the verified release under /opt/fleet-design-verifier/releases/v<version> first' >&2; exit 1 ;;
esac
[ "$(id -u)" = 0 ] && [ -f release.json ] && [ -f deploy/design-verifier/service.mjs ] || {
  echo 'Run as root from a complete verified release' >&2
  exit 1
}
"$node" --input-type=module -e 'import { readFileSync } from "node:fs"; const { commit } = JSON.parse(readFileSync("release.json", "utf8")); if (!/^[0-9a-f]{40}$/.test(commit)) process.exit(1)'
"$node" --check deploy/design-verifier/service.mjs
install -m 0644 deploy/design-verifier/fleet-design-repin.service deploy/design-verifier/fleet-design-repin.timer "$units/"
systemctl daemon-reload
systemctl enable --now fleet-design-repin.timer
# repin.sh switches the release first and writes the pin after it: it sets FLEET_REPIN and restarts the verifier itself.
[ -n "${FLEET_REPIN:-}" ] || "$node" deploy/design-verifier/check-pin.mjs release.json
install -m 0644 deploy/design-verifier/fleet-design-verifier.service "$units/fleet-design-verifier.service"
ln -sfn "$release" "$base/.current"
mv -Tf "$base/.current" "$base/current"
systemctl daemon-reload
systemctl enable fleet-design-verifier.service
[ -n "${FLEET_REPIN:-}" ] || systemctl restart fleet-design-verifier.service
