#!/usr/bin/env bash
# T-FLT-1888. The guest must be disposable. Only bootstrap and artifact
# transfer use the job network. The experiment itself has loopback only.
set -euo pipefail
umask 077

: "${WAIT_HEAD:?exact candidate SHA required}" "${WAIT_RUNNER:?runner environment required}"
[[ ${GITHUB_ACTIONS:-} == true && ${GITHUB_REPOSITORY:-} == taskqorg/fleet && $WAIT_RUNNER == github-hosted ]]
[[ $(git rev-parse HEAD) == "$WAIT_HEAD" && $(id -u) != 0 ]]
[[ -z ${FLEET_EXECUTION_ID:-}${FLEET_HEAVY_CONTROL:-}${FLEET_HOST_SECRET_FILE:-} ]]
. /etc/os-release
[[ $ID:$VERSION_ID == ubuntu:24.04 && $(stat -fc %T /sys/fs/cgroup) == cgroup2fs ]]
virtualization=$(systemd-detect-virt --vm)
[[ $virtualization != none ]]
sudo -n true
pg=$(pg_config --bindir)
test -x "$pg/initdb"
command -v node jq ip
export XDG_RUNTIME_DIR="/run/user/$(id -u)"
export DBUS_SESSION_BUS_ADDRESS="unix:path=$XDG_RUNTIME_DIR/bus"
sudo -n loginctl enable-linger "$USER"
[[ -S $XDG_RUNTIME_DIR/bus && -O $XDG_RUNTIME_DIR ]]
[[ -z $(systemctl --user list-units 'fleet*.service' 'fleet*.scope' 'fleetwork.slice' --no-legend --plain) ]]
if [[ ${1:-} == readiness ]]; then
  node --check tests/trial/admission-wait.ts
  sudo -n unshare --net sh -ec 'ip link set lo up; test "$(ip -o link show | cut -d: -f2 | xargs)" = lo'
  systemd-run --user --scope --quiet --slice=wait-readiness.slice --property=OOMPolicy=kill bash -ec '
    path=$(sed -n "s/^0:://p" /proc/self/cgroup)
    test "$(cat "/sys/fs/cgroup$path/memory.oom.group")" = 1
  '
  exit
fi
mode=${1:-}
[[ $mode == short || $mode == observe ]]
rules_tick=
if [[ $mode == short ]]; then rules_tick=1000; fi

repo=$(pwd -P)
evidence="$RUNNER_TEMP/admission-wait-evidence"
mkdir "$evidence"
exec > >(tee "$evidence/job.log") 2>&1
work=$(mktemp -d /tmp/fleet-wait.XXXXXXXX)
export PATH="$pg:$PATH"
slice_unit="$XDG_RUNTIME_DIR/systemd/user/fleetwork.slice"
[[ ! -e $slice_unit ]]

cleanup() {
  local result=$?
  trap - EXIT
  local scopes pg_stopped=yes
  scopes=$(systemctl --user list-units 'fleet-run-*.scope' --no-legend --plain) || result=1
  if [[ -n $scopes ]]; then
    printf '%s\n' "$scopes"
    systemctl --user stop fleetwork.slice || true
    result=1
  fi
  if [[ -f "$work/pg/postmaster.pid" ]]; then
    pg_ctl -D "$work/pg" -m immediate -w -t 15 stop || pg_stopped=no
  fi
  systemctl --user stop fleetwork.slice || result=1
  rm -f "$slice_unit"
  systemctl --user daemon-reload || result=1
  if [[ $pg_stopped == yes && ! -f "$work/pg/postmaster.pid" ]]; then rm -rf "$work"; else result=1; fi
  printf 'utc=%s\nexit=%s\nscopesBeforeStop=%s\npostgresStopped=%s\n' "$(date -u +%FT%TZ)" "$result" \
    "$([[ -z $scopes ]] && echo empty || echo found)" "$pg_stopped" > "$evidence/cleanup"
  (cd "$evidence"; for file in *; do [[ $file == job.log || $file == evidence.sha256 ]] || sha256sum -- "$file"; done) > "$evidence/evidence.sha256"
  exit "$result"
}
trap cleanup EXIT
trap 'exit 143' TERM
mkdir -p "$(dirname "$slice_unit")"
printf '[Slice]\nMemoryAccounting=yes\nMemoryMax=1G\n' > "$slice_unit"
systemctl --user daemon-reload
systemctl --user start fleetwork.slice
systemctl --user show fleetwork.slice -p ControlGroup -p MemoryMax -p MemoryHigh

mkdir "$work/home" "$work/tmp"
{
  printf 'candidate=%s\nrunner=%s\nrun=%s\nattempt=%s\nimage=%s %s\nvirtualization=%s\nmode=%s\n' "$WAIT_HEAD" "$WAIT_RUNNER" \
    "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" "${ImageOS:-}" "${ImageVersion:-}" "$virtualization" "$mode"
  date -u +%FT%TZ
  uname -srmo
  go version
  node --version
  initdb --version
  systemctl --version
  cat /sys/fs/cgroup/cgroup.controllers
} | tee "$evidence/runtime"

(
  cd go
  CGO_ENABLED=0 go build -mod=readonly -o bin/fleet-coordinator ./coordinator
  CGO_ENABLED=0 go build -mod=readonly -o bin/fleet-executor ./executor
)
sha256sum go/bin/fleet-{coordinator,executor} | tee "$evidence/binaries.sha256"
outer=$(readlink /proc/self/ns/net)
sudo -n unshare --net bash -euc '
  inner=$(readlink /proc/self/ns/net)
  [[ $inner != "$1" ]]
  ip link set lo up
  [[ $(ip -o link show | cut -d: -f2 | xargs) == lo ]]
  [[ -z $(ip route show default) && -z $(ip -6 route show default) ]]
  printf "outer=%s\ninner=%s\n" "$1" "$inner" > "$7/network"
  ip -o link show >> "$7/network"
  exec runuser -u "$2" -- env -i PATH="$3" HOME="$4/home" TMPDIR="$4/tmp" LANG=C.UTF-8 \
    XDG_RUNTIME_DIR="$5" DBUS_SESSION_BUS_ADDRESS="unix:path=$5/bus" \
    FLEET_TEST_PGDATA="$4/pg" GOPROXY=off GOENV=off GOTOOLCHAIN=local \
    WAIT_LOOPBACK_ONLY=1 WAIT_EVIDENCE="$7" WAIT_MODE="$8" FLEET_RULES_TICK_MS="$9" FLEET_TRIAL_VERBOSE=1 \
    node "$6/tests/trial/admission-wait.ts"
' bash "$outer" "$USER" "$PATH" "$work" "$XDG_RUNTIME_DIR" "$repo" "$evidence" "$mode" "$rules_tick"
