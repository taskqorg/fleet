package main

import (
	"fmt"
	"slices"
	"strconv"
	"time"

	"fleet/contract"
)

type releaseWorkflowJob struct {
	ciJob
	Attempt int64                 `json:"run_attempt"`
	Steps   []releaseWorkflowStep `json:"steps"`
}

type releaseWorkflowStep struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	StartedAt  string `json:"started_at"`
	EndedAt    string `json:"completed_at"`
}

const (
	releaseSlotStep          = "Wait for the release train slot"
	releaseQualificationStep = "Wait for exact-candidate qualification"
)

// Only scan days that can explain a release in the history feed. Cache the day
// and job reads during the pass, since several tags can need the same reads.
func collectReleaseWorkflows(now time.Time, read func(any, string, ...string) error, rels []ghRelease, stored map[string]*contract.DeliveryRelease) []string {
	days := map[string][]dhRun{}
	attempts := map[ciRunKey]dhRun{}
	jobs := map[ciRunKey][]releaseWorkflowJob{}
	var failures []string
	for _, rel := range rels {
		r := stored[rel.Tag]
		if r == nil || r.Workflow != nil || rel.Draft || !deliveryReleaseTag(rel.Tag) ||
			r.Target != rel.Target || r.Published != rel.Published {
			continue
		}
		published, err := time.Parse(time.RFC3339, rel.Published)
		if err != nil || rel.Author.Login != "github-actions[bot]" {
			r.Workflow = &contract.DeliveryReleaseWorkflow{Status: "unknown"}
			continue
		}
		day := published.UTC().Truncate(24 * time.Hour)
		runs, err := releaseWorkflowRuns(read, days, day)
		if err == nil {
			runs, err = releaseEarlierAttempts(read, attempts, rel.Published, runs)
		}
		var pending bool
		if err == nil {
			r.Workflow, pending, err = matchReleaseWorkflow(rel.Published, runs, func(run dhRun) ([]releaseWorkflowJob, error) {
				key := ciRunKey{run.ID, run.Attempt}
				if cached, ok := jobs[key]; ok {
					return cached, nil
				}
				var result struct {
					Jobs []releaseWorkflowJob `json:"jobs"`
				}
				err := read(&result, "run_attempt_jobs", "run_id", strconv.FormatInt(run.ID, 10), "attempt", strconv.FormatInt(run.Attempt, 10))
				if err == nil {
					jobs[key] = result.Jobs
				}
				return result.Jobs, err
			})
		}
		if err != nil {
			// This diagnostic read must not stop existing history or regression checks.
			failures = append(failures, fmt.Sprintf("release workflow for %s: %v", rel.Tag, err))
		} else if r.Workflow == nil && !pending && day.Before(now.UTC().AddDate(0, 0, -1).Truncate(24*time.Hour)) {
			// Let newly published releases settle before recording unknown.
			r.Workflow = &contract.DeliveryReleaseWorkflow{Status: "unknown"}
		}
	}
	return failures
}

func releaseWorkflowRuns(read func(any, string, ...string) error, days map[string][]dhRun, day time.Time) ([]dhRun, error) {
	var runs []dhRun
	for _, d := range []time.Time{day, day.AddDate(0, 0, -1)} {
		date := d.Format(time.DateOnly)
		found, ok := days[date]
		if !ok {
			for _, event := range []string{"push", "schedule", "workflow_dispatch"} {
				for page := 1; ; page++ {
					var result struct {
						Runs []dhRun `json:"workflow_runs"`
					}
					err := read(&result, "workflow_runs_day", "workflow", "release.yml", "event", event, "date", date, "page", strconv.Itoa(page))
					if err != nil {
						return nil, err
					}
					found = append(found, result.Runs...)
					if len(result.Runs) < 100 {
						break
					}
					if page == 10 { // GitHub caps a filtered query at 1,000 rows.
						return nil, fmt.Errorf("incomplete release run listing for %s on %s", event, date)
					}
				}
			}
			days[date] = found
		}
		runs = append(runs, found...)
	}
	return runs, nil
}

// GitHub lists the latest attempt per run. Check earlier attempts whose run
// spans publication, since a later rerun cannot replace the publisher.
func releaseEarlierAttempts(read func(any, string, ...string) error, cached map[ciRunKey]dhRun, published string, runs []dhRun) ([]dhRun, error) {
	var earlier []dhRun
	for _, latest := range runs {
		if latest.Branch != "main" || latest.ID <= 0 ||
			!releaseIntervalContains(latest.CreatedAt, published, latest.UpdatedAt) {
			continue
		}
		for n := latest.Attempt - 1; n > 0; n-- {
			key := ciRunKey{latest.ID, n}
			r, ok := cached[key]
			if !ok {
				if err := read(&r, "run_attempt", "run_id", strconv.FormatInt(latest.ID, 10), "attempt", strconv.FormatInt(n, 10)); err != nil {
					return nil, err
				}
				if r.ID != latest.ID || r.Attempt != n {
					return nil, fmt.Errorf("unexpected release attempt %d for run %d", n, latest.ID)
				}
				r.CreatedAt = latest.CreatedAt // queue timing starts at the workflow's creation.
				cached[key] = r
			}
			earlier = append(earlier, r)
			if ms := msBetween(&r.StartedAt, &published); ms != nil && *ms > 0 {
				break // Older attempts finished before this one started.
			}
		}
	}
	return append(runs, earlier...), nil
}

