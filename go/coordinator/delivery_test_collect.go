package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"fleet/coordinator/db"
)

const ciTestDownload = "delivery_ci_artifact"

var ciTestReuseSource = regexp.MustCompile(`^Reuse source https://github\.com/taskqorg/fleet/actions/runs/([1-9][0-9]*)/attempts/([1-9][0-9]*) \(tree [a-f0-9]{40}\)$`)

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "delivery-test-reports", 10*time.Minute, func(ctx context.Context) error {
			return collectCITestReports(ctx, a, time.Now().UTC())
		})
	})
}

func readCITestForge(ctx context.Context, a *App, dst any, tool string, args map[string]string) error {
	args["owner"], args["repo"] = ciOwner, ciRepo
	if tool == ciTestDownload {
		// Keep archive bytes out of the ordinary in-memory forge response cache.
		raw, err := readGitHubKeyed(ctx, a, ciProject, tool, args, 0)
		if err != nil {
			return err
		}
		return json.Unmarshal(raw, dst)
	}
	raw, err := githubReadKeyed(ctx, a, ciProject, tool, args)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func collectCITestReports(ctx context.Context, a *App, now time.Time) error {
	var have []db.DeliveryTestAttemptsRow
	since := now.AddDate(0, 0, -1)
	// GitHub allows reruns for 30 days and lists them under the original creation date.
	firstDay := now.AddDate(0, 0, -31).Truncate(24 * time.Hour)
	if err := a.store.Write(ctx, nil, nil, func(q *Request) (err error) {
		if err := q.db().DeliveryTestExpireSummaries(q.ctx(), now.AddDate(0, 0, -90)); err != nil {
			return err
		}
		if err := q.db().DeliveryTestExpireDetails(q.ctx(), now.AddDate(0, 0, -30)); err != nil {
			return err
		}
		have, err = q.db().DeliveryTestAttempts(q.ctx(), firstDay)
		return err
	}); err != nil {
		return err
	}
	seen := make(map[ciRunKey]string, len(have))
	for _, key := range have {
		seen[ciRunKey{key.RunID, key.Attempt}] = key.State
	}
	var failed error
	for day := now.Truncate(24 * time.Hour); !day.Before(firstDay); day = day.AddDate(0, 0, -1) {
		for _, event := range []string{"pull_request", "merge_group", "push", "workflow_dispatch"} {
			for page := 1; ; page++ {
				var response struct {
					Runs []struct {
						dhRun
						Pulls []struct {
							Number int64
						} `json:"pull_requests"`
					} `json:"workflow_runs"`
				}
				if err := readCITestForge(ctx, a, &response, "workflow_runs_day", map[string]string{
					"workflow": deliveryWorkflow, "event": event, "date": day.Format(time.DateOnly), "page": strconv.Itoa(page),
				}); err != nil {
					return errors.Join(failed, err)
				}
				for _, item := range response.Runs {
					run := item.dhRun
					if run.Status != "completed" || run.ID <= 0 {
						continue
					}
					updated, err := time.Parse(time.RFC3339, run.UpdatedAt)
					recent := !day.Before(since.Truncate(24*time.Hour)) || err != nil || !updated.Before(since)
					var pr *int64
					if len(item.Pulls) == 1 && item.Pulls[0].Number > 0 {
						pr = &item.Pulls[0].Number
					} else if run.Event == "merge_group" {
						pr = deliveryRunOf(run, nil).Pr
					}
					for attempt := run.Attempt; attempt > 0; attempt-- {
						key := ciRunKey{run.ID, attempt}
						switch seen[key] {
						case "":
							if !recent {
								continue
							}
						case "missing", "partial":
							// A later archive can replace an incomplete observation.
						default:
							continue
						}
						seen[key] = "visited"
						if err := collectCITestAttempt(ctx, a, run, attempt, pr); err != nil {
							if errors.Is(err, errNotGranted) || !providerPollRetryAt(err).IsZero() {
								return errors.Join(failed, err)
							}
							// Keep collecting other jobs after a bad archive or one unavailable read.
							if failed == nil {
								failed = err
							}
						}
					}
				}
				if len(response.Runs) < 100 {
					break
				}
			}
		}
	}
	return failed
}

func collectCITestAttempt(ctx context.Context, a *App, run dhRun, attempt int64, pr *int64) error {
	var response struct {
		Jobs []ciJob
	}
	keys := map[string]string{"run_id": strconv.FormatInt(run.ID, 10), "attempt": strconv.FormatInt(attempt, 10)}
	if err := readCITestForge(ctx, a, &response, "run_attempt_jobs", keys); err != nil {
		return err
	}
	for _, job := range response.Jobs {
		if job.Name != "go-test" || job.RunID != run.ID || job.ID <= 0 || job.Status != "completed" {
			continue
		}
		completed, err := time.Parse(time.RFC3339, deref(job.CompletedAt))
		if err != nil {
			continue
		}
		runner, _ := ciRunner(job)
		row := db.DeliveryTestPutParams{
			RunID: run.ID, Attempt: attempt, JobID: job.ID, Head: run.HeadSHA, PrNumber: pr, Event: run.Event,
			Runner: runner, Conclusion: deref(job.Conclusion), CompletedAt: completed, State: "missing",
		}
		var upload, reused bool
		for _, step := range job.Steps {
			upload = upload || step.Name == "Upload go-test telemetry"
			reused = reused || step.Name == ciReuseStep && step.Conclusion == "success"
			if match := ciTestReuseSource.FindStringSubmatch(step.Name); match != nil && step.Conclusion == "success" {
				source, e1 := strconv.ParseInt(match[1], 10, 64)
				sourceAttempt, e2 := strconv.ParseInt(match[2], 10, 64)
				if e1 == nil && e2 == nil {
					row.SourceRunID, row.SourceAttempt = &source, &sourceAttempt
				}
			}
		}
		switch {
		case reused:
			row.State = "reused"
		case row.Conclusion == "cancelled":
			row.State = "cancelled"
		}
		if upload && !reused {
			keys["job_id"], keys["kind"] = strconv.FormatInt(job.ID, 10), "go-test"
			var artifact ciTestArtifact
			if err := readCITestForge(ctx, a, &artifact, ciTestDownload, keys); err != nil {
				return err
			}
			if artifact.State != "missing" {
				if artifact.Run != run.ID || artifact.Attempt != attempt || artifact.Job != job.ID ||
					artifact.Head != run.HeadSHA || artifact.Event != run.Event || artifact.Artifact <= 0 ||
					artifact.Name != "fleet-go-tests-"+keys["attempt"] {
					return fmt.Errorf("CI report identity does not match the observed run, attempt and job")
				}
				report, compressed, err := decodeCITestReport(artifact)
				if err != nil {
					return err
				}
				if row.State != "cancelled" {
					row.State = report.State
				}
				row.ArtifactID, row.ArchiveDigest = &artifact.Artifact, &artifact.SHA256
				row.CompressedReport = compressed
				row.Summary = jsonBytes(report.summary())
			}
		} else if row.State == "missing" {
			// Legacy attempts have no upload step and cannot acquire telemetry later.
			continue
		}
		return a.store.Write(ctx, nil, nil, func(q *Request) error {
			return q.db().DeliveryTestPut(q.ctx(), row)
		})
	}
	return nil
}

type ciTestTiming struct {
	Pkg, Name, Outcome, Stream, Group string
	Repeat                            int
	Elapsed                           *float64
}

type ciTestSummary struct {
	Compile, Execution *float64
	Tests              []ciTestTiming
}

func (r ciTestReport) summary() ciTestSummary {
	tests := []ciTestTiming{}
	for _, stream := range r.Streams {
		if stream.Cached {
			continue
		}
		for _, test := range stream.Tests {
			tests = append(tests, ciTestTiming{stream.Pkg, test.Name, test.Outcome, stream.Shard, test.Group, test.Repeat, test.Elapsed})
		}
	}
	return ciTestSummary{r.Compile, r.Execution, tests}
}
