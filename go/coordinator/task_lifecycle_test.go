package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

func runLifecycleWake(t *testing.T, e *testCoordEnv, id string, now time.Time) {
	t.Helper()
	k := newWorkKit(e.app, func() time.Time { return now }, 1)
	var found *kitClaim
	if err := k.read(e.ctx, func(q *Request) error {
		claims, err := taskWakesDue(q, now, 100)
		for _, claim := range claims {
			if claim.Key == id {
				found = claim
				break
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if found == nil {
		t.Fatalf("missing due wake %s", id)
	}
	if err := k.runOne(e.ctx, taskWakeQueue, found); err != nil {
		t.Fatal(err)
	}
}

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

const siteAgentsTestActor = "site-agents"

func siteAgentsTestHeaders(t *testing.T, e *testCoordEnv) map[string]string {
	t.Helper()
	const machine = siteAgentsTestActor
	const client = "invented-agent-client-id"
	raw, err := os.ReadFile(e.app.peopleFile)
	if err != nil {
		t.Fatal(err)
	}
	roster := agentView[[]doc](json.RawMessage(raw))
	roster = append(roster,
		doc{"email": machine, "accessCommonName": client, "roles": []string{"operator"}, "grants": []doc{{"kind": "*", "id": "*"}}},
		doc{"email": "legacy-credential@trial.test", "accessCommonName": "invented-legacy-client-id", "roles": []string{"operator"}, "grants": []doc{{"kind": "*", "id": "*"}}},
	)
	if err := os.WriteFile(e.app.peopleFile, jsonBytes(roster), 0600); err != nil {
		t.Fatal(err)
	}
	machineHeaders := e.ownerHeaders()
	machineHeaders["X-Fleet-Person"] = client
	return machineHeaders
}

func TestTaskRecoveryLimits(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name      string
		turns     int32
		progress  []string
		age       time.Duration
		automatic bool
		explicit  bool
	}{
		{name: "first", automatic: true, explicit: true},
		{name: "same evidence", turns: 1, progress: []string{"artifact:a"}},
		{name: "missing evidence", turns: 1},
		{name: "verified milestone", turns: 1, progress: []string{"artifact:a", "review:b"}, automatic: true, explicit: true},
		{name: "hard ceiling", turns: 2, progress: []string{"artifact:a", "review:b"}},
		{name: "deadline stops automatic admission", turns: 1, progress: []string{"artifact:a", "review:b"}, age: recoveryWindow, explicit: true},
		{name: "deadline does not restore missing progress", turns: 1, age: recoveryWindow},
		{name: "deadline does not restore spent turns", turns: 2, progress: []string{"review:b"}, age: recoveryWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := db.TaskRecovery{Turns: tc.turns, Deadline: now.Add(recoveryWindow), Progress: []string{"artifact:a"}}
			if got := recoveryStopReason(now.Add(tc.age), r, tc.progress); (got == "") != tc.automatic {
				t.Errorf("automatic disposition = %q, allowed=%t", got, tc.automatic)
			}
			if got := recoveryBudgetStopReason(r, tc.progress); (got == "") != tc.explicit {
				t.Errorf("explicit disposition = %q, allowed=%t", got, tc.explicit)
			}
		})
	}
}

func TestLegacyResultRetryWaitsForConcurrentTaskMessage(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, separateSession := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate session %t", separateSession), func(t *testing.T) {
			taskID, sid, run, questionID := newID(), newID(), newID(), newID()
			lifecycleTask(t, e, taskID, sid, run, "succeeded")
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,task_id,session_id,execution_id,asked_by,text,options,data)
				VALUES($1,'operator_decision','open',$2,$3,$4,'fleet','Retry the result?',
				'["retry result","fail task"]','{"idle":true,"taskRecovery":"missing_result"}')`, questionID, taskID, sid, run)
			sending := sid
			if separateSession {
				sending = newID()
				lifecycleSQL(t, e, "INSERT INTO session(id,task_id,directed_by) VALUES($1,$2,$3)", sending, taskID, testOwnerEmail)
			}
			ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
			defer cancel()
			operator := e.app.peopleSnapshot().person(testOwnerEmail)
			answerDone := make(chan error, 1)
			if err := e.appStore.Write(ctx, nil, []string{"session:" + sending}, func(q *Request) error {
				if _, err := sessionLocked(q, sending); err != nil {
					return err
				}
				if err := taskAllowsWork(q, taskID); err != nil {
					return err
				}
				var pid int
				if err := q.tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
					return err
				}
				go func() {
					err := e.appStore.Write(ctx, &Request{app: e.app, person: operator}, []string{GLOBAL}, func(q *Request) error {
						_, err := answerQuestion(q, questionID, idleRetryResult, testOwnerEmail, nil)
						return err
					})
					answerDone <- err
				}()
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					var blocked bool
					if err := e.ownerStore.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
						WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
						return err
					}
					if blocked {
						break
					}
					select {
					case <-ticker.C:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				var locked string
				if err := q.tx.QueryRow(ctx, "SELECT id FROM question WHERE id=$1 FOR UPDATE NOWAIT", questionID).Scan(&locked); err != nil {
					return fmt.Errorf("the retry locked the question before waiting for the send: %w", err)
				}
				_, err := agentSubmit(q, &contract.MessageSendRequest{SessionId: &sending, RequestId: ptr("concurrent-message"), Text: ptr("Existing task work")}, "")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := <-answerDone; err != nil {
				var conflict *HTTPError
				if !errors.As(err, &conflict) || conflict.Code != 409 || conflict.Msg != "Question withdrawn" {
					t.Fatal(err)
				}
			}
			var runs, retries int
			if err := e.ownerStore.pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM execution WHERE task_id=$1),
				(SELECT count(*) FROM task_recovery WHERE task_id=$1)`, taskID).Scan(&runs, &retries); err != nil || runs != 2 || retries != 0 {
				t.Fatalf("concurrent send: runs=%d retry budgets=%d error=%v", runs, retries, err)
			}
		})
	}
}

