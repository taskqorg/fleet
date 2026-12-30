#!/usr/bin/env bash
set -euo pipefail

[[ $RUNNER_ENVIRONMENT == github-hosted && $RUNNER_OS == Linux && $GITHUB_JOB == acp && $EUID != 0 ]]
proof="$RUNNER_TEMP/fleet-acp-proof"
mkdir -m 0700 "$proof"
scratch=$(mktemp -d /tmp/fleet-acp.XXXXXX)
profile="$scratch/chromium.apparmor"
cleanup() {
  if [[ -f $profile ]]; then sudo apparmor_parser -R "$profile"; fi
  sudo rm -rf -- "$scratch"
}
trap cleanup EXIT

home="$scratch/home"
releases="$home/releases"
data="$home/.local/state/fleet/executor"
mkdir -m 0700 "$home"
mkdir -p "$releases/candidate" "$home/.config/fleet" "$home/.config/systemd/user" "$data/update" "$data/shell-guard"

repo=$(pwd -P)
head=$(git rev-parse HEAD)
printf 'candidate=%s run=%s attempt=%s job=%s\n' "$head" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" "$GITHUB_JOB" | tee "$proof/candidate.txt"
cd go
go build -o "$scratch/fleet-update" ./update
go build -o "$releases/candidate/fleet-executor" ./executor
jq -n --arg path "$repo/go/executor/zz_acp_browser_linux_test.go" --arg source "$repo/tests/browser/acp_linux.go.in" \
  '{Replace:{($path):$source}}' > "$scratch/overlay.json"
go test -c -overlay="$scratch/overlay.json" -o "$scratch/acp.test" ./executor

stage() {
  local tool=$1
  "$scratch/fleet-update" stage-candidate tool "$tool" "$releases" \
    "$(jq -ec --arg tool "$tool" '.targets["linux-amd64"][$tool]' ../config/tool-pins.json)"
}
node=$(stage node)
playwright=$(stage playwright)
chrome=$(stage chromium)
candidate="$releases/candidate/fleet-executor"
digest=$(sha256sum "$chrome")
digest=${digest%% *}
printf 'executor_sha256=%s\nchromium_sha256=%s\nprobe_sha256=%s\n' \
  "$(sha256sum "$candidate" | cut -d' ' -f1)" "$digest" "$(sha256sum "$scratch/acp.test" | cut -d' ' -f1)" |
  tee -a "$proof/candidate.txt"
sudo chown -R root:root "$releases"
sudo chmod -R go-w,a+rX "$releases"

if [[ ! -x /usr/bin/bwrap ]]; then
  sudo apt-get install -y -qq bubblewrap ||
    { sudo apt-get update -qq && sudo apt-get install -y -qq bubblewrap; }
fi
# Apply the existing Chromium user-namespace rule to this installed executable alone.
# Keep Ubuntu's bwrap policy and the host-wide user-namespace restriction in effect.
{
  printf 'abi <abi/4.0>,\ninclude <tunables/global>\n'
  printf 'profile "%s" flags=(unconfined) {\n' "$chrome"
  sed -n '/^  userns,$/p' ../deploy/infrastructure/fleet-browser-chrome.apparmor
  printf '  "%s" mr,\n}\n' "$chrome"
} > "$profile"
sudo apparmor_parser -r "$profile"
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
cgroup=$(systemd-run --user --scope --quiet --slice=fleetwork.slice --property=OOMPolicy=kill cat /proc/self/cgroup)
slice="/sys/fs/cgroup${cgroup#0::}"
slice=${slice%/*}
test "${slice##*/}" = fleetwork.slice

sudo unshare --net bash -euc '
  ip link set lo up
  exec runuser -u "$1" -- setpriv --no-new-privs env -i \
    "PATH=${2%/*}:/usr/bin:/bin" "HOME=$3" "TMPDIR=$4" "XDG_RUNTIME_DIR=$5" \
    "ACP_FIXTURE_EXECUTOR=$6" "ACP_FIXTURE_SLICE=$7" "ACP_FIXTURE_CHROME_SHA256=$8" \
    "FLEET_PLAYWRIGHT_MODULE=${9%/*}/index.js" "FLEET_BROWSER_EXECUTABLE=${10}" "ACP_FIXTURE_PEER=${11}" \
    GITHUB_ACTIONS=true RUNNER_ENVIRONMENT=github-hosted GITHUB_JOB=acp \
    systemd-run --user --scope --quiet --slice=fleetwork.slice --property=OOMPolicy=kill \
    "$4/acp.test" -test.run "^TestACPManagedChromium$" -test.v -test.timeout=165s
' bash "$USER" "$node" "$home" "$scratch" "$XDG_RUNTIME_DIR" "$candidate" "$slice" "$digest" "$playwright" "$chrome" "$repo/tests/browser/acp-peer.cjs" |
  tee "$proof/acp.log"
test "$(grep -c '^    .*ACP_CLEAN phase=' "$proof/acp.log")" = 2
grep -q '^--- PASS: TestACPManagedChromium ' "$proof/acp.log"
