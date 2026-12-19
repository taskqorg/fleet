package main

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"fleet/contract"
)

func TestScopeCatalogue(t *testing.T) {
	b, err := os.ReadFile("../../config/catalogue.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ purpose, method string }{
		{"web-research", "search-basic"}, {"coding", "coding-task"}, {"design", "fdesign"}, {"unknown", ""}, {"document-recognition", "doc-recognize-agent-codex-sub-gpt62"},
	} {
		var c rawObject
		if err := json.Unmarshal(b, &c); err != nil {
			t.Fatal(err)
		}
		c["recommendedMethod"], c["recommendationSource"] = c["sharedDefault"], jsonBytes("shared")
		if err := scopeCatalogue(c, tc.purpose); err != nil {
			t.Fatal(err)
		}
		if got, _ := jsonString(c["recommendedMethod"]); got != tc.method {
			t.Errorf("%s: got %q", tc.purpose, got)
		}
		for _, m := range agentView[labCatalogueView](c).Methods {
			var method labMethod
			if json.Unmarshal(m, &method) != nil || method.Capability != tc.purpose {
				t.Fatal("wrong method scope")
			}
		}
	}
}
func TestScopeCatalogueChoice(t *testing.T) {
	const methods = `[
		{"id":"shared-default","capability":"design","scope":"shared","status":"recommended"},
		{"id":"configured","capability":"design","scope":"fleet","status":"experimental"},
		{"id":"saved","capability":"design","scope":"fleet","status":"experimental"},
		{"id":"moved","capability":"coding","scope":"fleet","status":"experimental"}
	]`
	for _, tc := range []struct{ name, saved, configured, want, source string }{
		{"saved wins", "saved", "configured", "saved", "project-selected"},
		{"moved selection", "moved", "configured", "configured", "project"},
		{"removed selection", "removed", "configured", "configured", "project"},
		{"wrong configured capability", "", "moved", "shared-default", "shared"},
		{"no usable candidate", "removed", "missing", "shared-default", "shared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := rawObject{"methods": json.RawMessage(methods), "configuredMethod": jsonBytes(tc.configured),
				"selectedByCapability": jsonBytes(map[string]string{"design": tc.saved})}
			if err := scopeCatalogue(c, "design"); err != nil {
				t.Fatal(err)
			}
			if got, _ := jsonString(c["recommendedMethod"]); got != tc.want || rawValue(c["recommendationSource"]) != tc.source {
				t.Fatalf("got %q (%s), want %q (%s)", got, c["recommendationSource"], tc.want, tc.source)
			}
		})
	}
	for _, tc := range []struct{ input, want string }{
		{`[]`, ""},
		{`[{"id":"a","capability":"design","scope":"shared","status":"recommended"},{"id":"b","capability":"design","scope":"shared","status":"recommended"}]`, ""},
		{`[{"id":"a","capability":"design","scope":"shared","status":"recommended"},{"id":"b","capability":"design","scope":"fleet","status":"recommended"}]`, "b"},
		{`[{"id":"a","capability":"design","scope":"shared","status":"recommended"},{"id":"b","capability":"design","scope":"fleet","status":"recommended"},{"id":"c","capability":"design","scope":"fleet","status":"recommended"}]`, ""},
	} {
		c := rawObject{"methods": json.RawMessage(tc.input)}
		if err := scopeCatalogue(c, "design"); err != nil {
			t.Fatal(err)
		}
		if got, _ := jsonString(c["recommendedMethod"]); got != tc.want {
			t.Fatalf("got %q want %q", got, tc.want)
		}
	}
	if scopeCatalogue(rawObject{}, " ") == nil {
		t.Fatal("accepted blank capability")
	}
}
func TestDesignToolDiscovery(t *testing.T) {
	p := &Person{Roles: []string{"operator"}, DirectProjects: []string{"fleet"}}
	for _, tc := range []struct {
		designer bool
		names    []string
	}{
		{false, []string{"catalogue", "pipeline_run", "pipeline_get", "session_task_attach", "question_ask"}},
		{true, []string{"design_unsealed_get", "question_ask", "project_context"}},
	} {
		got := agentTools(p, tc.designer)
		for _, n := range tc.names {
			if !slices.Contains(got, n) {
				t.Errorf("designer %v missing %s", tc.designer, n)
			}
		}
		if tc.designer {
			for _, n := range []string{"recommendation_set", "recommendation_set_scoped", "pipeline_run", "lab_promote"} {
				if slices.Contains(got, n) {
					t.Fatal(n)
				}
			}
		}
	}
}

