#!/bin/sh
# Host capture service (T-FLT-1210). Run as root from a verified release after install-host-renderer.sh and install.sh.
# Privileged steps, all of them:
#   1. Check the root-owned inputs (fleet-render user, group fleet-design-capture-client, pinned Node, capture.json).
#   2. Write /etc/fleet-design-capture/launch.json (root:root 0644): the release commit the service accepts.
#   3. Install the socket and the service under /etc/systemd/system, and the tmpfiles entry of the socket directory
#      (root:fleet-design-capture-client 0710, the existing ACL group the executor uses).
#   4. Only with FLEET_CAPTURE_CUTOVER=host: remove the VM service's capture drop-in, stop and disable the VM capture socket
#      (same path); then enable and start the host socket.
# The service itself runs as fleet-render with no capability. Idempotent: a second run with the same release changes nothing.
set -eu
umask 022
cd "$(dirname "$0")/../.."
release=$(pwd -P)
dv=$release/deploy/design-verifier
units=${SYSTEMD_DIR:-/etc/systemd/system}
etc=/etc/fleet-design-capture
case "$release" in /opt/fleet-design-verifier/releases/v*) ;; *) echo 'Use a verified Fleet release directory' >&2; exit 1 ;; esac
[ "$(id -u)" = 0 ] && [ -f "$dv/host-capture.py" ] || { echo 'Run as root from a complete verified release' >&2; exit 1; }
id fleet-render >/dev/null 2>&1 || { echo 'fleet-render is absent: run install-host-renderer.sh first' >&2; exit 1; }
getent group fleet-design-capture-client >/dev/null || { echo 'The group fleet-design-capture-client is absent (members: the executor account only)' >&2; exit 1; }
node=$(sed -n 's/^Environment=FLEET_DESIGN_NODE=//p' "$dv/fleet-design-host-capture.service")
[ "$node" = "$(sed -n 's/^ExecStart=\([^ ]*\) .*/\1/p' "$dv/fleet-design-verifier.service")" ] || { echo 'The capture unit and the verifier unit pin different Node' >&2; exit 1; }
[ -x "$node" ] || { echo "The pinned Node $node is absent" >&2; exit 1; }
[ -f "$etc/capture.json" ] && [ "$(stat -c %u "$etc/capture.json")" = 0 ] && [ $(( 0$(stat -c %a "$etc/capture.json") & 022 )) = 0 ] ||
  { echo "$etc/capture.json is absent, not root-owned or writable by others (fields: README, Host capture)" >&2; exit 1; }
commit=$("$node" -p 'require(process.argv[1]).commit' "$release/release.json")
printf '%s' "$commit" | grep -Eqx '[0-9a-f]{40}' || { echo 'release.json has no exact commit' >&2; exit 1; }

install -d -m 0755 -o root -g root "$etc"
launch=$(printf '{"version":1,"releaseCommit":"%s"}' "$commit")
[ "$(cat "$etc/launch.json" 2>/dev/null)" = "$launch" ] || { printf '%s' "$launch" > "$etc/launch.json.new"; mv -f "$etc/launch.json.new" "$etc/launch.json"; }
chmod 0644 "$etc/launch.json"
echo "launchSha256 $(sha256sum "$etc/launch.json" | cut -d ' ' -f 1)"
runtime=$(runuser -u fleet-render -- env FLEET_DESIGN_RENDERER_BACKEND=host "$node" "$dv/host-capture-identity.mjs")
[ -n "$runtime" ] || { echo 'The host runtime identity is unavailable' >&2; exit 1; }
echo "runtime $runtime"
# The VM capture socket owns the same path. Replacing it retires the VM capture path, so it is an explicit step: install with
# FLEET_CAPTURE_CUTOVER=host once the host path is qualified. Rollback: see the README, Host capture.
if systemctl is-active --quiet fleet-design-capture.socket && [ "${FLEET_CAPTURE_CUTOVER:-}" != host ]; then
  echo 'The VM capture socket is active. Set FLEET_CAPTURE_CUTOVER=host to replace it with the host capture socket' >&2
  exit 1
fi

install -m 0644 "$dv/fleet-design-host-capture.socket" "$dv/fleet-design-host-capture.service" "$units/"
install -m 0644 "$dv/fleet-design-capture-tmpfiles.conf" /etc/tmpfiles.d/fleet-design-capture-tmpfiles.conf
systemctl daemon-reload
if systemctl is-enabled --quiet fleet-design-capture.socket 2>/dev/null || systemctl is-active --quiet fleet-design-capture.socket; then
  # The VM service drop-in requires the VM capture socket; it goes with the socket.
  rm -f /etc/systemd/system/fleet-design-vm.service.d/capture.conf
  systemctl daemon-reload
  systemctl disable --now fleet-design-capture.socket
fi
systemd-tmpfiles --create /etc/tmpfiles.d/fleet-design-capture-tmpfiles.conf
systemctl enable fleet-design-host-capture.socket
systemctl restart fleet-design-host-capture.socket
ls -ld /run/fleet-design-capture /run/fleet-design-capture/broker.sock
