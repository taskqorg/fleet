package main

import (
	"testing"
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