func TestDesignProfilesResolveFdesign(t *testing.T) {
	t.Setenv("FLEET_PROFILES_DIRECTORY", "../../config/agents")
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", "../../config")
	for _, name := range []string{"pm", "codex-designer"} {
		raw, err := os.ReadFile("../../config/agents/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		skills, err := profileSkills(json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, s := range skills {
			if s.Text != "" {
				names = append(names, s.ID)
			}
		}
		for _, n := range []string{"fdesign", "design-first-ui"} {
			if !slices.Contains(names, n) {
				t.Errorf("%s missing %s", name, n)
			}
		}
	}
}

func TestScopeCatalogueKeepsIndependentProjectSelections(t *testing.T) {
	methods := json.RawMessage(`[{"id":"search-basic","capability":"web-research","scope":"shared","status":"recommended"},{"id":"search-alt","capability":"web-research","scope":"shared","status":"experimental"},{"id":"fdesign","capability":"design","scope":"shared","status":"recommended"},{"id":"design-alt","capability":"design","scope":"shared","status":"experimental"}]`)
	for purpose, want := range map[string]string{"web-research": "search-alt", "design": "design-alt"} {
		c := rawObject{"methods": methods, "sharedDefault": jsonBytes("search-basic"), "recommendedMethod": jsonBytes("search-alt"), "recommendationSource": jsonBytes("project-selected"), "selectedByCapability": json.RawMessage(`{"web-research":"search-alt","design":"design-alt"}`)}
		if err := scopeCatalogue(c, purpose); err != nil {
			t.Fatal(err)
		}
		if got, _ := jsonString(c["recommendedMethod"]); got != want {
			t.Errorf("%s got %s want %s", purpose, got, want)
		}
	}
}

