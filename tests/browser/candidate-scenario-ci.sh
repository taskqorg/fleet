#!/usr/bin/env bash
# Entry point for the two fixed candidate checks, after workflow admission.
set -euo pipefail
[[ "${GITHUB_REPOSITORY:-}" == taskqorg/fleet && "${GITHUB_REF:-}" == refs/heads/main ]]
case "${GITHUB_EVENT_NAME:-}" in
  workflow_dispatch) ;;
  push) [[ "${GITHUB_RUN_ATTEMPT:-}" == 1 ]] ;;
  *) exit 2 ;;
esac
[[ "$(git rev-parse HEAD)" == "$GITHUB_SHA" ]]
[[ "${RUNNER_OS:-}" == Linux && "$(uname -m)" == x86_64 ]]
if [[ "$#" != 1 ]]; then exit 2; fi
scenario=$1
case "$scenario" in
  questions-native-return)
    pull=3637
    candidate=e55656d568665909ec35f63e42256ff1f768665e
    ;;
  atlas-fixed-view)
    pull=3641
    candidate=5f10e795b5d566dde2c169329db14947925e3b50
    ;;
  *) exit 2 ;;
esac

driver_root=$(pwd -P)
scratch=$(mktemp -d "$RUNNER_TEMP/fleet-candidate-browser.XXXXXX")
product="$scratch/product"
proof="$RUNNER_TEMP/fleet-candidate-browser-proof"
mkdir -p "$product" "$proof"
printf 'scenario %s\nworkflow %s\npull %s\nexpected_candidate %s\n' "$scenario" "$(git rev-parse HEAD)" "$pull" "$candidate" > "$proof/provenance.txt"
if [[ "$GITHUB_EVENT_NAME" == push ]]; then
  batch=T-FLT-1945
  if [[ -f .github/ci-requests/t1945-browser-selectors82.json ]]; then
    batch=T-FLT-1945-selectors82
  elif [[ -f .github/ci-requests/t1945-browser-recovery80.json ]]; then
    batch=T-FLT-1945-recovery80
  fi
  printf 'batch %s\nrun_number %s\nrun_attempt %s\n' "$batch" "$GITHUB_RUN_NUMBER" "$GITHUB_RUN_ATTEMPT" >> "$proof/provenance.txt"
fi
git fetch --no-tags --depth=1 origin "refs/pull/$pull/head"
observed=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
printf 'observed_candidate %s\n' "$observed" >> "$proof/provenance.txt"
if [[ "$observed" != "$candidate" ]]; then
  echo "Candidate pull request head changed. The reviewed pin must be updated before running this scenario." >&2
  exit 1
fi
git archive "$candidate" | tar -xf - -C "$product"