func assertTaskRecoveryProblem(t *testing.T, e *testCoordEnv, taskID, kind, reason string) string {
	t.Helper()
	var problemID, body string
	var questions, count int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id,text,count,
		(SELECT count(*) FROM question WHERE task_id=$2 AND state='open' AND options='["fail task"]'::jsonb)
		FROM problem WHERE cause=$1 AND state='open'`, taskRecoveryCause(taskID, kind), taskID).Scan(&problemID, &body, &count, &questions); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, reason) || questions != 0 || count != 1 {
		t.Fatalf("problem=%q, occurrences=%d, fail-only questions=%d, want a single incident containing %q", body, count, questions, reason)
	}
	return problemID
}

func installedRecoveryTestProject(t *testing.T, e *testCoordEnv, moreRepos ...doc) string {
	t.Helper()
	const project = "installed-recovery"
	e.opInto(t, "project_create", doc{"id": project, "requestId": project, "content": doc{
		"settings": doc{"id": project, "name": project, "contextFiles": []string{"rules.md"},
			"repos": append([]doc{{"remote": "https://github.com/taskqorg/fleet.git"}}, moreRepos...), "integration": doc{"autoAccept": true}},
		"contextFiles": []doc{{"path": "rules.md", "text": "Invented delivery fixture."}},
	}}, e.ownerHeaders(), &doc{})
	return project
}

func installedRecoveryTestPR(session string, merged time.Time) deliveryMergedPR {
	return deliveryMergedPR{
		Repo: githubPublicRepo, Number: 42, URL: "https://github.com/taskqorg/fleet/pull/42", Branch: "fleet/" + session,
		HeadSHA: strings.Repeat("a", 40), MergeSHA: strings.Repeat("b", 40), ReleaseTarget: strings.Repeat("b", 40),
		MergedAt: merged.Format(time.RFC3339), DeliveredAt: merged.Add(time.Minute).Format(time.RFC3339),
		Delivered: true, Stage: "installed", ReleaseCovered: true, Release: "v1.261207.1",
		InstalledOn: []taskDeliveryHostProof{{Target: "coordinator", Version: "1.261207.1"}},
	}
}

// T-FLT-1116: a GitHub cache key never stands for a GitLab merge request or a change on another host.
func TestChangeForgeKeyHost(t *testing.T) {
	const repo = "invented/project"
	for _, tc := range []struct {
		key, url string
		want     bool
	}{
		{repo, "https://github.com/invented/project/pull/1", true},
		{repo, "", true},
		{repo, "https://gitlab.example.com/invented/project/-/merge_requests/1", false},
		{repo, "https://git.example.org/invented/project/pull/1", false},
		{"gitlab:gitlab.example.com/" + repo, "https://gitlab.example.com/invented/project/-/merge_requests/1", true},
		{"gitlab:other.example.com/" + repo, "https://gitlab.example.com/invented/project/-/merge_requests/1", false},
	} {
		if got := changeForgeKey(tc.key, repo, tc.url, nil); got != tc.want {
			t.Errorf("changeForgeKey(%q, %q) = %t, want %t", tc.key, tc.url, got, tc.want)
		}
	}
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

// Requirement: other kit queues still do not wait on busy locks.
// Risk: accidentally enabling lock waits on all queues blocks unrelated lanes.
func TestOtherKitQueuesDoNotWaitOnBusyLock(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()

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

	var skipped bool
	other := &kitQueue{
		Name:   "other-try-lock-test",
		Period: time.Minute,
		Limit:  1,
		Due: func(*Request, time.Time, int) ([]*kitClaim, error) {
			return []*kitClaim{{Key: "item-1", Guard: []any{int32(0)}}}, nil
		},
		Step: func(q *Request, _ time.Time, _ *kitClaim) error {
			err := kitLock(q, GLOBAL)
			if errors.Is(err, errKitSkip) {
				skipped = true
			}
			return err
		},
		Retry: kitRetry{Table: "task_wake", Key: "id", Guard: "false", Class: func(error) string { return "err" }},
	}
	k := newWorkKit(e.app, time.Now, 1)
	k.queues = append(slices.Clone(k.queues), other)
	k.health[other.Name] = &kitHealthState{}

	start := time.Now()
	err := k.passQueue(ctx, other)
	elapsed := time.Since(start)

	close(releaseHolder)
	if herr := <-holderDone; herr != nil {
		t.Fatal(herr)
	}
	if err != nil || !skipped {
		t.Fatalf("other queue: err=%v skipped=%v; want nil, true", err, skipped)
	}
	if elapsed > time.Second {
		t.Fatalf("other queue waited %s on busy GLOBAL lock; want immediate try-lock skip", elapsed)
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

// Requirement: a waiting wake must not hold GLOBAL while DISPATCH is busy.
// Risk: holding GLOBAL while waiting on DISPATCH blocks every unrelated GLOBAL writer for up to 5s.
func TestTaskWakeWaitingOnDispatchDoesNotHoldGlobal(t *testing.T) {
	e := openTestCoordinator(t, false)
	ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
	defer cancel()

	task, sid, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sid, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE execution SET data='{"report":{"outcome":"succeeded"}}' WHERE id=$1`, run)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,next_attempt_at) VALUES($1,'task',$2,$2,now()-interval '2 minutes')`,
		"task:"+task, task)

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

	passDone := make(chan error, 1)
	var holderJoined, passStarted, passJoined bool
	t.Cleanup(func() {
		release()
		cancel()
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

	k := newWorkKit(e.app, time.Now, 1)
	passStarted = true
	go func() {
		passDone <- k.passQueue(ctx, k.queue(taskWakeQueue))
	}()
	// Confirm the waiting wake is actively blocked on DISPATCH.
	waitForBlockingPIDCount(t, e, ctx, holderPID, 1)

	// While the wake is waiting for DISPATCH, GLOBAL must remain unblocked.
	globalCtx, globalCancel := context.WithTimeout(ctx, time.Second)
	defer globalCancel()
	start := time.Now()
	if err := e.appStore.Write(globalCtx, nil, []string{GLOBAL}, func(*Request) error {
		return nil
	}); err != nil {
		t.Fatalf("GLOBAL writer blocked while wake waited on DISPATCH: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("GLOBAL writer waited %s while wake waited on DISPATCH", elapsed)
	}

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
}

func deliveredResultFixture(t *testing.T, e *testCoordEnv, taskID string) *contract.TaskDeliveredResult {
	t.Helper()
	var result contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &result)
	return result.DeliveredResult
}

// swapDelivery installs a delivery cache and publishing records for one test and restores them afterwards.
func swapDelivery(t *testing.T, repos map[string]*deliveryRepo, recs map[string]cachedPublishingRecord) {
	t.Helper()
	deliveryMu.Lock()
	previous := deliveryLast
	deliveryLast = deliveryState{repos: repos}
	deliveryMu.Unlock()
	pubMu.Lock()
	previousRecs := pubRecords
	pubRecords = recs
	pubMu.Unlock()
	t.Cleanup(func() {
		deliveryMu.Lock()
		deliveryLast = previous
		deliveryMu.Unlock()
		pubMu.Lock()
		pubRecords = previousRecs
		pubMu.Unlock()
	})
}

// T-FLT-1121: the linked run is the one that keeps the head at pr_failed: the latest run of a workflow decides, so a
// later startup_failure or a rerun that passed never leaves an older failure linked.
func TestFailedDeliveryCauseLinksTheFailingWorkflowRun(t *testing.T) {
	const head = "1111111111111111111111111111111111111111"
	run := func(id, wf int64, conclusion, at string) ghRun {
		return ghRun{ID: id, Event: "pull_request", HeadSHA: head, Conclusion: conclusion, Workflow: wf, UpdatedAt: at, Attempt: 1}
	}
	for _, tc := range []struct {
		name string
		runs []ghRun
		want int64 // 0: no run link
	}{
		{"later startup_failure replaces the workflow's failure", []ghRun{run(1, 1, "failure", "2026-01-01T00:00:01Z"),
			run(2, 1, "startup_failure", "2026-01-01T00:00:05Z"), run(3, 2, "failure", "2026-01-01T00:00:02Z")}, 3},
		{"rerun that passed supersedes the failure", []ghRun{run(1, 1, "failure", "2026-01-01T00:00:01Z"),
			run(1, 1, "success", "2026-01-01T00:00:04Z"), run(3, 2, "timed_out", "2026-01-01T00:00:02Z")}, 3},
		{"renamed workflow keeps its id", []ghRun{run(1, 7, "failure", "2026-01-01T00:00:01Z"),
			run(2, 7, "failure", "2026-01-01T00:00:03Z")}, 2},
		{"action_required is no failed stage", []ghRun{run(1, 1, "action_required", "2026-01-01T00:00:01Z")}, 0},
		{"unfinished run is no failure", []ghRun{run(1, 1, "", "2026-01-01T00:00:01Z")}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shown := failingRun(tc.runs, head)
			if shown.ID != tc.want {
				t.Errorf("shown run %d, want %d", shown.ID, tc.want)
			}
			// The pr_failed stage follows the same rule.
			g := ghRepo{finished: tc.runs, open: []ghPull{{Number: 1}}}
			g.open[0].Head.SHA = head
			items, _, _ := deliveryStagesWithMerged("p", githubPublicRepo, g, taskDeliveryRollout{}, time.Now())
			if failed := len(items) == 1 && items[0].Stage == contract.DeliveryStagePrFailed; failed != (tc.want != 0) {
				t.Errorf("stage failed = %t for want %d (%v)", failed, tc.want, items)
			}
		})
	}
}

func TestP3980NewerActiveSameDeliveryFences(t *testing.T) {
	at := time.Now()
	old := deliveryMergedPR{Repo: "taskqorg/fleet", Number: 42, Branch: "fleet/writer", HeadSHA: strings.Repeat("a", 40)}
	good := selectedDeliveryChange{repo: old.Repo, number: old.Number, branch: old.Branch, head: strings.Repeat("b", 40), stage: contract.DeliveryStageMqWait, observedAt: at.Add(time.Second)}
	cases := []struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{{"newer pending", good, true}}
	x := good
	x.branch = "fleet/other"
	cases = append(cases, struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{"other branch", x, false})
	x = good
	x.number = 43
	cases = append(cases, struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{"other PR", x, false})
	x = good
	x.observedAt = at.Add(-time.Second)
	cases = append(cases, struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{"old observation", x, false})
	x = good
	x.stage = contract.DeliveryStagePrFailed
	cases = append(cases, struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{"new head failed", x, false})
	x = good
	x.head = old.HeadSHA
	cases = append(cases, struct {
		name   string
		change selectedDeliveryChange
		want   bool
	}{"same head", x, false})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := newerActiveSameDelivery(tc.change, old, at); got != tc.want {
				t.Fatalf("got %t want %t", got, tc.want)
			}
		})
	}
}

func TestP3980DeliveryObservationAge(t *testing.T) {
	at := time.Now()
	for _, tc := range []struct {
		name          string
		now, observed time.Time
		want          bool
	}{
		{"just observed", at, at, true}, {"within limit", at.Add(deliveryProofStallLimit - time.Nanosecond), at, true},
		{"at limit", at.Add(deliveryProofStallLimit), at, false}, {"48 hours", at.Add(48 * time.Hour), at, false},
		{"future", at, at.Add(time.Second), false}, {"missing", at, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := deliveryObservationFresh(tc.now, tc.observed); got != tc.want {
				t.Fatalf("got %t want %t", got, tc.want)
			}
		})
	}
}
