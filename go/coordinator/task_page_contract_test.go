package main

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"fleet/mcpserve"
)

// T-FLT-69: discovery must describe the same task filters and choices as the coordinator.
// A shared filter or open-ended choice can make agents send requests the coordinator refuses.
func TestTaskPageToolContract(t *testing.T) {
	type schema struct {
		Properties map[string]schema
		Items      *schema
		Enum       []*string
		Default    any
		Type       json.RawMessage
	}
	decode := func(name string) schema {
		t.Helper()
		var out schema
		if err := json.Unmarshal(mcpserve.List([]string{name}, false)[0].InputSchema, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	page := decode("task_page")
	filter := page.Properties["filter"].Properties
	if got := slices.Sorted(maps.Keys(filter)); !slices.Equal(got, []string{"excludeProjectId", "pins", "projectId", "search", "state", "untriaged", "view"}) {
		t.Fatalf("advertised task filters: %v", got)
	}
	if got := string(filter["untriaged"].Type); got != `"boolean"` {
		t.Fatalf("advertised untriaged filter type: %q", got)
	}
	choices := func(label string, s schema, expected []string, nullable bool) {
		t.Helper()
		var actual []string
		var nulls int
		for _, v := range s.Enum {
			if v == nil {
				nulls++
			} else {
				actual = append(actual, *v)
			}
		}
		if !slices.Equal(slices.Sorted(slices.Values(actual)), slices.Sorted(slices.Values(expected))) || nulls > 1 || (nulls == 1) != nullable {
			t.Errorf("advertised %s: %q and %d nulls, want %q (nullable %v)", label, actual, nulls, expected, nullable)
		}
	}
	if states := filter["state"].Items; states != nil {
		choices("states", *states, listStates, false)
	} else {
		t.Error("missing task state items")
	}
	group, sort := page.Properties["group"], page.Properties["sort"]
	choices("groups", group, slices.Collect(maps.Keys(taskGroups)), true)
	choices("sorts", sort, []string{"", "changed", "created", "-changed", "-created"}, true)
	if group.Default != "none" || sort.Default != defaultTaskSort {
		t.Errorf("advertised defaults: group %v, sort %v", group.Default, sort.Default)
	}
	sessionFilter := decode("sessions_list").Properties["filter"].Properties
	for _, name := range []string{"archived", "botId", "subject", "room", "origin", "listed"} {
		if _, ok := sessionFilter[name]; !ok {
			t.Errorf("sessions_list lost the %s filter", name)
		}
	}
}
