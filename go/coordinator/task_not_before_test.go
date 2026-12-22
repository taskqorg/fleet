package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Requirement: one scheduled predicate (task-lifecycle.md Scheduled start): every query uses task_scheduled and Go
// uses scheduledAhead, so no start, wake, audit or display path compares notBefore on its own.
// Risk: a path drifts to its own comparison (or none) and starts or flags a scheduled task.
func TestTaskScheduledOnePredicate(t *testing.T) {
	inline := regexp.MustCompile(`(?i)not_before\s*(<|>|=\s*now|is\s+(not\s+)?null)`)
	files, _ := filepath.Glob("queries/*.sql")
	files = append(files, "sql_builder.go")
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if m := inline.Find(b); m != nil {
			t.Errorf("%s compares not_before inline (%q); use task_scheduled", f, m)
		}
	}
	goFiles, _ := filepath.Glob("*.go")
	cmp := regexp.MustCompile(`NotBefore\.(After|Before|Compare|Equal)\(`)
	for _, f := range goFiles {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f)
		for _, m := range cmp.FindAllIndex(b, -1) {
			if f != "tasks.go" || !strings.Contains(string(b[max(0, m[0]-200):m[0]]), "func scheduledAhead(") {
				t.Errorf("%s compares NotBefore outside scheduledAhead", f)
			}
		}
	}
	queries := map[string][]string{
		"queries/dispatch.sql":       {"DispStartableTasks", "DispNeedsSweep"},
		"queries/task_lifecycle.sql": {"TaskLivenessDue", "DesignPicturesWaits"},
		"queries/task_stalls.sql":    {"TaskStallSignals", "SystemWorkStall", "WorkStallsView", "WorkStallRecoveryRows"},
	}
	for f, names := range queries {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			_, body, _ := strings.Cut(string(b), "-- name: "+name+" ")
			body, _, _ = strings.Cut(body, "-- name: ")
			if !strings.Contains(body, "task_scheduled(t.state, t.not_before,") {
				t.Errorf("%s does not use task_scheduled", name)
			}
		}
	}
	if !strings.Contains(sqlScheduledWait, "task_scheduled(t.state, t.not_before, now())") {
		t.Error("sqlScheduledWait does not use task_scheduled")
	}
}
