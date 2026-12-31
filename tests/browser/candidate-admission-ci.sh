#!/usr/bin/env bash
# Admit the existing manual checks or one reviewed activation on protected main.
set -euo pipefail

request=.github/ci-requests/t1945-browser.json
batch=T-FLT-1945

reject() {
  printf '%s\n' "$1" >&2
  exit 1
}

[[ "$GITHUB_REPOSITORY" == taskqorg/fleet && "$GITHUB_REF" == refs/heads/main ]] ||
  reject 'The fixed browser checks require Fleet main.'
[[ "$(git rev-parse HEAD)" == "$GITHUB_SHA" ]] || reject 'Unexpected workflow checkout.'

if [[ "$GITHUB_EVENT_NAME" == workflow_dispatch ]]; then
  marker=$(git ls-tree --name-only HEAD -- "$request")
  if [[ -n "$marker" ]]; then
    reject 'The reviewed automatic marker owns this pair. Check the batch before requesting another run.'
  fi
  case "$MANUAL_SCENARIO" in
    questions-native-return|atlas-fixed-view)
      printf 'scenarios=["%s"]\n' "$MANUAL_SCENARIO" >> "$GITHUB_OUTPUT"
      exit 0
      ;;
    *) reject 'Unknown fixed manual scenario.' ;;
  esac
fi

[[ "$GITHUB_EVENT_NAME" == push && "$GITHUB_RUN_ATTEMPT" == 1 && "$GITHUB_RUN_NUMBER" =~ ^[1-9][0-9]*$ ]] ||
  reject 'The automatic batch admits only the first attempt of its reviewed push.'
before=$(jq -ers --arg after "$GITHUB_SHA" '
  select(length == 1) | .[0] |
  select(.repository.full_name == "taskqorg/fleet" and .repository.private == false and
         .ref == "refs/heads/main" and .after == $after and
         .forced == false and .created == false and .deleted == false) |
  .before | select(test("^[0-9a-f]{40}$"))
' "$GITHUB_EVENT_PATH") || reject 'Unexpected or non-public GitHub push.'
[[ "$(git rev-parse HEAD^1)" == "$before" && "$(git diff --name-status --no-renames "$before" HEAD)" == $'A\t'"$request" ]] ||
  reject 'Use a separate, reviewed activation that adds only the request marker.'

# Parse one JSON document and reject duplicate keys before comparing the payload.
git show "HEAD:$request" | python3 -c '
import json
import sys

def unique_object(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError("duplicate marker key")
    return result

batch, base, run = sys.argv[1:]
marker = json.load(sys.stdin, object_pairs_hook=unique_object)
expected = {"batch": batch, "workflowBase": base, "runNumber": int(run)}
sys.exit(not (marker == expected and type(marker["runNumber"]) is int))
' "$batch" "$before" "$GITHUB_RUN_NUMBER" ||
  reject 'The marker must uniquely name this exact prior main and workflow run number.'

# Read the public repository without a token. An earlier push or main dispatch
# since the approved workflow appeared makes another automatic start unsafe.
workflow_runs() {
  curl -q --fail --silent --show-error --max-time 15 --get \
    -H 'Accept: application/vnd.github+json' \
    -H 'X-GitHub-Api-Version: 2022-11-28' \
    https://api.github.com/repos/taskqorg/fleet/actions/workflows/managed-browser.yml/runs \
    --data-urlencode "event=$1" --data-urlencode 'branch=main' \
    --data-urlencode 'created=>=2026-12-31T00:00:00Z' --data-urlencode 'per_page=1'
}
workflow_runs workflow_dispatch |
  jq -es 'length == 1 and (.[0] | .total_count == 0 and .workflow_runs == [])' >/dev/null ||
  reject 'A possible prior manual dispatch exists or GitHub could not establish its absence.'
workflow_runs push |
  jq -es --argjson id "$GITHUB_RUN_ID" --argjson number "$GITHUB_RUN_NUMBER" --arg sha "$GITHUB_SHA" '
    length == 1 and (.[0] | .total_count == 1 and (.workflow_runs | length == 1) and
    (.workflow_runs[0] | .id == $id and .event == "push" and .head_branch == "main" and
     .head_sha == $sha and .run_number == $number and .run_attempt == 1))
  ' >/dev/null ||
  reject 'GitHub did not return exactly this one automatic activation.'

printf '%s\n' 'scenarios=["questions-native-return","atlas-fixed-view"]' >> "$GITHUB_OUTPUT"
