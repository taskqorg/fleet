package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func init() {
	op("delivery_test_report", deliveryTestReport)
}

func deliveryTestReport(q *Request, request *contract.DeliveryTestReportRequest) (contract.DeliveryTestReportReply, error) {
	var out contract.DeliveryTestReportReply
	if err := deliveryMay(q); err != nil {
		return out, err
	}
	group, stream := deref(request.Group), deref(request.Stream)
	if request.Run <= 0 || request.Attempt <= 0 || request.Job != nil && *request.Job <= 0 ||
		(group != "" || stream != "") && (!ciTestGroup.MatchString(group) || !ciTestShard.MatchString(stream)) {
		return out, fail(400, "Positive run and attempt and, when supplied, a positive job and valid stream and group are required")
	}
	rows, err := q.db().DeliveryTestRead(q.ctx(), db.DeliveryTestReadParams{
		RunID: request.Run, Attempt: request.Attempt, JobID: request.Job, IncludeDetails: group != "",
	})
	if err != nil {
		return out, err
	}
	if len(rows) == 0 {
		out.State = "missing"
		return out, nil
	}
	if len(rows) != 1 {
		out.State = "ambiguous"
		return out, nil
	}
	row := rows[0]
	job := row.JobID
	out.State, out.SourceRun, out.SourceAttempt = row.State, row.SourceRunID, row.SourceAttempt
	out.Conclusion = optStr(row.Conclusion)
	out.Job = &job
	out.Url = ptr(fmt.Sprintf("https://github.com/%s/%s/actions/runs/%d/job/%d", ciOwner, ciRepo, request.Run, job))
	if len(row.Summary) == 0 {
		return out, nil
	}
	var summary ciTestSummary
	if err := json.Unmarshal(row.Summary, &summary); err != nil {
		return out, err
	}
	out.Compile, out.Execution = summary.Compile, summary.Execution
	var histories []ciTestSummary // nil when this report is not compared: its answer has no sample counts
	if row.State == "complete" && row.Runner != "" {
		previous, err := q.db().DeliveryTestBaseline(q.ctx(), db.DeliveryTestBaselineParams{
			Runner: row.Runner, Event: row.Event, CompletedAt: row.CompletedAt, RunID: request.Run,
		})
		if err != nil {
			return out, err
		}
		histories = make([]ciTestSummary, 0, len(previous))
		for _, raw := range previous {
			var prior ciTestSummary
			if err := json.Unmarshal(raw, &prior); err != nil {
				return out, err
			}
			histories = append(histories, prior)
		}
	}
	out.Tests, out.Increases = compareCITestSummary(summary, histories)
	out.Phases = compareCITestPhases(summary, histories)
	for _, phase := range out.Phases {
		if valueOr(phase.Delta) > 0 && (out.LeadingPhase == nil || *phase.Delta > *out.LeadingPhase.Delta) {
			out.LeadingPhase = &phase
		}
	}
	if group == "" || len(row.Details) == 0 {
		return out, nil
	}
	report, err := readCITestReport(row.Details)
	if err != nil {
		return out, err
	}
	out.GroupSamples = ciTestGroupSamples(report, stream, group)
	var from, to *time.Time
	if out.LeadingPhase != nil {
		switch out.LeadingPhase.Phase {
		case "wait":
			from, to = summary.JobCreated, summary.JobStarted
		case "preparation":
			from, to = summary.JobStarted, report.CompileStart
		case "compile":
			from, to = report.CompileStart, report.TestStart
		case "execution":
			from, to = report.TestStart, report.TestEnd
		case "remaining":
			from, to = report.TestEnd, &row.CompletedAt
		}
	}
	out.GroupTiming = ciTestGroupTiming(report, stream, group, from, to)
	return out, nil
}

func compareCITestSummary(current ciTestSummary, history []ciTestSummary) ([]contract.DeliveryTestComparison, []contract.DeliveryTestComparison) {
	type testKey struct{ pkg, test string }
	byTest := map[testKey][]float64{}
	for _, test := range current.Tests {
		byTest[testKey{test.Pkg, test.Name}] = nil
	}
	seen := map[testKey]bool{}
	for _, summary := range history {
		for _, test := range summary.Tests {
			key := testKey{test.Pkg, test.Name}
			if past, ok := byTest[key]; ok {
				seen[key] = true
				if len(past) < 12 && test.Outcome == "pass" && test.Elapsed != nil {
					byTest[key] = append(past, *test.Elapsed)
				}
			}
		}
	}
	tests := make([]contract.DeliveryTestComparison, 0, len(current.Tests))
	var growth []contract.DeliveryTestComparison
	for _, test := range current.Tests {
		key := testKey{test.Pkg, test.Name}
		past := byTest[key]
		row := contract.DeliveryTestComparison{
			Package: test.Pkg, Test: test.Name, Repeat: int64(test.Repeat), Stream: test.Stream, Group: test.Group,
			Outcome: test.Outcome, Now: test.Elapsed, Samples: ciTestSampleCount(past, history),
		}
		if len(history) != 0 && !seen[key] {
			row.NewToHistory = ptr(true)
		}
		if len(past) >= 5 && test.Elapsed != nil && test.Outcome == "pass" {
			median := ciTestMedian(past)
			delta := *test.Elapsed - median
			row.Median, row.Delta = &median, &delta
			if *test.Elapsed >= 2*median && delta >= 5 {
				growth = append(growth, row)
			}
		}
		tests = append(tests, row)
	}
	slices.SortStableFunc(growth, func(a, b contract.DeliveryTestComparison) int { return cmp.Compare(*b.Delta, *a.Delta) })
	separated := map[testKey]bool{}
	top := make([]contract.DeliveryTestComparison, 0, 3)
	for _, row := range growth {
		key := testKey{row.Package, row.Test}
		if !separated[key] {
			top = append(top, row)
			separated[key] = true
		}
		if len(top) == 3 {
			break
		}
	}
	return tests, top
}

