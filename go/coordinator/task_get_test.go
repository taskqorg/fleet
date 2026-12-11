package main

import (
	"encoding/json"
	"strings"
	"testing"

	"fleet/contract"
)

// Requirement: task_get keeps exact-UUID lookup and opaque 404 refusal while advertising verbatim discovery-id copy and fresh-discovery recovery.
// Risk: agents reconstruct or alter task UUIDs or retry bad IDs; fuzzy matching or leaking existence would break exact lookup or tenant privacy.
func TestTaskGetExactLookupAndGuidance(t *testing.T) {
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

	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	var created contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Exact task_get discovery fixture", "held": true}, headers, &created)

	var page contract.TaskPageReply
	e.opInto(t, "task_page", doc{"filter": doc{"search": "Exact task_get discovery fixture"}}, headers, &page)
	if len(page.Tasks) != 1 || page.Tasks[0].Id != created.Id {
		t.Fatalf("expected single discovered task %q, got %+v", created.Id, page.Tasks)
	}
	discoveredID := page.Tasks[0].Id

	status, got := e.callJSON(t, "POST", "/api/ops/task_get", doc{"taskId": discoveredID}, headers)
	if status != 200 || got["id"] != discoveredID {
		t.Fatalf("task_get valid discovered ID: status=%d id=%v", status, got["id"])
	}

	if created.Code == nil || *created.Code == "" {
		t.Fatal("expected created task to have a display code")
	}
	var resolved contract.EntityCode
	e.opInto(t, "entity_resolve", doc{"code": *created.Code}, headers, &resolved)
	if resolved.Type != "T" || resolved.Id != created.Id {
		t.Fatalf("entity_resolve(%q): expected type T and id %q, got %+v", *created.Code, created.Id, resolved)
	}
	status, got = e.callJSON(t, "POST", "/api/ops/task_get", doc{"taskId": resolved.Id}, headers)
	if status != 200 || got["id"] != resolved.Id {
		t.Fatalf("task_get entity_resolve ID: status=%d id=%v", status, got["id"])
	}

	// Mutate the last character to simulate a 1-char hex transcription error, plus placeholder tails.
	last := discoveredID[len(discoveredID)-1]
	alt := byte('0')
	if last == '0' {
		alt = '1'
	}
	altered := discoveredID[:len(discoveredID)-1] + string(alt)
	prefix := discoveredID[:24]
	fabricated := []string{
		altered,
		prefix + "000000000000",
		prefix + "unknown",
	}
	if created.Code != nil && *created.Code != "" {
		fabricated = append(fabricated, *created.Code)
	}
	for _, badID := range fabricated {
		status, got = e.callJSON(t, "POST", "/api/ops/task_get", doc{"taskId": badID}, headers)
		if status != 404 || got["message"] != "Not found" {
			t.Fatalf("task_get fabricated ID %q: expected 404 Not found, got status=%d body=%v", badID, status, got)
		}
	}
}
