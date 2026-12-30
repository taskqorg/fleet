#!/usr/bin/env bash
set -euo pipefail
export FIXTURE_CHECKOUT="$FIXTURE_ROOT/checkout"
git clone --quiet --shared --no-checkout "$FIXTURE_REPO" "$FIXTURE_CHECKOUT"
git -C "$FIXTURE_CHECKOUT" checkout --quiet --detach "$FIXTURE_HEAD"
cd "$FIXTURE_REPO/go/coordinator"
status=0
timeout --signal=TERM --kill-after=30s 420s ../../scripts/check-scratch.sh --pg -- \
  "$FIXTURE_ROOT/coordinator" -test.run '^TestReviewerAdmissionFixture$' -test.v -test.timeout=390s || status=$?

# Collect only created scopes and sanitized fixture files. The PostgreSQL
# coordinator's data and the fixture host credential are never uploaded.
systemctl --user list-units 'fleet-run-*.scope' --no-legend --plain > "$FIXTURE_EVIDENCE/final-scopes"
find "$FIXTURE_ROOT" \( -name postmaster.pid -o -name 'fleet-check.*' -o -name fixture-key \) > "$FIXTURE_EVIDENCE/final-leftovers"
[[ ! -s $FIXTURE_EVIDENCE/final-scopes && ! -s $FIXTURE_EVIDENCE/final-leftovers ]]
[[ $status == 0 ]]
python3 "$FIXTURE_REPO/tests/reviewer-admission/check-evidence.py" | tee "$FIXTURE_EVIDENCE/result.json"