func TestCapabilityRecommendationsPersistIndependently(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "fleet", nil)
	h := e.ownerHeaders()
	const insert = `INSERT INTO project_recommendation (id,project_id,method_id,actor) VALUES ($1,$2,$3,$4)`
	// A newer scoped selection supersedes a legacy row, even if it no longer resolves.
	lifecycleSQL(t, e, insert, "recommendation:fleet", "fleet", "search-basic", "owner")
	// Simulate a method that moved to another capability after selection.
	lifecycleSQL(t, e, `INSERT INTO project_recommendation_by_capability (id,project_id,capability,method_id,actor) VALUES ($1,$2,$3,$4,$5)`,
		"recommendation:fleet:web-research", "fleet", "web-research", "coding-task-reviewed", "owner")
	var set map[string]any
	e.opInto(t, "recommendation_set_scoped", doc{"projectId": "fleet", "methodId": "fdesign", "capability": "design"}, h, &set)
	e.opInto(t, "recommendation_set_scoped", doc{"projectId": "fleet", "methodId": "coding-task-reviewed", "capability": "coding"}, h, &set)
	for _, tc := range []struct{ capability, method, source string }{
		{"", "search-basic", "shared"},
		{"web-research", "search-basic", "shared"},
		{"design", "fdesign", "project-selected"},
		{"coding", "coding-task-reviewed", "project-selected"},
	} {
		var got struct {
			RecommendedMethod    string `json:"recommendedMethod"`
			RecommendationSource string `json:"recommendationSource"`
			Methods              []struct {
				ID, Capability string
				RecommendedFor []string `json:"recommendedFor"`
			}
		}
		body := doc{"projectId": "fleet"}
		if tc.capability != "" {
			body["capability"] = tc.capability
		}
		e.opInto(t, "catalogue", body, h, &got)
		if got.RecommendedMethod != tc.method || got.RecommendationSource != tc.source {
			t.Fatalf("%q got %q (%s), want %q (%s)", tc.capability, got.RecommendedMethod, got.RecommendationSource, tc.method, tc.source)
		}
		winners := map[string]string{"web-research": "search-basic", "design": "fdesign", "coding": "coding-task-reviewed"}
		for _, m := range got.Methods {
			if listed := slices.Contains(m.RecommendedFor, "fleet"); listed != (m.ID == winners[m.Capability]) {
				t.Errorf("%q recommendedFor %s includes fleet: %v", tc.capability, m.ID, listed)
			}
		}
	}
	for _, capability := range []string{"design", "web-research"} {
		var outside struct {
			Methods []struct {
				ID string
			} `json:"methods"`
		}
		e.opInto(t, "catalogue", doc{"projectId": "hello-world", "capability": capability}, h, &outside)
		if slices.ContainsFunc(outside.Methods, func(m struct{ ID string }) bool { return m.ID == "fdesign" }) {
			t.Fatal("Fleet-only method visible in another project")
		}
	}
	code, _ := e.callJSON(t, "POST", "/api/ops/pipeline_run", doc{"projectId": "fleet", "requestId": "wrong-capability", "query": "design", "capability": "design", "methodId": "search-basic", "wait": false}, h)
	if code != 400 {
		t.Fatalf("cross-capability method accepted: %d", code)
	}
	code, _ = e.callJSON(t, "POST", "/api/ops/pipeline_run", doc{"projectId": "fleet", "requestId": "native-design-rejected", "query": "design", "capability": "design", "wait": false}, h)
	if code != 400 {
		t.Fatalf("task-bound method accepted by pipeline_run: %d", code)
	}
	body := doc{"projectId": "fleet", "requestId": "capability-replay", "query": "search", "capability": "web-research", "wait": false}
	var run struct {
		SelectedMethod string `json:"selectedMethod"`
	}
	e.opInto(t, "pipeline_run", body, h, &run)
	if run.SelectedMethod != "search-basic" {
		t.Fatalf("pipeline selected %q", run.SelectedMethod)
	}
	body["capability"] = "design"
	code, reply := e.callJSON(t, "POST", "/api/ops/pipeline_run", body, h)
	if code != 409 || reply["message"] != "Request identity conflict" {
		t.Fatalf("capability replay gave HTTP %d %v", code, reply)
	}

}

// A selection for the base capability never masks the project's configured method of another capability.
func TestScopeCatalogueKeepsConfiguredMethodBesideBaseSelection(t *testing.T) {
	methods := json.RawMessage(`[{"id":"coding-task","capability":"coding","scope":"shared","status":"recommended"},{"id":"coding-task-reviewed","capability":"coding","scope":"shared","status":"experimental"},{"id":"search-basic","capability":"web-research","scope":"shared","status":"recommended"}]`)
	c := rawObject{"methods": methods, "sharedDefault": jsonBytes("search-basic"), "recommendedMethod": jsonBytes("search-basic"), "recommendationSource": jsonBytes("project-selected"),
		"configuredMethod": jsonBytes("coding-task-reviewed"), "selectedByCapability": json.RawMessage(`{"web-research":"search-basic"}`)}
	if err := scopeCatalogue(c, "coding"); err != nil {
		t.Fatal(err)
	}
	if got, _ := jsonString(c["recommendedMethod"]); got != "coding-task-reviewed" {
		t.Fatalf("got %q", got)
	}
}

