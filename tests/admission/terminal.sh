#!/usr/bin/env bash
set -euo pipefail
umask 077

[[ $GITHUB_ACTIONS == true && $GITHUB_EVENT_NAME == pull_request && $MIX_RUNNER_ENVIRONMENT == github-hosted ]]
[[ $(git rev-parse HEAD) == "$MIX_PR_HEAD" ]]
repo=$(pwd -P)
evidence="$RUNNER_TEMP/admission-evidence"
mkdir "$evidence"
work=$(mktemp -d /tmp/fleet-terminal.XXXXXX)
base=$(git merge-base "$MIX_BASE" "$MIX_PR_HEAD")
git worktree add --detach "$work/base" "$base"
export XDG_RUNTIME_DIR="/run/user/$(id -u)"
export DBUS_SESSION_BUS_ADDRESS="unix:path=$XDG_RUNTIME_DIR/bus"
sudo loginctl enable-linger "$USER"
systemctl --user show -p Version
[[ -S "$XDG_RUNTIME_DIR/bus" && -O "$XDG_RUNTIME_DIR" ]]
export PATH="$(pg_config --bindir):$PATH"

for arm in base head; do
  source="$repo"
  if [[ $arm == base ]]; then source="$work/base"; fi
  root="$work/$arm-run"
  mkdir -p "$root"/{A,C}/tmp "$root"/{tmp,home,controller} "$evidence/$arm"
  git -C "$source" rev-parse HEAD | tee "$evidence/$arm/commit"
  python3 "$repo/tests/admission/overlay.py" "$source" "$root" "$repo/tests/admission"
  (
    cd "$source/go"
    go build -mod=readonly -overlay="$root/overlay.json" -o "$root/executor" ./executor
    go test -mod=readonly -overlay="$root/overlay.json" -c -o "$root/coordinator" ./coordinator
  )
  status=0
  sudo unshare --net bash -euc '
    ip link set lo up
    test "$(ip -o link show | cut -d: -f2 | xargs)" = lo
    cd "$4/go/coordinator"
    exec runuser -u "$1" -- env -i PATH="$2" LANG=C.UTF-8 HOME="$5/home" TMPDIR="$5/controller" \
      XDG_RUNTIME_DIR="$3" DBUS_SESSION_BUS_ADDRESS="unix:path=$3/bus" \
      MIX_REPO="$4" MIX_ROOT="$5" MIX_MODE=terminal MIX_ARM="$6" FLEET_REQUIRE_PG=1 \
      ../../scripts/check-scratch.sh --pg -- "$5/coordinator" -test.run "^TestAdmissionMixed$" -test.v -test.timeout=120s
  ' bash "$USER" "$PATH" "$XDG_RUNTIME_DIR" "$source" "$root" "$arm" | tee "$evidence/$arm/fixture.log" || status=$?
  if [[ -f "$root/events.ndjson" ]]; then cp "$root/events.ndjson" "$evidence/$arm/events.ndjson"; fi
  [[ $status == 0 && ! -e "$root/fixture-only" ]]
  grep -q '^--- PASS: TestAdmissionMixed ' "$evidence/$arm/fixture.log"
  grep -E 'control [AC]:|journal:|stored:|cross-execution read:' "$evidence/$arm/fixture.log" >> "$GITHUB_STEP_SUMMARY"
done
