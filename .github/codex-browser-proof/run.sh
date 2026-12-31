#!/usr/bin/env bash
set -euo pipefail
repo=$PWD
proof="$RUNNER_TEMP/codex-browser-proof"
mkdir -p "$proof"
export XDG_RUNTIME_DIR="/run/user/$(id -u)"
scope=$(systemd-run --user --scope --quiet --slice=fleetwork.slice --property=OOMPolicy=kill cat /proc/self/cgroup)
scope="/sys/fs/cgroup${scope#0::}"
slice="${scope%/*}"
git worktree add --detach "$RUNNER_TEMP/wait-base" "$BASE"
cd go
go build -o "$RUNNER_TEMP/fleet-update" ./update
stage() {
  "$RUNNER_TEMP/fleet-update" stage-candidate "$1" "$2" "$RUNNER_TEMP/wait-tools" \
    "$(jq -ec --arg tool "$2" '.targets["linux-amd64"][$tool]' "$repo/config/$3")"
}
codex=$(stage cli codex harness-pins.json)
chrome=$(stage tool chromium tool-pins.json)
playwright=$(stage tool playwright tool-pins.json)
profile="$RUNNER_TEMP/wait-chrome.apparmor"
{
  printf 'abi <abi/4.0>,\ninclude <tunables/global>\n'
  printf 'profile "%s" flags=(unconfined) {\n' "$chrome"
  sed -n '/^  userns,$/p' "$repo/deploy/infrastructure/fleet-browser-chrome.apparmor"
  printf '  "%s" mr,\n}\n' "$chrome"
} > "$profile"
sudo apparmor_parser -r "$profile"
trap 'sudo apparmor_parser -R "$profile"' EXIT
for arm in base head; do
  source=$repo
  sha=$HEAD_SHA
  if [[ $arm == base ]]; then
    source="$RUNNER_TEMP/wait-base"
    sha=$BASE
  fi
  test "$(git -C "$source" rev-parse HEAD)" = "$sha"
  cd "$source/go"
  binary="$RUNNER_TEMP/wait-executor-$arm"
  go build -o "$binary" ./executor
  {
    printf 'arm=%s commit=%s codex=' "$arm" "$sha"
    "$codex" --version
    sha256sum "$binary" "$codex" "$chrome"
  } | tee "$proof/$arm.identity"
  probe="$RUNNER_TEMP/wait-probe-$arm.go"
  cp "$repo/.github/codex-browser-proof/probe.go.in" "$probe"
  # The base worker calls the wrapper directly. Adapt only the temporary driver.
  if [[ $arm == base ]]; then
    sed -i 's/spec.wrapHarnessMCPServers(owner.socket, dir)/wrapMCPServers(spec.Servers, owner.socket, spec.Work, filepath.Join(dir, spec.Execution+".mcp"))/' "$probe"
  fi
  fixture="$RUNNER_TEMP/wait-queue-$arm.go"
  sed '/^\s*send("zoom", M{"percent": 125})/i\	if os.Getenv("WAIT_ARM") != "" {\n		codexBrowserWaitProof(t, owner, dir, db, queued, stopped, allow, settle)\n		return\n	}' \
    executor/project_browser_zoom_admission_test.go > "$fixture"
  jq -n --arg path "$PWD/executor/zz_wait_proof_test.go" --arg probe "$probe" \
    --arg queue "$PWD/executor/project_browser_zoom_admission_test.go" --arg fixture "$fixture" \
    --arg helpers "$PWD/executor/zz_wait_helpers_test.go" --arg template "$repo/tests/browser/acp_linux.go.in" \
    '{Replace:{($path):$probe,($queue):$fixture,($helpers):$template}}' > "$RUNNER_TEMP/wait-overlay.json"
  go test -c -overlay "$RUNNER_TEMP/wait-overlay.json" -o "$RUNNER_TEMP/wait-test-$arm" ./executor
  sudo unshare --net bash -euc '
    ip link set lo up
    exec runuser -u "$1" -- env -i PATH="$2" HOME="/home/$1" XDG_RUNTIME_DIR="$3" \
      RUNNER_ENVIRONMENT=github-hosted WAIT_ARM="$4" WAIT_FLEET_EXECUTOR="$5" WAIT_CODEX="$6" \
      FLEET_BROWSER_SMOKE_EXECUTABLE="$7" FLEET_BROWSER_EXECUTABLE="$7" FLEET_PLAYWRIGHT_MODULE="$8" \
      FLEET_BROWSER_SMOKE_SLICE="$9" "${10}" -test.run "^TestCodexBrowserWaitProof$" -test.v -test.timeout 9m
  ' bash "$USER" "$PATH" "$XDG_RUNTIME_DIR" "$arm" "$binary" "$codex" "$chrome" "${playwright%/*}/index.js" "$slice" \
    "$RUNNER_TEMP/wait-test-$arm" 2>&1 | tee "$proof/$arm.log"
done
