package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
)

func lifecycleSQL(t *testing.T, e *testCoordEnv, sql string, args ...any) {
	t.Helper()
	if _, err := e.ownerStore.pool.Exec(e.ctx, sql, args...); err != nil {
		t.Fatal(err)
	}
}

func lifecycleTask(t *testing.T, e *testCoordEnv, taskID, sid, run, state string) {
	t.Helper()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,directed_by) VALUES($1,$1,'in_progress',$2)", taskID, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO session(id,task_id,directed_by) VALUES($1,$2,$3)", sid, taskID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,directed_by,started_at,ended_at)
		VALUES($1,'agent_run',$2::execution_state,'confirmed',$3,$4,$5,now()-interval '2400.530 seconds',
		CASE WHEN $2::execution_state='succeeded' THEN now() ELSE NULL END)`, run, state, taskID, sid, testOwnerEmail)
}

func TestTaskCreateRequestIdentity(t *testing.T) {
	e := openTestCoordinator(t, false)
	headers := e.ownerHeaders()
	request := doc{"projectId": "hello-world", "title": "Retry fixture", "held": true, "requestId": "retry-fixture"}
	type response struct {
		status int
		body   map[string]any
	}
	replies := make(chan response, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			status, body := e.callJSON(t, "POST", "/api/ops/task_create", request, headers)
			replies <- response{status, body}
		}()
	}
	close(start)
	a, b := <-replies, <-replies
	if a.status != 200 || b.status != 200 || a.body["id"] != b.body["id"] || a.body["created"] == b.body["created"] {
		t.Fatalf("concurrent replies %+v and %+v", a, b)
	}
	for _, r := range []response{a, b} {
		if similar, ok := r.body["similarOpenTasks"].([]any); !ok || len(similar) != 0 {
			t.Fatalf("expected empty match array, got %v", r.body["similarOpenTasks"])
		}
	}
	id := a.body["id"].(string)
	var updated contract.TaskDetail
	e.opInto(t, "task_update", doc{"taskId": id, "title": "Updated after creation"}, headers, &updated)
	var replay contract.TaskCreateReply
	e.opInto(t, "task_create", request, headers, &replay)
	if replay.Id != id || replay.Title != "Updated after creation" || replay.Created == nil || *replay.Created {
		t.Fatalf("expected fresh replay, got %+v", replay)
	}
	request["title"] = "Changed intent"
	status, body := e.callJSON(t, "POST", "/api/ops/task_create", request, headers)
	if status != 409 || !strings.Contains(fmt.Sprint(body), "Request identity conflict") ||
		!strings.Contains(fmt.Sprint(body), a.body["code"].(string)) {
		t.Fatalf("conflicting replay %d %v", status, body)
	}
	request["requestId"] = strings.Repeat("å", 201)
	if status, body := e.callJSON(t, "POST", "/api/ops/task_create", request, headers); status != 400 {
		t.Fatalf("long request ID %d %v", status, body)
	}
}

func waitForBlockingPIDCount(t *testing.T, e *testCoordEnv, ctx context.Context, holderPID int32, minWaiters int) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var count int
		if err := e.ownerStore.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))`, holderPID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count >= minWaiters {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %d waiters on pid %d (got %d)", minWaiters, holderPID, count)
		}
	}
}

