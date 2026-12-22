package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// Requirement: task_get advertises verbatim discovery-id copy and fresh-discovery recovery.
// Risk: agents reconstruct or alter task UUIDs or retry bad IDs.
func TestTaskGetDiscoveryGuidance(t *testing.T) {
	found := false
	for _, tool := range fleetOperations(&Person{Owner: true}) {
		if tool.Name != "task_get" {
			continue
		}
		found = true
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		taskIDDesc := schema.Properties["taskId"].Description
		for _, text := range []string{tool.Description, taskIDDesc} {
			if !strings.Contains(text, "verbatim") ||
				!strings.Contains(text, "fresh discovery") ||
				!strings.Contains(text, "task_page row") ||
				!strings.Contains(text, `search hit with kind "task"`) ||
				!strings.Contains(text, `entity_resolve result with type "T"`) ||
				strings.Contains(text, "problem_get") ||
				strings.Contains(text, "questions_list") {
				t.Errorf("task_get discovery guidance must name exact task sources only: %q", text)
			}
		}
		break
	}
	if !found {
		t.Fatal("task_get is missing from discovery")
	}
}