func ciTestSampleCount(values []float64, history []ciTestSummary) *int64 {
	if history == nil {
		return nil
	}
	return ptr(int64(len(values)))
}

func ciTestMedian(values []float64) float64 {
	slices.Sort(values)
	return (values[len(values)/2] + values[(len(values)-1)/2]) / 2
}

func compareCITestPhases(current ciTestSummary, history []ciTestSummary) []contract.DeliveryTestPhase {
	phases := []struct {
		name string
		read func(ciTestSummary) *float64
	}{
		{"wait", func(s ciTestSummary) *float64 { return s.Wait }},
		{"preparation", func(s ciTestSummary) *float64 { return s.Preparation }},
		{"compile", func(s ciTestSummary) *float64 { return s.Compile }},
		{"execution", func(s ciTestSummary) *float64 { return s.Execution }},
		{"remaining", func(s ciTestSummary) *float64 { return s.Remaining }},
	}
	result := make([]contract.DeliveryTestPhase, 0, len(phases))
	for _, phase := range phases {
		var values []float64
		for _, prior := range history {
			if value := phase.read(prior); value != nil {
				values = append(values, *value)
				if len(values) == 12 {
					break
				}
			}
		}
		row := contract.DeliveryTestPhase{Phase: phase.name, Samples: ciTestSampleCount(values, history), Now: phase.read(current)}
		if row.Now != nil && len(values) >= 5 {
			median := ciTestMedian(values)
			row.Median, row.Delta = &median, ptr(*row.Now-median)
		}
		result = append(result, row)
	}
	return result
}

func ciTestGroupTiming(report ciTestReport, shard, group string, from, to *time.Time) *contract.DeliveryTestGroupTiming {
	var first, last, elsewhere *time.Time
	complete := report.State == "complete"
	for _, stream := range report.Streams {
		if stream.Cached {
			continue
		}
		for _, sample := range slices.Concat(stream.Tests, stream.Subtests) {
			if sample.End == nil {
				complete = false
			}
			if stream.Shard != shard || sample.Group != group {
				if sample.End != nil && (elsewhere == nil || sample.End.After(*elsewhere)) {
					elsewhere = sample.End
				}
				continue
			}
			if sample.Start == nil || sample.End == nil {
				return nil
			}
			if first == nil || sample.Start.Before(*first) {
				first = sample.Start
			}
			if last == nil || sample.End.After(*last) {
				last = sample.End
			}
		}
	}
	if first == nil || last == nil {
		return nil
	}
	timing := &contract.DeliveryTestGroupTiming{
		Start: ptr(first.UTC().Format(time.RFC3339Nano)), End: ptr(last.UTC().Format(time.RFC3339Nano)),
	}
	if complete && (elsewhere == nil || last.After(*elsewhere)) {
		timing.LastToFinish = ptr(true)
	}
	if from != nil && to != nil && !to.Before(*from) {
		left, right := *first, *last
		if from.After(left) {
			left = *from
		}
		if to.Before(right) {
			right = *to
		}
		timing.Overlap = ptr(max(0, right.Sub(left).Seconds()))
	}
	return timing
}

func ciTestGroupSamples(report ciTestReport, shard, group string) []contract.DeliveryTestGroupSample {
	stamp := func(t *time.Time) *string {
		if t == nil {
			return nil
		}
		return ptr(t.UTC().Format(time.RFC3339Nano))
	}
	var result []contract.DeliveryTestGroupSample
	for _, stream := range report.Streams {
		if stream.Shard != shard {
			continue
		}
		included := make(map[int]bool)
		// The report validates that each parent precedes its children.
		for _, sample := range slices.Concat(stream.Tests, stream.Subtests) {
			if sample.Group != group && (sample.Parent == nil || !included[*sample.Parent]) {
				continue
			}
			included[sample.ID] = true
			row := contract.DeliveryTestGroupSample{
				Id: int64(sample.ID), Group: sample.Group, Repeat: int64(sample.Repeat), Outcome: sample.Outcome,
				Start: stamp(sample.Start), End: stamp(sample.End), Elapsed: sample.Elapsed,
			}
			if sample.Name != "" {
				row.Test = &sample.Name
			}
			if sample.Parent != nil {
				row.Parent = ptr(int64(*sample.Parent))
			}
			for _, pause := range sample.Pauses {
				row.Pauses = append(row.Pauses, contract.DeliveryTestInterval{Pause: stamp(pause.Pause), Cont: stamp(pause.Cont)})
			}
			result = append(result, row)
		}
	}
	return result
}
