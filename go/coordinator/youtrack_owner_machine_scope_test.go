package main

import "testing"

// An owner's local agent runs with a machine project scope. The global YouTrack connection (no project) must
// still be visible to youtrackGrant, which reads it through unscoped.
func TestYoutrackGrantForOwnerMachineScope(t *testing.T) {
	e := openTestCoordinator(t, false)
	e.appStore.app = e.app
	const project = "yt-owner-machine"
	e.opInto(t, "project_create", doc{"requestId": project, "id": project,
		"content": doc{"settings": doc{"id": project, "name": "YT owner machine", "contextFiles": []string{}}, "contextFiles": []doc{}}}, e.ownerHeaders(), &doc{})
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return apiConnectionPut(q, apiConnection{ID: "connection:youtrack", Name: youtrackConnection, Provider: youtrackConnection, Intake: "all",
			Tools: append(toolNames(youtrackConnection), youtrackSetupTools...), Access: connAccess{Projects: []string{"*"}}})
	}); err != nil {
		t.Fatal(err)
	}
	owner := &Person{Email: testOwnerEmail, Owner: true, MachineProjects: []string{project}}
	q := scopedRequest(e.ctx, e.app, owner)
	if err := e.app.store.Read(e.ctx, q, func(q *Request) error { return youtrackGrant(q, project, false) }); err != nil {
		t.Fatalf("youtrackGrant for owner machine scope: %v", err)
	}
}
