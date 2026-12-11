# Reports contain only job-owned fields. Raw command output stays in the host journal.
backup_receipt() (
    set -e
    umask 077
    local root=$1 job=$2 status=$3 detail=$4 dir tmp
    dir="$root/.backup-receipts"
    mkdir -p -- "$dir" || return
    tmp=$(mktemp -- "$dir/.receipt.XXXXXXXX") || return
    trap 'rm -f -- "$tmp"' EXIT
    printf '%s\t%s\t%s\n' "$job" "$status" "$detail" > "$tmp" || return
    mv -T -- "$tmp" "$dir/${EPOCHREALTIME/./}-${tmp##*.}.receipt"
)
