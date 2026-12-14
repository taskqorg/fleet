package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fleet/obs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

// Requirement: overlapping Live polls share a successful stall result and leave a slot for me.
// Risk: repeated queries fill the pool or a later independent poll serves an old result.
func TestWorkStallsReadLeavesPoolAvailable(t *testing.T) {
	t.Setenv("FLEET_DB_ACQUIRE_TIMEOUT_MS", "1000")
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()
	if _, err := e.app.resolveAccess(ctx, testOwnerEmail); err != nil {
		t.Fatal(err)
	}
	blocker, err := e.ownerStore.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(e.ctx)
	if _, err := blocker.Exec(ctx, "LOCK TABLE problem IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	var successfulQueries atomic.Int32
	obs.SetSink(func(s *obs.Span) {
		if s.Name == "work_stalls_view.query" && s.Outcome == obs.OK {
			successfulQueries.Add(1)
		}
	})
	defer obs.SetSink(nil)

	call := func(ctx context.Context, name, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/ops/"+name, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for key, value := range e.ownerHeaders() {
			req.Header.Set(key, value)
		}
		response := httptest.NewRecorder()
		e.server.Config.Handler.ServeHTTP(response, req)
		return response
	}
	var reads sync.WaitGroup
	defer func() {
		cancel()
		reads.Wait()
	}()
	start := func(ctx context.Context, body string) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		reads.Go(func() { done <- call(ctx, "work_stalls_view", body) })
		return done
	}
	result := func(done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		select {
		case response := <-done:
			return response
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	pool := e.appStore.readPool
	queue := &e.appStore.workStallQueue
	waitForReaders := func(want int) {
		t.Helper()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			waiting, _ := queue.waiting()
			acquired := int(pool.Stat().AcquiredConns())
			if waiting+acquired == want {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("readers active=%d queued=%d, want %d total", acquired, waiting, want)
			case <-tick.C:
			}
		}
	}

	active, stopActive := context.WithCancel(ctx)
	defer stopActive()
	activeRead := start(active, "{}")
	waitForReaders(1)
	waiter, stopWaiter := context.WithCancel(ctx)
	defer stopWaiter()
	waitingRead := start(waiter, "{}")
	waitForReaders(2)
	slots := int(pool.Stat().MaxConns())
	remaining := []<-chan *httptest.ResponseRecorder{start(ctx, "{}")}
	waitForReaders(3)
	remaining = append(remaining, start(ctx, `{"projectIds":["specq"]}`))
	waitForReaders(4)
	for range max(1, slots-4) {
		remaining = append(remaining, start(ctx, "{}"))
	}
	waitForReaders(2 + len(remaining))
	if response := call(ctx, "me", "{}"); response.Code != http.StatusOK {
		t.Fatalf("me while work-stall reads are blocked: %d %s", response.Code, response.Body)
	}
	if acquired := pool.Stat().AcquiredConns(); acquired != 1 {
		t.Fatalf("work-stall reads acquired %d connections, want one", acquired)
	}
	stopWaiter()
	if response := result(waitingRead); response.Code == http.StatusOK {
		t.Fatal("cancelled queued read returned success")
	}
	stopActive()
	if response := result(activeRead); response.Code == http.StatusOK {
		t.Fatal("cancelled admitted read returned success")
	}
	if err := blocker.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for _, done := range remaining {
		if response := result(done); response.Code != http.StatusOK || response.Body.String() != "{\"stalls\":[]}\n" {
			t.Fatalf("read after cancellation and rollback: %d %s", response.Code, response.Body)
		}
	}
	if got := successfulQueries.Load(); got != 2 {
		t.Fatalf("overlapping polls completed %d queries, want one per filter set", got)
	}
	if response := call(ctx, "work_stalls_view", "{}"); response.Code != http.StatusOK {
		t.Fatalf("sequential poll: %d %s", response.Code, response.Body)
	}
	if got := successfulQueries.Load(); got != 3 {
		t.Fatalf("sequential poll must read again, total successful queries: %d", got)
	}
}

