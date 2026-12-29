package main

import (
	"errors"
	"slices"
	"strconv"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

const liveDeliveryBucket = 6 * time.Hour
const liveDeliveryBuckets = 26 * 4
const liveDeliveryBaselineN = 12

// liveDeliveryRead: how far before its end an hourly window reads. Both ranges read the same records, so a common hour has
// the same baseline in both; 7 days before the longer range hold the 12 earlier measurements (at most 2.6 days so far).
const liveDeliveryRead = 14 * 24 * time.Hour
const liveDeliveryBaselineVersion = "prior-12-v1"

func init() { op("live_delivery_history", liveDeliveryHistory) }

type liveDeliverySample struct {
	at             time.Time
	ms             int64
	pr             int64
	runID, attempt int64
	runURL         string
	job            *contract.DeliveryJob
}

func liveDeliveryHistory(q *Request, req *contract.LiveDeliveryHistoryRequest) (contract.LiveDeliveryHistoryReply, error) {
	out := contract.LiveDeliveryHistoryReply{}
	priorBaseline := req.SeriesVersion != nil
	allProjects := req.ProjectIds == nil || !priorBaseline && len(req.ProjectIds) == 0
	inScope := (allProjects || slices.Contains(req.ProjectIds, ciProject)) && !slices.Contains(req.ExcludeProjectIds, ciProject) &&
		(q.seriesProjects == nil || slices.Contains(q.seriesProjects, ciProject))
	if inScope {
		if err := deliveryMay(q); err != nil {
			return out, err
		}
		// Fleet is the only source project for this history. The selection can include retired peers.
		scope, err := analyticsFocusScope(q, []string{ciProject}, req.ExcludeProjectIds)
		if err != nil {
			return out, err
		}
		inScope = !slices.Contains(scope.ExcludeProjectIds, ciProject)
	}
	if !inScope && !priorBaseline {
		return out, fail(404, "Unknown project")
	}
	if priorBaseline && (*req.SeriesVersion != 1 || req.Hours == nil || req.ToMs == nil) {
		return out, fail(400, "seriesVersion must be 1 and requires hours and toMs")
	}
	now := time.Now().UTC()
	bucket, buckets := liveDeliveryBucket, liveDeliveryBuckets
	from := now.Truncate(bucket).Add(-time.Duration(buckets-1) * bucket)
	since := from.Add(-24 * time.Hour) // a pull request's CI can end after its merge
	if req.Hours != nil || req.ToMs != nil {
		hours, to := valueOr(req.Hours), time.UnixMilli(valueOr(req.ToMs)).UTC()
		if (hours != 24 && hours != 168) || req.ToMs == nil || !to.Equal(to.Truncate(time.Hour)) || to.After(now) || to.Year() < 1 {
			return out, fail(400, "hours must be 24 or 168 and toMs must end a complete UTC hour")
		}
		bucket, buckets = time.Hour, int(hours)
		from, now = to.Add(-time.Duration(buckets)*bucket), to
		since = to.Add(-liveDeliveryRead)
	}
	if !inScope {
		out = liveDeliveryWindowReply(from, bucket, buckets)
		out.Coverage = &contract.LiveDeliveryCoverage{ProjectIds: []string{}}
		return out, nil
	}
	state, err := q.db().LiveDeliveryHistoryCoverage(q.ctx(), ciProject)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	prs, err := q.db().LiveDeliveryPrPayloads(q.ctx(), db.LiveDeliveryPrPayloadsParams{ProjectID: ciProject, Since: since.Format(time.RFC3339)})
	if err != nil {
		return out, err
	}
	runs, err := q.db().LiveDeliveryRunPayloads(q.ctx(), db.LiveDeliveryRunPayloadsParams{ProjectID: ciProject, Since: since.Format(time.RFC3339)})
	if err != nil {
		return out, err
	}
	out = aggregateLiveDelivery(decodeDeliveryRecords[contract.DeliveryPr](prs), decodeDeliveryRecords[contract.DeliveryRun](runs), from, now, bucket, buckets, priorBaseline)
	out.Repo = ciOwner + "/" + ciRepo
	out.Checks = ciChecksIn(from, bucket, buckets)
	if priorBaseline {
		out.Coverage = &contract.LiveDeliveryCoverage{ProjectIds: []string{ciProject}}
	}
	numbers := make([]string, 0, len(out.Subjects))
	for number := range out.Subjects {
		numbers = append(numbers, number)
	}
	if len(numbers) > 0 {
		links, err := q.db().LiveDeliveryTaskLinks(q.ctx(), db.LiveDeliveryTaskLinksParams{
			ProjectID: ciProject, PublishingTarget: "publishing:" + out.Repo, Numbers: numbers,
		})
		if err != nil {
			return out, err
		}
		for _, link := range links {
			subject := out.Subjects[link.Number]
			subject.TaskCode, subject.TaskTitle = optStr(link.Code), optStr(link.Title)
			out.Subjects[link.Number] = subject
		}
	}
	out.BackfilledFrom, out.InstallsFrom = optStr(state.BackfilledFrom), optStr(state.InstallsFrom)
	out.RefreshedAt, out.Problem = optStr(state.RefreshedAt), optStr(state.Problem)
	return out, nil
}

// queuePeakRun uses the pull request's retained queue completion and explicit PR links. If more
// than one eligible attempt completed then, only a unique match to the merged SHA disambiguates them.
func queuePeakRun(p contract.DeliveryPr, runs []contract.DeliveryRun) *contract.DeliveryRun {
	var matches, exact []contract.DeliveryRun
	for _, r := range runs {
		if valueOr(r.Pr) != p.Number || r.Created > p.Merged || r.Conclusion != "success" ||
			r.Completed == nil || p.MqCiDone == nil || *r.Completed != *p.MqCiDone ||
			r.Attempt > 1 && (r.Started == nil || *r.Started > p.Merged) {
			continue
		}
		matches = append(matches, r)
		if p.MergeSha != "" && r.Sha == p.MergeSha {
			exact = append(exact, r)
		}
	}
	if len(exact) == 1 {
		return &exact[0]
	}
	if len(matches) == 1 {
		return &matches[0]
	}
	return nil
}

func longestQueueJob(jobs []contract.DeliveryJob) *contract.DeliveryJob {
	var longest *contract.DeliveryJob
	for _, job := range jobs {
		if job.Reused != nil && !*job.Reused && job.Conclusion == "success" && job.DurationMs > 0 &&
			(longest == nil || job.DurationMs > longest.DurationMs) {
			longest = &job
		}
	}
	return longest
}

func liveDeliverySamples(prs []contract.DeliveryPr, runs []contract.DeliveryRun) [5][]liveDeliverySample {
	var stages [5][]liveDeliverySample
	add := func(row int, at string, sample liveDeliverySample) {
		t, err := time.Parse(time.RFC3339, at)
		if err == nil && sample.ms >= 0 {
			sample.at = t
			stages[row] = append(stages[row], sample)
		}
	}
	byPR := map[int64][]contract.DeliveryRun{}
	for _, run := range runs {
		if run.Pr != nil {
			byPR[*run.Pr] = append(byPR[*run.Pr], run)
		}
		for _, job := range run.Jobs {
			if job.Reused != nil && !*job.Reused && job.Name == "go-test" && job.Conclusion == "success" && job.DurationMs > 0 {
				add(4, deref(run.Completed), liveDeliverySample{
					ms: job.DurationMs, pr: valueOr(run.Pr), runID: run.Id, attempt: run.Attempt, runURL: run.Url, job: &job,
				})
			}
		}
	}
	for _, p := range prs {
		if ms, ok := p.Durations["pr_ci"]; ok {
			add(0, deref(p.PrCiDone), liveDeliverySample{
				ms: ms, pr: p.Number, runID: valueOr(p.PrCiRunId), attempt: valueOr(p.PrCiAttempt), runURL: deref(p.PrCiUrl),
			})
		}
		if ms, ok := p.Durations["queue"]; ok {
			sample := liveDeliverySample{ms: ms, pr: p.Number}
			if run := queuePeakRun(p, byPR[p.Number]); run != nil {
				sample.runID, sample.attempt, sample.runURL = run.Id, run.Attempt, run.Url
				sample.job = longestQueueJob(run.Jobs)
			}
			add(1, deref(p.MqCiDone), sample)
		}
		if ms, ok := p.Durations["release"]; ok {
			add(2, deref(p.Released), liveDeliverySample{ms: ms, pr: p.Number})
		}
		if ms, ok := p.Durations["install"]; ok {
			add(3, p.Installed["coordinator"], liveDeliverySample{ms: ms, pr: p.Number})
		}
	}
	return stages
}

func liveDeliveryMedian(samples []liveDeliverySample) *float64 {
	if len(samples) == 0 {
		return nil
	}
	values := make([]int64, len(samples))
	for i, sample := range samples {
		values[i] = sample.ms
	}
	slices.Sort(values)
	middle := len(values) / 2
	value := float64(values[middle])
	if len(values)%2 == 0 {
		value = (float64(values[middle-1]) + value) / 2
	}
	return &value
}

func liveDeliveryWindowReply(from time.Time, bucket time.Duration, buckets int) contract.LiveDeliveryHistoryReply {
	return contract.LiveDeliveryHistoryReply{
		FromMs: from.UnixMilli(), BucketMs: bucket.Milliseconds(), Buckets: int64(buckets),
		Rows: []contract.LiveDeliveryStage{}, Paths: map[string][]contract.LiveDeliveryMarker{},
		Subjects: map[string]contract.LiveDeliverySubject{},
	}
}

func aggregateLiveDelivery(prs []contract.DeliveryPr, runs []contract.DeliveryRun, from, now time.Time, bucket time.Duration, buckets int, priorBaseline bool) contract.LiveDeliveryHistoryReply {
	out := liveDeliveryWindowReply(from, bucket, buckets)
	if priorBaseline {
		out.BaselineVersion = ptr(liveDeliveryBaselineVersion)
	}
	if bucket == time.Hour {
		// PRs in one release can share a timestamp. Use delivery_history's
		// event order for rolling medians and to pick the PR among equal peaks.
		sortDeliveryEvents(prs, runs)
	}
	samples := liveDeliverySamples(prs, runs)
	labels := [...]string{"PR checks", "Queue", "Release", "Install", "go-test"}
	peaks := map[int64]bool{}
	for row, series := range samples {
		slices.SortStableFunc(series, func(a, b liveDeliverySample) int { return a.at.Compare(b.at) })
		stage := contract.LiveDeliveryStage{Label: labels[row], Cells: []contract.LiveDeliveryCell{}}
		first, _ := slices.BinarySearchFunc(series, from, func(sample liveDeliverySample, boundary time.Time) int {
			return sample.at.Compare(boundary)
		})
		end := first
		for i := range buckets {
			start := end
			until := from.Add(time.Duration(i+1) * bucket)
			for end < len(series) && series[end].at.Before(until) && !series[end].at.After(now) {
				end++
			}
			if start == end {
				continue
			}
			peak := slices.MaxFunc(series[start:end], func(a, b liveDeliverySample) int {
				if a.ms == b.ms {
					return a.at.Compare(b.at)
				}
				if a.ms < b.ms {
					return -1
				}
				return 1
			})
			cell := contract.LiveDeliveryCell{
				Index: int64(i), N: int64(end - start), PeakMs: peak.ms, AtMs: peak.at.UnixMilli(),
			}
			if priorBaseline {
				// start is the first completion at or after this hour's start.
				cell.BaselineN = ptr(int64(min(start, liveDeliveryBaselineN)))
				if start >= liveDeliveryBaselineN {
					cell.MedianMs = liveDeliveryMedian(series[start-liveDeliveryBaselineN : start])
					threshold := 3 * (*cell.MedianMs)
					cell.Spike = ptr(float64(peak.ms) >= threshold)
				}
			} else if end-first >= liveDeliveryBaselineN {
				cell.MedianMs = liveDeliveryMedian(series[end-liveDeliveryBaselineN : end])
			}
			if peak.pr > 0 {
				cell.Pr = ptr(peak.pr)
				peaks[peak.pr] = true
			}
			if peak.runID > 0 && peak.attempt > 0 {
				cell.RunId, cell.Attempt, cell.RunUrl = ptr(peak.runID), ptr(peak.attempt), optStr(peak.runURL)
			}
			if peak.job != nil {
				cell.Job, cell.JobMs = optStr(peak.job.Name), ptr(peak.job.DurationMs)
				// Older retained jobs use a zero default when timing was unavailable.
				if peak.job.WaitMs > 0 {
					cell.RunnerWaitMs = ptr(peak.job.WaitMs)
				}
			}
			stage.Cells = append(stage.Cells, cell)
		}
		samples[row] = series[first:end]
		if !priorBaseline {
			stage.BaselineMs = liveDeliveryMedian(samples[row])
		}
		out.Rows = append(out.Rows, stage)
	}
	for _, pr := range prs {
		if peaks[pr.Number] {
			out.Subjects[strconv.FormatInt(pr.Number, 10)] = contract.LiveDeliverySubject{Title: pr.Title, Url: pr.Url}
		}
		if priorBaseline {
			if flow, ok := liveDeliveryPrFlow(pr, from, now); ok {
				out.PrFlows = append(out.PrFlows, flow)
				key := strconv.FormatInt(pr.Number, 10)
				if _, exists := out.Subjects[key]; !exists {
					out.Subjects[key] = contract.LiveDeliverySubject{Title: pr.Title, Url: pr.Url}
				}
			}
		}
	}
	for row, series := range samples {
		for _, sample := range series {
			if !peaks[sample.pr] {
				continue
			}
			key := strconv.FormatInt(sample.pr, 10)
			marker := contract.LiveDeliveryMarker{Row: int64(row), Index: int64(sample.at.Sub(from) / bucket), ValueMs: sample.ms}
			out.Paths[key] = append(out.Paths[key], marker)
		}
	}
	return out
}

func liveDeliveryPrFlow(pr contract.DeliveryPr, from, now time.Time) (contract.LiveDeliveryPrFlow, bool) {
	parseMs := func(s string) (int64, bool) {
		if s == "" {
			return 0, false
		}
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return 0, false
		}
		return t.UnixMilli(), true
	}
	openedMs, ok := parseMs(pr.Opened)
	if !ok || openedMs >= now.UnixMilli() {
		return contract.LiveDeliveryPrFlow{}, false
	}
	flow := contract.LiveDeliveryPrFlow{Pr: pr.Number, OpenedMs: openedMs}
	if v, ok := parseMs(deref(pr.PrCiDone)); ok {
		flow.PrCiDoneMs = &v
	}
	if v, ok := parseMs(deref(pr.Enqueued)); ok {
		flow.EnqueuedMs = &v
	}
	if v, ok := parseMs(pr.Merged); ok {
		flow.MergedMs = &v
	}
	if v, ok := parseMs(deref(pr.Released)); ok {
		flow.ReleasedMs = &v
	}
	installedAt := pr.Installed["coordinator"]
	if installedAt == "" {
		installedAt = deref(pr.UiOnSite)
	}
	if v, ok := parseMs(installedAt); ok {
		flow.InstalledMs = &v
	}
	if pr.QueueRuns > 1 || (pr.PrCiRetried != nil && *pr.PrCiRetried) {
		flow.Retried = ptr(true)
	}
	if flow.InstalledMs != nil && *flow.InstalledMs <= from.UnixMilli() {
		return contract.LiveDeliveryPrFlow{}, false
	}
	if flow.ClosedMs != nil && *flow.ClosedMs <= from.UnixMilli() {
		return contract.LiveDeliveryPrFlow{}, false
	}
	return flow, true
}
