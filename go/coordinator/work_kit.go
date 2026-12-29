// The work kit (docs/designs/fleet-standard.md S6, DESIGN_RULES.md): the one scheduler of retried item work. A queue
// registers itself (kitRegister) with its period; the kit selects its due items, runs each step in one transaction,
// retries failures with exponential backoff written by one guarded statement into the item row's attempts,
// next_attempt_at and last_error, groups cohorts and bisects failed ones. Nothing per item is kept in memory: an item's
// retry state lives in its row. One wake channel, fleet_work, carries the name of the queue that has new work.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/contract"
	"fleet/obs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// kitClaim: one due item as its queue's selection saw it.
type kitClaim struct {
	Key      string
	Group    string // non-empty: may share a cohort transaction with claims of the same group
	Attempts int    // the item's attempts when selected
	Guard    []any  // what the selection (or the step) saw; the failure write applies only while it is still there
	// Call: work the step leaves to do after its transaction commits and outside any transaction (a provider call, object
	// I/O). The kit runs it and then the step again at once with its Result, which that next transaction records. A crash
	// or a failed record between the two loses Result: the queue's step reads what it committed before the call as an
	// outcome it cannot know, and never repeats an effect it cannot repeat safely.
	Call     func(ctx context.Context) any
	Result   any
	WaitLock time.Duration // when > 0, the step may wait up to WaitLock for its advisory locks instead of try-locking
	DueAt    time.Time     // optional: when the item became due (used by work-stalled to track oldest overdue item)
}

// kitRetry: how one failure of an item of a queue is written: attempts, next_attempt_at and last_error in Table's
// row(s) of the key, only while Guard (SQL over $5..., qualified by the table name) still holds. Upsert creates a
// missing row.
type kitRetry struct {
	Table, Key, Guard, Set string
	Upsert                 bool
	Class                  func(error) string
	// OnFail runs in the failure write's transaction (the ownership repair of an execution).
	OnFail func(q *Request, c *kitClaim, err error) error
}

// kitQueue: a queue of item work. Due selects at most limit due items at now; Step makes one item's transition and
// its effects; Batch (optional) does the same for a cohort of same-group claims. Neither opens a transaction. The
// running kit passes the queue every Period and on a fleet_work wake naming it, while On (nil: always) holds.
type kitQueue struct {
	Name   string
	Period time.Duration
	On     func() bool
	Limit  int
	Due    func(q *Request, now time.Time, limit int) ([]*kitClaim, error)
	Step   func(q *Request, now time.Time, c *kitClaim) error
	Batch  func(q *Request, now time.Time, cs []*kitClaim) error
	Retry  kitRetry
	// RetryStep uses Store.Write for a single step that needs to read and revalidate outside its write transaction.
	RetryStep bool
	// Workers (queues without Batch): how many claims of one pass run at once, so one slow Call (a provider call, a
	// script check) does not hold the others; 0 or 1 runs them one by one.
	Workers int
}

// kitQueues: the registered queues in registration (pass) order.
var kitQueues []*kitQueue

// kitRegister adds a queue to the kit; called from the owning file's init.
func kitRegister(q *kitQueue) {
	for _, o := range kitQueues {
		if o.Name == q.Name {
			panic("work kit: queue " + q.Name + " registered twice")
		}
	}
	if q.Period <= 0 || q.Limit <= 0 || q.Due == nil || q.Step == nil || q.Retry.Table == "" || q.Retry.Key == "" || q.Retry.Class == nil {
		panic("work kit: queue " + q.Name + " lacks its period, limit, selection, step or retry")
	}
	kitQueues = append(kitQueues, q)
}

// errKitSkip: the item cannot run now (a busy lock, a clearing build); it is tried again next pass, nothing is recorded.
// errKitAgain: the step learned something (a new scope) and runs again at once in a new transaction.
var (
	errKitSkip  = errors.New("work skipped this pass")
	errKitAgain = errors.New("work runs again")
)

type kitPassKey struct{}

type kitPassBusyKey struct{}

type kitLockWaitStateKey struct{}

type kitLockWaitState struct {
	waitKey  string
	deadline time.Time
}

// kitLock takes the advisory locks of a step: without waiting inside the kit's passes (a busy lock skips the item), waiting
// when a step runs on its own.
func kitLock(q *Request, keys ...string) error {
	err := acquireTxLocksMode(q.ctx(), q.tx, q.ctx().Value(kitPassKey{}) != nil, keys...)
	if errors.Is(err, errAdvisoryBusy) {
		return fmt.Errorf("%w: %w", errKitSkip, err)
	}
	return err
}

// kitOverdueWait: the lock wait of an item whose due time is more than taskWakeOverdueAfter past, so a queue that
// try-locks and skips under shared write contention still progresses; items not overdue keep the immediate skip.
func kitOverdueWait(now, due time.Time) time.Duration {
	if now.Sub(due) > taskWakeOverdueAfter {
		return taskWakeLockTimeout
	}
	return 0
}

