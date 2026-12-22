package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

// The dispatcher gives the Fleet design stage a writable draft and no forge publication path.
func TestDesignStageDoesNotPublish(t *testing.T) {
	run := dispatchExecution{AgentConfig: jsonBytes(doc{"id": designProfileID}), Dispatch: &dispatchSpec{ProjectID: ptr("fleet")}}
	if publishes(&run) {
		t.Fatal("Fleet designer received publishing access")
	}
	run.AgentConfig = jsonBytes(doc{"id": "coding-worker"})
	if !publishes(&run) {
		t.Fatal("build profile lost its existing access")
	}
	ps, _, err := presetsOf(nil, "fleet")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.ID == "design" && (p.Role != "designer" || p.Profile != "" || p.Branch) {
			t.Fatalf("unexpected preview preset: %+v", p)
		}
	}
	project := rawObject{
		"repos": jsonBytes([]doc{
			{"id": "main", "remote": "https://github.com/taskqorg/fleet.git", "connection": "invented-secret"},
			{"id": "docs", "remote": "https://github.com/taskqorg/specq.git", "connection": "invented-context-connection"},
			{"id": "other", "remote": "https://github.com/taskqorg/other.git"},
		}),
		"environments": jsonBytes([]doc{
			{"hostId": "preview-host", "repo": "docs", "checkoutPath": "/invented/docs"},
			{"hostId": "preview-host", "repo": "main", "checkoutPath": "/invented/fleet"},
			{"hostId": "preview-host", "repo": "other", "checkoutPath": "/invented/other"},
		}),
		"contextSources": jsonBytes([]contract.ContextSource{{
			Repo: "docs", Revision: strings.Repeat("a", 40),
			Core: []contract.ContextSourceFile{{Path: "rules.md", Sha256: strings.Repeat("b", 64)}},
		}}),
		"execution": jsonBytes(doc{"forge": true, "tools": []string{"browser"}}),
		"worktree":  jsonBytes(doc{"linkPaths": []string{"shared-path"}}),
	}
	start := &contract.StartPayload{Harness: ptr("codex"), Project: project, WorkingDirectory: ptr("/invented/override")}
	profile := rawObject{"settings": jsonBytes(doc{"sandbox": false})}
	if err := restrictFleetDesignStart(start, profile, "preview-host"); err != nil {
		t.Fatal(err)
	}
	var parsed contract.ProjectContext
	if err := json.Unmarshal(jsonBytes(start.Project), &parsed); err != nil {
		t.Fatal(err)
	}
	if start.WorkingDirectory != nil || start.Branch == nil || *start.Branch || isTrue(start.GitNetwork) ||
		parsed.Execution == nil || isTrue(parsed.Execution.Forge) || !slices.Equal(parsed.Execution.Tools, []string{"node", "pnpm", "browser"}) ||
		len(parsed.Environments) != 2 || deref(parsed.Environments[0].CheckoutPath) != "/invented/fleet" ||
		len(parsed.Repos) != 2 || parsed.Repos[0].Connection != nil || len(parsed.Worktree.LinkPaths) != 0 ||
		!bytes.Equal(profile["settings"], []byte(`{"sandbox":true}`)) {
		t.Fatalf("preview start has incorrect bindings: %d repositories, %d checkouts", len(parsed.Repos), len(parsed.Environments))
	}
	if deref(parsed.Repos[1].Id) != "docs" || parsed.Repos[1].Connection != nil ||
		deref(parsed.Environments[1].Repo) != "docs" || deref(parsed.Environments[1].CheckoutPath) != "/invented/docs" ||
		len(parsed.ContextSources) != 1 {
		t.Fatal("the executor needs the pinned context repository and local host binding without a Git connection")
	}
}
