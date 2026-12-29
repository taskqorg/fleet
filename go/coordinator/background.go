// Background scheduling (docs/designs/fleet-standard.md S6): the coordinator's periodic passes run only through every()
// (everyWake when a wake also runs them) and its coalesced after-commit effects only through coalesced(); retried item work is the work kit's (work_kit.go).
// Inside one call, a bounded fan-out runs only through parallel() and a bounded retry of one remote call only through
// retryCall(). This file owns the goroutines and timers those need (TestGoroutineRule in go/errtrack).
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fleet/obs"
)

type bgTrackerKey struct{}
type backgroundReadKey struct{}

// bgTracker coordinates graceful shutdown of background goroutines without racing WaitGroup.Add against Wait.
type bgTracker struct {
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

func (b *bgTracker) tryAdd() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.wg.Add(1)
	return true
}

func (b *bgTracker) done() {
	if b != nil {
		b.wg.Done()
	}
}

func (b *bgTracker) close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
}

func (b *bgTracker) wait() {
	if b != nil {
		b.wg.Wait()
	}
}

func withBackgroundTracker(ctx context.Context, bg *bgTracker) context.Context {
	if bg == nil {
		return ctx
	}
	return context.WithValue(ctx, bgTrackerKey{}, bg)
}

func backgroundTracker(ctx context.Context) *bgTracker {
	if ctx == nil {
		return nil
	}
	bg, _ := ctx.Value(bgTrackerKey{}).(*bgTracker)
	return bg
}

type coalescedScopeState struct {
	ctx context.Context
	bg  *bgTracker
}

var coalescedScope atomic.Pointer[coalescedScopeState]

// setCoalescedScope binds coalesced triggers to ctx and bg for coordinator shutdown draining, returning a restore func.
func setCoalescedScope(ctx context.Context, bg *bgTracker) func() {
	s := &coalescedScopeState{ctx: ctx, bg: bg}
	prev := coalescedScope.Swap(s)
	return func() {
		coalescedScope.CompareAndSwap(s, prev)
	}
}

// every runs fn on a ticker until ctx ends, one invocation at a time; d <= 0 turns it off.
// A named pass gets its own span. An unnamed diagnostic reports its result on the observed operation's trace.
func every(ctx context.Context, name string, d time.Duration, fn func(context.Context) error) {
	everyWake(ctx, name, d, nil, false, func(ctx context.Context, _ bool) error { return fn(ctx) })
}

// passCursor belongs to a single-flight scan. A bounded scan resumes from the last attempted sequence, then
// sweeps from the start again. The zero value begins a sweep.
type passCursor struct {
	after       int64
	through     int64
	failures    []string
	failed      bool
	unreported  bool
	unavailable bool // this scan records the effects of an unavailable observation
}

func runPassItems[T any](ctx context.Context, a *App, name string, cursor *passCursor, limit int, locks []string,
	load func(*Request, *passCursor) ([]T, error), key func(T) (int64, string), apply func(*Request, T) error,
) error {
	var rows []T
	var page passCursor
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		page = *cursor
		rows, err = load(q, &page)
		return err
	}); err != nil {
		return errors.Join(err, reportPendingPassItems(ctx, a, name, cursor))
	}
	*cursor = page
	var failures []error
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return errors.Join(errors.Join(failures...), err)
		}
		seq, id := key(row)
		itemCtx, span := obs.Start(ctx, "pass-item."+name, obs.KindInternal)
		if kitItemName.MatchString(id) {
			span.Set("fleet.item", id)
		}
		err := a.store.Write(itemCtx, nil, locks, func(q *Request) error { return apply(q, row) })
		span.End(err)
		if cancelled := ctx.Err(); cancelled != nil {
			return errors.Join(errors.Join(failures...), cancelled)
		}
		cursor.after = seq
		if err != nil {
			failure := fmt.Errorf("%s item %s: %w", name, id, err)
			failures = append(failures, failure)
			detail := failure.Error()
			if !slices.Contains(cursor.failures, detail) {
				cursor.failures = append(cursor.failures, detail)
			}
			cursor.failed, cursor.unreported = true, true
		}
	}
	end := limit == 0 || len(rows) < limit
	var observation error
	switch {
	case cursor.unreported:
		observation = reportPendingPassItems(ctx, a, name, cursor)
	case end && !cursor.failed && !cursor.unavailable:
		observation = observePassItems(ctx, a, name, nil)
	}
	if end {
		cursor.after, cursor.through, cursor.failed = 0, 0, false
		if !cursor.unreported {
			cursor.failures = nil
		}
	}
	return errors.Join(errors.Join(failures...), observation)
}

func reportPendingPassItems(ctx context.Context, a *App, name string, cursor *passCursor) error {
	if !cursor.unreported {
		return nil
	}
	err := observePassItems(ctx, a, name, cursor.failures)
	cursor.unreported = err != nil
	if !cursor.unreported && !cursor.failed {
		cursor.failures = nil
	}
	return err
}

