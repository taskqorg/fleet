#!/usr/bin/env bash
# Every check a change must pass, the same in CI (ci.yml jobs go and app) and locally
# (docs/designs/fleet-delivery-pipeline.md#checks-per-change). Run from anywhere:
#   scripts/check.sh go    generated code unchanged, vet, binary builds, go test (with the schema drift checks on
#                          the test PostgreSQL), the smoke on the real coordinator
#   scripts/check.sh app   pnpm install, typecheck and bundle, the app unit tests, the Python tests under tests/ui (Linux)
#   scripts/check.sh       both
# The smoke (tests/trial/run.ts) needs the PostgreSQL server programs; on Ubuntu they are found under /usr/lib/postgresql.
set -eo pipefail
cd "$(dirname "$0")/.."
pg=$(ls -d /usr/lib/postgresql/*/bin 2>/dev/null | tail -1 || true)
[ -z "$pg" ] || PATH=$pg:$PATH
step() { local t=$SECONDS; "$@"; echo "check: $* ($((SECONDS - t)) s)"; }
# The go test budget (docs/designs/fleet-delivery-pipeline.md#checks-per-change): the wall time of go_test on the go
# job's runner (ubuntu-24.04, 4 vCPU). The target is 60 s. With fleet/coordinator and fleet/executor sharded the run took
# 30 to 57 s on CI (2026-12-22), too close to 60 s, so the default stays 84 s for now; it goes to 60 s once the worst of 5
# runs is 40 s or less. It only goes down and is never raised to fit new tests. The package timeout is twice the budget: a
# stalled test fails with a goroutine dump before the job limit in ci.yml.
budget=${FLEET_GO_TEST_BUDGET:-84}
gotimeout=$((2 * budget))s
# go test -json of every package into $FLEET_GO_TEST_OUT (cost.json and the PR comment: scripts/go-test-cost.ts).
# fleet/coordinator and fleet/executor run through go_test_shards, one package after the other: 8 test processes and the
# test PostgreSQL on 4 vCPU took 47 s, against 17 s for the coordinator shards alone (CI, 2026-12-22). The other packages
# run as one go test alongside the executor shards.
go_test() {
  local out=$1 rest warmup failed=0 warm=TestMigrationSqlcSchema
  (t=$SECONDS; cd go && FLEET_REQUIRE_PG=1 go test -json -timeout "$gotimeout" $(go list ./... | grep -vx -e fleet/coordinator -e fleet/executor) > "$out/rest.json"; r=$?; echo "check: other packages done ($((SECONDS - t)) s)"; exit $r) &
  rest=$!
  # The first coordinator test that needs PostgreSQL starts the test cluster and builds the template, which every shard
  # would wait for; one such test runs alongside the executor shards instead and is left out of the coordinator shards.
  (cd go/coordinator && FLEET_REQUIRE_PG=1 go tool test2json -t -p fleet/coordinator "$out/coordinator.test" -test.v=test2json \
    -test.timeout "$gotimeout" -test.run "^$warm\$" > "$out/coordinator-warm.json") &
  warmup=$!
  go_test_shards "$out" executor 4 || failed=1
  wait "$warmup" || failed=1
  wait "$rest" || failed=1
  WARM=$warm go_test_shards "$out" coordinator 6 || failed=1
  return "$failed"
}
# Interim (T-FLT-1241 item 6, until the suite fits the 60 s target): one test binary of the package in n processes, split
# by the measured seconds of the top-level tests so the processes finish together. Each package runs its tests one after another, so the processes are what
# use the runner's 4 vCPU: one go test ./... took 106 s against 52 s with fleet/coordinator sharded (2026-12-22), and
# fleet/executor alone took 43 to 62 s until it was sharded too. The coordinator processes share the test PostgreSQL: the
# cluster start tolerates a race, the template is built once under an advisory lock and every test database name carries
# the process id (go/coordinator/pg_fixture_test.go). The summary fails unless every listed test ran in a shard. To
# remove the sharding, delete this function and its calls and the exclusions in go_test.
go_test_shards() (
  local out=$1 pkg=$2 n=$3 bin=$1/$2.test i pids=() failed=0
  local t=$SECONDS
  [ -x "$bin" ] || { echo "check: $bin was not built (go_test_build)"; exit 1; }
  cd "go/$pkg"
  "$bin" -test.list '.*' | grep -E '^(Test|Example|Fuzz)' | grep -vx "${WARM:-}" > "$out/$pkg.list"
  # Balanced by the measured seconds in scripts/go-test-durations.json (refresh it from the durations.json of a main run's
  # go-test-cost artifact when the shards drift apart).
  node ../../scripts/go-test-cost.ts shards "$out/$pkg.list" "$n" "$out" "$pkg" ../../scripts/go-test-durations.json || exit 1
  for ((i = 0; i < n; i++)); do [ -s "$out/$pkg-shard-$i.regex" ] || { echo "check: $pkg shard $i has no test list"; exit 1; }; done
  for ((i = 0; i < n; i++)); do
    # FLEET_REQUIRE_PG: the schema drift checks (TestMigrationSqlcSchema, TestMigrationSchemaFiles) never skip unnoticed.
    FLEET_REQUIRE_PG=1 go tool test2json -t -p "fleet/$pkg" "$bin" -test.v=test2json -test.timeout "$gotimeout" \
      -test.run "$(cat "$out/$pkg-shard-$i.regex")" > "$out/$pkg-$i.json" &
    pids+=($!)
  done
  for i in "${pids[@]}"; do wait "$i" || failed=1; done
  echo "check: $pkg shards done ($((SECONDS - t)) s)"
  exit "$failed"
)
# The test binaries of the sharded packages compile alongside vet and the binary builds: fleet/coordinator alone took 30 s
# to compile on CI (2026-12-22), longer than its shards, and the compile of one package leaves most of the 4 vCPU idle.
go_test_build() {
  local out=$1 t=$SECONDS
  (cd go && go test -c -o "$out/" ./coordinator ./executor) || return 1
  echo "check: coordinator and executor test binaries built ($((SECONDS - t)) s, alongside vet and the binary builds)"
}
go_checks() {
  # Generated code is committed (go/contract): regenerating must not change the tree (local edits may be in it).
  local tree; tree() { { git status --porcelain -- go contracts; git diff -- go contracts; } | git hash-object --stdin; }
  local before; before=$(tree)
  step bash -c 'cd go && go generate ./...'
  [ "$(tree)" = "$before" ] || { echo "check: go generate changed the tree"; git status --porcelain -- go contracts; exit 1; }
  local out=${FLEET_GO_TEST_OUT:-} t failed=0 wall build
  [ -n "$out" ] || out=$(mktemp -d)
  mkdir -p "$out" && out=$(cd "$out" && pwd) && rm -f "$out"/*.json "$out"/*.regex "$out"/*.list "$out"/*.test
  go_test_build "$out" > "$out/build.log" 2>&1 &
  build=$!
  step bash -c 'cd go && go vet ./... && GOOS=windows GOARCH=amd64 go vet ./coordinator'
  step bash -c 'cd go && for c in coordinator executor gateway update watch; do CGO_ENABLED=0 go build -mod=readonly -o bin/fleet-$c ./$c || exit 1; done'
  # The go test step counts from here, a wait for the test binaries included.
  t=$SECONDS
  wait "$build" || failed=1
  cat "$out/build.log"
  [ "$failed" = 0 ] || { echo "check: the coordinator or executor test binary did not build"; exit 1; }
  echo "check: test binaries ready ($((SECONDS - t)) s into go test)"
  go_test "$out" || failed=1
  wall=$((SECONDS - t))
  echo "check: go test ($wall s, budget $budget s)"
  node scripts/go-test-cost.ts summary "$out" "$wall" "$budget" || failed=1
  [ "$failed" = 0 ] || { echo "check: go test failed (output above; go test -json files in $out)"; exit 1; }
  if [ "$wall" -gt "$budget" ]; then
    echo "check: go test took $wall s, over the budget of $budget s (FLEET_GO_TEST_BUDGET, docs/designs/fleet-delivery-pipeline.md#checks-per-change)."
    echo "check: delete tests or convert full-app/PostgreSQL tests to pure logic; the budget is not raised to fit tests."
    exit 1
  fi
  step node tests/trial/run.ts
}
app_checks() {
  step pnpm install --frozen-lockfile
  step pnpm run app:build
  step node packages/ui/scripts/design-sources.mjs
  step node --test tests/ui/*.test.ts tests/ui/*.test.mjs
  # The design VM guest and broker are Python on Linux (/dev/shm staging); their tests run with the CI app job.
  if [ "$(uname -s)" = Linux ]; then
    local t; for t in tests/ui/*.test.py; do step python3 "$t"; done
  fi
}
case ${1:-all} in
  go) go_checks ;;
  app) app_checks ;;
  all) go_checks; app_checks ;;
  *) echo "usage: scripts/check.sh [go|app]" >&2; exit 64 ;;
esac
