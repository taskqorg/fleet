#!/usr/bin/env bash
# Every check a change must pass, the same in CI (ci.yml jobs go-build, go-test, ui-stability and app) and locally
# (docs/designs/fleet-delivery-pipeline.md#checks-per-change). Run from anywhere:
#   scripts/check.sh go    generated code unchanged, vet, binary builds, the smoke and go test (with the schema drift
#                          checks on the test PostgreSQL); go-build, smoke and go-test run the three parts
#   scripts/check.sh app   pnpm install, typecheck and bundle, the app unit tests, the Python tests under tests/ui (Linux)
#   scripts/check.sh signature | access   the open waves of docs/waves.md (part of app)
#   scripts/check.sh       both
# The smoke (tests/trial/run.ts) needs the PostgreSQL server programs; on Ubuntu they are found under /usr/lib/postgresql.
set -eo pipefail
cd "$(dirname "$0")/.."
pg=$(ls -d /usr/lib/postgresql/*/bin 2>/dev/null | tail -1 || true)
[ -z "$pg" ] || PATH=$pg:$PATH
if [[ -n ${FLEET_EXECUTION_ID:-} && ${FLEET_CHECK_SCRATCH:-} != 1 ]]; then
  case ${1:-all} in
    go-build) if [[ $(uname -s) == Linux ]]; then exec scripts/check-scratch.sh -- scripts/check.sh "$@"; fi ;;
    go|go-test|smoke|all) exec scripts/check-scratch.sh --pg -- scripts/check.sh "$@" ;;
  esac
fi
if [[ -n ${FLEET_HEAVY_CONTROL:-} && ${FLEET_CHECK_SCRATCH:-} == 1 ]]; then
  case ${1:-all} in
    go|smoke|all)
      "${FLEET_HEAVY_EXECUTOR:?missing heavy command launcher}" heavy-local held scratch-pg ||
        { echo "check: Go and browser smoke requires the complete scratch PostgreSQL reservation" >&2; exit 1; }
      ;;
  esac
fi
step() {
  local t=$SECONDS
  echo "check: starting $*"
  "$@" || return "$?"
  echo "check: $* ($((SECONDS - t)) s)"
}
in_dir() (cd "$1" || exit; shift; "$@")
# The build and run stages each own their job list. In a Fleet execution, finish
# each job before starting the next, including the PostgreSQL-using shards.
check_job() {
  if [[ ${FLEET_CHECK_SCRATCH:-} == 1 ]]; then
    "$@" || failed=1
  else
    "$@" &
    pids+=("$!")
  fi
}
# The expected wall time of running the Go tests on the go-test runner (ubuntu-24.04, 4 vCPU). It is a signal, not a
# limit: a slower run passes with a warning (docs/designs/fleet-delivery-pipeline.md#checks-per-change; owner 2026-12-23).
# Compiling the test binaries happens first and is printed on its own. The package timeout only ends a stalled test, with
# a goroutine dump before the job limit in ci.yml. It stands far above any slow run: at 80 s it ended a healthy one.
expected=${FLEET_GO_TEST_EXPECTED:-20}
gotimeout=240s
# go_test_build compiles every package's test binary into $out/bin, lists the tests of fleet/coordinator and
# fleet/executor and splits them into shards; go_test_run then only runs binaries, writing go test -json events (through
# test2json) into $out (cost.json: scripts/go-test-cost.ts).
go_test_build() {
  local out=$1 pkg pids=() p failed=0 rest
  mkdir -p "$out/bin"
  rest=$(cd go && go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./... | grep -vx -e fleet/coordinator -e fleet/executor)
  echo "$rest" > "$out/bin/rest.packages"
  # go test -c -o <dir>/ names each binary after the last element of its package path.
  [ -z "$(echo "$rest" | sed 's,.*/,,' | sort | uniq -d)" ] || { echo "check: two test packages share a last path element"; return 1; }
  check_job in_dir go go test -c -o "$out/bin/" $rest
  for pkg in coordinator executor; do check_job in_dir go go test -c -o "$out/bin/$pkg.test" "./$pkg"; done
  for p in "${pids[@]}"; do wait "$p" || failed=1; done
  [ "$failed" = 0 ] || return 1
  for pkg in coordinator executor; do
    (cd "go/$pkg" && "$out/bin/$pkg.test" -test.list '.*') | grep -E '^(Test|Example|Fuzz)' > "$out/$pkg.list"
    node scripts/go-test-cost.ts shards "$out/$pkg.list" 4 "$out" "$pkg" || return 1
    for ((p = 0; p < 4; p++)); do [ -s "$out/$pkg-shard-$p.regex" ] || { echo "check: $pkg shard $p has no test list"; return 1; }; done
  done
}
# fleet/coordinator and fleet/executor run in 4 processes each, split by a stable hash of the top-level test name
# (T-FLT-1241 item 6). Each package runs its tests one after another, so the processes are what use the runner's 4 vCPU:
# with one process per package the tests took 8.7 to 21.0 s against 6.4 to 12.1 s (2026-12-22). The coordinator processes
# share the test PostgreSQL: the cluster start tolerates a race, the template is built once under an advisory lock and every
# test database name carries the process id (go/coordinator/pg_fixture_test.go). The summary fails unless every listed
# test ran in a shard. The other packages run as one process each, as go test runs them. FLEET_REQUIRE_PG: the schema
# drift checks (TestMigrationSqlcSchema, TestMigrationSchemaFiles) never skip unnoticed. go test's own vet subset is not
# repeated here: the go-build job runs the full go vet ./... .
go_test_run() {
  local out=$1 pkg i pids=() p failed=0 bin
  for pkg in coordinator executor; do
    for ((i = 0; i < 4; i++)); do
      check_job in_dir "go/$pkg" env FLEET_REQUIRE_PG=1 go tool test2json -t -p "fleet/$pkg" "$out/bin/$pkg.test" -test.v=test2json -test.paniconexit0 \
        -test.timeout "$gotimeout" -test.run "$(cat "$out/$pkg-shard-$i.regex")" > "$out/$pkg-$i.json"
    done
  done
  for pkg in $(cat "$out/bin/rest.packages"); do
    bin=$out/bin/${pkg##*/}.test
    [ -x "$bin" ] || { echo "check: no test binary for $pkg"; failed=1; continue; }
    check_job in_dir "go/${pkg#fleet/}" env FLEET_REQUIRE_PG=1 go tool test2json -t -p "$pkg" "$bin" -test.v=test2json -test.paniconexit0 \
      -test.timeout "$gotimeout" > "$out/${pkg##*/}.json"
  done
  for p in "${pids[@]}"; do wait "$p" || failed=1; done
  return "$failed"
}
# go_build_checks, smoke_checks and go_test_checks share no state: CI runs them as separate jobs on their own runners
# (ci.yml go-build, ui-stability and go-test), and scripts/check.sh go runs all three.
go_build_checks() {
  step sh scripts/check-acp-decision.sh
  # Generated code is committed (go/contract): regenerating must not change the tree (local edits may be in it).
  local tree; tree() { { git status --porcelain -- go contracts; git diff -- go contracts; } | git hash-object --stdin; }
  local before; before=$(tree)
  step bash -c 'cd go && go generate ./...'
  [ "$(tree)" = "$before" ] || { echo "check: go generate changed the tree"; git status --porcelain -- go contracts; exit 1; }
  step bash -c 'cd go && go vet ./... && GOOS=windows GOARCH=amd64 go vet ./coordinator'
  step bash -c 'cd go && for c in coordinator executor gateway update watch; do CGO_ENABLED=0 go build -mod=readonly -o bin/fleet-$c ./$c || exit 1; done'
}
# The two checks that run the built programs with Chromium: the smoke (tests/README.md) and the app's live updates.
smoke_checks() {
  step bash -c 'cd go && for c in coordinator executor gateway; do CGO_ENABLED=0 go build -mod=readonly -o bin/fleet-$c ./$c || exit 1; done'
  step pnpm install --frozen-lockfile
  step pnpm exec playwright install chromium
  step pnpm run app:bundle
  if [[ ${RUNNER_ENVIRONMENT:-} != github-hosted || ${FLEET_CHECK_SCRATCH:-} == 1 ]]; then
    step node tests/trial/run.ts
    step node tests/ui/app.check.ts --stability-only
    return
  fi
  # These checks share the prepared binaries and bundle, but each owns its coordinator and database.
  local pids=() p failed=0
  check_job step node tests/trial/run.ts
  check_job step node tests/ui/app.check.ts --stability-only
  for p in "${pids[@]}"; do wait "$p" || failed=1; done
  return "$failed"
}
go_test_checks() {
  local out=${FLEET_GO_TEST_OUT:-} t=$SECONDS failed=0 wall compile
  [ -n "$out" ] || out=$(mktemp -d)
  mkdir -p "$out" && out=$(cd "$out" && pwd) && rm -rf "$out"/*.json "$out"/*.regex "$out"/*.list "$out/bin" "$out/timing.tsv" "$out/go-tests-v1.json.gz"
  [ -z "${FLEET_GO_TEST_REPORT:-}" ] || date -u +%FT%T.%NZ > "$out/timing.tsv" || true
  go_test_build "$out" || { echo "check: the Go test binaries did not build"; exit 1; }
  compile=$((SECONDS - t))
  [ -z "${FLEET_GO_TEST_REPORT:-}" ] || date -u +%FT%T.%NZ >> "$out/timing.tsv" || true
  t=$SECONDS
  go_test_run "$out" || failed=1
  wall=$((SECONDS - t))
  [ -z "${FLEET_GO_TEST_REPORT:-}" ] || date -u +%FT%T.%NZ >> "$out/timing.tsv" || true
  echo "check: go test compile $compile s (no limit), run $wall s (expected up to $expected s)"
  node scripts/go-test-cost.ts summary "$out" "$wall" "$expected" "$compile" || failed=1
  [ "$failed" = 0 ] || { echo "check: go test failed (output above; go test -json files in $out)"; exit 1; }
  if [ "$wall" -gt "$expected" ]; then
    echo "::warning title=Go tests are slow::running the Go tests took $wall s, expected up to $expected s. The check passes; look for the slow test."
  fi
}
# The search of the wave "Signature" (docs/waves.md): code that makes a name of its own from a stored login or actor. The
# number is the wave's column "Now"; a new copy raises it, a removed one lowers it there.
signature_check() {
  local found now
  found=$(git grep -nE "split\(.@|indexOf\(.@|startsWith\(.execution:|(By|[aA]ctor) === .[a-z]+:|[aA]ctor(\.startsWith\(| === .[a-z])|onBehalfOf \?\?|personName\(|(Cut|SplitN?|Index)\(([a-zA-Z]+|[a-zA-Z.(]*([eE]mail|[bB]y|[aA]ctor)\)*), \"@\"|(acting for|agent of) (%s|\" \+)" -- \
    app/src packages/ui/src 'go/coordinator/*.go' ':!*_test.go' ':!go/coordinator/signature.go' ':!go/coordinator/approvals.go' ':!app/src/views/keys.tsx' || true)
  now=$(awk -F ' [|] ' '/^[|] Signature/ { print $5 }' docs/waves.md)
  echo "$found"
  [ "$(grep -c . <<< "$found")" = "$now" ] || { echo "check: the lines above are not the $now of docs/waves.md. Name who acted with go/coordinator/signature.go (docs/contracts/signature.md); if a copy is gone, lower the number; if a line names no person who acted, exclude it in signature_check"; return 1; }
}
# The second search of the wave "Access" (docs/waves.md): "may write in project X" written out by hand. The lines it is
# to find are those left apart there, with their number. It reads line by line: a condition over several lines passes.
access_check() {
  local found now
  found=$(git grep -nE -e 'mayWriteProject\(.*mayAccessProjectID\(' -e 'isViewer\(.*mayAccessProjectID\(' -e 'mayAccessProjectID\(.*isViewer\(' -- 'go/coordinator/*.go' ':!*_test.go' || true)
  now=$(sed -nE '/^[|] Access/s/.*still finds ([0-9]+) lines.*/\1/p' docs/waves.md)
  echo "$found"
  [ "$(grep -c . <<< "$found")" = "$now" ] || { echo "check: the lines above are not the $now of docs/waves.md. Ask mayWriteIn (go/coordinator/people.go); if a line is a different right, name it there under \"Left apart\" and correct the number"; return 1; }
}
app_checks() {
  step signature_check
  step access_check
  step pnpm install --frozen-lockfile
  # Bundle first, without the generated types: the release and the design worker build from an archive that lacks them.
  rm -rf contracts/generated
  step node app/build.mjs
  local before; before=$(git hash-object contracts/read-ops.ts)
  step pnpm run typecheck
  [ "$(git hash-object contracts/read-ops.ts)" = "$before" ] || { echo "check: contracts/read-ops.ts is out of date: run pnpm run contracts and commit it"; exit 1; }
  step node packages/ui/scripts/design-sources.mjs
  step node --test tests/ui/*.test.ts tests/ui/*.test.mjs
  # The host capture service is Python on Linux (/dev/shm staging); their tests run with the CI app job.
  if [ "$(uname -s)" = Linux ]; then
    local t; for t in tests/ui/*.test.py; do step python3 "$t"; done
  fi
}
case ${1:-all} in
  go) go_build_checks; smoke_checks; go_test_checks ;;
  go-build) go_build_checks ;;
  smoke) smoke_checks ;;
  go-test) go_test_checks ;;
  app) app_checks ;;
  signature) signature_check ;;
  access) access_check ;;
  all) go_build_checks; smoke_checks; go_test_checks; app_checks ;;
  *) echo "usage: scripts/check.sh [go|go-build|smoke|go-test|app|signature|access]" >&2; exit 64 ;;
esac
