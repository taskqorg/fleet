#!/bin/sh
# Builds the Fleet release from a commit: one tarball per target with the Go binaries, the built web app, the shipped
# config and deploy/, all from a clean `git archive` (docs/designs/fleet-self-update.md, section 1):
#   deploy/build-release.sh <commit> <out-dir> <version> <previous version or ""> [os/arch ...]
# default targets linux/amd64 darwin/arm64. Writes <out-dir>/fleet-<version>-<os>-<arch>.tgz and <out-dir>/SHA256SUMS.
# Layout inside (the same on every host):
#   fleet-coordinator  fleet-gateway  fleet-executor  fleet-update  dist/app/  dist/public-limits/  config/  deploy/  scripts/lab/  release.json
# Binaries are static (CGO_ENABLED=0). PDS18 and WSL use linux/amd64, the Mac darwin/arm64. Windows is not built.
# RELEASE_PACING, when set, is a JSON object (deploy/release-pacing.sh: parts and executor) merged into release.json.
# COPYFILE_DISABLE=1 keeps macOS tar from adding AppleDouble ._* files.
set -eu
. "$(dirname "$0")/status.sh"
[ $# -ge 4 ] || { echo 'usage: deploy/build-release.sh <commit> <out-dir> <version> <previous> [os/arch ...]' >&2; exit 2; }
out=$(cd "$2" && pwd) && rm -f "$out/SHA256SUMS"
cd "$(dirname "$0")/.."
commit=$(git rev-parse "$1^{commit}") version=$3 previous=$4
shift 4
[ $# -gt 0 ] || set -- linux/amd64 darwin/arm64
questions_zoom_public=${FLEET_QUESTIONS_ZOOM_PUBLIC_KEY:-}
if [ -n "$questions_zoom_public" ]; then
  case "$questions_zoom_public" in *[!0-9a-f]*) exit 2 ;; esac
  [ "${#questions_zoom_public}" -eq 64 ] || exit 2
fi
work=$(mktemp -d)
trap 'code=$?; chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"; [ "$code" -eq 0 ] || status error "" "build failed"' EXIT
status working 5 "extracting $commit"
repo=$(pwd)
git archive "$commit" | tar -x -C "$work"
cd "$work"
status working 15 "building the web app"
corepack pnpm install --frozen-lockfile
node contracts/gen-ts.mjs # git-ignored, so not in the archive; the app imports a value from it
node app/build.mjs
if [ -f deploy/design-verifier/designer.mjs ]; then
  corepack pnpm exec esbuild deploy/design-verifier/renderer-probe.mjs deploy/design-verifier/designer.mjs deploy/design-verifier/host-capture-identity.mjs \
    --bundle --platform=node --format=esm --target=node22 \
    --banner:js="import { createRequire as __fleetRequire } from 'node:module'; const require = __fleetRequire(import.meta.url);" --out-extension:.js=.mjs --outdir="$work/capture"
  node deploy/design-verifier/build-pins.mjs > "$work/capture/build-inputs.json"
  node deploy/design-verifier/capture-parts.mjs > "$work/capture/capture-parts.json"
  # The depth-one source bundle at the release commit: the design capture base host-capture-admin.py hands to the
  # coordinator. Capture accepts at most 60 MiB.
  sh deploy/design-verifier/base-bundle.sh "$repo" "$commit" "$work/base.bundle"
fi
step=0
for target in "$@"; do
  os=${target%/*} arch=${target#*/} stage="$work/stage-$os-$arch"
  status working $((30 + 60 * step / $#)) "building $os/$arch"
  mkdir -p "$stage/dist"
  (cd go && for cmd in coordinator gateway executor update; do
    flags="-X main.version=$version"
    if [ "$os/$cmd" = linux/executor ] && [ -n "$questions_zoom_public" ]; then
      flags="$flags -X main.questionsZoomPublicKeyHex=$questions_zoom_public"
    fi
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "$flags" -o "$stage/fleet-$cmd" "./$cmd"
  done)
  cp -R dist/app dist/public-limits "$stage/dist/" && cp -R config deploy "$stage/" && mkdir -p "$stage/scripts" && cp -R scripts/lab "$stage/scripts/"
  sh deploy/stage-python-yaml.sh "$os-$arch" "$stage"
  if [ -d "$work/capture" ]; then
    cp "$work/capture/"* "$stage/deploy/design-verifier/"
    if [ "$target" = linux/amd64 ]; then
      cp "$work/base.bundle" "$stage/deploy/design-verifier/base.bundle"
      # The payload manifest the host backend checks before every job (T-FLT-1217). The updater's own installer unpacks the
      # pinned archives after checking their digests, so the trees are the ones it installs on the host. It runs each tool's
      # --version, so a linux/amd64 release is built on Linux x86_64 only: without the manifest there is no release.
      [ "$(uname -s)-$(uname -m)" = Linux-x86_64 ] || { echo 'A linux/amd64 release needs host-payload.json, which is made on Linux x86_64 only' >&2; exit 1; }
      (cd go && go build -trimpath -o "$work/fleet-update-build" ./update)
      for tool in node chromium playwright; do
        asset=$(node -p 'JSON.stringify(require(process.argv[1]).targets["linux-amd64"][process.argv[2]])' "$work/config/tool-pins.json" "$tool")
        "$work/fleet-update-build" stage-candidate tool "$tool" "$work/payload" "$asset" >/dev/null
      done
      node deploy/design-verifier/host-payload.mjs "$work/config/tool-pins.json" "$work/payload/tools" \
        "$stage/deploy/design-verifier/worker" > "$stage/deploy/design-verifier/host-payload.json"
      runtime="$stage/deploy/design-verifier/runtime-lock"
      mkdir "$runtime"
      cp package.json pnpm-lock.yaml pnpm-workspace.yaml "$runtime/"
      (cd go && CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
        -o "$stage/deploy/design-verifier/compare-png" ../deploy/design-verifier/compare.go)
    fi
  fi
  printf '{"version":"%s","previous":"%s","commit":"%s","target":"%s","builtAt":"%s"}\n' \
    "$version" "$previous" "$commit" "$os-$arch" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$stage/release.json"
  if [ -n "${RELEASE_PACING:-}" ]; then
    jq -c --argjson pacing "$RELEASE_PACING" '. + $pacing' "$stage/release.json" > "$stage/release.json.tmp"
    mv "$stage/release.json.tmp" "$stage/release.json"
  fi
  if [ -f go/coordinator/migrations/20261230T1411Z_drop_trigger_task_project.sql ]; then
    jq -c '. + {guardedTriggerDrop: true}' "$stage/release.json" > "$stage/release.json.tmp"
    mv "$stage/release.json.tmp" "$stage/release.json"
  fi
  file="fleet-$version-$os-$arch.tgz"
  # Level 3 shortens the serialized release build while keeping the same gzip archive format.
  COPYFILE_DISABLE=1 tar --no-xattrs --use-compress-program='gzip -3' -cf "$out/$file" -C "$stage" .
  if tar -tzf "$out/$file" | grep -q '\(^\|/\)\._'; then echo "AppleDouble files in $file" >&2; exit 1; fi
  (cd "$out" && { shasum -a 256 "$file" 2>/dev/null || sha256sum "$file"; } | tee -a SHA256SUMS)
  step=$((step + 1))
done
status done 100 "built $version ($commit) for $*"
