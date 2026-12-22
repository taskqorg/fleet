package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

// Requirement: with GLOBAL or DISPATCH held by a stream of holders, the oldest wake that is over 60 s late waits for the
// lock and commits within two passes.
// Risk: steady contention starves late task wakes on try-lock or lock-order retries, so a finished run wakes nobody.
func TestTaskWakeOverdueWaitsOnLocks(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, c := range []struct {
		lock  string
		queue *transactionQueue
	}{{GLOBAL, &e.appStore.globalQueue}, {DISPATCH, &e.appStore.dispatchQueue}} {
		t.Run(c.lock, func(t *testing.T) {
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
				holderDone <- e.appStore.Write(ctx, nil, []string{c.lock}, func(q *Request) error {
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
				t.Fatalf("holder exited before readiness: %v", err)
			case <-ctx.Done():
				t.Fatalf("timed out waiting for the holder: %v", ctx.Err())
			}

			for range 3 {
				writersWG.Add(1)
				go func() {
					defer writersWG.Done()
					for !stopWriters.Load() && ctx.Err() == nil {
						// Each writer's own transaction is its hold: no fixed sleep.
						_ = e.appStore.Write(ctx, nil, []string{c.lock}, func(q *Request) error { return nil })
					}
				}()
			}
			waitForLocalLockQueue(t, ctx, c.queue, 3)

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
				t.Fatalf("oldest overdue wake did not commit within two passes: disposition=%v attempts=%d", oldDisp, oldAttempts)
			}
		})
	}
	// The wait's timeouts end once the locks are held, so later statements keep the connection's own.
	const timeouts = `SELECT current_setting('lock_timeout') || ', ' || current_setting('statement_timeout')`
	var before, after string
	if err := e.appStore.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := q.tx.QueryRow(e.ctx, timeouts).Scan(&before); err != nil {
			return err
		}
		if err := kitLockWait(q, 5*time.Second, GLOBAL, DISPATCH); err != nil {
			return err
		}
		return q.tx.QueryRow(e.ctx, timeouts).Scan(&after)
	}); err != nil || after != before {
		t.Fatalf("lock and statement timeout after the wait %q, want %q: %v", after, before, err)
	}
}
