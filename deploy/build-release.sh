#!/bin/sh
# Builds the Fleet release from a commit: one tarball per target with the Go binaries, the built web app, the shipped
# config and deploy/, all from a clean `git archive` (docs/designs/fleet-self-update.md, section 1):
#   deploy/build-release.sh <commit> <out-dir> <version> <previous version or ""> [os/arch ...]
# default targets linux/amd64 darwin/arm64. Writes <out-dir>/fleet-<version>-<os>-<arch>.tgz and <out-dir>/SHA256SUMS.
# Layout inside (the same on every host):
#   fleet-coordinator  fleet-gateway  fleet-executor  fleet-update  dist/app/  config/  deploy/  scripts/lab/  release.json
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
work=$(mktemp -d)
trap 'code=$?; chmod -R u+w "$work" 2>/dev/null; rm -rf "$work"; [ "$code" -eq 0 ] || status error "" "build failed"' EXIT
status working 5 "extracting $commit"
repo=$(pwd)
git archive "$commit" | tar -x -C "$work"
cd "$work"
status working 15 "building the web app"
corepack pnpm install --frozen-lockfile
node app/build.mjs
if [ -f deploy/design-verifier/service.mjs ]; then
  corepack pnpm exec esbuild deploy/design-verifier/service.mjs deploy/design-verifier/renderer-probe.mjs \
    deploy/design-verifier/vm-guest-worker.mjs deploy/design-verifier/git-worker.mjs deploy/design-verifier/designer.mjs deploy/design-verifier/host-capture-identity.mjs \
    --bundle --platform=node --format=esm --target=node22 \
    --banner:js="import { createRequire as __fleetRequire } from 'node:module'; const require = __fleetRequire(import.meta.url);" --out-extension:.js=.mjs --outdir="$work/verifier"
  node deploy/design-verifier/build-pins.mjs > "$work/verifier/build-inputs.json"
  # The depth-one source bundle at the release commit (deploy/design-verifier/README.md): the design capture base the
  # re-pin hands to the coordinator, so no release needs a hand-made base artifact. Capture accepts at most 60 MiB.
  sh deploy/design-verifier/base-bundle.sh "$repo" "$commit" "$work/base.bundle"
fi
step=0
for target in "$@"; do
  os=${target%/*} arch=${target#*/} stage="$work/stage-$os-$arch"
  status working $((30 + 60 * step / $#)) "building $os/$arch"
  mkdir -p "$stage/dist"
  (cd go && for cmd in coordinator gateway executor update; do
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-X main.version=$version" -o "$stage/fleet-$cmd" "./$cmd"
  done)
  cp -R dist/app "$stage/dist/" && cp -R config deploy "$stage/" && mkdir -p "$stage/scripts" && cp -R scripts/lab "$stage/scripts/"
  if [ -d "$work/verifier" ]; then
    cp "$work/verifier/"* "$stage/deploy/design-verifier/"
    if [ "$target" = linux/amd64 ]; then
      mkdir -p "$stage/tests/ui"
      cp tests/ui/design-image-parity.test.mjs tests/ui/vm-transport.test.mjs \
        tests/ui/vm-transport.test.py tests/ui/design-capture-vm.test.py "$stage/tests/ui/"
      cp tests/ui/host-capture.test.py "$stage/tests/ui/"
      cp "$work/base.bundle" "$stage/deploy/design-verifier/base.bundle"
      # The payload manifest the host backend checks before every job (T-FLT-1217). The updater's own installer unpacks the
      # pinned archives after checking their digests, so the trees are the ones it installs on the host. It runs each
      # tool's --version, so the manifest is made on Linux only; verify-release.sh refuses a release without it.
      if [ "$(uname -s)-$(uname -m)" = Linux-x86_64 ]; then
        (cd go && go build -trimpath -o "$work/fleet-update-build" ./update)
        for tool in node chromium playwright; do
          asset=$(node -p 'JSON.stringify(require(process.argv[1]).targets["linux-amd64"][process.argv[2]])' "$work/config/tool-pins.json" "$tool")
          "$work/fleet-update-build" stage-candidate tool "$tool" "$work/payload" "$asset" >/dev/null
        done
        node deploy/design-verifier/host-payload.mjs "$work/config/tool-pins.json" "$work/payload/tools" \
          "$stage/deploy/design-verifier/worker" > "$stage/deploy/design-verifier/host-payload.json"
      else
        echo 'No host-payload.json: it is made on Linux x86_64 only, and the host design renderer refuses every job without it' >&2
      fi
      runtime="$stage/deploy/design-verifier/runtime-lock"
      mkdir "$runtime"
      cp package.json pnpm-lock.yaml pnpm-workspace.yaml "$runtime/"
      (cd go && CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
        -o "$stage/deploy/design-verifier/compare-png" ../deploy/design-verifier/compare.go)
      # The bundled esbuild API starts the binary beside the verifier files (design-app-imports.mjs). The locked
      # linux-x64 package is fetched by version and checked against the lockfile's integrity before use.
      want=$(sed -n "/^  '@esbuild\/linux-x64@/{n;s/.*integrity: \([^,}]*\).*/\1/p;q;}" pnpm-lock.yaml)
      ver=$(node -p "require('./package.json').devDependencies.esbuild")
      mkdir -p "$work/esbuild-pkg"
      (cd "$work" && npm pack "@esbuild/linux-x64@$ver" --silent --pack-destination "$work/esbuild-pkg" >/dev/null)
      pkg=$(ls "$work"/esbuild-pkg/*.tgz)
      [ "sha512-$(openssl dgst -sha512 -binary "$pkg" | openssl base64 -A)" = "$want" ] || { echo "esbuild linux-x64 integrity mismatch" >&2; exit 1; }
      tar -xzOf "$pkg" package/bin/esbuild > "$stage/deploy/design-verifier/esbuild"
      chmod 0755 "$stage/deploy/design-verifier/esbuild"
    fi
  fi
  printf '{"version":"%s","previous":"%s","commit":"%s","target":"%s","builtAt":"%s"}\n' \
    "$version" "$previous" "$commit" "$os-$arch" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$stage/release.json"
  if [ -n "${RELEASE_PACING:-}" ]; then
    jq -c --argjson pacing "$RELEASE_PACING" '. + $pacing' "$stage/release.json" > "$stage/release.json.tmp"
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
