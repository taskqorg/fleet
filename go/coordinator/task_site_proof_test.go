package main

import (
	"testing"

	"fleet/contract"
)

func TestSiteSessionProven(t *testing.T) {
	id := "agent-admin@dev-next.invalid"
	run, other := "ex1", "ex2"
	target := contract.AgentSiteTarget{Id: "dev-next", Origin: "https://dev-next.example.test", ExpectedIdentity: &id,
		Probe: contract.AgentSiteProbe{Path: "/api/me"}}
	requested := map[string][]string{"dev-next": {"/admin/orders"}}
	obs := func(mut func(*contract.BrowserTargetObservation)) []contract.BrowserTargetObservation {
		o := contract.BrowserTargetObservation{ProjectId: "cs", TargetId: "dev-next", ExecutionId: &run,
			Generation: "g", ReasonCode: "verified", VerifiedPaths: []string{"/api/me", "/admin/orders"}}
		if mut != nil {
			mut(&o)
		}
		return []contract.BrowserTargetObservation{o}
	}
	paths := func(p ...string) func(*contract.BrowserTargetObservation) {
		return func(o *contract.BrowserTargetObservation) { o.VerifiedPaths = p }
	}
	gen := func(g string) func(contract.AgentSiteTarget) string {
		return func(contract.AgentSiteTarget) string { return g }
	}
	noIdentity := contract.AgentSiteTarget{Id: "dev-next"}
	targets := []contract.AgentSiteTarget{target}
	for _, tc := range []struct {
		name      string
		obs       []contract.BrowserTargetObservation
		targets   []contract.AgentSiteTarget
		current   func(contract.AgentSiteTarget) string
		requested map[string][]string
		want      bool
	}{
		{"requested page loaded on the run's resolved target", obs(nil), targets, gen("g"), requested, true},
		{"requested page with a trailing slash", obs(paths("/admin/orders/")), targets, gen("g"), requested, true},
		{"launch probe only, the browser was never used", obs(paths()), targets, gen("g"), requested, false},
		{"whoami call alone", obs(paths("/api/me")), targets, gen("g"), requested, false},
		{"unrelated page only", obs(paths("/api/me", "/settings")), targets, gen("g"), requested, false},
		// The browser reports no path for a 404 or 500 document, so the requested page stays unloaded.
		{"requested page answered 404", obs(paths("/api/me")), targets, gen("g"), requested, false},
		{"one of two requested pages", obs(nil), targets, gen("g"), map[string][]string{"dev-next": {"/admin/orders", "/admin/users"}}, false},
		{"task names no page", obs(nil), targets, gen("g"), nil, false},
		{"no observation", nil, targets, gen("g"), requested, false},
		{"target without expected identity", obs(nil), []contract.AgentSiteTarget{noIdentity}, gen("g"), requested, false},
		{"grant or identity changed since the run", obs(nil), targets, gen("g2"), requested, false},
		{"grant gone", obs(nil), targets, gen(""), requested, false},
		{"identity mismatch", obs(func(o *contract.BrowserTargetObservation) { o.ReasonCode = "identity_mismatch" }), targets, gen("g"), requested, false},
		{"requested page on another target", obs(nil), targets, gen("g"), map[string][]string{"prod": {"/admin/orders"}}, false},
		{"another run", obs(func(o *contract.BrowserTargetObservation) { o.ExecutionId = &other }), targets, gen("g"), requested, false},
		{"no generation", obs(func(o *contract.BrowserTargetObservation) { o.Generation = "" }), targets, gen(""), requested, false},
		{"another project", obs(func(o *contract.BrowserTargetObservation) { o.ProjectId = "dam" }), targets, gen("g"), requested, false},
	} {
		if got := siteSessionProven(tc.obs, "cs", run, tc.targets, tc.current, tc.requested); got != tc.want {
			t.Errorf("%s: proven = %t, want %t", tc.name, got, tc.want)
		}
	}
}