// observePassItems reports a failed batch or clears the Problem after a complete clean sweep.
func observePassItems(ctx context.Context, a *App, name string, failures []string) error {
	cause := "problem:pass:" + name
	if len(failures) > 0 {
		return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			return problemRaise(q, "background-pass", Problem{
				Cause: cause, RefreshText: true,
				Text: fmt.Sprintf("%s recorded %d item failure(s). First failure: %s", name, len(failures), failures[0]),
				Data: struct {
					Failures []string `json:"failures"`
				}{Failures: failures},
			})
		})
	}
	var open bool
	if err := a.store.Read(ctx, nil, func(q *Request) (err error) {
		open, err = q.db().ProblemIsOpen(q.ctx(), cause)
		return err
	}); err != nil || !open {
		return err
	}
	return a.store.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error { return problemClose(q, cause) })
}

// everyWake is every that a wake also runs: a receive on wake runs fn at once, and wakes during a run coalesce into
// one next run (wake is a channel with a buffer of one that producers send to without blocking). runNow runs fn at
// start instead of after the first wait: only for a pass that recovers work or state after a start. fn's woken is true for a run that a wake or runNow started, false for one
// the ticker started; a tick that finds a wake pending counts as woken. d <= 0 leaves only wakes and runNow; with no
// wake as well the pass is off. nextDelay can adjust the next timer after a pass, keeping d as the normal period.
func everyWake(ctx context.Context, name string, d time.Duration, wake <-chan struct{}, runNow bool, fn func(ctx context.Context, woken bool) error, nextDelay ...func() time.Duration) {
	ctx = context.WithValue(ctx, backgroundReadKey{}, true)
	if d <= 0 && wake == nil {
		return
	}
	if name != "" {
		ctx = withDBPoolOperation(ctx, "pass."+name)
	}
	bg := backgroundTracker(ctx)
	if !bg.tryAdd() {
		return
	}
	var tick <-chan time.Time
	var t *time.Timer
	if d > 0 {
		if name != "" {
			passIntervals.Store(name, d)
			passSet(name, false)
		}
		// The first run is at most a minute after start: a deploy more often than d restarts the timer, so a pass that
		// waited a full interval first would never run (absence-pass, 2026-11-12: reconcile and delivery starved by
		// deploys); the minute lets hosts poll before the rules judge them silent. A long pass waits out the rest of
		// its interval instead (passFirstWait below).
		t = time.NewTimer(min(d, time.Minute))
		tick = t.C
		if name != "" {
			passDue.Store(name, time.Now().Add(min(d, time.Minute)))
		}
	}
	go func() {
		defer bg.done()
		if t != nil {
			defer t.Stop()
		}
		if d >= passWaitsFrom && name != "" && !runNow {
			first := passFirstWait(d, passLastEnd(ctx, name))
			t.Reset(first)
			passDue.Store(name, time.Now().Add(first))
		}
		woken := runNow
		for {
			if !runNow {
				select {
				case <-ctx.Done():
					return
				case <-wake:
					woken = true
				case <-tick:
					select {
					case <-wake:
						woken = true
					default:
						woken = false
					}
				}
			}
			runNow = false
			if ctx.Err() != nil {
				return
			}
			if name == "" {
				_ = fn(ctx, woken)
			} else {
				passSet(name, true)
				obs.Pass(ctx, name, func(ctx context.Context) (int, error) { return 0, fn(ctx, woken) })
				passSet(name, false)
			}
			if ctx.Err() != nil {
				return
			}
			if t != nil {
				delay := d
				if len(nextDelay) > 0 {
					delay = nextDelay[0]()
				}
				t.Reset(delay)
				if name != "" {
					passDue.Store(name, time.Now().Add(delay))
				}
			}
		}
	}()
}

// passWaitsFrom is the interval from which a pass does not run again because the coordinator started (owner decision
// of 30 December 2026: on 29 December 107 starts ran each daily pass 107 times). Shorter passes lose nothing by a start.
const passWaitsFrom = 10 * time.Minute

// passDue is when each named pass's timer next fires, for the Schedule rows of Fleet's own jobs.
var passDue sync.Map

// passFirstWait is how long a long pass waits after a start: the rest of its interval since its last run ended, and a
// minute when that is over, unknown or the run never happened, so a pass overdue at the start is not starved by
// starts that come more often than its interval.
func passFirstWait(d time.Duration, lastEnd time.Time) time.Duration {
	if lastEnd.IsZero() {
		return time.Minute
	}
	return min(d, max(time.Minute, d-time.Since(lastEnd)))
}

// passLastEnds reads once per process when each pass's last run ended, from the spans every run already leaves. A
// run that a stop cancelled does not count. A failed read leaves all ends unknown.
var passLastEnds struct {
	sync.Once
	m map[string]time.Time
}

func passLastEnd(ctx context.Context, name string) time.Time {
	passLastEnds.Do(func() {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		passLastEnds.m, _ = readPassLastEnds(ctx)
	})
	return passLastEnds.m["pass."+name]
}

