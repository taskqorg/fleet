package main

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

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
