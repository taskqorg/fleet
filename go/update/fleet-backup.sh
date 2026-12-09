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

restore_sha() {
    local kind=$1 key=$2 backup live
    if backup=$(sha256sum < "$mirror/$key") &&
       live=$(rclone cat "$source_bucket/$key" 2>/dev/null | sha256sum) &&
       [[ $backup == "$live" ]]; then
        printf 'garage_restore day=%s object=%s status=match sha256=%s\n' "$day" "$kind" "${backup%% *}"
    else
        printf 'garage_restore day=%s object=%s status=unverified reason=read_or_hash_failure\n' "$day" "$kind"
    fi
}

prove_restore() {
    local old= new= entry key
    if [[ -n $previous ]]; then
        # Prefer the smallest eligible objects to keep the read-back cheap.
        while IFS= read -r -d '' entry; do
            key=${entry#* }
            if [[ -z $old && "$mirror/$key" -ef "$previous/$key" ]]; then
                old=$key
            elif [[ -z $new && ! -e "$previous/$key" ]]; then
                new=$key
            fi
            if [[ -n $old && -n $new ]]; then break; fi
        done < <(find "$mirror" -type f -printf '%s %P\0' | sort -zn)
    fi
    if [[ -n $old ]]; then
        restore_sha reused "$old"
    else
        printf 'garage_restore day=%s object=reused status=unverified reason=no_candidate\n' "$day"
    fi
    if [[ -n $new ]]; then
        restore_sha new "$new"
    else
        printf 'garage_restore day=%s object=new status=unverified reason=no_candidate\n' "$day"
    fi
}

before=$(disk_free)
work=$(mktemp -d "$root/.garage.XXXXXXXX")
plain=
sampler=
cleanup() {
    if [[ -n $sampler ]]; then
        kill "$sampler" 2>/dev/null || true
        wait "$sampler" 2>/dev/null || true
    fi
    if [[ -n $plain ]]; then rm -f -- "$plain"; fi
    rm -rf -- "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
printf '%s\n' "$before" > "$work/free"
(while sleep 1; do disk_free >> "$work/free" || exit 1; done) &
sampler=$!

previous=
while IFS= read -r path; do
    if [[ ${path##*/} < $day && -d $path/garage/fleet && ! -L $path/garage/fleet ]]; then
        previous="$path/garage/fleet"
    fi
done < <(dated_backups)

set -a
# shellcheck source=/dev/null
. "$config/clickhouse.env"
# shellcheck source=/dev/null
. "$config/backup-garage.env"
set +a

# Checked before any work so a bad value fails at once, not after a whole backup.
keep=${FLEET_BACKUP_KEEP_DAYS:-2}
if [[ ! $keep =~ ^[1-9][0-9]{0,2}$ ]]; then
    printf 'fleet_backup: FLEET_BACKUP_KEEP_DAYS must be an integer from 1 to 999, got %q\n' "$keep" >&2
    exit 1
fi

# ClickHouse refuses an existing same-day destination. Pass credentials through stdin.
mkdir -p -- "$dest/garage"
printf 'X-ClickHouse-User: %s\nX-ClickHouse-Key: %s\n' "$CLICKHOUSE_USER" "$CLICKHOUSE_PASSWORD" |
curl -fsS -H @- http://127.0.0.1:9480/ \
  --data-binary "BACKUP DATABASE fleet TO File('$day/clickhouse')"

# rclone v1.60 can overwrite local files in place. Move replaced and removed names
# out of the staged tree first, so sync cannot write through a shared inode.
mkdir -- "$work/fleet"
if [[ -n $previous ]]; then
    cp -al -- "$previous/." "$work/fleet/"
fi
rclone sync "$source_bucket" "$work/fleet" --checksum --backup-dir "$work/replaced"
rm -rf -- "$work/replaced"
mv -T -- "$work/fleet" "$mirror"
mirror_bytes=$(du -sx -B1 -- ${previous:+"$previous"} "$mirror" | tail -n 1 | cut -f1)
proof=$(prove_restore)
printf '%s\n' "$proof"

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

# Keep the newest dated trees: 2 by default (owner, 2026-12-09: each tree is 45 to 53 GiB on pds18 and five
# of them filled the root volume). FLEET_BACKUP_KEEP_DAYS in backup-garage.env overrides it. Count retained
# trees first so du only charges inodes that disappear from the dated backup trees to the pruned directories.
mapfile -t days < <(dated_backups)
pruned_bytes=0
pruned_count=0
# With few trees kept, never prune after a read-back of today's tree failed: the older trees may be the good ones.
if [[ $proof == *reason=read_or_hash_failure* ]]; then
    printf 'fleet_backup day=%s prune=skipped reason=restore_unverified\n' "$day"
elif (("${#days[@]}" > keep)); then
    pruned_count=$(("${#days[@]}" - keep))
    du -sx -B1 -- "${days[@]:pruned_count}" "${days[@]:0:pruned_count}" > "$work/allocated"
    pruned_bytes=$(awk -F '\t' -v keep="$keep" 'NR > keep {bytes += $1} END {printf "%.0f\n", bytes}' "$work/allocated")
    disk_free >> "$work/free"
    rm -rf -- "${days[@]:0:pruned_count}"
fi
after=$(disk_free)
kill "$sampler" 2>/dev/null || true
wait "$sampler" 2>/dev/null || true
sampler=
printf '%s\n' "$after" >> "$work/free"
lowest=$(sort -n "$work/free" | sed -n '1p')
printf 'fleet_backup day=%s free_before_bytes=%s free_lowest_sample_bytes=%s free_after_bytes=%s garage_additional_bytes=%s pruned_days=%s pruned_allocated_bytes=%s\n' \
    "$day" "$before" "$lowest" "$after" "$mirror_bytes" "$pruned_count" "$pruned_bytes"
