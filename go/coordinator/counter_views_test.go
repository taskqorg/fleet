package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"fleet/contract"
)

// TestCountersCountTheirView is the invariant of design-system/README.md#counts-are-views for Tasks: every counter of a
// named Tasks view (the navigation counter, the project catalogue and the project lines) equals the row count of the
// task_page that view opens (with the person's pins, as the Tasks page reads it), on a fixture with every state, two
// projects, a focus and pins outside every view.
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
		{"hello-world", "queued", "", 1}, {"hello-world", "in_progress", "", 2}, {"hello-world", "waiting", "", 2}, {"hello-world", "paused", "held", 3}, {"hello-world", "failed", "", 3}, {"hello-world", "completed", "", 1},
	} {
		for range s.count {
			n++
			lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state,pause_reason) VALUES ($1,$2,$3,'fixture',$4::task_state,nullif($5,''))`,
				"cv-"+itoa(n), "T-CV-"+itoa(n), s.project, s.state, s.reason)
		}
	}

	rows := func(states []string, projects ...string) int64 {
		t.Helper()
		filter := doc{"state": states, "pins": true}
		if len(projects) > 0 {
			filter["projectId"] = projects
		}
		var page contract.TaskPageReply
		e.opInto(t, "task_page", doc{"filter": filter, "limit": 100}, owner, &page)
		// Every state's counter is the row count of that state in this filter: states outside it count 0 (none inflated), and no
		// two states can swap.
		var sum int64
		for _, s := range contract.Vocabulary.Lists["tasks"].States {
			// The rows of state s on the page itself: a pinned row of a state outside the filter counts under its state.
			var want int64
			for _, r := range page.Tasks {
				if taskListState(r) == s {
					want++
				}
			}
			if page.Counts[s] != want {
				t.Fatalf("task_page %v %v: chip %s counts %d, its rows are %d", states, projects, s, page.Counts[s], want)
			}
			sum += page.Counts[s]
		}
		if sum != int64(len(page.Tasks)) {
			t.Fatalf("task_page %v %v: counts add up to %d, the list holds %d rows", states, projects, sum, len(page.Tasks))
		}
		return int64(len(page.Tasks))
	}

	// Pins join the list (OR-12) and its counts: pin a completed task of each project, outside every view but the
	// unfiltered one, and check that they are rows of every view (inside its project scope) and of every count.
	pins := []string{"cv-11", "cv-" + itoa(n)} // desiign completed, hello-world completed
	var pinned contract.PersonSettings
	e.opInto(t, "person_settings_set", doc{"rowPins": doc{"tasks": pins}}, owner, &pinned)
	var running contract.TaskPageReply
	e.opInto(t, "task_page", doc{"filter": doc{"view": "Running", "pins": true, "projectId": []string{"desiign"}}, "limit": 100}, owner, &running)
	if !slices.ContainsFunc(running.Tasks, func(r contract.TaskRow) bool { return r.Id == "cv-11" }) || running.Counts["completed"] != 1 ||
		slices.ContainsFunc(running.Tasks, func(r contract.TaskRow) bool { return r.Id == "cv-"+itoa(n) }) {
		t.Fatalf("Running in desiign with pins: completed count %d, rows %d; want the desiign pin alone", running.Counts["completed"], len(running.Tasks))
	}

	// The unfiltered view too: completed and cancelled are checked per state like the rest, in all and per project.
	every := contract.Vocabulary.Lists["tasks"].States
	rows(every)
	rows(every, "desiign")
	rows(every, "hello-world")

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
		if want := rows(projectsRunningTasks(), deref(c.ProjectId)); c.InFlight != want {
			t.Fatalf("project %s counts %d in flight, its Running rows are %d", deref(c.ProjectId), c.InFlight, want)
		}
	}
	for _, l := range projects.Lines {
		lines += l.InFlight
		if deref(l.ProjectId) != "desiign" {
			t.Fatalf("a focused line for project %q, the focus is desiign", deref(l.ProjectId))
		}
		if want := rows(projectsRunningTasks(), deref(l.ProjectId)); l.InFlight != want {
			t.Fatalf("line %s counts %d in flight, its Running rows are %d", deref(l.ProjectId), l.InFlight, want)
		}
	}
	if running := projectsRunningTasks(); catalogue != rows(running) || lines != rows(running, "desiign") {
		t.Fatalf("projects_view counts %d (catalogue) and %d (focus), the Running view holds %d and %d", catalogue, lines, rows(running), rows(running, "desiign"))
	}
	if !slices.Contains(projectsRunningTasks(), "held") {
		t.Fatal("the Running view lost held")
	}
}

// A state: term of the search filters the list and its counts alike.
func TestCountersKeepSearchState(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state,pause_reason) VALUES
		('ss-1','T-SS-1','desiign','one','paused','held'),('ss-2','T-SS-2','desiign','two','queued',NULL),('ss-3','T-SS-3','desiign','three','completed',NULL)`)
	var page contract.TaskPageReply
	e.opInto(t, "task_page", doc{"filter": doc{"search": "state:held"}, "limit": 100}, owner, &page)
	if len(page.Tasks) != 1 || page.Counts["held"] != 1 || page.Counts["queued"] != 0 {
		t.Fatalf("search state:held: %d rows, total %d, counts %v", len(page.Tasks), page.Total, page.Counts)
	}
	e.opInto(t, "task_page", doc{"filter": doc{"view": "Running", "search": "state:failed"}, "limit": 100}, owner, &page)
	if len(page.Tasks) != 0 || total(page.Counts) != 0 {
		t.Fatalf("Running + state:failed: %d rows, counts %v", len(page.Tasks), page.Counts)
	}
	// total is what the list holds: the counts add up to it.
	e.opInto(t, "task_page", doc{"filter": doc{"view": "Running"}, "limit": 100}, owner, &page)
	if page.Total != 2 || len(page.Tasks) != 2 || total(page.Counts) != page.Total {
		t.Fatalf("Running: %d rows of total %d, counts %v", len(page.Tasks), page.Total, page.Counts)
	}
	// An explicit state filter limits the counts to its states as well.
	e.opInto(t, "task_page", doc{"filter": doc{"view": "Running", "search": "state:queued"}, "limit": 100}, owner, &page)
	if len(page.Tasks) != 1 || page.Counts["queued"] != 1 || page.Counts["held"] != 0 || page.Counts["failed"] != 0 {
		t.Fatalf("Running + state:queued: %d rows, counts %v", len(page.Tasks), page.Counts)
	}
}

