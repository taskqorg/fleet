package main

import (
	"slices"
	"testing"
	"time"

	"fleet/contract"
)

func checkManualInstalledOriginalGap(t *testing.T, e *testCoordEnv, task, session, tail, dependent, original, uploadState string, reserveAfterPreview func() string) {
	t.Helper()
	if uploadState == "failed" {
		lifecycleSQL(t, e, "UPDATE artifact_copy SET lease_expires_at=now()-interval '1 minute' WHERE artifact_id=$1", original)
		if err := expireLeases(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
	} else {
		// Existing automatic settlement must leave this same result open.
		runLifecycleWake(t, e, "task:"+task, time.Now().Add(time.Second))
	}
	type observation struct {
		state, upload, gap                string
		accepted, ready, dependentBlocked bool
		uploadLeased                      bool
		executions                        int
	}
	read := func() observation {
		t.Helper()
		var out observation
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.state,a.state,t.accepted_at IS NOT NULL,task_result_ready(t.id),
			EXISTS (SELECT 1 FROM task_dependency d WHERE d.task_id=$4 AND d.depends_on_task_id=t.id
				AND d.kind='blocks' AND NOT task_result_ready(t.id)),
			EXISTS (SELECT 1 FROM artifact_copy c WHERE c.artifact_id=a.id
				AND c.state IN ('pending','copying') AND c.lease_expires_at IS NOT NULL),
			(SELECT count(*) FROM execution e WHERE e.task_id=t.id),
			coalesce((SELECT p.data->>'gapKind' FROM problem p WHERE p.cause=$3 AND p.state='open'),'')
			FROM task t JOIN artifact a ON a.id=$2 WHERE t.id=$1`, task, original, deliveryGapCause(task), dependent).
			Scan(&out.state, &out.upload, &out.accepted, &out.ready, &out.dependentBlocked, &out.uploadLeased, &out.executions, &out.gap)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := read()
	if before != (observation{state: "waiting", upload: uploadState, uploadLeased: uploadState == "pending",
		executions: 3, dependentBlocked: true}) {
		t.Fatalf("unexpected fixture before manual recovery: %+v", before)
	}
	const reason = "Inspect required evidence for the exact installed head."
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		row, err := taskLoad(q, task)
		if err != nil {
			return err
		}
		return taskRecoveryProblem(q, row, tail, session, reason, "delivery")
	}); err != nil {
		t.Fatal(err)
	}
	problem := assertTaskRecoveryProblem(t, e, task, "delivery", reason)
	var preview contract.ProblemGetReply
	e.opInto(t, "problem_get", doc{"id": problem}, e.ownerHeaders(), &preview)
	if preview.Recovery == nil {
		t.Fatal("missing recovery eligibility")
	}
	i := slices.IndexFunc(preview.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool {
		return a.Action == "complete_with_gap"
	})
	if i < 0 {
		t.Fatal("missing gap action")
	}
	action := preview.Recovery.Actions[i]
	var second string
	if reserveAfterPreview != nil {
		if action.Status != "eligible" {
			t.Fatalf("terminal upload must permit the initial gap preview, got %s", action.Status)
		}
		second = reserveAfterPreview()
		if second == "" || second == original {
			t.Fatal("the new upload must be a separate required original")
		}
	}
	status, _ := e.callJSON(t, "POST", "/api/ops/problem_recover",
		doc{"id": problem, "action": "complete_with_gap", "reason": reason}, e.ownerHeaders())
	after := read()
	t.Logf("upload=%s preview=%s apply=%d before=%+v after=%+v", uploadState, action.Status, status, before, after)
	if second != "" {
		var stillPending bool
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (
			SELECT 1 FROM artifact a JOIN artifact_copy c ON c.artifact_id=a.id
			WHERE a.id=$1 AND a.required AND a.role='original' AND a.state='pending'
			  AND a.execution_id=(SELECT execution_id FROM artifact WHERE id=$2)
			  AND c.state IN ('pending','copying') AND c.lease_expires_at > now()
		)`, second, original).Scan(&stillPending); err != nil || !stillPending {
			t.Fatalf("new required original must retain its pending lease: pending=%t error=%v", stillPending, err)
		}
		if status != 409 || after != before {
			t.Fatalf("gap apply must reject stale eligibility after a new required original, status=%d", status)
		}
		return
	}
	if uploadState == "pending" {
		if status != 409 || action.Status == "eligible" || after != before {
			t.Fatalf("an unresolved exact publisher upload must block explicit gap completion, status=%d", status)
		}
		return
	}
	want := before
	want.state, want.gap = "completed", gapRequiredOriginal
	if status != 200 || action.Status != "eligible" || after != want {
		t.Fatalf("a terminal upload must retain the authorized gap disposition, want %+v; status=%d", want, status)
	}
}