// FLT-104: holder checks must leave the read pool available, and a blocked
// checkout or server transaction must return control to the operations API.
func TestCoordinatorPoolRecovery(t *testing.T) {
	t.Setenv("FLEET_DB_ACQUIRE_TIMEOUT_MS", "250")
	t.Setenv("FLEET_DB_STATEMENT_TIMEOUT_MS", "1000")
	t.Setenv("FLEET_DB_IDLE_TX_TIMEOUT_MS", "500")
	e := openTestCoordinator(t, false)

	host := e.registerHost(t, "pool-host")
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()
	e.ctx = ctx
	if _, err := e.app.hostFromSecret(ctx, host); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.resolveAccess(ctx, testOwnerEmail); err != nil {
		t.Fatal(err)
	}

	alerts := make(chan *obs.Span, 16)
	obs.SetSink(func(s *obs.Span) {
		if s.Name == "db.pool.exhausted" {
			select {
			case alerts <- s:
			default:
			}
		}
	})
	defer obs.SetSink(nil)

	pool := e.appStore.readPool
	tracer := pool.Config().ConnConfig.Tracer.(*dbPoolTracer)
	assertReleased := func() {
		t.Helper()
		tracer.mu.Lock()
		defer tracer.mu.Unlock()
		if len(tracer.holders) != 0 {
			t.Fatalf("checkout remained after release: holders=%d", len(tracer.holders))
		}
	}

	// The pass label must survive a child span. The synthetic actor, task and
	// child label must not enter the exhaustion span.
	holderCtx, stopHolder := context.WithCancel(obs.WithRun(ctx, obs.Run{Actor: "invented@example.test", TaskID: "invented-task"}))
	defer stopHolder()
	ready, released := make(chan error, 1), make(chan struct{})
	everyWake(holderCtx, "pool-fixture", 0, make(chan struct{}), true, func(ctx context.Context, _ bool) error {
		defer close(released)
		ctx, child := obs.Start(ctx, "fixture-child", obs.KindInternal)
		conn, err := pool.Acquire(ctx)
		ready <- err
		if err == nil {
			defer conn.Release()
			<-ctx.Done()
		}
		child.End(err)
		return nil
	})
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	func() {
		const slots = 16
		for range slots - 1 {
			conn, err := pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Release()
		}
		short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
		defer stop()
		if _, err := e.appStore.readPool.Acquire(short); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("short caller deadline: %v", err)
		}
		select {
		case span := <-alerts:
			t.Fatalf("caller deadline or host check emitted an alert: %+v", span)
		default:
		}
		var firstAlert *time.Time
		var oldestAge int64
		for i, op := range []string{"account_hosts", "projects_view"} {
			code, reply := e.callJSON(t, "POST", "/api/ops/"+op, doc{}, e.ownerHeaders())
			if code != http.StatusServiceUnavailable {
				t.Fatalf("%s with read pool occupied: %d %v", op, code, reply)
			}
			var span *obs.Span
			select {
			case span = <-alerts:
			default:
				t.Fatal("checkout timeout emitted no pool exhaustion span")
			}
			if span.Outcome != obs.Error || span.Actor != "fleet" || span.TaskID != nil ||
				span.Attrs["fleet.pool"] != "read" || span.Attrs["fleet.pool.slots"] != "16" ||
				span.Attrs["fleet.pool.holder_count"] != "16" || len(span.Attrs) != 3+2*slots {
				t.Fatalf("pool exhaustion signal %d: %+v", i+1, span)
			}
			var previousAge int64
			for n := range slots {
				key := "fleet.pool.holder." + strconv.Itoa(n)
				operation := "unknown"
				if n == 0 {
					operation = "pass.pool-fixture"
				}
				age, err := strconv.ParseInt(span.Attrs[key+".age_ms"], 10, 64)
				if err != nil || age < 250 || (n > 0 && age > previousAge) || span.Attrs[key+".operation"] != operation {
					t.Fatalf("exhaustion %d holder %d: %+v", i+1, n, span.Attrs)
				}
				if n == 0 {
					if age <= oldestAge {
						t.Fatalf("oldest checkout age did not increase: %d -> %d", oldestAge, age)
					}
					oldestAge = age
				}
				previousAge = age
			}
			t.Logf("exhaustion %d: slots=16 holders=16 oldest=pass.pool-fixture age_ms=%d youngest=unknown age_ms=%d", i+1, oldestAge, previousAge)
			if last := tracer.lastAlert.Load(); last == nil {
				t.Fatal("Bugsink alert was not triggered")
			} else if i == 0 {
				firstAlert = last
			} else if last != firstAlert {
				t.Fatal("repeated checkout failure bypassed alert suppression")
			}
		}
		// Host authentication is already cached. The write handler checks the
		// holder with the read pool occupied, then reaches its account lookup.
		code, reply := e.callJSON(t, "POST", "/api/hosts/accounts",
			doc{"accountId": "missing-pool-test-account", "binding": "test", "platform": "linux",
				"readiness": "ready", "nativeLoginObserved": nil, "quota": "", "reason": ""},
			map[string]string{"Authorization": "Bearer " + host})
		if code != http.StatusNotFound {
			t.Fatalf("host account report with read pool occupied: %d %v", code, reply)
		}
	}()
	stopHolder()
	select {
	case <-released:
	case <-ctx.Done():
		t.Fatal("pass did not release its checkout")
	}
	assertReleased()

	// A scoped read resolves another holder on its own connection and
	// restores the caller's row scope before reading account or project data.
	p := &Person{Email: "scoped@trial.test", Grants: []personGrant{{Kind: "project", ID: "hello-world"}}}
	if err := e.appStore.Read(ctx, scopedRequest(ctx, e.app, p), func(q *Request) error {
		before, err := q.db().TxScope(q.ctx())
		if err != nil {
			return err
		}
		if allowed, err := holderMayRun(q, testOwnerEmail, "hello-world", ""); err != nil || !allowed {
			t.Fatalf("scoped holder check: allowed=%v, error=%v", allowed, err)
		}
		after, err := q.db().TxScope(q.ctx())
		if err != nil {
			return err
		}
		if before != after {
			t.Fatalf("scope changed from %+v to %+v", before, after)
		}
		if allowed, err := harnessAllowed(q, "pool-host", "codex"); err != nil || !allowed {
			t.Fatalf("host harness check: allowed=%v, error=%v", allowed, err)
		}
		_, err = headTextsOf(q, "project", "hello-world")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertReleased()

	// PostgreSQL rejects BEGIN after pgx has successfully checked out a slot.
	if tx, err := pool.BeginTx(ctx, pgx.TxOptions{BeginQuery: "BEGIN INVALID"}); pgCode(err) != "42601" {
		if tx != nil {
			_ = tx.Rollback(ctx)
		}
		t.Fatalf("fixture BEGIN: expected syntax error, got %v", err)
	}
	assertReleased()

	rolledBack := false
	err := e.appStore.Write(ctx, nil, nil, func(q *Request) error {
		afterRollback(q, func() { rolledBack = true })
		_, err := q.tx.Exec(q.ctx(), "SELECT pg_sleep(3)")
		return err
	})
	if pgCode(err) != "57014" || !rolledBack {
		t.Fatalf("statement timeout: error=%v, rolled back=%v", err, rolledBack)
	}

	rolledBack = false
	err = e.appStore.Read(ctx, nil, func(q *Request) error {
		afterRollback(q, func() { rolledBack = true })
		// Wait for PostgreSQL's unsolicited termination without sending a
		// statement that would reset the idle timer or race the socket close.
		msg, err := q.tx.Conn().PgConn().ReceiveMessage(q.ctx())
		if err != nil {
			return err
		}
		if response, ok := msg.(*pgproto3.ErrorResponse); ok {
			return pgconn.ErrorResponseToPgError(response)
		}
		return fmt.Errorf("unexpected idle backend message %T", msg)
	})
	if pgCode(err) != "25P03" || !rolledBack {
		t.Fatalf("idle transaction timeout: error=%v, rolled back=%v", err, rolledBack)
	}
	assertReleased()
	for _, check := range []struct {
		op   string
		body doc
	}{
		{"account_hosts", doc{"harness": "codex"}},
		{"projects_view", doc{}},
		{"project_readiness", doc{"projectId": "hello-world", "mode": "status"}},
		{"task_list", doc{"limit": 1}},
	} {
		if code, reply := e.callJSON(t, "POST", "/api/ops/"+check.op, check.body, e.ownerHeaders()); code != http.StatusOK {
			t.Errorf("%s after contention: %d %v", check.op, code, reply)
		}
	}
}

// Requirement: overlapping Balance and Runners reads wait before checkout and leave pool slots for short reads (P-3199).
// Risk: each call holds a read slot for its whole multi-query transaction, so they fill the shared pool.
func TestHeavyReadsWaitBeforeCheckout(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 30*time.Second)
	defer cancel()
	if _, err := e.app.resolveAccess(ctx, testOwnerEmail); err != nil {
		t.Fatal(err)
	}
	call := func(name string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/ops/"+name, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		for key, value := range e.ownerHeaders() {
			req.Header.Set(key, value)
		}
		response := httptest.NewRecorder()
		e.server.Config.Handler.ServeHTTP(response, req)
		return response
	}
	for name, queue := range map[string]*transactionQueue{"balance_view": &e.appStore.balanceQueue, "executions_runners": &e.appStore.runnersQueue} {
		release, _, _, err := queue.enter(ctx, "test")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		codes := make([]int, 3)
		for i := range codes {
			wg.Go(func() { codes[i] = call(name).Code })
		}
		for waiting := 0; waiting < len(codes); waiting, _ = queue.waiting() {
			time.Sleep(time.Millisecond)
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
		}
		if acquired := e.appStore.readPool.Stat().AcquiredConns(); acquired != 0 {
			t.Fatalf("%s: waiting calls hold %d connections, want none", name, acquired)
		}
		if response := call("me"); response.Code != http.StatusOK {
			t.Fatalf("me while %s waits: %d %s", name, response.Code, response.Body)
		}
		release()
		wg.Wait()
		for _, code := range codes {
			if code != http.StatusOK {
				t.Fatalf("%s: status %d, want 200", name, code)
			}
		}
	}
}

// Requirement: host-bound MCP reads of the heavy views use the same admission lines as the operation route (P-3199).
// Risk: a label missing on one route lets 16 calls fill the read pool.
func TestHeavyReadLines(t *testing.T) {
	s := &Store{}
	for name, want := range map[string]*transactionQueue{"balance_view": &s.balanceQueue, "executions_runners": &s.runnersQueue, "me": nil, "work_stalls_view": nil} {
		if got := s.heavyReadQueue(withDBPoolOperation(context.Background(), name)); got != want {
			t.Errorf("%s: wrong line", name)
		}
		if heavyReadOperation(name) != (want != nil) {
			t.Errorf("%s: heavyReadOperation disagrees with the line", name)
		}
	}
}
