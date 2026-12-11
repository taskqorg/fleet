package main

import (
	"database/sql"
	"fmt"
	"sort"
	"sync/atomic"

	"fleet/contract"
)

// Snapshots and legacy close handoffs share an order within one executor
// process. A restart starts a new epoch, so it cannot certify an older close.
var journalObservationEpoch = newID()
var journalObservationPosition atomic.Int64

func outboxSnapshot(db *sql.DB) (*contract.OutboxSnapshot, error) {
	position := journalObservationPosition.Add(1)
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	launches, err := retainedLaunchInventory(tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT route, enqueued_at, attempts, last_error,
		CASE WHEN json_valid(body) THEN json_extract(body,'$.executionId') END,
		CASE WHEN route=? AND json_valid(body) THEN
			coalesce(json_extract(body,'$.status') IN ('completed','failed','stopped')
			OR json_type(body,'$.processClosed')='object',false) ELSE false END,
		CASE WHEN route=? AND json_valid(body) THEN json_extract(body,'$.processClosed.data') END,
		CASE WHEN route=? AND json_valid(body) THEN json_extract(body,'$.status') END
		FROM outbox ORDER BY rowid`, contract.RouteReceipts.Path, contract.RouteReceipts.Path, contract.RouteReceipts.Path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	at := nowMs()
	out := &contract.OutboxSnapshot{
		JournalEpoch: &journalObservationEpoch, JournalPosition: &position, Executions: []contract.OutboxExecution{},
		RetainedLaunches: launches,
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
		out.Depth++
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
	if err := tx.Commit(); err != nil {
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

func retainedLaunchInventory(tx *sql.Tx) (*contract.RetainedLaunchInventory, error) {
	rows, err := tx.Query("SELECT execution FROM launches ORDER BY execution")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	inventory := &contract.RetainedLaunchInventory{Executions: []string{}}
	for rows.Next() {
		var execution string
		if err := rows.Scan(&execution); err != nil {
			return nil, err
		}
		inventory.Executions = append(inventory.Executions, execution)
	}
	return inventory, rows.Err()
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
