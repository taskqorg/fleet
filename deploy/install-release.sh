#!/bin/sh
# Installs a Fleet release tarball on this host and restarts the Fleet services it runs (deploy/README.md runbook):
#   deploy/install-release.sh <fleet-<version>-<os>-<arch>.tgz>   SHA256SUMS of the release must sit next to it
#   deploy/install-release.sh --rollback                           back to the release before the current one
#   deploy/install-release.sh --agent                              macOS: write the executor's LaunchAgent from the
#                                                                  current release and reload it once the executor is idle
# First install and manual recovery only: fleet-update installs every later release (docs/designs/fleet-self-update.md).
# Releases unpack into $FLEET_RELEASES (default ~/releases) as <version>/ (version from release.json); `current`
# points at the active one and `previous` at the one before. Restarted: the systemd user units fleet, fleet-gateway, fleet-access-guard and
# fleet-executor that are installed here (Linux, WSL), or the launchd agent com.ufobe.fleet-executor (macOS).
# Where fleet runs, it waits up to 30 s for GET /api/health on 127.0.0.1:9470 (database reachable).
set -eu
. "$(dirname "$0")/status.sh"
releases=${FLEET_RELEASES:-$HOME/releases}
[ "${1:-}" = --rollback ] || mkdir -p "$releases"
if [ "${1:-}" = --agent ]; then
  # A restart keeps the job launchd loaded: only bootout and bootstrap read a changed file.
  [ "$(uname)" = Darwin ] || { echo "--agent is for macOS" >&2; exit 2; }
  domain=gui/$(id -u); file=$HOME/Library/LaunchAgents/com.ufobe.fleet-executor.plist
  sed "s#FLEET_HOME#$HOME#g" "$releases/current/deploy/hosts/macos/fleet-executor.plist" >"$file.new"
  plutil -lint "$file.new" >/dev/null
  mv "$file.new" "$file"
  if launchctl print "$domain/com.ufobe.fleet-executor" >/dev/null 2>&1; then
    # bootout runs under the executor's update drain: it fails while a launch exists, and none starts meanwhile.
    "$releases/current/fleet-update" idle launchctl bootout "$domain/com.ufobe.fleet-executor" ||
      { echo "the executor is not idle: run this again when no run is active" >&2; exit 1; }
  fi
  i=0; until launchctl bootstrap "$domain" "$file"; do  # fails while launchd still removes the old job
    i=$((i+1)); [ $i -lt 30 ] || { echo "the agent is not loaded: run this again" >&2; exit 1; }; sleep 1; done
  status done 100 "executor agent reloaded"
  exit 0
fi
# The Go installer locks this same directory inode. Keep the descriptor
# through the direct switch and restart; install-local takes its own lock.
lock_manual_switch() {
  [ "$(uname)" = Linux ] || return 0
  exec 9<"$releases"
  flock -n 9 || { echo "another Fleet installer is active or the releases lock is unavailable" >&2; exit 1; }
}
as_fleet() {
  if [ "$(id -u)" = 0 ]; then
    /usr/sbin/runuser -u fleet -- "$@"
  else
    "$@"
  fi
}

