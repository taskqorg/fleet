#!/bin/sh
# Host renderer toolchain: the frozen npm tree of the release's runtime-lock in /opt/fleet-design-host.
# Run as root from a verified release. No OCI image, Podman or VM is involved; Chromium, Playwright and Node
# are the release's pinned tools under /opt/fleet-agent/releases/tools and the system /usr/bin/node.
# FLEET_HOST_TOOLCHAIN defaults to the PDS18 path.
set -eu
umask 022
cd "$(dirname "$0")/../.."
release=$(pwd -P)
base=${FLEET_HOST_TOOLCHAIN:-/opt/fleet-design-host}
case "$release" in
  /opt/fleet-design-verifier/releases/v*) ;;
  *) echo 'Use a verified Fleet release directory' >&2; exit 1 ;;
esac
[ "$(id -u)" = 0 ] && [ -d deploy/design-verifier/runtime-lock ] || { echo 'Run as root from a complete verified release' >&2; exit 1; }
id fleet-render >/dev/null 2>&1 || { echo 'The host decision creates the service user fleet-render first' >&2; exit 1; }
[ ! -e "$base/node_modules" ] || { echo "Move the previous $base aside while the verifier is stopped" >&2; exit 1; }
install -d -m 0755 "$base"
stage=$(mktemp -d "$base/.stage.XXXXXXXX")
trap 'rm -rf "$stage"' EXIT
cp "$release"/deploy/design-verifier/runtime-lock/* "$stage/"
chmod 0711 "$stage"
chown -R nobody "$stage"
# Only the release manifest is installed, with lifecycle scripts disabled, as an unprivileged user with an empty environment.
(
  cd "$stage"
  runuser -u nobody -- env -i PATH=/usr/bin:/bin HOME="$stage" COREPACK_HOME="$stage/corepack" \
    corepack pnpm install --frozen-lockfile --ignore-scripts --package-import-method=copy --store-dir "$stage/store"
)
lock=$(sha256sum "$stage/pnpm-lock.yaml" | cut -d ' ' -f 1)
mv "$stage/node_modules" "$base/node_modules"
chown -hR root:root "$base/node_modules"
chmod -R a+rX,go-w "$base/node_modules"
printf '{"lockSha256":"%s"}\n' "$lock" > "$base/runtime.json"
