package main

// Queue priority: the order in which one pass tries to place queued executions (docs/work-allocation.md#queue-priority).
// It only reorders the queue; every gate of dispatchOne still decides whether an execution may start.

import (
	"context"
	"log"
	"slices"
	"time"

	"fleet/coordinator/db"
)

// queueProtectAge: a run queued this long goes before every younger run of its group. About the 99th percentile of
// the queue wait in the seven days before 2026-12-28.
const queueProtectAge = 15 * time.Minute

// rankQueued sorts rows, given in queue order, into the order to place in. Only neighbours of one project, priority
// class and requested resources trade places; an urgent run, a run of no task and a run of unknown age keep their slot,
// and nothing passes them.
func rankQueued(rows []db.DispQueuedRankRow, now time.Time) {
	comparable := func(r db.DispQueuedRankRow) bool {
		return r.ProjectID != "" && r.Priority != "urgent" && r.QueuedAt > 0
	}
	protected := func(r db.DispQueuedRankRow) bool { return now.UnixMilli()-r.QueuedAt >= queueProtectAge.Milliseconds() }
	for start, end := 0, 1; start < len(rows); start, end = end, end+1 {
		head := rows[start]
		for comparable(head) && end < len(rows) && comparable(rows[end]) && rows[end].ProjectID == head.ProjectID &&
			rows[end].Priority == head.Priority && rows[end].Resources == head.Resources {
			end++
		}
		slices.SortStableFunc(rows[start:end], func(a, b db.DispQueuedRankRow) int {
			if !protected(a) && !protected(b) && a.Unlocks != b.Unlocks {
				return int(b.Unlocks - a.Unlocks)
			}
			return int(a.QueuedAt - b.QueuedAt)
		})
	}
}

// queueOrder returns the queued ids in the order to place in. A failed read keeps the order given.
func (a *App) queueOrder(ctx context.Context, ids []string) []string {
	if len(ids) < 2 {
		return ids
	}
	var facts []db.DispQueuedRankRow
	if err := a.store.Read(ctx, nil, func(q *Request) error {
		var err error
		facts, err = q.db().DispQueuedRank(q.ctx())
		return err
	}); err != nil {
		log.Printf("queue priority: %v", err)
		return ids
	}
	byID := map[string]db.DispQueuedRankRow{}
	for _, r := range facts {
		byID[r.ID] = r
	}
	rows := make([]db.DispQueuedRankRow, len(ids))
	for i, id := range ids {
		rows[i] = byID[id] // a run that left the queue since keeps its slot
		rows[i].ID = id
	}
	rankQueued(rows, time.Now())
	ordered := make([]string, len(rows))
	for i, r := range rows {
		ordered[i] = r.ID
	}
	return ordered
}
