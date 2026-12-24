#!/bin/sh
# Checks the release tarballs deploy/build-release.sh wrote to <out>: every binary of every target is static
# (CGO_ENABLED=0, from its Go build info; a darwin binary is checked on linux too), and the linux binaries pass their
# selftest with an empty environment, outside the tree. Extracts the linux tarball to <new> for the migration check.
#   deploy/verify-release.sh <out> <new>
set -eu
out=$(cd "$1" && pwd)
mkdir "$2" && new=$(cd "$2" && pwd)
tar -xzf "$out"/fleet-*-linux-amd64.tgz -C "$new"
darwin=$(mktemp -d) && trap 'rm -rf "$darwin"' EXIT
tar -xzf "$out"/fleet-*-darwin-arm64.tgz -C "$darwin" --wildcards './fleet-*'
for b in "$new"/fleet-* "$darwin"/fleet-*; do
  info=$(go version -m "$b") || { echo "$b: no Go build info" >&2; exit 1; }
  printf '%s\n' "$info" | grep -q 'CGO_ENABLED=0' || { echo "$b: cgo enabled" >&2; exit 1; }
done
for b in fleet-coordinator fleet-gateway fleet-executor fleet-update; do (cd /tmp && env -i "$new/$b" selftest); done
# The host design renderer refuses every job without the payload manifest for exactly these pins and these scripts.
if [ -f "$new/deploy/design-verifier/host-capture-admin.py" ]; then
  (cd "$new/deploy/design-verifier" && node --input-type=module -e '
    import { readFileSync } from "node:fs";
    import { checkPayloadPins, verifyPayload } from "./host-backend.mjs";
    const read = path => JSON.parse(readFileSync(path, "utf8")), manifest = read("host-payload.json");
    checkPayloadPins(manifest, read("../../config/tool-pins.json"));
    verifyPayload(manifest, { scripts: "worker" });
    for (const name of ["node", "chromium", "playwright"]) if (Object.keys(manifest.trees[name] ?? {}).length < 2) throw new Error("host-payload.json lists no " + name + " files");')
fi
# The pin drift check compares this record of the pinned and the deployed release.
if [ -f "$new/deploy/design-verifier/host-capture-admin.py" ]; then
  [ -s "$new/deploy/design-verifier/capture-parts.json" ] || { echo 'the release lacks capture-parts.json' >&2; exit 1; }
fi
# The design capture base: a depth-one bundle whose one head is this release's commit.
if [ -f "$new/deploy/design-verifier/host-capture-admin.py" ]; then
  commit=$(sed -n 's/.*"commit":"\([0-9a-f]*\)".*/\1/p' "$new/release.json")
  heads=$(git bundle list-heads "$new/deploy/design-verifier/base.bundle")
  [ "$heads" = "$commit refs/heads/release" ] || { echo "base.bundle does not hold release commit $commit" >&2; exit 1; }
fi
if [ -f "$new/deploy/design-verifier/host-capture-permit.py" ]; then
  # The host renderer is the only backend: the release ships no VM or OCI renderer file.
  retired="(^|/)(vm-[^/]*|[^/]*-vm[^/]*|VM-[^/]*|repin\.[^/]*|[^/]*-repin\.[^/]*|build-golden\.sh|install-renderer\.sh|prepare-renderer-mounts\.sh|fleet-design-capture[^/]*|readiness\.mjs|check-pin\.mjs)$"
  stale=$(for a in "$out"/fleet-*.tgz; do tar -tzf "$a" | grep -E "$retired" | grep -v 'deploy/infrastructure/pds18-ci/fleet-ci-vm\.service$'; done || true)
  [ -z "$stale" ] || { echo "release ships retired VM or OCI renderer files: $stale" >&2; exit 1; }
fi
