package main

import (
	"errors"
	"strings"
	"testing"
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

// A source host and execution actor can have separate grants to the same repository's project.
func TestForgeSourceUsesCurrentProjectGrants(t *testing.T) {
	e := openTestCoordinator(t, false)
	const holder, project = "member@trial.test", "desiign"
	run := agentExecution{DirectedBy: testOwnerEmail, EffectiveAccount: jsonBytes(resolvedAccount{Holder: holder})}
	check := func(target string, allowed bool) {
		t.Helper()
		if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			person, err := forgeResolveActor(q, run, target, holder)
			if allowed {
				if err != nil || person == nil || person.Email != testOwnerEmail {
					t.Fatalf("granted source returned person=%v, err=%v", person, err)
				}
			} else {
				var denied *HTTPError
				if person != nil || !errors.As(err, &denied) || denied.Code != 403 {
					t.Fatalf("ungranted source returned person=%v, err=%v", person, err)
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(project, true)
	check("hello-world", false)
	run.TakenFrom = "outsider@trial.test"
	check(project, false)
}
