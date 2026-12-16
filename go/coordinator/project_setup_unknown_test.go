package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
)

// A poll whose activeExecutions is null (unknown) drops no retained browser-site evidence; a known list that lacks the
// run still ages it out.
func TestSanitizeBrowserTargetsUnknownActivityKeepsEvidence(t *testing.T) {
	now := time.Now().UnixMilli()
	old := now - 2*contract.SiteAccessEvidenceAge.Milliseconds()
	execution := "run1"
	obs := []contract.BrowserTargetObservation{{ProjectId: "p", TargetId: "t", ExecutionId: &execution,
		Generation: strings.Repeat("ab", 32), StartedAt: old, CheckedAt: old, ReasonCode: "verified"}}
	if got := sanitizeBrowserTargets(obs, nil, now); len(got) != 1 {
		t.Fatalf("unknown activity dropped evidence: %v", got)
	}
	if got := sanitizeBrowserTargets(obs, []string{execution}, now); len(got) != 1 {
		t.Fatalf("active run lost evidence: %v", got)
	}
	if got := sanitizeBrowserTargets(obs, []string{}, now); len(got) != 0 {
		t.Fatalf("known list without the run kept old evidence: %v", got)
	}
}
