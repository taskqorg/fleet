#!/bin/sh
# Makes this release the installed design capture release: /opt/fleet-design-verifier/current points at it. Run as root from
# an already verified, root-owned release directory. The capture units change only with host-capture-admin.py install.
set -eu
cd "$(dirname "$0")/../.."
release=$(pwd -P)
base=/opt/fleet-design-verifier
case "$release" in
  "$base"/releases/v*) ;;
  *) echo 'Extract the verified release under /opt/fleet-design-verifier/releases/v<version> first' >&2; exit 1 ;;
esac
[ "$(id -u)" = 0 ] && [ -f release.json ] && [ -f deploy/design-verifier/host-payload.json ] && [ -f deploy/design-verifier/base.bundle ] || {
  echo 'Run as root from a complete verified release' >&2
  exit 1
}
grep -Eq '"commit":"[0-9a-f]{40}"' release.json || { echo 'release.json names no commit' >&2; exit 1; }
ln -sfn "$release" "$base/.current"
mv -Tf "$base/.current" "$base/current"
echo "installed $release"
