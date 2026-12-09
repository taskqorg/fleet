package main

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"fleet/coordinator/db"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

// Only the dispatcher, registered route patterns and internal passes supply labels.
type writeOperationKey struct{}

func withWriteOperation(ctx context.Context, label string) context.Context {
	return context.WithValue(ctx, writeOperationKey{}, label)
}

func writeOperation(ctx context.Context) string {
	if label, _ := ctx.Value(writeOperationKey{}).(string); label != "" {
		return label
	}
	if span := obs.From(ctx); span != nil && span.Kind == obs.KindPass {
		return span.Name
	}
	return "unknown"
}

type writeLockOperation struct {
	pid   uint32
	label string
}

type executionLockObserver struct {
	config  *pgx.ConnConfig
	active  sync.Map // backend PID -> *writeLockOperation, one identity per Store write attempt
	pending atomic.Pointer[executionLockProbe]
	wake    chan struct{}
}

type executionLockProbe struct {
	ctx    context.Context
	waiter uint32
	start  time.Time
	result chan executionLockSample
}

func init() { onStart(startExecutionLockObserver) }

func startExecutionLockObserver(ctx context.Context, a *App) {
	o := &a.store.lockObserver
	everyWake(ctx, "execution-lock-observer", 0, o.wake, false, func(ctx context.Context, _ bool) error {
		probe := o.pending.Swap(nil)
		if probe != nil {
			o.runProbe(ctx, probe)
		}
		return nil
	})
}

// The normal acquisitions in T-FLT-740 took under 1 ms and the measured
// contended calls took seconds. Sample once well inside that observed gap.
const (
	executionLockSampleAfter   = 100 * time.Millisecond
	executionLockSampleTimeout = time.Second
)

type executionLockBlocker struct{ kind, operation string }

type executionLockSample struct {
	received time.Duration
	blockers []executionLockBlocker
}

type executionLockObservation struct {
	acquisition time.Duration
	sample      executionLockSample
}

func (t *storeWriteTiming) observeExecutionLock(ctx context.Context, tx pgx.Tx, key string, start time.Time, lock func(context.Context, string) error) error {
	sampleCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	probe := &executionLockProbe{
		ctx: sampleCtx, waiter: tx.Conn().PgConn().PID(), start: start,
		result: make(chan executionLockSample, 1),
	}
	if o := t.lockObserver; o.wake != nil && o.pending.CompareAndSwap(nil, probe) {
		select {
		case o.wake <- struct{}{}:
		default:
		}
		defer o.pending.CompareAndSwap(probe, nil)
	}

	err := lock(ctx, key)
	elapsed := time.Since(start)
	if elapsed >= executionLockSampleAfter {
		observation := executionLockObservation{acquisition: elapsed}
		select {
		case sample := <-probe.result:
			if sample.received <= elapsed {
				observation.sample = sample
			}
		default:
		}
		t.lockObservations = append(t.lockObservations, observation)
	}
	return err
}

func (o *executionLockObserver) runProbe(ctx context.Context, probe *executionLockProbe) {
	timer := time.NewTimer(time.Until(probe.start.Add(executionLockSampleAfter)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-probe.ctx.Done():
		return
	case <-timer.C:
	}
	if ctx.Err() != nil || probe.ctx.Err() != nil {
		return
	}
	blockers := o.sample(probe.ctx, probe.waiter)
	if len(blockers) != 0 {
		probe.result <- executionLockSample{received: time.Since(probe.start), blockers: blockers}
	}
}

func (o *executionLockObserver) sample(ctx context.Context, waiter uint32) []executionLockBlocker {
	// Enforce the diagnostic's lifetime independently of the write. This
	// connection never checks out a slot from either application pool.
	ctx, cancel := context.WithTimeout(ctx, executionLockSampleTimeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, o.config.Copy())
	if err != nil {
		return nil
	}
	defer conn.Close(ctx)

	before := map[uint32]*writeLockOperation{}
	o.active.Range(func(pid, operation any) bool {
		before[pid.(uint32)] = operation.(*writeLockOperation)
		return true
	})
	if before[waiter] == nil {
		return nil
	}
	edges, err := db.New(conn).ExecutionLockBlockers(ctx, int32(waiter))
	if current, _ := o.active.Load(waiter); err != nil || current != before[waiter] {
		return nil
	}
	blockers := make([]executionLockBlocker, 0, len(edges))
	for _, edge := range edges {
		pid := uint32(edge.BlockerPid)
		operation := "unknown"
		if active, ok := o.active.Load(pid); ok && active == before[pid] {
			operation = before[pid].label
		}
		blockers = append(blockers, executionLockBlocker{kind: edge.Kind, operation: operation})
	}
	return blockers
}

func (o executionLockObservation) record(ctx context.Context) {
	blockers := o.sample.blockers
	if len(blockers) == 0 {
		blockers = []executionLockBlocker{{kind: "unknown", operation: "unknown"}}
	}
	for _, blocker := range blockers {
		_, span := obs.Start(ctx, "payload-storage.execution-lock-blocker", obs.KindCheck)
		span.Set("fleet.payload_storage.blocker_kind", blocker.kind)
		span.Set("fleet.payload_storage.blocker_operation", blocker.operation)
		span.Set("fleet.payload_storage.acquisition_us", strconv.FormatInt(o.acquisition.Microseconds(), 10))
		if o.sample.received != 0 {
			span.Set("fleet.payload_storage.sample_received_us", strconv.FormatInt(o.sample.received.Microseconds(), 10))
		}
		span.End(nil)
	}
}
