package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement: a definition nobody changed in Fleet follows the repository on a release; one changed in Fleet stays
// and shows repository-changed. Risk: a merged repository change never reaches the store (prod ran pipelines without the
// descriptions #1041 shipped, 2026-11-26), or a release overwrites an edit made in Fleet.
func TestDefinitionsFollowTheRepository(t *testing.T) {
	e := openTestCoordinator(t, false)
	files, broken := shippedDefinitions()
	release := func(id, description string) {
		t.Helper()
		next := make([]definitionFile, 0, len(files))
		for _, f := range files {
			if f.kind == "pipeline" && f.id == id {
				var d map[string]any
				json.Unmarshal(f.raw, &d)
				d["description"] = description
				f.raw, _ = json.Marshal(d)
			}
			next = append(next, f)
		}
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return reconcileDefinitions(q, next, broken, "test-"+description)
		}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(id string) contract.DefinitionGetReply {
		t.Helper()
		var r contract.DefinitionGetReply
		e.opInto(t, "definition_get", map[string]any{"kind": "pipeline", "id": id}, e.ownerHeaders(), &r)
		return r
	}

	before := get("search-basic")
	release("search-basic", "Searches the web.")
	after := get("search-basic")
	if after.Revision != before.Revision+1 || after.State != contract.DefinitionStateSynced || after.Content.Pipeline == nil {
		t.Fatalf("a synced head follows the repository: %d -> %d %s", before.Revision, after.Revision, after.State)
	}
	var d map[string]any
	json.Unmarshal([]byte(after.Text), &d)
	if d["description"] != "Searches the web." {
		t.Fatalf("head content: %s", after.Text)
	}

	// An edit in Fleet: the next release records the repository and leaves the head.
	var edited map[string]any
	json.Unmarshal([]byte(after.Text), &edited)
	edited["description"] = "Edited in Fleet."
	var saved map[string]any
	e.opInto(t, "definition_save", map[string]any{"kind": "pipeline", "id": "search-basic", "baseRevision": after.Revision, "content": map[string]any{"pipeline": edited}, "message": "edit"}, e.ownerHeaders(), &saved)
	mid := get("search-basic")
	release("search-basic", "Searches the web, again.")
	last := get("search-basic")
	if last.Revision != mid.Revision || last.State != contract.DefinitionStateRepositoryChanged {
		t.Fatalf("an edited head stays: %d -> %d %s", mid.Revision, last.Revision, last.State)
	}
}

