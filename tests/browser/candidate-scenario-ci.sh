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
  printf 'batch T-FLT-1945\nrun_number %s\nrun_attempt %s\n' "$GITHUB_RUN_NUMBER" "$GITHUB_RUN_ATTEMPT" >> "$proof/provenance.txt"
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
trap 'sudo --non-interactive apparmor_parser -R "$profile"' EXIT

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
mkdir -p "$scratch/home" "$scratch/runtime"
go_modules=$(cd go && go env GOMODCACHE)
go_cache=$(cd go && go env GOCACHE)
cd "$product"
timeout --kill-after=10s 720s sudo --non-interactive unshare --net --pid --fork --kill-child --mount-proc bash -euc '
  ip link set lo up
  user=$1; path=$2; scratch=$3; chrome=$4; playwright=$5; candidate=$6; proof=$7
  shift 7
  scenario=$1; driver=$2; go_modules=$3; go_cache=$4
  exec runuser -u "$user" -- env -i "PATH=$path" "HOME=$scratch/home" "TMPDIR=$scratch/runtime" TZ=UTC LC_ALL=C.UTF-8 \
    "FLEET_APP_SHELL_CACHE=0" "CGO_ENABLED=0" "GOPROXY=off" "GOMODCACHE=$go_modules" "GOCACHE=$go_cache" \
    "FLEET_BROWSER_SMOKE_EXECUTABLE=$chrome" "FLEET_BROWSER_SMOKE_PLAYWRIGHT=$playwright" \
    "FLEET_BROWSER_CANDIDATE_SHA=$candidate" "FLEET_BROWSER_EVIDENCE_DIR=$proof" \
    "FLEET_F4_CANDIDATE_SHA=$candidate" "FLEET_F4_EVIDENCE_DIR=$proof" bash -eus -- "$scenario" "$driver" << "RUN_SCENARIO"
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
  "$scenario" "$driver_root" "$go_modules" "$go_cache" | tee "$proof/run.log"
