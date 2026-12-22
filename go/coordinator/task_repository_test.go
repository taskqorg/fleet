package main

import (
	"encoding/json"

	"testing"

	"fleet/contract"
)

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

// addTestCheckout adds a checkout of the project's primary repository on host to the project's environments, as a
// writer start that verifies its checkout origin needs one there.
func addTestCheckout(t *testing.T, e *testCoordEnv, project, host, path string) {
	t.Helper()
	var p contract.ProjectContextReply
	e.opInto(t, "project_context", doc{"projectId": project}, e.ownerHeaders(), &p)
	var environments []contract.ProjectEnvironment
	if raw := p.Content.Settings.Rest["environments"]; jsonGiven(raw) {
		if err := json.Unmarshal(raw, &environments); err != nil {
			t.Fatal(err)
		}
	}
	environments = append(environments, contract.ProjectEnvironment{HostId: ptr(host), CheckoutPath: ptr(path)})
	p.Content.Settings.Rest["environments"] = jsonBytes(environments)
	e.opInto(t, "project_update", doc{"projectId": project, "requestId": newID(), "baseRevision": p.Revision,
		"content": p.Content}, e.ownerHeaders(), &projectWriteResult{})
}
