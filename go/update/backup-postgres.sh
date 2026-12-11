#!/bin/bash
# Invoked by the root-owned Fleet updater. Write the backup tree only as fleet.
set -euo pipefail

root=$1
as_fleet() { runuser -u fleet -- "$@"; }

day=$(date -u +%Y%m%d)
name=fleet-$day.dump
as_fleet mkdir -m 0700 -p -- "$root/daily"
runtime_rejection="/run/fleet-backup-reports/$name.rejected"
if as_fleet test -s "$root/daily/$name" &&
   ! as_fleet test -e "$root/.proofs/$name.rejected" &&
   ! as_fleet test -e "$runtime_rejection"; then
    printf 'archive=daily/%s bytes=%s same_day=true\n' "$name" "$(as_fleet stat -c %s -- "$root/daily/$name")"
else
    # Timestamp the recovery point at the start of the dump.
    started=$(date +%s)
    tmp=$(as_fleet mktemp -- "$root/daily/.$name.XXXXXX")
    trap 'as_fleet rm -f -- "$tmp"' EXIT
    runuser -u postgres -- nice -n 19 ionice -c 3 pg_dump --no-password -Fc --compress=lz4 -d fleet |
        as_fleet dd "of=$tmp" conv=fsync status=none
    as_fleet test -s "$tmp"
    as_fleet touch -d "@$started" -- "$tmp"
    as_fleet mv -T -- "$tmp" "$root/daily/$name"
    as_fleet rm -f -- "$root/.proofs/$name.rejected" "$runtime_rejection"
    as_fleet sync -f "$root/daily"
    printf 'archive=daily/%s bytes=%s\n' "$name" "$(as_fleet stat -c %s -- "$root/daily/$name")"
fi

# Measure free space around retention, including removal of old weekly hard links.
as_fleet /bin/bash -euo pipefail -c '
    root=$1
    shopt -s nullglob
    daily=("$root"/daily/fleet-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9].dump)
    weekly=("$root"/weekly/fleet-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9].dump)
    count=$(("${#daily[@]}" - 2))
    expired=("${weekly[@]}")
    if ((count > 0)); then expired+=("${daily[@]:0:count}"); fi
    if (("${#expired[@]}" > 0)); then
        free_before=$(df --output=avail -B1 -- "$root" | tail -1)
        rm -f -- "${expired[@]}"
        for path in "${expired[@]}"; do
            if [[ $path == "$root"/daily/* ]]; then rm -f -- "$root/.proofs/${path##*/}" "$root/.proofs/${path##*/}.rejected" "/run/fleet-backup-reports/${path##*/}.rejected"; fi
        done
        free_after=$(df --output=avail -B1 -- "$root" | tail -1)
        printf "pruned_archives=%s free_before_bytes=%s free_after_bytes=%s\n" "${#expired[@]}" "$free_before" "$free_after"
    fi
' _ "$root"
