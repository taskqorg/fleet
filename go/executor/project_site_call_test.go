package main

import (
	"testing"

	"fleet/contract"
)

func TestRecordSiteCallCountsOnlyVerifiedRunObservation(t *testing.T) {
	e := &executor{}
	run, other := "ex1", "ex2"
	e.siteHealth.proof = map[siteObservationKey]contract.BrowserTargetObservation{
		{"cs", "dev-next", run}:   {ProjectId: "cs", TargetId: "dev-next", ExecutionId: &run, ReasonCode: "verified", StartedAt: 1, CheckedAt: 1},
		{"cs", "dev-next", other}: {ProjectId: "cs", TargetId: "dev-next", ExecutionId: &other, ReasonCode: "verified", StartedAt: 1, CheckedAt: 1},
		{"cs", "prod", run}:       {ProjectId: "cs", TargetId: "prod", ExecutionId: &run, ReasonCode: "auth_rejected", StartedAt: 1, CheckedAt: 1},
	}
	e.recordSiteCall(run, "dev-next")
	e.recordSiteCall(run, "dev-next")
	e.recordSiteCall(run, "prod")
	calls := func(k siteObservationKey) int64 {
		if c := e.siteHealth.proof[k].BrowserCalls; c != nil {
			return *c
		}
		return 0
	}
	if got := calls(siteObservationKey{"cs", "dev-next", run}); got != 2 {
		t.Errorf("run calls = %d, want 2", got)
	}
	if got := calls(siteObservationKey{"cs", "dev-next", other}); got != 0 {
		t.Errorf("another run's calls = %d, want 0", got)
	}
	if got := calls(siteObservationKey{"cs", "prod", run}); got != 0 {
		t.Errorf("unverified observation calls = %d, want 0", got)
	}
}
