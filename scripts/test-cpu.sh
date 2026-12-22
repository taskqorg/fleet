#!/usr/bin/env bash
# TEMPORARY PROFILE (T-FLT-1241): each top-level Go test alone in its own process, 4 at a time, with its wall and CPU
# (user + sys of the test process). Reads the binaries go-test built in $1/bin; writes $1/cpu.tsv.
set -u
out=$1
one() { # pkg dir bin test
  local s; s=$( { TIMEFORMAT='%R %U %S'; time (cd "$2" && FLEET_REQUIRE_PG=1 "$3" -test.run "^$4\$" -test.count=1 -test.timeout 300s >/dev/null 2>&1); echo "rc=$?" >&2; } 2>&1 | tr '\n' ' ')
  printf '%s\t%s\t%s\n' "$1" "$4" "$s"
}
export -f one
for bin in "$out"/bin/*.test; do
  name=$(basename "$bin" .test)
  pkg=$(grep -x "fleet/.*$name" "$out/bin/rest.packages" 2>/dev/null | head -1); [ -n "$pkg" ] || pkg=fleet/$name
  dir=go/${pkg#fleet/}
  (cd "$dir" && "$bin" -test.list '.*') | grep -E '^Test' | while read -r t; do printf '%s\0%s\0%s\0%s\0' "$pkg" "$dir" "$bin" "$t"; done
done | xargs -0 -n4 -P4 bash -c 'one "$@"' _ > "$out/cpu.tsv"
wc -l "$out/cpu.tsv"