// The gate can select a later SHA than the run's trigger. Fleet release
// workflows serialize publishing, so use the unique successful publish job
// covering the tag's publication instead of comparing the two SHAs.
func matchReleaseWorkflow(published string, runs []dhRun, readJobs func(dhRun) ([]releaseWorkflowJob, error)) (*contract.DeliveryReleaseWorkflow, bool, error) {
	var matched *contract.DeliveryReleaseWorkflow
	pending := false
	seen := map[ciRunKey]bool{}
	for _, r := range runs {
		key := ciRunKey{r.ID, r.Attempt}
		if seen[key] || r.ID == 0 || r.Attempt == 0 || r.Branch != "main" || msBetween(&r.StartedAt, &published) == nil {
			continue
		}
		seen[key] = true
		if r.Status == "in_progress" || r.Status == "waiting" {
			pending = true
			continue
		}
		if r.Status != "completed" || deref(r.Conclusion) != "success" || msBetween(&published, &r.UpdatedAt) == nil {
			continue
		}
		jobs, err := readJobs(r)
		if err != nil {
			return nil, false, err
		}
		publish := releaseWorkflowJobNamed(r, jobs, "publish")
		if !releaseIntervalContains(publish.StartedAt, published, deref(publish.CompletedAt)) ||
			!releaseIntervalContains(r.StartedAt, publish.StartedAt, r.UpdatedAt) ||
			msBetween(publish.CompletedAt, &r.UpdatedAt) == nil {
			continue
		}
		if matched != nil {
			return nil, false, nil
		}
		gate := releaseWorkflowJobNamed(r, jobs, "gate")
		if !releaseIntervalContains(r.StartedAt, gate.StartedAt, publish.StartedAt) {
			gate = releaseWorkflowJob{}
		} else if msBetween(gate.CompletedAt, &publish.StartedAt) == nil {
			gate.Steps = nil
		}
		matched = &contract.DeliveryReleaseWorkflow{
			Status: "observed", RunId: ptr(r.ID), Attempt: ptr(r.Attempt),
			Url:   ptr(fmt.Sprintf("https://github.com/%s/%s/actions/runs/%d/attempts/%d", ciOwner, ciRepo, r.ID, r.Attempt)),
			Event: optStr(r.Event), HeadSha: optStr(r.HeadSHA),
			PublishJob:     releaseInterval(publish.StartedAt, deref(publish.CompletedAt)),
			CreationToGate: releaseInterval(r.CreatedAt, gate.StartedAt),
			SlotWait:       releaseStepInterval(gate, releaseSlotStep),
			Qualification:  releaseStepInterval(gate, releaseQualificationStep),
		}
	}
	return matched, matched == nil && pending, nil
}

func releaseWorkflowJobNamed(run dhRun, jobs []releaseWorkflowJob, name string) releaseWorkflowJob {
	i := slices.IndexFunc(jobs, func(job releaseWorkflowJob) bool {
		return job.Name == name && job.RunID == run.ID && job.Attempt == run.Attempt &&
			job.Status == "completed" && deref(job.Conclusion) == "success"
	})
	if i < 0 {
		return releaseWorkflowJob{}
	}
	return jobs[i]
}

func releaseIntervalContains(start, at, end string) bool {
	return msBetween(&start, &at) != nil && msBetween(&at, &end) != nil
}

func releaseInterval(start, end string) *contract.DeliveryReleaseInterval {
	ms := msBetween(&start, &end)
	if ms == nil {
		return &contract.DeliveryReleaseInterval{Status: "unknown"}
	}
	return &contract.DeliveryReleaseInterval{Status: "observed", StartedAt: &start, CompletedAt: &end, DurationMs: ms}
}

func releaseStepInterval(job releaseWorkflowJob, name string) *contract.DeliveryReleaseInterval {
	i := slices.IndexFunc(job.Steps, func(step releaseWorkflowStep) bool { return step.Name == name })
	if i >= 0 {
		s := job.Steps[i]
		if s.Status == "completed" && s.Conclusion == "skipped" {
			return &contract.DeliveryReleaseInterval{Status: "skipped"}
		}
		if s.Status == "completed" && s.Conclusion == "success" &&
			releaseIntervalContains(job.StartedAt, s.StartedAt, s.EndedAt) &&
			releaseIntervalContains(s.StartedAt, s.EndedAt, deref(job.CompletedAt)) {
			return releaseInterval(s.StartedAt, s.EndedAt)
		}
	}
	return &contract.DeliveryReleaseInterval{Status: "unknown"}
}

func releaseSlotOverlap(merged string, r contract.DeliveryRelease) *int64 {
	if r.Workflow == nil || r.Workflow.SlotWait == nil || r.Workflow.SlotWait.Status != "observed" {
		return nil
	}
	slot := r.Workflow.SlotWait
	mergeAt, mErr := time.Parse(time.RFC3339, merged)
	publishAt, pErr := time.Parse(time.RFC3339, r.Published)
	start, sErr := time.Parse(time.RFC3339, deref(slot.StartedAt))
	end, eErr := time.Parse(time.RFC3339, deref(slot.CompletedAt))
	if mErr != nil || pErr != nil || sErr != nil || eErr != nil || publishAt.Before(mergeAt) || end.Before(start) {
		return nil
	}
	if start.Before(mergeAt) {
		start = mergeAt
	}
	if end.After(publishAt) {
		end = publishAt
	}
	return ptr(max(0, end.Sub(start).Milliseconds()))
}
