package main

import (
	"container/list"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/obs"
)

// The first entry owns admission until its transaction settles. Each later
// entry holds no connection and can remove itself when its context ends.
type transactionQueue struct {
	mu      sync.Mutex
	entries list.List
}

type transactionWaiter struct {
	ready chan struct{}
	queueEntry
	holder string        // the operation that held the queue longest while this one waited
	held   time.Duration // and for how much of the wait
}

// behind counts holder's hold up to now against w's wait. The queue's mutex is held.
func (w *transactionWaiter) behind(holder *transactionWaiter, now time.Time) {
	from := w.since
	if holder.since.After(from) {
		from = holder.since
	}
	if d := now.Sub(from); d > w.held {
		w.holder, w.held = holder.operation, d
	}
}

// queueEntry says who holds a transactionQueue or waits in it, readable while that lasts. Memory only: a restart ends
// the locks and their record together.
type queueEntry struct {
	operation string    // the work queue's or dispatch step's label, else the pass, route pattern or operation name
	item      string    // the work kit item whose step this is, or ""
	since     time.Time // the holder took the queue, or the waiter came
}

type workItemKey struct{} // the key of the work kit item that a worker runs

func queueEntryOf(ctx context.Context, now time.Time) queueEntry {
	e := queueEntry{operation: writeOperation(ctx), since: now}
	if e.operation == "unknown" {
		if op, _ := ctx.Value(dbPoolOperationKey{}).(string); op != "" {
			e.operation = op
		}
	}
	e.item, _ = ctx.Value(workItemKey{}).(string)
	return e
}

func (q *transactionQueue) enter(ctx context.Context, spanName string) (release func(), waited time.Duration, arrived time.Time, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, time.Time{}, err
	}
	w := &transactionWaiter{ready: make(chan struct{}), queueEntry: queueEntryOf(ctx, time.Now())}
	arrived = w.since
	q.mu.Lock()
	entry := q.entries.PushBack(w)
	first := entry.Prev() == nil
	q.mu.Unlock()
	release = func() {
		q.mu.Lock()
		front := entry == q.entries.Front()
		if front {
			now := time.Now()
			for e := entry.Next(); e != nil; e = e.Next() {
				e.Value.(*transactionWaiter).behind(w, now)
			}
		}
		q.entries.Remove(entry)
		if next := q.entries.Front(); front && next != nil {
			w := next.Value.(*transactionWaiter)
			w.since = time.Now()
			close(w.ready)
		}
		q.mu.Unlock()
	}
	if first {
		return release, 0, arrived, nil
	}

	_, span := obs.StartAt(ctx, spanName, obs.KindInternal, arrived)
	select {
	case <-w.ready:
	case <-ctx.Done():
	}
	waited = time.Since(arrived)
	err = ctx.Err()
	q.mu.Lock()
	if front := q.entries.Front(); front != entry { // gave up: the holder still runs
		w.behind(front.Value.(*transactionWaiter), time.Now())
	}
	holder, held := w.holder, w.held
	q.mu.Unlock()
	if holder != "" {
		span.Set("fleet.queue.holder", holder)
		span.Set("fleet.queue.holder_ms", strconv.FormatInt(held.Milliseconds(), 10))
	}
	span.End(err)
	if err != nil {
		release()
		return nil, waited, arrived, err
	}
	return release, waited, arrived, nil
}

func (q *transactionQueue) waiting() (count int, oldest time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if owner := q.entries.Front(); owner != nil && owner.Next() != nil {
		return q.entries.Len() - 1, time.Since(owner.Next().Value.(*transactionWaiter).since)
	}
	return 0, 0
}

// line is the holder, if any, then those who wait, in their order.
func (q *transactionQueue) line() []queueEntry {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]queueEntry, 0, q.entries.Len())
	for e := q.entries.Front(); e != nil; e = e.Next() {
		out = append(out, e.Value.(*transactionWaiter).queueEntry)
	}
	return out
}

const waitCausePrefix = "problem:wait:"

