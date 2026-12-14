package main

import (
	"encoding/json"
	"slices"
	"testing"

	"fleet/contract"
	"fleet/obs"
)

// T-FLT-1047: list_membership answers what task_page and sessions_list hold for the same ids (rows, counts, groups),
// and splits its time into row and summary spans that carry no ids, filters or values.
func TestListMembershipMatchesPagesAndMarksPhases(t *testing.T) {
	var spans []*obs.Span
	obs.SetSink(func(s *obs.Span) { spans = append(spans, s) })
	t.Cleanup(func() { obs.SetSink(nil) })

	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	for range 3 {
		var task contract.TaskDetail
		e.opInto(t, "task_create", doc{"title": "Membership fixture", "held": true}, h, &task)
	}
	filter := doc{"projectId": []any{nil}, "state": []string{"held"}}
	var page contract.TaskPageReply
	e.opInto(t, "task_page", doc{"filter": filter, "group": "state", "sort": "created"}, h, &page)
	if len(page.Tasks) != 3 {
		t.Fatalf("fixture page: %+v", page)
	}
	ids := []string{page.Tasks[2].Id, page.Tasks[0].Id}
	var sess contract.SessionsListReply
	e.opInto(t, "sessions_list", doc{"group": "none"}, h, &sess)

	spans = nil
	var got contract.ListMembershipReply
	e.opInto(t, "list_membership", doc{"ids": ids, "lists": []doc{
		{"name": "tasks", "filter": filter, "group": "state", "sort": "created"},
		{"name": "sessions", "group": "none"},
	}}, h, &got)
	if len(got.Lists) != 2 || got.Lists[0].Name != "tasks" || got.Lists[1].Name != "sessions" {
		t.Fatalf("lists: %+v", got.Lists)
	}
	tasks := got.Lists[0]
	if len(tasks.Rows) != 2 {
		t.Fatalf("task rows: %d, want 2", len(tasks.Rows))
	}
	for i, r := range tasks.Rows {
		var row contract.TaskRow
		if err := json.Unmarshal(r, &row); err != nil {
			t.Fatal(err)
		}
		want := page.Tasks[[]int{0, 2}[i]] // the page's order: created ascending
		if row.Id != want.Id || string(jsonBytes(row.SortKey)) != string(jsonBytes(want.SortKey)) {
			t.Errorf("row %d: %s %s, want %s %s", i, row.Id, jsonBytes(row.SortKey), want.Id, jsonBytes(want.SortKey))
		}
	}
	if string(jsonBytes(tasks.Counts)) != string(jsonBytes(page.Counts)) || string(jsonBytes(tasks.Groups)) != string(jsonBytes(page.Groups)) {
		t.Errorf("task counts/groups differ from task_page: %s %s vs %s %s", jsonBytes(tasks.Counts), jsonBytes(tasks.Groups), jsonBytes(page.Counts), jsonBytes(page.Groups))
	}
	if string(jsonBytes(got.Lists[1].Counts)) != string(jsonBytes(sess.Counts)) {
		t.Errorf("session counts differ from sessions_list: %s vs %s", jsonBytes(got.Lists[1].Counts), jsonBytes(sess.Counts))
	}

	var names []string
	for _, s := range spans {
		if len(s.Name) > 16 && s.Name[:16] == "list_membership." {
			names = append(names, s.Name+"/"+s.Attrs["fleet.list"])
			for k, v := range s.Attrs {
				if slices.Contains(ids, v) || k == "fleet.task_id" {
					t.Errorf("span %s carries %s=%s", s.Name, k, v)
				}
			}
		}
	}
	if want := []string{"list_membership.rows/tasks", "list_membership.summary/tasks", "list_membership.rows/sessions", "list_membership.summary/sessions"}; !slices.Equal(names, want) {
		t.Errorf("phase spans %v, want %v", names, want)
	}
}
