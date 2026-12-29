package main

import (
	"reflect"
	"testing"

	"fleet/contract"
)

// Requirement: docs/contracts/task-lifecycle.md, Remainder. Risk: a follow-up task appears from silence or from a part
// built later, or loses a part the worker named.
func TestNamedRemainderParts(t *testing.T) {
	missing := func(id, what, task string) contract.WorkerRequirement {
		return contract.WorkerRequirement{Id: id, Missing: ptr(what), TaskId: ptr(task)}
	}
	built := func(id string) contract.WorkerRequirement {
		return contract.WorkerRequirement{Id: id, Evidence: ptr("shown")}
	}
	got := mergeNamedParts([][]contract.WorkerRequirement{
		{missing("a", "first", ""), missing("b", "second", "T-1"), built("c")},
		{built("a"), built("b"), missing("b", "second", "T-2"), {Id: "d", TaskId: ptr("T-3")}},
	})
	if want := []namedPart{{id: "b", missing: "second", tasks: []string{"T-2"}}}; !reflect.DeepEqual(got, want) {
		t.Errorf("parts %+v, want %+v", got, want)
	}
}
