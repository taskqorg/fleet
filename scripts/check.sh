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
# job's runner (ubuntu-24.04, 4 vCPU). The target is 60 s. After the suite cuts of T-FLT-1241 the sharded run took 52 to
# 70 s on CI, so the default is 84 s (70 s plus 20 %); it only goes down, towards 60, and is never raised to fit new
# tests. The package timeout is twice the budget: a stalled test fails with a goroutine dump before the job limit in
# ci.yml (twice the budget plus the other steps).
budget=${FLEET_GO_TEST_BUDGET:-84}
gotimeout=$((2 * budget))s
# go test -json of every package into $FLEET_GO_TEST_OUT (cost.json and the PR comment: scripts/go-test-cost.ts).
# fleet/coordinator runs through go_test_coordinator; the other packages run alongside it as one go test.
go_test() {
  local out=$1 rest coord failed=0
  (cd go && FLEET_REQUIRE_PG=1 go test -json -timeout "$gotimeout" $(go list ./... | grep -vx fleet/coordinator) > "$out/rest.json") &
  rest=$!
  go_test_coordinator "$out" &
  coord=$!
  wait "$coord" || failed=1
  wait "$rest" || failed=1
  return "$failed"
}
# Interim (T-FLT-1241 item 6, until the suite fits the 60 s target; one go test ./... took 106 s against 52 s sharded on
# 2026-12-22): one coordinator test binary in 4 processes, split by a
# stable hash of the top-level test name. The processes share the test PostgreSQL: the template is built once under an
# advisory lock and every test database name carries the process id (go/coordinator/pg_fixture_test.go). The summary
# fails unless every listed test ran in a shard. To remove the sharding, delete this function and its call, keep the
# verbose parity run before the go test in go_test, and drop the coordinator exclusion there.
go_test_coordinator() (
  local out=$1 n=4 bin=$1/coordinator.test i pids=() failed=0
  (cd go && go test -c -o "$bin" ./coordinator) || exit 1
  cd go/coordinator
  # FLEET_REQUIRE_PG: the schema drift checks (TestMigrationSqlcSchema, TestMigrationSchemaFiles) never skip unnoticed.
  # The parity run goes first and verbose; it also starts the test cluster and builds the template the shards share.
  FLEET_REQUIRE_PG=1 "$bin" -test.v -test.timeout "$gotimeout" -test.run '^TestWebAgentOperationParity$' || exit 1
  "$bin" -test.list '.*' | grep -E '^(Test|Example|Fuzz)' | grep -vx TestWebAgentOperationParity > "$out/coordinator.list"
  node ../../scripts/go-test-cost.ts shards "$out/coordinator.list" "$n" "$out" || exit 1
  for ((i = 0; i < n; i++)); do [ -s "$out/shard-$i.regex" ] || { echo "check: shard $i has no test list"; exit 1; }; done
  for ((i = 0; i < n; i++)); do
    FLEET_REQUIRE_PG=1 go tool test2json -t -p fleet/coordinator "$bin" -test.v=test2json -test.timeout "$gotimeout" \
      -test.run "$(cat "$out/shard-$i.regex")" > "$out/coordinator-$i.json" &
    pids+=($!)
  done
  for i in "${pids[@]}"; do wait "$i" || failed=1; done
  exit "$failed"
)
go_checks() {
  # Generated code is committed (go/contract): regenerating must not change the tree (local edits may be in it).
  local tree; tree() { { git status --porcelain -- go contracts; git diff -- go contracts; } | git hash-object --stdin; }
  local before; before=$(tree)
  step bash -c 'cd go && go generate ./...'
  [ "$(tree)" = "$before" ] || { echo "check: go generate changed the tree"; git status --porcelain -- go contracts; exit 1; }
  step bash -c 'cd go && go vet ./... && GOOS=windows GOARCH=amd64 go vet ./coordinator'
  step bash -c 'cd go && for c in coordinator executor gateway update watch; do CGO_ENABLED=0 go build -mod=readonly -o bin/fleet-$c ./$c || exit 1; done'
  local out=${FLEET_GO_TEST_OUT:-} t=$SECONDS failed=0 wall
  [ -n "$out" ] || out=$(mktemp -d)
  mkdir -p "$out" && out=$(cd "$out" && pwd) && rm -f "$out"/*.json "$out"/*.regex "$out"/coordinator.list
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
