package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

func TestReviewReplanAmendsAndEscalatesSecondTrip(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const original = "Keep a control for failed deliveries."
	const amended = original + "\nOnly cover the primary delivery route."
	task, writerSession, writerExec := seedWriterTask(t, e, "Replan fixture", original)
	now := time.Now().UTC()
	head := strings.Repeat("d", 40)
	stageReview := func(at time.Time, report string) {
		reviewer, _ := seedReviewRound(t, e, task, writerSession, writerExec, head, reviewFail, "Invented blocking defect", at, false)
		lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,type,event_seq,payload)
			VALUES ($1,$2,'result',1,$3)`, newID(), reviewer, jsonBytes(doc{
			"data": doc{"fleetNormalized": doc{"completed": true}, "result": report},
		}))
	}
	report := "## Verdict\nFail: F1\n\nF2 [brief-design] docs/designs/fleet-delivery-pipeline.md#9-work-converges: The slice is too broad."
	stageReview(now.Add(-3*time.Minute), report+"\nF3 [brief-design] docs/designs/fleet-delivery-pipeline.md#9-work-converges: Duplicate theme.")
	check := func(want bool) {
		t.Helper()
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			ref, err := reviewConvergenceCheck(q, task, "fleet", "", "", head, "session_start")
			if err == nil && (ref != nil) != want {
				t.Fatalf("review refusal = %+v, want %v", ref, want)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(false)
	stageReview(now.Add(-2*time.Minute), report)
	check(true)

	refuse := func() {
		t.Helper()
		status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
			"projectId": "fleet", "taskId": task, "role": "reviewer", "requestId": newID(),
		}, e.ownerHeaders())
		if status != 409 || !strings.Contains(string(jsonBytes(body)), reviewConvergenceRefusalMessage) {
			t.Fatalf("reviewer admission = %d %v", status, body)
		}
	}
	reconcile := func() {
		t.Helper()
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			_, _, err := reviewReplanTaskWake(q, time.Now(), db.TaskWake{SourceID: task}, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	readProblem := func() reviewReplan {
		t.Helper()
		var out reviewReplan
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			p, err := q.db().ProblemOpenGet(q.ctx(), reviewReplanCause(task))
			if err != nil {
				return err
			}
			out, err = readReviewReplan(p)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	assertCount := func(sql string, arg any, want int) {
		t.Helper()
		var got int
		if err := e.ownerStore.pool.QueryRow(e.ctx, sql, arg).Scan(&got); err != nil || got != want {
			t.Fatalf("count from %s = %d, want %d (err %v)", sql, got, want, err)
		}
	}

	const hostID = "replan-test-host"
	e.registerHost(t, hostID)
	lifecycleSQL(t, e, `UPDATE execution SET host_id=$2 WHERE id=$1`, writerExec, hostID)

	// The replan cannot start while the previous writer is stopping.
	refuse()
	reconcile()
	assertCount("SELECT count(*) FROM problem WHERE cause=$1", reviewReplanCause(task), 0)
	assertCount("SELECT count(*) FROM question WHERE task_id=$1", task, 0)

	// Invented object store for artifact writes. No provider account or host credentials are involved.
	const storeID = "replan-test-store"
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(store.Close)
	oldSecrets, oldLocations := storeSecretsDir, defaultLocations
	storeSecretsDir, defaultLocations = t.TempDir(), []string{hostID}
	t.Cleanup(func() {
		storeSecretsDir, defaultLocations = oldSecrets, oldLocations
		s3cache.Delete(storeID)
	})
	if err := os.WriteFile(filepath.Join(storeSecretsDir, storeID+".key"),
		[]byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO store(id,host_id,bucket,endpoint,state)
		VALUES ($1,$2,'fleet',$3,'reachable')`, storeID, hostID, store.URL)
	e.opInto(t, "task_update", doc{"taskId": task, "action": "pause"}, e.ownerHeaders(), &contract.TaskDetail{})
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now() WHERE id=$1`, writerExec)
	reconcile()
	assertCount("SELECT count(*) FROM problem WHERE cause=$1", reviewReplanCause(task), 0)
	e.opInto(t, "task_update", doc{"taskId": task, "action": "resume"}, e.ownerHeaders(), &contract.TaskDetail{})

	reconcile()
	replan := readProblem()
	if replan.Stage != "replan started" || replan.ExecutionID == "" || replan.ExecutionID == writerExec || replan.SessionID == writerSession {
		t.Fatalf("expected an independent admitted replan: %+v", replan)
	}
	assertCount("SELECT count(*) FROM execution x WHERE id=$1 AND task_primary_attempt(x)", replan.ExecutionID, 0)
	assertCount("SELECT count(*) FROM artifact WHERE task_id=$1 AND name='before-replan.md' AND state='stored'", task, 1)
	// Prove the supported task_update route routes amendments to the task's active replan.
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		q.agent, q.reviewReplanTask = "execution:"+replan.ExecutionID, task
		q.body = jsonBytes(doc{
			"taskId": task, "expectedOutcome": amended, "liveCheck": "Observe the recovery control on the installed version.",
			"reviewReplan": doc{"level": "brief", "change": "Constrained acceptance to the primary route"},
		})
		_, err := operations["task_update"].h(q)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', ended_at=now() WHERE id=$1`, replan.ExecutionID)
	reconcile()
	assertCount("SELECT count(*) FROM problem WHERE cause=$1 AND state='open'", reviewReplanCause(task), 0)
	var outcome, live string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT expected_outcome, completion_requirements->>'liveCheck' FROM task WHERE id=$1`, task).Scan(&outcome, &live); err != nil || outcome != amended || live != "Observe the recovery control on the installed version." {
		t.Fatalf("amendment = %q, %q (%v)", outcome, live, err)
	}
	var entry []byte
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value FROM audit_log WHERE target='task:'||$1 AND field='review-replan'`, task).Scan(&entry); err != nil {
		t.Fatal(err)
	}
	if jsonPathString(entry, "oldTextHash") != sha256hex([]byte(original)) || jsonPathString(entry, "newTextHash") != sha256hex([]byte(amended)) {
		t.Fatalf("replan audit does not retain the text hashes: %s", entry)
	}
	assertCount("SELECT count(*) FROM session WHERE task_id=$1 AND payload->>'role'='worker'", task, 2)
	assertCount("SELECT count(*) FROM task WHERE id=$1 AND wait_reason='review_replan'", task, 0)
	check(false)

	// No second replan, even on repeated refusal and wake delivery.
	for i := range 3 {
		stageReview(time.Now().Add(time.Duration(i+1)*time.Second), "## Verdict\nFail: F1")
	}
	refuse()
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now()
		WHERE task_id=$1 AND state IN ('preparing','running')`, task)
	reconcile()
	refuse()
	reconcile()
	assertCount("SELECT count(*) FROM session WHERE task_id=$1 AND payload->>'role'='review-replan'", task, 1)
	assertCount("SELECT count(*) FROM question WHERE task_id=$1 AND state='open'", task, 1)
	var opts []string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT options FROM question WHERE task_id=$1 AND state='open'`, task).Scan(&opts); err != nil || !slices.Equal(opts, []string{reviewReplanNarrow, reviewConvergenceCancel}) {
		t.Fatalf("second trip options = %v (%v)", opts, err)
	}
	var questionID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, task).Scan(&questionID); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "question_answer", doc{"questionId": questionID, "answer": reviewConvergenceCancel}, e.ownerHeaders(), &contract.QuestionRow{})
	assertCount("SELECT count(*) FROM task WHERE id=$1 AND state='cancelled'", task, 1)
	assertCount("SELECT count(*) FROM problem WHERE cause=$1 AND state='open'", reviewReplanCause(task), 0)

}

