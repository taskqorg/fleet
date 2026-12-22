#!/bin/sh
# The depth-one source bundle of one commit: the design capture base (README.md, capture section).
#   base-bundle.sh <repository> <commit> <out.bundle>
# deploy/build-release.sh ships it in the signed Linux release; host-capture-admin.py hands it to the coordinator. Capture accepts
# at most 60 MiB.
set -eu
repo=$(cd "$1" && pwd -P) commit=$2 out=$3
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
git init -q --bare "$work/base.git"
git -C "$work/base.git" fetch -q --depth=1 --no-tags "file://$repo" "$commit:refs/heads/release"
git -C "$work/base.git" bundle create -q "$work/base.bundle" refs/heads/release
[ "$(git bundle list-heads "$work/base.bundle")" = "$commit refs/heads/release" ] || { echo "bundle does not hold $commit" >&2; exit 1; }
[ "$(wc -c <"$work/base.bundle")" -le 62914560 ] || { echo "base bundle exceeds the 60 MiB capture limit" >&2; exit 1; }
mv "$work/base.bundle" "$out"
