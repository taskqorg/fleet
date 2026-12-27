package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fleet/errtrack"
	"fleet/obs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	meter     *statementMeter
	lastAlert atomic.Pointer[time.Time]

	mu      sync.Mutex
	holders map[*pgx.Conn]dbPoolHolder
}

type dbCheckoutKey struct{}

type dbPoolOperationKey struct{}

type spendAdmissionKey struct{}

// Each Store attempt has its own checkout end so the BEGIN boundary stays
// separate even when a read retries.
type spendReadAdmission struct{ checkoutEnd time.Time }

// Only registered operations, matched route patterns and named passes supply labels.
func withDBPoolOperation(ctx context.Context, operation string) context.Context {
	return context.WithValue(ctx, dbPoolOperationKey{}, operation)
}

type dbPoolHolder struct {
	operation string
	acquired  time.Time
}

type dbCheckout struct {
	started time.Time
	cancel  context.CancelFunc
}

type dbRowLockSpanKey struct{}

// dbStatementKey carries the running statement from TraceQueryStart to TraceQueryEnd.
type dbStatementKey struct{}

// Trace the row-lock queries at the pool boundary so all callers, including
// terminal receipts and savepoints, retain their existing lock scopes.
func (t *dbPoolTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	ctx = context.WithValue(ctx, dbStatementKey{}, t.meter.start(ctx, conn, t.name, statementTimeoutName(data.SQL), data.SQL))
	if t.name != "write" {
		return ctx
	}
	var name, executionID string
	switch {
	case strings.HasPrefix(data.SQL, "-- name: DispLockExecutionTask :exec\n"):
		name = "tx.row-lock-wait.execution-task"
		if len(data.Args) == 1 {
			executionID, _ = data.Args[0].(string)
		}
	case strings.HasPrefix(data.SQL, "-- name: TaskLifecycleLock :exec\n"):
		name = "tx.row-lock-wait.task-lifecycle"
	default:
		return ctx
	}
	tx, _ := ctx.Value(txKey{}).(pgx.Tx)
	if !txHasLock(tx, GLOBAL) {
		return ctx
	}
	_, span := obs.Start(ctx, name, obs.KindInternal)
	if parent := obs.From(ctx); parent != nil {
		span.ExecutionID, span.TaskID = parent.ExecutionID, parent.TaskID
	}
	if executionID != "" {
		span.ExecutionID = &executionID
	}
	return context.WithValue(ctx, dbRowLockSpanKey{}, span)
}

func (t *dbPoolTracer) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	if running, _ := ctx.Value(dbStatementKey{}).(*runningStatement); running != nil {
		t.meter.end(ctx, conn, running, data.Err)
		obs.From(ctx).Statement(running.statement, time.Since(running.since))
		reportStatementTimeout(ctx, t.name, running.statement, data.Err)
	}
	span, _ := ctx.Value(dbRowLockSpanKey{}).(*obs.Span)
	span.End(data.Err)
}

// A batch reports only its end to the tracer on every path (a cached-statement Exec error skips TraceBatchQuery), and
// pgx cannot say which statement of the batch timed out, so the event names the batch's statements.
// pgx can call TraceBatchEnd twice for one batch (an early error, then the caller's Close), so a batch counts and reports once.
type dbBatchKey struct{}

type dbBatch struct {
	*runningStatement
	ended atomic.Bool
}

func (t *dbPoolTracer) TraceBatchStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchStartData) context.Context {
	var names, sql []string
	for _, q := range data.Batch.QueuedQueries {
		if name := statementTimeoutName(q.SQL); !slices.Contains(names, name) {
			names, sql = append(names, name), append(sql, q.SQL)
		}
	}
	return context.WithValue(ctx, dbBatchKey{}, &dbBatch{runningStatement: t.meter.start(ctx, conn, t.name, strings.Join(names, ","), sql...)})
}

func (*dbPoolTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (t *dbPoolTracer) TraceBatchEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceBatchEndData) {
	b, _ := ctx.Value(dbBatchKey{}).(*dbBatch)
	if b == nil || !b.ended.CompareAndSwap(false, true) {
		return
	}
	t.meter.end(ctx, conn, b.runningStatement, data.Err)
	obs.From(ctx).Statement(b.statement, time.Since(b.since))
	reportStatementTimeout(ctx, t.name, b.statement, data.Err)
}

// commandWords are the first words that name a statement without a sqlc name. A closed list: no other text of a
// statement can reach a span name.
var commandWords = []string{"begin", "commit", "rollback", "savepoint", "release", "set", "listen", "unlisten", "notify",
	"select", "with", "insert", "update", "delete", "lock", "explain"}

