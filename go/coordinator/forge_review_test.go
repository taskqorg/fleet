package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
)

func TestRestrictReviewCheckoutRetainsOnlyDeclaredInstructionSourceBindings(t *testing.T) {
	const host = "owner-mac"
	p := &contract.StartPayload{Project: map[string]json.RawMessage{
		"repos": jsonBytes([]projectRepo{
			{ID: "other", Remote: "https://github.com/taskqorg/other.git"},
			{ID: "specq", Remote: "https://github.com/taskqorg/specq.git", Connection: "source-credential"},
			{ID: "main", Remote: "https://github.com/taskqorg/fleet.git"},
		}),
		"environments": jsonBytes([]projectEnvironment{
			{HostID: host, Repo: ptr("specq"), CheckoutPath: "/fixtures/specq"},
			{HostID: host, Repo: ptr("main"), CheckoutPath: "/fixtures/fleet"},
			{HostID: "other-host", Repo: ptr("specq"), CheckoutPath: "/other/specq"},
			{HostID: host, Repo: ptr("other"), CheckoutPath: "/fixtures/other"},
		}),
		"contextSources": jsonBytes([]contract.ContextSource{{Repo: "specq", Revision: strings.Repeat("a", 40),
			Core: []contract.ContextSourceFile{{Path: "engineering/core.md", Sha256: strings.Repeat("b", 64)}},
		}}),
	}}
	const pin = "github:github.com/taskqorg/fleet"
	if err := restrictReviewCheckout(nil, "", host, p, pin); err != nil {
		t.Fatal(err)
	}
	var project contract.ProjectContext
	if err := json.Unmarshal(jsonBytes(p.Project), &project); err != nil {
		t.Fatal(err)
	}
	if len(project.Repos) != 1 || deref(project.Repos[0].Id) != "main" || len(project.Environments) != 1 ||
		deref(project.Environments[0].CheckoutPath) != "/fixtures/fleet" || len(project.ContextSources) != 1 {
		t.Fatalf("reviewer checkout leaked or lost its source manifest: %+v", project)
	}
	b := p.ContextSourceBindings
	if b == nil || len(b.Repos) != 1 || deref(b.Repos[0].Id) != "specq" ||
		deref(b.Repos[0].Remote) != "https://github.com/taskqorg/specq.git" || b.Repos[0].Connection != nil ||
		len(b.Environments) != 1 || deref(b.Environments[0].CheckoutPath) != "/fixtures/specq" {
		t.Fatalf("wrong source-only bindings: %+v", b)
	}
}
