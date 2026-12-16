package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement: a task names the project repository its work is in (task_create, task_update repositoryId); omitted is
// the primary repository; an unknown id is refused with the valid ids; the task read shows the repository; the named
// repository is the start pin that placement, checkout, work branch and merge request follow.
// Risk: the worker searches the primary repository for work that lives in the second one.
func TestTaskRepository(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	const project = "invented-task-repo"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{
			"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": []doc{
				{"id": "kvs", "remote": "https://gitlab.example.com/invented/kvs.git", "forge": "gitlab", "host": "gitlab.example.com", "defaultBranch": "main"},
				{"id": "main", "remote": "https://gitlab.example.com/invented/app.git", "forge": "gitlab", "host": "gitlab.example.com", "defaultBranch": "main"},
			},
			"roles": doc{"worker": "coding-worker"}, "execution": doc{"forge": true}, "integration": doc{"mode": "pr"},
		},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented task repository fixture."}},
	}}, h, &doc{})

	startRepo := func(taskID string) (string, error) {
		var got string
		err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
			var err error
			got, err = taskStartRepo(q, taskID)
			return err
		})
		return got, err
	}

	// Default: no repository named; the read shows the primary one, marked as the default; no start pin.
	var def contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "default repo", "projectId": project}, h, &def)
	if r := def.Repository; r == nil || r.Id != "kvs" || !r.Defaulted || !r.Resolved || deref(r.Slug) != "invented/kvs" {
		t.Fatalf("default repository: %+v", r)
	}
	if got, err := startRepo(def.Id); err != nil || got != "" {
		t.Fatalf("default start repo %q %v", got, err)
	}

	// Named second repository.
	var named contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "named repo", "projectId": project, "repositoryId": "main"}, h, &named)
	if r := named.Repository; r == nil || r.Id != "main" || r.Defaulted || !r.Resolved || deref(r.Slug) != "invented/app" {
		t.Fatalf("named repository: %+v", r)
	}
	pin, err := startRepo(named.Id)
	if err != nil || pin != "gitlab:gitlab.example.com/invented/app" {
		t.Fatalf("named start repo %q %v", pin, err)
	}
	p := &contract.StartPayload{Project: map[string]json.RawMessage{"repos": jsonBytes([]doc{
		{"id": "kvs", "forge": "gitlab", "host": "gitlab.example.com", "remote": "https://gitlab.example.com/invented/kvs.git"},
		{"id": "main", "forge": "gitlab", "host": "gitlab.example.com", "remote": "https://gitlab.example.com/invented/app.git"},
	})}}
	if err := startFreshCheckoutAt(nil, "", p, "", pin); err != nil {
		t.Fatal(err)
	}
	var repos []struct{ ID string }
	_ = json.Unmarshal(p.Project["repos"], &repos)
	if len(repos) != 2 || repos[0].ID != "main" {
		t.Fatalf("start payload repos %+v, want main first", repos)
	}

	// Unknown id: refused with the valid ids, on create and on update; nothing changes.
	for _, c := range []struct {
		op string
		in doc
	}{
		{"task_create", doc{"title": "bad repo", "projectId": project, "repositoryId": "nope"}},
		{"task_update", doc{"taskId": named.Id, "repositoryId": "nope"}},
	} {
		code, body := e.callJSON(t, "POST", "/api/ops/"+c.op, c.in, h)
		text, _ := json.Marshal(body)
		if code != 400 || !strings.Contains(string(text), "kvs, main") {
			t.Fatalf("%s unknown repository: %d %s", c.op, code, text)
		}
	}
	var after contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": named.Id}, h, &after)
	if after.Repository == nil || after.Repository.Id != "main" {
		t.Fatalf("a refused update changed the repository: %+v", after.Repository)
	}

	// Update selects the second repository; an empty id returns to the default.
	var up contract.TaskDetail
	e.opInto(t, "task_update", doc{"taskId": def.Id, "repositoryId": "main"}, h, &up)
	if up.Repository == nil || up.Repository.Id != "main" || up.Repository.Defaulted {
		t.Fatalf("updated repository: %+v", up.Repository)
	}
	e.opInto(t, "task_update", doc{"taskId": def.Id, "repositoryId": ""}, h, &up)
	if up.Repository == nil || up.Repository.Id != "kvs" || !up.Repository.Defaulted {
		t.Fatalf("cleared repository: %+v", up.Repository)
	}

	// A named repository the project no longer has is unresolved, never the primary one.
	lifecycleSQL(t, e, `UPDATE task SET repository_id='gone' WHERE id=$1`, named.Id)
	e.opInto(t, "task_get", doc{"taskId": named.Id}, h, &after)
	if r := after.Repository; r == nil || r.Id != "gone" || r.Resolved || r.Defaulted {
		t.Fatalf("stale repository: %+v", r)
	}
	if _, err := startRepo(named.Id); err == nil {
		t.Fatal("a removed repository fell back to the primary one")
	}
}

// Requirement: a task that names a secondary repository never runs in the primary checkout. Risk: an unlabelled
// environment (the primary's) is accepted for the secondary, so the worker searches and publishes in the wrong repo.
func TestCheckoutServesRepo(t *testing.T) {
	kvs, main := "kvs", "main"
	for _, c := range []struct {
		name         string
		co           *string
		pinned, prim string
		want         bool
	}{
		{"labelled match", &main, "main", "kvs", true},
		{"labelled other", &kvs, "main", "kvs", false},
		{"unlabelled, secondary pinned", nil, "main", "kvs", false},
		{"unlabelled, primary pinned", nil, "kvs", "kvs", true},
		{"labelled primary, primary pinned", &kvs, "kvs", "kvs", true},
	} {
		if got := checkoutServesRepo(c.co, c.pinned, c.prim); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// Requirement: an explicit working directory of a task-pinned start is the task's repository checkout itself.
// Risk: a nested checkout of another repository under the task's checkout passes a prefix test.
func TestExplicitDirServesRepo(t *testing.T) {
	main := "main"
	for _, c := range []struct {
		name, dir string
		want      bool
	}{
		{"the checkout", "/src/app", true},
		{"trailing slash", "/src/app/", true},
		{"nested other repository", "/src/app/vendor", false},
		{"sibling", "/src/other", false},
	} {
		if got := explicitDirServesRepo(c.dir, "/src/app", &main, "main", "kvs"); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
	if explicitDirServesRepo("/src/app", "/src/app", nil, "main", "kvs") {
		t.Error("an unlabelled (primary) checkout served the secondary repository")
	}
}
