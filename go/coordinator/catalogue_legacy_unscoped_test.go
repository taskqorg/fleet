package main

import (
	"testing"

	"fleet/contract"
)

func TestUnscopedCataloguePreservesLegacyCodingSelection(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "fleet", nil)
	lifecycleSQL(t, e, `INSERT INTO project_recommendation (id, project_id, method_id, actor)
		VALUES ('recommendation:fleet', 'fleet', 'coding-task', 'fixture-owner')`)
	check := func(capability, wantMethod, wantSource string) {
		t.Helper()
		args := doc{"projectId": "fleet"}
		if capability != "" {
			args["capability"] = capability
		}
		var got contract.CatalogueReply
		e.opInto(t, "catalogue", args, e.ownerHeaders(), &got)
		method, _ := jsonString(got.RecommendedMethod)
		source, _ := jsonString(got.RecommendationSource)
		if method != wantMethod || source != wantSource {
			t.Fatalf("catalogue(%q) recommendation = %q (%s), want %q (%s)", capability, method, source, wantMethod, wantSource)
		}
	}
	check("", "coding-task", "project-selected")
	check("coding", "coding-task", "project-selected")
	check("web-research", "search-basic", "shared")

	var saved map[string]any
	e.opInto(t, "recommendation_set_scoped", doc{"projectId": "fleet", "methodId": "search-basic", "capability": "web-research"}, e.ownerHeaders(), &saved)
	check("", "search-basic", "project-selected")
	check("coding", "coding-task", "project-selected")

	lifecycleSQL(t, e, `DELETE FROM project_recommendation_by_capability WHERE project_id = 'fleet' AND capability = 'web-research'`)
	e.opInto(t, "recommendation_set_scoped", doc{"projectId": "fleet", "methodId": "coding-task-reviewed", "capability": "coding"}, e.ownerHeaders(), &saved)
	check("", "search-basic", "shared")
	check("coding", "coding-task-reviewed", "project-selected")

	e.opInto(t, "recommendation_set", doc{"projectId": "fleet", "methodId": "search-basic"}, e.ownerHeaders(), &saved)
	if saved["id"] != "recommendation:fleet" {
		t.Fatalf("legacy recommendation id = %v", saved["id"])
	}
	check("", "search-basic", "project-selected")
	check("coding", "coding-task-reviewed", "project-selected")

	code, reply := e.callJSON(t, "POST", "/api/ops/recommendation_set_scoped",
		doc{"projectId": "fleet", "methodId": "search-basic", "capability": "design"}, e.ownerHeaders())
	if code != 400 {
		t.Fatalf("capability mismatch = HTTP %d %v, want 400", code, reply)
	}
}

func TestUnscopedCataloguePreservesConfiguredProjectMethod(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	create := func(id, method string) {
		t.Helper()
		e.opInto(t, "project_create", doc{"id": id, "requestId": id, "content": doc{
			"settings":     doc{"id": id, "name": id, "recommendedMethod": method, "contextFiles": []string{"rules.md"}},
			"contextFiles": []doc{{"path": "rules.md", "text": "Configured catalogue fixture."}},
		}}, h, &projectWriteResult{})
	}
	check := func(projectID, capability, wantMethod, wantSource string) {
		t.Helper()
		body := doc{"projectId": projectID}
		if capability != "" {
			body["capability"] = capability
		}
		var got contract.CatalogueReply
		e.opInto(t, "catalogue", body, h, &got)
		method, _ := jsonString(got.RecommendedMethod)
		source, _ := jsonString(got.RecommendationSource)
		if method != wantMethod || source != wantSource {
			t.Fatalf("catalogue(%q, %q) recommendation = %q (%s), want %q (%s)", projectID, capability, method, source, wantMethod, wantSource)
		}
	}
	create("c28-configured", "coding-task-reviewed")
	check("c28-configured", "", "coding-task-reviewed", "project")
	check("c28-configured", "coding", "coding-task-reviewed", "project")
	check("c28-configured", "web-research", "search-basic", "shared")

	const insert = `INSERT INTO project_recommendation (id,project_id,method_id,actor) VALUES ($1,$2,$3,$4)`
	lifecycleSQL(t, e, insert, "recommendation:c28-configured", "c28-configured", "coding-task", "owner")
	check("c28-configured", "", "coding-task", "project-selected")

	// The method exists only inside dam; a setting and an old row in another
	// project cannot make that method eligible for a recommendation.
	privateMethod := "doc-recognize-agent-codex-sub-gpt62"
	create("c28-unrelated", privateMethod)
	lifecycleSQL(t, e, insert, "recommendation:c28-unrelated", "c28-unrelated", privateMethod, "owner")
	check("c28-unrelated", "", "search-basic", "shared")

	create("fleet", "fdesign")
	check("fleet", "", "search-basic", "shared")
	check("fleet", "design", "fdesign", "project")

	outsider := e.ownerHeaders()
	outsider["X-Fleet-Person"] = "outsider@trial.test"
	code, reply := e.callJSON(t, "POST", "/api/ops/catalogue", doc{"projectId": "c28-configured"}, outsider)
	if code != 404 || reply["message"] != "Unknown project" {
		t.Fatalf("outside project catalogue = HTTP %d %v, want opaque 404", code, reply)
	}
}
