package main

import (
	"strings"
	"testing"
	"time"
)

func TestDeliveryCIObservation(t *testing.T) {
	now := time.Now()
	ready := now.Add(-prCIMissingAfter)
	head := strings.Repeat("a", 40)
	pr := ghPull{Number: 1543}
	pr.Head.SHA, pr.Head.Repo.FullName, pr.Base.Ref = head, githubPublicRepo, "main"
	run := ghRun{ID: 20, Attempt: 2, HeadSHA: head, Status: "in_progress"}
	job := deliveryCIJob{ID: 30, RunID: run.ID, RunAttempt: run.Attempt, Name: "app",
		HeadSHA: head, Status: "completed", Conclusion: "failure"}
	job.Steps = []struct{ Name, Conclusion string }{{"Checkout", "success"}, {"Contract lint", "failure"}}
	failed := deliveryCIObservation(pr, ready, now, run, []deliveryCIJob{job})
	if failed == nil || failed.Check != "app / Contract lint" ||
		failed.URL != "https://github.com/taskqorg/fleet/actions/runs/20/job/30" || failed.Head != head {
		t.Fatalf("failed job message: %+v", failed)
	}
	for _, tc := range []struct {
		name string
		edit func(*deliveryCIJob)
	}{
		{"optional job", func(j *deliveryCIJob) { j.Name = "design-approval" }},
		{"old head", func(j *deliveryCIJob) { j.HeadSHA = strings.Repeat("b", 40) }},
		{"old attempt", func(j *deliveryCIJob) { j.RunAttempt-- }},
		{"other run", func(j *deliveryCIJob) { j.RunID-- }},
		{"successful job", func(j *deliveryCIJob) { j.Conclusion = "success" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := job
			tc.edit(&candidate)
			if got := deliveryCIObservation(pr, ready, now, run, []deliveryCIJob{candidate}); got != nil {
				t.Fatalf("unexpected alert: %+v", got)
			}
		})
	}
	if got := deliveryCIObservation(pr, ready, now, ghRun{}, nil); got != nil {
		t.Fatalf("alert at exactly ten minutes: %+v", got)
	}
	later := now.Add(time.Second)
	if got := deliveryCIObservation(pr, time.Time{}, later, ghRun{}, nil); got != nil {
		t.Fatalf("unknown readiness reported missing: %+v", got)
	}
	if got := deliveryCIObservation(pr, ready, later, ghRun{}, nil); got == nil ||
		got.URL != "https://github.com/taskqorg/fleet/pull/1543/checks" {
		t.Fatalf("missing CI alert: %+v", got)
	}
	for _, status := range []string{"queued", "in_progress", "completed"} {
		run.Status, run.Conclusion = status, "success"
		if got := deliveryCIObservation(pr, ready, later, run, nil); got != nil {
			t.Fatalf("%s run reported missing: %+v", status, got)
		}
	}
	pr.Draft = true
	if got := deliveryCIObservation(pr, ready, later, ghRun{}, nil); got != nil {
		t.Fatalf("draft reported missing: %+v", got)
	}
}