func TestFdesignSkillStaysInFleetSessions(t *testing.T) {
	t.Setenv("FLEET_PROJECT_CONFIG_DIRECTORY", "../../config")
	raw, err := os.ReadFile("../../config/agents/codex-designer.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"fleet", "hello-world", ""} {
		s := &agentSession{ProjectID: project, AgentConfig: raw, ModelBinding: &modelClassBinding{}}
		profile, ok, err := sessionRunProfile(nil, s, true)
		if err != nil || !ok {
			t.Fatalf("profile %q: %v", project, err)
		}
		var skills []pipelineSkill
		if err := json.Unmarshal(profile.Skills, &skills); err != nil {
			t.Fatal(err)
		}
		hasFdesign := slices.ContainsFunc(skills, func(s pipelineSkill) bool { return s.ID == "fdesign" })
		if hasFdesign != (project == "fleet") || !slices.ContainsFunc(skills, func(s pipelineSkill) bool { return s.ID == "design-first-ui" }) {
			t.Fatalf("wrong skills for project %q, fdesign present: %v", project, hasFdesign)
		}
	}
}

func TestCatalogueRecommendationTracksTheResolvedEntry(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "fleet", nil)
	h := e.ownerHeaders()
	var head contract.DefinitionGetReply
	e.opInto(t, "definition_get", doc{"kind": "catalogue", "id": "catalogue"}, h, &head)
	var edited struct {
		Capability    string `json:"capability"`
		SharedDefault string `json:"sharedDefault"`
		Methods       []doc  `json:"methods"`
	}
	if err := json.Unmarshal([]byte(head.Text), &edited); err != nil {
		t.Fatal(err)
	}
	for _, m := range []doc{
		{"id": "shared-duplicate", "name": "Shared winner", "capability": "fixture-coding", "scope": "shared", "pipeline": "search-basic.json", "status": "recommended"},
		{"id": "shared-duplicate", "name": "Other capability", "capability": "fixture-design", "scope": "shared", "pipeline": "coding-task.json", "status": "experimental"},
		{"id": "project-duplicate", "name": "Fleet winner", "capability": "fixture-project", "scope": "fleet", "pipeline": "search-basic.json", "status": "recommended"},
		{"id": "project-duplicate", "name": "Other project", "capability": "fixture-project", "scope": "hello-world", "pipeline": "coding-task.json", "status": "experimental"},
		{"id": "duplicate-row", "name": "Local winner", "capability": "fixture-local", "scope": "fleet", "pipeline": "search-basic.json", "status": "recommended"},
		{"id": "duplicate-row", "name": "Local alternative", "capability": "fixture-local", "scope": "fleet", "pipeline": "coding-task.json", "status": "experimental"},
		{"id": "missing", "name": "No capability", "scope": "fleet", "pipeline": "search-basic.json"},
		{"id": "empty", "name": "Empty capability", "capability": "", "scope": "fleet", "pipeline": "search-basic.json"},
		{"id": "space", "name": "Blank capability", "capability": " ", "scope": "fleet", "pipeline": "search-basic.json", "status": "recommended"},
	} {
		edited.Methods = append(edited.Methods, m)
	}
	e.opInto(t, "definition_save", doc{"kind": "catalogue", "id": "catalogue", "baseRevision": head.Revision,
		"content": doc{"catalogue": edited}, "message": "Duplicate method fixtures"}, h, &doc{})
	for _, tc := range []struct {
		project, capability, name string
		want                      bool
	}{
		{"fleet", "fixture-coding", "Shared winner", true},
		{"fleet", "fixture-design", "Other capability", false},
		{"fleet", "fixture-project", "Fleet winner", true},
		{"hello-world", "fixture-project", "Other project", false},
		{"fleet", "fixture-local", "Local winner", true},
		{"fleet", "fixture-local", "Local alternative", false},
		{"fleet", "", "Blank capability", false},
	} {
		body := doc{"projectId": tc.project}
		if tc.capability != "" {
			body["capability"] = tc.capability
		}
		var got struct {
			Methods []struct {
				Name           string
				RecommendedFor []string `json:"recommendedFor"`
			}
		}
		e.opInto(t, "catalogue", body, h, &got)
		found := false
		for _, m := range got.Methods {
			if m.Name == tc.name {
				found = true
				if listed := slices.Contains(m.RecommendedFor, "fleet") || slices.Contains(m.RecommendedFor, tc.project); listed != tc.want {
					t.Errorf("%s: recommendedFor = %v, want inclusion %v", tc.name, m.RecommendedFor, tc.want)
				}
			}
		}
		if !found {
			t.Errorf("%s missing from catalogue", tc.name)
		}
	}
	// Promote already identified the fixture-coding entry by runnable identity.
	// Another capability may use its ID without making that entry ambiguous.
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := recommendPromoted(q, "fleet", labMethod{ID: "shared-duplicate", Capability: "fixture-coding"})
		return err
	})
	if err != nil {
		t.Fatalf("promoted method with cross-capability ID: %v", err)
	}
	var selected struct{ RecommendedMethod string }
	e.opInto(t, "catalogue", doc{"projectId": "fleet", "capability": "fixture-coding"}, h, &selected)
	if selected.RecommendedMethod != "shared-duplicate" {
		t.Fatalf("selected %q", selected.RecommendedMethod)
	}
	var history contract.RecommendationChangesReply
	e.opInto(t, "recommendation_changes", doc{}, h, &history)
	found := false
	for _, recalled := range history.Changes {
		if recalled.ProjectId == "fleet" && recalled.MethodId == "shared-duplicate" {
			found = true
			if name := deref(recalled.MethodName); name != "Shared winner" {
				t.Errorf("scoped history displayed %q, want Shared winner", name)
			}
		}
	}
	if !found {
		t.Fatal("scoped selection missing from recommendation history")
	}
	for _, method := range []string{"shared-duplicate", "duplicate-row"} {
		code, reply := e.callJSON(t, "POST", "/api/ops/recommendation_set", doc{"projectId": "fleet", "methodId": method}, h)
		if code != 400 {
			t.Errorf("recommendation_set %s = HTTP %d %v", method, code, reply)
		}
	}
	code, reply := e.callJSON(t, "POST", "/api/ops/recommendation_set_scoped",
		doc{"projectId": "fleet", "methodId": "duplicate-row", "capability": "fixture-local"}, h)
	if code != 400 {
		t.Errorf("ambiguous scoped recommendation = HTTP %d %v, want 400", code, reply)
	}
	var run contract.PipelineRunReply
	body := doc{"projectId": "fleet", "requestId": "duplicate-implicit", "query": "test", "capability": "fixture-local", "wait": false}
	e.opInto(t, "pipeline_run", body, h, &run)
	if deref(run.PipelineId) != "search-basic" {
		t.Fatalf("implicit run chose pipeline %q", deref(run.PipelineId))
	}
	body["requestId"], body["methodId"] = "duplicate-explicit", "duplicate-row"
	if code, reply := e.callJSON(t, "POST", "/api/ops/pipeline_run", body, h); code != 400 {
		t.Errorf("ambiguous explicit run = HTTP %d %v", code, reply)
	}
	body["requestId"], body["methodId"], body["capability"] = "duplicate-explicit-scoped", "shared-duplicate", "fixture-coding"
	e.opInto(t, "pipeline_run", body, h, &run)
	if deref(run.PipelineId) != "search-basic" {
		t.Fatalf("scoped explicit run chose pipeline %q", deref(run.PipelineId))
	}
}

