// A filter before the bot's wake, without effect (docs/designs/fleet-system-management.md, "Wake filter"): each signal
// that asks for a bot gets the decision the filter would take in the audit, and at its close what became of it.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

// What the filter would do with a signal.
const (
	filterWake   = "wake"        // the bot at once
	filterWait   = "wait"        // the bot only if the signal is still open at Until
	filterRepair = "repair-task" // the signal joins the one task that repairs it or its cause
	// filterPending: the decision needs the usual clearing time, which decidePendingFilters reads.
	filterPending = "pending"
)

// pendingFilterWindow: decidePendingFilters looks at the Problems seen this recently.
const pendingFilterWindow = time.Hour

// problemFilterDecision: the value of an audit row "wake-filter".
type problemFilterDecision struct {
	Would      string     `json:"would"`
	Until      *time.Time `json:"until,omitempty"`      // with wait
	NoEvidence bool       `json:"noEvidence,omitempty"` // a return that brought nothing new
}

// problemFilterResult: what became of the signal, in the audit row that its close adds.
type problemFilterResult struct {
	OpenSeconds int64  `json:"openSeconds"`
	Closed      string `json:"closed"`
}

// problemEvidence names, for each source, the fields of a Problem's data that make a return new evidence. A source
// without a list is not known: each of its returns counts as new.
var problemEvidence = map[string][]string{
	"rules":         {"executionId", "questionIds"},
	"task-recovery": {"executionId", "code"},
}

// recordWakeFilter records what the filter would do with a Problem that has just opened or returned (was, else nil).
func recordWakeFilter(q *Request, id string, was *db.Problem) error {
	_, err := unscoped(q, func() (struct{}, error) {
		p, err := q.db().ProblemGet(q.ctx(), id)
		if err != nil || p.WakeReason == nil {
			return struct{}{}, err // this opening asks for no bot
		}
		d, why, err := decideWakeFilter(q, p, was)
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, problemHistory(q, p.Seq, p.ProjectID, "wake-filter", nil, d, why)
	})
	return err
}

func decideWakeFilter(q *Request, p db.Problem, was *db.Problem) (problemFilterDecision, string, error) {
	d := problemFilterDecision{Would: filterWake}
	if p.Severity == string(contract.ProblemSeverityCritical) {
		return d, "critical", nil
	}
	if was != nil {
		if reason := deref(was.CloseReason); reason != "cleared" {
			return d, "back after a close as " + reason, nil
		}
		if d.NoEvidence = sameEvidence(p.Source, was.Data, p.Data); !d.NoEvidence {
			return d, "back with new evidence", nil
		}
		last, err := lastWakeFilter(q, p.Seq)
		if err != nil {
			return d, "", err
		}
		if last != nil && last.NoEvidence {
			d.Would = filterRepair
			return d, "back twice in a row without new evidence", nil
		}
	}
	d.Would = filterPending
	return d, "", nil
}

// decidePendingFilters takes the decisions that wait for the usual clearing time, read once for each kind. That read
// walks the whole history of a kind, 8 s in a receipt on 23 December 2026, so it runs in the problems-watch pass, under no lock.
func (a *App) decidePendingFilters(ctx context.Context) error {
	var pending []db.ProblemFilterPendingRow
	usual := map[string]db.ProblemTypicalClearRow{}
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		if pending, err = q.db().ProblemFilterPending(q.ctx(), tstz(time.Now().Add(-pendingFilterWindow))); err != nil {
			return err
		}
		for _, p := range pending {
			if _, read := usual[p.Kind]; !read {
				if usual[p.Kind], err = q.db().ProblemTypicalClear(q.ctx(), p.Kind); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil || len(pending) == 0 {
		return err
	}
	return a.store.Write(ctx, nil, nil, func(q *Request) error {
		for _, p := range pending {
			var d problemFilterDecision
			if err := json.Unmarshal(p.Value, &d); err != nil {
				return err
			}
			why := decideByUsual(&d, p.Kind, p.At, usual[p.Kind])
			if err := q.db().ProblemFilterDecide(q.ctx(), db.ProblemFilterDecideParams{ID: p.ID, Value: jsonBytes(d), Reason: why}); err != nil {
				return err
			}
		}
		return nil
	})
}

// decideByUsual decides about a signal that opened at opened by how long its kind usually stays open, and says why.
func decideByUsual(d *problemFilterDecision, kind string, opened time.Time, usual db.ProblemTypicalClearRow) string {
	d.Would = filterWake
	switch {
	case !usual.Known:
		return "no history of " + kind
	case math.IsInf(usual.Seconds, 1):
		return kind + " usually does not clear by itself"
	}
	wait := time.Duration(usual.Seconds * float64(time.Second))
	d.Would, d.Until = filterWait, new(opened.Add(wait).UTC().Truncate(time.Second))
	return fmt.Sprintf("%s usually clears by itself within %s", kind, wait.Round(time.Second))
}

func sameEvidence(source string, before, after []byte) bool {
	fields, known := problemEvidence[source]
	var a, b map[string]json.RawMessage
	if !known || json.Unmarshal(before, &a) != nil || json.Unmarshal(after, &b) != nil {
		return false
	}
	return !slices.ContainsFunc(fields, func(f string) bool { return !bytes.Equal(a[f], b[f]) })
}

func lastWakeFilter(q *Request, seq int64) (*problemFilterDecision, error) {
	row, err := q.db().ProblemFilterLast(q.ctx(), "problem:"+problemCode(seq))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var d problemFilterDecision
	_ = json.Unmarshal(row.Value, &d) // an unreadable decision counts as none: the record never fails the Problem
	return &d, nil
}

// recordWakeFilterResult adds, when a Problem closes, how long the signal really stayed open to the filter's decision.
func recordWakeFilterResult(q *Request, seq int64, projectID *string, reason string) error {
	row, err := q.db().ProblemFilterLast(q.ctx(), "problem:"+problemCode(seq))
	if errors.Is(err, pgx.ErrNoRows) || err == nil && row.Finished {
		return nil
	}
	if err != nil {
		return err
	}
	return problemHistory(q, seq, projectID, "wake-filter", json.RawMessage(row.Value),
		problemFilterResult{int64(time.Since(row.At).Seconds()), reason}, "")
}
