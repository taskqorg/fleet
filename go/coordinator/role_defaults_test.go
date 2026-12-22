package main

import (
	"testing"
)

func roleProject(t *testing.T, e *testCoordEnv, id string, roles doc) {
	t.Helper()
	settings := doc{"id": id, "name": id, "contextFiles": []string{"rules.md"}}
	if roles != nil {
		settings["roles"] = roles
	}
	e.opInto(t, "project_create", doc{"id": id, "requestId": id, "content": doc{
		"settings": settings, "contextFiles": []doc{{"path": "rules.md", "text": "Roles fixture."}},
	}}, e.ownerHeaders(), &projectWriteResult{})
}
