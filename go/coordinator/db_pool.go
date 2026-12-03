package main

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"time"

	"fleet/errtrack"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func dbTimeout(key string, defaultMs int) time.Duration {
	if timeout := envMs(key, defaultMs); timeout > 0 {
		return timeout
	}
	return time.Duration(defaultMs) * time.Millisecond
}

func dbTimeoutMillis(key string, defaultMs int) string {
	return strconv.FormatInt(dbTimeout(key, defaultMs).Milliseconds(), 10)
}

var errDBAcquireTimeout = errors.New("coordinator database checkout timed out")
var errDBPoolExhausted = errors.New("coordinator PostgreSQL pool exhausted")

type dbPoolTracer struct {
	name      string
	timeout   time.Duration
	lastAlert atomic.Pointer[time.Time]
}

type dbCheckoutKey struct{}

type dbCheckout struct {
	started time.Time
	cancel  context.CancelFunc
}

// pgx installs its pool hooks through the connection's query tracer. Queries
// keep their existing instrumentation and operation context after checkout.
func (*dbPoolTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (*dbPoolTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (t *dbPoolTracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	ctx, cancel := context.WithTimeoutCause(ctx, t.timeout, errDBAcquireTimeout)
	return context.WithValue(ctx, dbCheckoutKey{}, dbCheckout{started: time.Now(), cancel: cancel})
}

func (t *dbPoolTracer) TraceAcquireEnd(ctx context.Context, pool *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	checkout := ctx.Value(dbCheckoutKey{}).(dbCheckout)
	defer checkout.cancel()
	if !errors.Is(data.Err, context.DeadlineExceeded) || context.Cause(ctx) != errDBAcquireTimeout {
		return
	}
	stats := pool.Stat()
	if stats.AcquiredConns() != stats.MaxConns() {
		return
	}
	_, span := obs.StartAt(obs.WithRun(ctx, obs.Run{}), "db.pool.exhausted", obs.KindCheck, checkout.started)
	span.Set("fleet.pool", t.name)
	slots := strconv.Itoa(int(stats.MaxConns()))
	span.Set("fleet.pool.slots", slots)
	span.End(errDBPoolExhausted)

	now := time.Now()
	last := t.lastAlert.Load()
	if (last == nil || now.Sub(*last) >= time.Minute) && t.lastAlert.CompareAndSwap(last, &now) {
		errtrack.Capture(errDBPoolExhausted, map[string]string{"pool": t.name, "slots": slots})
	}
}
