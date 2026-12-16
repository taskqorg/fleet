package main

import (
	"strings"
	"testing"

	"fleet/contract"
)

func TestDesignVerifierAcceptsActionRequiredCheck(t *testing.T) {
	sha, hash := strings.Repeat("a", 40), strings.Repeat("b", 64)
	id := int64(7)
	o := contract.DesignVerifierObservation{Kind: "pull_request", Revision: sha, Head: &sha, ExternalId: &hash, CheckRunId: &id}
	for state, want := range map[string]string{"action_required": "pull_request", "success": "pull_request", "bogus": ""} {
		o.State = state
		if got := designVerifierObservationField(o, 0); got != want {
			t.Errorf("state %q: field %q, want %q", state, got, want)
		}
	}
}
