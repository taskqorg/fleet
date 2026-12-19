package main

import (
	"errors"
	"fleet/coordinator/db"
	"strings"
	"testing"
)

func TestSessionStartTaskIdentifierHint(t *testing.T) {
	for _, code := range []string{"T-FLT-1175", "t-flt-1175"} {
		var he *HTTPError
		if err := sessionStartTaskIdentifier(code); !errors.As(err, &he) || he.Code != 400 || !strings.Contains(err.Error(), "task UUID") || !strings.Contains(err.Error(), "task_page") {
			t.Fatalf("%s: %v", code, err)
		}
	}
	for _, id := range []string{"e2393669-fb77-4605-a329-c81fd0e36523", "nonexistent-uuid"} {
		if err := sessionStartTaskIdentifier(id); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
}
func TestAutoStartTextContainsTaskUUID(t *testing.T) {
	row := db.DispStartableTasksRow{ID: "e2393669-fb77-4605-a329-c81fd0e36523", Code: "T-FLT-1175", Title: "review"}
	text := taskText(row.Code, row.Title, row.ExpectedOutcome, row.ID)
	if !strings.Contains(text, "Task T-FLT-1175: review") || !strings.Contains(text, "Task UUID (taskId): "+row.ID) {
		t.Fatal(text)
	}
}

func TestSessionStartRejectsTaskDisplayCodeWithHint(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	code, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{"requestId": "id-hint", "projectId": "fleet", "taskId": "T-FLT-1175", "role": "reviewer", "text": "review the current head"}, e.ownerHeaders())
	if code != 400 || !strings.Contains(string(jsonBytes(body)), "task UUID") {
		t.Fatalf("status %d body %v", code, body)
	}
	code, body = e.callJSON(t, "POST", "/api/ops/session_start", doc{"requestId": "id-missing", "projectId": "fleet", "taskId": "00000000-0000-4000-8000-000000000000", "role": "reviewer", "text": "review the current head"}, e.ownerHeaders())
	if code != 404 {
		t.Fatalf("missing UUID status %d body %v", code, body)
	}
}
