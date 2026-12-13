package main

import (
	"container/list"
	"context"
	"sync"
	"time"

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
	since time.Time
}

func (q *transactionQueue) enter(ctx context.Context, spanName string) (release func(), waited time.Duration, err error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	w := transactionWaiter{ready: make(chan struct{}), since: time.Now()}
	q.mu.Lock()
	entry := q.entries.PushBack(w)
	first := entry.Prev() == nil
	q.mu.Unlock()
	release = func() {
		q.mu.Lock()
		front := entry == q.entries.Front()
		q.entries.Remove(entry)
		if next := q.entries.Front(); front && next != nil {
			close(next.Value.(transactionWaiter).ready)
		}
		q.mu.Unlock()
	}
	if first {
		return release, 0, nil
	}

	_, span := obs.StartAt(ctx, spanName, obs.KindInternal, w.since)
	select {
	case <-w.ready:
	case <-ctx.Done():
	}
	waited = time.Since(w.since)
	err = ctx.Err()
	span.End(err)
	if err != nil {
		release()
		return nil, waited, err
	}
	return release, waited, nil
}

func (q *transactionQueue) waiting() (count int, oldest time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if owner := q.entries.Front(); owner != nil && owner.Next() != nil {
		return q.entries.Len() - 1, time.Since(owner.Next().Value.(transactionWaiter).since)
	}
	return 0, 0
}
