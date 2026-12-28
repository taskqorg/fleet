package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"slices"
	"time"

	"fleet/coordinator/db"
)

// problemEvidence names, for each source, the fields of a Problem's data that make a return new evidence. A source
// without a list is not known: each of its returns counts as new.
var problemEvidence = map[string][]string{
	"rules":         {"executionId", "questionIds"},
	"task-recovery": {"executionId", "sessionId", "code", "reasonCode", "reason", "rootReason"},
}

func sameEvidence(source string, before, after []byte) bool {
	fields, known := problemEvidence[source]
	var a, b map[string]json.RawMessage
	if !known || json.Unmarshal(before, &a) != nil || json.Unmarshal(after, &b) != nil {
		return false
	}
	if source == "task-recovery" && firstString(
		rawText(a["reasonCode"]), rawText(a["reason"]), rawText(a["rootReason"]), rawText(a["code"]),
	) == "" {
		return false
	}
	return !slices.ContainsFunc(fields, func(f string) bool { return !bytes.Equal(a[f], b[f]) })
}

// Read clearing history once per pending kind, outside the write transaction.
func (a *App) decidePendingFilters(ctx context.Context) error {
	var due []db.ProblemFilterPendingRow
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		rows, err := q.db().ProblemFilterPending(q.ctx())
		if err != nil {
			return err
		}
		usual := map[string]float64{}
		for _, p := range rows {
			if _, read := usual[p.Kind]; !read {
				history, err := q.db().ProblemTypicalClear(q.ctx(), p.Kind)
				if err != nil {
					return err
				}
				usual[p.Kind] = history.Seconds
			}
			seconds := usual[p.Kind]
			if math.IsInf(seconds, 1) || time.Since(p.PhaseAt).Seconds() >= seconds {
				due = append(due, p)
			}
		}
		return nil
	}); err != nil || len(due) == 0 {
		return err
	}
	return a.store.Write(ctx, nil, nil, func(q *Request) error {
		for _, p := range due {
			if err := q.db().ProblemFilterRelease(q.ctx(), db.ProblemFilterReleaseParams{ID: p.ID, Reopened: p.Reopened}); err != nil {
				return err
			}
		}
		afterCommit(q, a.wakeBots)
		return nil
	})
}

func problemWakeFamilies(q *Request, ids []string) (map[string]db.ProblemWakeFamiliesRow, error) {
	rows, err := q.db().ProblemWakeFamilies(q.ctx(), ids)
	families := make(map[string]db.ProblemWakeFamiliesRow, len(rows))
	for _, p := range rows {
		families[p.ID] = p
	}
	return families, err
}
