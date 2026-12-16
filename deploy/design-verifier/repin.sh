#!/bin/sh
# Re-pin the protected design-verifier VM to the deployed Fleet release. One command, run as root on PDS18:
#   repin.sh           build the golden when missing, write the five pin files, restart the verifier
#   repin.sh --check   write nothing; exit 1 when the pin differs from the deployed release
# Exit 75: the broker is busy; the timer tries again. Config: /etc/fleet-render-vm/repin.env (CLIENT_UID, PUBLIC_KEY,
# BASE_ARTIFACT, BASE_IMAGE, optional BIOS and STATE).
set -eu
here=$(cd "$(dirname "$0")" && pwd -P)
mode=${1:-}
[ -r /etc/fleet-render-vm/repin.env ] && . /etc/fleet-render-vm/repin.env
: "${CLIENT_UID:?}" "${PUBLIC_KEY:?}" "${BASE_ARTIFACT:?}" "${BASE_IMAGE:?}"
state=${STATE:-/var/lib/fleet-update}
bios=${BIOS:-/usr/share/OVMF/OVMF_CODE.fd}
version=$(jq -er '.coordinator.last | select(.state == "ok") | .version' "$state/pds18-state.json")
# The updater retains the signed stage of each release under renderer/<archive sha>/.
stage=
for dir in "$state"/renderer/*/; do
  [ -f "$dir/release.json" ] && [ "$(jq -r .version "$dir/release.json")" = "$version" ] && stage=${dir%/}
done
[ -n "$stage" ] || { echo "no signed stage for $version yet; the updater stages it on its next pass" >&2; exit 1; }
# Use the newest procedure: the signed archive carries this release's scripts. The signature is checked first.
if [ -z "${REPIN_STAGED:-}" ]; then
  node "$here/repin.mjs" --verify "$stage" >/dev/null
  tmp=$(mktemp -d /var/tmp/repin.XXXXXX)
  trap 'rm -rf "$tmp"' EXIT
  tar -xzf "$stage/fleet-$version-linux-amd64.tgz" -C "$tmp" --strip-components=3 \
    deploy/design-verifier/repin.sh deploy/design-verifier/repin.mjs deploy/design-verifier/build-golden.sh 2>/dev/null || true
  if [ -f "$tmp/repin.mjs" ] && [ -f "$tmp/repin.sh" ]; then
    set +e; REPIN_STAGED=1 sh "$tmp/repin.sh" "$@"; status=$?; exit "$status"
  fi
fi
golden=/var/lib/fleet-render-vm-golden/$version.qcow2
pin() { node "$here/repin.mjs" "$@" --stage "$stage" --golden "$golden" --bios "$bios" --client-uid "$CLIENT_UID" \
  --public-key "$PUBLIC_KEY" --base-artifact "$BASE_ARTIFACT"; }
if [ "$mode" = --check ]; then
  [ -f "$golden" ] || { echo "no golden for $version" >&2; exit 1; }
  pin --check; exit
fi
if pin --check 2>/dev/null; then echo "pin is current for $version"; exit 0; fi
if systemctl is-active --quiet fleet-design-vm.service; then echo 'broker busy' >&2; exit 75; fi
[ -f "$golden" ] || sh "$here/build-golden.sh" "$stage" "$BASE_IMAGE" "$golden"
install -m 0644 "$golden" /opt/fleet-render-vm/image.qcow2.new
mv -f /opt/fleet-render-vm/image.qcow2.new /opt/fleet-render-vm/image.qcow2
pin
systemctl try-restart fleet-design-verifier.service
pin --check
