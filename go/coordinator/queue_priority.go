package main

// Queue priority: the order in which one pass tries to place queued executions (docs/work-allocation.md#queue-priority).
// It only reorders the queue; every gate of dispatchOne still decides whether an execution may start.

import (
	"context"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"fleet/coordinator/db"
)

// queueProtectAge: a run queued this long goes before every younger run of its group. About the 99th percentile of
// the queue wait in the seven days before 2026-12-28.
const queueProtectAge = 15 * time.Minute

// queuePriorityProjects names the projects of the pilot (comma-separated ids). Empty: compare and log only.
func queuePriorityProjects() []string {
	return splitList(os.Getenv("FLEET_QUEUE_PRIORITY_PROJECTS"))
}

// rankQueued returns the order by age alone and the proposed order of rows, given in queue order. Only neighbours of
// one project, priority class and requested resources trade places; an urgent run, a run of no task and a run of
// unknown age keep their slot, and nothing passes them.
func rankQueued(rows []db.DispQueuedRankRow, now time.Time) (oldest, proposed []db.DispQueuedRankRow) {
	comparable := func(r db.DispQueuedRankRow) bool {
		return r.ProjectID != "" && r.Priority != "urgent" && r.QueuedAt > 0
	}
	older := func(a, b db.DispQueuedRankRow) int { return int(a.QueuedAt - b.QueuedAt) }
	protected := func(r db.DispQueuedRankRow) bool { return now.UnixMilli()-r.QueuedAt >= queueProtectAge.Milliseconds() }
	oldest, proposed = slices.Clone(rows), slices.Clone(rows)
	for start, end := 0, 1; start < len(rows); start, end = end, end+1 {
		head := rows[start]
		for comparable(head) && end < len(rows) && comparable(rows[end]) && rows[end].ProjectID == head.ProjectID &&
			rows[end].Priority == head.Priority && rows[end].Resources == head.Resources {
			end++
		}
		slices.SortStableFunc(oldest[start:end], older)
		slices.SortStableFunc(proposed[start:end], func(a, b db.DispQueuedRankRow) int {
			if !protected(a) && !protected(b) && a.Unlocks != b.Unlocks {
				return int(b.Unlocks - a.Unlocks)
			}
			return older(a, b)
		})
	}
	return oldest, proposed
}

// queueOrder compares the queue ids with the proposed order, logs a new difference, and returns the order to place in:
// the current one, except for the pilot's projects. A failed read keeps the current order.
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
	current := make([]db.DispQueuedRankRow, len(ids))
	for i, id := range ids {
		current[i] = byID[id] // a run that left the queue since keeps its slot
		current[i].ID = id
	}
	now := time.Now()
	oldest, proposed := rankQueued(current, now)
	pilot := queuePriorityProjects()
	out := slices.Clone(ids)
	differs := false
	for i, r := range proposed {
		differs = differs || r.ID != ids[i]
		// A group is one project, so taking a pilot project's slots from proposed keeps out a permutation of ids.
		if slices.Contains(pilot, r.ProjectID) {
			out[i] = r.ID
		}
	}
	if differs {
		line := func(rows []db.DispQueuedRankRow) string {
			s := make([]string, len(rows))
			for i, r := range rows {
				s[i] = fmt.Sprintf("%s:%d", firstString(r.Code, r.ID), r.Unlocks)
			}
			return strings.Join(s, " ")
		}
		msg := fmt.Sprintf("queue priority (pilot %q), task:unlocks; current [%s]; by age [%s]; proposed [%s]",
			strings.Join(pilot, ","), line(current), line(oldest), line(proposed))
		if last := a.queueOrderLogged.Swap(&msg); last == nil || *last != msg {
			log.Print(msg)
		}
	}
	return out
}
