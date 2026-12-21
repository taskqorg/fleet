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
	run := "ex1"
	obs := func(mut func(*contract.BrowserTargetObservation)) []contract.BrowserTargetObservation {
		o := contract.BrowserTargetObservation{ProjectId: "cs", TargetId: "dev-next", ExecutionId: &run,
			Generation: "g", ReasonCode: "verified"}
		if mut != nil {
			mut(&o)
		}
		return []contract.BrowserTargetObservation{o}
	}
	other := "ex2"
	for _, tc := range []struct {
		name     string
		obs      []contract.BrowserTargetObservation
		target   string
		expected *string
		want     bool
	}{
		{"verified session", obs(nil), "dev-next", &id, true},
		{"no observation at all (zero verified surfaces)", nil, "dev-next", &id, false},
		{"run has no site target", obs(nil), "", &id, false},
		{"target without expected identity", obs(nil), "dev-next", nil, false},
		{"identity mismatch", obs(func(o *contract.BrowserTargetObservation) { o.ReasonCode = "identity_mismatch" }), "dev-next", &id, false},
		{"another target", obs(func(o *contract.BrowserTargetObservation) { o.TargetId = "prod" }), "dev-next", &id, false},
		{"another run", obs(func(o *contract.BrowserTargetObservation) { o.ExecutionId = &other }), "dev-next", &id, false},
		{"no grant generation", obs(func(o *contract.BrowserTargetObservation) { o.Generation = "" }), "dev-next", &id, false},
		{"another project", obs(func(o *contract.BrowserTargetObservation) { o.ProjectId = "dam" }), "dev-next", &id, false},
	} {
		if got := siteSessionProven(tc.obs, "cs", tc.target, run, tc.expected); got != tc.want {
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
