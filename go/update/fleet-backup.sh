#!/bin/bash
# Runs as fleet from the existing user timer. PostgreSQL has its own job.
set -euo pipefail
umask 077
export LC_ALL=C
# Reports contain only job-owned fields. Raw command output stays in the host journal.
write_backup_receipt() (
    set -e
    umask 077
    local dir=$1 job=$2 status=$3 detail=$4 receipt=$5 tmp
    mkdir -p -- "$dir" || return
    tmp=$(mktemp -- "$dir/.receipt.XXXXXXXX") || return
    trap 'rm -f -- "$tmp"' EXIT
    printf '%s\t%s\t%s\n' "$job" "$status" "$detail" > "$tmp" || return
    sync -- "$tmp" || return
    mv -T -- "$tmp" "$dir/$receipt" || return
    sync -- "$dir" "${dir%/*}"
)

backup_receipt() {
    local receipt
    printf -v receipt '%s-%04x%04x.%s' "${EPOCHREALTIME/./}" "$RANDOM" "$RANDOM" "${receipt_suffix:-receipt}"
    if [[ -n $1 ]]; then
        write_backup_receipt "$1" "$2" "$3" "$4" "$receipt"
        return
    fi
    # Keep receipts across reboots. The separate runtime filesystem remains
    # writable when host storage is full or read-only.
    # Reuse the name if the durable copy becomes visible before its sync fails.
    write_backup_receipt "$HOME/data/backup-receipts" "$2" "$3" "$4" "$receipt" ||
        write_backup_receipt "${5:-/run/user/$(id -u)/fleet-backup-receipts}" "$2" "$3" "$4" "$receipt"
}

# The updater invokes the same writer as fleet for its PostgreSQL jobs.
if [[ ${1:-} == --receipt ]]; then
    backup_receipt "${@:2}"
    exit
fi

root=${1:-/backup/fleet}
config=${2:-/home/fleet/.config/fleet}
source_bucket=${3:-fleetstore:fleet}
receipt_dir=${4:-}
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

# A failed run can leave a dated directory without a completed Garage mirror.
dated_garage_trees() {
    local path
    while IFS= read -r path; do
        if [[ -d $path/garage/fleet && ! -L $path/garage && ! -L $path/garage/fleet ]]; then
            printf '%s\n' "$path"
        fi
    done < <(dated_backups)
}

disk_free() {
    df --output=avail -B1 -- "$root" | awk 'NR == 2 {print $1; found = 1} END {if (!found) exit 1}'
}

prove_restore() {
    local tree=$1 counts objects bytes files expected matched unmatched still_listed deleted=0
    counts=$(find "$tree" -type f -printf '%s\n' |
        awk '{bytes += $1; if ($1 > 0) objects++} END {printf "%d %.0f %d\n", objects, bytes, NR}') || return
    read -r objects bytes files <<< "$counts"
    if ((objects == 0)); then
        printf 'garage_restore day=%s status=failed reason=no_nonempty_objects\n' "$day" >&2
        return 1
    fi
    # Stream the restore from this tree alone. A hard link is a complete local
    # file, even if every older tree is removed. Compare the stream with Garage.
    # Missing source paths are adjudicated below. A missing destination, difference
    # or read error still fails the batch, even if the source later disappears.
    local batch failed=0
    : > "$work/matched" || return
    for batch in "$work"/batch.*; do
        rclone check "$source_bucket" "$tree" --download --one-way --no-traverse --files-from-raw "$batch" --match "$work/match" >&2 || failed=1
        cat -- "$work/match" >> "$work/matched" || return
        rm -f -- "$work/match" || return
    done
    ((failed == 0)) || return 1
    expected=$(wc -l < "$inventory") || return
    sort -- "$work/matched" > "$work/matched.sorted" || return
    if ! cmp -s -- "$inventory" "$work/matched.sorted"; then
        comm --check-order -23 -- "$inventory" "$work/matched.sorted" > "$work/unmatched" || return
        unmatched=$(wc -l < "$work/unmatched") || return
        matched=$(wc -l < "$work/matched.sorted") || return
        if ((unmatched == 0 || matched + unmatched != expected)); then
            printf 'garage_restore day=%s status=failed reason=inventory_mismatch inventory=%s tree_files=%s matched=%s inventory_not_matched=%s\n' \
                "$day" "$expected" "$files" "$matched" "$unmatched" >&2
            return 1
        fi
        # The filtered check can omit paths absent on both sides. Only a complete
        # fresh listing may confirm that every unmatched path left the source.
        if ! rclone lsf "$source_bucket" --recursive --files-only | sort > "$work/fresh"; then
            printf 'garage_restore day=%s status=failed fresh_listing=failed not_matched_absent_from_source=unknown\n' "$day" >&2
            return 1
        fi
        comm --check-order -12 -- "$work/unmatched" "$work/fresh" > "$work/still_listed" || return
        still_listed=$(wc -l < "$work/still_listed") || return
        deleted=$((unmatched - still_listed))
        if ((still_listed > 0)); then
            printf 'garage_restore day=%s status=failed reason=inventory_mismatch inventory=%s tree_files=%s matched=%s not_matched_absent_from_source=%s not_matched_still_listed=%s\n' \
                "$day" "$expected" "$files" "$matched" "$deleted" "$still_listed" >&2
            return 1
        fi
    fi
    if ((files != expected || deleted > 0)); then
        # Keep staged copies of deleted paths, but reject any file outside the inventory.
        find "$tree" -type f -printf '%P\0' | sort -z > "$work/restored" || return
        tr '\n' '\0' < "$inventory" > "$work/inventory.nul" || return
        comm -z --check-order -13 -- "$work/inventory.nul" "$work/restored" > "$work/extra" || return
        if [[ -s $work/extra ]] || ((files < expected - deleted)); then
            printf 'garage_restore day=%s status=failed reason=inventory_mismatch\n' "$day" >&2
            return 1
        fi
    fi
    printf 'tree=%s/garage/fleet objects=%s bytes=%s source_deleted=%s\n' "$day" "$objects" "$bytes" "$deleted"
}

