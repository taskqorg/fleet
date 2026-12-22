package main

import (
	"testing"
	"time"

	"fleet/coordinator/db"
)

func TestTaskStopped(t *testing.T) {
	outside := ptr(finishingOutsideFleet + " (owner a@example.test)")
	for _, c := range []struct {
		name string
		task db.Task
		want bool
	}{
		{"working", db.Task{State: db.TaskStateInProgress}, false},
		{"waiting for another reason", db.Task{State: db.TaskStateWaiting, WaitReason: ptr(awaitingResult)}, false},
		{"paused", db.Task{State: db.TaskStatePaused}, true},
		{"held", db.Task{State: db.TaskStatePaused, HeldBy: ptr("a@example.test")}, true},
		{"finishing outside", db.Task{State: db.TaskStateWaiting, WaitReason: outside}, true},
		{"closed", db.Task{State: db.TaskStateCompleted, WaitReason: outside}, false},
	} {
		if got := taskStopped(c.task); got != c.want {
			t.Errorf("%s: stopped = %v, want %v", c.name, got, c.want)
		}
	}
}

// A stop switches a merge off once, repeats a failed attempt without end and repeats nothing after success.
func TestMergeStopStep(t *testing.T) {
	for _, c := range []struct {
		name                string
		requested, attempts int64
		status              string
		queue               bool
		next                time.Duration
	}{
		{"nothing to stop", 0, 0, "", false, 0},
		{"new stop", 7, 0, "", true, mergeStopPoll},
		{"in flight", 7, 1, "started", false, mergeStopPoll},
		{"done", 7, 1, "completed", false, 0},
		{"failed", 7, 1, "failed", true, mergeStopPoll},
		{"keeps failing", 7, mergeStopFastTries, "failed", true, mergeStopSlowRepeat},
	} {
		if queue, next := mergeStopStep(c.requested, c.attempts, c.status); queue != c.queue || next != c.next {
			t.Errorf("%s: %v %v, want %v %v", c.name, queue, next, c.queue, c.next)
		}
	}
}
