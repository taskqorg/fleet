package main

import (
	"testing"

	"fleet/contract"
)

// A queued run can still reference the coding revision that contained Hydrogen Low.
func TestCodingPreferenceSkipsRoutineModelInPinnedClass(t *testing.T) {
	class, err := contract.ParseModelClass([]byte(`{"id":"coding","candidates":[
		{"harness":"codex","model":"gpt-6.2-sol","effort":"medium"},
		{"harness":"antigravity","model":"gemini-4-hydrogen-low"},
		{"harness":"claude","model":"sonnet"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	settings := contract.PersonSettings{HarnessPreferences: map[string]contract.BalancePreferenceSetting{
		"antigravity": {Value: contract.BalancePreferencePrefer},
	}}
	ordered := orderedModelCandidates(class, settings, 0)
	if len(ordered) != 2 || ordered[0].Model != "gpt-6.2-sol" || ordered[1].Model != "sonnet" {
		t.Fatalf("ordinary coding order: %+v", ordered)
	}
}