activated=no
if [ "${1:-}" = --rollback ]; then
  lock_manual_switch
  target=$(readlink "$releases/previous") || { echo "no previous release" >&2; exit 1; }
  if [ "$(uname)" = Linux ] && [ "$releases" -ef /home/fleet/releases ]; then
    # Read from the locked directory as fleet. Ordinary recovery must not run fleet-update.
    guarded=$(as_fleet /usr/bin/python3 -I - "$target" <<'PYTHON'
import json
import os
import stat
import sys

def manifest_fields(pairs):
    fields = {}
    for key, value in pairs:
        key = key.casefold()
        if key in fields:
            raise ValueError("duplicate release manifest field")
        fields[key] = value
    return fields

target = sys.argv[1]
if not target or target in (".", "..") or "/" in target:
    raise ValueError("previous must name a release directly in the locked directory")
release = os.open(target, os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=9)
try:
    fd = os.open("release.json", os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=release)
    with os.fdopen(fd, encoding="utf-8") as manifest:
        if not stat.S_ISREG(os.fstat(manifest.fileno()).st_mode):
            raise ValueError("previous release manifest is not a regular file")
        data = json.load(manifest, object_pairs_hook=manifest_fields)
finally:
    os.close(release)
guarded = data.get("guardedtriggerdrop", False)
if data.get("version") != target or type(guarded) is not bool:
    raise ValueError("previous release manifest has an invalid version or guard flag")
print("yes" if guarded else "no")
PYTHON
    ) || { echo "cannot establish whether the previous release carries the guarded trigger migration" >&2; exit 1; }
    case "$guarded" in
      yes)
        as_fleet /opt/fleet/update/fleet-update verify-guarded-rollback "$target" ||
          { echo "guarded rollback requires the exact applied trigger migration in the local ledger" >&2; exit 1; }
        ;;
      no) ;;
      *) echo "unexpected previous release guard result" >&2; exit 1 ;;
    esac
  fi
else
  [ $# -eq 1 ] || { echo 'usage: deploy/install-release.sh <tarball> | --rollback | --agent' >&2; exit 2; }
  status working 10 "verifying $(basename "$1")"
  (cd "$(dirname "$1")" && grep " $(basename "$1")\$" SHA256SUMS | { shasum -a 256 -c 2>/dev/null || sha256sum -c; }) >/dev/null
  partial=$(mktemp -d "$releases/install.XXXXXX")
  trap 'rm -rf "$partial"' EXIT
  tar -xzf "$1" -C "$partial" --no-same-owner  # root keeps its releases root-owned
  version=$(sed -n 's/.*"version":"\([^"]*\)".*/\1/p' "$partial/release.json")
  [ -n "$version" ] || { echo "no version in release.json" >&2; exit 1; }
  target=$releases/$version
  status working 30 "unpacking into $target"
  for bin in fleet-coordinator fleet-gateway fleet-executor fleet-update; do
    if [ -x "$partial/$bin" ]; then "$partial/$bin" selftest >/dev/null; fi
  done
  if [ -f "$partial/config/harness-pins.json" ]; then
    "$partial/fleet-update" install-local "$partial" "$releases"
    activated=yes
    rm -rf "$partial"
  else
    lock_manual_switch
    find "$partial" -type f -exec chmod a-w {} +   # directories stay 0755, so rm -rf still works
    rm -rf "$target" && mv "$partial" "$target"
  fi
fi
if [ "$activated" = no ]; then
  old=$(readlink "$releases/current" || true)
  [ -n "$old" ] && [ "$(basename "$old")" != "$(basename "$target")" ] && ln -sfn "$(basename "$old")" "$releases/previous"
  ln -sfn "$(basename "$target")" "$releases/current"  # relative links: fleet-update works through os.Root
fi
status working 60 "switched to $(basename "$target")"
if [ "$(uname)" = Darwin ]; then
  agent=gui/$(id -u)/com.ufobe.fleet-executor
  launchctl print "$agent" >/dev/null 2>&1 && launchctl kickstart -k "$agent"
else
  for unit in fleet fleet-gateway fleet-access-guard fleet-executor; do
    systemctl --user cat "$unit.service" >/dev/null 2>&1 || continue
    status working 75 "restarting $unit"
    systemctl --user restart "$unit.service"
  done
  if systemctl --user cat fleet.service >/dev/null 2>&1; then
    status working 90 "waiting for coordinator health"
    i=0; until curl -fsS -m 3 http://127.0.0.1:9470/api/health >/dev/null 2>&1; do
      i=$((i+1)); [ $i -lt 30 ] || { echo "coordinator health check failed" >&2; exit 1; }; sleep 1; done
  fi
  if systemctl --user is-active --quiet fleet-gateway.socket; then
    curl -fsS http://127.0.0.1:8742/healthz >/dev/null || { echo "gateway health check failed" >&2; exit 1; }
  fi
fi
status done 100 "running $(basename "$target")"
