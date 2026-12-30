#!/usr/bin/env bash
set -euo pipefail
umask 077

[[ ${GITHUB_ACTIONS:-} == true && ${GITHUB_EVENT_NAME:-} == pull_request && ${MIX_RUNNER_ENVIRONMENT:-} == github-hosted ]]
[[ $(git rev-parse HEAD) == "$MIX_PR_HEAD" ]]
[[ -z ${FLEET_EXECUTION_ID:-}${FLEET_HEAVY_CONTROL:-}${FLEET_HOST_SECRET_FILE:-} ]]
repo=$(pwd -P)
fixture="$repo/tests/admission"
evidence="$RUNNER_TEMP/admission-evidence"
mkdir "$evidence"
exec > >(tee "$evidence/job.log") 2>&1
work=$(mktemp -d /tmp/adm.XXXXXXXX)
profile="$work/browser.apparmor"
profile_loaded=false
finish() {
  local result=$?
  if $profile_loaded; then
    sudo apparmor_parser -R "$profile" || result=1
  fi
  printf 'exit=%s\n' "$result" > "$evidence/job.exit"
  exit "$result"
}
trap finish EXIT
export XDG_RUNTIME_DIR="/run/user/$(id -u)"
export DBUS_SESSION_BUS_ADDRESS="unix:path=$XDG_RUNTIME_DIR/bus"
sudo loginctl enable-linger "$USER"
systemctl --user show -p Version
[[ -S $XDG_RUNTIME_DIR/bus && -O $XDG_RUNTIME_DIR ]]
[[ -z $(systemctl --user list-units 'fleet*.service' 'fleet*.scope' --no-legend --plain) ]]
pg=$(pg_config --bindir)
test -x "$pg/initdb"
export PATH="$pg:$PATH"
{
  printf 'head=%s\nrun=%s\nattempt=%s\nimage=%s %s\nvirtualization=%s\n' "$MIX_PR_HEAD" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" "${ImageOS:-}" "${ImageVersion:-}" "$(systemd-detect-virt --vm)"
  uname -srmo
  go version
  node --version
  initdb --version
  cat /sys/fs/cgroup/cgroup.controllers
} | tee "$evidence/runtime"
python3 "$fixture/overlay.py" "$repo" "$work"
cp "$fixture/work.go.in" "$work/work.go"
(
  cd go
  go build -mod=readonly -o "$work/fleet-update" ./update
  pin() { jq -ec --arg tool "$1" '.targets["linux-amd64"][$tool]' ../config/tool-pins.json; }
  chrome=$("$work/fleet-update" stage-candidate tool chromium "$work/tools" "$(pin chromium)")
  playwright=$("$work/fleet-update" stage-candidate tool playwright "$work/tools" "$(pin playwright)")
  printf '%s\n' "$chrome" "$playwright" > "$work/tools.paths"
  jq -e '.targets["linux-amd64"] | {chromium, playwright}' ../config/tool-pins.json > "$evidence/tool-pins.json"
  go build -mod=readonly -overlay="$work/overlay.json" -o "$work/executor" ./executor
  go test -mod=readonly -overlay="$work/overlay.json" -c -o "$work/coordinator" ./coordinator
)
mapfile -t tools < "$work/tools.paths"
chrome=${tools[0]}
playwright=${tools[1]}
{
  printf 'abi <abi/4.0>,\ninclude <tunables/global>\nprofile "%s" flags=(unconfined) {\n' "$chrome"
  sed -n '/^  userns,$/p' deploy/infrastructure/fleet-browser-chrome.apparmor
  printf '  "%s" mr,\n}\n' "$chrome"
} > "$profile"
sudo apparmor_parser -r "$profile"
profile_loaded=true
(cd "$work"; sha256sum executor coordinator) > "$evidence/binaries.sha256"
sha256sum /proc/sys/kernel/random/boot_id | cut -d' ' -f1 > "$work/boot-hash"
# There is no network interface in the fixture namespace other than loopback.
# Its user manager attaches scopes to these processes without launching them.
outer_net=$(readlink /proc/self/ns/net)
sudo unshare --net bash -euc '
  test "$(readlink /proc/self/ns/net)" != "${10}"
  ip link set lo up
  test "$(ip -o link show | cut -d: -f2 | xargs)" = lo
  test -z "$(ip route show default)"
  test -z "$(ip -6 route show default)"
  exec runuser -u "$1" -- env -i PATH="$2" LANG=C.UTF-8 \
    XDG_RUNTIME_DIR="$3" DBUS_SESSION_BUS_ADDRESS="unix:path=$3/bus" \
    bash "$4/tests/admission/guest.sh" "$4" "$5" "$6" "$7" "$8" "$9"
' bash "$USER" "$PATH" "$XDG_RUNTIME_DIR" "$repo" "$work" "$evidence" "$chrome" "${playwright%/*}/index.js" "$MIX_PR_HEAD" "$outer_net"
