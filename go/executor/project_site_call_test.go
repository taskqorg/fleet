package main

import (
	"slices"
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
	e.recordSiteCall(run, "dev-next", "/admin/orders")
	e.recordSiteCall(run, "dev-next", "/admin/orders")
	e.recordSiteCall(run, "dev-next", "/api/me")
	e.recordSiteCall(run, "dev-next", "relative")
	e.recordSiteCall(run, "dev-next", "/x?token=secret")
	e.recordSiteCall(run, "prod", "/admin/orders")
	paths := func(k siteObservationKey) []string { return e.siteHealth.proof[k].VerifiedPaths }
	if got := paths(siteObservationKey{"cs", "dev-next", run}); !slices.Equal(got, []string{"/admin/orders", "/api/me"}) {
		t.Errorf("run paths = %v", got)
	}
	if got := paths(siteObservationKey{"cs", "dev-next", other}); len(got) != 0 {
		t.Errorf("another run's paths = %v", got)
	}
	if got := paths(siteObservationKey{"cs", "prod", run}); len(got) != 0 {
		t.Errorf("unverified observation paths = %v", got)
	}
}