step_name=
step_started=
# The running stage ends with its times (the coordinator makes a span of it), then stage $1 starts; "" starts none.
step() {
    local now=${EPOCHREALTIME/./}
    if [[ -n $step_name ]]; then
        receipt_suffix=step backup_receipt "$receipt_dir" "$step_name" "${2:-ok}" "$step_started $now" || true
    fi
    step_name=$1 step_started=$now
}

work=
plain=
sampler=
stage=setup
receipt_failed=0
finish() {
    local status=$?
    trap - EXIT
    if ((status == 0)); then step ""; else step "" failed; fi
    if [[ -n $sampler ]]; then
        kill "$sampler" 2>/dev/null || true
        wait "$sampler" 2>/dev/null || true
    fi
    if [[ -n $plain ]]; then rm -f -- "$plain" || status=1; fi
    if [[ -n $work ]]; then rm -rf -- "$work" || status=1; fi
    if ((status == 0)); then backup_receipt "$receipt_dir" fleet-backup ok "$stage" || status=1
    else backup_receipt "$receipt_dir" fleet-backup failed "day=$day stage=$stage" || true
    fi
    if ((receipt_failed)); then status=1; fi
    exit "$status"
}
trap finish EXIT
trap 'exit 1' HUP INT TERM
before=$(disk_free)
work=$(mktemp -d "$root/.garage.XXXXXXXX")
printf '%s\n' "$before" > "$work/free"
(while sleep 1; do disk_free >> "$work/free" || exit 1; done) &
sampler=$!

