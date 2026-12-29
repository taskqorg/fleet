#!/bin/sh
# Host renderer prerequisites, run as root from a verified release before install.sh. Idempotent: a second run
# with the same release changes nothing.
#   1. The static service user fleet-render (system user, own group, no home, no login shell).
#   2. The renderer's own copy of the release-pinned Node, Chromium and Playwright in /opt/fleet-design-host/tools, taken
#      from the agent's tool store (/opt/fleet-agent/releases/tools). The agent updater removes an old tool there; the copy
#      stays. A new copy leaves only itself and the one the installed release uses. The renderer checks every byte before a job.
#   3. The font packages of host-fonts.json at their exact versions; this script checks them.
#   4. The renderer's own bwrap: a root:fleet-render 0750 copy of /usr/bin/bwrap at /opt/fleet-design-host/bin/bwrap and the
#      AppArmor profile /etc/apparmor.d/fleet-design-bwrap attached to that path only (tight.md D4, owner option A
#      2026-12-22). Ubuntu's kernel.apparmor_restrict_unprivileged_userns stays on for every other process.
#      Same copy and profile: nothing changes. Rerun after an apt upgrade of bubblewrap to refresh the copy.
#   5. The frozen npm tree of the release runtime-lock in /opt/fleet-design-host/node_modules and its runtime.json.
#      Same lock: nothing changes. Another lock: the new tree is staged, then swapped in; no capture may run meanwhile.
# No OCI image, Podman or VM is involved. FLEET_HOST_TOOLCHAIN defaults to the PDS18 path and may not
# name another one: the AppArmor profile attaches to /opt/fleet-design-host/bin/bwrap.
set -eu
umask 022
cd "$(dirname "$0")/../.."
release=$(pwd -P)
base=${FLEET_HOST_TOOLCHAIN:-/opt/fleet-design-host}
dv=$release/deploy/design-verifier
case "$release" in
  /opt/fleet-design-verifier/releases/v*) ;;
  *) echo 'Use a verified Fleet release directory' >&2; exit 1 ;;
esac
[ "$(id -u)" = 0 ] && [ -d "$dv/runtime-lock" ] || { echo 'Run as root from a complete verified release' >&2; exit 1; }

# 1. Service user.
if ! id fleet-render >/dev/null 2>&1; then
  useradd --system --user-group --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin fleet-render
fi

# 2. Own copy of the pinned tools, then the pinned Node.
[ "$base" = /opt/fleet-design-host ] || { echo "The unit, the renderer and the AppArmor profile name /opt/fleet-design-host only, not $base" >&2; exit 1; }
pinned() { /usr/bin/python3 -I -c 'import json, sys
for pin in json.load(open(sys.argv[1]))["pins"].items(): print(*pin)' "$1"; }
pins=$(pinned "$dv/host-payload.json")
current=/opt/fleet-design-verifier/current/deploy/design-verifier/host-payload.json
used=
[ ! -e "$current" ] || used=$(pinned "$current")
printf '%s\n' "$pins" | while read -r tool digest; do
  dir=$base/tools/$tool
  [ ! -d "$dir/$digest" ] || continue
  install -d -m 0755 -o root -g root "$base" "$base/tools" "$dir"
  rm -rf "$dir/.new"
  cp -a "/opt/fleet-agent/releases/tools/$tool/$digest" "$dir/.new"
  mv "$dir/.new" "$dir/$digest"
  for old in "$dir"/*; do
    case "$digest $used" in *"${old##*/}"*) ;; *) rm -rf "$old" ;; esac
  done
  echo "Copied $tool $digest"
done
node=$(sed -n 's/^Environment=FLEET_DESIGN_NODE=//p' "$dv/fleet-design-host-capture.service")
[ -x "$node" ] || { echo "The pinned Node $node is absent" >&2; exit 1; }
want=$("$node" -p 'require(process.argv[1]).targets["linux-amd64"].node.version' "$release/config/tool-pins.json")
[ "$(runuser -u fleet-render -- "$node" --version)" = "v$want" ] || { echo "$node is not Node $want" >&2; exit 1; }

