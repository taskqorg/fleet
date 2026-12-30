#!/usr/bin/env bash
set -euo pipefail
repo=$PWD
export XDG_RUNTIME_DIR=/run/user/$(id -u)
export DBUS_SESSION_BUS_ADDRESS=unix:path=$XDG_RUNTIME_DIR/bus
export GOTOOLCHAIN=local GOENV=off GOTELEMETRY=off
evidence=$RUNNER_TEMP/cover-evidence
mkdir "$evidence"
test "$(git rev-parse HEAD)" = "$HEAD"
git worktree add --detach "$RUNNER_TEMP/cover-base" "$BASE"
status=0
for arm in base head; do
  export COVER_ARM=$arm COVER_EVIDENCE="$evidence/$arm" COVER_DRIVER="$repo/.github/cover/driver.py"
  mkdir "$COVER_EVIDENCE"
  source=$repo
  sha=$HEAD
  if [[ $arm == base ]]; then
    source=$RUNNER_TEMP/cover-base
    sha=$BASE
  fi
  test "$(git -C "$source" rev-parse HEAD)" = "$sha"
  git -C "$source" rev-parse HEAD > "$COVER_EVIDENCE/commit"
  set +e
  (
    set -e
    cd "$source/go"
    release="$RUNNER_TEMP/cover-install-$arm/releases/$sha"
    mkdir -p "$release"
    export COVER_BIN="$release/fleet-executor"
    export COVER_PROOF="$RUNNER_TEMP/cover-proof-$arm"
    export GOCACHE="$RUNNER_TEMP/cover-go-cache-$arm"
    go build -o "$COVER_BIN" ./executor
    sha256sum "$COVER_BIN" > "$COVER_EVIDENCE/binary.sha256"
    jq -n --arg k "$PWD/executor/cover_proof_test.go" --arg v "$repo/.github/cover/proof.go.in" \
      '{Replace:{($k):$v}}' > "$RUNNER_TEMP/cover-overlay.json"
    go test -c -overlay "$RUNNER_TEMP/cover-overlay.json" -o "$COVER_PROOF" ./executor
    # Only the local coordinator fixture answers executor requests. The user bus remains a Unix socket.
    cd executor
    sudo --preserve-env=PATH,COVER_PROOF,COVER_BIN,COVER_ARM,COVER_EVIDENCE,COVER_DRIVER,GOCACHE,XDG_RUNTIME_DIR,DBUS_SESSION_BUS_ADDRESS \
      unshare --net bash -c '
        ip link set lo up
        test "$(ip -o link show | cut -d: -f2 | xargs)" = lo || exit 1
        exec runuser -u "$SUDO_USER" -- env -i PATH="$PATH" HOME="/home/$SUDO_USER" LANG=C.UTF-8 \
          XDG_RUNTIME_DIR="$XDG_RUNTIME_DIR" DBUS_SESSION_BUS_ADDRESS="$DBUS_SESSION_BUS_ADDRESS" \
          COVER_BIN="$COVER_BIN" COVER_ARM="$COVER_ARM" COVER_EVIDENCE="$COVER_EVIDENCE" \
          COVER_DRIVER="$COVER_DRIVER" GOCACHE="$GOCACHE" \
          "$COVER_PROOF" -test.v -test.run "^TestCoverAdmission$" -test.timeout 240s
      '
  ) > "$COVER_EVIDENCE/run.log" 2>&1
  result=$?
  set -e
  if (( result != 0 )); then
    status=1
    # Keep full originals in the artifact. Put the failing scenarios near
    # the end of the job log for the managed CI diagnostic's bounded tail.
    awk '/^=== RUN/ { scenario=$0; detail="" } /MCP result:|worker start=/ { detail=substr($0,1,900) } /unavailable|outside its ticket|outside ticket|scratch directories remain|mode channel directories remain|admission observation differs|no base regression|^#|undefined:|panic:/ { print scenario "\n" detail "\n" $0 } /--- FAIL/ { print }' "$COVER_EVIDENCE/run.log"
  fi
done
exit "$status"
