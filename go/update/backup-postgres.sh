#!/bin/bash
# Invoked by the root-owned updater. Access the nightly tree only as fleet.
set -euo pipefail
export TZ=UTC LC_ALL=C

root=$1
restore_script=$2
mode=$3
as_fleet() { runuser -u fleet -- env TZ=UTC LC_ALL=C "$@"; }
# Pass the embedded function separately: runuser gives the receipt fleet ownership.
report_script=$4
receipt_dir=${6:-}
report() { as_fleet /bin/bash -c "$report_script" _ --receipt "$receipt_dir" "$job" "$1" "$2"; }

job=postgres-backup
if [[ $mode == prove ]]; then job=postgres-restore; fi
detail=setup
tmp=
receipt_failed=0
finish() {
    local status=$?
    trap - EXIT
    if [[ -n $tmp ]]; then as_fleet rm -f -- "$tmp" || status=1; fi
    if ((status == 0)); then report ok "$detail" || status=1
    else report failed "$detail" || true
    fi
    if ((receipt_failed)); then status=1; fi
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
    # A manual rerun must preserve an already proved snapshot of the same day.
    if ! as_fleet /bin/bash -euo pipefail -c '
        [[ -f $1 && ! -L $1 && -s $1 && -f $1.verified && ! -L $1.verified ]] &&
            [[ $(stat -c "%i %s %y" -- "$1") == "$(cat -- "$1.verified")" ]]
    ' _ "$archive"; then
        tmp=$(as_fleet mktemp -- "$daily/.fleet-$day.XXXXXX")
        started=$(date -u +%s)
        # pipefail prevents an interrupted stream replacing a completed archive.
        runuser -u postgres -- nice -n 19 ionice -c 3 pg_dump --no-password -Fc --compress=lz4 -d fleet |
            as_fleet dd "of=$tmp" conv=fsync status=none
        as_fleet test -s "$tmp"
        as_fleet touch -d "@$started" -- "$tmp"
        as_fleet mv -fT -- "$tmp" "$archive"
        as_fleet rm -f -- "$archive.verified"
        as_fleet sync -- "$daily"
    fi
    detail="archive=daily/${archive##*/} bytes=$(as_fleet stat -c %s -- "$archive")"
else
    archives=$(as_fleet find "$daily" -maxdepth 1 -regextype posix-extended -type f -regex '.*/fleet-[0-9]{8}\.dump' -printf '%f\n' | sort -r)
    name=${archives%%$'\n'*}
    detail=no_nightly_archive
    [[ -n $name ]]
    archive="$daily/$name"
    detail="restore archive=daily/$name"
    # Open only as fleet and publish the proof for this file after a full restore.
    identity=$(as_fleet stat -c "%i %s %y" -- "$archive")
    # The dump starts this proof and the timer repeats it: a dump that is already proved is not restored again.
    if as_fleet test -f "$archive.verified" -a ! -L "$archive.verified" &&
        [[ $(as_fleet cat -- "$archive.verified") == "$identity" ]]; then
        proof=already_verified
    elif ! proof=$(as_fleet /bin/bash -c "$restore_script" _ "$archive"); then
        as_fleet rm -f -- "$archive.verified"
        exit 1
    fi
    as_fleet /bin/bash -euo pipefail -c '
        [[ $(stat -c "%i %s %y" -- "$1") == "$2" ]]
        tmp=$(mktemp -- "$1.verified.XXXXXX")
        trap '\''rm -f -- "$tmp"'\'' EXIT
        printf "%s\n" "$2" > "$tmp"
        sync -- "$tmp"
        mv -fT -- "$tmp" "$1.verified"
        sync -- "${1%/*}"
    ' _ "$archive" "$identity"
    detail="archive=daily/$name $proof"
fi
report ok "$detail" || receipt_failed=1
printf '%s %s\n' "$job" "$detail"

# Keep the newest dump and one predecessor. Prefer a verified predecessor
# until the newest dump itself has a valid restore proof.
job=postgres-retention
detail=rotation
bytes=$(as_fleet /bin/bash -euo pipefail -c '
    cd "$1"
    shopt -s nullglob
    archives=$(find daily -maxdepth 1 -regextype posix-extended -type f -regex "daily/fleet-[0-9]{8}\.dump" | sort -r)
    mapfile -t dumps <<< "$archives"
    newest=${dumps[0]}
    previous=${dumps[1]:-}
    verified() {
        local marker="$1.verified" identity
        [[ -f $marker && ! -L $marker ]] &&
            identity=$(stat -c "%i %s %y" -- "$1") &&
            [[ $(cat -- "$marker") == "$identity" ]]
    }
    if ! verified "$newest"; then
        for path in "${dumps[@]:1}"; do
            if verified "$path"; then
                previous=$path
                break
            fi
        done
    fi
    files=()
    for path in "${dumps[@]:1}"; do
        if [[ $path != "$previous" ]]; then
            files+=("$path" "$path.verified")
        fi
    done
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
' _ "$root")
detail="pruned_allocated_bytes=$bytes"
printf '%s %s\n' "$job" "$detail"
