package main

import (
	"slices"
	"testing"

	"fleet/contract"
)

// TestCountersCountTheirView is the invariant of design-system/README.md#counts-are-views for Tasks: every counter of a
// named Tasks view (the navigation counter, the project catalogue and the project lines) equals the row count of the
// task_page that view opens, on a fixture with every state, two projects and a focus.
func TestCountersCountTheirView(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	n := 0
	for _, s := range []struct {
		project, state, reason string
		count                  int
	}{
		{"desiign", "queued", "", 2}, {"desiign", "in_progress", "", 3}, {"desiign", "waiting", "", 1}, {"desiign", "paused", "held", 2}, {"desiign", "paused", "", 1},
		{"desiign", "completed", "", 4}, {"desiign", "failed", "", 2}, {"desiign", "cancelled", "", 1},
		{"hello-world", "queued", "", 1}, {"hello-world", "in_progress", "", 2}, {"hello-world", "waiting", "", 2}, {"hello-world", "paused", "held", 1}, {"hello-world", "failed", "", 3}, {"hello-world", "completed", "", 1},
	} {
		for range s.count {
			n++
			lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state,pause_reason) VALUES ($1,$2,$3,'fixture',$4::task_state,nullif($5,''))`,
				"cv-"+itoa(n), "T-CV-"+itoa(n), s.project, s.state, s.reason)
		}
	}

	rows := func(states []string, projects ...string) int64 {
		t.Helper()
		filter := doc{"state": states}
		if len(projects) > 0 {
			filter["projectId"] = projects
		}
		var page contract.TaskPageReply
		e.opInto(t, "task_page", doc{"filter": filter, "limit": 100}, owner, &page)
		if int64(len(page.Tasks)) > page.Total {
			t.Fatalf("task_page returned %d rows for a total of %d", len(page.Tasks), page.Total)
		}
		return int64(len(page.Tasks))
	}

	for _, view := range navSystemViews["tasks"] {
		if !slices.Equal(view.states, tasksViewStates(t, view.name)) {
			t.Fatalf("view %s: states differ between the vocabulary and the counters", view.name)
		}
		for _, focus := range [][]string{{}, {"desiign"}} {
			var settings contract.PersonSettings
			e.opInto(t, "person_settings_set", doc{"focus": focus, "navCounters": doc{"tasks": view.name}}, owner, &settings)
			var nav contract.NavCountsReply
			e.opInto(t, "nav_counts", doc{}, owner, &nav)
			got := nav.Sections["tasks"]
			if got.View != view.name {
				t.Fatalf("counter shows view %q, want %q", got.View, view.name)
			}
			all := rows(view.states)
			in := all
			if len(focus) > 0 {
				in = rows(view.states, focus...)
			}
			if got.InFocus+got.Outside != all || got.InFocus != in {
				t.Fatalf("view %s, focus %v: counter %d in focus + %d outside, list holds %d (%d in focus)", view.name, focus, got.InFocus, got.Outside, all, in)
			}
		}
	}

	// The project catalogue and lines count the Running view per project.
	var projects contract.ProjectsViewReply
	e.opInto(t, "projects_view", doc{"projectIds": []string{"desiign"}}, owner, &projects)
	var catalogue, lines int64
	for _, c := range projects.Catalogue {
		catalogue += c.InFlight
	}
	for _, l := range projects.Lines {
		lines += l.InFlight
	}
	if running := projectsRunningTasks(); catalogue != rows(running) || lines != rows(running, "desiign") {
		t.Fatalf("projects_view counts %d (catalogue) and %d (focus), the Running view holds %d and %d", catalogue, lines, rows(running), rows(running, "desiign"))
	}
	if !slices.Contains(projectsRunningTasks(), "held") {
		t.Fatal("the Running view lost held")
	}
}

func tasksViewStates(t *testing.T, name string) []string {
	t.Helper()
	for _, v := range contract.Vocabulary.SystemViews["tasks"] {
		if v.Name == name {
			return v.State
		}
	}
	return nil
}
