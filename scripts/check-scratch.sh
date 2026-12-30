#!/usr/bin/env bash
# Run one Linux Fleet check using only disposable, disk-backed scratch.
set -euo pipefail

usage() { echo "usage: scripts/check-scratch.sh [--pg|--pg-suite] -- command [args...]" >&2; exit 64; }
refuse() { echo "check scratch: $*" >&2; exit 1; }
require_disk() {
  local path=$1 fs blocks block_size
  read -r fs blocks block_size < <(stat -f -c '%T %a %S' -- "$path") ||
    refuse "cannot read the filesystem for $path"
  case $fs in
    ext2/ext3|xfs|btrfs|zfs|f2fs) ;;
    *) refuse "$path is on $fs. Use the execution's disk-backed TMPDIR." ;;
  esac
  # The incident's fixture used roughly 4.9 GB, before adding the build's working files.
  ((blocks * block_size >= 8 * 1024 * 1024 * 1024)) ||
    refuse "$path has less than 8 GiB free"
  echo "check scratch: $path on $fs, $((blocks * block_size)) bytes free"
}

original_args=("$@")
with_pg=false
resource=go
case ${1:-} in
  --pg) with_pg=true; resource=scratch-pg; shift ;;
  --pg-suite) with_pg=true; resource=scratch-pg-suite; shift ;;
esac
[[ ${1:-} == -- && $# -gt 1 ]] || usage
shift
if [[ $(uname -s) != Linux ]]; then
  if $with_pg && [[ -n ${FLEET_EXECUTION_ID:-} ]]; then
    refuse 'PostgreSQL fixture requires Linux. Continue the Fleet task via a technical blocker with resumePlacement: postgresql_fixture.'
  fi
  refuse "requires Linux"
fi
[[ ${TMPDIR:-} == /* ]] || refuse "requires an absolute, disk-backed TMPDIR"
base=$(realpath -e -- "$TMPDIR") || refuse "TMPDIR does not exist"
require_disk "$base"
if [[ -n ${FLEET_GO_TEST_OUT:-} ]]; then
  # The test binaries and logs may be large. Check the output path too, before the check can fill it.
  output=$FLEET_GO_TEST_OUT
  while [[ ! -e $output && ! -L $output ]]; do output=$(dirname -- "$output"); done
  require_disk "$output"
fi

if [[ -n ${FLEET_HEAVY_CONTROL:-} ]]; then
  [[ -x ${FLEET_HEAVY_EXECUTOR:-} ]] || refuse "heavy command launcher unavailable"
  # A direct outer wrapper needs the same composite reservation as check.sh.
  if [[ $resource == scratch-pg && ${1##*/} == check.sh &&
        $(realpath -e -- "$1") == "$(dirname -- "$(realpath -e -- "$0")")/check.sh" ]]; then
    case ${2:-all} in
      go|smoke|all) resource=scratch-pg-suite ;;
    esac
  fi
  if ! "$FLEET_HEAVY_EXECUTOR" heavy-local held "$resource" 2>/dev/null; then
    exec "$FLEET_HEAVY_EXECUTOR" heavy-local "$resource" -- "$(realpath -e -- "$0")" "${original_args[@]}"
  fi
fi

scratch=$(mktemp -d "$base/fleet-check.XXXXXXXX")
pgdata=
cleanup() {
  local status=$? pid
  if [[ -n $pgdata && -f $pgdata/postmaster.pid ]]; then
    if ! read -r pid < "$pgdata/postmaster.pid" ||
      [[ ! $pid =~ ^[1-9][0-9]*$ || ! /proc/$pid/cwd -ef $pgdata ]] ||
      ! pg_ctl -D "$pgdata" -m immediate -w -t 15 stop; then
      echo "check scratch: PostgreSQL stop unconfirmed, keeping $scratch for execution cleanup" >&2
      exit 1
    fi
  fi
  rm -r --one-file-system -- "$scratch" || exit 1
  exit "$status"
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

export TMPDIR="$scratch" GOTMPDIR="$scratch" FLEET_CHECK_SCRATCH=1
export TMP="$TMPDIR" TEMP="$TMPDIR"
if $with_pg; then
  for bin in /usr/lib/postgresql/*/bin; do
    [[ ! -x $bin/initdb ]] || PATH="$bin:$PATH"
  done
  for tool in initdb pg_ctl psql; do
    command -v "$tool" >/dev/null || refuse "PostgreSQL fixture tool $tool is missing from PATH"
  done
  pgdata="$scratch/pg"
  # Keep the descriptor path for sockets only. Sandboxes need real paths for
  # their bind sources, and a Fleet execution's path can exceed sockaddr_un.
  exec 8<"$scratch"
  export FLEET_CHECK_SOCKET_DIR="/proc/$$/fd/8"
  export PGHOST="$FLEET_CHECK_SOCKET_DIR/pg" PGPORT=54339 PGUSER=postgres PGDATABASE=postgres
  unset PGHOSTADDR PGSERVICE FLEET_TEST_PG_CLUSTER
  export FLEET_TEST_PGDATA="$PGHOST" FLEET_TRIAL_PGDATA="$PGHOST"
  export FLEET_TEST_PGPORT="$PGPORT" FLEET_TRIAL_PGPORT="$PGPORT"
  LC_ALL=C.UTF-8 initdb -D "$pgdata" -U postgres -A trust -E UTF8 --no-sync --no-instructions >/dev/null
  if ! pg_ctl -D "$pgdata" -l "$pgdata/server.log" -w -t 60 \
    -o "-k $PGHOST -p $PGPORT -c listen_addresses= -c max_connections=400" start; then
    [[ ! -f $pgdata/server.log ]] || cat "$pgdata/server.log" >&2
    refuse "PostgreSQL needs a shell with Unix sockets, such as the native Fleet shell"
  fi
fi

"$@"
