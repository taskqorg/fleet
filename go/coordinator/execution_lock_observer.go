package main

import (
	"context"
	"net"
	"net/netip"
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

type executionLockBackend struct {
	network, address string
	client           netip.AddrPort
	pid              uint32
}

func executionLockBackendOf(conn *pgx.Conn) executionLockBackend {
	pg := conn.PgConn()
	socket := pg.Conn()
	peer := socket.RemoteAddr()
	if peer == nil {
		return executionLockBackend{}
	}
	backend := executionLockBackend{network: peer.Network(), address: peer.String(), pid: pg.PID()}
	if local, ok := socket.LocalAddr().(*net.TCPAddr); ok {
		address := local.AddrPort()
		backend.client = netip.AddrPortFrom(address.Addr().Unmap().WithZone(""), address.Port())
	} else if backend.network != "unix" {
		return executionLockBackend{}
	}
	return backend
}

type executionLockObserver struct {
	config  *pgx.ConnConfig
	active  sync.Map // executionLockBackend -> *string, one label identity per Store write attempt
	pending atomic.Pointer[executionLockProbe]
}

type executionLockProbe struct {
	ctx    context.Context
	waiter executionLockBackend
	start  time.Time
	result chan executionLockSample
}

func init() { onStart(startExecutionLockObserver) }

func startExecutionLockObserver(ctx context.Context, a *App) {
	o := &a.store.lockObserver
	every(ctx, "", executionLockSampleAfter, func(context.Context) error {
		probe := o.pending.Load()
		if probe != nil && time.Since(probe.start) >= executionLockSampleAfter && o.pending.CompareAndSwap(probe, nil) {
			o.sample(probe)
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
		ctx: sampleCtx, waiter: executionLockBackendOf(tx.Conn()), start: start,
		result: make(chan executionLockSample, 1),
	}
	if o := t.lockObserver; probe.waiter.address != "" && o.pending.CompareAndSwap(nil, probe) {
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

func (o *executionLockObserver) sample(probe *executionLockProbe) {
	if probe.ctx.Err() != nil || o.config == nil {
		return
	}
	// Enforce the diagnostic's lifetime independently of the write. This
	// connection never checks out a slot from either application pool.
	ctx, cancel := context.WithTimeout(probe.ctx, executionLockSampleTimeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, o.config.Copy())
	if err != nil {
		return
	}
	defer conn.Close(ctx)
	peer := executionLockBackendOf(conn)
	waiter := probe.waiter
	// PIDs are local to a server, and a new connection can take a fallback route.
	if peer.network != waiter.network || peer.address != waiter.address {
		return
	}
	q := db.New(conn)
	if err := q.ExecutionLockReadOnly(ctx); err != nil {
		return
	}

	before := map[executionLockBackend]*string{}
	o.active.Range(func(backend, operation any) bool {
		before[backend.(executionLockBackend)] = operation.(*string)
		return true
	})
	if before[waiter] == nil {
		return
	}
	args := db.ExecutionLockBlockersParams{WaiterPid: int32(waiter.pid), WaiterClientPort: -1}
	if waiter.client.IsValid() {
		args.WaiterClientAddr = waiter.client.Addr().String()
		args.WaiterClientPort = int32(waiter.client.Port())
	}
	edges, err := q.ExecutionLockBlockers(ctx, args)
	received := time.Since(probe.start)
	if current, _ := o.active.Load(waiter); err != nil || current != before[waiter] {
		return
	}
	blockers := make([]executionLockBlocker, 0, len(edges))
	for _, edge := range edges {
		blocker := waiter
		blocker.pid = uint32(edge.BlockerPid)
		if waiter.client.IsValid() {
			address, err := netip.ParseAddr(edge.BlockerClientAddr)
			if err == nil && edge.BlockerClientPort > 0 && edge.BlockerClientPort <= 65535 {
				blocker.client = netip.AddrPortFrom(address.Unmap(), uint16(edge.BlockerClientPort))
			} else {
				blocker.client = netip.AddrPort{}
			}
		}
		operation := "unknown"
		direct := blocker.client.IsValid() || waiter.network == "unix" && edge.BlockerClientPort == -1
		if active, ok := o.active.Load(blocker); direct && ok && active == before[blocker] {
			operation = *before[blocker]
		}
		blockers = append(blockers, executionLockBlocker{kind: edge.Kind, operation: operation})
	}
	if len(blockers) != 0 {
		probe.result <- executionLockSample{received: received, blockers: blockers}
	}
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