(
  cd go
  go build -mod=readonly -o "$scratch/fleet-update" ./update
)
update="$scratch/fleet-update"
playwright=$("$update" stage-candidate tool playwright "$scratch/browsers" "$(jq -ec '.targets["linux-amd64"].playwright' config/tool-pins.json)")
full=$("$update" stage-candidate tool chromium "$scratch/browsers/full" "$(jq -ec . tests/browser/full-chrome-pin.json)")
sha256sum "$full" "${playwright%/*}/index.js" >> "$proof/provenance.txt"
profile="$scratch/fleet-candidate-chrome.apparmor"
{
  printf 'abi <abi/4.0>,\ninclude <tunables/global>\n'
  printf 'profile "%s" flags=(unconfined) {\n' "$full"
  sed -n '/^  userns,$/p' deploy/infrastructure/fleet-browser-chrome-full.apparmor
  printf '  "%s" mr,\n}\n' "$full"
} > "$profile"
sudo --non-interactive apparmor_parser -r "$profile"
runtime=
cleanup() {
  local status=$?
  if [[ -n "$runtime" ]]; then
    if rm -r --one-file-system -- "$runtime" && [[ ! -e "$runtime" && ! -L "$runtime" ]]; then
      printf '%s\n' 'CI Chrome private TMPDIR removed' >> "$proof/run.log" || status=1
    else
      printf '%s\n' 'CI Chrome private TMPDIR cleanup failed' >&2
      status=1
    fi
  fi
  if ! sudo --non-interactive apparmor_parser -R "$profile"; then
    status=1
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
# Atlas resolves TMPDIR and requires disk-backed scratch with at least 8 GiB free.
runtime_base=$(realpath -e -- "$RUNNER_TEMP")
runtime=$(mktemp -d "$runtime_base/f.XXXXXX")

(
  cd "$product"
  pnpm install --frozen-lockfile --ignore-scripts
  if [[ "$scenario" == atlas-fixed-view ]]; then
    cd go
    go mod download
  fi
)
if [[ "$scenario" == atlas-fixed-view ]]; then
  # Copy the reviewed fixture into the disposable product tree to resolve its fixture imports.
  cp "$driver_root/tests/ui/atlas-f4.ts" "$product/tests/ui/atlas-f4.ts"
fi

# Candidate builds and scenarios get only loopback and a private process tree.
mkdir -p "$scratch/home"
go_modules=$(cd go && go env GOMODCACHE)
go_cache=$(cd go && go env GOCACHE)
cd "$product"
timeout --kill-after=10s 720s sudo --non-interactive unshare --net --pid --fork --kill-child --mount-proc bash -euc '
  ip link set lo up
  user=$1; path=$2; scratch=$3; chrome=$4; playwright=$5; candidate=$6; proof=$7
  shift 7
  scenario=$1; driver=$2; go_modules=$3; go_cache=$4; runtime=$5
  exec runuser -u "$user" -- env -i "PATH=$path" "HOME=$scratch/home" "TMPDIR=$runtime" TZ=UTC LC_ALL=C.UTF-8 \
    "FLEET_APP_SHELL_CACHE=0" "CGO_ENABLED=0" "GOPROXY=off" "GOMODCACHE=$go_modules" "GOCACHE=$go_cache" \
    "FLEET_BROWSER_SMOKE_EXECUTABLE=$chrome" "FLEET_BROWSER_SMOKE_PLAYWRIGHT=$playwright" \
    "FLEET_BROWSER_CANDIDATE_SHA=$candidate" "FLEET_BROWSER_EVIDENCE_DIR=$proof" \
    "FLEET_F4_CANDIDATE_SHA=$candidate" "FLEET_F4_EVIDENCE_DIR=$proof" bash -eus -- "$scenario" "$driver" << "RUN_SCENARIO"
# Check a Chrome-shaped Unix socket as the actual run user before starting a browser.
python3 - "$1" << "CHECK_SOCKET"
import os
import socket
import sys
import tempfile

# Questions uses a six-character Node suffix; check-scratch uses eight.
child = {
    "questions-native-return": "questions-native-XXXXXX",
    "atlas-fixed-view": "fleet-check.XXXXXXXX",
}[sys.argv[1]]
runtime = os.path.realpath(os.environ["TMPDIR"], strict=True)
if runtime != os.environ["TMPDIR"]:
    sys.exit("CI Chrome TMPDIR must be resolved before the scenario")
parent = os.path.join(runtime, child)
os.mkdir(parent)
try:
    # Allow eight suffix characters and a leading dot in the Chrome directory.
    with tempfile.TemporaryDirectory(prefix=".org.chromium.Chromium.", dir=parent) as directory:
        path = os.path.join(directory, "SingletonSocket")
        size = len(os.fsencode(path))
        print(f"CI Chrome socket path: {size} bytes ({sys.argv[1]}) under {runtime}", flush=True)
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as probe:
            probe.bind(path)
finally:
    os.rmdir(parent)
print("CI Chrome singleton socket preflight passed")
CHECK_SOCKET

pnpm run app:bundle
case "$1" in
  atlas-fixed-view)
    (
      cd go
      mkdir -p bin
      go build -mod=readonly -o bin/fleet-coordinator ./coordinator
    )
    exec bash "$2/scripts/check-scratch.sh" --pg -- node tests/ui/atlas-f4.ts
    ;;
  questions-native-return)
    exec node "$2/tests/browser/questions-native-return.mjs"
    ;;
esac
RUN_SCENARIO
' bash "$(id -un)" "$PATH" "$scratch" "$full" "${playwright%/*}/index.js" "$candidate" "$proof" \
  "$scenario" "$driver_root" "$go_modules" "$go_cache" "$runtime" | tee "$proof/run.log"
