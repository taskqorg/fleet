#!/bin/sh
# Re-pin the protected design-verifier VM to the deployed Fleet release. One command, run as root on PDS18:
#   repin.sh           stage the release, its golden and pin files, then drain the broker and swap them in at once
#   repin.sh --check   write nothing; exit 1 when the pin or the active golden differs from the deployed release
#   repin.sh --check-env   validate repin.env against the installed pin; writes nothing
# Exit 75: another re-pin runs, or a broker job outlived the drain wait; the timer tries again. Each drain wait that
# times out is counted in /etc/fleet-render-vm/repin-blocked.json; the coordinator raises a Problem from it.
# Config, set once: /etc/fleet-render-vm/repin.env (CLIENT_UID, PUBLIC_KEY; optional BASE_IMAGE, BIOS and STATE).
# BASE_IMAGE is the golden a new golden is built from; it defaults to the golden the broker opens (the previous one).
# The runtime.json that is pinned is the one inside the pinned golden (an installed renderer at RUNTIME_DIR only replaces it when a golden is built).
# Nothing in it names a release: the base bundle, golden and every digest come from the signed release itself.
# Paths below can be overridden for tests.
set -eu
here=$(cd "$(dirname "$0")" && pwd -P)
mode=${1:-}
repin_env=${REPIN_ENV:-/etc/fleet-render-vm/repin.env}
unset CLIENT_UID PUBLIC_KEY BASE_IMAGE # only repin.env sets them, never the inherited environment
if [ "$mode" = --check-env ] && [ ! -r "$repin_env" ]; then echo "repin.env: $repin_env is missing or unreadable" >&2; exit 1; fi
if [ -r "$repin_env" ]; then . "$repin_env"; fi
# repin.sh --check-env: validate repin.env against the installed pin (capture.json) and exit; writes nothing.
if [ "$mode" = --check-env ]; then
  bad=0
  case "${CLIENT_UID:-}" in ''|*[!0-9]*|0) echo "repin.env: CLIENT_UID must be a positive integer, got '${CLIENT_UID:-}'" >&2; bad=1 ;; esac
  printf '%s\n' "${PUBLIC_KEY:-}" | grep -Eq '^[0-9a-f]{64}$' || { echo "repin.env: PUBLIC_KEY must be 64 lowercase hex characters" >&2; bad=1; }
  if [ -n "${BASE_IMAGE:-}" ] && [ ! -f "$BASE_IMAGE" ]; then echo "repin.env: BASE_IMAGE $BASE_IMAGE does not exist (unset it to build from the golden the broker opens)" >&2; bad=1; fi
  pinned=${RENDER_BIN:-${RENDER_OPT:-/opt/fleet-render-vm}/bin}/capture.json
  if [ ! -f "$pinned" ]; then
    echo "repin.env: $pinned not found; the values cannot be compared with the hand pin" >&2; bad=1
  else
    uid=$(node -e 'console.log(JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")).clientUid)' "$pinned") || uid=
    key=$(node -e 'console.log(JSON.parse(require("fs").readFileSync(process.argv[1], "utf8")).publicKey)' "$pinned") || key=
    [ "${CLIENT_UID:-}" = "$uid" ] || { echo "repin.env: CLIENT_UID ${CLIENT_UID:-} differs from clientUid $uid in $pinned" >&2; bad=1; }
    [ "${PUBLIC_KEY:-}" = "$key" ] || { echo "repin.env: PUBLIC_KEY differs from publicKey in $pinned" >&2; bad=1; }
  fi
  [ "$bad" = 0 ] && echo "repin.env is valid"
  exit "$bad"
fi
: "${CLIENT_UID:?}" "${PUBLIC_KEY:?}"
state=${STATE:-/var/lib/fleet-update}
bios=${BIOS:-/usr/share/seabios/bios-256k.bin} # the firmware vm-broker.py opens
opt=${RENDER_OPT:-/opt/fleet-render-vm}
golden_dir=${GOLDEN_DIR:-/var/lib/fleet-render-vm-golden}
verifier=${FLEET_VERIFIER_BASE:-/opt/fleet-design-verifier} # install.sh reads the same variable
releases=$verifier/releases
etc=${ETC_RENDER:-/etc/fleet-render-vm}
bin=${RENDER_BIN:-$opt/bin}
vconf=${VERIFIER_ETC:-/etc/fleet-design-verifier}
current=$verifier/current
# The broker's state directory (its /state): the drain marker is ours, work/job-active is the broker's.
render_state=${RENDER_STATE:-/var/lib/fleet-render-vm}
lock=${REPIN_LOCK:-/run/fleet-design-repin.lock}
drain_wait=${DRAIN_WAIT:-300} # the longest the broker is drained in one run
hashes=${HASH_CACHE:-/var/cache/fleet-design-repin/hashes.json}
base_image=${BASE_IMAGE:-$opt/image.qcow2}
# The installed renderer's runtime, when there is one, replaces the golden's at build time. The pin always reads the runtime.json
# of the golden it pins, so a reused golden is never pinned with another runtime.
rtdir=${RUNTIME_DIR:-/opt/fleet-design-renderer/rootfs/opt/fleet-design-runtime}
rt_installed=; [ -f "$rtdir/runtime.json" ] && rt_installed=$rtdir
# Every tool this procedure runs, checked first so a missing one is named instead of failing a later step. JSON is
# read with node, which the verifier already ships; there is no jq on PDS18.
for tool in node tar gzip flock git install mktemp readlink sed systemctl; do
  command -v "$tool" >/dev/null 2>&1 || { echo "repin.sh needs $tool, which is not on PATH" >&2; exit 1; }
