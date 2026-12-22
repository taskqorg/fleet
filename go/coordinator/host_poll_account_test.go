package main

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func bindStartAccount(t *testing.T, e *testCoordEnv, run, account string) {
	t.Helper()
	lifecycleSQL(t, e, `UPDATE execution SET data=data || jsonb_build_object('effectiveAccount',$2::jsonb) WHERE id=$1`,
		run, jsonBytes(resolvedAccount{AccountID: account, Holder: testOwnerEmail}))
	lifecycleSQL(t, e, `UPDATE command SET payload='{"payload":{}}' WHERE execution_id=$1 AND kind='start'`, run)
}

func holdStartAccount(t *testing.T, e *testCoordEnv, account string) func() {
	t.Helper()
	acquired, committed, barrier := holdCaptureTestTx(t, e, func(q *Request) error {
		_, err := q.db().AccountRowOfForUpdate(q.ctx(), account)
		return err
	})
	select {
	case <-acquired:
	case err := <-committed:
		t.Fatalf("lock account: %v", err)
	}
	return func() {
		barrier.commit()
		if err := <-committed; err != nil {
			t.Fatal(err)
		}
	}
}

func placeTasklessStart(t *testing.T, e *testCoordEnv, host, account string) string {
	t.Helper()
	sid, run := newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO session(id,directed_by) VALUES($1,$2)", sid, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,directed_by,host_id)
		VALUES($1,'agent_run','preparing','confirmed',$2,$3,$4)`, run, sid, testOwnerEmail, host)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,kind,status,handed_out,payload)
		VALUES($1,$2,$3,$4,'start','pending',false,'{}')`, newID(), run, sid, host)
	bindStartAccount(t, e, run, account)
	return run
}

// Row locks that order task admission, app publishing and start hand-out against their concurrent writers. The
// checks share one database; each seeds its own task, run and account.
func TestTaskAndAccountRowLocks(t *testing.T) {
	e := openTestCoordinator(t, false)
	sinceDeploy(t)
	locked := func(err error) bool {
		var pgErr *pgconn.PgError
		return errors.As(err, &pgErr) && pgErr.Code == "55P03"
	}
	t.Run("design offer admission waits for the task row", func(t *testing.T) {
		task, _, _ := seedPlacedRunOnHost(t, e, "lock-offer", false, time.Now())
		hold, err := e.ownerStore.pool.Begin(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer hold.Rollback(e.ctx)
		if _, err := hold.Exec(e.ctx, "SELECT 1 FROM task WHERE id=$1 FOR UPDATE", task); err != nil {
			t.Fatal(err)
		}
		admit := func() error {
			return e.appStore.Write(e.ctx, &Request{app: e.app}, nil, func(q *Request) error {
				if _, err := q.tx.Exec(q.ctx(), "SET LOCAL lock_timeout='75ms'"); err != nil {
					return err
				}
				_, _, err := activeDesignOffer(q, task)
				return err
			})
		}
		if err := admit(); !locked(err) {
			t.Fatalf("admission did not wait for the task row: %v", err)
		}
		if err := hold.Rollback(e.ctx); err != nil {
			t.Fatal(err)
		}
		if err := admit(); locked(err) {
			t.Fatalf("admission still waits after the holder ended: %v", err)
		}
	})
	t.Run("app publishing source lock takes the task row", func(t *testing.T) {
		task, _, run := seedPlacedRunOnHost(t, e, "lock-publish", false, time.Now())
		err := e.appStore.Write(e.ctx, &Request{app: e.app}, nil, func(q *Request) error {
			_ = lockActiveAppSource(q, run) // the source is not running: the check after the locks refuses it
			_, err := e.ownerStore.pool.Exec(e.ctx, "SELECT 1 FROM task WHERE id=$1 FOR UPDATE NOWAIT", task)
			if !locked(err) {
				t.Errorf("the source task is not locked while publishing calls the provider: %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	t.Run("start hand-out retries while its account row is locked", func(t *testing.T) {
		const host = "lock-account"
		e.registerHost(t, host)
		account := newID()
		lifecycleSQL(t, e, "INSERT INTO managed_account(id,holder,intake,payload) VALUES($1,$2,'active','{}')", account, testOwnerEmail)
		placeTasklessStart(t, e, host, account)
		release := holdStartAccount(t, e, account)
		commands, retry, err := e.app.pollReadyCommands(e.ctx, host, nil)
		if err != nil || !retry || len(commands) != 0 {
			t.Fatalf("start during the account lock: %d commands, retry=%v, err=%v", len(commands), retry, err)
		}
		release()
		commands, _, err = e.app.pollReadyCommands(e.ctx, host, nil)
		if err != nil || len(commands) != 1 {
			t.Fatalf("start after the account lock: %d commands, err=%v", len(commands), err)
		}
	})
}
