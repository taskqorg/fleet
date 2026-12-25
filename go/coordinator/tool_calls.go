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
			return a.store.Write(ctx, nil, nil, func(q *Request) error {
				return q.db().ToolCallPrune(q.ctx())
			})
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