func TestReviewConvergenceReplacementPR(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	task, session, writer := seedWriterTask(t, e, "Replacement PR", "Keep independent rounds.")
	now := time.Now()
	recordPR := func(n int, head string, at time.Time) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,at,value)
			VALUES ($1,'fleet','publishing:invented/repo','publish_draft',$2,$3)`, newID(), at,
			jsonBytes(doc{"number": n, "headSha": head, "state": "OPEN", "sourceExecutionId": writer}))
	}
	oldHead := strings.Repeat("a", 40)
	recordPR(1911, oldHead, now.Add(-time.Hour))
	for i := range 3 {
		seedReviewRound(t, e, task, session, writer, strings.Repeat("a", 40), reviewFail, "", now.Add(time.Duration(i-10)*time.Minute), false)
	}
	recordPR(1929, strings.Repeat("b", 40), now)
	for i := range 3 {
		seedReviewRound(t, e, task, session, writer, oldHead, reviewFail, "Review of the closed PR", now.Add(time.Duration(i+1)*time.Second), false)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, task, "fleet", writer, session, "", "session_start")
		if ref != nil {
			t.Fatalf("replacement PR inherited the prior Fail rounds: %+v", ref)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTaskUpdateLiveCheckAndUnknownField(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	task, _, _ := seedWriterTask(t, e, "Live check fixture", "Keep the required checks.")
	h := e.ownerHeaders()
	const check = "Read back the installed recovery control."
	status, body := e.callJSON(t, "POST", "/api/ops/task_update", doc{"taskId": task, "liveCheck": check, "typo": true}, h)
	if status != 400 || !strings.Contains(string(jsonBytes(body)), "typo") {
		t.Fatalf("unknown field = %d %v", status, body)
	}
	var detail contract.TaskDetail
	e.opInto(t, "task_update", doc{"taskId": task, "liveCheck": check}, h, &detail)
	if got := jsonPathString(detail.CompletionRequirements, "liveCheck"); got != check {
		t.Fatalf("stored live check = %q; want %q", got, check)
	}
	const registration = "invented-live-check-receipt"
	lifecycleSQL(t, e, `UPDATE task SET completion_requirements = completion_requirements ||
		jsonb_build_object('liveCheckRegistration', jsonb_build_object('receipt', jsonb_build_object('executionId', $2::text)))
		WHERE id=$1`, task, registration)
	e.opInto(t, "task_update", doc{"taskId": task, "liveCheck": check}, h, &detail)
	if got := jsonPathString(detail.CompletionRequirements, "liveCheckRegistration.receipt.executionId"); got != registration {
		t.Fatalf("idempotent update changed the live-check registration: %q", got)
	}

	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		_, err := q.db().TaskDeliveryProof(q.ctx(), task)
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("unexpected delivery proof: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReviewReplanTimeoutBeforeHostHandout(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	task, _, writer := seedWriterTask(t, e, "Replan timeout", "Keep the delivery scope.")
	run, session := newID(), newID()
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now() WHERE id=$1`, writer)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason='review_replan' WHERE id=$1`, task)
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,project_id,payload) VALUES ($1,$2,'fleet','{"role":"review-replan","branch":false}')`, session, task)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,project_id,session_id) VALUES ($1,'agent_run','preparing',$2,'fleet',$3)`, run, task, session)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if err := problemRaise(q, "review-replan", Problem{Cause: reviewReplanCause(task),
			ProjectID: "fleet", Unowned: true, Text: "Invented review problem",
			Data: reviewReplanProblemData{TaskID: task, Replan: &reviewReplan{
				Refusal: reviewConvergenceRefusal{TaskID: task}, Stage: "replan started",
				SessionID: session, ExecutionID: run, Delivery: reviewConvergenceData{Replan: true},
			}},
		}); err != nil {
			return err
		}
		if err := wakeTask(q, task); err != nil {
			return err
		}
		w, err := q.db().TaskWakeGet(q.ctx(), "task:"+task)
		if err != nil {
			return err
		}
		return applyTaskWake(q, time.Now().Add(recoveryWindow+time.Second), &kitClaim{
			Key: w.ID, Guard: []any{w.Revision},
		})
	}); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM question WHERE task_id=$1 AND state='open'`, task).Scan(&reason); err != nil || !strings.Contains(reason, "timed out") {
		t.Fatalf("timeout decision = %q (%v)", reason, err)
	}
}
