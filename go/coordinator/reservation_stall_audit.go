package main

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"time"
)

// auditReservationStalls only inspects durable database facts. A bounded scan
// is repeated by lifecycle audit; no store request or agent run occurs here.
func auditReservationStalls(ctx context.Context, a *App) error {
	a.reservationScanMu.Lock()
	defer a.reservationScanMu.Unlock()
	type candidate struct {
		id string
		at time.Time
	}
	var items []candidate
	endAt, endID := a.reservationScanEndAt, a.reservationScanEndID
	err := a.store.Read(ctx, nil, func(q *Request) error {
		if endAt.IsZero() {
			err := q.tx.QueryRow(q.ctx(), `SELECT coalesce(initiation_started_at,created_at),artifact_id FROM required_reservation_intent WHERE state='pending' AND initiating AND coalesce(initiation_started_at,created_at)<=now()-interval '30 minutes' ORDER BY coalesce(initiation_started_at,created_at) DESC,artifact_id DESC LIMIT 1`).Scan(&endAt, &endID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		rows, err := q.tx.Query(q.ctx(), `SELECT i.artifact_id,coalesce(i.initiation_started_at,i.created_at) FROM required_reservation_intent i
   WHERE i.state='pending' AND i.initiating AND coalesce(i.initiation_started_at,i.created_at)<=now()-interval '30 minutes'
   AND (coalesce(i.initiation_started_at,i.created_at),i.artifact_id)>($1,$2)
   AND (coalesce(i.initiation_started_at,i.created_at),i.artifact_id)<=($3,$4)
   AND NOT EXISTS (SELECT 1 FROM problem p WHERE p.cause='problem:artifact-reservation:'||i.artifact_id AND p.tombstoned_at IS NULL AND (p.state='open' OR p.opened_at>=coalesce(i.initiation_started_at,i.created_at)))
   ORDER BY coalesce(i.initiation_started_at,i.created_at),i.artifact_id LIMIT 64`, a.reservationScanAt, a.reservationScanID, endAt, endID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item candidate
			if err := rows.Scan(&item.id, &item.at); err != nil {
				return err
			}
			items = append(items, item)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	a.reservationScanEndAt, a.reservationScanEndID = endAt, endID
	var failures error
	for _, item := range items {
		id := item.id
		err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			var project, execution string
			err := q.tx.QueryRow(q.ctx(), `SELECT i.project_id,i.execution_id FROM required_reservation_intent i
   WHERE i.artifact_id=$1 AND i.state='pending' AND i.initiating AND coalesce(i.initiation_started_at,i.created_at)<=now()-interval '30 minutes' FOR UPDATE`, id).Scan(&project, &execution)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			var exists bool
			if err := q.tx.QueryRow(q.ctx(), `SELECT EXISTS(SELECT 1 FROM problem p JOIN required_reservation_intent i ON i.artifact_id=$1 WHERE p.cause='problem:artifact-reservation:'||i.artifact_id AND p.tombstoned_at IS NULL AND (p.state='open' OR p.opened_at>=coalesce(i.initiation_started_at,i.created_at)))`, id).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return nil
			}
			return problemRaise(q, "artifact-reservation", Problem{Cause: "problem:artifact-reservation:" + id, ProjectID: project, Text: "Artifact reservation outcome is unknown after 30 minutes. Inspect the original store request and retained upload evidence before reconciliation. Do not start another upload without proof.", Data: map[string]string{"artifactId": id, "executionId": execution}})
		})
		failures = errors.Join(failures, err)
		a.reservationScanAt, a.reservationScanID = item.at, item.id
	}
	if len(items) < 64 {
		a.reservationScanAt = time.Time{}
		a.reservationScanID = ""
		a.reservationScanEndAt = time.Time{}
		a.reservationScanEndID = ""
	}
	return failures
}