done
# field FILE a.b.c: one JSON string or number field; exit 1 when the file, the JSON or the field is missing.
field() { node -e 'const fs = require("fs"); let v; try { v = JSON.parse(fs.readFileSync(process.argv[1], "utf8")); } catch { process.exit(1); }
for (const k of process.argv[2].split(".")) v = v == null ? undefined : v[k];
if (typeof v !== "string" && typeof v !== "number") process.exit(1); console.log(v);' "$1" "$2"; }
# The updater records the last successfully deployed release, so a refused later release does not hide it.
version=$(cat "$state/deployed-version" 2>/dev/null) || version=
if [ -z "$version" ] && [ "$(field "$state/pds18-state.json" coordinator.last.state 2>/dev/null)" = ok ]; then
  version=$(field "$state/pds18-state.json" coordinator.last.version) || version=
fi
[ -n "$version" ] || { echo "no successfully deployed release recorded in $state (deployed-version, pds18-state.json)" >&2; exit 1; }
# The updater retains the signed stage of each release under renderer/<archive sha>/.
stage=
for dir in "$state"/renderer/*/; do
  [ -f "$dir/release.json" ] && [ "$(field "$dir/release.json" version)" = "$version" ] && stage=${dir%/}
done
[ -n "$stage" ] || { echo "no signed stage for $version yet; the updater stages it on its next pass" >&2; exit 1; }
archive="$stage/fleet-$version-linux-amd64.tgz"
# Use the newest procedure: the signed archive carries this release's scripts. The signature is checked first, then
# the three scripts are extracted exactly as the release build ships them (./deploy/design-verifier/...). A missing
# or unreadable member fails the run: there is no fallback to the scripts installed here.
member=./deploy/design-verifier
handed=
if [ "${REPIN_HANDOFF:-}" = "$here" ]; then
  handed=1
  # An installed copy never skips the signature check, whatever the environment says.
  installed=$(cd "$releases" 2>/dev/null && pwd -P) || installed=
  case "$here/" in "${installed:-/nonexistent}"/*) handed= ;; esac
fi
if [ -z "$handed" ]; then
  node "$here/repin.mjs" --verify "$stage" ${RELEASE_KEY_FILE:-} >/dev/null
  tmp=$(mktemp -d "${TMPDIR:-/var/tmp}/repin.XXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  tar -xzf "$archive" -C "$tmp" "$member/repin.sh" "$member/repin.mjs" "$member/build-golden.sh" ||
    { echo "signed release $version does not carry $member/repin.sh, repin.mjs and build-golden.sh" >&2; exit 1; }
  for f in repin.sh repin.mjs build-golden.sh; do
    [ -f "$tmp/$member/$f" ] || { echo "signed release $version lacks $member/$f" >&2; exit 1; }
  done
  handoff=$(cd "$tmp/$member" && pwd -P)
  # The handed-off copy skips this step only when it runs from the directory extracted here.
  set +e; REPIN_HANDOFF=$handoff sh "$handoff/repin.sh" "$@"; status=$?; exit "$status"
fi
rel=$releases/v$version
golden=$golden_dir/$version.qcow2
bundle=$rel/deploy/design-verifier/base.bundle
# A check may need to extract runtime.json and compute digests. Keep all derived
# files in disposable scratch so checking never changes the installed cache.
if [ "$mode" = --check ]; then
  installed_hashes=$hashes
  check_tmp=$(mktemp -d "${TMPDIR:-/var/tmp}/repin-check.XXXXXX")
  trap 'rm -rf "$check_tmp"' EXIT
  hashes=$check_tmp/hashes.json
  if [ -r "$installed_hashes" ]; then cp "$installed_hashes" "$hashes"; fi
fi
# runtime_json GOLDEN: the path of the runtime.json that GOLDEN runs with; a missing one is named with every path tried.
runtime_json() {
  sum=$(node "$here/repin.mjs" --sha "$1" "$hashes") || { echo "cannot read golden $1 for its runtime.json" >&2; return 1; }
  cached=$(dirname "$hashes")/runtime-$sum.json
  # A check can read the installed runtime cache without modifying it.
  if [ "$mode" = --check ]; then
    saved=$(dirname "$installed_hashes")/runtime-$sum.json
    if [ -f "$saved" ]; then echo "$saved"; return 0; fi
  fi
  if [ ! -f "$cached" ]; then
    mkdir -p "$(dirname "$cached")"
    sh "$here/build-golden.sh" --extract "$1" /opt/fleet-design-runtime/runtime.json "$cached.new" && mv -f "$cached.new" "$cached" || {
      rm -f "$cached.new"
      if [ -n "$rt_installed" ]; then
        echo "no renderer runtime.json: not at /opt/fleet-design-runtime/runtime.json inside golden $1 (the pinned runtime source; the installed renderer at $rtdir only replaces it when a golden is built)" >&2
      else
        echo "no renderer runtime.json: not at /opt/fleet-design-runtime/runtime.json inside golden $1 (the pinned runtime source), and not at $rtdir/runtime.json (no renderer is installed there)" >&2
      fi
      return 1
    }
  fi
  echo "$cached"
}
# pin GOLDEN ARGS...: repin.mjs against GOLDEN, measured with that golden's own runtime.json.
pin() { golden_arg=$1; shift; rtjson=$(runtime_json "$golden_arg") || return 1
  # PIN_PATHS (test overrides) comes first: repin.mjs takes the last value of an option, so it never replaces the measured golden or runtime.
  node "$here/repin.mjs" ${PIN_PATHS:-} --golden "$golden_arg" --runtime "$rtjson" --stage "$stage" --bios "$bios" --client-uid "$CLIENT_UID" --public-key "$PUBLIC_KEY" \
  --base-bundle "$bundle" --hash-cache "$hashes" --bin "$bin" --render "$etc" --verifier "$vconf" "$@"; }
# The pin is current only when the verifier also runs this release. It hashes the golden the broker actually opens.
# The marker is written after the restart, so a failed restart is drift too.
active() { pin "$opt/image.qcow2" --check && [ "$(readlink -f "$current")" = "$(readlink -f "$rel")" ] &&
  [ "$(cat "$etc/repinned" 2>/dev/null)" = "$version" ]; }
if [ "$mode" = --check ]; then
  if active; then exit 0; else exit 1; fi
fi
drain=$render_state/repin-drain
blocked=$etc/repin-blocked.json
# One re-pin at a time: the kernel lock is released when its holder ends, however it ends.
mkdir -p "$(dirname "$lock")"
exec 9>"$lock"
# A drain marker whose re-pin is gone (killed between drain and lift) is stale: the lock is free, so nobody drains.
if [ -e "$drain" ] && flock -n 9; then
  echo "clearing the stale broker drain of re-pin $(cat "$drain" 2>/dev/null)" >&2
  rm -f "$drain"
fi
if active 2>/dev/null; then rm -f "$blocked"; echo "pin is current for $version"; exit 0; fi

flock -n 9 || { echo 'another re-pin is running' >&2; exit 75; }
drained=
next=$etc/repin.next
cleanup() { [ -z "$drained" ] || rm -f "$drain"; }
trap cleanup EXIT
# A stop (systemctl stop, timeout, Ctrl-C) lifts the drain too.
trap 'cleanup; exit 143' TERM
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 129' HUP

# A build with no installed renderer keeps the base golden's runtime: name it first, before anything is built. A cached golden
# or an installed renderer needs no runtime in the base.
if [ ! -f "$golden" ] && [ -z "$rt_installed" ]; then runtime_json "$base_image" >/dev/null || exit 1; fi
# Stage: nothing the broker, the verifier or the coordinator reads changes here. A failure leaves them as they were.
if [ ! -d "$rel" ]; then
  rm -rf "$rel.new"; mkdir -p "$rel.new"
  tar -xzf "$archive" -C "$rel.new" --no-same-owner
  mv -T "$rel.new" "$rel"
fi
[ -f "$bundle" ] || { echo "signed release $version carries no deploy/design-verifier/base.bundle" >&2; exit 1; }
build=
if [ -f "$rel/deploy/design-verifier/build-inputs.json" ]; then # generated by the release build
  build="--build-pins $rel/deploy/design-verifier/build-inputs.json"
fi
if [ ! -f "$golden" ]; then
  if [ -n "$rt_installed" ]; then RUNTIME_DIR=$rt_installed sh "$here/build-golden.sh" "$stage" "$base_image" "$golden"
  else env -u RUNTIME_DIR sh "$here/build-golden.sh" "$stage" "$base_image" "$golden"; fi
fi
# Staged copies sit next to their targets, so each swap below is a rename on the same filesystem.
install -m 0644 "$golden" "$opt/image.qcow2.next"
for f in vm-broker.py vm-preflight.py vm-capture.py vm-capture-host.py; do
  install -m 0644 "$stage/$f" "$bin/$f.next"
done
rm -rf "$next"; mkdir -p "$next"
pin "$opt/image.qcow2.next" $build --bin "$next" --render "$next" --verifier "$next" >/dev/null

# Drain: the broker admits no new job (the updater's probe included) and the running one finishes. The marker names
# this re-pin; it is drained for at most one bounded wait.
drained=1
printf '%s\n' "$$" >"$drain"
waited=0
while [ -e "$render_state/work/job-active" ] && systemctl is-active --quiet fleet-design-vm.service; do
  if [ "$waited" -ge "$drain_wait" ]; then
    since=$(sed -n 's/.*"since":\([0-9]*\).*/\1/p' "$blocked" 2>/dev/null) || since=
    runs=$(sed -n 's/.*"runs":\([0-9]*\).*/\1/p' "$blocked" 2>/dev/null) || runs=
    printf '{"version":"%s","since":%s,"runs":%s}\n' "$version" "${since:-$(date +%s)}" "$((${runs:-0} + 1))" >"$blocked.new"
    mv -f "$blocked.new" "$blocked"
    echo "a broker job is still running after ${drain_wait}s; the timer retries" >&2
    exit 75
  fi
  sleep 2; waited=$((waited + 2))
done

# The release pinned before this swap is kept for rollback. The first re-pin over a hand pin has no marker: the
# pinned release is then the one `current` runs (or the coordinator's installation names).
before=$(cat "$etc/repinned" 2>/dev/null) || before=
if [ -z "$before" ]; then
  link=$(readlink -f "$current" 2>/dev/null) || link=
  case "${link##*/}" in v*) before=${link##*/v} ;; esac
fi
[ -n "$before" ] || before=$(field "$etc/capture-installation.json" producer.version 2>/dev/null) || before=
if [ -n "$before" ] && [ "$before" != "$version" ]; then printf '%s' "$before" >"$etc/repin-previous"; fi
# Swap. `current` switches first (install.sh); the pin files follow the golden and broker files, the coordinator's
# installation file last, then the idle broker and the verifier restart and the marker records the release.
FLEET_REPIN=1 sh "$rel/deploy/design-verifier/install.sh"
for f in vm-broker.py vm-preflight.py vm-capture.py vm-capture-host.py; do mv -f "$bin/$f.next" "$bin/$f"; done
mv -f "$opt/image.qcow2.next" "$opt/image.qcow2"
rm -f "$etc/repinned"
mkdir -p "$vconf"
mv -f "$next/launch.json" "$bin/launch.json"
mv -f "$next/capture.json" "$bin/capture.json"
mv -f "$next/image.env" "$etc/image.env"
mv -f "$next/vm-backend.json" "$vconf/vm-backend.json"
mv -f "$next/capture-installation.json" "$etc/capture-installation.json"
rmdir "$next"
systemctl restart fleet-design-vm.service fleet-design-verifier.service
printf '%s' "$version" >"$etc/repinned"
rm -f "$drain" "$blocked"
drained=

# Prune, still under the lock: keep the release and golden of `current` and of the previous pin. A golden is also kept
# while it is the one the broker opens or the one launch.json pins (by digest); nothing else references them.
previous=$(cat "$etc/repin-previous" 2>/dev/null) || previous=
in_use=$(readlink -f "$current")
for dir in "$releases"/v*; do
  [ -d "$dir" ] || continue
  name=${dir##*/}
  if [ "$(readlink -f "$dir")" = "$in_use" ] || [ "$name" = "v$version" ] || [ "$name" = "v$previous" ]; then continue; fi
  echo "pruning release $name" >&2
  rm -rf "$dir"
done
pinned=$(sed -n 's/.*"goldenSha256":"\([0-9a-f]*\)".*/\1/p' "$bin/launch.json")
for g in "$golden_dir"/*.qcow2; do
  [ -f "$g" ] || continue
  name=${g##*/}
  if [ "$name" = "$version.qcow2" ] || [ "$name" = "$previous.qcow2" ] || [ "$g" -ef "$opt/image.qcow2" ]; then continue; fi
  if [ -z "$pinned" ] || [ "$(node "$here/repin.mjs" --sha "$g" "$hashes")" = "$pinned" ]; then continue; fi
  echo "pruning golden $name" >&2
  rm -f "$g"
done
active
