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
retain() {
  local test_exit=$1 scopes leftovers inspected=ok state
  scopes=$(systemctl --user list-units 'fleet-run-*.scope' --no-legend --plain) || inspected=unknown
  leftovers=$(find "$MIX_ROOT" "$HOME" \( -name postmaster.pid -o -name 'fleet-check.*' -o -name 'fleet-browser-*' \)) || inspected=unknown
  {
    printf 'inspection=%s\nfixtureExit=%s\n' "$inspected" "$test_exit"
    printf 'scopes=%s\nleftovers=%s\n' "$scopes" "$leftovers"
    for name in controller A C; do
      state=unknown
      if [[ -s "$MIX_ROOT/$name.pgdir" ]]; then
        if [[ -e $(<"$MIX_ROOT/$name.pgdir") ]]; then state=present; else state=absent; fi
      fi
      printf '%sPgData=%s\n' "$name" "$state"
    done
  } > "$MIX_ROOT/cleanup"
  python3 "$MIX_OVERLAY/cleanup.py" "$MIX_ROOT" > "$MIX_ROOT/scope-cleanup.ndjson" || inspected=unknown
  for file in events.ndjson meters.ndjson fence.ndjson charges.ndjson wait.ndjson capacity.json \
      boot-hash commit drained A.work B.work C.work A.launch C.launch A.cgroup C.cgroup \
      controller.pgdir A.pgdir C.pgdir A.socket C.socket A.order B.order A.order.reply B.order.reply cleanup scope-cleanup.ndjson \
      A.end_ns C.busy C.heavy C.light.owner C.light.client C.light.post B.disconnected B.closed; do
    if [[ -f "$MIX_ROOT/$file" ]]; then
      cp "$MIX_ROOT/$file" "$evidence/$mode/$file"
    fi
  done
  [[ $inspected == ok && -z $scopes && -z $leftovers && ! -e "$MIX_ROOT/fixture-only" ]]
}

for mode in mixed single disabled; do
  export MIX_MODE=$mode MIX_ROOT="$work/$mode" TMPDIR="$work/$mode/controller"
  mkdir -p "$TMPDIR" "$MIX_ROOT"/{A,B,C}/tmp "$MIX_ROOT/tmp" "$evidence/$mode"
  cp "$work/boot-hash" "$MIX_ROOT/boot-hash"
  printf '%s\n' "$head" > "$MIX_ROOT/commit"
  ln "$work/executor" "$MIX_ROOT/executor"
  cp "$MIX_OVERLAY/order.sh" "$MIX_ROOT/order.sh"
  trap 'retain "$?"' EXIT
  status=0
  timeout --signal=TERM --kill-after=20s 325s ../../scripts/check-scratch.sh --pg -- \
    "$work/coordinator" -test.run '^TestAdmissionMixed$' -test.v -test.timeout=300s \
    | tee "$evidence/$mode/fixture.log" || status=$?
  trap - EXIT
  cleanup_status=0
  retain "$status" || cleanup_status=$?
  (cd "$evidence/$mode"; find . -maxdepth 1 -type f ! -name evidence.sha256 -print0 | sort -z | xargs -0 sha256sum > evidence.sha256)
  [[ $status == 0 && $cleanup_status == 0 ]]
  grep -q '^--- PASS: TestAdmissionMixed ' "$evidence/$mode/fixture.log"
  python3 "$MIX_OVERLAY/verify.py" "$MIX_ROOT" "$mode" | tee "$evidence/$mode/result.json"
  (cd "$evidence/$mode"; find . -maxdepth 1 -type f ! -name evidence.sha256 -print0 | sort -z | xargs -0 sha256sum > evidence.sha256)
done
