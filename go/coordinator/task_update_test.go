package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
)

// The published limits must match what task_update accepts, including multi-byte text.
func TestTaskUpdateTextLimits(t *testing.T) {
	var schema struct {
		Properties map[string]struct {
			MaxLength   int    `json:"maxLength"`
			Description string `json:"description"`
		}
	}
	for _, tool := range fleetOperations(&Person{Owner: true}) {
		if tool.Name == "task_update" {
			if !strings.Contains(tool.Description, "4,000 Unicode code points") {
				t.Errorf("missing task_update limit in description: %q", tool.Description)
			}
			if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
				t.Fatal(err)
			}
			break
		}
	}

	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Task update limit fixture", "held": true}, headers, &task)
	atLimit := strings.Repeat("🧪", 4000)
	for _, field := range []string{"title", "expectedOutcome", "resultDestination"} {
		t.Run(field, func(t *testing.T) {
			if p := schema.Properties[field]; p.MaxLength != 4000 || p.Description == "" {
				t.Errorf("tool schema for %s: %+v", field, p)
			}
			path := "/api/ops/task_update"
			status, got := e.callJSON(t, "POST", path, doc{"taskId": task.Id, field: atLimit}, headers)
			if status != 200 || got[field] != atLimit {
				t.Fatalf("%s at 4000 code points: status %d, exact round trip %t", field, status, got[field] == atLimit)
			}
			status, got = e.callJSON(t, "POST", path, doc{"taskId": task.Id, field: atLimit + "🧪"}, headers)
			if status != 400 || got["message"] != field+" has 4001 Unicode code points (maximum 4000)" {
				t.Fatalf("%s at 4001 code points: status %d, message %q", field, status, got["message"])
			}
			status, got = e.callJSON(t, "POST", "/api/ops/task_get", doc{"taskId": task.Id}, headers)
			if status != 200 || got[field] != atLimit || got["state"] != string(task.State) {
				t.Fatalf("%s read after refusal: status %d, stored value preserved %t, state %q", field, status, got[field] == atLimit, got["state"])
			}
		})
	}
}