// Requirement: in each task-lifecycle pass, the oldest wake >60s overdue waits for GLOBAL+DISPATCH
// (SET LOCAL lock_timeout='5s', reset once held) while other wakes and other queues keep try-lock.
// Risk: steady GLOBAL contention starves task wakes indefinitely on try-lock.
func TestTaskWakeOverdueWaitsOnGlobalLock(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()

	// Create two succeeded tasks with wakes: oldest is >60s overdue, newer is <=60s overdue.
	oldTask, oldSid, oldRun := newID(), newID(), newID()
	newTask, newSid, newRun := newID(), newID(), newID()
	lifecycleTask(t, e, oldTask, oldSid, oldRun, "succeeded")
	lifecycleTask(t, e, newTask, newSid, newRun, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id IN ($1,$2)`, oldRun, newRun)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES
		($1,'task',$2,$2,now()-interval '2 minutes'),
		($3,'task',$4,$4,now()-interval '5 seconds')`,
		"task:"+oldTask, oldTask, "task:"+newTask, newTask)

	holderReady := make(chan int32, 1)
	releaseHolder := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHolder) }) }
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- e.appStore.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			var pid int32
			if err := q.tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				return err
			}
			holderReady <- pid
			select {
			case <-releaseHolder:
			case <-ctx.Done():
			}
			return nil
		})
	}()

	// Stream of other writers waiting for GLOBAL while the holder holds it.
	var stopWriters atomic.Bool
	var writersWG sync.WaitGroup
	var holderJoined, passStarted, passJoined bool
	passDone := make(chan error, 1)
	t.Cleanup(func() {
		stopWriters.Store(true)
		release()
		cancel()
		writersWG.Wait()
		if passStarted && !passJoined {
			<-passDone
		}
		if !holderJoined {
			<-holderDone
		}
	})
	var holderPID int32
	select {
	case holderPID = <-holderReady:
	case err := <-holderDone:
		holderJoined = true
		t.Fatalf("GLOBAL holder exited before readiness: %v", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for GLOBAL holder readiness: %v", ctx.Err())
	}

	for range 3 {
		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			for !stopWriters.Load() && ctx.Err() == nil {
				// Each writer's own transaction is its hold: no fixed sleep.
				_ = e.appStore.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error { return nil })
			}
		}()
	}
	waitForLocalLockQueue(t, ctx, &e.appStore.globalQueue, 3)

	// Start pass 1 while GLOBAL is held and 3 writers are queued; the oldest overdue wake must wait in PostgreSQL.
	k := newWorkKit(e.app, time.Now, 1)
	passStarted = true
	go func() {
		passDone <- k.passQueue(ctx, k.queue(taskWakeQueue))
	}()
	waitForBlockingPIDCount(t, e, ctx, holderPID, 1)

	// Release the initial holder while the stream of other writers continues contending for GLOBAL.
	release()
	if err := <-holderDone; err != nil {
		holderJoined = true
		t.Fatal(err)
	}
	holderJoined = true
	if err := <-passDone; err != nil {
		passJoined = true
		t.Fatal(err)
	}
	passJoined = true

	var oldDisp *string
	var oldAttempts int
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition, attempts FROM task_wake WHERE id=$1`, "task:"+oldTask).Scan(&oldDisp, &oldAttempts); err != nil {
		t.Fatal(err)
	}
	if oldDisp == nil {
		// Allow a second pass if the first hit a transient contention edge.
		if err := k.passQueue(ctx, k.queue(taskWakeQueue)); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition, attempts FROM task_wake WHERE id=$1`, "task:"+oldTask).Scan(&oldDisp, &oldAttempts); err != nil {
			t.Fatal(err)
		}
	}
	stopWriters.Store(true)
	writersWG.Wait()

	if oldDisp == nil || oldAttempts != 0 {
		t.Fatalf("oldest overdue wake did not commit within two passes: disposition=%v attempts=%d", oldDisp, oldAttempts)
	}

	// Verify lock_timeout is reset to the connection default after kitLockWait acquires GLOBAL+DISPATCH.
	var defaultTimeout, afterWaitTimeout string
	if err := e.appStore.Write(ctx, nil, nil, func(q *Request) error {
		if err := q.tx.QueryRow(ctx, "SHOW lock_timeout").Scan(&defaultTimeout); err != nil {
			return err
		}
		if err := kitLockWait(q, 5*time.Second, GLOBAL, DISPATCH); err != nil {
			return err
		}
		return q.tx.QueryRow(ctx, "SHOW lock_timeout").Scan(&afterWaitTimeout)
	}); err != nil {
		t.Fatal(err)
	}
	if afterWaitTimeout != defaultTimeout {
		t.Fatalf("lock_timeout after kitLockWait = %q, want default %q", afterWaitTimeout, defaultTimeout)
	}
}

