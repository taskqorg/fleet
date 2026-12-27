package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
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
	if request.Run <= 0 || request.Attempt <= 0 || request.Job <= 0 ||
		(group != "" || stream != "") && (!ciTestGroup.MatchString(group) || !ciTestShard.MatchString(stream)) {
		return out, fail(400, "Positive CI identity and a valid stream and group are required")
	}
	row, err := q.db().DeliveryTestRead(q.ctx(), db.DeliveryTestReadParams{
		RunID: request.Run, Attempt: request.Attempt, JobID: request.Job, IncludeDetails: group != "",
	})
	if errors.Is(err, pgx.ErrNoRows) {
		out.State = "missing"
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.State, out.SourceRun, out.SourceAttempt = row.State, row.SourceRunID, row.SourceAttempt
	out.Url = ptr(fmt.Sprintf("https://github.com/%s/%s/actions/runs/%d/job/%d", ciOwner, ciRepo, request.Run, request.Job))
	if len(row.Summary) == 0 {
		return out, nil
	}
	var summary ciTestSummary
	if err := json.Unmarshal(row.Summary, &summary); err != nil {
		return out, err
	}
	out.Compile, out.Execution = summary.Compile, summary.Execution
	var histories [][]byte
	if row.State == "complete" && row.Runner != "" {
		histories, err = q.db().DeliveryTestBaseline(q.ctx(), db.DeliveryTestBaselineParams{
			Runner: row.Runner, Event: row.Event, CompletedAt: row.CompletedAt, RunID: request.Run,
		})
		if err != nil {
			return out, err
		}
	}
	out.Tests, out.Increases, err = compareCITestSummary(summary, histories)
	if err != nil || group == "" || len(row.Details) == 0 {
		return out, err
	}
	report, err := readCITestReport(row.Details)
	if err != nil {
		return out, err
	}
	out.GroupSamples = ciTestGroupSamples(report, stream, group)
	return out, nil
}

func compareCITestSummary(current ciTestSummary, history [][]byte) ([]contract.DeliveryTestComparison, []contract.DeliveryTestComparison, error) {
	type testKey struct{ pkg, test string }
	byTest := map[testKey][]float64{}
	for _, test := range current.Tests {
		byTest[testKey{test.Pkg, test.Name}] = nil
	}
	for _, raw := range history {
		var summary ciTestSummary
		if err := json.Unmarshal(raw, &summary); err != nil {
			return nil, nil, err
		}
		for _, test := range summary.Tests {
			key := testKey{test.Pkg, test.Name}
			if past, ok := byTest[key]; ok && len(past) < 12 && test.Outcome == "pass" && test.Elapsed != nil {
				byTest[key] = append(past, *test.Elapsed)
			}
		}
	}
	tests := make([]contract.DeliveryTestComparison, 0, len(current.Tests))
	var growth []contract.DeliveryTestComparison
	for _, test := range current.Tests {
		past := byTest[testKey{test.Pkg, test.Name}]
		row := contract.DeliveryTestComparison{
			Package: test.Pkg, Test: test.Name, Repeat: int64(test.Repeat), Stream: test.Stream, Group: test.Group,
			Outcome: test.Outcome, Now: test.Elapsed, Samples: int64(len(past)),
		}
		if len(past) >= 5 && test.Elapsed != nil && test.Outcome == "pass" {
			slices.Sort(past)
			median := (past[len(past)/2] + past[(len(past)-1)/2]) / 2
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
	return tests, top, nil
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
