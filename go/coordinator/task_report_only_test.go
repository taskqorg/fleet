package main

import (
	"testing"

	"fleet/coordinator/db"
)

func TestReportOnlyTaskNeedsNoDelivery(t *testing.T) {
	for _, tc := range []struct {
		outcome, destination string
		want                 bool
	}{
		{"Investigation task with no code change. Report answers the task.", "", true},
		{"", "Fleet artifact attached to this task (report-only; no merge request).", true},
		{"Fix the crash and ship a reviewed pull request.", "", false},
		{"Investigation task with no code change.", "The reviewed pull request", false},
		{"report-only\nLanding: wait", "", false},
		{"Add the retry button.", "", false},
	} {
		task := db.Task{ExpectedOutcome: &tc.outcome, ResultDestination: &tc.destination}
		if got := reportOnlyTask(task); got != tc.want {
			t.Errorf("reportOnlyTask(%q, %q) = %v, want %v", tc.outcome, tc.destination, got, tc.want)
		}
	}
}
