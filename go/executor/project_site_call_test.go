package main

import (
	"slices"
	"testing"
	"time"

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

// Requirement: a page the run's browser loads before its launch probe is stored, or before a re-probe, stays the
// run's proof once a verified observation of that run is stored; an unverified probe never carries it, and the
// pages leave with the run.
func TestRecordSiteCallBeforeProbe(t *testing.T) {
	e := &executor{}
	run := "ex1"
	target, generation := "dev-next", "g"
	reply := func(issued int64) contract.BrowserAccessReply {
		return contract.BrowserAccessReply{TargetId: &target, Generation: &generation, IssuedAt: &issued}
	}
	e.recordSiteCall(run, target, "/admin/orders")
	e.recordSiteProbe("cs", run, reply(1), "auth_rejected", 0)
	key := siteObservationKey{"cs", target, run}
	if got := e.siteHealth.proof[key].VerifiedPaths; len(got) != 0 {
		t.Fatalf("unverified probe carries %v", got)
	}
	e.recordSiteProbe("cs", run, reply(2), "verified", 0)
	if got := e.siteHealth.proof[key].VerifiedPaths; !slices.Equal(got, []string{"/admin/orders"}) {
		t.Fatalf("verified probe after the call = %v", got)
	}
	e.recordSiteCall(run, target, "/billing")
	e.recordSiteProbe("cs", run, reply(3), "verified", 0)
	if got := e.siteHealth.proof[key].VerifiedPaths; !slices.Equal(got, []string{"/admin/orders", "/billing"}) {
		t.Fatalf("re-probe lost pages: %v", got)
	}
	e.siteHealth.last = time.Now()
	e.siteHealth.busy = true
	e.projectSiteStatus([]string{"another-run"})
	if len(e.siteHealth.calls) != 0 {
		t.Fatalf("pages outlived the run: %v", e.siteHealth.calls)
	}
}