func TestPromoteDeclaresRecommendationCapability(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "hello-world"
	for _, tc := range []struct{ pipeline, capability string }{
		{"coding-task", "coding"},
	} {
		var promoted contract.LabPromoteReply
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			exp := &labExperiment{ProjectID: project, PipelineID: tc.pipeline,
				Variants: []labVariant{{Label: "fixture-choice", ConfigRef: tc.pipeline, Overrides: doc{}}}}
			var err error
			promoted, err = promoteVariant(q, exp, "fixture-choice", newID())
			return err
		})
		if err != nil {
			t.Fatalf("promote %s: %v", tc.pipeline, err)
		}
		var got struct {
			RecommendedMethod, RecommendationSource string
		}
		e.opInto(t, "catalogue", doc{"projectId": project, "capability": tc.capability}, e.ownerHeaders(), &got)
		if got.RecommendedMethod != deref(promoted.Method.Id) || got.RecommendationSource != "project-selected" {
			t.Fatalf("promotion of %s selected %+v in %s", tc.pipeline, got, tc.capability)
		}
	}
}

// Blank base capabilities must never select blank-capability entries.
func TestResolveCatalogueBlankCapability(t *testing.T) {
	c := rawObject{"methods": json.RawMessage(`[{"id":"wrong","capability":" ","scope":"shared","status":"recommended"}]`)}
	r, err := resolveCatalogue(c, " ")
	if err != nil || r.method != "" || len(r.methods) != 0 {
		t.Fatalf("blank capability resolved %+v, %v", r, err)
	}
}

