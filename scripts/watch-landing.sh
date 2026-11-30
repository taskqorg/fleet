#!/usr/bin/env bash
# Operator tool using the operator's GitHub CLI. Managed runs use Fleet Publishing.
# Usage: scripts/watch-landing.sh <pr> [timeout-minutes, default 45]
# Prints one line per stage: merged <sha>, released v<version>, on hosts. Exit 0 when every polling host with auto-update on
# runs that release or a newer one; exit 1 when the pull request leaves the queue unmerged; exit 2 on timeout; exit 3 after
# the release when there is no site access.
# Hosts are read through the deployed app as site-agents (AGENTS.md); without ~/.config/ufobe-agents/site-access.env it stops after the release.
set -euo pipefail
if [ -n "${FLEET_EXECUTION_ID:-}" ]; then
  echo "Operator tool. In a managed run, use project-publishing status or publishing_status for delivery." >&2
  exit 64
fi
pr=$1
deadline=$(( $(date +%s) + ${2:-45} * 60 ))
repo=taskqorg/fleet
# Observations are poll times, not the instant a host/site transitioned. Keep stdout's stage contract unchanged.
observed() { printf 'observed_at=%s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >&2; }
observed "watch_start pr=$pr"
wait_step() { [ "$(date +%s)" -lt "$deadline" ] || { echo "timeout at: $1"; exit 2; }; sleep 30; }

q='query($n:Int!){repository(owner:"taskqorg",name:"fleet"){pullRequest(number:$n){state mergeStateStatus mergeable headRefOid potentialMergeCommit{parents(first:2){nodes{oid}}} mergeCommit{oid} autoMergeRequest{enabledAt} mergeQueueEntry{state}
  commits(last:1){nodes{commit{statusCheckRollup{contexts(last:100){nodes{... on CheckRun{name conclusion at:startedAt isRequired(pullRequestNumber:$n)} ... on StatusContext{name:context state at:createdAt isRequired(pullRequestNumber:$n)}}}}}}}
  timelineItems(last:1,itemTypes:[ADDED_TO_MERGE_QUEUE_EVENT,AUTO_MERGE_ENABLED_EVENT,REMOVED_FROM_MERGE_QUEUE_EVENT,AUTO_MERGE_DISABLED_EVENT]){nodes{__typename ... on RemovedFromMergeQueueEvent{reason} ... on AutoMergeDisabledEvent{reasonCode actor{__typename}}}}}}}'
