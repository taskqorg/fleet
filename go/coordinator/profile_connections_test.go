package main

import (
	"fmt"
	"strings"
	"testing"
)

// Requirement: an agent profile that names a connection that does not exist is refused with the missing name; a stored
// mismatch opens one Problem naming profile and connection. Risk: every run of the profile is refused at start.
func TestProfileMissingConnection(t *testing.T) {
	e := openTestCoordinator(t, false)
	h := e.ownerHeaders()
	body := func(conns ...string) map[string]any {
		return map[string]any{"kind": "agent", "id": "pc-prof", "message": "invented fixture",
			"content": map[string]any{"agent": map[string]any{"id": "pc-prof", "modelClass": "coding", "harness": "codex", "required": true,
				"instructions": "Run the fixture.", "mcpServers": []any{}, "connections": conns}}}
	}
	code, reply := e.callJSON(t, "POST", "/api/ops/definition_create", body("nope-gitlab", "project-access"), h)
	if code != 409 || !strings.Contains(fmt.Sprint(reply), "nope-gitlab") {
		t.Fatalf("a missing connection must be refused naming it: %d %v", code, reply)
	}
	e.opInto(t, "connections_create", map[string]any{"name": "gradus-gitlab", "provider": "gitlab"}, h, &map[string]any{})
	if code, reply := e.callJSON(t, "POST", "/api/ops/definition_create", body("gradus-gitlab", "gitlab", "project-access"), h); code != 200 {
		t.Fatalf("an existing connection and project-access must be accepted: %d %v", code, reply)
	}
	// A stored mismatch: the connection is gone later. One Problem, however often the sync runs.
	if _, err := e.ownerStore.pool.Exec(e.ctx, `DELETE FROM api_connection WHERE id = 'connection:gradus-gitlab'`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error { return syncReadinessProblems(q, nowMs()) }); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE cause LIKE '%profile-connection-missing:pc-prof:gradus-gitlab%' AND closed_at IS NULL`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("want one open Problem naming profile and connection: %d %v", n, err)
	}
}