# 3. Pinned fonts: every package at its exact version. The renderer also checks the font file inventory.
fonts=$("$node" -e 'for (const [n, v] of Object.entries(require(process.argv[1]).packages)) console.log(n + " " + v)' "$dv/host-fonts.json")
[ -n "$fonts" ] || { echo 'host-fonts.json lists no package' >&2; exit 1; }
printf '%s\n' "$fonts" | while read -r name version; do
  have=$(dpkg-query -W -f='${db:Status-Abbrev}${Version}' "$name" 2>/dev/null || true)
  [ "$have" = "ii $version" ] || { echo "Font package $name is ${have:-absent}, host-fonts.json pins installed $version" >&2; exit 1; }
done

# 4. Own bwrap and its AppArmor profile. The copy is root:fleet-render 0750: the profile attaches to the path, so no
# other user may run it to get a user namespace with capabilities.
install -d -m 0755 -o root -g root "$base" "$base/bin"
if ! cmp -s /usr/bin/bwrap "$base/bin/bwrap" || [ "$(stat -c '%U:%G:%a' "$base/bin/bwrap")" != root:fleet-render:750 ]; then
  install -m 0750 -o root -g fleet-render /usr/bin/bwrap "$base/bin/bwrap.new"
  mv -f "$base/bin/bwrap.new" "$base/bin/bwrap"
  echo "Installed $base/bin/bwrap"
fi
profile=/etc/apparmor.d/fleet-design-bwrap
apparmor_parser -Q -K "$dv/fleet-design-bwrap.apparmor"
cmp -s "$dv/fleet-design-bwrap.apparmor" "$profile" || install -m 0644 -o root -g root "$dv/fleet-design-bwrap.apparmor" "$profile"
# Reloaded on every run: cheap, and a profile on disk that an earlier failed load left out of the kernel is loaded.
apparmor_parser -r "$profile"
grep -qx 'fleet-design-bwrap (enforce)' /sys/kernel/security/apparmor/profiles &&
  grep -qx 'fleet-design-sandbox (enforce)' /sys/kernel/security/apparmor/profiles ||
  { echo "AppArmor did not load $profile" >&2; exit 1; }

# 5. Toolchain for the build job.
lock=$(sha256sum "$dv/runtime-lock/pnpm-lock.yaml" | cut -d ' ' -f 1)
if [ -f "$base/runtime.json" ] && [ -d "$base/node_modules" ] &&
   [ "$("$node" -p 'require(process.argv[1]).lockSha256' "$base/runtime.json")" = "$lock" ]; then
  echo "Toolchain $base already matches lock $lock"
  exit 0
fi
install -d -m 0755 "$base"
stage=$(mktemp -d "$base/.stage.XXXXXXXX")
trap 'rm -rf "$stage"' EXIT
cp "$dv"/runtime-lock/* "$stage/"
chmod 0711 "$stage"
chown -R nobody "$stage"
# Only the release manifest is installed, with lifecycle scripts disabled, as an unprivileged user with an empty environment.
(
  cd "$stage"
  runuser -u nobody -- env -i PATH=/usr/bin:/bin HOME="$stage" COREPACK_HOME="$stage/corepack" \
    corepack pnpm install --frozen-lockfile --ignore-scripts --package-import-method=copy --store-dir "$stage/store"
)
[ "$(sha256sum "$stage/pnpm-lock.yaml" | cut -d ' ' -f 1)" = "$lock" ] || { echo 'pnpm changed the lockfile' >&2; exit 1; }
chown -hR root:root "$stage/node_modules"
chmod -R a+rX,go-w "$stage/node_modules"
# Swap: the new tree goes in place, then runtime.json names its lock.
rm -rf "$base/node_modules.previous"
[ ! -e "$base/node_modules" ] || mv "$base/node_modules" "$base/node_modules.previous"
mv "$stage/node_modules" "$base/node_modules"
printf '{"lockSha256":"%s"}\n' "$lock" > "$base/runtime.json.new"
mv -f "$base/runtime.json.new" "$base/runtime.json"
rm -rf "$base/node_modules.previous"
