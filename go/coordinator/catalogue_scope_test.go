package main

import (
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
