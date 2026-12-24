package main

// The coordinator's name may not resolve: right after a WSL boot no resolver is configured for about 20 s, and every
// request fails at once. Polls and outbox rows share one wait here: once a request failed to resolve a name, no request
// is sent until a lookup of that name succeeds. One lookup runs at a time, with a pause doubling from 500 ms to 5 s, and
// its answer serves every request that waits. A request waits for one lookup only, so its loop keeps its own cadence,
// log and update.json. While names resolve nothing waits.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"fleet/errtrack"
)

const (
	namePauseMin    = 500 * time.Millisecond
	namePauseMax    = 5 * time.Second
	nameLookupBound = 5 * time.Second
)

type nameWait struct {
	lookup func(ctx context.Context, host string) error
	after  func(time.Duration) <-chan time.Time

	mu    sync.Mutex
	name  string // the name that does not resolve; "" while requests go out
	err   error  // its last failure
	pause time.Duration
	next  chan struct{} // closed when the running lookup answers; nil while none runs
}

func newNameWait() *nameWait {
	return &nameWait{after: time.After, lookup: func(ctx context.Context, host string) error {
		_, err := net.DefaultResolver.LookupHost(ctx, host)
		return err
	}}
}

var coordinatorName = newNameWait()

// failed starts the wait when a request failed to resolve a name. Requests that failed together are one failure.
func (w *nameWait) failed(err error) {
	var dns *net.DNSError
	if !errors.As(err, &dns) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.name == "" {
		w.name, w.err, w.pause = dns.Name, err, namePauseMin
		fmt.Fprintf(os.Stderr, "executor: %s does not resolve (%v); requests wait for it\n", dns.Name, dns)
	}
}

// wait returns nil when a request may be sent, else why the name still does not resolve (or ctx ended).
func (w *nameWait) wait(ctx context.Context) error {
	w.mu.Lock()
	if w.name == "" {
		w.mu.Unlock()
		return nil
	}
	if w.next == nil {
		w.next = make(chan struct{})
		name, pause, done := w.name, w.pause, w.next
		errtrack.Go("name.lookup", func() { w.probe(name, pause, done) })
	}
	done := w.next
	w.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.name != "" {
		return w.err
	}
	return nil
}

func (w *nameWait) probe(name string, pause time.Duration, done chan struct{}) {
	<-w.after(pause)
	ctx, cancel := context.WithTimeout(context.Background(), nameLookupBound)
	err := w.lookup(ctx, name)
	cancel()
	w.mu.Lock()
	defer w.mu.Unlock()
	if err == nil {
		w.name, w.err = "", nil
		fmt.Fprintf(os.Stderr, "executor: %s resolves again\n", name)
	} else {
		w.err, w.pause = err, min(2*w.pause, namePauseMax)
	}
	w.next = nil
	close(done)
}