// kitLockClaim takes the locks of a step: waiting up to the claim's WaitLock when set, else try-locking (kitLock).
func kitLockClaim(q *Request, c *kitClaim, keys ...string) error {
	if c.WaitLock > 0 {
		return kitLockWait(q, c.WaitLock, keys...)
	}
	return kitLock(q, keys...)
}

// kitLockWait takes the advisory locks of a step by waiting up to timeout (SET LOCAL lock_timeout, reset once held).
// When multiple locks are requested (such as GLOBAL and DISPATCH), it waits on one lock at a time while holding none
// and try-locks the remaining keys so it never holds GLOBAL while waiting for DISPATCH.
// A lock timeout (55P03) is converted to errKitSkip so it is never recorded as a failed attempt.
func kitLockWait(q *Request, timeout time.Duration, keys ...string) error {
	// Only lock_timeout bounds the wait: a statement timeout (57014) is not contention, so it is off while waiting
	// and restored once the locks are held. A failed wait aborts the transaction, which the caller rolls back.
	var prev string
	if err := q.tx.QueryRow(q.ctx(), `SELECT current_setting('statement_timeout')`).Scan(&prev); err != nil {
		return err
	}
	if _, err := q.tx.Exec(q.ctx(), `SELECT set_config('statement_timeout','0',true)`); err != nil {
		return err
	}
	waited := obs.Wait(q.ctx(), "kit-lock")
	err := kitLockWaitLocked(q, timeout, keys...)
	waited(err)
	if err == nil {
		_, err = q.tx.Exec(q.ctx(), `SELECT set_config('statement_timeout',$1,true)`, prev)
	}
	return err
}

func kitLockWaitLocked(q *Request, timeout time.Duration, keys ...string) error {
	var err error
	if len(keys) > 1 {
		waitKey := ""
		rem := timeout
		st, _ := q.ctx().Value(kitLockWaitStateKey{}).(*kitLockWaitState)
		if st != nil {
			waitKey = st.waitKey
			if !st.deadline.IsZero() {
				rem = time.Until(st.deadline)
				if rem <= 0 {
					if waitKey == "" {
						waitKey = keys[0]
					}
					return fmt.Errorf("%w: %w", errKitSkip, advisoryBusyError(waitKey))
				}
			}
		}
		if waitKey == "" {
			if slices.Contains(keys, DISPATCH) {
				waitKey = DISPATCH
			} else {
				waitKey = keys[len(keys)-1]
			}
		}
		err = acquireTxLocksWaitOneTryRest(q.ctx(), q.tx, rem, waitKey, keys...)
		var tryBusy advisoryTryBusyError
		if st != nil && errors.As(err, &tryBusy) {
			return err
		}
	} else {
		err = acquireTxLocksTimeout(q.ctx(), q.tx, timeout, keys...)
	}
	if errors.Is(err, errAdvisoryBusy) {
		return fmt.Errorf("%w: %w", errKitSkip, err)
	}
	return err
}

// Retry pause: base*2^attempts plus up to half a step of jitter, never above the maximum (there, up to a quarter below
// it), as client-go's workqueue limiter with wait.Jitter. Success resets attempts.
var (
	kitRetryBase = max(envMs("FLEET_WORK_RETRY_BASE_MS", 100), time.Millisecond)
	kitRetryMax  = max(envMs("FLEET_WORK_RETRY_MAX_MS", 5*60*1000), kitRetryBase)
)

// kitFailingAttempts: the attempts after which an item's pause has reached the maximum; from then on it is failing.
func kitFailingAttempts() int {
	n := 0
	for n < 62 && float64(kitRetryBase)*math.Pow(2, float64(n)) < float64(kitRetryMax) {
		n++
	}
	return n + 1
}

// kitRetryEvery: the maximum pause as the owner reads it.
func kitRetryEvery() string {
	n, unit := kitRetryMax.Seconds(), "second"
	if kitRetryMax >= time.Minute {
		n, unit = kitRetryMax.Minutes(), "minute"
	}
	if n != 1 {
		unit += "s"
	}
	return strconv.FormatFloat(n, 'f', -1, 64) + " " + unit
}

type workKit struct {
	a      *App
	now    func() time.Time
	cohort int
	queues []*kitQueue
	mu     sync.Mutex
	rng    *rand.Rand
	health map[string]*kitHealthState
}

type kitHealthState struct {
	failures    int
	until       time.Time
	busySince   time.Time
	busyLock    string
	busyFromDue bool
	working     map[string]bool // the items a worker of the current pass runs, by key
}

// kitQueueHealth: a queue whose own bookkeeping (selection, a failure write) keeps failing backs off as a whole,
// or whose steps keep skipping on a busy lock.
type kitQueueHealth struct {
	Queue       string
	Failures    int
	BusySince   time.Time
	BusyLock    string
	BusyFromDue bool
}

