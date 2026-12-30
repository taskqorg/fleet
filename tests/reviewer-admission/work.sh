#!/usr/bin/env bash
set -euo pipefail
case=$1
case "$case" in
  review)
    test "$PWD" = /src
    test "$GOPROXY" = off
    test ! -e /src/.git && test ! -e /run/user && test ! -e /etc/resolv.conf
    test -z "${FLEET_HEAVY_CONTROL:-}"
    printf 'review copy pid=%s net=%s old-lock=%s\n' "$$" "$(readlink /proc/self/ns/net)" "$FLEET_GO_TOOL_LOCK"
    printf 'interfaces: '
    cat /proc/net/dev
    test "$(awk -F: 'NR>2 {gsub(/ /,"",$1);print $1}' /proc/net/dev)" = lo
    export PGHOST=/tmp/pg PGPORT=54391 PGUSER=postgres PGDATABASE=postgres
    initdb -D "$PGHOST" -A trust -U postgres --no-sync --no-instructions
    trap 'pg_ctl -D "$PGHOST" -w -m immediate stop' EXIT
    pg_ctl -D "$PGHOST" -l /tmp/postgres.log -w -o "-k $PGHOST -p $PGPORT -c listen_addresses=" start
    ;;
  bot-resume)
    test "$FLEET_CHECK_SCRATCH" = 1
    test "$FLEET_HEAVY_COMMAND_KIND" = scratch-pg
    ;;
  bot-first)
    test -n "$FLEET_HEAVY_CONTROL"
    ;;
  *) exit 64 ;;
esac
if [[ $case != bot-first ]]; then
  test "$(psql -XAt -v ON_ERROR_STOP=1 -c "SELECT (inet_server_addr() IS NULL)::text || ':' || (6*7)::text")" = true:42
  psql -XAt -v ON_ERROR_STOP=1 -c "SELECT pg_backend_pid(), current_setting('listen_addresses'), current_setting('server_version')"
  echo private-PG-ok
fi
export GOENV=off GOPROXY=off GOTOOLCHAIN=local
build=$(mktemp -d "$TMPDIR/fixture-go.XXXXXXXX")
if [[ $case == review ]]; then
  printf 'package main\nfunc main() { println("admitted-go") }\n' > "$build/main.go"
  go build -o "$build/work" "$build/main.go"
  test "$("$build/work" 2>&1)" = admitted-go
else
  cp "$(dirname "$0")/go-probe.in" "$build/main_test.go"
  FIXTURE_GO_GATE="$2/$case" go test -v -count=1 "$build/main_test.go"
fi
echo admitted-go
if [[ $case != review ]]; then
  date -u +%FT%T.%NZ > "$2/$case.work"
fi
if [[ $case == bot-resume ]]; then
  # The fixture sends Fleet's stop command after observing this live subtree.
  sleep 180
fi