// task_page resolves a named Tasks view itself: the same rows as the expanded states, and a bad name or both is a 400.
func TestTaskPageResolvesNamedView(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state,pause_reason) VALUES
		('nv-1','T-NV-1','desiign','one','paused','held'),('nv-2','T-NV-2','desiign','two','queued',NULL),('nv-3','T-NV-3','desiign','three','failed',NULL)`)
	for _, v := range navSystemViews["tasks"] {
		var named, spelled contract.TaskPageReply
		e.opInto(t, "task_page", doc{"filter": doc{"view": v.name}}, owner, &named)
		e.opInto(t, "task_page", doc{"filter": doc{"state": v.states}}, owner, &spelled)
		if len(named.Tasks) != len(spelled.Tasks) || named.Counts["held"] != spelled.Counts["held"] {
			t.Fatalf("view %s: %d rows by name, %d by states", v.name, len(named.Tasks), len(spelled.Tasks))
		}
	}
	for _, f := range []doc{{"view": "Nope"}, {"view": "Running", "state": []string{"failed"}}} {
		if code, _ := e.callJSON(t, "POST", "/api/ops/task_page", doc{"filter": f}, owner); code != 400 {
			t.Fatalf("filter %v: status %d, want 400", f, code)
		}
	}
}

// taskListState: a row's list state (held is a paused task with the held reason).
func taskListState(r contract.TaskRow) string {
	if r.State == "paused" && deref(r.PauseReason) == "held" {
		return "held"
	}
	return r.State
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

// A saved view's triage term counts in the navigation as it filters its list: the counter is the rows the view opens.
func TestNavCounterKeepsSavedViewTriage(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state) VALUES
		('tr-1','T-TR-1','desiign','one','failed'),('tr-2','T-TR-2','desiign','two','failed'),('tr-3','T-TR-3','desiign','three','failed')`)
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,state,text,project_id,task_id,data)
		VALUES ('tr-q1','operator_decision','open','Triage?','desiign','tr-1','{"taskFailureTriage":true}'::jsonb)`)
	view := doc{"view": "tasks", "state": []string{"failed"}, "triage": "unacknowledged"}
	var settings contract.PersonSettings
	e.opInto(t, "person_settings_set", doc{"views": []doc{{"list": "tasks", "name": "Untriaged", "view": view}}}, owner, &settings)
	e.opInto(t, "person_settings_set", doc{"navCounters": doc{"tasks": "Untriaged"}}, owner, &settings)
	var nav contract.NavCountsReply
	e.opInto(t, "nav_counts", doc{}, owner, &nav)
	var page contract.TaskPageReply
	e.opInto(t, "task_page", doc{"filter": doc{"state": []string{"failed"}, "untriaged": true}, "limit": 100}, owner, &page)
	got := nav.Sections["tasks"]
	if got.View != "Untriaged" || len(page.Tasks) != 1 || got.InFocus+got.Outside != int64(len(page.Tasks)) {
		t.Fatalf("saved view Untriaged: counter %q %d+%d, its list holds %d rows", got.View, got.InFocus, got.Outside, len(page.Tasks))
	}
}

// The MCP tasks_list reads the same named views and state sets as the Tasks page: view and states give the rows of
// task_page for those states, and the inputs task_page refuses (an unknown view, a view with a state) are refused alike.
func TestHubTasksListViewAndStates(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state,pause_reason) VALUES
		('hv-1','T-HV-1','desiign','one','paused','held'),('hv-2','T-HV-2','desiign','two','queued',NULL),
		('hv-3','T-HV-3','desiign','three','failed',NULL),('hv-4','T-HV-4','desiign','four','completed',NULL),
		('hv-5','T-HV-5','hello-world','five','queued',NULL)`)
	person, err := e.app.resolveAccess(e.ctx, testOwnerEmail)
	if err != nil {
		t.Fatal(err)
	}
	hub := func(args doc) (contract.TaskPageReply, error) {
		t.Helper()
		var page contract.TaskPageReply
		out, err := e.app.dispatchHubTool(e.ctx, httptest.NewRequest(http.MethodPost, "/mcp", nil), &hubAuthContext{person: person}, "tasks_list", jsonBytes(args))
		if err == nil {
			if err := json.Unmarshal(jsonBytes(out.result), &page); err != nil {
				t.Fatal(err)
			}
		}
		return page, err
	}
	ids := func(p contract.TaskPageReply) []string {
		out := []string{}
		for _, r := range p.Tasks {
			out = append(out, r.Id)
		}
		slices.Sort(out)
		return out
	}
	for _, v := range navSystemViews["tasks"] {
		var want contract.TaskPageReply
		e.opInto(t, "task_page", doc{"filter": doc{"state": v.states, "projectId": []string{"desiign"}}, "limit": 100}, owner, &want)
		got, err := hub(doc{"projectId": "desiign", "view": v.name})
		if err != nil {
			t.Fatalf("view %s: %v", v.name, err)
		}
		if !slices.Equal(ids(got), ids(want)) {
			t.Fatalf("tasks_list view %s: rows %v, the Tasks view holds %v", v.name, ids(got), ids(want))
		}
	}
	got, err := hub(doc{"projectId": "desiign", "states": []string{"held", "failed"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(got), []string{"hv-1", "hv-3"}) {
		t.Fatalf("tasks_list states held,failed: rows %v", ids(got))
	}
	// The same input answers the same on both reads: task_page's 400 is tasks_list's 400.
	for _, args := range []doc{
		{"projectId": "desiign", "view": "Nope"},
		{"projectId": "desiign", "view": "Running", "state": "completed"},
		{"projectId": "desiign", "view": "Running", "states": []string{"failed"}},
		{"projectId": "desiign", "state": "failed", "states": []string{"held"}},
	} {
		_, err := hub(args)
		var refused *HTTPError
		if !errors.As(err, &refused) || refused.Code != 400 {
			t.Fatalf("tasks_list %v: %v, want a 400", args, err)
		}
		f := doc{"projectId": []string{"desiign"}}
		if v, ok := args["view"]; ok {
			f["view"] = v
		}
		if st, ok := args["state"]; ok {
			f["state"] = []string{st.(string)}
		}
		if st, ok := args["states"]; ok && args["state"] == nil {
			f["state"] = st
		}
		if args["state"] != nil && args["states"] != nil {
			continue // two spellings of the state filter exist only in tasks_list
		}
		if code, _ := e.callJSON(t, "POST", "/api/ops/task_page", doc{"filter": f}, owner); code != 400 {
			t.Fatalf("task_page %v: status %d, tasks_list refused it", f, code)
		}
	}
}
