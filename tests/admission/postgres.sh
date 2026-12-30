#!/bin/bash
set -euo pipefail
umask 077
name=$1
[[ $name == A || $name == C ]]
[[ $PGHOST == /proc/*/fd/8/pg && $PGHOST == "$FLEET_TEST_PGDATA" && $FLEET_CHECK_SCRATCH == 1 ]]
if [[ $MIX_MODE == disabled ]]; then
  [[ -z ${FLEET_HEAVY_COMMAND_SCOPE:-} ]]
else
  [[ $FLEET_HEAVY_COMMAND_KIND == scratch-pg && $FLEET_HEAVY_COMMAND_SCOPE == "$MIX_ROOT"/heavy-* ]]
fi
[[ $(psql -XAtq -v ON_ERROR_STOP=1 -c "show listen_addresses") == "" ]]
printf '%s\n' "$PGHOST" > "$MIX_ROOT/$name.socket"
realpath -e -- "$PGHOST" > "$MIX_ROOT/$name.pgdir"
cat /proc/self/cgroup > "$MIX_ROOT/$name.cgroup"
# One append-only start alongside the reservation journal. The query result
# identifies the real backend, and clock_timestamp is read on the server.
printf '%s %s\n' "$(date -u +%s%N)" "$$" >> "$MIX_ROOT/$name.launch"
# Use the native Go alias inside the PostgreSQL bundle. The compiled child
# lives until this script exits and must appear in the very same cgroup.
go build -o "$TMPDIR/admission-go" "$MIX_WORK_SOURCE"
"$TMPDIR/admission-go" &
go_pid=$!
trap 'kill "$go_pid" 2>/dev/null; wait "$go_pid" || :' EXIT
end=$((SECONDS+110))
while ((SECONDS < end)); do
  value=$(psql -X -Atq -v ON_ERROR_STOP=1 -c 'select pg_backend_pid(),(extract(epoch from clock_timestamp())*1000000000)::bigint,sum(i::bigint) from generate_series(1,100000) i')
  [[ $value =~ ^[0-9]+\|[0-9]+\|5000050000$ ]]
  printf '%s %s\n' "$(date -u +%s%N)" "$value" >> "$MIX_ROOT/$name.work"
  if [[ $name == C ]]; then sleep 1; exit 0; fi
  if [[ -f $MIX_ROOT/A.end ]]; then exit 0; fi
  sleep 0.30
done
echo "PG gate timeout: $name" >&2
exit 1