dirty_head=
lagged=0
while :; do
  # A failed gh call (network, rate limit) is retried, never read as "not merged".
  line=$(gh api graphql -f query="$q" -F n="$pr" -q '.data.repository.pullRequest | .headRefOid as $head | [.state, .mergeStateStatus, (.mergeCommit.oid // "-"),
    # GitHub clears autoMergeRequest when it enqueues the pull request, and the entry can show up a poll later; at the merge
    # the entry goes before the state turns MERGED (PR #964: removed as already_merged 30 s before MERGED). In those windows
    # a merge commit or the newest queue event (added, auto-merge enabled, or removed as merged or already_merged) says it
    # is still landing: "landing", never a veto.
    (if .autoMergeRequest or .mergeQueueEntry then "waiting"
      elif .state == "OPEN" and (.mergeCommit != null or (.timelineItems.nodes[0] | .__typename == "AddedToMergeQueueEvent" or .__typename == "AutoMergeEnabledEvent"
        or (.__typename == "RemovedFromMergeQueueEvent" and ((.reason // "") | ascii_downcase | . == "merged" or . == "already_merged")))) then "landing"
      else "-" end), (.mergeQueueEntry.state // "-"), (if [.commits.nodes[0].commit.statusCheckRollup.contexts.nodes[]? | select(.isRequired)] | group_by(.name) | map(max_by(.at // (if .conclusion == null then "~" else "" end)) | (.conclusion // .state)) | any(. == "FAILURE" or . == "ERROR" or . == "TIMED_OUT" or . == "STARTUP_FAILURE" or . == "CANCELLED" or . == "STALE" or . == "ACTION_REQUIRED") then "red" else "-" end),
    (.headRefOid // "-"),
    # fresh: GitHub has computed a conflict for this head: mergeable CONFLICTING (it is reset to UNKNOWN on a push, and a
    # DIRTY next to MERGEABLE is the stale field), and a test merge, when there is one, is of this head.
    (if .mergeable == "CONFLICTING" and (.potentialMergeCommit == null or ([.potentialMergeCommit.parents.nodes[].oid] | index($head))) then "fresh" else "stale" end),
    # The newest of a queue removal (its reason) and an auto-merge disable. A disable by a person (a User actor, or the code
    # manually_disabled) is the orchestrator'"'"'s veto, "auto-merge off", as is one with nothing to tell it apart; a disable
    # by GitHub itself (another actor and another code) is named with its code. Only an open pull request can be GitHub'"'"'s.
    (.state as $state | .timelineItems.nodes[0] | if .__typename == "RemovedFromMergeQueueEvent" then (.reason // "unknown")
      elif $state == "OPEN" and .__typename == "AutoMergeDisabledEvent" and .reasonCode != null and (.reasonCode | ascii_downcase) != "manually_disabled" and .actor.__typename != "User"
        then "auto-merge disabled by GitHub (" + .reasonCode + ")"
      else "auto-merge off" end)] | join(" ")') \
    || { wait_step "queue (gh failed)"; continue; }  # observes nothing: the DIRTY count stays
  read -r state merge_state sha waiting queue_state checks head fresh reason <<<"$line"
  [ "$state" = MERGED ] && break
  # A merge commit with the state still OPEN is merged: read the state twice more, then go on with that commit.
  if [ "$state" = OPEN ] && [ "$sha" != "-" ]; then lagged=$((lagged + 1)); [ "$lagged" -gt 2 ] && break; fi
  [ "$waiting" = landing ] && { dirty_head=; wait_step "queue (entering or leaving the merge queue)"; continue; }
  # A conflict with main before the queue takes the entry: auto-merge stays on and nothing is removed, so name it here. It
  # counts only when GitHub computed it for the current head (fresh: right after a push it may still report the old head's
  # DIRTY) and saw it on two polls of that same head. Inside the queue the queue decides (PR #451: DIRTY one second after
  # joining the queue, merged five minutes later); a real conflict there ends in a removal with reason merge_conflict.
  if [ "$state" = OPEN ] && [ "$merge_state" = DIRTY ] && [ "$waiting" = waiting ] && [ "$queue_state" = "-" ]; then
    if [ "$fresh" = fresh ]; then
      [ "$dirty_head" = "$head" ] && { echo "not merged: $state, merge_conflict"; exit 1; }
      dirty_head=$head; wait_step "queue"; continue
    fi
    # Not computed for this head yet (GitHub resets mergeable to UNKNOWN on a push): wait, and name it at a timeout.
    wait_step "queue (DIRTY not computed for head ${head:0:12})"; continue
  fi
  dirty_head=
  # Out of the queue: the newest of "removed from the queue" (its reason) and "auto-merge disabled" (a veto) names why.
  [ "$state" = OPEN ] && [ "$waiting" = waiting ] || { echo "not merged: $state, $reason"; exit 1; }
  # A required check red on the head while auto-merge waits for the queue: GitHub never creates the entry and names nothing.
  # Only the newest run of each required check counts, as GitHub judges it: a rerun after a red run starts green (queued, no
  # start time yet, sorts newest; a run that ended without starting sorts oldest). A cancelled run does not pass either:
  # naming it beats a silent 45-minute wait.
  # Inside the queue the queue's own run decides (a removal above); a late red pull_request rerun does not.
  [ "$checks" = red ] && [ "$queue_state" = "-" ] && { echo "not merged: $state, failed_checks (head)"; exit 1; }
  wait_step "queue"
done
observed "merged sha=$sha"
echo "merged $sha"
# A pull request with no change (an empty diff against main before it) ships nothing: no release or host waits for it.
git fetch -q origin main 2>/dev/null || true
git diff --quiet "$sha^1" "$sha" 2>/dev/null && { echo "merged $sha, nothing to ship"; exit 0; }

# The first release whose tagged commit contains the merge commit; a batch release may carry several merges.
while :; do
  # A failed fetch (network) is retried like a missing tag.
  git fetch -q origin main --tags 2>/dev/null || true
  tag=$(git tag --contains "$sha" 'v1.*' 'ui-*-v1.*' | awk '{ n=$0; sub(/^.*v/,"",n); print n, $0 }' | sort -k1,1V | cut -d' ' -f2- 2>/dev/null | head -1 || true)
  [ -n "$tag" ] && break
  wait_step "release"
done
observed "release_tag tag=$tag"
echo "released $tag"
published=$(gh release view "$tag" -R "$repo" --json publishedAt -q '.publishedAt // empty' 2>/dev/null || true)
printf 'published_at=%s source=github_release tag=%s\n' "${published:-unavailable}" "$tag" >&2

env_file=~/.config/ufobe-agents/site-access.env
[ -f "$env_file" ] || { echo "no site access: check hosts_list yourself"; exit 3; }
# The token goes into a 0600 header file read by curl (-H @file): never in ps, never printed (agent-access-smoke.sh).
hdr=$(mktemp); chmod 600 "$hdr"; trap 'rm -f "$hdr"' EXIT
( . "$env_file"; printf 'CF-Access-Client-Id: %s\nCF-Access-Client-Secret: %s\n' "$CF_ACCESS_CLIENT_ID" "$CF_ACCESS_CLIENT_SECRET" ) >"$hdr"
if [[ "$tag" == ui-*-v* ]]; then
  backend=${tag#ui-}; backend=${backend%-v*}; want=${tag##*-v}
  commit=$(git rev-parse "$tag^{commit}")
  while :; do
    if curl -sf --max-time 3 -H @"$hdr" https://fleet.ufobe.com/ui-release.json | WANT="$want" BACKEND="$backend" COMMIT="$commit" python3 -I -c '
import json,os,sys
try: m=json.load(sys.stdin)
except ValueError: sys.exit(1)
sys.exit(0 if m.get("kind")=="ui" and m.get("version")==os.environ["WANT"] and m.get("backendVersion")==os.environ["BACKEND"] and m.get("commit")==os.environ["COMMIT"] else 1)
'; then
      if curl -sf --max-time 3 -H @"$hdr" https://fleet.ufobe.com/api/health | BACKEND="$backend" python3 -I -c '
import json,os,sys
try: h=json.load(sys.stdin)
except ValueError: sys.exit(1)
sys.exit(0 if h.get("database")=="ok" and h.get("version")==os.environ["BACKEND"] else 1)
'; then observed "ui_ready version=$want backend=$backend commit=$commit"; echo "on site $tag"; exit 0; fi
    fi
    # A later native release that contains the merge supersedes the UI tag: its bundled UI is what ships.
    native=$(git tag --contains "$sha" 'v1.*' | sort -V | head -1)
    [ -n "$native" ] && { observed "ui_superseded native=$native"; tag=$native; break; }
    wait_step "UI site"
    git fetch -q origin main --tags 2>/dev/null || true
  done
fi
want=${tag#v}
site_seen=false
while :; do
  # Evidence only, bounded by the existing deploy health probe's 3s request budget; never a new host gate.
  if [ "$site_seen" = false ]; then
    site=$(curl -sf --max-time 3 -H @"$hdr" https://fleet.ufobe.com/api/health | WANT="$want" python3 -I -c '
import json, os, sys
try: h = json.load(sys.stdin)
except ValueError: sys.exit(1)
s = h.get("version", "")
release = lambda v: len(v.split(".")) == 3 and all(x.isdigit() for x in v.split("."))
if h.get("database") == "ok" and release(s) and tuple(map(int, s.split("."))) >= tuple(map(int, os.environ["WANT"].split("."))): print(s)
') || site=""
    if [ -n "$site" ]; then observed "site_healthy version=$site"; site_seen=true; fi
  fi
  behind=$(curl -sf -H @"$hdr" -H 'Content-Type: application/json' -H 'Origin: https://fleet.ufobe.com' \
    https://fleet.ufobe.com/api/ops/hosts_list -d '{}' | WANT="$want" python3 -I -c '
import json, os, sys, time
from datetime import datetime
d = json.load(sys.stdin)
v = lambda s: tuple(int(x) for x in s.split("."))
want = v(os.environ["WANT"])
# Only hosts that poll now, run a release build (1.x.y, not a dev 0.0.0-<sha>) and have auto-update on are expected
# to move; an off or held host is the owner'"'"'s choice, a silent one is not this pull request'"'"'s problem.
live = lambda h: h["lastSeenAt"] and d["serverNow"] - h["lastSeenAt"] < d["staleAfterMs"]
rel = lambda s: bool(s) and s.count(".") == 2 and s.replace(".", "").isdigit()
# autoUpdate is "on", "off" or a hold until an RFC 3339 time; a hold that has passed updates again.
def on(a):
  if a == "on": return True
  try: return datetime.fromisoformat(a.replace("Z", "+00:00")).timestamp() < time.time()
  except (AttributeError, ValueError): return False
hosts = [h for h in d["hosts"] if live(h) and rel(h["version"]) and on(h["autoUpdate"])]
# Release pacing (docs/designs/fleet-host-updates.md section 7): a host whose executor this release (or a newer one) does
# not change has nothing to install and counts as landed.
def current(h):
  p = h.get("pacing") or {}
  return p.get("state") == "current" and rel(p.get("release", "")) and v(p["release"]) >= want
# No live host to check is not "on hosts": keep waiting and name it.
print(" ".join(h["id"] + "@" + h["version"] for h in hosts if v(h["version"]) < want and not current(h)) if hosts else "no live auto-update host")') || behind="(hosts_list failed)"
  [ -z "$behind" ] && break
  wait_step "hosts, behind: $behind"
done
[ "$site_seen" = true ] || observed "site_health unavailable"
observed "hosts_ready target=$tag"
echo "on hosts $tag"