// Requirement: a lock timeout (55P03) on an overdue wake is errKitSkip and leaves attempts unchanged.
// Risk: lock timeouts burn retry attempts and escalate a healthy wake into reconciliation exhausted.
func TestTaskWakeLockTimeoutKeepsAttemptsUnchanged(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()

	prevTimeout := taskWakeLockTimeout
	taskWakeLockTimeout = 80 * time.Millisecond
	t.Cleanup(func() { taskWakeLockTimeout = prevTimeout })

	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES($1,'task',$2,$2,now()-interval '2 minutes')`,
		"task:"+task, task)

	holderReady := make(chan struct{})
	releaseHolder := make(chan struct{})
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- e.appStore.Write(ctx, nil, []string{GLOBAL}, func(q *Request) error {
			close(holderReady)
			<-releaseHolder
			return nil
		})
	}()
	<-holderReady

	k := newWorkKit(e.app, time.Now, 1)
	err := k.passQueue(ctx, k.queue(taskWakeQueue))
	close(releaseHolder)
	if herr := <-holderDone; herr != nil {
		t.Fatal(herr)
	}
	if err != nil {
		t.Fatalf("passQueue returned error on 55P03 lock timeout: %v", err)
	}

	var attempts int
	var lastErr, disp *string
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT attempts, last_error, disposition FROM task_wake WHERE id=$1`, "task:"+task).Scan(&attempts, &lastErr, &disp); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 || lastErr != nil || disp != nil {
		t.Fatalf("wake after lock timeout: attempts=%d last_error=%v disposition=%v; want 0, nil, nil", attempts, lastErr, disp)
	}
}

// Requirement: with DISPATCH held by a stream of holders, the oldest overdue wake still commits within two passes.
// Risk: steady DISPATCH contention starves overdue task wakes on try-lock or lock-order retries.
func TestTaskWakeOverdueWaitsOnDispatchLock(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()

	oldTask, oldSid, oldRun := newID(), newID(), newID()
	lifecycleTask(t, e, oldTask, oldSid, oldRun, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, oldRun)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES($1,'task',$2,$2,now()-interval '2 minutes')`,
		"task:"+oldTask, oldTask)

	holderReady := make(chan int32, 1)
	releaseHolder := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHolder) }) }
	holderDone := make(chan error, 1)
	go func() {
		holderDone <- e.appStore.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error {
			var pid int32
			if err := q.tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				return err
			}
			holderReady <- pid
			select {
			case <-releaseHolder:
			case <-ctx.Done():
			}
			return nil
		})
	}()

	var stopWriters atomic.Bool
	var writersWG sync.WaitGroup
	var holderJoined, passStarted, passJoined bool
	passDone := make(chan error, 1)
	t.Cleanup(func() {
		stopWriters.Store(true)
		release()
		cancel()
		writersWG.Wait()
		if passStarted && !passJoined {
			<-passDone
		}
		if !holderJoined {
			<-holderDone
		}
	})
	var holderPID int32
	select {
	case holderPID = <-holderReady:
	case err := <-holderDone:
		holderJoined = true
		t.Fatalf("DISPATCH holder exited before readiness: %v", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for DISPATCH holder readiness: %v", ctx.Err())
	}

	for range 3 {
		writersWG.Add(1)
		go func() {
			defer writersWG.Done()
			for !stopWriters.Load() && ctx.Err() == nil {
				// Each writer's own transaction is its hold: no fixed sleep.
				_ = e.appStore.Write(ctx, nil, []string{DISPATCH}, func(q *Request) error { return nil })
			}
		}()
	}
	waitForLocalLockQueue(t, ctx, &e.appStore.dispatchQueue, 3)

	k := newWorkKit(e.app, time.Now, 1)
	passStarted = true
	go func() {
		passDone <- k.passQueue(ctx, k.queue(taskWakeQueue))
	}()
	waitForBlockingPIDCount(t, e, ctx, holderPID, 1)

	release()
	if err := <-holderDone; err != nil {
		holderJoined = true
		t.Fatal(err)
	}
	holderJoined = true
	if err := <-passDone; err != nil {
		passJoined = true
		t.Fatal(err)
	}
	passJoined = true

	var oldDisp *string
	var oldAttempts int
	if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition, attempts FROM task_wake WHERE id=$1`, "task:"+oldTask).Scan(&oldDisp, &oldAttempts); err != nil {
		t.Fatal(err)
	}
	if oldDisp == nil {
		if err := k.passQueue(ctx, k.queue(taskWakeQueue)); err != nil {
			t.Fatal(err)
		}
		if err := e.ownerStore.pool.QueryRow(ctx, `SELECT disposition, attempts FROM task_wake WHERE id=$1`, "task:"+oldTask).Scan(&oldDisp, &oldAttempts); err != nil {
			t.Fatal(err)
		}
	}
	stopWriters.Store(true)
	writersWG.Wait()

	if oldDisp == nil || oldAttempts != 0 {
		t.Fatalf("oldest overdue wake did not commit within two passes under DISPATCH contention: disposition=%v attempts=%d", oldDisp, oldAttempts)
	}
}
