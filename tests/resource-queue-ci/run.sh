#!/usr/bin/env bash
set -euo pipefail
umask 077
[[ ${GITHUB_ACTIONS:-} == true && ${QUEUE_RUNNER:-} == github-hosted && ${GITHUB_EVENT_NAME:-} == pull_request ]]
[[ $(uname -s) == Linux && $(git rev-parse HEAD) == "$QUEUE_PR_HEAD" ]]
[[ -z ${FLEET_EXECUTION_ID:-}${FLEET_HOST_SECRET_FILE:-}${FLEET_HEAVY_CONTROL:-} ]]

repo=$(pwd -P)
fixture="$repo/tests/resource-queue-ci"
evidence="$RUNNER_TEMP/resource-queue-evidence"
mkdir "$evidence"
exec > >(tee "$evidence/job.log") 2>&1
work=$(mktemp -d "$RUNNER_TEMP/rq.XXXXXXXX")
profile="$work/chrome.apparmor"
profile_loaded=false
finish() {
  local status=$? cleanup=ok processes=unknown namespace survivors
  if [[ -s $work/pid-namespace && -f $work/guest-exited ]]; then
    namespace=$(<"$work/pid-namespace")
    # Namespace init exiting makes the kernel kill and reap its descendants,
    # including Chrome processes in child PID namespaces.
    if survivors=$(sudo bash -c '
      for link in /proc/[0-9]*/ns/pid; do
        if [[ $(readlink "$link" 2>/dev/null) == "$1" ]]; then
          printf "%s\n" "$link"
        fi
      done
    ' bash "$namespace") && [[ -z $survivors ]]; then
      processes=absent
    fi
  fi
  [[ $processes == absent ]] || cleanup=unconfirmed
  if $profile_loaded; then
    sudo apparmor_parser -R "$profile" || cleanup=failed
  fi
  if [[ -n $(find "$work" -name postmaster.pid -o -type d -name 'fleet-browser-*' -o -type d -name 'fleet-check.*') ]]; then
    cleanup=failed
  fi
  # Staging seals the tool tree read-only. Restore owner directory writes
  # only inside this run's staging tree so it can be removed as the runner.
  if [[ -d $work/tools ]]; then
    find "$work/tools" -type d -exec chmod u+w {} + || cleanup=failed
  fi
  rm -rf -- "$work" || cleanup=failed
  [[ ! -e $work ]] || cleanup=failed
  printf 'fixtureExit=%s\nnamespaceProcesses=%s\ncleanup=%s\n' "$status" "$processes" "$cleanup" > "$evidence/cleanup.txt"
  [[ $cleanup == ok ]] || status=1
  exit "$status"
}
trap finish EXIT

baseline=03f946674f68a775d44a2f5a7f0c107c3f0b978d
[[ $(git rev-parse 'v1.261230.41^{commit}') == "$baseline" ]]
git merge-base --is-ancestor "$baseline" "$QUEUE_PR_HEAD"
{
  printf 'referenceRelease=1.261230.41\nreferenceSHA=%s\ncandidateSHA=%s\nrun=%s\nattempt=%s\n' \
    "$baseline" "$QUEUE_PR_HEAD" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT"
  uname -srmo
  go version
  node --version
} > "$evidence/runtime.txt"
git log --format='%H %s' "$baseline..$QUEUE_PR_HEAD" > "$evidence/commits-since-41.txt"
git diff --name-status "$baseline" "$QUEUE_PR_HEAD" > "$evidence/paths-since-41.txt"
git log -1 --format='%H' -- go/coordinator/hosts_resource_queue.go > "$evidence/projection-commit.txt"
git show "$baseline:go/coordinator/hosts_resource_queue.go" | sha256sum > "$evidence/projection-at-41.sha256"
sha256sum go/coordinator/hosts_resource_queue.go > "$evidence/projection-candidate.sha256"

pnpm install --frozen-lockfile
pnpm run app:bundle
(
  cd dist/app
  sha256sum index.html assets/*.js assets/*.css
) > "$evidence/ui.sha256"

# Match managed-browser.yml's pinned full browser and exact AppArmor attachment.
pg=$(pg_config --bindir)
test -x "$pg/initdb"
export PATH="$pg:$PATH"
jq -n '{version:"158.0.8127.88",url:"https://storage.googleapis.com/chrome-for-testing-public/158.0.8127.88/linux64/chrome-linux64.zip",sha256:"59e3b43f8b3aaa292238fbdcfb36a93127debd53e212510dcdc2cc8812b4b57e",entry:"chrome-linux64/chrome"}' > "$evidence/chrome-pin.json"
jq -ec '.targets["linux-amd64"].playwright' config/tool-pins.json > "$evidence/playwright-pin.json"
mkdir "$work/fixture" "$work/tmp" "$work/home"
cp "$fixture/coordinator.go.in" "$work/coordinator_test.go"
# Reuse the normal coordinator fixture setup but provision its database
# directly, without the reusable template and clone used by the parallel suite.
python3 - "$repo" "$work" <<'PY_OVERLAY'
import json
import pathlib
import sys

repo, work = map(pathlib.Path, sys.argv[1:])
helper = repo / "go/coordinator/lock_poll_concurrency_test.go"
source = helper.read_text()
original = "cloneTestDB(t, db) // migrated already; dropped when the test ends"
direct = """if err := provisionTestDB(binDir, sockDir, pgPort, db); err != nil {
        t.Fatal(err)
    }
    t.Cleanup(func() { dropTestDB(sockDir, pgPort, db) })
    if err := migrate(context.Background(), testPGURL("fleet", db, sockDir, pgPort)); err != nil {
        t.Fatal(err)
    }"""
assert source.count(original) == 1
replacement = work / helper.name
replacement.write_text(source.replace(original, direct))
(work / "overlay.json").write_text(json.dumps({"Replace": {
    str(helper): str(replacement),
    str(repo / "go/coordinator/zz_resource_queue_ci_test.go"): str(work / "coordinator_test.go"),
}}))
PY_OVERLAY
fixture_version=1.261230.1893
jq -n --arg version "$fixture_version" --arg commit "$QUEUE_PR_HEAD" '{version:$version,commit:$commit}' > "$work/release.json"
(
  cd go
  go build -mod=readonly -o "$work/update" ./update
  # go test -c generates its own main and links the tested coordinator by import path.
  coordinator_package=$(go list -mod=readonly -f '{{.ImportPath}}' ./coordinator)
  printf 'coordinatorVersionSymbol=%s.version\n' "$coordinator_package" >> "$evidence/runtime.txt"
  go test -mod=readonly -buildvcs=true -overlay="$work/overlay.json" -ldflags="-X ${coordinator_package}.version=$fixture_version" \
    -c -o "$work/coordinator" ./coordinator
)
chrome=$("$work/update" stage-candidate tool chromium "$work/tools" "$(cat "$evidence/chrome-pin.json")")
playwright=$("$work/update" stage-candidate tool playwright "$work/tools" "$(cat "$evidence/playwright-pin.json")")
"$chrome" --version >> "$evidence/runtime.txt"
"$pg/initdb" --version >> "$evidence/runtime.txt"
sha256sum "$work/coordinator" go/executor/project_browser.cjs >> "$evidence/runtime.txt"
{
  printf 'abi <abi/4.0>,\ninclude <tunables/global>\nprofile "%s" flags=(unconfined) {\n' "$chrome"
  sed -n '/^  userns,$/p' deploy/infrastructure/fleet-browser-chrome.apparmor
  printf '  "%s" mr,\n}\n' "$chrome"
} > "$profile"
sudo apparmor_parser -r "$profile"
profile_loaded=true

# The coordinator, protocol peer, PostgreSQL and Chrome share only this loopback.
guest_status=0
sudo unshare --net --pid --fork --kill-child --mount-proc bash -euc '
  test "$$" == 1
  (umask 022; readlink /proc/self/ns/pid > "$3/pid-namespace")
  test "$(readlink /proc/self/ns/net)" != "${10}"
  ip link set lo up
  test "$(ip -o link show | cut -d: -f2 | xargs)" = lo
  test -z "$(ip route show default)"
  test -z "$(ip -6 route show default)"
  ip -brief address
  cd "$4/go/coordinator"
  exec runuser -u "$1" -- env -i PATH="$2" HOME="$3/home" TMPDIR="$3/tmp" LANG=C.UTF-8 \
    FLEET_REQUIRE_PG=1 FLEET_RESOURCE_READS=on FLEET_APP_DIR="$4/dist/app" \
    QUEUE_WORK="$3/fixture" QUEUE_EVIDENCE="$5" QUEUE_CHROME="$6" QUEUE_PLAYWRIGHT="$7" QUEUE_HEAD="$8" QUEUE_VERSION="$9" \
    timeout --kill-after=15s 340s ../../scripts/check-scratch.sh --pg -- \
    "$3/coordinator" -test.run "^TestResourceQueueCI$" -test.v -test.timeout=300s
' bash "$USER" "$PATH" "$work" "$repo" "$evidence" "$chrome" "${playwright%/*}/index.js" "$QUEUE_PR_HEAD" "$fixture_version" "$(readlink /proc/self/ns/net)" |
  tee "$evidence/fixture.log" || guest_status=$?
touch "$work/guest-exited"
exit "$guest_status"
