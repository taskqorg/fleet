package db

import "context"

// TaskHasPendingWork includes both admitted work and owner answers awaiting a reply turn.
func (q *Queries) TaskHasPendingWork(ctx context.Context, taskID *string) (bool, error) {
	return q.TaskPendingWork(ctx, TaskPendingWorkParams{TaskID: taskID, IncludeReplies: true})
}