// A repository-only change must reach Setup's recovery panel even when authored
// settings contain a spelling that folds to a coordinator-owned response key.
func TestProjectContextReportsRepositoryOnlyChange(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "setup-write-fence"
	owner := e.ownerHeaders()
	files, broken := shippedDefinitions()
	bundle := func(settings doc) doc {
		settings["id"], settings["name"] = project, "Setup write fence"
		settings["contextFiles"] = []string{}
		return doc{"settings": settings, "contextFiles": []doc{}}
	}
	first := jsonBytes(bundle(doc{"description": "Initial repository revision", "AgentSiteAccess": "authored note"}))
	release := func(raw []byte) {
		t.Helper()
		snapshot := append(files[:len(files):len(files)], definitionFile{
			kind: "project", id: project, path: "config/projects/setup-write-fence.json", raw: raw,
		})
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return reconcileDefinitions(q, snapshot, broken, "setup-write-fence-test")
		}); err != nil {
			t.Fatal(err)
		}
	}
	release(first)
	var initial contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": project}, owner, &initial)
	if initial.Content.Settings.AgentSiteAccess != nil || rawText(initial.Content.Settings.Rest["AgentSiteAccess"]) != "authored note" {
		t.Fatal("legacy read did not preserve the authored note as an untyped setting")
	}
	enabled := resourceReadsEnabled
	resourceReadsEnabled = true
	t.Cleanup(func() { resourceReadsEnabled = enabled })
	var detail contract.ProjectDetailReply
	e.opInto(t, "project_detail", doc{"projectId": project}, owner, &detail)
	if detail.Content.Settings.AgentSiteAccess != nil || rawText(detail.Content.Settings.Rest["AgentSiteAccess"]) != "authored note" {
		t.Fatal("prepared read did not preserve the authored note as an untyped setting")
	}
	authoredUsage := emptyResourceSummary()
	authoredUsage.Executions = 42
	var saved projectWriteResult
	e.opInto(t, "project_update", doc{
		"projectId": project, "requestId": "edit-setup-write-fence", "baseRevision": 1, "baseRepoSha": gitBlobSha(first),
		"content": bundle(doc{
			"description": "Stored draft rules", "reposha": gitBlobSha(first), "ReViSiOn": "authored",
			"Content": "authored content", "Resources": "authored usage", "resources": authoredUsage, "AgentSiteAccess": "authored note",
		}),
	}, owner, &saved)

	next := jsonBytes(bundle(doc{"description": "Changed repository revision"}))
	release(next)
	var context contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": project}, owner, &context)
	// One home per kind: a project's store head differing from its seed file is not compared and not exported.
	if context.Revision != saved.Revision || context.SourceState != nil || context.RepoSha != nil || context.RepositorySource != nil {
		t.Fatalf("a project reads its store head with no repository state: %+v", context)
	}
	// An agent in the same situation (edited in Fleet) is ahead and exported; the project is not.
	var head contract.DefinitionGetReply
	e.opInto(t, "definition_get", doc{"kind": "pipeline", "id": "search-basic"}, owner, &head)
	var edited doc
	json.Unmarshal([]byte(head.Text), &edited)
	edited["description"] = "Edited in Fleet."
	e.opInto(t, "definition_save", doc{"kind": "pipeline", "id": "search-basic", "baseRevision": head.Revision, "content": doc{"pipeline": edited}, "message": "edit"}, owner, &doc{})
	var after contract.DefinitionGetReply
	e.opInto(t, "definition_get", doc{"kind": "pipeline", "id": "search-basic"}, owner, &after)
	if after.State != contract.DefinitionStateAhead || after.Revision <= head.Revision {
		t.Fatalf("the edited pipeline is ahead at a new revision: %s r%d", after.State, after.Revision)
	}
	var exported contract.DefinitionExportReply
	e.opInto(t, "definition_export", doc{}, owner, &exported)
	agentExported := false
	for _, f := range exported.Files {
		if strings.HasPrefix(f.Path, "config/projects/") {
			t.Fatalf("a project is never exported: %s", f.Path)
		}
	}
	for _, c := range exported.Covers {
		agentExported = agentExported || c.Kind == contract.DefinitionKindPipeline && c.Id == "search-basic" && c.Revision == after.Head
	}
	if !agentExported {
		t.Fatalf("an ahead pipeline is still exported: %+v", exported.Files)
	}
	if rawText(context.Description) != "Stored draft rules" || !slices.Contains(context.UnknownKeys, "Content") ||
		!slices.Contains(context.UnknownKeys, "Resources") || rawText(context.Content.Settings.Rest["AgentSiteAccess"]) != "authored note" {
		t.Fatalf("Setup did not retain the authored bundle and legacy description: %+v", context)
	}
	if context.Resources == nil || context.Resources.Executions != 0 {
		t.Fatalf("Setup did not return measured fixture usage: %+v", context.Resources)
	}
	if _, err := e.ownerStore.pool.Exec(e.ctx, "ALTER TABLE execution RENAME TO fixture_unavailable_execution"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := e.ownerStore.pool.Exec(e.ctx, "ALTER TABLE fixture_unavailable_execution RENAME TO execution"); err != nil {
			t.Error(err)
		}
	})
	var unavailable contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": project}, owner, &unavailable)
	if unavailable.Resources != nil {
		t.Fatal("unavailable usage must leave the saved configuration readable")
	}
}
