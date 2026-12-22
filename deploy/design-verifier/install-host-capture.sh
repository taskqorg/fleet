#!/bin/sh
# Host capture service (T-FLT-1210). Run as root from a verified release after install-host-renderer.sh and install.sh.
# Privileged steps, all of them:
#   1. Check the root-owned inputs (fleet-render user, group fleet-design-capture-client, pinned Node, capture.json).
#   2. Write /etc/fleet-design-capture/launch.json (root:root 0644): the release commit the service accepts.
#   3. Install the socket and the service under /etc/systemd/system, and the tmpfiles entry of the socket directory
#      (root:fleet-design-capture-client 0710, the existing ACL group the executor uses).
#   4. Remove the VM service's capture drop-in, stop and disable the VM capture socket (same path); enable and start the host socket.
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
[ -f "$etc/capture.json" ] && [ "$(stat -c %u "$etc/capture.json")" = 0 ] && [ $(( 0$(stat -c %a "$etc/capture.json") & 022 )) = 0 ] &&
  runuser -u fleet-render -- test -r "$etc/capture.json" ||
  { echo "$etc/capture.json is absent, not root-owned, writable by others or unreadable by fleet-render (fields: README, Host capture)" >&2; exit 1; }
commit=$(sed -n 's/.*"commit": *"\([0-9a-f]*\)".*/\1/p' "$release/release.json")
printf '%s' "$commit" | grep -Eqx '[0-9a-f]{40}' || { echo 'release.json has no exact commit' >&2; exit 1; }

install -d -m 0755 -o root -g root "$etc"
launch=$(printf '{"version":1,"releaseCommit":"%s"}' "$commit")
[ "$(cat "$etc/launch.json" 2>/dev/null)" = "$launch" ] || { printf '%s' "$launch" > "$etc/launch.json.new"; mv -f "$etc/launch.json.new" "$etc/launch.json"; }
chmod 0644 "$etc/launch.json"
echo "launchSha256 $(sha256sum "$etc/launch.json" | cut -d ' ' -f 1)"
runtime=$(runuser -u fleet-render -- env FLEET_DESIGN_RENDERER_BACKEND=host "$node" "$dv/host-capture-identity.mjs")
[ -n "$runtime" ] || { echo 'The host runtime identity is unavailable' >&2; exit 1; }
echo "runtime $runtime"

install -m 0644 "$dv/fleet-design-host-capture.socket" "$dv/fleet-design-host-capture.service" "$units/"
install -m 0644 "$dv/fleet-design-capture-tmpfiles.conf" /etc/tmpfiles.d/fleet-design-capture-tmpfiles.conf
systemctl daemon-reload
systemd-tmpfiles --create /etc/tmpfiles.d/fleet-design-capture-tmpfiles.conf
# The re-pin timer maintains the VM pin and the VM capture installation the cutover retires; a later release would move
# `current` away from launch.json and the host would refuse every capture. Run this installer after every install.sh of a new release.
# The marker makes repin.sh exit at once, so a run that install.sh or the timer starts later changes nothing. Then stop the timer and
# any run in progress (it is stopped before the host socket takes the path, and a failure here stops the installer).
: > "$etc/repin-retired"
systemctl disable --now fleet-design-repin.timer 2>/dev/null || true
systemctl stop fleet-design-repin.service
# The VM capture socket owns the same path: the host socket replaces it. The VM service's capture drop-in requires that socket and goes with it.
rm -f /etc/systemd/system/fleet-design-vm.service.d/capture.conf
systemctl daemon-reload
systemctl disable --now fleet-design-capture.socket 2>/dev/null || true
systemctl enable fleet-design-host-capture.socket
# Stop the listener service with the socket: RemoveOnStop unlinks the path, and systemd refuses to start a socket whose service is active.
systemctl stop fleet-design-host-capture.socket fleet-design-host-capture.service
systemctl start fleet-design-host-capture.socket
ls -ld /run/fleet-design-capture /run/fleet-design-capture/broker.sock