// An uncatalogued pipeline cannot silently become the web-research recommendation.
func TestPromoteUnknownPipelineDoesNotReplaceSearch(t *testing.T) {
	e := openTestCoordinator(t, false)
	var before, after struct{ RecommendedMethod string }
	h := e.ownerHeaders()
	e.opInto(t, "catalogue", doc{"projectId": "hello-world"}, h, &before)
	if before.RecommendedMethod != "search-basic" {
		t.Fatalf("unexpected search baseline %q", before.RecommendedMethod)
	}
	exp := &labExperiment{ProjectID: "hello-world", PipelineID: "fixture-uncatalogued", Variants: []labVariant{{Label: "fixture-choice", ConfigRef: "fixture-uncatalogued", Overrides: doc{}}}}
	source := newID()
	var first string
	for range 2 {
		var promoted contract.LabPromoteReply
		err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			var err error
			promoted, err = promoteVariant(q, exp, "fixture-choice", source)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if id := deref(promoted.Method.Id); first == "" {
			first = id
		} else if id != first {
			t.Errorf("repeat Promote created %q, want original %q", id, first)
		}
	}
	e.opInto(t, "catalogue", doc{"projectId": "hello-world"}, h, &after)
	if before.RecommendedMethod != after.RecommendedMethod {
		t.Fatalf("search changed from %q to %q", before.RecommendedMethod, after.RecommendedMethod)
	}
}

func TestPromoteReusesOnlyTheChosenCapability(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const project, pipeline, identity = "hello-world", "search-basic", "fixture-promote-capability"
	var head contract.DefinitionGetReply
	e.opInto(t, "definition_get", doc{"kind": "catalogue", "id": "catalogue"}, h, &head)
	var content doc
	if err := json.Unmarshal([]byte(head.Text), &content); err != nil {
		t.Fatal(err)
	}
	methods, ok := content["methods"].([]any)
	if !ok {
		t.Fatal("catalogue methods missing")
	}
	for _, entry := range []struct{ capability, id string }{
		{"fixture-alpha", "fixture-promotion-alpha"},
		{"fixture-beta", "fixture-promotion-beta"},
		{"", "fixture-promotion-legacy"},
	} {
		methods = append(methods, doc{"id": entry.id, "name": entry.id, "capability": entry.capability,
			"scope": project, "pipeline": pipeline + ".json", "configRef": identity})
	}
	content["methods"] = methods
	e.opInto(t, "definition_save", doc{"kind": "catalogue", "id": "catalogue", "baseRevision": head.Revision,
		"content": doc{"catalogue": content}, "message": "Equivalent methods in distinct capabilities"}, h, &doc{})

	for _, tc := range []struct{ capability, wantID string }{
		{"fixture-alpha", "fixture-promotion-alpha"},
		{"fixture-beta", "fixture-promotion-beta"},
		{"", "fixture-promotion-legacy"},
		{"fixture-new", pipeline + "-fixture-choice"},
	} {
		t.Run(tc.capability, func(t *testing.T) {
			exp := &labExperiment{ProjectID: project, PipelineID: pipeline, Variants: []labVariant{
				{Label: "fixture-choice", CatalogueConfigRef: identity, CatalogueCapability: &tc.capability, Overrides: doc{}},
			}}
			source := newID()
			for attempt := range 2 {
				var promoted contract.LabPromoteReply
				err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					var err error
					promoted, err = promoteVariant(q, exp, "fixture-choice", source)
					return err
				})
				if err != nil {
					t.Fatal(err)
				}
				if got := deref(promoted.Method.Id); got != tc.wantID {
					t.Fatalf("attempt %d: method = %q, want %q", attempt, got, tc.wantID)
				}
				if attempt == 1 && promoted.Catalogue != nil {
					t.Fatal("repeat created a catalogue revision")
				}
			}
			if tc.capability == "" {
				return
			}
			var got contract.CatalogueReply
			e.opInto(t, "catalogue", doc{"projectId": project, "capability": tc.capability}, h, &got)
			if method, _ := jsonString(got.RecommendedMethod); method != tc.wantID {
				t.Fatalf("scoped recommendation = %q, want %q", method, tc.wantID)
			}
		})
	}
	var got contract.CatalogueReply
	e.opInto(t, "catalogue", doc{"projectId": project}, h, &got)
	if method, _ := jsonString(got.RecommendedMethod); method != "search-basic" {
		t.Fatalf("unscoped recommendation changed to %q", method)
	}
}

