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
    export COVER_BIN="$RUNNER_TEMP/executor-$arm"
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
  ) 2>&1 | tee "$COVER_EVIDENCE/run.log"
  result=$?
  set -e
  if (( result != 0 )); then status=1; fi
done
exit "$status"
