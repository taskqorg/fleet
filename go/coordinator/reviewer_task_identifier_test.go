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