// An upgrade keeps a legacy selection on its declared capability and unscoped runs.
func TestLegacyRecommendationUpgrade(t *testing.T) {
	e := openTestCoordinator(t, false)
	roleProject(t, e, "fleet", nil)
	h := e.ownerHeaders()
	var head contract.DefinitionGetReply
	e.opInto(t, "definition_get", doc{"kind": "catalogue", "id": "catalogue"}, h, &head)
	var edited struct {
		Capability    string `json:"capability"`
		SharedDefault string `json:"sharedDefault"`
		Methods       []doc  `json:"methods"`
	}
	if err := json.Unmarshal([]byte(head.Text), &edited); err != nil {
		t.Fatal(err)
	}
	edited.Methods = append(edited.Methods, doc{"id": "legacy-search", "name": "Legacy search", "capability": "web-research", "scope": "shared", "pipeline": "search-basic.json", "status": "experimental"})
	e.opInto(t, "definition_save", doc{"kind": "catalogue", "id": "catalogue", "baseRevision": head.Revision, "content": doc{"catalogue": edited}, "message": "Legacy recommendation fixture"}, h, &doc{})
	lifecycleSQL(t, e, `INSERT INTO project_recommendation (id,project_id,method_id,actor) VALUES ($1,$2,$3,$4)`, "recommendation:fleet", "fleet", "legacy-search", "owner")
	var got struct{ RecommendedMethod, RecommendationSource string }
	e.opInto(t, "catalogue", doc{"projectId": "fleet"}, h, &got)
	if got.RecommendedMethod != "legacy-search" || got.RecommendationSource != "project-selected" {
		t.Fatalf("legacy selection: %+v", got)
	}
	var run struct{ SelectedMethod string }
	e.opInto(t, "pipeline_run", doc{"projectId": "fleet", "requestId": "legacy-upgrade", "query": "test", "wait": false}, h, &run)
	if run.SelectedMethod != "legacy-search" {
		t.Fatalf("legacy run chose %q", run.SelectedMethod)
	}
	err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		exp := &labExperiment{ProjectID: "fleet", PipelineID: "fixture-uncatalogued", Variants: []labVariant{{Label: "fixture", ConfigRef: "fixture-uncatalogued", Overrides: doc{}}}}
		_, err := promoteVariant(q, exp, "fixture", newID())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "catalogue", doc{"projectId": "fleet"}, h, &got)
	if got.RecommendedMethod != "legacy-search" {
		t.Fatalf("uncatalogued promotion replaced legacy selection: %+v", got)
	}
	var set map[string]any
	e.opInto(t, "recommendation_set", doc{"projectId": "fleet", "methodId": "search-basic"}, h, &set)
	e.opInto(t, "catalogue", doc{"projectId": "fleet"}, h, &got)
	if got.RecommendedMethod != "search-basic" || got.RecommendationSource != "project-selected" {
		t.Fatalf("new selection: %+v", got)
	}
}
