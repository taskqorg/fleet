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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	ciTestDownload  = "delivery_ci_artifact"
	ciTestWorkQueue = "delivery-test-attempt"
	ciTestPeriod    = 10 * time.Minute
	// Bound the two sources of forge traffic observed in P-5387 independently.
	ciTestHistoryPages   = 8
	ciTestAttemptsPerAge = 16
)

var ciTestEvents = []string{"pull_request", "merge_group", "push", "workflow_dispatch"}

var ciTestReuseSource = regexp.MustCompile(`^Reuse source https://github\.com/taskqorg/fleet/actions/runs/([1-9][0-9]*)/attempts/([1-9][0-9]*) \(tree [a-f0-9]{40}\)$`)

func init() {
	kitRegister(&kitQueue{
		Name: ciTestWorkQueue, Period: ciTestPeriod, Limit: 2 * ciTestAttemptsPerAge, Workers: 4,
		Due: ciTestWorkDue, Step: ciTestWorkStep,
		Retry: kitRetry{Table: "delivery_test_work", Key: "key",
			Guard: "NOT delivery_test_work.settled AND delivery_test_work.attempts=$5::int",
			Class: func(err error) string { return err.Error() }},
	})
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "delivery-test-reports", ciTestPeriod, func(ctx context.Context) error {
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

func ciTestRecentDay(now time.Time) time.Time {
	return now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
}

func collectCITestReports(ctx context.Context, a *App, now time.Time) error {
	today := now.UTC().Truncate(24 * time.Hour)
	recent := ciTestRecentDay(now)
	// GitHub allows reruns for 30 days and lists them under the original creation date.
	firstDay := today.AddDate(0, 0, -31)
	var scans []db.DeliveryTestScanBatchRow
	if err := a.store.Write(ctx, nil, nil, func(q *Request) error {
		d, c := q.db(), q.ctx()
		if err := d.DeliveryTestExpireSummaries(c, now.AddDate(0, 0, -90)); err != nil {
			return err
		}
		if err := d.DeliveryTestExpireDetails(c, now.AddDate(0, 0, -30)); err != nil {
			return err
		}
		if err := d.DeliveryTestWorkExpire(c, db.DeliveryTestWorkExpireParams{
			FirstDay: firstDay, ObservedBefore: now.AddDate(0, 0, -30),
		}); err != nil {
			return err
		}
		if err := d.DeliveryTestScanExpire(c, firstDay); err != nil {
			return err
		}
		if err := d.DeliveryTestScanSeed(c, db.DeliveryTestScanSeedParams{
			FirstDay: pgtype.Timestamptz{Time: firstDay, Valid: true},
			Today:    pgtype.Timestamptz{Time: today, Valid: true}, Events: ciTestEvents,
		}); err != nil {
			return err
		}
		var err error
		scans, err = d.DeliveryTestScanBatch(c, db.DeliveryTestScanBatchParams{
			FirstDay: recent, LastDay: today, BatchSize: int32(2 * len(ciTestEvents)),
		})
		if err != nil {
			return err
		}
		history, err := d.DeliveryTestScanBatch(c, db.DeliveryTestScanBatchParams{
			FirstDay: firstDay, LastDay: recent.AddDate(0, 0, -1), BatchSize: ciTestHistoryPages, ResumeOlderPages: true,
		})
		scans = append(scans, history...)
		return err
	}); err != nil {
		return err
	}
	var failed error
	for _, scan := range scans {
		if err := ctx.Err(); err != nil {
			return errors.Join(failed, err)
		}
		if err := collectCITestPage(ctx, a, now, scan); err != nil {
			failed = errors.Join(failed, fmt.Errorf("CI reports %s %s page %d: %w", scan.Day.UTC().Format(time.DateOnly), scan.Event, scan.Page, err))
			if errors.Is(err, errNotGranted) || !providerPollRetryAt(err).IsZero() {
				break
			}
		}
	}
	return failed
}

func collectCITestPage(ctx context.Context, a *App, now time.Time, scan db.DeliveryTestScanBatchRow) error {
	var response struct {
		Runs []struct {
			dhRun
			Pulls []struct {
				Number int64
			} `json:"pull_requests"`
		} `json:"workflow_runs"`
	}
	readErr := readCITestForge(ctx, a, &response, "workflow_runs_day", map[string]string{
		"workflow": deliveryWorkflow, "event": scan.Event, "date": scan.Day.UTC().Format(time.DateOnly), "page": strconv.Itoa(int(scan.Page)),
	})
	if readErr == nil && response.Runs == nil {
		readErr = fmt.Errorf("CI workflow runs response has no runs list")
	}
	if ctx.Err() != nil || errors.Is(readErr, errNotGranted) || !providerPollRetryAt(readErr).IsZero() {
		return errors.Join(readErr, ctx.Err())
	}
	next := scan.Page
	if readErr == nil {
		next = 1
		if len(response.Runs) == 100 {
			next = scan.Page + 1
		}
	}
	storeErr := a.store.Write(ctx, nil, nil, func(q *Request) error {
		if readErr == nil {
			for _, item := range response.Runs {
				run := item.dhRun
				if run.Status != "completed" || run.ID <= 0 {
					continue
				}
				var pr *int64
				if len(item.Pulls) == 1 && item.Pulls[0].Number > 0 {
					pr = &item.Pulls[0].Number
				} else if run.Event == "merge_group" {
					pr = deliveryRunOf(run, nil).Pr
				}
				for attempt := run.Attempt; attempt > 0; attempt-- {
					key := fmt.Sprintf("%d/%d", run.ID, attempt)
					if err := q.db().DeliveryTestWorkAdd(q.ctx(), db.DeliveryTestWorkAddParams{
						Key: key, Day: scan.Day, ObservedAt: now, Run: jsonBytes(run), Attempt: attempt, PrNumber: pr, RunID: run.ID,
					}); err != nil {
						return err
					}
				}
			}
		}
		// A failed page keeps its position but yields to other dates in the rotation.
		return q.db().DeliveryTestScanAdvance(q.ctx(), db.DeliveryTestScanAdvanceParams{
			ScanDay: scan.Day, ScanEvent: scan.Event, PreviousPage: scan.Page, NextPage: next, ObservedAt: &now,
		})
	})
	return errors.Join(readErr, storeErr)
}

func ciTestWorkDue(q *Request, now time.Time, limit int) ([]*kitClaim, error) {
	var claims []*kitClaim
	for _, recent := range []bool{true, false} {
		rows, err := q.db().DeliveryTestWorkDue(q.ctx(), db.DeliveryTestWorkDueParams{
			DueAt: &now, RecentDay: ciTestRecentDay(now), Recent: recent, BatchSize: int32(limit / 2),
		})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			claims = append(claims, &kitClaim{Key: row.Key, Attempts: int(row.Attempts), Guard: []any{row.Attempts}})
		}
	}
	return claims, nil
}

type ciTestAttemptResult struct {
	row *db.DeliveryTestPutParams
	err error
}

func ciTestWorkStep(q *Request, now time.Time, claim *kitClaim) error {
	work, err := q.db().DeliveryTestWorkGet(q.ctx(), db.DeliveryTestWorkGetParams{Key: claim.Key, DueAt: &now})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || work.Attempts != int32(claim.Attempts) {
		return err
	}
	if result, ok := claim.Result.(ciTestAttemptResult); ok {
		if result.err != nil {
			return result.err
		}
		if result.row != nil {
			if err := q.db().DeliveryTestPut(q.ctx(), *result.row); err != nil {
				return err
			}
			if result.row.State == "missing" || result.row.State == "partial" {
				return kitSchedule(q, ciTestWorkQueue, claim.Key, now.Add(ciTestPeriod))
			}
		}
		return q.db().DeliveryTestWorkSettle(q.ctx(), claim.Key)
	}
	var run dhRun
	if err := json.Unmarshal(work.Run, &run); err != nil {
		return err
	}
	a := q.app
	claim.Call = func(ctx context.Context) any {
		row, err := collectCITestAttempt(ctx, a, run, work.Attempt, work.PrNumber)
		return ciTestAttemptResult{row, err}
	}
	return nil
}

func collectCITestAttempt(ctx context.Context, a *App, run dhRun, attempt int64, pr *int64) (*db.DeliveryTestPutParams, error) {
	var response struct {
		Jobs       []ciJob
		TotalCount int `json:"total_count"`
	}
	keys := map[string]string{"run_id": strconv.FormatInt(run.ID, 10), "attempt": strconv.FormatInt(attempt, 10)}
	if err := readCITestForge(ctx, a, &response, "run_attempt_jobs", keys); err != nil {
		return nil, err
	}
	if response.Jobs == nil {
		return nil, fmt.Errorf("CI report attempt jobs response has no jobs list")
	}
	if response.TotalCount > len(response.Jobs) {
		return nil, fmt.Errorf("CI report attempt jobs list is truncated")
	}
	var found bool
	for _, job := range response.Jobs {
		if job.Name != "go-test" {
			continue
		}
		if found {
			return nil, fmt.Errorf("CI report attempt has more than one go-test job")
		}
		found = true
	}
	for _, job := range response.Jobs {
		if job.Name != "go-test" {
			continue
		}
		if job.RunID != run.ID || job.ID <= 0 || job.Status != "completed" {
			return nil, fmt.Errorf("CI report go-test job is not confirmed complete for this run")
		}
		completed, err := time.Parse(time.RFC3339, deref(job.CompletedAt))
		if err != nil {
			return nil, fmt.Errorf("CI report go-test completion: %w", err)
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
				return nil, err
			}
			if artifact.State != "missing" {
				if artifact.Run != run.ID || artifact.Attempt != attempt || artifact.Job != job.ID ||
					artifact.Head != run.HeadSHA || artifact.Event != run.Event || artifact.Artifact <= 0 ||
					artifact.Name != "fleet-go-tests-"+keys["attempt"] {
					return nil, fmt.Errorf("CI report identity does not match the observed run, attempt and job")
				}
				report, compressed, err := decodeCITestReport(artifact)
				if err != nil {
					return nil, err
				}
				if row.State != "cancelled" {
					row.State = report.State
				}
				row.ArtifactID, row.ArchiveDigest = &artifact.Artifact, &artifact.SHA256
				row.CompressedReport = compressed
				row.Summary = jsonBytes(report.summary(job))
			}
		} else if row.State == "missing" {
			if job.Steps == nil && row.Conclusion != "skipped" {
				return nil, fmt.Errorf("CI report go-test steps are unavailable")
			}
			// Legacy attempts have no upload step and cannot acquire telemetry later.
			continue
		}
		return &row, nil
	}
	return nil, nil
}

