#!/bin/sh
set -eu

# Count explicit ACP name pairs in Go production code, including typed switch labels.
antigravity='("antigravity"|(contract\.)?ProfileHarnessAntigravity)'
acp='("acp"|(contract\.)?ProfileHarnessAcp)'
or='[[:space:]]*\|\|[^|&]*==[[:space:]]*'
equality="==[[:space:]]*($antigravity$or$acp|$acp$or$antigravity)"
labels="case[[:space:]]+($antigravity,[[:space:]]*$acp|$acp,[[:space:]]*$antigravity)[[:space:]]*:"
matches=$(git grep -nE "$equality|$labels" "$@" -- 'go/*.go' ':!**/*_test.go' ':!**/*_gen.go') || {
    status=$?
    if [ "$status" -eq 1 ]; then
        echo 'acp-harness: expected one decision, found 0' >&2
    fi
    exit "$status"
}
printf '%s\n' "$matches"
count=$(printf '%s\n' "$matches" | wc -l)
if [ "$count" -gt 1 ]; then
    printf 'CONSOLIDATE: acp-harness has %d copies, baseline 1\n' "$count" >&2
    exit 1
fi
