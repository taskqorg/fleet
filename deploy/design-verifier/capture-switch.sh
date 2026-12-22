#!/bin/sh
# Root. Moves the one capture socket path /run/fleet-design-capture/broker.sock between the qualified VM path and the host path,
# in either direction, in seconds (T-FLT-1210). Usage: capture-switch.sh host | vm
#   host: remove the VM service's capture drop-in, stop and disable fleet-design-capture.socket, enable and start fleet-design-host-capture.socket.
#   vm:   stop and disable fleet-design-host-capture.socket, restore the drop-in from the release, enable and start fleet-design-capture.socket.
# Run host install-host-capture.sh first. A capture running during the switch is cancelled.
set -eu
dv=$(cd "$(dirname "$0")" && pwd -P)
[ "$(id -u)" = 0 ] || { echo 'Run as root' >&2; exit 1; }
dropin=/etc/systemd/system/fleet-design-vm.service.d/capture.conf
case "${1:-}" in
  host)
    [ -f /etc/systemd/system/fleet-design-host-capture.socket ] || { echo 'Run install-host-capture.sh first' >&2; exit 1; }
    [ -f "$dropin" ] && cp -p "$dropin" /var/lib/fleet-design-capture/vm-capture.conf.saved 2>/dev/null || true
    rm -f "$dropin"
    systemctl daemon-reload
    systemctl disable --now fleet-design-capture.socket 2>/dev/null || true
    systemctl enable fleet-design-host-capture.socket
    systemctl restart fleet-design-host-capture.socket ;;
  vm)
    systemctl disable --now fleet-design-host-capture.socket 2>/dev/null || true
    systemctl stop fleet-design-host-capture.service 2>/dev/null || true
    install -D -m 0644 "$dv/fleet-design-vm-capture.conf" "$dropin"
    systemctl daemon-reload
    systemctl enable fleet-design-capture.socket
    systemctl restart fleet-design-capture.socket ;;
  *) echo 'Usage: capture-switch.sh host|vm' >&2; exit 1 ;;
esac
ls -ld /run/fleet-design-capture /run/fleet-design-capture/broker.sock
