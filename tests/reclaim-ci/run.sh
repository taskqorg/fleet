#!/usr/bin/env bash
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${GITHUB_EVENT_NAME:-} == pull_request && ${WITNESS_ENV:-} == github-hosted ]]
[[ $(systemd-detect-virt --vm) != none && $(stat -fc %T /sys/fs/cgroup) == cgroup2fs && $(id -u) != 0 ]]
[[ $(git rev-parse HEAD) == "$WITNESS_HEAD" && -z ${FLEET_HEAVY_CONTROL:-}${FLEET_EXECUTION_ID:-} ]]
log="$RUNNER_TEMP/reclaim-witness.log"
work=$(mktemp -d "$RUNNER_TEMP/reclaim.XXXXXX")
group="/sys/fs/cgroup/fleet-reclaim-witness-$GITHUB_RUN_ID"
leaf="$group/fleet-executor.service"
slice="$group/fleetwork.slice"
cleanup() {
  sudo rmdir "$leaf" "$slice" "$group" 2>/dev/null || true
  git worktree remove --force "$work/tree" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT
run() {
  local sha=$WITNESS_HEAD
  if [[ $WITNESS_VERSION == base ]]; then sha=$WITNESS_BASE; fi
  echo "source=$sha version=$WITNESS_VERSION run=$GITHUB_RUN_ID attempt=$GITHUB_RUN_ATTEMPT"
  uname -a
  git worktree add --quiet --detach "$work/tree" "$sha"
  cp tests/reclaim-ci/witness.go.in "$work/tree/go/executor/reclaim_witness_test.go"
  # Probe only the syscall and its counter reads. Observe when the async callback releases its fence.
  sed -i \
    -e 's/defer active.Unlock()/defer func() { active.Unlock(); close(witnessCompleted) }()/' \
    -e 's/:= reclaimExecutorCache(ctx,/:= witnessReclaim(ctx,/' \
    -e 's/^func readInactiveCache(/func realReadInactiveCache(/' \
    -e 's/:= current()/:= witnessCurrent(current)/' \
    -e 's/:= unix.Write(int(control.Fd()),/:= witnessWrite(int(control.Fd()),/' \
    "$work/tree/go/executor/heavy_cache_reclaim_linux.go"
  (cd "$work/tree/go"; go test -mod=readonly -c -o "$work/witness" ./executor)
  sudo mkdir "$group"
  sudo sh -c 'echo +memory > "$1/cgroup.subtree_control"' sh "$group"
  sudo mkdir "$leaf" "$slice"
  sudo chown "$(id -u):$(id -g)" "$group/memory.high" "$leaf/memory.reclaim"
  leaf_exec "$work/witness" -test.v -test.run '^TestReclaimWitness$' -test.timeout=45s
  sudo chown root:root "$leaf/memory.reclaim"
  leaf_exec "$work/witness" -test.v -test.run '^TestReclaimWitnessDenied$' -test.timeout=10s
  if [[ $WITNESS_VERSION == head ]]; then
    sudo chown "$(id -u):$(id -g)" "$leaf/memory.reclaim"
    sudo sh -c 'echo max > "$1/memory.high"' sh "$group"
    cc -Wall -Wextra -Werror -o "$work/signal" tests/reclaim-ci/signal.c
    leaf_exec timeout 5s "$work/signal" "$leaf" "$work/signal-cache"
  fi
}
leaf_exec() {
  sudo sh -c 'echo $$ > "$1/cgroup.procs"; shift; exec "$@"' sh "$leaf" \
    setpriv --reuid "$(id -u)" --regid "$(id -g)" --clear-groups \
    env "WITNESS_VERSION=$WITNESS_VERSION" "WITNESS_GROUP=$group" "$@"
}
run 2>&1 | tee "$log"
