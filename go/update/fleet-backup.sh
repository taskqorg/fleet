#!/bin/bash
# Runs as fleet from the existing user timer. PostgreSQL has its own job.
set -euo pipefail
umask 077
export LC_ALL=C
root=${1:-/backup/fleet}
config=${2:-/home/fleet/.config/fleet}
source_bucket=${3:-fleetstore:fleet}
day=$(date -u +%F)
dest="$root/$day"
mirror="$dest/garage/fleet"

# Bash expands this UTC date glob in ascending order. Skip unrelated backup paths.
dated_backups() {
    local path
    for path in "$root"/[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]; do
        if [[ -d $path && ! -L $path ]]; then
            printf '%s\n' "$path"
        fi
    done
}

disk_free() {
    df --output=avail -B1 -- "$root" | awk 'NR == 2 {print $1; found = 1} END {if (!found) exit 1}'
}

prove_restore() {
    local tree=$1 prior=$2 entry key first= reused= new= candidate backup live candidates
    candidates=$(mktemp -- "$work/objects.XXXXXXXX") || return
    # Read one dated tree directly. Hard links are ordinary files in this tree.
    find "$tree" -type f -size +0c -printf '%s %P\0' | sort -zn > "$candidates" || return
    while IFS= read -r -d '' entry; do
        key=${entry#* }
        if [[ -z $first ]]; then first=$key; fi
        if [[ -n $prior && -z $reused && "$tree/$key" -ef "$prior/$key" ]]; then
            reused=$key
        elif [[ -z $new && ( -z $prior || ! -e "$prior/$key" ) ]]; then
            new=$key
        fi
        if [[ -n $reused && -n $new ]]; then break; fi
    done < "$candidates"
    if [[ -z $first ]]; then
        printf 'garage_restore day=%s status=error reason=no_nonempty_object\n' "$day"
        return 1
    fi
    # Check membership and bytes without creating a second full local copy.
    if ! rclone check "$tree" "$source_bucket" --download; then
        printf 'garage_restore day=%s status=error reason=tree_check_failed\n' "$day"
        return 1
    fi
    for candidate in "${reused:-${new:-$first}}" "${reused:+$new}"; do
        [[ -n $candidate ]] || continue
        # Write an independent restored copy, and compare it with the source.
        if ! cp --reflink=never -- "$tree/$candidate" "$work/restored" ||
           ! backup=$(sha256sum < "$work/restored") ||
           ! live=$(rclone cat "$source_bucket/$candidate" | sha256sum) ||
           [[ $backup != "$live" ]]; then
            printf 'garage_restore day=%s status=error reason=sample_check_failed\n' "$day"
            return 1
        fi
        printf 'garage_restore day=%s status=match sha256=%s\n' "$day" "${backup%% *}"
    done
}

# The regression check sources prove_restore without starting the production job.
if [[ ${BASH_SOURCE[0]} != "$0" ]]; then return; fi

reporter=/opt/fleet/update/fleet-update
stage=setup
work=
plain=
sampler=
run_detail=
clickhouse_pruned_bytes=0
cleanup() {
    local status=$? outcome=ok
    trap - EXIT
    if [[ -n $sampler ]]; then
        kill "$sampler" 2>/dev/null || true
        wait "$sampler" 2>/dev/null || true
    fi
    if [[ -n $plain ]] && ! rm -f -- "$plain"; then status=1; fi
    if [[ -n $work ]] && ! rm -rf -- "$work"; then status=1; fi
    if ((status != 0)); then
        outcome=error
        run_detail="day=$day stage=$stage exit_status=$status clickhouse_pruned_allocated_bytes=$clickhouse_pruned_bytes"
    fi
    "$reporter" backup-report garage "$outcome" "$run_detail" || status=1
    exit "$status"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

before=$(disk_free)
stage=garage_retry_cleanup
pending_proof="$dest/.garage-proof-pending"
if [[ -e $pending_proof && ! -e $dest/.garage-verified ]]; then
    rm -rf -- "$mirror"
fi
stage=setup
work=$(mktemp -d "$root/.garage.XXXXXXXX")
printf '%s\n' "$before" > "$work/free"
(while sleep 1; do disk_free >> "$work/free" || exit 1; done) &
sampler=$!

previous=
while IFS= read -r path; do
    if [[ ${path##*/} < $day && -d $path/garage/fleet && ! -L $path/garage/fleet && ! -e $path/.garage-proof-pending ]]; then
        previous="$path/garage/fleet"
    fi
done < <(dated_backups)

set -a
# shellcheck source=/dev/null
. "$config/clickhouse.env"
# shellcheck source=/dev/null
. "$config/backup-garage.env"
set +a

# ClickHouse refuses an existing destination. Keep a completed copy for a
# same-day retry and send credentials through stdin headers.
stage=clickhouse
mkdir -p -- "$dest/garage"
if [[ ! -f $dest/.clickhouse-complete ]]; then
    # Only clean a partial copy owned by this job.
    if [[ -f $dest/.clickhouse-incomplete ]]; then rm -rf -- "$dest/clickhouse"; fi
    if [[ ! -e $dest/clickhouse ]]; then touch -- "$dest/.clickhouse-incomplete"; fi
    printf 'X-ClickHouse-User: %s\nX-ClickHouse-Key: %s\n' "$CLICKHOUSE_USER" "$CLICKHOUSE_PASSWORD" |
        curl -fsS -H @- http://127.0.0.1:9480/ \
            --data-binary "BACKUP DATABASE fleet TO File('$day/clickhouse')"
    touch -- "$dest/.clickhouse-complete"
    rm -f -- "$dest/.clickhouse-incomplete"
fi

# A successful ClickHouse copy makes older ClickHouse directories redundant
# even if Garage later fails. Keep the other parts of their dated backups.
stage=clickhouse_rotation
old_clickhouse=()
while IFS= read -r path; do
    if [[ $path != "$dest" && -d $path/clickhouse ]]; then old_clickhouse+=("$path/clickhouse"); fi
done < <(dated_backups)
if ((${#old_clickhouse[@]} > 0)); then
    clickhouse_pruned_bytes=$(du -scx -B1 -- "${old_clickhouse[@]}" | tail -n 1 | cut -f1)
    rm -rf -- "${old_clickhouse[@]}"
fi

stage=garage_sync
if [[ ! -d $mirror ]]; then
    touch -- "$pending_proof"
    # rclone v1.60 can overwrite local files in place. Move replaced and
    # removed names out of the stage before writing any shared inode.
    mkdir -- "$work/fleet"
    if [[ -n $previous ]]; then
        cp -al -- "$previous/." "$work/fleet/"
    fi
    rclone sync "$source_bucket" "$work/fleet" --checksum --backup-dir "$work/replaced"
    rm -rf -- "$work/replaced"
    mv -T -- "$work/fleet" "$mirror"
fi

# The age identity stays off this host. Remove plaintext even on failure.
stage=secrets
if [[ -f $config/backup-age.env ]]; then
    set -a
    # shellcheck source=/dev/null
    . "$config/backup-age.env"
    set +a
    plain=$(mktemp)
    tar -C "$FLEET_SECRET_DIR" -cf "$plain" .
    sops encrypt --age "$FLEET_BACKUP_AGE_RECIPIENT" --input-type binary --output-type json "$plain" > "$work/secrets.sops.json"
    mv -fT -- "$work/secrets.sops.json" "$dest/secrets.sops.json"
    rm -f -- "$plain"
    plain=
fi

stage=garage_proof
rm -f -- "$dest/.garage-verified"
touch -- "$pending_proof"
if proof=$(prove_restore "$mirror" "$previous"); then
    printf '%s\n' "$proof"
    mv -fT -- "$pending_proof" "$dest/.garage-verified"
    "$reporter" backup-report garage-restore ok "$proof"
else
    printf '%s\n' "$proof"
    "$reporter" backup-report garage-restore error "${proof:-garage_restore day=$day reason=read_failed}"
    exit 1
fi
mirror_bytes=$(du -sx -B1 -- ${previous:+"$previous"} "$mirror" | tail -n 1 | cut -f1)

stage=rotation
# Failed runs may leave a dated directory for ClickHouse retry. Only
# complete Garage trees count toward the two retained restore points.
mapfile -t days < <(dated_backups)
kept=()
legacy=()
expired=()
for ((i = ${#days[@]} - 1; i >= 0; i--)); do
    path=${days[i]}
    if [[ -d $path/garage/fleet && -f $path/.garage-verified && ${#kept[@]} -lt 2 ]]; then
        kept+=("$path")
    elif [[ -d $path/garage/fleet && ! -e $path/.garage-proof-pending && ! -e $path/.garage-verified ]]; then
        legacy+=("$path")
    else
        expired+=("$path")
    fi
done
# Legacy trees carry no proof outcome. Preserve them until two dated trees
# with recorded successful proofs are available.
if ((${#kept[@]} < 2)); then kept+=("${legacy[@]}"); else expired+=("${legacy[@]}"); fi
pruned_bytes=0
if ((${#expired[@]} > 0)); then
    # du counts each hard-linked inode against the first tree that names it.
    du -sx -B1 -- "${kept[@]}" "${expired[@]}" > "$work/allocated"
    pruned_bytes=$(awk -F '\t' -v keep="${#kept[@]}" 'NR > keep {bytes += $1} END {printf "%.0f\n", bytes}' "$work/allocated")
    disk_free >> "$work/free"
    rm -rf -- "${expired[@]}"
fi
after=$(disk_free)
kill "$sampler" 2>/dev/null || true
wait "$sampler" 2>/dev/null || true
sampler=
printf '%s\n' "$after" >> "$work/free"
lowest=$(sort -n "$work/free" | sed -n '1p')
run_detail=$(printf 'day=%s free_before_bytes=%s free_lowest_sample_bytes=%s free_after_bytes=%s garage_additional_bytes=%s pruned_days=%s garage_pruned_allocated_bytes=%s clickhouse_pruned_allocated_bytes=%s' \
    "$day" "$before" "$lowest" "$after" "$mirror_bytes" "${#expired[@]}" "$pruned_bytes" "$clickhouse_pruned_bytes")
printf 'fleet_backup %s\n' "$run_detail"
