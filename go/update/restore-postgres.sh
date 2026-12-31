#!/bin/bash
# Restore a Fleet custom archive without using the live PostgreSQL cluster.
set -euo pipefail
umask 077
archive=$1
unset PGSERVICE PGOPTIONS
pg=$(pg_config --bindir)
scratch=$(mktemp -d -- "${3:-/var/tmp}/fleet-pg-restore.XXXXXX")
cleanup() {
    if "$pg/pg_ctl" -D "$scratch/data" status >/dev/null 2>&1; then
        "$pg/pg_ctl" -D "$scratch/data" -m immediate -w stop >/dev/null || return
    fi
    rm -rf -- "$scratch"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

# Parallel pg_restore reopens the archive by name, so an archive on stdin (the pre-deploy check, whose
# directory only root reads) is first copied into the private scratch directory.
if [[ $archive == - ]]; then
    archive=$scratch/archive.dump
    cat > "$archive"
    [[ -s $archive ]]
    archive_copy=1
else
    [[ -f $archive && ! -L $archive && -s $archive ]]
fi
jobs=$(nproc)
jobs=$((jobs < 4 ? jobs : 4))
"$pg/initdb" -D "$scratch/data" --auth=peer --no-instructions >/dev/null
# No TCP listener. Port 5432 is used only in the private socket's filename.
# The scratch cluster is thrown away: no durability work (fsync, WAL, checkpoints, autovacuum) slows the restore.
"$pg/pg_ctl" -D "$scratch/data" -l "$scratch/postgres.log" \
    -o "-c listen_addresses='' -c unix_socket_directories='$scratch' -p 5432 -c fsync=off -c synchronous_commit=off -c full_page_writes=off -c wal_level=minimal -c max_wal_senders=0 -c max_wal_size=16GB -c checkpoint_timeout=1h -c autovacuum=off -c maintenance_work_mem=512MB" \
    -w start >/dev/null
"$pg/createdb" -w -h "$scratch" -p 5432 fleet_restore
"$pg/psql" -Xwq -h "$scratch" -p 5432 -d fleet_restore -v ON_ERROR_STOP=1 -c 'CREATE ROLE fleet_app NOLOGIN'
"$pg/pg_restore" -w -h "$scratch" -p 5432 -d fleet_restore --jobs="$jobs" \
    --exit-on-error --no-owner --no-privileges "$archive"
counts=$("$pg/psql" -XwAt -F ' ' -h "$scratch" -p 5432 -d fleet_restore -v ON_ERROR_STOP=1 -c "
SELECT (SELECT count(*) FROM pg_tables WHERE schemaname = 'public'),
       (SELECT count(*) FROM public.schema_migration),
       (SELECT count(*) FROM public.task),
       (SELECT count(*) FROM public.execution)")
read -r tables migrations tasks executions <<< "$counts"
((tables >= 3 && migrations > 0))
bytes=${2:-}
if [[ -z ${archive_copy:-} ]]; then bytes=$(stat -c %s -- "$archive"); fi
[[ $bytes =~ ^[1-9][0-9]*$ ]]
cleanup
trap - EXIT
printf 'bytes=%s tables=%s schema_migration_rows=%s task_rows=%s execution_rows=%s\n' \
    "$bytes" "$tables" "$migrations" "$tasks" "$executions"
