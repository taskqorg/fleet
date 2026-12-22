#!/usr/bin/env bash
# Classify the net tree change between two release candidates.
set -euo pipefail
paths=$(mktemp)
trap 'rm -f "$paths"' EXIT
# Treat a rename as deletion plus addition so moves across the runtime boundary count.
git diff --no-renames --name-only -z "$1" "$2" -- > "$paths"
kind=none
while IFS= read -r -d '' path; do
  case "$path" in
    # Shipped prompts, project rules and verifier test programs are runtime inputs.
    config/lab/rubrics/*.md|config/skills/*/SKILL.md|\
    tests/ui/design-image-parity.test.mjs|tests/ui/vm-transport.test.mjs|\
    tests/ui/vm-transport.test.py|tests/ui/design-capture-vm.test.py|tests/ui/host-capture.test.py)
      echo native
      exit 0 ;;
    docs/*|*.md|.github/*|.claude/*|.gitignore|evidence/*|packages/ui/book/*|\
    go/*_test.go|tests/*|scripts/check.sh|scripts/docs-report.ts|scripts/design-report-comment.ts|\
    deploy/publish-release.sh|deploy/publish-release-test.sh)
      ;;
    app/src/*|packages/ui/src/*|packages/ui/icons.json)
      kind=ui ;;
    *)
      echo native
      exit 0 ;;
  esac
done < "$paths"
echo "$kind"
