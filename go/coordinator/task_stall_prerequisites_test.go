package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

// A stale generic card must neither block a known prerequisite nor replace an
// authorized decision. Exercise the question operation and the work-stall audit
// against synthetic retained records, without running a trigger or forge call.
var granted = true

func TestGrantMarkerOnlyOnGrantAuthority(t *testing.T) {
	for _, authority := range []contract.DeliveryAuthorityKind{"external_authority", "product_decision", "project_grant", "project_policy"} {
		d := contract.DeliveryAuthorityDecision{Authority: authority, Check: "c", Diagnosis: "d", Attempts: "a", Uncertainty: "u", Waiting: "w", Recommendation: "Allow",
			Choices: []contract.DeliveryAuthorityChoice{{Label: "Allow", Consequence: "x", Grants: &granted}, {Label: "Keep", Consequence: "y"}}}
		_, _, _, err := deliveryAuthorityCopy("title", d)
		grant := authority == "project_grant" || authority == "project_policy"
		if (err == nil) != grant {
			t.Errorf("%s: err=%v, want accepted=%v", authority, err, grant)
		}
	}
	allow := contract.DeliveryAuthorityChoice{Label: "Allow", Consequence: "x", Grants: &granted}
	keep := contract.DeliveryAuthorityChoice{Label: "Keep", Consequence: "y"}
	markedKeep := keep
	markedKeep.Grants = &granted
	for _, tc := range []struct {
		name           string
		recommendation string
		choices        []contract.DeliveryAuthorityChoice
		ok             bool
	}{
		{"one marked recommended choice", "Allow", []contract.DeliveryAuthorityChoice{allow, keep}, true},
		{"marked decline", "Allow", []contract.DeliveryAuthorityChoice{{Label: "Allow", Consequence: "x"}, markedKeep}, false},
		{"every choice marked", "Allow", []contract.DeliveryAuthorityChoice{allow, markedKeep}, false},
		{"marked choice not recommended", "Keep", []contract.DeliveryAuthorityChoice{allow, keep}, false},
	} {
		d := contract.DeliveryAuthorityDecision{Authority: "project_grant", Check: "c", Diagnosis: "d", Attempts: "a", Uncertainty: "u", Waiting: "w",
			Recommendation: tc.recommendation, Choices: tc.choices}
		_, _, card, err := deliveryAuthorityCopy("title", d)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err=%v, want accepted=%v", tc.name, err, tc.ok)
		}
		if tc.ok && !strings.Contains(card, "Allow — x "+grantingChoiceNote) {
			t.Errorf("%s: card %q does not show which answer approves", tc.name, card)
		}
	}
}