func newWorkKit(a *App, now func() time.Time, seed uint64) *workKit {
	k := &workKit{a: a, now: now, cohort: resourceCohortSize, rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), health: map[string]*kitHealthState{}}
	k.queues = kitQueues
	for _, q := range k.queues {
		k.health[q.Name] = &kitHealthState{working: map[string]bool{}}
	}
	return k
}

var kitDefault sync.Map // *App -> *workKit, for steps run outside a started processor

// kitOf: the processor's kit of a, or one with the real clock.
func kitOf(a *App) *workKit {
	if k, ok := kitDefault.Load(a); ok {
		return k.(*workKit)
	}
	k, _ := kitDefault.LoadOrStore(a, newWorkKit(a, time.Now, uint64(time.Now().UnixNano())))
	return k.(*workKit)
}

// backoff: the pause after a failure that follows attempts earlier ones.
func (k *workKit) backoff(attempts int) time.Duration {
	k.mu.Lock()
	r := k.rng.Float64()
	k.mu.Unlock()
	d := float64(kitRetryBase) * math.Pow(2, float64(min(max(attempts, 0), 62)))
	limit := float64(kitRetryMax)
	if d < limit {
		return time.Duration(d + r*min(d/2, limit-d))
	}
	return time.Duration(limit * (1 - r/4))
}

// kitHealth: the queues whose bookkeeping is failing or that are skipping on busy locks, for the work-stalled rule.
func (k *workKit) kitHealth() []kitQueueHealth {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []kitQueueHealth
	for _, q := range k.queues {
		if h := k.health[q.Name]; h.failures > 0 || !h.busySince.IsZero() {
			out = append(out, kitQueueHealth{Queue: q.Name, Failures: h.failures, BusySince: h.busySince, BusyLock: h.busyLock, BusyFromDue: h.busyFromDue})
		}
	}
	return out
}

func (k *workKit) setWorking(q *kitQueue, key string, on bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if on {
		k.health[q.Name].working[key] = true
	} else {
		delete(k.health[q.Name].working, key)
	}
}

// workingOn: the items that workers of the named queue run now.
func (k *workKit) workingOn(name string) []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Sorted(maps.Keys(k.health[name].working))
}

type kitSkippedClaim struct {
	dueAt time.Time
	lock  string
	guard []any
}

type kitPassBusy struct {
	mu       sync.Mutex
	hadSkip  bool
	lock     string
	timedOut bool
	skipped  map[string]kitSkippedClaim
}

func (pb *kitPassBusy) noteSkip(lock string, c *kitClaim, waited bool) {
	pb.mu.Lock()
	defer pb.mu.Unlock()
	pb.hadSkip = true
	if waited {
		pb.timedOut = true
	}
	if pb.lock == "" {
		pb.lock = lock
	}
	if c != nil && !c.DueAt.IsZero() {
		if pb.skipped == nil {
			pb.skipped = map[string]kitSkippedClaim{}
		}
		pb.skipped[c.Key] = kitSkippedClaim{dueAt: c.DueAt, lock: lock, guard: slices.Clone(c.Guard)}
	}
}

func (pb *kitPassBusy) noteBatchSkip(lock string, cs []*kitClaim) {
	pb.mu.Lock()
	defer pb.mu.Unlock()
	pb.hadSkip = true
	if pb.lock == "" {
		pb.lock = lock
	}
	for _, c := range cs {
		if !c.DueAt.IsZero() {
			if pb.skipped == nil {
				pb.skipped = map[string]kitSkippedClaim{}
			}
			pb.skipped[c.Key] = kitSkippedClaim{dueAt: c.DueAt, lock: lock, guard: slices.Clone(c.Guard)}
		}
	}
}

func (pb *kitPassBusy) isTimedOut() bool {
	pb.mu.Lock()
	defer pb.mu.Unlock()
	return pb.timedOut
}

