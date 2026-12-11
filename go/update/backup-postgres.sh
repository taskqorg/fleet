#!/bin/bash
# Invoked by the root-owned updater. Access the nightly tree only as fleet.
set -euo pipefail
export TZ=UTC LC_ALL=C

root=$1
restore_script=$2
mode=$3
as_fleet() { runuser -u fleet -- "$@"; }
# Pass the embedded function separately: runuser gives the receipt fleet ownership.
report_script=$4
report() { as_fleet /bin/bash -c "$report_script" _ --receipt "$root" "$job" "$1" "$2"; }

job=postgres-backup
if [[ $mode == prove ]]; then job=postgres-restore; fi
detail=setup
tmp=
finish() {
    local status=$?
    trap - EXIT
    if [[ -n $tmp ]]; then as_fleet rm -f -- "$tmp" || status=1; fi
    if ((status == 0)); then report ok "$detail" || status=1
    else report failed "$detail" || true
    fi
    exit "$status"
}
trap finish EXIT
trap 'exit 1' HUP INT TERM

# Root-owned lock serializes same-day replacement with the restore and rotation.
exec 9>"$5"
flock 9
daily="$root/daily"
as_fleet mkdir -m 0700 -p -- "$daily"
if [[ $mode == dump ]]; then
    day=$(date -u +%Y%m%d)
    archive="$daily/fleet-$day.dump"
    detail="dump archive=daily/${archive##*/}"
    tmp=$(as_fleet mktemp -- "$daily/.fleet-$day.XXXXXX")
    started=$(date -u +%s)
    # pipefail prevents an interrupted stream replacing a completed archive.
    runuser -u postgres -- nice -n 19 ionice -c 3 pg_dump --no-password -Fc --compress=lz4 -d fleet |
        as_fleet dd "of=$tmp" conv=fsync status=none
    as_fleet test -s "$tmp"
    as_fleet touch -d "@$started" -- "$tmp"
    as_fleet mv -fT -- "$tmp" "$archive"
    detail="archive=daily/${archive##*/} bytes=$(as_fleet stat -c %s -- "$archive")"
else
    archives=$(as_fleet find "$daily" -maxdepth 1 -regextype posix-extended -type f -regex '.*/fleet-[0-9]{8}\.dump' -printf '%f\n' | sort -r)
    name=${archives%%$'\n'*}
    detail=no_nightly_archive
    [[ -n $name ]]
    archive="$daily/$name"
    detail="restore archive=daily/$name"
    # Open only as fleet and publish the proof for this file after a full restore.
    if ! proof=$(as_fleet /bin/bash -c "$restore_script" _ "$archive"); then
        as_fleet rm -f -- "$archive.verified"
        exit 1
    fi
    as_fleet /bin/bash -euo pipefail -c '
        tmp=$(mktemp -- "$1.verified.XXXXXX")
        trap '\''rm -f -- "$tmp"'\'' EXIT
        TZ=UTC stat -c "%i %s %y" -- "$1" > "$tmp"
        mv -fT -- "$tmp" "$1.verified"
    ' _ "$archive"
    detail="archive=daily/$name $proof"
    report ok "$detail"
    printf '%s\n' "$detail"
    # Rotate only after today's archive is proved. The older tree may be the last good copy.
    job=postgres-retention
    detail=rotation
    bytes=$(as_fleet /bin/bash -euo pipefail -c '
        cd "$1"
        shopt -s nullglob
        files=()
        while IFS= read -r name; do
            [[ -n $name ]] && files+=("daily/$name" "daily/$name.verified")
        done < <(printf "%s\n" "$2" | tail -n +3)
        for path in weekly/fleet-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9].dump; do
            [[ -f $path && ! -L $path ]] && files+=("$path")
        done
        bytes=0
        for path in "${files[@]}"; do
            if [[ -f $path && ! -L $path ]]; then
                read -r blocks links < <(stat -c "%b %h" -- "$path")
                rm -- "$path"
                if ((links == 1)); then bytes=$((bytes + blocks * 512)); fi
            fi
        done
        printf "%s\n" "$bytes"
    ' _ "$root" "$archives")
    detail="pruned_allocated_bytes=$bytes"
fi
printf '%s %s\n' "$job" "$detail"
