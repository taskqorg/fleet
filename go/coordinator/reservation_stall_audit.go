package main

import (
	"context"
	"errors"
	"fleet/coordinator/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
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
			end, err := q.db().ReservationStallEnd(q.ctx())
			if err == nil {
				endAt, endID = end.StartedAt.Time, end.ArtifactID
			}
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		rows, err := q.db().ReservationStallPage(q.ctx(), db.ReservationStallPageParams{StartAt: pgtype.Timestamptz{Time: a.reservationScanAt, Valid: true}, StartID: a.reservationScanID, EndAt: pgtype.Timestamptz{Time: endAt, Valid: true}, EndID: endID})
		if err != nil {
			return err
		}
		for _, row := range rows {
			items = append(items, candidate{id: row.ArtifactID, at: row.StartedAt.Time})
		}
		return nil
	})
	if err != nil {
		return err
	}
	a.reservationScanEndAt, a.reservationScanEndID = endAt, endID
	var failures error
	for _, item := range items {
		id := item.id
		err := a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			row, err := q.db().ReservationStallLock(q.ctx(), id)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			exists, err := q.db().ReservationStallProblemExists(q.ctx(), id)
			if err != nil {
				return err
			}
			if exists {
				return nil
			}
			return problemRaise(q, "artifact-reservation", Problem{Cause: "problem:artifact-reservation:" + id, ProjectID: row.ProjectID, Text: "Artifact reservation outcome is unknown after 30 minutes. Inspect the original store request and retained upload evidence before reconciliation. Do not start another upload without proof.", Data: map[string]string{"artifactId": id, "executionId": row.ExecutionID}})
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
