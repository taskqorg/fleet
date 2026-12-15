package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"

	"fleet/contract"
)

// A committed task_update answers a same-key retry from its receipt while GLOBAL is held: the exact stored result,
// one mutation, and the identity conflict of a changed payload (T-FLT-1090).
func TestTaskUpdateReceiptReplaysWhileGlobalHeld(t *testing.T) {
	e := openTestCoordinator(t, false)
	var task contract.TaskDetail
	e.opInto(t, "task_create", doc{"title": "Receipt task"}, e.ownerHeaders(), &task)
	const run = "receipt-run"
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,directed_by) VALUES ('receipt-session','specq',$1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,started_at)
		VALUES ($1,'agent_run','running','confirmed','receipt-session','specq',now())`, run)

	call := func(ctx context.Context, body doc) (any, error) {
		q := scopedRequest(ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		q.agent = "execution:" + run
		return e.app.runOp(q, "task_update", jsonBytes(body), &toolReceipt{key: ptr("invented-update-key"), execution: run})
	}
	first, err := call(e.ctx, doc{"taskId": task.Id, "priority": "background"})
	if err != nil {
		t.Fatal(err)
	}

	hold := make(chan struct{})
	held := make(chan struct{})
	go e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(*Request) error { close(held); <-hold; return nil })
	<-held
	defer close(hold)

	ctx, cancel := context.WithTimeout(e.ctx, 2*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		again, err := call(ctx, doc{"taskId": task.Id, "priority": "background"})
		if err != nil {
			t.Fatalf("lookup %d under held GLOBAL: %v", i, err)
		}
		var a, b any
		if json.Unmarshal(jsonBytes(first), &a) != nil || json.Unmarshal(jsonBytes(again), &b) != nil || !reflect.DeepEqual(a, b) {
			t.Fatalf("replay differs: %s vs %s", jsonBytes(first), jsonBytes(again))
		}
	}
	var he *HTTPError
	if _, err := call(ctx, doc{"taskId": task.Id, "priority": "urgent"}); !errors.As(err, &he) || he.Code != http.StatusConflict {
		t.Fatalf("changed payload under the same key: %v", err)
	}
	// A refusal the locked path gives first (here an unknown execution) is answered at once, not queued behind GLOBAL.
	q := scopedRequest(ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	q.agent = "execution:missing-run"
	if _, err := e.app.runOp(q, "task_update", jsonBytes(doc{"taskId": task.Id, "priority": "background"}), &toolReceipt{key: ptr("invented-other-key"), execution: "missing-run"}); !errors.As(err, &he) {
		t.Fatalf("unknown execution under held GLOBAL: %v", err)
	}
	var receipts int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM agent_tool_receipt WHERE id='invented-update-key'`).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("receipts: %d, %v", receipts, err)
	}
}
