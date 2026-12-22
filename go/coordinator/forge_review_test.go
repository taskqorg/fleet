package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement: T-FLT-27 — forge review validation refuses malformed repository slugs, branches, descriptions, and GitHub actor names.
// Risk: path injection, newline injection, or invalid GitHub status payloads bypass coordinator validation.
func TestForgeReviewInputValidation(t *testing.T) {
	for _, badRepo := range []string{"", "owner", "owner/repo/extra", "../repo", "owner/.."} {
		if validForgeRepoSlug(badRepo) {
			t.Fatalf("accepted bad repo %q", badRepo)
		}
	}
	if !validForgeRepoSlug("taskqorg/fleet") {
		t.Fatal("refused valid repo slug")
	}
	for _, badBranch := range []string{"", "/fleet/a", "fleet/a/", "fleet//a", "fleet/../a", "fleet/a b", "fleet/a\nb", "fleet/a:b"} {
		if validForgeBranch(badBranch) {
			t.Fatalf("accepted bad branch %q", badBranch)
		}
	}
	if !validForgeBranch("fleet/session-123") {
		t.Fatal("refused valid branch")
	}
	for _, badDesc := range []string{"", "   ", "line1\nline2", strings.Repeat("a", 141)} {
		if validForgeDescription(badDesc) {
			t.Fatalf("accepted bad description %q", badDesc)
		}
	}
	if !validForgeDescription("medium, 0 findings fixed") {
		t.Fatal("refused valid description")
	}
	for _, badActor := range []string{"", "a b", "a/b", "a\nb"} {
		if validForgeGithubActor(badActor) {
			t.Fatalf("accepted bad github actor %q", badActor)
		}
	}
	if !validForgeGithubActor("fleet-bot") {
		t.Fatal("refused valid github actor")
	}
}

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