previous=
while IFS= read -r path; do
    if [[ ${path##*/} < $day ]]; then
        previous="$path/garage/fleet"
    fi
done < <(dated_garage_trees)

set -a
# shellcheck source=/dev/null
. "$config/clickhouse.env"
# shellcheck source=/dev/null
. "$config/backup-garage.env"
set +a

keep=${FLEET_BACKUP_KEEP_DAYS:-2}
if [[ ! $keep =~ ^[1-9][0-9]{0,2}$ ]]; then
    printf 'fleet_backup: FLEET_BACKUP_KEEP_DAYS must be an integer from 1 to 999\n' >&2
    exit 1
fi
stage=clickhouse; step clickhouse
# ClickHouse refuses an existing same-day destination. Pass credentials through stdin.
# The server does the copy, so this unit's limits do not bind it: at full speed it stalled PDS18 every night (P-602).
mkdir -p -- "$dest/garage"
clickhouse_result=$(printf 'X-ClickHouse-User: %s\nX-ClickHouse-Key: %s\n' "$CLICKHOUSE_USER" "$CLICKHOUSE_PASSWORD" |
    curl -fsS -H @- -H 'X-ClickHouse-Format: TabSeparated' 'http://127.0.0.1:9480/?wait_end_of_query=1' \
        --data-binary "BACKUP DATABASE fleet TO File('$day/clickhouse') SETTINGS max_backup_bandwidth = 20000000")
[[ $clickhouse_result == *$'\t'BACKUP_CREATED ]]

# A successful new ClickHouse copy supersedes every earlier day's copy.
stage=clickhouse_rotation; step clickhouse_rotation
clickhouse_pruned_bytes=0
while IFS= read -r path; do
    if [[ ${path##*/} < $day && -d $path/clickhouse && ! -L $path/clickhouse ]]; then
        bytes=$(du -sx -B1 -- "$path/clickhouse" | cut -f1)
        rm -rf -- "$path/clickhouse"
        clickhouse_pruned_bytes=$((clickhouse_pruned_bytes + bytes))
    fi
done < <(dated_backups)

stage=garage_inventory; step garage_inventory
inventory="$work/inventory"
# rclone's standard path encoding escapes control characters, including line
# breaks, so lsf paths can be passed directly to --files-from-raw.
rclone lsf "$source_bucket" --recursive --files-only --hash MD5 --format hp --separator '  ' > "$work/source-hashes"
cut -d ' ' -f3- "$work/source-hashes" | sort > "$inventory"
# rclone v1.60 keeps every entry of a directory it lists: sync and check over 1.3 million
# objects took over 7 GB and drove PDS18 into swap (P-2941). With --no-traverse, copy and
# check look up only the named files, so memory follows the batch (under 400 MB measured).
split -l 100000 -- "$inventory" "$work/batch."

stage=garage_sync; step garage_sync
# rclone v1.60 can overwrite local files in place. Move replaced and removed names
# out of the staged tree first, so copy cannot write through a shared inode.
mkdir -- "$work/fleet"
if [[ -n $previous ]]; then
    cp -al -- "$previous/." "$work/fleet/"
fi
# copy removes nothing, so unlink the staged names that left the source first.
# Local names can hold a newline: compare NUL-ended, or a fragment of one could name a file outside the tree.
find "$work/fleet" ! -type d -printf '%P\0' | sort -z > "$work/staged"
comm -z -23 -- "$work/staged" <(tr '\n' '\0' < "$inventory") > "$work/removed"
(cd -- "$work/fleet" && xargs -r -0 -a "$work/removed" rm -f --)
find "$work/fleet" -mindepth 1 -type d -empty -delete
# Match the inventory's checksum and path against the staged files. Use
# md5sum's NUL format so unusual local names cannot match a different key.
# A missing hash stays in the copy set. The independent byte proof still
# checks the whole inventory, including everything reused here.
(cd -- "$work/fleet" && find . -type f -print0 |
    xargs -r -0 md5sum --zero --) | sed -z 's|  \./|  |' | sort -z > "$work/staged-hashes"
tr '\n' '\0' < "$work/source-hashes" | sort -z > "$work/source-hashes.sorted"
comm -z --check-order -23 -- "$work/source-hashes.sorted" "$work/staged-hashes" |
    cut -z -d ' ' -f3- | tr '\0' '\n' | sort > "$work/to-copy"
split -l 100000 -- "$work/to-copy" "$work/copy."
for batch in "$work"/copy.*; do
    [[ -f $batch ]] || break
    rclone copy "$source_bucket" "$work/fleet" --checksum --no-traverse --backup-dir "$work/replaced" \
        --files-from-raw "$batch"
done
rm -rf -- "$work/replaced"
stage=garage_restore; step garage_restore
if proof=$(prove_restore "$work/fleet"); then
    printf 'garage_restore status=match %s\n' "$proof"
    backup_receipt "$receipt_dir" garage-restore ok "$proof" || receipt_failed=1
else
    backup_receipt "$receipt_dir" garage-restore failed "tree=$day/garage/fleet read_or_comparison_failed"
    exit 1
fi
stage=garage_publish; step garage_publish
mv -T -- "$work/fleet" "$mirror"
mirror_bytes=$(du -sx -B1 -- ${previous:+"$previous"} "$mirror" | tail -n 1 | cut -f1)

stage=secrets; step secrets
# The age identity stays off this host. Remove plaintext even on failure.
if [[ -f $config/backup-age.env ]]; then
    set -a
    # shellcheck source=/dev/null
    . "$config/backup-age.env"
    set +a
    plain=$(mktemp)
    tar -C "$FLEET_SECRET_DIR" -cf "$plain" .
    sops encrypt --age "$FLEET_BACKUP_AGE_RECIPIENT" --input-type binary --output-type json "$plain" > "$dest/secrets.sops.json"
    rm -f -- "$plain"
    plain=
fi

# Count retained trees first so du only charges inodes removed from the backup.
stage=dated_rotation; step dated_rotation
mapfile -t days < <(dated_garage_trees)
pruned_bytes=0
pruned_count=0
if (("${#days[@]}" > keep)); then
    pruned_count=$(("${#days[@]}" - keep))
    du -sx -B1 -- "${days[@]:pruned_count}" "${days[@]:0:pruned_count}" > "$work/allocated"
    pruned_bytes=$(awk -F '\t' -v keep="$keep" 'NR > keep {bytes += $1} END {printf "%.0f\n", bytes}' "$work/allocated")
    disk_free >> "$work/free"
    rm -rf -- "${days[@]:0:pruned_count}"
fi
step ""
after=$(disk_free)
kill "$sampler" 2>/dev/null || true
wait "$sampler" 2>/dev/null || true
sampler=
printf '%s\n' "$after" >> "$work/free"
lowest=$(sort -n "$work/free" | sed -n '1p')
stage="day=$day free_before_bytes=$before free_lowest_sample_bytes=$lowest free_after_bytes=$after garage_additional_bytes=$mirror_bytes pruned_days=$pruned_count pruned_allocated_bytes=$pruned_bytes clickhouse_pruned_allocated_bytes=$clickhouse_pruned_bytes"
printf 'fleet_backup %s\n' "$stage"
