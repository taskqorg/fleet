#!/usr/bin/env bash
set -euo pipefail
MIX_ROOT=$1
label=$2
executor=$3
case "$label" in
  A) kind=chrome ;;
  B) kind=scratch-pg ;;
  *) exit 1 ;;
esac

# Both parents must have made useful progress and the third must be parked.
# Keep the same two first acquisitions as the local-queue comparison.
deadline=$((SECONDS+90))
until [[ -s "$MIX_ROOT/C.busy" && -s "$MIX_ROOT/A.work" && -s "$MIX_ROOT/B.work" ]]; do
  ((SECONDS < deadline)) || exit 1
  sleep 0.1
done
[[ -n $FLEET_HEAVY_COMMAND_SCOPE ]]
status=0
"$executor" heavy-local "$kind" -- touch "$MIX_ROOT/$label.unexpected-start" \
  > "$MIX_ROOT/$label.order.reply" 2>&1 || status=$?
error=$(<"$MIX_ROOT/$label.order.reply")
[[ $status != 0 && "$error" == *"nested heavy command exceeds its enclosing reservation"* ]]
[[ ! -e "$MIX_ROOT/$label.unexpected-start" ]]
printf '%s %s %s %s\n' "$(date -u +%s%N)" "$kind" "$status" "$(cat /proc/self/cgroup)" > "$MIX_ROOT/$label.order.tmp"
mv "$MIX_ROOT/$label.order.tmp" "$MIX_ROOT/$label.order"
