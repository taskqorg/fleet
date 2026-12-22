package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

// Callers need the project and writer preconditions, plus every supported priority, before sending an update.
func TestTaskUpdateDiscoveryPreconditions(t *testing.T) {
	for _, tool := range fleetOperations(&Person{Owner: true}) {
		if tool.Name != "task_update" {
			continue
		}
		var schema struct {
			Properties map[string]struct {
				Enum        []string `json:"enum"`
				Description string   `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		visual := schema.Properties["visualImpact"]
		if !strings.Contains(tool.Description, "Fleet tasks only") ||
			!strings.Contains(visual.Description, "Fleet tasks only") ||
			!strings.Contains(visual.Description, "at intake") ||
			!strings.Contains(visual.Description, "before the first implementation writer") ||
			!slices.Equal(visual.Enum, []string{"visual", "unknown", "minor-ui", "nonvisual"}) {
			t.Errorf("tool description %q, visualImpact schema %+v", tool.Description, visual)
		}
		priority := schema.Properties["priority"]
		if !slices.Equal(priority.Enum, []string{"urgent", "normal", "background", "p0", "p1", "p2"}) ||
			!strings.Contains(priority.Description, "p0 = urgent, p1 = normal, p2 = background") {
			t.Errorf("priority schema %+v", priority)
		}
		return
	}
	t.Fatal("task_update is missing from discovery")
}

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
			for _, want := range []string{"must not be longer than the original task text", "object-valued or legacy array", "cannot be lowered"} {
				if !strings.Contains(tool.Description+string(tool.InputSchema), want) {
					t.Errorf("task_update discovery lacks %q", want)
				}
			}
			if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
				t.Fatal(err)
			}
			break
		}
	}

	atLimit := strings.Repeat("🧪", taskTextMaxLength)
	for _, field := range []string{"title", "expectedOutcome", "resultDestination"} {
		if p := schema.Properties[field]; p.MaxLength != taskTextMaxLength || p.Description == "" {
			t.Errorf("tool schema for %s: %+v", field, p)
		}
		if err := taskTextLimit(field, atLimit); err != nil {
			t.Errorf("%s at %d code points: %v", field, taskTextMaxLength, err)
		}
		err := taskTextLimit(field, atLimit+"🧪")
		var he *HTTPError
		if !errors.As(err, &he) || he.Code != 400 || he.Msg != field+" has 4001 Unicode code points (maximum 4000)" {
			t.Errorf("%s at 4001 code points: %v", field, err)
		}
	}
}
