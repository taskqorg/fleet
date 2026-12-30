#!/usr/bin/env bash
set -euo pipefail
[[ ${GITHUB_ACTIONS:-} == true && ${GITHUB_EVENT_NAME:-} == pull_request && ${WITNESS_ENV:-} == github-hosted ]]
[[ $(systemd-detect-virt --vm) != none && $(stat -fc %T /sys/fs/cgroup) == cgroup2fs && $(id -u) != 0 ]]
[[ $(git rev-parse HEAD) == "$WITNESS_HEAD" && -z ${FLEET_HEAVY_CONTROL:-}${FLEET_EXECUTION_ID:-} ]]
exec > >(tee "$RUNNER_TEMP/reclaim-witness.log") 2>&1
echo "run=$GITHUB_RUN_ID attempt=$GITHUB_RUN_ATTEMPT version=$WITNESS_VERSION"
uname -a
work=$(mktemp -d "$RUNNER_TEMP/reclaim.XXXXXX")
sha=$WITNESS_HEAD
if [[ $WITNESS_VERSION == base ]]; then sha=$WITNESS_BASE; fi
echo "source=$sha"
git worktree add --quiet --detach "$work/tree" "$sha"
cp tests/reclaim-ci/common.go.in "$work/tree/go/executor/reclaim_witness_test.go"
cp "tests/reclaim-ci/$WITNESS_VERSION.go.in" "$work/tree/go/executor/reclaim_variant_witness_test.go"
if [[ $WITNESS_VERSION == head ]]; then
  # Intercept the background write boundary so reporting and cleanup can be checked independently.
  sed -i \
    -e 's/^func reclaimExecutorCache(/func witnessRealReclaim(/' \
    -e 's/^func readInactiveCache(/func witnessRealReadCache(/' \
    -e 's/:= current()/:= witnessReadCurrent(current)/' \
    -e 's/:= unix.Write(int(control.Fd()),/:= witnessWrite(int(control.Fd()),/' \
    "$work/tree/go/executor/heavy_cache_reclaim_linux.go"
fi
(cd "$work/tree/go"; go test -mod=readonly -c -o "$work/witness" ./executor)
group="/sys/fs/cgroup/fleet-reclaim-witness-$GITHUB_RUN_ID"
sudo mkdir "$group"
leaf="$group/fleet-executor.service"
slice="$group/fleetwork.slice"
sudo sh -c 'echo +memory > "$1/cgroup.subtree_control"' sh "$group"
sudo mkdir "$leaf" "$slice"
sudo sh -c 'echo +memory > "$1/cgroup.subtree_control"' sh "$slice"
scope="$slice/witness.scope"
sudo mkdir "$scope"
sudo chown "$(id -u):$(id -g)" "$group"/{cgroup.procs,memory.high} "$leaf/memory.reclaim" "$scope/cgroup.procs"
sudo sh -c 'echo $$ > "$1/cgroup.procs"; shift; exec "$@"' sh "$leaf" \
  setpriv --reuid "$(id -u)" --regid "$(id -g)" --clear-groups \
  env "WITNESS_VERSION=$WITNESS_VERSION" "WITNESS_GROUP=$group" \
  "$work/witness" -test.v -test.run '^TestIsolatedCacheReclaim$' -test.timeout=45s
if [[ $WITNESS_VERSION == head ]]; then
  sudo chown root:root "$leaf/memory.reclaim"
  sudo sh -c 'echo max > "$1/memory.high"' sh "$group"
  sudo sh -c 'echo $$ > "$1/cgroup.procs"; shift; exec "$@"' sh "$leaf" \
    setpriv --reuid "$(id -u)" --regid "$(id -g)" --clear-groups \
    env "WITNESS_GROUP=$group" \
    "$work/witness" -test.v -test.run '^TestIsolatedReclaimDenied$' -test.timeout=45s
fi