// recordedWaits: one work-stalled finding for each queue in which somebody has waited for kitBusyStallAfter, with its
// holder and the runs that wait, and the work kit's own (workStalled). waits maps each run and pass that waits to the
// cause of its finding, so that its own signal joins it (groupFindings). Only what the queues and the work kit
// recorded counts, never a guess, and a hold explains a wait only when it lasted at least half as long: a pass that is in a
// queue for a moment did not cause a wait of ten minutes.
func recordedWaits(ctx context.Context, a *App) (out []contract.Finding, waits map[string]string, err error) {
	var due []*kitClaim // pipeline runs to move, the oldest first, also those beyond the pass's own limit
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		due, err = pipelineWorkDue(q, time.Now(), math.MaxInt32)
		return err
	}); err != nil {
		return nil, nil, err
	}
	now := time.Now()
	working := kitOf(a).workingOn("pipeline")
	due = slices.DeleteFunc(due, func(c *kitClaim) bool { return slices.Contains(working, c.Key) })
	late := func(since time.Time) bool { return now.Sub(since) >= kitBusyStallAfter }
	explains := func(hold, wait time.Time) bool { return 2*now.Sub(hold) >= now.Sub(wait) }
	minutes := func(since time.Time) string { return fmt.Sprintf("%d minutes", int(now.Sub(since).Minutes())) }

	waits = map[string]string{}
	for _, lock := range []struct {
		name  string
		queue *transactionQueue
	}{{"import", &a.ingestQueue}, {"GLOBAL", &a.store.globalQueue}, {"DISPATCH", &a.store.dispatchQueue}} {
		line := lock.queue.line()
		oldest := now
		var holder string
		var runs, others []string
		here, hereSince := 0, time.Time{} // workers of the pipeline queue that hold this queue or wait in it, and when the last came
		for i, e := range line {
			worker := e.operation == "work:pipeline" && slices.Contains(working, e.item)
			if worker {
				here++
				if e.since.After(hereSince) {
					hereSince = e.since
				}
			}
			who := e.operation
			if e.item != "" {
				who += " (" + e.item + ")"
			}
			if i == 0 {
				holder = who
				continue
			}
			if e.since.Before(oldest) {
				oldest = e.since
			}
			if !late(e.since) {
				continue
			}
			if worker {
				runs = append(runs, e.item)
			} else {
				others = append(others, who)
			}
		}
		// A pass of the pipeline queue ends with its last worker, and only then takes further runs.
		blocked := here > 0 && here == len(working) && (len(due) == 0 || explains(hereSince, due[0].DueAt))
		if blocked {
			for _, c := range due {
				runs = append(runs, c.Key)
			}
			if len(due) > 0 && due[0].DueAt.Before(oldest) {
				oldest = due[0].DueAt
			}
		}
		var parts []string
		if ms := a.importOldest.Load(); lock.name == "import" && ms > 0 {
			call := time.UnixMilli(ms)
			parts = append(parts, fmt.Sprintf("The oldest gateway call not imported is %s old.", minutes(call)))
			if call.Before(oldest) {
				oldest = call
			}
		}
		if !late(oldest) {
			continue
		}
		head := fmt.Sprintf("Queue %s: what holds it is unknown.", lock.name)
		if holder != "" && explains(line[0].since, oldest) {
			head = fmt.Sprintf("Queue %s: held by %s for %s.", lock.name, holder, minutes(line[0].since))
		} else if holder != "" {
			head = fmt.Sprintf("Queue %s: no holder has held long enough to explain it.", lock.name)
		}
		parts = append([]string{head}, parts...)
		cause := waitCausePrefix + strings.ToLower(lock.name)
		if blocked {
			text := fmt.Sprintf("Queue pipeline: all %d runs in work are here", here)
			if len(due) > 0 {
				text += fmt.Sprintf(", %d due runs wait for them, the oldest for %s", len(due), minutes(due[0].DueAt))
			}
			parts, due = append(parts, text+"."), nil
		}
		if len(others) > 0 {
			parts = append(parts, "Waiting: "+namesText(others)+".")
		}
		if len(runs) > 0 {
			parts = append(parts, "Pipeline runs that wait: "+namesText(runs)+".")
		}
		for _, id := range append(runs, others...) {
			waits[id] = cause
		}
		f := contract.Finding{Rule: "work-stalled", Subject: lock.name, Value: now.Sub(oldest).Seconds(), Cause: cause, Exemplars: []string{}}
		text(&f, strings.Join(parts, " "))
		out = append(out, f)
	}

	waiting := ""
	if len(due) > 0 && late(due[0].DueAt) && !a.updateDrain.Draining() {
		waiting = fmt.Sprintf("Queue pipeline: %d due runs wait for a worker, the oldest (%s) for %s. In work: %s. What holds them is unknown.",
			len(due), due[0].Key, minutes(due[0].DueAt), firstString(namesText(working), "none"))
	}
	if f, ok := workStalled(a, waiting); ok {
		out = append(out, f)
	}
	return out, waits, nil
}

// namesText lists each name once, at most 20 of them.
func namesText(names []string) string {
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	if n := len(names) - 20; n > 0 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:20], ", "), n)
	}
	return strings.Join(names, ", ")
}
