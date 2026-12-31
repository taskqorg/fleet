#!/usr/bin/env bash
# Admit the existing manual checks or a reviewed activation on protected main.
set -euo pipefail

request=.github/ci-requests/t1945-browser.json
batch=T-FLT-1945
recovery_request=.github/ci-requests/t1945-browser-recovery80.json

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
[[ "$(git rev-parse HEAD^1)" == "$before" ]] ||
  reject 'The activation must follow the exact pre-push main checkout.'
changes=$(git diff --name-status --no-renames "$before" HEAD)
case "$changes" in
  $'A\t'"$request")
    [[ -z "$(git ls-tree --name-only HEAD -- "$recovery_request")" ]] ||
      reject 'The recovery marker already exists.'
    ;;
  $'A\t'"$recovery_request")
    [[ "$(git ls-tree HEAD -- "$recovery_request")" == '100644 blob '* ]] ||
      reject 'The recovery marker must be a regular non-executable file.'
    [[ "$(git rev-parse "$before:$request")" == 20ae8fef1d61e860e923fe2279443c5684aa0b7b ]] ||
      reject 'The original run-80 activation record changed.'
    request=$recovery_request
    batch=T-FLT-1945-recovery80
    ;;
  *) reject 'Use a separate, reviewed activation that adds only one request marker.' ;;
esac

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

# These reads use public metadata only. The reviewer checks the prior failure artifacts
# through the existing authorized route before approving the separate recovery marker.
public_github() {
  local endpoint=$1
  shift
  curl -q --fail --silent --show-error --max-time 15 --get \
    -H 'Accept: application/vnd.github+json' \
    -H 'X-GitHub-Api-Version: 2022-11-28' \
    "https://api.github.com/repos/taskqorg/fleet/actions/$endpoint" "$@"
}
workflow_runs() {
  public_github workflows/managed-browser.yml/runs \
    --data-urlencode "event=$1" --data-urlencode 'branch=main' \
    --data-urlencode 'created=>=2026-12-31T00:00:00Z' --data-urlencode 'per_page=2'
}
workflow_runs workflow_dispatch |
  jq -es 'length == 1 and (.[0] | .total_count == 0 and .workflow_runs == [])' >/dev/null ||
  reject 'A possible prior manual dispatch exists or GitHub could not establish its absence.'

if [[ "$batch" == T-FLT-1945-recovery80 ]]; then
  prior_run=52973172951
  prior_sha=acd5cd25fd24fe4f8311c0ed535d13e9597443a9
  workflow_runs push |
    jq -es --argjson id "$GITHUB_RUN_ID" --argjson number "$GITHUB_RUN_NUMBER" --arg sha "$GITHUB_SHA" \
      --argjson prior "$prior_run" --arg prior_sha "$prior_sha" '
      def current: .id == $id and .event == "push" and .head_branch == "main" and
                   .head_sha == $sha and .run_number == $number and .run_attempt == 1;
      def failed_original: .id == $prior and .event == "push" and .head_branch == "main" and
         .head_sha == $prior_sha and .run_number == 80 and .run_attempt == 1 and
         .status == "completed" and .conclusion == "failure";
      length == 1 and (.[0] | .total_count == 2 and (.workflow_runs | length == 2) and
        ([.workflow_runs[] | select(current)] | length == 1) and
        ([.workflow_runs[] | select(failed_original)] | length == 1))
    ' >/dev/null ||
    reject 'Run 80 and this activation are not the only two push runs with the expected state.'

  public_github "runs/$prior_run/attempts/1/jobs" --data-urlencode 'per_page=20' |
    jq -es '
      def failed_scenario($id; $scenario):
        ([.jobs[] | select(.id == $id and
          .name == ("Fixed candidate browser verification (" + $scenario + ")") and
          .status == "completed" and .conclusion == "failure" and
          ([.steps[] | select(.name == "Run the fixed scenario on the pinned product candidate" and
            .status == "completed" and .conclusion == "failure")] | length == 1))] | length == 1);
      length == 1 and (.[0] | .total_count == (.jobs | length) and
        (.jobs | length == (map(.id) | unique | length)) and
        failed_scenario(164013966024; "questions-native-return") and
        failed_scenario(164013965964; "atlas-fixed-view"))
    ' >/dev/null ||
    reject 'Run 80 does not retain both reviewed failed scenario jobs.'

  public_github "runs/$prior_run/artifacts" --data-urlencode 'per_page=20' |
    jq -es '
      def saved($id; $scenario; $digest):
        ([.artifacts[] | select(.id == $id and .expired == false and .digest == $digest and
          .name == ("candidate-browser-proof-" + $scenario))] | length == 1);
      length == 1 and (.[0] | .total_count == (.artifacts | length) and
        (.artifacts | length == (map(.id) | unique | length)) and
        saved(18332867278; "questions-native-return"; "sha256:add95343151203205e831b6288f7edcec7d7fb46a0c0a6ae4f8370135aaf3726") and saved(18333386548; "atlas-fixed-view"; "sha256:359c175343f075cd6af843c5e87b8d82cf242daef7f0f6f71c8ccf61a4948e9f"))
    ' >/dev/null ||
    reject 'Run 80 does not retain both reviewed proof artifacts.'
else
  workflow_runs push |
    jq -es --argjson id "$GITHUB_RUN_ID" --argjson number "$GITHUB_RUN_NUMBER" --arg sha "$GITHUB_SHA" '
      length == 1 and (.[0] | .total_count == 1 and (.workflow_runs | length == 1) and
      (.workflow_runs[0] | .id == $id and .event == "push" and .head_branch == "main" and
       .head_sha == $sha and .run_number == $number and .run_attempt == 1))
    ' >/dev/null ||
    reject 'GitHub did not return exactly this one automatic activation.'
fi

printf '%s\n' 'scenarios=["questions-native-return","atlas-fixed-view"]' >> "$GITHUB_OUTPUT"