type ciTestTiming struct {
	Pkg, Name, Outcome, Stream, Group string
	Repeat                            int
	Elapsed                           *float64
}

type ciTestSummary struct {
	Compile, Execution *float64
	Wait               *float64   `json:",omitempty"`
	Preparation        *float64   `json:",omitempty"`
	Remaining          *float64   `json:",omitempty"`
	JobCreated         *time.Time `json:",omitempty"`
	JobStarted         *time.Time `json:",omitempty"`
	Tests              []ciTestTiming
}

func (r ciTestReport) summary(job ciJob) ciTestSummary {
	tests := []ciTestTiming{}
	for _, stream := range r.Streams {
		if stream.Cached {
			continue
		}
		for _, test := range stream.Tests {
			tests = append(tests, ciTestTiming{stream.Pkg, test.Name, test.Outcome, stream.Shard, test.Group, test.Repeat, test.Elapsed})
		}
	}
	out := ciTestSummary{Compile: r.Compile, Execution: r.Execution, Tests: tests}
	if ms := msBetween(&job.CreatedAt, &job.StartedAt); ms != nil {
		out.Wait = ptr(float64(*ms) / 1000)
		created, _ := time.Parse(time.RFC3339, job.CreatedAt)
		out.JobCreated = &created
	}
	start, startErr := time.Parse(time.RFC3339, job.StartedAt)
	end, endErr := time.Parse(time.RFC3339, deref(job.CompletedAt))
	if startErr == nil {
		out.JobStarted = &start
	}
	insideJob := func(t *time.Time) bool {
		return startErr == nil && endErr == nil && t != nil && !t.Before(start) && !t.After(end)
	}
	if insideJob(r.CompileStart) {
		out.Preparation = ptr(r.CompileStart.Sub(start).Seconds())
	}
	if insideJob(r.TestEnd) {
		out.Remaining = ptr(end.Sub(*r.TestEnd).Seconds())
	}
	return out
}
