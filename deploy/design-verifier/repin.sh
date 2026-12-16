#!/bin/sh
# Re-pin the protected design-verifier VM to the deployed Fleet release. One command, run as root on PDS18:
#   repin.sh           build the golden when missing, write the five pin files, switch the verifier to the release
#   repin.sh --check   write nothing; exit 1 when the pin or the active golden differs from the deployed release
# Exit 75: the broker is busy; the timer tries again. Config: /etc/fleet-render-vm/repin.env (CLIENT_UID, PUBLIC_KEY,
# BASE_ARTIFACT, BASE_IMAGE, optional BIOS and STATE). Paths below can be overridden for tests.
set -eu
here=$(cd "$(dirname "$0")" && pwd -P)
mode=${1:-}
[ -r /etc/fleet-render-vm/repin.env ] && . /etc/fleet-render-vm/repin.env
: "${CLIENT_UID:?}" "${PUBLIC_KEY:?}" "${BASE_ARTIFACT:?}" "${BASE_IMAGE:?}"
state=${STATE:-/var/lib/fleet-update}
bios=${BIOS:-/usr/share/seabios/bios-256k.bin} # the firmware vm-broker.py opens
opt=${RENDER_OPT:-/opt/fleet-render-vm}
golden_dir=${GOLDEN_DIR:-/var/lib/fleet-render-vm-golden}
releases=${VERIFIER_RELEASES:-/opt/fleet-design-verifier/releases}
current=${VERIFIER_CURRENT:-/opt/fleet-design-verifier/current}
version=$(jq -er '.coordinator.last | select(.state == "ok") | .version' "$state/pds18-state.json")
# The updater retains the signed stage of each release under renderer/<archive sha>/.
stage=
for dir in "$state"/renderer/*/; do
  [ -f "$dir/release.json" ] && [ "$(jq -r .version "$dir/release.json")" = "$version" ] && stage=${dir%/}
done
[ -n "$stage" ] || { echo "no signed stage for $version yet; the updater stages it on its next pass" >&2; exit 1; }
archive="$stage/fleet-$version-linux-amd64.tgz"
# Use the newest procedure: the signed archive carries this release's scripts. The signature is checked first.
if [ -z "${REPIN_STAGED:-}" ]; then
  node "$here/repin.mjs" --verify "$stage" ${RELEASE_KEY_FILE:-} >/dev/null
  tmp=$(mktemp -d /var/tmp/repin.XXXXXX)
  trap 'rm -rf "$tmp"' EXIT
  # Archive members may or may not carry a leading ./, so match by suffix.
  tar -xzf "$archive" -C "$tmp" --wildcards '*deploy/design-verifier/repin.sh' '*deploy/design-verifier/repin.mjs' \
    '*deploy/design-verifier/build-golden.sh' 2>/dev/null || true
  staged=$(find "$tmp" -name repin.mjs -print -quit)
  if [ -n "$staged" ] && [ -f "$(dirname "$staged")/repin.sh" ]; then
    set +e; REPIN_STAGED=1 sh "$(dirname "$staged")/repin.sh" "$@"; status=$?; exit "$status"
  fi
fi
golden=$golden_dir/$version.qcow2
# The pin hashes the golden the broker actually opens, never the cached build.
pin() { node "$here/repin.mjs" "$@" --stage "$stage" --golden "$opt/image.qcow2" --bios "$bios" --client-uid "$CLIENT_UID" \
  --public-key "$PUBLIC_KEY" --base-artifact "$BASE_ARTIFACT" ${PIN_PATHS:-}; }
# The pin is current only when the verifier also runs this release.
active() { pin --check && [ "$(readlink -f "$current")" = "$(readlink -f "$releases/v$version")" ]; }
if [ "$mode" = --check ]; then active; exit; fi
if active 2>/dev/null; then echo "pin is current for $version"; exit 0; fi
if systemctl is-active --quiet fleet-design-vm.service; then echo 'broker busy' >&2; exit 75; fi
# One transaction. The pin files are written last, after the release is extracted, installed and `current` is
# switched; a step that fails leaves `active` false, so --check and the timer report drift and retry.
rel=$releases/v$version
if [ ! -d "$rel" ]; then
  rm -rf "$rel.new"; mkdir -p "$rel.new"
  tar -xzf "$archive" -C "$rel.new" --no-same-owner
  mv -T "$rel.new" "$rel"
fi
FLEET_REPIN=1 sh "$rel/deploy/design-verifier/install.sh"
[ -f "$golden" ] || sh "$here/build-golden.sh" "$stage" "$BASE_IMAGE" "$golden"
install -m 0644 "$golden" "$opt/image.qcow2.new"
mv -f "$opt/image.qcow2.new" "$opt/image.qcow2"
pin
systemctl restart fleet-design-verifier.service
active