func kitGuardEqual(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func oldestDueOf(cs []*kitClaim) time.Time {
	var oldest time.Time
	for _, c := range cs {
		if !c.DueAt.IsZero() && (oldest.IsZero() || c.DueAt.Before(oldest)) {
			oldest = c.DueAt
		}
	}
	return oldest
}

func (k *workKit) clearBusy(q *kitQueue) {
	k.mu.Lock()
	h := k.health[q.Name]
	h.busySince = time.Time{}
	h.busyLock = ""
	h.busyFromDue = false
	k.mu.Unlock()
}

func (k *workKit) finishPassBusy(ctx context.Context, q *kitQueue, now time.Time, pb *kitPassBusy) error {
	pb.mu.Lock()
	hadSkip, fallbackLock := pb.hadSkip, pb.lock
	skipped := pb.skipped
	pb.mu.Unlock()

	var oldestDue time.Time
	lock := fallbackLock
	if hadSkip && len(skipped) > 0 {
		// Revalidate the identity and revision of skipped claims so a wake that was
		// concurrently resolved or rescheduled cannot raise a false stall or be
		// misattributed to another unattempted wake. On read failure, clear prior
		// busy state and report the error through queue bookkeeping.
		var still []*kitClaim
		if err := k.read(ctx, func(r *Request) error {
			var err error
			still, err = q.Due(r, now, q.Limit)
			return err
		}); err != nil {
			k.clearBusy(q)
			return fmt.Errorf("work %s busy recheck: %w", q.Name, err)
		}
		matched := false
		for _, c := range still {
			sc, ok := skipped[c.Key]
			if !ok || !kitGuardEqual(c.Guard, sc.guard) {
				continue
			}
			matched = true
			due := c.DueAt
			if due.IsZero() {
				due = sc.dueAt
			}
			if oldestDue.IsZero() || due.Before(oldestDue) {
				oldestDue = due
				lock = sc.lock
			}
		}
		if !matched {
			hadSkip = false
			oldestDue = time.Time{}
			lock = ""
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	h := k.health[q.Name]
	if !hadSkip {
		h.busySince = time.Time{}
		h.busyLock = ""
		h.busyFromDue = false
		return nil
	}
	if !oldestDue.IsZero() {
		h.busySince = oldestDue
		h.busyLock = lock
		h.busyFromDue = true
		return nil
	}
	if h.busySince.IsZero() {
		h.busySince = now
		h.busyLock = lock
		h.busyFromDue = false
	}
	return nil
}

func (k *workKit) noteBusySkip(q *kitQueue, lock string, dueAt time.Time) {
	now := k.now()
	k.mu.Lock()
	h := k.health[q.Name]
	if !dueAt.IsZero() {
		if h.busySince.IsZero() || dueAt.Before(h.busySince) {
			h.busySince = dueAt
			h.busyLock = lock
			h.busyFromDue = true
		}
	} else if h.busySince.IsZero() {
		h.busySince = now
		h.busyLock = lock
		h.busyFromDue = false
	}
	k.mu.Unlock()
}

func (k *workKit) sick(q *kitQueue, now time.Time) {
	k.mu.Lock()
	h := k.health[q.Name]
	f := h.failures
	h.failures++
	k.mu.Unlock()
	d := k.backoff(f)
	k.mu.Lock()
	h.until = now.Add(d)
	k.mu.Unlock()
}

func (k *workKit) well(q *kitQueue) {
	k.mu.Lock()
	k.health[q.Name].failures = 0
	k.mu.Unlock()
}

func (k *workKit) queue(name string) *kitQueue { return kitQueueNamed(name) }

// read runs fn in one read-only transaction.
func (k *workKit) read(ctx context.Context, fn func(q *Request) error) error {
	return k.a.store.readOnce(context.WithValue(ctx, backgroundTxKey{}, true), backgroundRequest(ctx, k.a, nil), fn)
}

// tx runs fn in one write transaction attempt.
func (k *workKit) tx(ctx context.Context, fn func(q *Request) error) error {
	return k.a.store.writeOnce(ctx, backgroundRequest(ctx, k.a, nil), nil, fn)
}

// txRetried uses Store.Write for transaction retries and unlocked reads needed before revalidation.
func (k *workKit) txRetried(ctx context.Context, fn func(q *Request) error) error {
	return k.a.store.Write(ctx, backgroundRequest(ctx, k.a, nil), nil, fn)
}

// passQueue runs q once: select its due items, run them, write their failures.
func (k *workKit) passQueue(ctx context.Context, q *kitQueue) error {
	ctx = context.WithValue(ctx, kitPassKey{}, true)
	if ctx.Value(writeOperationKey{}) == nil {
		ctx = withWriteOperation(ctx, "work:"+q.Name)
	}
	now := k.now()
	k.mu.Lock()
	waiting := now.Before(k.health[q.Name].until)
	k.mu.Unlock()
	if waiting {
		return nil
	}
	var claims []*kitClaim
	err := k.read(ctx, func(r *Request) error {
		var err error
		claims, err = q.Due(r, now, q.Limit)
		return err
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		k.clearBusy(q)
		k.sick(q, now)
		return fmt.Errorf("work %s selection: %w", q.Name, err)
	}
	if len(claims) > 0 { // an idle selection is no pass: the statement meter holds its cost
		var span *obs.Span
		ctx, span = obs.Start(ctx, "pass.work."+q.Name, obs.KindPass)
		items := uint64(len(claims))
		span.Items = &items
		defer span.End(nil)
	}
	pb := &kitPassBusy{}
	stepErr, bookErr := k.run(context.WithValue(ctx, kitPassBusyKey{}, pb), q, now, claims)
	if ctx.Err() == nil {
		bookErr = errors.Join(bookErr, k.finishPassBusy(ctx, q, now, pb))
	}
	if bookErr != nil {
		k.sick(q, now)
	} else {
		k.well(q)
	}
	return errors.Join(stepErr, bookErr)
}

// run runs claims of q: same-group claims as cohorts (a failed cohort is retried in halves down to single steps), the
// rest one by one. It returns the steps' errors and the errors of the kit's own failure writes.
func (k *workKit) run(ctx context.Context, q *kitQueue, now time.Time, claims []*kitClaim) (stepErr, bookErr error) {
	pb, _ := ctx.Value(kitPassBusyKey{}).(*kitPassBusy)
	var mu sync.Mutex
	single := func(c *kitClaim) {
		if pb != nil && pb.isTimedOut() && c.WaitLock > 0 {
			cp := *c
			cp.WaitLock = 0
			c = &cp
		}
		k.setWorking(q, c.Key, true)
		s, b := k.one(context.WithValue(ctx, workItemKey{}, c.Key), q, now, c)
		k.setWorking(q, c.Key, false)
		mu.Lock()
		stepErr, bookErr = errors.Join(stepErr, s), errors.Join(bookErr, b)
		mu.Unlock()
	}
	if q.Batch == nil && q.Workers > 1 {
		var wg sync.WaitGroup
		slots := make(chan struct{}, q.Workers)
		for _, c := range claims {
			if ctx.Err() != nil {
				break
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				continue
			}
			wg.Add(1)
			go func(c *kitClaim) {
				defer func() { <-slots; wg.Done() }()
				single(c)
			}(c)
		}
		wg.Wait()
		return errors.Join(stepErr, ctx.Err()), bookErr
	}
	batch := func(cs []*kitClaim) error {
		batchCtx, span := obs.Start(ctx, "work."+q.Name+".batch", obs.KindInternal)
		items := uint64(len(cs))
		span.Items = &items
		err := k.tx(batchCtx, func(r *Request) error { return q.Batch(r, now, cs) })
		if errors.Is(err, errKitSkip) {
			span.Outcome = obs.Refused
			span.End(nil)
		} else {
			span.End(err)
		}
		if err != nil {
			var busy advisoryBusyError
			if errors.As(err, &busy) {
				if pb != nil {
					pb.noteBatchSkip(string(busy), cs)
				} else {
					k.noteBusySkip(q, string(busy), oldestDueOf(cs))
				}
			}
		}
		return err
	}
	for _, cohort := range kitCohorts(claims, k.cohort) {
		if ctx.Err() != nil {
			return errors.Join(stepErr, ctx.Err()), bookErr
		}
		if len(cohort) == 1 || q.Batch == nil {
			for _, c := range cohort {
				single(c)
			}
			continue
		}
		kitBisectCtx(ctx, cohort, batch, single)
	}
	return stepErr, bookErr
}

// kitBisectCtx: a failed cohort left no subset applied; its halves are tried again, a single claim takes its own step with
// its own retry. One failing claim among n costs about 2*log2(n) cohort transactions. A skipped cohort waits for the
// next pass whole.
func kitBisectCtx(ctx context.Context, cs []*kitClaim, batch func([]*kitClaim) error, single func(*kitClaim)) {
	if ctx.Err() != nil {
		return
	}
	if len(cs) == 1 {
		single(cs[0])
		return
	}
	if err := batch(cs); err == nil || errors.Is(err, errKitSkip) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
		return
	}
	mid := len(cs) / 2
	kitBisectCtx(ctx, cs[:mid], batch, single)
	kitBisectCtx(ctx, cs[mid:], batch, single)
}

// kitCohorts keeps first-unconsumed priority and order within the selected claims: each claim with a group gathers the
// later claims of its group (at most size), so other groups between them do not fragment cohorts.
func kitCohorts(claims []*kitClaim, size int) [][]*kitClaim {
	consumed := make([]bool, len(claims))
	var out [][]*kitClaim
	for i, c := range claims {
		if consumed[i] {
			continue
		}
		consumed[i] = true
		cohort := []*kitClaim{c}
		for j := i + 1; c.Group != "" && j < len(claims) && len(cohort) < size; j++ {
			if !consumed[j] && claims[j].Group == c.Group {
				consumed[j] = true
				cohort = append(cohort, claims[j])
			}
		}
		out = append(out, cohort)
	}
	return out
}

// one runs one claim's step and, if it fails, writes its failure.
func (k *workKit) one(ctx context.Context, q *kitQueue, now time.Time, c *kitClaim) (stepErr, bookErr error) {
	pb, _ := ctx.Value(kitPassBusyKey{}).(*kitPassBusy)
	switch q.Name {
	case "pipeline", "telegram-intake", "telegram-send", "telegram-reply":
		if !k.a.updateDrain.Enter(q.Name == "pipeline") {
			return nil, nil
		}
		defer k.a.updateDrain.Leave()
	}
	ctx, span := obs.Start(ctx, "work."+q.Name, obs.KindInternal)
	if kitItemName.MatchString(c.Key) {
		span.Set("fleet.item", c.Key)
	}
	err := k.step(ctx, q, now, c)
	if errors.Is(err, errKitSkip) {
		span.Outcome = obs.Refused // a busy lock: the next pass runs it
		span.End(nil)
	} else {
		span.End(err)
	}
	if err == nil {
		return nil, nil
	}
	if errors.Is(err, errKitSkip) {
		var busy advisoryBusyError
		if errors.As(err, &busy) {
			if pb != nil {
				pb.noteSkip(string(busy), c, c.WaitLock > 0)
			} else {
				k.noteBusySkip(q, string(busy), c.DueAt)
			}
		}
		return nil, nil
	}
	if ctx.Err() != nil {
		return nil, nil
	}
	return err, k.fail(ctx, q, now, c, err)
}

// kitItemName: the item keys a span may name: ids, repository and number. Anything else (an address, a text) stays out.
var kitItemName = regexp.MustCompile(`^[A-Za-z0-9_.:/#-]{1,120}$`)

// kitCalls: the calls one item may make in one run of its step (a submit, a listing after an unknown submit, ...).
const kitCalls = 4

// step runs the step and the retry reset in one transaction; a step that learned something runs again at once, at most
// three times. A Call the committed step left runs outside any transaction, then the step again with its Result; that
// recording transaction is retried on conflicts, so a lost Result costs a crash or a real failure, not a busy row.
func (k *workKit) step(ctx context.Context, q *kitQueue, now time.Time, c *kitClaim) error {
	var err error
	stepCtx := ctx
	var waitState *kitLockWaitState
	if c.WaitLock > 0 {
		waitState = &kitLockWaitState{deadline: time.Now().Add(c.WaitLock)}
		stepCtx = context.WithValue(ctx, kitLockWaitStateKey{}, waitState)
	}
	for try, calls, lockRetries := 0, 0, 0; ; {
		c.Call = nil
		run := k.tx
		if q.RetryStep || c.Result != nil {
			run = k.txRetried
		}
		err = run(stepCtx, func(r *Request) error {
			if err := q.Step(r, now, c); err != nil {
				return err
			}
			if c.Call != nil {
				return nil // the item's retries reset once its record commits; a failed record keeps the selection's guard
			}
			return kitReset(r, q.Retry, c.Key, now)
		})
		var tryBusy advisoryTryBusyError
		if waitState != nil && errors.As(err, &tryBusy) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			rem := time.Until(waitState.deadline)
			if rem <= 0 {
				return fmt.Errorf("%w: %w", errKitSkip, advisoryBusyError(string(tryBusy)))
			}
			waitState.waitKey = string(tryBusy)
			lockRetries++
			if lockRetries >= 2 {
				k.mu.Lock()
				jitter := time.Duration(1+k.rng.IntN(5)) * time.Millisecond
				k.mu.Unlock()
				pause := min(jitter, rem)
				t := time.NewTimer(pause)
				select {
				case <-ctx.Done():
					t.Stop()
					return ctx.Err()
				case <-t.C:
				}
			}
			continue
		}
		c.Result = nil
		if err == nil && c.Call != nil && calls < kitCalls && ctx.Err() == nil {
			calls++
			c.Result = c.Call(ctx)
			continue
		}
		c.Call = nil
		if !errors.Is(err, errKitAgain) || try >= 2 {
			return err
		}
		try++
	}
}

// kitSchedule: the owner's item key of queue name is next due at at, its retries started afresh (a run waiting for
// its job, an experiment's next look). Called in the owner's step transaction.
func kitSchedule(q *Request, name, key string, at time.Time) error {
	return kitScheduleWithStatus(q, name, key, at, nil)
}

// kitScheduleWithStatus keeps an explanation visible for an item that is parked instead of retried.
func kitScheduleWithStatus(q *Request, name, key string, at time.Time, reason *string) error {
	rt := kitQueueNamed(name).Retry
	return exec(q, `UPDATE `+rt.Table+` SET attempts=0,last_error=$3,next_attempt_at=$2 WHERE `+rt.Key+`=$1`, key, at, reason)
}

// kitWake: a producer's new work for item key of queue name, in the producer's transaction: the item is due at now
// unless it is already due or its failures pause it, and the queue is woken through fleet_work. A missing row is
// nothing to do.
func kitWake(q *Request, name, key string, now time.Time) error {
	rt := kitQueueNamed(name).Retry
	tag, err := q.tx.Exec(q.ctx(), `UPDATE `+rt.Table+` SET next_attempt_at=$2 WHERE `+rt.Key+`=$1 AND attempts=0 AND next_attempt_at>$2`, key, now)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return kitNotify(q, name)
}

// kitNotify: queue name has new work (an owner inserted an item row): one fleet_work wake intent in q's transaction.
func kitNotify(q *Request, name string) error {
	kitQueueNamed(name)
	return exec(q, `SELECT fleet_enqueue_wake('fleet_work',$1)`, name)
}

func kitQueueNamed(name string) *kitQueue {
	for _, q := range kitQueues {
		if q.Name == name {
			return q
		}
	}
	panic("work kit: no queue " + name)
}

// kitReset: a successful step's item starts its retries afresh. A row still paused (another failure after the
// selection) keeps its pause.
func kitReset(q *Request, rt kitRetry, key string, now time.Time) error {
	return exec(q, `UPDATE `+rt.Table+` SET attempts=0,last_error=NULL WHERE `+rt.Key+`=$1 AND next_attempt_at<=$2 AND (attempts<>0 OR last_error IS NOT NULL)`, key, now)
}

// fail writes one failure of c: one guarded statement in its own transaction, so it records nothing once the guard
// is gone (the step committed after all, or the item changed).
func (k *workKit) fail(ctx context.Context, q *kitQueue, now time.Time, c *kitClaim, cause error) error {
	err := k.tx(ctx, func(r *Request) error { return k.recordFailure(r, q, now, c, cause) })
	if err != nil {
		return fmt.Errorf("work %s failure of %s not recorded: %w", q.Name, c.Key, err)
	}
	return nil
}

// recordFailure also lets a completed call commit its confirmed refusal and the retry together.
func (k *workKit) recordFailure(r *Request, q *kitQueue, now time.Time, c *kitClaim, cause error) error {
	rt := q.Retry
	next := now
	if t := k.now(); t.After(next) {
		next = t
	}
	next = next.Add(k.backoff(c.Attempts)) // from the failure, not the pass start: a lock wait must not eat the pause
	args := append([]any{c.Key, c.Attempts + 1, next, rt.Class(cause)}, c.Guard...)
	set := `attempts=$2,next_attempt_at=$3,last_error=$4` + rt.Set
	sql := `UPDATE ` + rt.Table + ` SET ` + set + ` WHERE ` + rt.Key + `=$1 AND ` + rt.Guard
	if rt.Upsert {
		sql = `INSERT INTO ` + rt.Table + `(` + rt.Key + `,attempts,next_attempt_at,last_error) VALUES($1,$2,$3,$4) ON CONFLICT(` + rt.Key + `) DO UPDATE SET ` + set + ` WHERE ` + rt.Guard
	}
	if err := exec(r, sql, args...); err != nil {
		return err
	}
	if rt.OnFail != nil {
		return rt.OnFail(r, c, cause)
	}
	return nil
}

// runOne runs one claim of the named queue as a pass would, waiting for its locks.
func (k *workKit) runOne(ctx context.Context, name string, c *kitClaim) error {
	q := k.queue(name)
	s, b := k.one(ctx, q, k.now(), c)
	return errors.Join(s, b)
}

// startWorkKit runs the kit: each queue whose On holds is passed every Period and at once on a fleet_work
// notification naming it (an empty payload names every queue); one pass at a time.
func init() { onStart(startWorkKit) }

func startWorkKit(ctx context.Context, a *App) {
	k := kitOf(a)
	var queues []*kitQueue
	for _, q := range k.queues {
		if q.On == nil || q.On() {
			queues = append(queues, q)
		}
	}
	if len(queues) == 0 {
		return
	}
	bg := backgroundTracker(ctx)
	wake := make(chan string, 64)
	if bg.tryAdd() {
		go func() {
			defer bg.done()
			kitListen(ctx, a.store.pool.Config().ConnConfig.ConnString(), wake)
		}()
	}
	// Each lane (the queue name up to its first '-': resource-build, resource-repair and resource-work are one) has its own
	// loop, one pass at a time, so one lane's slow work (a pipeline's provider call) never holds another's.
	lanes := map[string][]*kitQueue{}
	var order []string
	for _, q := range queues {
		lane, _, _ := strings.Cut(q.Name, "-")
		if lanes[lane] == nil {
			order = append(order, lane)
		}
		lanes[lane] = append(lanes[lane], q)
	}
	wakes := make(map[string]chan string, len(lanes))
	for _, lane := range order {
		w := make(chan string, 64)
		wakes[lane] = w
		if bg.tryAdd() {
			qs := lanes[lane]
			go func() {
				defer bg.done()
				kitLoop(ctx, k, qs, w)
			}()
		}
	}
	if bg.tryAdd() {
		go func() {
			defer bg.done()
			for {
				select {
				case <-ctx.Done():
					return
				case name := <-wake:
					lane, _, _ := strings.Cut(name, "-")
					for l, w := range wakes {
						if name == "" || l == lane {
							select {
							case w <- name:
							default:
							}
						}
					}
				}
			}
		}()
	}
}

// kitBusyRetry: a pass that left a due item skipped on a busy lock passes its queue again this soon, doubling while
// the skip repeats and never later than the queue's period, so a short writer holding the lock does not delay the
// item by a whole period.
var kitBusyRetry = 100 * time.Millisecond

// busyPending: the last pass of q left a due item skipped on a busy lock.
func (k *workKit) busyPending(q *kitQueue) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	h := k.health[q.Name]
	return h != nil && !h.busySince.IsZero()
}

// kitBusyDelay: the pause before the next pass after the n-th consecutive busy-skipped pass (n from 0).
func kitBusyDelay(period time.Duration, n int) time.Duration {
	return min(period, kitBusyRetry<<min(n, 20))
}

// kitLoop passes each queue of one lane every Period and at once on a wake naming it (an empty name names every
// queue); one pass at a time. A pass that left a due item skipped on a busy lock passes again after kitBusyDelay.
func kitLoop(ctx context.Context, k *workKit, queues []*kitQueue, wake <-chan string) {
	next := make(map[string]time.Time, len(queues))
	busy := make(map[string]int, len(queues))
	timer := time.NewTimer(0)
	defer timer.Stop()
	for ctx.Err() == nil {
		now := time.Now()
		soonest := now.Add(time.Hour)
		for _, q := range queues {
			if ctx.Err() != nil {
				return
			}
			if !now.Before(next[q.Name]) {
				if err := k.passQueue(ctx, q); err != nil && ctx.Err() == nil {
					log.Printf("work kit: %v", err)
				}
				next[q.Name] = time.Now().Add(q.Period)
				if k.busyPending(q) {
					next[q.Name] = time.Now().Add(kitBusyDelay(q.Period, busy[q.Name]))
					busy[q.Name]++
				} else {
					busy[q.Name] = 0
				}
			}
			if next[q.Name].Before(soonest) {
				soonest = next[q.Name]
			}
		}
		timer.Reset(time.Until(soonest))
		select {
		case <-ctx.Done():
			return
		case name := <-wake:
			for _, q := range queues {
				if name == "" || name == q.Name {
					next[q.Name] = time.Time{}
				}
			}
		case <-timer.C:
		}
	}
}

// kitListen: one fleet_work listener per kit; a failed listener only delays work to each queue's period.
func kitListen(ctx context.Context, url string, wake chan<- string) {
	for ctx.Err() == nil {
		conn, err := pgx.Connect(ctx, url)
		if err == nil {
			_, err = conn.Exec(ctx, "LISTEN fleet_work")
			for err == nil {
				var n *pgconn.Notification
				if n, err = conn.WaitForNotification(ctx); err == nil {
					select {
					case wake <- n.Payload:
					default:
					}
				}
			}
			c, ccancel := context.WithTimeout(context.Background(), time.Second)
			_ = conn.Close(c)
			ccancel()
		}
		t := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

const kitBusyStallAfter = 5 * time.Minute

// workStalled: the work-stalled finding of a's kit, when the bookkeeping of one of its queues keeps failing
// or a queue's oldest busy-skipped due item has been overdue (or skipped when DueAt is unset) for more than 5 minutes.
// waiting says the same of pipeline runs that no worker has taken (recordedWaits), "" when there is none.
func workStalled(a *App, waiting string) (contract.Finding, bool) {
	v, ok := kitDefault.Load(a)
	if !ok {
		return contract.Finding{}, false
	}
	k := v.(*workKit)
	now := k.now()
	var failing []string
	var busy []string
	stalled := 0
	for _, h := range k.kitHealth() {
		qStalled := false
		if h.Failures >= kitFailingAttempts() {
			failing = append(failing, h.Queue)
			qStalled = true
		}
		if !h.BusySince.IsZero() && now.Sub(h.BusySince) > kitBusyStallAfter {
			age := now.Sub(h.BusySince).Round(time.Second)
			lock := h.BusyLock
			if lock == "" {
				lock = "unknown"
			}
			if h.BusyFromDue {
				busy = append(busy, fmt.Sprintf("%s (overdue %s, lock %s)", h.Queue, age, lock))
			} else {
				busy = append(busy, fmt.Sprintf("%s (skipped on lock %s for %s)", h.Queue, lock, age))
			}
			qStalled = true
		}
		if qStalled {
			stalled++
			if h.Queue == "pipeline" {
				waiting = "" // the reason is known
			}
		}
	}
	if waiting != "" {
		stalled++
	}
	if stalled == 0 {
		return contract.Finding{}, false
	}
	var parts []string
	if len(failing) > 0 {
		parts = append(parts, fmt.Sprintf("The work kit keeps failing to select or record the work of %s. Retry pauses are up to %s.", strings.Join(failing, ", "), kitRetryEvery()))
	}
	if len(busy) > 0 {
		parts = append(parts, fmt.Sprintf("Work kit queues skipped on busy locks: %s.", strings.Join(busy, ", ")))
	}
	if waiting != "" {
		parts = append(parts, waiting)
	}
	f := contract.Finding{Rule: "work-stalled", Subject: "work kit", Value: float64(stalled), Cause: "problem:work:stalled", Exemplars: []string{}}
	text(&f, strings.Join(parts, " "))
	return f, true
}