// statementTimeoutName: the sqlc name of a statement ("-- name: X :many"), else "sql.<command word>" (transaction
// control that pgx sends, settings, built SQL), or "unnamed".
func statementTimeoutName(sql string) string {
	if rest, ok := strings.CutPrefix(strings.TrimSpace(sql), "-- name: "); ok {
		if name, _, _ := strings.Cut(rest, " "); name != "" {
			return name
		}
	}
	if words := strings.Fields(sql); len(words) > 0 {
		if word := strings.ToLower(strings.TrimSuffix(words[0], ";")); slices.Contains(commandWords, word) {
			return commandStatement + word
		}
	}
	return "unnamed"
}

// isStatementTimeout: SQLSTATE 57014 also covers a user cancel; only the statement-timeout diagnostic is a timeout.
func isStatementTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "57014" && pgErr.Message == "canceling statement due to statement timeout"
}

// reportStatementTimeout names the operation, pool and statement of a statement timeout. The request's own 500 carries
// neither (FLEET-COORDINATOR-29 had no way to tell which query timed out), so this one event per timeout does.
func reportStatementTimeout(ctx context.Context, pool, stmt string, err error) {
	if !isStatementTimeout(err) {
		return
	}
	op := statementOperation(ctx)
	if op == "db_explain" {
		return // its own 20 s limit (dbExplainTimeout) is intended, not a fault
	}
	log.Printf("statement timeout: pool=%s operation=%s statement=%s", pool, op, stmt)
	errtrack.Capture(fmt.Errorf("statement timeout in %s", stmt), map[string]string{"pool": pool, "operation": op, "statement": stmt})
}

func (t *dbPoolTracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	ctx, cancel := context.WithTimeoutCause(ctx, t.timeout, errDBAcquireTimeout)
	return context.WithValue(ctx, dbCheckoutKey{}, dbCheckout{started: time.Now(), cancel: cancel})
}

func (t *dbPoolTracer) TraceAcquireEnd(ctx context.Context, pool *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	checkout := ctx.Value(dbCheckoutKey{}).(dbCheckout)
	defer checkout.cancel()
	operation, _ := ctx.Value(dbPoolOperationKey{}).(string)
	// Keep checkout separate from statement timings on reads with a latency tail.
	serverTiming := inboxReadTiming(operation) || operation == "problems_list" || operation == "route_health_list"
	if serverTiming {
		recordPhase(ctx, "pool.checkout."+t.name, time.Since(checkout.started))
	}
	if serverTiming || readLatencyTrace(operation) {
		if obs.From(ctx) != nil {
			_, span := obs.StartAt(ctx, "db.pool.checkout", obs.KindInternal, checkout.started)
			span.Set("fleet.pool", t.name)
			span.Set("fleet.operation", operation)
			span.End(data.Err)
		}
	}
	if data.Err == nil && data.Conn != nil {
		if admission, _ := ctx.Value(spendAdmissionKey{}).(*spendReadAdmission); admission != nil {
			_, span := obs.StartAt(ctx, "spend_summary.pool-checkout", obs.KindInternal, checkout.started)
			span.End(nil)
			admission.checkoutEnd = time.Now()
		}
		if t.name == "write" {
			if label := writeOperation(ctx); label != "unknown" {
				operation = label
			}
		}
		if operation == "" {
			operation = "unknown"
		}
		holder := dbPoolHolder{operation: operation, acquired: time.Now()}
		t.mu.Lock()
		if t.holders == nil {
			t.holders = make(map[*pgx.Conn]dbPoolHolder)
		}
		t.holders[data.Conn] = holder
		t.mu.Unlock()
	}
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
	t.recordHolders(span)
	span.End(errDBPoolExhausted)

	now := time.Now()
	last := t.lastAlert.Load()
	if (last == nil || now.Sub(*last) >= time.Minute) && t.lastAlert.CompareAndSwap(last, &now) {
		errtrack.Capture(errDBPoolExhausted, map[string]string{"pool": t.name, "slots": slots})
	}
}

func (t *dbPoolTracer) TraceRelease(_ *pgxpool.Pool, data pgxpool.TraceReleaseData) {
	t.mu.Lock()
	delete(t.holders, data.Conn)
	t.mu.Unlock()
	t.meter.release(data.Conn)
}

func (t *dbPoolTracer) recordHolders(span *obs.Span) {
	t.mu.Lock()
	now := time.Now()
	holders := make([]dbPoolHolder, 0, len(t.holders))
	for _, holder := range t.holders {
		holders = append(holders, holder)
	}
	t.mu.Unlock()

	slices.SortFunc(holders, func(a, b dbPoolHolder) int { return a.acquired.Compare(b.acquired) })
	span.Set("fleet.pool.holder_count", strconv.Itoa(len(holders)))
	for i, holder := range holders {
		key := "fleet.pool.holder." + strconv.Itoa(i)
		span.Set(key+".operation", holder.operation)
		span.Set(key+".age_ms", strconv.FormatInt(now.Sub(holder.acquired).Milliseconds(), 10))
	}
}
