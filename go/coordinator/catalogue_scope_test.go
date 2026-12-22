package main

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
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

// Blank base capabilities must never select blank-capability entries.
func TestResolveCatalogueBlankCapability(t *testing.T) {
	c := rawObject{"methods": json.RawMessage(`[{"id":"wrong","capability":" ","scope":"shared","status":"recommended"}]`)}
	r, err := resolveCatalogue(c, " ")
	if err != nil || r.method != "" || len(r.methods) != 0 {
		t.Fatalf("blank capability resolved %+v, %v", r, err)
	}
}
