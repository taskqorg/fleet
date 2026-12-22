package main

import (
	"fleet/contract"
)

// taskListState: a row's list state (held is a paused task with the held reason).
func taskListState(r contract.TaskRow) string {
	if r.State == "paused" && deref(r.PauseReason) == "held" {
		return "held"
	}
	return r.State
}
