package main

import (
	"context"
	"log"
	"time"

	"fleet/coordinator/db"
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "tool-call-telemetry", time.Hour, func(ctx context.Context) error {
			if err := jobsRead(ctx, a, time.Now()); err != nil {
				log.Printf("unread jobs: %v", err)
			}
			if err := a.store.Write(ctx, nil, nil, func(q *Request) error {
				return q.db().ToolCallPrune(q.ctx())
			}); err != nil {
				return err
			}
			n, err := backfillSystemToolCalls(ctx, a)
			if n > 0 {
				log.Printf("tool-call telemetry: moved %d system calls", n)
			}
			return err
		})
	})
}

func recordSystemToolCall(q *Request, detail db.ToolCallTelemetryInsertParams, connection, tool string) (bool, error) {
	retain, err := q.db().ToolCallEnsureDay(q.ctx(), detail.StartedAt)
	if err != nil {
		return false, err
	}
	n, err := q.db().ToolCallReceiptInsert(q.ctx(), db.ToolCallReceiptInsertParams{
		ID: detail.ID, ProjectID: detail.ProjectID, Connection: connection, Tool: tool, StartedAt: detail.StartedAt,
	})
	if err != nil {
		return false, err
	}
	if n == 0 {
		return true, nil // a replay can resume from either durable representation
	}
	if retain {
		return true, q.db().ToolCallTelemetryInsert(q.ctx(), detail)
	}
	return true, nil
}

func backfillSystemToolCalls(ctx context.Context, a *App) (int, error) {
	var after int64
	moved := 0
	for {
		n, next := 0, after
		err := a.store.Write(ctx, nil, nil, func(q *Request) error {
			n = 0
			rows, err := q.db().ToolCallBackfillCandidates(q.ctx(), after)
			if err != nil || len(rows) == 0 {
				return err
			}
			ids, keep := make([]string, 0, len(rows)), make([]string, 0, len(rows))
			days := map[time.Time]bool{}
			for _, row := range rows {
				day := row.StartedAt.UTC().Truncate(24 * time.Hour)
				retain, prepared := days[day]
				if !prepared {
					retain, err = q.db().ToolCallEnsureDay(q.ctx(), day)
					if err != nil {
						return err
					}
					days[day] = retain
				}
				ids = append(ids, row.ID)
				if retain {
					keep = append(keep, row.ID)
				}
			}
			if err := q.db().ToolCallBackfillReceipts(q.ctx(), ids); err != nil {
				return err
			}
			if len(keep) > 0 {
				if err := q.db().ToolCallBackfillDetail(q.ctx(), keep); err != nil {
					return err
				}
			}
			if err := q.db().SystemReadsTotalsDelete(q.ctx(), ids); err != nil {
				return err
			}
			if err := q.db().ToolCallBackfillDelete(q.ctx(), ids); err != nil {
				return err
			}
			if err := q.db().ToolCallBackfillDeleteResourceWork(q.ctx(), ids); err != nil {
				return err
			}
			if err := q.db().ToolCallBackfillDeleteExcludedContributions(q.ctx(), ids); err != nil {
				return err
			}
			n, next = len(rows), rows[len(rows)-1].Seq
			return nil
		})
		if err != nil || n == 0 {
			return moved, err
		}
		after = next
		moved += n
	}
}
