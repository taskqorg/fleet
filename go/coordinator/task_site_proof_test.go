package main

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"fleet/contract"
)

func TestSiteSessionProven(t *testing.T) {
	id := "agent-admin@dev-next.invalid"
	run, other := "ex1", "ex2"
	target := contract.AgentSiteTarget{Id: "dev-next", ExpectedIdentity: &id}
	calls, none := int64(2), int64(0)
	obs := func(mut func(*contract.BrowserTargetObservation)) []contract.BrowserTargetObservation {
		o := contract.BrowserTargetObservation{ProjectId: "cs", TargetId: "dev-next", ExecutionId: &run,
			Generation: "g", ReasonCode: "verified", BrowserCalls: &calls}
		if mut != nil {
			mut(&o)
		}
		return []contract.BrowserTargetObservation{o}
	}
	gen := func(g string) func(contract.AgentSiteTarget) string { return func(contract.AgentSiteTarget) string { return g } }
	noIdentity := contract.AgentSiteTarget{Id: "dev-next"}
	for _, tc := range []struct {
		name    string
		obs     []contract.BrowserTargetObservation
		targets []contract.AgentSiteTarget
		current func(contract.AgentSiteTarget) string
		want    bool
	}{
		{"verified session on the run's resolved target", obs(nil), []contract.AgentSiteTarget{target}, gen("g"), true},
		{"launch probe only, the browser was never used", obs(func(o *contract.BrowserTargetObservation) { o.BrowserCalls = nil }), []contract.AgentSiteTarget{target}, gen("g"), false},
		{"zero browser calls", obs(func(o *contract.BrowserTargetObservation) { o.BrowserCalls = &none }), []contract.AgentSiteTarget{target}, gen("g"), false},
		{"no observation (zero verified surfaces)", nil, []contract.AgentSiteTarget{target}, gen("g"), false},
		{"target without expected identity", obs(nil), []contract.AgentSiteTarget{noIdentity}, gen("g"), false},
		{"grant or identity changed since the run", obs(nil), []contract.AgentSiteTarget{target}, gen("g2"), false},
		{"grant gone", obs(nil), []contract.AgentSiteTarget{target}, gen(""), false},
		{"identity mismatch", obs(func(o *contract.BrowserTargetObservation) { o.ReasonCode = "identity_mismatch" }), []contract.AgentSiteTarget{target}, gen("g"), false},
		{"target no longer declared", obs(func(o *contract.BrowserTargetObservation) { o.TargetId = "prod" }), []contract.AgentSiteTarget{target}, gen("g"), false},
		{"another run", obs(func(o *contract.BrowserTargetObservation) { o.ExecutionId = &other }), []contract.AgentSiteTarget{target}, gen("g"), false},
		{"no generation", obs(func(o *contract.BrowserTargetObservation) { o.Generation = "" }), []contract.AgentSiteTarget{target}, gen("g"), false},
		{"another project", obs(func(o *contract.BrowserTargetObservation) { o.ProjectId = "dam" }), []contract.AgentSiteTarget{target}, gen("g"), false},
	} {
		if got := siteSessionProven(tc.obs, "cs", run, tc.targets, tc.current); got != tc.want {
			t.Errorf("%s: proven = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestSiteVerifySkillLoadsInWorkerProfiles(t *testing.T) {
	t.Setenv("FLEET_PROFILES_DIRECTORY", "../../config/agents")
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", "../../config")
	for _, name := range []string{"coding-worker", "claude-worker"} {
		raw, err := os.ReadFile("../../config/agents/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		skills, err := profileSkills(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		var texts []string
		for _, s := range skills {
			if s.ID == "site-verify" && s.Text != "" {
				texts = append(texts, s.Text)
			}
		}
		if len(texts) != 1 {
			t.Fatalf("%s: site-verify loaded %d times", name, len(texts))
		}
		if !slices.ContainsFunc(texts, func(x string) bool { return len(x) > 100 }) {
			t.Errorf("%s: site-verify text empty", name)
		}
	}
}