func readPassLastEnds(ctx context.Context) (map[string]time.Time, error) {
	if spanStore == nil {
		return nil, nil
	}
	var rows []struct {
		Name string
		Idle float64
	}
	if err := spanStore.Query(ctx, `SELECT name AS Name,
	(toUnixTimestamp64Micro(now64()) - max(toUnixTimestamp64Micro(start) + toInt64(intDiv(duration_ns, 1000)))) / 1e6 AS Idle FROM span
	WHERE service = 'coordinator' AND name LIKE 'pass.%' AND kind = 'pass' AND host_id = {h:String}
		AND start >= now64() - INTERVAL 2 DAY AND outcome != 'cancelled' GROUP BY name`, map[string]string{"h": obs.HostID}, &rows); err != nil {
		return nil, fmt.Errorf("last pass runs: %w", err)
	}
	ends := make(map[string]time.Time, len(rows))
	for _, r := range rows {
		ends[r.Name] = time.Now().Add(-time.Duration(r.Idle * float64(time.Second)))
	}
	return ends, nil
}

type coalescedMode uint8

const coalescedSerial coalescedMode = 1

// coalesced returns a trigger that runs fn soon in the background, once for every burst of triggers, with the
// argument of the burst's last trigger: a trigger while a run is queued joins it; one during a run queues the next.
// With coalescedSerial, the active worker drains the pending slot after each run, so callbacks cannot overlap.
// Callers trigger after their commit (afterCommit), so the run reads what they wrote; what the run needs from the
// caller's state is its argument, read by the caller, never a global read in the background. A failure is logged as
// name.
func coalesced[T any](name string, fn func(context.Context, T) error, modes ...coalescedMode) func(T) {
	serial := slices.Contains(modes, coalescedSerial)
	var mu sync.Mutex
	var queued, running bool
	var arg T
	return func(v T) {
		mu.Lock()
		defer mu.Unlock()
		arg = v
		if queued {
			return
		}
		ctx := context.Background()
		var bg *bgTracker
		if sc := coalescedScope.Load(); sc != nil {
			if sc.ctx != nil {
				if sc.ctx.Err() != nil {
					return
				}
				ctx = sc.ctx
			}
			bg = sc.bg
		}
		ctx = context.WithValue(ctx, backgroundReadKey{}, true)
		if running {
			queued = true
			return
		}
		if !bg.tryAdd() {
			return
		}
		queued = true
		running = serial
		go func() {
			defer bg.done()
			mu.Lock()
			for queued {
				queued = false
				v := arg
				mu.Unlock()
				if err := spanned(ctx, "coalesced."+name, func(ctx context.Context) error { return fn(ctx, v) }); err != nil && ctx.Err() == nil {
					log.Printf("%s: %v", name, err)
				}
				if !serial {
					return
				}
				mu.Lock()
			}
			running = false
			mu.Unlock()
		}()
	}
}

// spanned runs one turn of background work outside every() as a pass span. A failed turn is the caller's to report.
func spanned(ctx context.Context, name string, fn func(context.Context) error) error {
	ctx, span := obs.Start(ctx, strings.ReplaceAll(name, " ", "-"), obs.KindPass)
	err := fn(ctx)
	span.End(err)
	return err
}

// untilDone runs fn now and then every d until it succeeds or ctx ends (a start-up step that waits for a dependency,
// such as the span store's schema). A failure is logged as name.
func untilDone(ctx context.Context, name string, d time.Duration, fn func(context.Context) error) {
	bg := backgroundTracker(ctx)
	if !bg.tryAdd() {
		return
	}
	go func() {
		defer bg.done()
		for ctx.Err() == nil {
			err := spanned(ctx, "startup."+name, fn)
			if err == nil || ctx.Err() != nil {
				return
			}
			log.Printf("%s: %v", name, err)
			t := time.NewTimer(d)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}()
}

// parallel runs fn for 0..n-1 inside the caller's call, at most workers at a time, and returns the results and errors
// by index once all have run (a pass's side-by-side remote reads).
func parallel[T any](n, workers int, fn func(i int) (T, error)) ([]T, []error) {
	out, errs := make([]T, n), make([]error, n)
	sem, wg := make(chan struct{}, max(workers, 1)), sync.WaitGroup{}
	for i := range n {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			out[i], errs[i] = fn(i)
		}()
	}
	wg.Wait()
	return out, errs
}

// boundedCall runs fn inside the caller's call but stops waiting when ctx ends, answering ctx's error: a remote read
// whose steps can block past their deadline (a token mint behind the gateway snapshot). fn may outlive the call; its
// late result is dropped.
func boundedCall[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := fn()
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// retryCall runs fn up to tries times inside the caller's call while retry holds for its error, waiting a full-jitter
// pause of up to base*2^attempt (at most limit) between tries: a remote call's transient failure (an object store's
// 5xx or a dropped connection), not item work that outlives the call (the work kit's).
func retryCall[T any](ctx context.Context, tries int, base, limit time.Duration, retry func(error) bool, fn func() (T, error)) (T, error) {
	for attempt := 0; ; attempt++ {
		v, err := fn()
		if err == nil || !retry(err) || attempt+1 >= tries {
			return v, err
		}
		waited := obs.Wait(ctx, "retry")
		time.Sleep(time.Duration(rand.Float64() * float64(min(limit, base<<attempt))))
		waited(nil)
	}
}
