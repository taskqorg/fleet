#!/usr/bin/env bash
set -euo pipefail
umask 077
[[ ${GITHUB_ACTIONS:-} == true && ${GITHUB_EVENT_NAME:-} == pull_request ]]
[[ ${FIXTURE_RUNNER:-} == github-hosted && $GITHUB_REPOSITORY == taskqorg/fleet ]]
[[ $(git rev-parse HEAD) == "$FIXTURE_HEAD" && $(id -u) != 0 ]]
[[ -z ${FLEET_EXECUTION_ID:-}${FLEET_HEAVY_CONTROL:-}${FLEET_HOST_SECRET_FILE:-} ]]
[[ $(systemd-detect-virt --vm) != none && $(stat -fc %T /sys/fs/cgroup) == cgroup2fs ]]
. /etc/os-release
[[ $ID:$VERSION_ID == ubuntu:24.04 ]]
repo=$(pwd -P)
work=$(mktemp -d /tmp/review-admission.XXXXXXXX)
evidence="$RUNNER_TEMP/reviewer-admission"
mkdir "$evidence"
exec > >(tee "$evidence/job.log") 2>&1
finish() {
  status=$?
  printf 'exit=%d\n' "$status" > "$evidence/job.exit"
  exit "$status"
}
trap finish EXIT
sudo apt-get install -y -qq bubblewrap || { sudo apt-get update -qq && sudo apt-get install -y -qq bubblewrap; }
# Use the same AppArmor preparation as ci.yml on this disposable VM.
sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
sudo loginctl enable-linger "$USER"
runtime="/run/user/$(id -u)"
export XDG_RUNTIME_DIR="$runtime" DBUS_SESSION_BUS_ADDRESS="unix:path=$runtime/bus"
test -S "$runtime/bus"
systemctl --user show -p Version
/usr/bin/bwrap --unshare-net --ro-bind / / -- /bin/true
pg=$(pg_config --bindir)
test -x "$pg/initdb"
export PATH="$pg:$PATH"
{
  printf 'head=%s\nrun=%s\nattempt=%s\nimage=%s %s\n' "$FIXTURE_HEAD" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" "${ImageOS:-}" "${ImageVersion:-}"
  uname -srmo
  go version
  bwrap --version
  initdb --version
  sha256sum /usr/bin/bwrap "$(command -v go)" "$pg/initdb" "$pg/postgres"
} > "$evidence/runtime"
# The overlay only adds orchestration entry points to the disposable binaries.
python3 - "$repo" "$work" <<'PY'
import json
import pathlib
import sys

repo, work = map(pathlib.Path, sys.argv[1:])
pairs = [("executor", "executor", "_linux"), ("coordinator", "coordinator", "_test")]
overlay = {}
for source, package, suffix in pairs:
    destination = repo / "go" / package / f"zz_review_admission{suffix}.go"
    assert not destination.exists()
    overlay[str(destination)] = str(repo / "tests/reviewer-admission" / f"{source}.go.in")
(work / "overlay.json").write_text(json.dumps({"Replace": overlay}))
PY
(
  cd go
  go mod download
  go build -mod=readonly -overlay="$work/overlay.json" -o "$work/executor" ./executor
  go test -mod=readonly -overlay="$work/overlay.json" -c -o "$work/coordinator" ./coordinator
)
modules="$(go env GOMODCACHE)/cache/download"
sha256sum "$work/executor" "$work/coordinator" > "$evidence/binaries.sha256"
mkdir "$work"/{home,tmp}
ln -s "$repo/tests/reviewer-admission/protocol.py" "$work/protocol-driver"
ln -s "$evidence" "$work/evidence"
outer=$(readlink /proc/self/ns/net)
sudo unshare --net bash -euc '
  test "$(readlink /proc/self/ns/net)" != "${10}"
  ip link set lo up
  test "$(ip -o link show | cut -d: -f2 | xargs)" = lo
  test -z "$(ip route show default)"
  test -z "$(ip -6 route show default)"
  readlink /proc/self/ns/net > "$4/network-namespace"
  exec runuser -u "$1" -- env -i PATH="$2" HOME="$3/home" TMPDIR="$3/tmp" LANG=C.UTF-8 \
    XDG_RUNTIME_DIR="$5" DBUS_SESSION_BUS_ADDRESS="unix:path=$5/bus" \
    GOPROXY=off GOSUMDB=off GOENV=off GOTOOLCHAIN=local FLEET_REQUIRE_PG=1 \
    FIXTURE_ROOT="$3" FIXTURE_EVIDENCE="$4" FIXTURE_REPO="$6" FIXTURE_HEAD="$7" FIXTURE_MODULES="$8" \
    bash "$6/tests/reviewer-admission/guest.sh"
' bash "$USER" "$PATH" "$work" "$evidence" "$runtime" "$repo" "$FIXTURE_HEAD" "$modules" unused "$outer"
