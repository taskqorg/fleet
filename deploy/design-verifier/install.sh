#!/bin/sh
# Run as the operator from an already verified, root-owned release directory.
# FLEET_VERIFIER_BASE, SYSTEMD_DIR and NODE default to the PDS18 paths; tests point them elsewhere.
# NODE defaults to the Node the unit runs: the release-pinned Node in the release tool store, not /usr/bin/node.
set -eu
cd "$(dirname "$0")/../.."
release=$(pwd -P)
base=${FLEET_VERIFIER_BASE:-/opt/fleet-design-verifier}
units=${SYSTEMD_DIR:-/etc/systemd/system}
unit=deploy/design-verifier/fleet-design-verifier.service
node=${NODE:-$(sed -n 's/^ExecStart=\([^ ]*\) .*/\1/p' "$unit")}
[ -x "$node" ] || { echo "The pinned Node $node is absent: install the Fleet release tools on this host first" >&2; exit 1; }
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
# The host capture service retires the VM re-pin (host-capture-admin.py install); an upgrade must not bring it back.
[ -e "${HOST_CAPTURE_ETC:-/etc/fleet-design-capture}/repin-retired" ] || systemctl enable --now fleet-design-repin.timer
# repin.sh switches the release first and writes the pin after it: it sets FLEET_REPIN and restarts the verifier itself.
# The host backend never reads the VM config, so its release pin does not hold the switch.
grep -qx 'Environment=FLEET_DESIGN_RENDERER_BACKEND=host' "$unit" || [ -n "${FLEET_REPIN:-}" ] ||
  "$node" deploy/design-verifier/check-pin.mjs release.json
install -m 0644 "$unit" "$units/fleet-design-verifier.service"
ln -sfn "$release" "$base/.current"
mv -Tf "$base/.current" "$base/current"
systemctl daemon-reload
systemctl enable fleet-design-verifier.service
[ -n "${FLEET_REPIN:-}" ] || systemctl restart fleet-design-verifier.service
