#!/usr/bin/env bash
set -euo pipefail
umask 077
export MIX_REPO=$1 MIX_OVERLAY=$1/tests/admission
work=$2
evidence=$3
export FLEET_BROWSER_EXECUTABLE=$4 FLEET_PLAYWRIGHT_MODULE=$5
head=$6
export MIX_WORK_SOURCE="$work/work.go" FLEET_REQUIRE_PG=1 GOPROXY=off GOENV=off GOTOOLCHAIN=local
export HOME="$work/home"
mkdir "$HOME"
cd "$MIX_REPO/go/coordinator"
[[ $(ip -o link show | cut -d: -f2 | xargs) == lo ]]
for mode in mixed single disabled; do
  export MIX_MODE=$mode MIX_ROOT="$work/$mode" TMPDIR="$work/$mode/controller"
  mkdir -p "$TMPDIR" "$MIX_ROOT"/{A,B,C}/tmp "$MIX_ROOT/tmp" "$evidence/$mode"
  cp "$work/boot-hash" "$MIX_ROOT/boot-hash"
  printf '%s\n' "$head" > "$MIX_ROOT/commit"
  ln "$work/executor" "$MIX_ROOT/executor"
  status=0
  timeout --signal=TERM --kill-after=20s 325s ../../scripts/check-scratch.sh --pg -- \
    "$work/coordinator" -test.run '^TestAdmissionMixed$' -test.v -test.timeout=300s \
    | tee "$evidence/$mode/fixture.log" || status=$?
  # Preserve only generated evidence. The fixture token, database files and
  # browser profiles must never be selected by the artifact upload.
  for file in events.ndjson meters.ndjson fence.ndjson wait.ndjson capacity.json \
      boot-hash commit drained A.work B.work C.work A.launch C.launch A.cgroup C.cgroup \
      A.end_ns C.busy C.heavy C.light.owner C.light.client C.light.post B.disconnected B.closed; do
    if [[ -f "$MIX_ROOT/$file" ]]; then
      cp "$MIX_ROOT/$file" "$evidence/$mode/$file"
    fi
  done
  [[ $status == 0 ]]
  grep -q '^--- PASS: TestAdmissionMixed ' "$evidence/$mode/fixture.log"
  [[ ! -e "$MIX_ROOT/fixture-only" ]]
  scopes=$(systemctl --user list-units 'fleet-run-*.scope' --no-legend --plain)
  leftovers=$(find "$MIX_ROOT" "$HOME" \( -name postmaster.pid -o -name 'fleet-check.*' -o -name 'fleet-browser-*' \))
  [[ -z $scopes && -z $leftovers ]]
  printf 'workerScopes=0\nscratchOrProfiles=0\n' > "$evidence/$mode/cleanup"
  python3 "$MIX_OVERLAY/verify.py" "$MIX_ROOT" "$mode" | tee "$evidence/$mode/result.json"
  (cd "$evidence/$mode"; sha256sum -- * > evidence.sha256)
done
