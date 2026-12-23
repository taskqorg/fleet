package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"fleet/contract"
)

// Snapshots and legacy close handoffs share an order within one executor
// process. A restart starts a new epoch, so it cannot certify an older close.
var journalObservationEpoch = newID()
var journalObservationPosition atomic.Int64

// stuckSpanReport: from this age the report names a span batch that alone does not get through.
const stuckSpanReport = 24 * time.Hour

// stuckSpanTries: how long it must have failed alone, so that one bad answer while a long backlog leaves is no report.
const stuckSpanTries = 10 * time.Minute

func outboxSnapshot(ctx context.Context, db *sql.DB) (*contract.OutboxSnapshot, error) {
	position := journalObservationPosition.Add(1)
	rows, err := db.QueryContext(ctx, `SELECT route, enqueued_at, attempts, last_error,
		CASE WHEN json_valid(body) THEN json_extract(body,'$.executionId') END,
		CASE WHEN route=? AND json_valid(body) THEN
			coalesce(json_extract(body,'$.status') IN ('completed','failed','stopped')
			OR json_type(body,'$.processClosed')='object',false) ELSE false END,
		CASE WHEN route=? AND json_valid(body) THEN json_extract(body,'$.processClosed.data') END,
		CASE WHEN route=? AND json_valid(body) THEN json_extract(body,'$.status') END
		FROM outbox WHERE `+outboxSpansOnceSQL+` ORDER BY rowid`, contract.RouteReceipts.Path, contract.RouteReceipts.Path, contract.RouteReceipts.Path, spansRoute, spansRoute)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	at := nowMs()
	out := &contract.OutboxSnapshot{
		JournalEpoch: &journalObservationEpoch, JournalPosition: &position, Executions: []contract.OutboxExecution{},
	}
	byExecution := map[string]contract.OutboxExecution{}
	for rows.Next() {
		var item contract.OutboxOldest
		var enqueued int64
		var lastError, execution, closeData, status sql.NullString
		var isTerminal bool
		if err := rows.Scan(&item.Route, &enqueued, &item.Attempts, &lastError, &execution, &isTerminal, &closeData, &status); err != nil {
			return nil, err
		}
		item.AgeMs = max(0, at-enqueued)
		if lastError.Valid {
			item.LastError = &lastError.String
		}
		// A backlog of span batches after an outage is not delayed: their age is how long the coordinator refuses them.
		if item.Route == spansRoute {
			since := spansRefusedSince()
			if since == 0 {
				continue
			}
			item.AgeMs = max(0, at-since)
		}
		if out.Oldest == nil || item.AgeMs > out.Oldest.AgeMs {
			out.Oldest = &item
		}
		if execution.Valid && execution.String != "" {
			id := execution.String
			ex := byExecution[id]
			ex.ExecutionId = id
			ex.Depth++
			ex.OldestAgeMs = max(ex.OldestAgeMs, item.AgeMs)
			ex.TerminalQueued = ex.TerminalQueued || isTerminal
			if closeData.Valid {
				ex.Close = processCloseObservation([]byte(closeData.String))
				if status.String == "unknown" {
					ex.Close.CleanupUnknown = new(true)
				}
			}
			byExecution[id] = ex
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if stuck := stuckSpans(func(h *hold) bool { return at-h.firstAt >= stuckSpanTries.Milliseconds() }); len(stuck) > 0 {
		// One span batch that fails while others are taken: after a day the report names it.
		item := contract.OutboxOldest{Route: spansRoute}
		var enqueued int64
		var id, lastError sql.NullString
		err := db.QueryRowContext(ctx, `SELECT enqueued_at, attempts, last_error, json_extract(body,'$.batchId') FROM outbox WHERE rowid=?`,
			stuck[0]).Scan(&enqueued, &item.Attempts, &lastError, &id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		item.AgeMs, item.LastError = at-enqueued, new("batch "+id.String+": "+lastError.String)
		if err == nil && item.AgeMs >= stuckSpanReport.Milliseconds() && (out.Oldest == nil || item.AgeMs > out.Oldest.AgeMs) {
			out.Oldest = &item
		}
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM outbox").Scan(&out.Depth); err != nil {
		return nil, err
	}
	for _, ex := range byExecution {
		out.Executions = append(out.Executions, ex)
	}
	sort.Slice(out.Executions, func(i, j int) bool {
		return out.Executions[i].ExecutionId < out.Executions[j].ExecutionId
	})
	return out, nil
}

// Keep transport metadata in the poll. Response bodies and URLs can contain private data.
func outboxFailure(a answer) string {
	switch {
	case a.timeout:
		return "delivery timed out"
	case a.status != 0:
		return fmt.Sprintf("HTTP %d (%s)", a.status, map[answerKind]string{
			answerRetry: "retry", answerEdge: "edge response", answerReject: "rejected",
		}[a.kind])
	case a.unreachable:
		return "coordinator unreachable"
	default:
		return "transport failure"
	}
}

func processCloseObservation(raw []byte) *contract.ProcessCloseObservation {
	close := typedRaw[struct {
		ExitCode                        *int64 `json:"exitCode"`
		TurnCompleted                   *bool  `json:"turnCompleted"`
		CleanupUnknown                  *bool  `json:"cleanupUnknown"`
		ObservedOwnedProcessesRemaining *bool  `json:"observedOwnedProcessesRemaining"`
	}](raw)
	if close.ObservedOwnedProcessesRemaining != nil && *close.ObservedOwnedProcessesRemaining {
		close.CleanupUnknown = new(true)
	}
	return &contract.ProcessCloseObservation{ExitCode: close.ExitCode, TurnCompleted: close.TurnCompleted, CleanupUnknown: close.CleanupUnknown}
}
