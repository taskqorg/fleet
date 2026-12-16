package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/projectpublisher"

	"github.com/jackc/pgx/v5"
)

func seedReplanStore(t *testing.T, e *testCoordEnv) {
	t.Helper()
	var mu sync.Mutex
	objects := make(map[string][]byte)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPut {
			objects[r.URL.Path], _ = io.ReadAll(r.Body)
			return
		}
		raw, ok := objects[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(raw)
		}
	}))
	t.Cleanup(srv.Close)
	keys := t.TempDir()
	before := storeSecretsDir
	storeSecretsDir = keys
	t.Cleanup(func() { storeSecretsDir = before })
	if err := os.WriteFile(filepath.Join(keys, "review-replan-store.key"), []byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	location := defaultLocations[0]
	e.registerHost(t, location)
	lifecycleSQL(t, e, `INSERT INTO store (id, host_id, bucket, endpoint, state)
		VALUES ('review-replan-store', $1, 'fleet', $2, 'reachable')`, location, srv.URL)
}

func seedReviewText(t *testing.T, e *testCoordEnv, executionID, report string) {
	t.Helper()
	lifecycleSQL(t, e, `INSERT INTO event(id, type, execution_id, payload, delta)
		VALUES ($1,'result',$2,$3,false)`, newID(), executionID, jsonBytes(doc{
		"data": doc{"result": report, "fleetNormalized": doc{"completed": true}},
	}))
}

func TestReviewReplanThemeAmendmentAndSecondTrip(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	seedReplanStore(t, e)
	taskID, writer, executionID := seedWriterTask(t, e, "Narrow the delivery work",
		"Expected outcome:\nReturn a delivery receipt.\n\nAcceptance checks:\nRead task status and the full delivery history of the task, including every earlier attempt, receipt and review report.")
	const theme = "docs/contracts/task-lifecycle.md#delivery-and-proof-states"
	now := time.Now().UTC()
	var oldReview string
	for i := range 2 {
		head := strings.Repeat("a", 40)
		review, _ := seedReviewRound(t, e, taskID, writer, executionID, head, reviewFail,
			"An in-scope defect", now.Add(time.Duration(i-5)*time.Minute), false)
		report := "head_sha: " + head + "\n## Verdict\nFail: an in-scope defect\n\n" +
			"F1 [brief-design] " + theme + ": The premise needs a design.\n" +
			"F2 [brief-design] " + theme + ": A duplicate of the same clause.\n"
		seedReviewText(t, e, review, report)
		oldReview = review
		if i == 0 {
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				ref, err := reviewConvergenceCheck(q, taskID, "fleet", executionID, writer, "", "session_start")
				if ref != nil || err != nil {
					t.Fatalf("one report with duplicate design tags triggered review replan: %+v %v", ref, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	refuse := func(sid, eid string) {
		t.Helper()
		status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
			"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false,
			"requestId": newID(), "callerSessionId": sid, "callerExecutionId": eid,
		}, e.ownerHeaders())
		if status != 409 || !strings.Contains(string(jsonBytes(body)), reviewConvergenceRefusalMessage) {
			t.Fatalf("review admission = %d %v", status, body)
		}
	}
	refuse(writer, executionID)
	lifecycleSQL(t, e, `INSERT INTO queued_message(id, session_id, task_id, project_id, state, text)
		VALUES ($1, $2, $3, 'fleet', 'queued', 'An earlier queued request.')`, newID(), writer, taskID)
	lifecycleSQL(t, e, `INSERT INTO queued_message(id, session_id, task_id, project_id, state, text, request_id, source)
		VALUES ($1, $2, $3, 'fleet', 'queued', 'A frozen review result.', $4, 'wake')`, newID(), writer, taskID, "wake:"+oldReview)
	lifecycleSQL(t, e, `INSERT INTO queued_message(id, session_id, task_id, project_id, state, text, request_id, source)
		VALUES ($1, $2, $3, 'fleet', 'queued', 'A frozen fallback review result.', $4, 'wake')`, newID(), writer, taskID, reviewResultWake+oldReview)
	pendingRetry := newID()
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data)
		VALUES ($1,$2,$3,'fleet','An expired review report.',$4)`,
		pendingRetry, reviewResultCause(oldReview), reviewResultQueue,
		jsonBytes(doc{"taskId": taskID, "executionId": oldReview, "unstoredReportId": "invented-pending-report"}))
	stop := func(eid, state string) {
		t.Helper()
		lifecycleSQL(t, e, `UPDATE execution SET state=$2, observation='confirmed', ended_at=now() WHERE id=$1`, eid, state)
	}
	stop(executionID, "cancelled")
	step := func() string {
		t.Helper()
		var result string
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			result, _, err = decideTaskAction(q, time.Now().UTC(), db.TaskWake{SourceID: task.ID})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got := step(); got != "" {
		var diag string
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM question WHERE task_id=$1 ORDER BY seq DESC LIMIT 1`, taskID).Scan(&diag)
		t.Fatalf("start replan step = %q: %s", got, diag)
	}

	var plan reviewReplan
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		_, r, err := reviewReplanLoad(q, taskID)
		plan = r
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if plan.SessionID == writer || plan.ExecutionID == "" || plan.Refusal.Theme != theme || plan.OldTextArtifact == "" {
		t.Fatalf("replan provenance = %+v", plan)
	}
	var parent string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT COALESCE(parent_execution_id, '') FROM execution WHERE id=$1`, plan.ExecutionID).Scan(&parent); err != nil || parent != executionID {
		t.Fatalf("replan should remain ancillary to the stopped writer: parent=%s err=%v", parent, err)
	}
	next := "Expected outcome:\nReturn a delivery receipt.\n\nAcceptance checks:\nRead the matching receipt.\n\nChecklist:\n- **Design** _first_: agree on the slice."
	newCheck := "Read the installed receipt."
	request := &Request{app: e.app, agent: "execution:" + plan.ExecutionID}
	request.person = e.app.people.Load().person(testOwnerEmail)
	if _, err := e.app.runOp(request, "task_update", jsonBytes(doc{
		"taskId": taskID, "expectedOutcome": next, "liveCheck": newCheck,
		"reviewReplan": doc{"summary": "Brief-design · delivery proof · check the matching receipt"},
	}), nil); err != nil {
		t.Fatal(err)
	}
	stop(plan.ExecutionID, "succeeded")
	if got := step(); got != "review replan applied" {
		t.Fatalf("apply replan step = %q", got)
	}
	var retryState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM problem WHERE id=$1`, pendingRetry).Scan(&retryState); err != nil || retryState != "closed" {
		t.Fatalf("pre-replan retry Problem state = %q (%v), want closed", retryState, err)
	}
	var stored, check, state, wait string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT expected_outcome, completion_requirements->>'liveCheck',state::text,coalesce(wait_reason,'')
	FROM task WHERE id=$1`, taskID).Scan(&stored, &check, &state, &wait); err != nil || stored != next || check != newCheck ||
		state != "in_progress" || wait != "" {
		t.Fatalf("stored task = %q, liveCheck=%q, state=%q, wait=%q (err %v)", stored, check, state, wait, err)
	}
	var fallbackState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM queued_message WHERE session_id=$1 AND text='A frozen fallback review result.'`, writer).Scan(&fallbackState); err != nil || fallbackState != "cancelled" {
		t.Fatalf("fallback wake after replan: %q (%v)", fallbackState, err)
	}
	var frozenState, ordinaryState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
		(SELECT state FROM queued_message WHERE session_id=$1 AND text='A frozen review result.'),
		(SELECT state FROM queued_message WHERE session_id=$1 AND text='An earlier queued request.')`, writer).Scan(&frozenState, &ordinaryState); err != nil ||
		frozenState != "cancelled" || ordinaryState != "queued" {
		t.Fatalf("queue after replan: frozen=%q ordinary=%q err=%v", frozenState, ordinaryState, err)
	}
	var auditValue []byte
	var writer2, exec2 string
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		p, r, err := reviewReplanLoad(q, taskID)
		if err != nil {
			return err
		}
		if !r.Finished || r.AppliedAt == nil || p.ClosedAt == nil {
			t.Fatalf("replan did not settle: %+v %+v", r, p)
		}
		writer2 = r.Change.RestartSessionID
		runs, err := agentExecutions(q, writer2)
		if err != nil || len(runs) != 1 {
			t.Fatalf("fresh writer has %d executions: %v", len(runs), err)
		}
		exec2 = runs[0].ID
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", exec2, writer2, "", "session_start")
		if ref != nil || err != nil {
			t.Fatalf("pre-replan rounds still blocked review: %+v %v", ref, err)
		}
		art, err := artifactBytes(withTx(q), e.app, r.OldTextArtifact, 1<<16)
		if err != nil || string(art) != plan.OldText {
			t.Fatalf("old task text artifact = %q, %v", art, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value FROM audit_log WHERE target='task:'||$1 AND field='review-replan'`, taskID).Scan(&auditValue); err != nil {
		t.Fatal(err)
	}
	var record reviewReplanAudit
	if err := json.Unmarshal(auditValue, &record); err != nil || record.OldTextHash != sha256hex([]byte(plan.OldText)) ||
		record.NewTextHash != sha256hex([]byte(next)) || record.ExecutionID != plan.ExecutionID || record.RoundCount != 2 {
		t.Fatalf("replan audit = %+v, %v", record, err)
	}
	late, _ := seedReviewRound(t, e, taskID, writer, executionID, strings.Repeat("a", 40), reviewFail,
		"Late receipt from before the replan", time.Now().Add(time.Second), false)
	lifecycleSQL(t, e, `UPDATE session SET created_at=$2 WHERE id=(SELECT session_id FROM execution WHERE id=$1)`, late, now.Add(-time.Minute))
	// One new Fail: with the late pre-replan Fail counted it would reach the two-Fail limit.
	seedReviewRound(t, e, taskID, writer2, exec2, strings.Repeat("e", 40), reviewFail, "New fail", time.Now().Add(time.Second), false)
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", exec2, writer2, "", "session_start")
		if ref != nil {
			t.Fatalf("pre-replan reviewer finished late and counted against new work: %+v", ref)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	seedReviewRound(t, e, taskID, writer2, exec2, strings.Repeat("e", 40), reviewFail, "Second new fail", time.Now().Add(3*time.Second), false)
	refuse(writer2, exec2)
	stop(exec2, "cancelled")
	if got := step(); got != "second review convergence trip" {
		t.Fatalf("second trip = %q", got)
	}
	_ = step()
	var count int
	var questionID string
	var options []string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id, options FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&questionID, &options); err != nil {
		t.Fatal(err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&count); err != nil ||
		count != 1 || !slices.Equal(options, []string{reviewReplanNarrow, reviewReplanExternal, reviewConvergenceCancel}) {
		t.Fatalf("owner questions = %d, options %v, err %v", count, options, err)
	}
	code, response := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": questionID, "answer": reviewReplanNarrow}, e.ownerHeaders())
	if code != 409 || !strings.Contains(string(jsonBytes(response)), "Edit the task with the narrowed text") {
		t.Fatalf("Narrow before the required edit = %d %v", code, response)
	}
	newerCheck := "Read the owner-confirmed live receipt."
	amended := strings.Replace(next, "agree on the slice", "check the receipt route", 1)
	e.opInto(t, "task_update", doc{"taskId": taskID, "liveCheck": newerCheck, "expectedOutcome": amended}, e.ownerHeaders(), &contract.TaskDetail{})
	e.opInto(t, "question_answer", doc{"questionId": questionID, "answer": reviewReplanNarrow}, e.ownerHeaders(), &contract.QuestionRow{})
	e.opInto(t, "question_answer", doc{"questionId": questionID, "answer": reviewReplanNarrow}, e.ownerHeaders(), &contract.QuestionRow{})
	e.opInto(t, "task_update", doc{"taskId": taskID, "action": "pause"}, e.ownerHeaders(), &contract.TaskDetail{})
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	var heldPlanDone bool
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((data->>'finished')::boolean,false)
		FROM problem WHERE cause=$1`, reviewReplanCause(taskID)).Scan(&heldPlanDone); err != nil || heldPlanDone {
		t.Fatalf("the pause must fence an approved replan: finished=%t err=%v", heldPlanDone, err)
	}
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var compatibilityWakes int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task_wake WHERE id='reply:'||$1`, questionID).
		Scan(&compatibilityWakes); err != nil || compatibilityWakes != 0 {
		t.Fatalf("repeated answer and lifecycle audit generated %d ordinary reply wakes, err=%v", compatibilityWakes, err)
	}
	e.opInto(t, "task_update", doc{"taskId": taskID, "action": "resume"}, e.ownerHeaders(), &contract.TaskDetail{})
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		_, r, err := reviewReplanLoad(q, taskID)
		if err != nil {
			return err
		}
		if !r.Finished || r.Change.RestartSessionID == "" || r.Change.RestartSessionID == writer2 {
			t.Fatalf("owner Narrow did not start a fresh writer: %+v", r.Change)
		}
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		check, err := taskLiveCheck(task)
		if deref(task.ExpectedOutcome) != amended || check != newerCheck {
			t.Fatalf("owner Narrow did not apply new scope while retaining the newer check: outcome=%q check=%q", deref(task.ExpectedOutcome), check)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		rows, err := q.db().TaskReviewReplanChanges(q.ctx(), db.TaskReviewReplanChangesParams{
			WindowStart: now.Add(-time.Minute), WindowEnd: time.Now().Add(time.Minute),
		})
		if err != nil {
			return err
		}
		if len(rows) != 2 {
			t.Fatalf("daily summary changes = %d; want the owner amendment and one replan", len(rows))
		}
		var amendment reviewReplanAudit
		if err := json.Unmarshal(rows[0].Value, &amendment); err != nil || amendment.RoundCount != 2 ||
			amendment.OldTextHash != sha256hex([]byte(next)) || amendment.NewTextHash != sha256hex([]byte(amended)) ||
			amendment.Change != "The owner revised the task text and live check" {
			t.Fatalf("latest daily summary change = %+v, %v", amendment, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReviewReplanPR1911CountsAgainstPR1929(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, writer, executionID := seedWriterTask(t, e, "Replacement PR", "Old rounds stay on the old PR.")
	start := time.Now().UTC().Add(-10 * time.Minute)
	oldHead, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	publish := func(number int, at time.Time, head string) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO audit_log(id, actor, target, project_id, field, at, value)
			VALUES ($1, 'host:test', 'publishing:taskqorg/fleet', 'fleet', 'publish_draft', $2, $3::jsonb)`,
			newID(), at, jsonBytes(doc{"sourceExecutionId": executionID, "number": number,
				"provider": "github", "host": "github.com", "repo": "taskqorg/fleet", "headSha": head,
				"branch": "fleet/" + writer, "state": "OPEN"}))
	}
	publish(1911, start, oldHead)
	for i := range 3 {
		seedReviewRound(t, e, taskID, writer, executionID, oldHead, reviewFail, "PR 1911 defect",
			start.Add(time.Duration(i+1)*time.Minute), false)
	}
	publish(1929, start.Add(4*time.Minute), newHead)
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", executionID, writer, newHead, "session_start")
		if ref == nil || ref.FailCount != 3 {
			t.Fatalf("opening another PR discarded confirmed Fail rounds: %+v, %v", ref, err)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	status := func(receivedAt, observedAt time.Time, state, head string) {
		t.Helper()
		lifecycleSQL(t, e, `INSERT INTO audit_log(id, actor, target, project_id, field, at, value)
			VALUES ($1, 'host:test', 'publishing:taskqorg/fleet', 'fleet', 'status', $2, $3::jsonb)`,
			newID(), receivedAt, jsonBytes(doc{"sourceExecutionId": executionID, "number": 1911,
				"provider": "github", "host": "github.com", "repo": "taskqorg/fleet", "headSha": head,
				"branch": "fleet/" + writer, "state": state, "result": doc{"observedAt": observedAt}}))
	}
	status(start.Add(4*time.Minute), start.Add(3*time.Minute), "OPEN", oldHead)
	status(start.Add(5*time.Minute), start.Add(2*time.Minute), "CLOSED", oldHead)
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		ref, err := reviewConvergenceCheck(q, taskID, "fleet", executionID, writer, newHead, "session_start")
		if ref == nil || ref.FailCount != 3 {
			t.Fatalf("delayed CLOSED receipt superseded a newer open observation: %+v, %v", ref, err)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	branch, movedHead := "fleet/"+writer, strings.Repeat("d", 40)
	status(start.Add(7*time.Minute), start.Add(6*time.Minute), "OPEN", movedHead)
	deliveryMu.Lock()
	saved := deliveryLast
	deliveryLast = deliveryState{repos: map[string]*deliveryRepo{"taskqorg/fleet": {
		ci: deliveryEvidence{ReadAt: start.Add(5 * time.Minute)},
		items: []contract.DeliveryItem{{ProjectId: "fleet", Repo: "taskqorg/fleet", Provider: ptr("github"), Host: ptr("github.com"),
			Number: 1911, Branch: &branch, HeadSha: &oldHead, Stage: contract.DeliveryStagePrOpen}},
	}}}
	deliveryMu.Unlock()
	t.Cleanup(func() { deliveryMu.Lock(); deliveryLast = saved; deliveryMu.Unlock() })
	lifecycleSQL(t, e, `INSERT INTO forge_retirement(id, project_id, request_id, provider, forge_host, repo, repo_id,
		provider_repository_id, request_number, source_ref, base_ref, branch_prefix, expected_head_sha, directed_by, keep_branch, state, closed_at, closed_by)
		VALUES ($1, 'fleet', $1, 'github', 'github.com', 'taskqorg/fleet', 'main', 123, 1911, $2, 'main', 'fleet/', $3, $4, true, 'closed', $5, 'test')`,
		newID(), branch, movedHead, testOwnerEmail, start.Add(8*time.Minute).Format(time.RFC3339Nano))
	for i, head := range []string{"", strings.Repeat("c", 40), oldHead} {
		eid, _ := seedReviewRound(t, e, taskID, writer, executionID, head, reviewFail, "Late PR 1911 result",
			start.Add(time.Duration(i+5)*time.Minute), false)
		lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_build_object('createdAt',$2::bigint) WHERE id=$1`,
			eid, start.Add(3*time.Minute).UnixMilli())
	}
	for i := range 3 {
		eid, _ := seedReviewRound(t, e, taskID, writer, executionID, movedHead, reviewFail, "Retired PR's final head",
			start.Add(time.Duration(7+i)*time.Minute), false)
		lifecycleSQL(t, e, `UPDATE execution SET data=jsonb_build_object('createdAt',$2::bigint) WHERE id=$1`,
			eid, start.Add(6*time.Minute).UnixMilli())
	}
	assertCountContinues := func() {
		t.Helper()
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			ref, err := reviewConvergenceCheck(q, taskID, "fleet", executionID, writer, newHead, "session_start")
			// The Fail count belongs to the task: the replacement PR continues it.
			if ref == nil || err != nil || ref.FailCount != 9 {
				t.Fatalf("replacement PR 1929 must continue the task's Fail count: %+v %v", ref, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertCountContinues()
	// The only durable observation of the moved head can be the close receipt.
	lifecycleSQL(t, e, `DELETE FROM audit_log WHERE field='status' AND target='publishing:taskqorg/fleet'
		AND project_id='fleet' AND value->>'number'='1911' AND value->>'headSha'=$1`, movedHead)
	deliveryMu.Lock()
	deliveryLast = deliveryState{}
	deliveryMu.Unlock()
	assertCountContinues()
}

func TestReviewReplanPassRequiresTheReviewedCheckout(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, writer, source := seedWriterTask(t, e, "Pass provenance", "Preserve review authority.")
	checked, reported := strings.Repeat("a", 40), strings.Repeat("b", 40)
	review, _ := seedReviewRound(t, e, taskID, writer, source, checked, reviewPass, "", time.Now(), true)
	lifecycleSQL(t, e, `UPDATE session SET payload=payload || $2::jsonb WHERE id=(SELECT session_id FROM execution WHERE id=$1)`,
		review, jsonBytes(doc{"agentConfig": doc{"id": claudeReviewProfile}}))
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		change := db.TaskLatestPublishedPRRow{Number: 1929, Branch: "fleet/" + writer, SourceExecutionID: source}
		if reviewConvergencePassEligible(q, change, review, reported) || !reviewConvergencePassEligible(q, change, review, checked) {
			t.Fatal("Pass eligibility must use the reviewer's actual checkout")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReviewReplanPreservesNewerTaskFields(t *testing.T) {
	task := db.Task{ID: "invented-task", ExpectedOutcome: ptr("Newer acceptance wording."), CompletionRequirements: jsonBytes(doc{"liveCheck": "Original check"})}
	plan := reviewReplan{OldText: "Original task wording.", OldLiveCheck: "Original check",
		ProposedText: ptr("Replanned acceptance."), ProposedLiveCheck: ptr("Read the new receipt.")}
	fields, changed := reviewReplanFields(task, &plan)
	if !changed || fields.ExpectedOutcome != nil || deref(fields.LiveCheck) != "Read the new receipt." {
		t.Fatalf("replan overwrote a newer task edit or dropped an unaffected amendment: %+v", fields)
	}
}

func TestTaskUpdateLiveCheckAndUnknownFields(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, _, _ := seedWriterTask(t, e, "Live check", "Expected result.")
	h := e.ownerHeaders()
	lifecycleSQL(t, e, `UPDATE task SET completion_requirements='{"visualImpact":"nonvisual","liveCheck":"Old criterion","acceptance":"human"}' WHERE id=$1`, taskID)
	for _, row := range []struct {
		request doc
		status  int
		want    string
	}{
		{doc{"taskId": taskID, "liveCheck": "New criterion"}, 200, "New criterion"},
		{doc{"taskId": taskID, "liveChek": "Typo", "liveCheck": "Do not save"}, 400, "New criterion"},
		{doc{"taskId": taskID, "expectedOutcome": "Edited expected result."}, 200, "New criterion"},
		{doc{"taskId": taskID, "liveCheck": ""}, 200, ""},
	} {
		status, body := e.callJSON(t, "POST", "/api/ops/task_update", row.request, h)
		if status != row.status {
			t.Fatalf("task_update %v = %d %v want %d", row.request, status, body, row.status)
		}
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			check, err := taskLiveCheck(task)
			if err != nil || check != row.want || designImpactOf(task.CompletionRequirements) != "nonvisual" ||
				jsonPathString(task.CompletionRequirements, "acceptance") != "human" {
				t.Fatalf("check %q policy %s err %v", check, task.CompletionRequirements, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReviewReplanRetirementReceiptReleasesFreshWriter(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, eid := seedWriterTask(t, e, "Retain source when replacing PR", "Preserve the revised scope.")
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', ended_at=now() WHERE id=$1`, eid)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
	closeRequest := reviewReplanClosePrefix + "invented-close"
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		rc := reviewConvergenceData{WriterSessionID: sid, PRBranch: "fleet/" + sid, PRBaseBranch: "saved-base",
			PRProvider: "github", PRHost: "github.com", PRRepo: "taskqorg/fleet",
			PRHead: strings.Repeat("a", 40), PRNumber: 1929, CloseRequestID: closeRequest, ClosePending: true}
		_, err = problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
			Text: "Invented retained source", Data: reviewReplan{TaskID: taskID, Change: rc, AppliedAt: &now}})
		if err != nil {
			return err
		}
		wait, _, err := reviewReplanStep(q, task, now)
		if err != nil || wait != "review replan awaits PR retirement" {
			t.Fatalf("writer released before retirement confirmation: %s %v", wait, err)
		}
		assertRetirementOwned := func() {
			t.Helper()
			owned, err := reviewConvergenceOwnsClosedChange(q, taskID, "github:github.com/taskqorg/fleet#1929")
			if err != nil || !owned {
				t.Fatalf("delivery recovery did not recognize owned replan retirement: %v, %v", owned, err)
			}
		}
		assertRetirementOwned()
		receipt := db.ForgeRetirement{RequestID: closeRequest, ClosedAt: ptr(now.Format(time.RFC3339Nano))}
		if err := completeReviewConvergenceAfterPRClose(q, receipt); err != nil {
			return err
		}
		assertRetirementOwned()
		step, _, err := reviewReplanStep(q, task, now)
		if err != nil || step != "review replan PR retired" {
			t.Fatalf("after confirmed retirement = %q %v", step, err)
		}
		p, r, err := reviewReplanLoad(q, taskID)
		if err != nil {
			return err
		}
		if p.ClosedAt == nil || !r.Finished || r.Change.RestartSessionID == "" || r.Change.RestartSessionID == sid ||
			r.Change.PRBranch != rc.PRBranch {
			t.Fatalf("retired request did not retain source and release fresh writer: %+v", r.Change)
		}
		s, err := sessionByID(q, r.Change.RestartSessionID)
		if err != nil {
			return err
		}
		if s.StartBaseBranch != "main" || s.Access != "write" || !isTrue(s.Branch) {
			t.Fatalf("fresh writer is not on main's writable branch: %+v", s)
		}
		if err := completeReviewConvergenceAfterPRClose(q, receipt); err != nil {
			return err
		}
		if _, _, err := decideTaskAction(q, now, db.TaskWake{SourceID: taskID}); err != nil {
			return err
		}
		sessions, err := q.db().TaskSessionIDs(q.ctx(), &taskID)
		if err != nil || len(sessions) != 2 {
			t.Fatalf("retirement replay changed writer sessions: %v, %v", sessions, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReviewReplanOwnerAmendmentAuditsAppliedText(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, eid := seedWriterTask(t, e, "Owner scope decision", "Original requirement.")
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', ended_at=now() WHERE id=$1`, eid)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		r := reviewReplan{TaskID: taskID, OldText: deref(task.ExpectedOutcome), ExecutionID: eid,
			Change: reviewConvergenceData{WriterSessionID: sid}, ProposedText: ptr("Owner-approved requirement."),
			Proposal: &contract.TaskReviewReplanProposal{Summary: "Owner narrowed the requirement"}}
		id, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet", Text: "Review replan", Data: r})
		if err != nil {
			return err
		}
		row, err := problemFind(q, id, "")
		if err != nil {
			return err
		}
		return reviewReplanEscalate(q, task, row, &r, "The proposal drops an expected-outcome line.")
	}); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	var reply contract.QuestionRow
	e.opInto(t, "question_answer", doc{"questionId": id, "answer": reviewReplanNarrow}, e.ownerHeaders(), &reply)
	var count int
	var hash, change string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*),max(value->>'NewTextHash'),max(value->>'Change')
		FROM audit_log WHERE target='task:'||$1 AND field='review-replan'`, taskID).Scan(&count, &hash, &change); err != nil ||
		count != 1 || hash != sha256hex([]byte("Owner-approved requirement.")) || change != "Owner narrowed the requirement" {
		t.Fatalf("owner-scoped audit count=%d hash=%q change=%q err=%v", count, hash, change, err)
	}
}

func TestReviewReplanFirstOwnerEditUsesEscalationBaseline(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	const original = "Original requirement."
	const beforeApproval = "Revised requirement.\n\nChecklist:\n- Design first: agree on the slice."
	const amended = "Owner-approved requirement."
	taskID, sid, eid := seedWriterTask(t, e, "Owner scope decision", beforeApproval)
	lifecycleSQL(t, e, `UPDATE execution SET state='failed', ended_at=now() WHERE id=$1`, eid)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		r := reviewReplan{TaskID: taskID, OldText: original, ExecutionID: eid, Change: reviewConvergenceData{WriterSessionID: sid}}
		id, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet", Text: "Review replan", Data: r})
		if err != nil {
			return err
		}
		row, err := problemFind(q, id, "")
		if err != nil {
			return err
		}
		return reviewReplanEscalate(q, task, row, &r, "The replan ended without a task_update.")
	}); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	e.opInto(t, "task_update", doc{"taskId": taskID, "expectedOutcome": amended}, e.ownerHeaders(), &contract.TaskDetail{})
	e.opInto(t, "question_answer", doc{"questionId": id, "answer": reviewReplanNarrow}, e.ownerHeaders(), &contract.QuestionRow{})
	var before, after, change string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'OldTextHash',value->>'NewTextHash',value->>'Change'
		FROM audit_log WHERE target='task:'||$1 AND field='review-replan'`, taskID).Scan(&before, &after, &change); err != nil ||
		before != sha256hex([]byte(beforeApproval)) || after != sha256hex([]byte(amended)) || change != "The owner revised the task text" {
		t.Fatalf("first escalation edit audit: before=%q after=%q change=%q err=%v", before, after, change, err)
	}
}

func TestReviewReplanGuardOnLongOperation(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	_, _, executionID := seedWriterTask(t, e, "Ordinary pipeline caller", "Review a task.")
	q := &Request{app: e.app, agent: "execution:" + executionID, person: e.app.people.Load().person(testOwnerEmail)}
	if err := authorizeOp(q, "pipeline_run"); err != nil {
		t.Fatal(err)
	}
}

func TestReviewReplanRetainsOriginalBranchOwner(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, ownerSession, ownerExecution := seedWriterTask(t, e, "Keep the original PR", "Keep the exact existing head.")
	hostID := "review-replan-original-writer"
	e.registerHost(t, hostID)
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now(), host_id=$2 WHERE id=$1`, ownerExecution, hostID)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
	lifecycleSQL(t, e, `INSERT INTO host_observation(id, last_seen_at, payload) VALUES ($1,now(),'{"capabilities": []}'::jsonb)`, hostID)
	lifecycleSQL(t, e, `INSERT INTO queued_message(id, session_id, task_id, project_id, state, text)
		VALUES ($1,$2,$3,'fleet','queued','Retain this request.')`, newID(), ownerSession, taskID)
	oldReply := seedObsoleteReviewReply(t, e, taskID, ownerSession, "ordinary message recorded")
	failedReply := seedObsoleteReviewReply(t, e, taskID, ownerSession, "reply requires recovery")
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{oldReply: "cancelled", failedReply: "absent"} {
		var status, state string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT w.disposition,coalesce(m.state::text,'absent') FROM task_wake w
			LEFT JOIN queued_message m ON m.request_id=w.id WHERE w.id=$1`, id).Scan(&status, &state)
		if err != nil || status != "decision recorded" || state != want {
			t.Fatalf("obsolete reply status=%q queue=%q err=%v", status, state, err)
		}
	}
	newerSession := newID()
	lifecycleSQL(t, e, `INSERT INTO session(id, project_id, task_id, directed_by, payload) VALUES ($1,'fleet',$2,$3,'{"access":"write","branch":true}')`,
		newerSession, taskID, testOwnerEmail)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		head := strings.Repeat("a", 40)
		change := reviewConvergenceData{WriterSessionID: newerSession, PRProvider: "github", PRHost: "github.com",
			PRRepo: projectpublisher.Repo, PRBranch: "fleet/" + ownerSession, PRHead: head, PRNumber: 1929, PRBaseBranch: "main"}
		if err := audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
			Provider: change.PRProvider, Host: change.PRHost, Repo: change.PRRepo, Number: change.PRNumber,
			Branch: change.PRBranch, HeadSha: head, BaseBranch: &change.PRBaseBranch, State: "OPEN", SourceExecutionId: &ownerExecution,
		}, auditExtra{ProjectID: task.ProjectID}); err != nil {
			return err
		}
		plan := reviewReplan{TaskID: taskID, Change: change, AppliedAt: ptr(time.Now()),
			Proposal: &contract.TaskReviewReplanProposal{KeepHead: &head}}
		id, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
			Text: "Verify the retained pull request", Data: plan})
		if err != nil {
			return err
		}
		problem, err := problemFind(q, id, "")
		if err != nil {
			return err
		}
		claim := &kitClaim{}
		q.reviewReplanWake = claim
		if err := reviewReplanResume(q, task, problem, &plan); err != nil || claim.Call == nil || plan.Finished {
			t.Fatalf("retained head needs a fresh forge read: finished=%t err=%v", plan.Finished, err)
		}
		claim.Result, claim.Call = replanLiveHead{Binding: replanHeadBindingOf(change), Matches: true}, nil
		if err := reviewReplanResume(q, task, problem, &plan); err != nil || !plan.Finished {
			t.Fatalf("confirmed retained head should resume: finished=%t err=%v", plan.Finished, err)
		}
		if err := reviewReplanResume(q, task, problem, &plan); err != nil {
			return err
		}
		runs, err := agentExecutions(q, ownerSession)
		if err != nil || len(runs) != 2 {
			t.Fatalf("expected a new turn in the original branch owner, got %d, %v", len(runs), err)
		}
		next := runs[1]
		if !next.FreshReviewContext || next.Dispatch == nil || deref(next.Dispatch.Host) != hostID {
			t.Fatalf("expected pinned fresh context in the branch owner, got %+v", next)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var outcome string
	var director string
	var queued int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT expected_outcome,directed_by,
		(SELECT count(*) FROM queued_message WHERE task_id=$1 AND state='queued') FROM task WHERE id=$1`, taskID).
		Scan(&outcome, &director, &queued); err != nil || outcome != "Keep the exact existing head." || director != testOwnerEmail || queued != 1 {
		t.Fatalf("saved outcome=%q director=%q remaining queued=%d err=%v", outcome, director, queued, err)
	}
}

func seedObsoleteReviewReply(t *testing.T, e *testCoordEnv, taskID, sid, disposition string) string {
	t.Helper()
	id := newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,session_id,text,state,answer,answered_at,data)
		VALUES ($1,'operator_decision','fleet',$2,$3,'Review convergence decision','answered',$4,now(),
		'{"reviewConvergence":{"replanProblemId":"invented"}}')`, id, taskID, sid, reviewReplanNarrow)
	request := "reply:" + id
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id,disposition)
		VALUES ($1,'reply',$2,$3,'fleet',$4)`, request, id, taskID, disposition)
	if disposition == "ordinary message recorded" {
		lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,task_id,project_id,request_id,state,source,text)
			VALUES ($1,$2,$3,'fleet',$4,'queued','wake','Obsolete copy of the decision')`, newID(), sid, taskID, request)
	}
	return request
}

func TestReviewReplanReportsConfirmedRetirementRefusal(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, writer := seedWriterTask(t, e, "Narrow the task", "Already saved narrowed scope.")
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now() WHERE id=$1`, writer)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting',wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
	seedObsoleteReviewReply(t, e, taskID, sid, "ordinary message recorded")
	seedObsoleteReviewReply(t, e, taskID, sid, "reply requires recovery")
	const refusal = "close_pr fence: current closure event could not be attributed"
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		plan := reviewReplan{TaskID: taskID, AppliedAt: ptr(time.Now()),
			// The owner's Cancel retires the PR; a Narrow retirement is never admitted (TestReviewReplanNarrowKeepsThePROpen).
			Change: reviewConvergenceData{PRRepo: projectpublisher.Repo, PRNumber: 2020, CloseRequestID: "invented-retirement-request", CloseError: refusal,
				AppliedAction: reviewConvergenceCancel}}
		return problemRaise(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet", Text: "Review replan", Data: plan})
	}); err != nil {
		t.Fatal(err)
	}
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	var detail contract.TaskDetail
	e.opInto(t, "task_get", doc{"taskId": taskID}, e.ownerHeaders(), &detail)
	action := detail.NextAction
	if action == nil || action.Kind != contract.TaskNextActionKindReconcile ||
		!strings.Contains(action.ReleaseCondition, "Fleet Delivery must confirm that this exact change closed without merge") ||
		!strings.Contains(action.ReleaseCondition, projectpublisher.Repo+"#2020") ||
		!strings.Contains(action.ReleaseCondition, refusal) {
		t.Fatalf("expected the publishing prerequisite, got %+v", action)
	}
	if len(detail.Executions) != 1 || detail.Executions[0].Id != writer {
		t.Fatalf("an unresolved retirement must leave the previous writer as the only attempt: %+v", detail.Executions)
	}
}

func TestReviewReplanRetirementFences(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, _ := seedWriterTask(t, e, "Exact PR retirement", "Keep its branch.")
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		head := strings.Repeat("a", 40)
		rc := reviewConvergenceData{PRProvider: "github", PRHost: "github.com", PRRepo: "taskqorg/fleet",
			PRNumber: 1929, PRHead: head, PRBranch: "fleet/" + sid, ClosePending: true,
			AuthorizedActorEmail: testOwnerEmail, CloseRequestID: reviewReplanClosePrefix + "invented"}
		now := time.Now()
		_, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
			Text: "Invented replan", Data: reviewReplan{TaskID: taskID, Change: rc, AppliedAt: &now}})
		if err != nil {
			return err
		}
		command := contract.PublishingCommandPayload{Provider: rc.PRProvider, Host: rc.PRHost, Repo: rc.PRRepo,
			ProjectId: "fleet", Branch: &rc.PRBranch, ExpectedHeadSha: &head, RequestId: rc.CloseRequestID,
			KeepBranch: ptr(true), Number: &rc.PRNumber}
		check := func(want bool) {
			t.Helper()
			allowed, err := mayRetirePublishingBranch(q, q.peopleSnapshot().person(testOwnerEmail), command)
			if err != nil || allowed != want {
				t.Fatalf("retirement authorized = %v want %v, %v", allowed, want, err)
			}
		}
		check(true)
		command.ExpectedHeadSha = ptr(strings.Repeat("b", 40))
		check(false)
		command.ExpectedHeadSha = &head
		command.KeepBranch = ptr(false)
		check(false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReviewReplanInputsAndOutcomeBoundaries(t *testing.T) {
	for _, provider := range []string{"github", "gitlab"} {
		if !isTrue(gatewayProviders[provider].Tools["review_replan_document"].TextReply) {
			t.Errorf("%s design documents need the gateway text reply envelope", provider)
		}
	}
	const markdown = "# Decisions\n\nKeep the receipt.\n"
	if got := replanDocumentText(jsonBytes(doc{"text": markdown})); got != markdown {
		t.Fatalf("replan document text = %q", got)
	}
	noPR := reviewReplanForgeEvidence(context.Background(), nil, reviewConvergenceRefusal{}, nil,
		"Read docs/contracts/task-lifecycle.md#delivery-and-proof-states.")
	if noPR.Complete || !strings.Contains(noPR.Designs, "docs/contracts/task-lifecycle.md") ||
		!strings.Contains(noPR.Designs, "Original unavailable") {
		t.Fatalf("design evidence without a bound repository = %+v", noPR)
	}
	revision := strings.Repeat("1", 40)
	explicit := replanDesignPaths("https://github.com/taskqorg/specq/blob/" + revision + "/docs/decisions.md")
	repos := []projectRepo{{Remote: "https://github.com/taskqorg/fleet"}, {Remote: "https://github.com/taskqorg/specq"}}
	if len(explicit) != 1 {
		t.Fatalf("explicit link did not parse: %+v", explicit)
	}
	repo, found := replanDesignRepo(explicit[0], contract.RepoRef{}, repos)
	if !found || repo.Slug != "taskqorg/specq" || explicit[0].Revision != revision {
		t.Fatalf("explicit design citation did not bind its configured repository: %+v", explicit)
	}
	if _, found := replanDesignRepo(explicit[0], contract.RepoRef{}, repos[:1]); found {
		t.Fatal("unconfigured design repository was accepted")
	}
	report := "F1 [brief-design] docs/brief.md#goal: Real finding.\n" +
		"````text\nF2 [brief-design] docs/brief.md#example: Quoted example.\n```\n" +
		"F3 [brief-design] docs/brief.md#nested: Still quoted.\n````\n" +
		"F4 [brief-design] -: Uncited.\nF5 [brief-design] arbitrary text: Uncited.\nF6 [brief-design] task text L12: Valid.\n" +
		"F7 [brief-design] ../README.md#verification: Outside the repository.\n"
	if want := []string{"docs/brief.md#goal", "task text L12"}; !slices.Equal(designThemeClauses(report), want) {
		t.Fatalf("themes = %v want %v", designThemeClauses(report), want)
	}
	indentedFence := "```text\n    ```\nF1 [brief-design] docs/brief.md#quoted: Still inside the example.\n```\n"
	if themes := designThemeClauses(indentedFence); len(themes) != 0 {
		t.Fatalf("an indented example fence introduced findings: %v", themes)
	}
	text := "https://github.com/taskqorg/fleet/blob/main/docs/designs/fleet-delivery-pipeline.md#review-rounds-are-bounded docs/contracts/task-lifecycle.md //github.com/other/spec/blob/revised/docs/contracts/task-lifecycle.md"
	want := []replanDesignReference{
		{Path: "docs/designs/fleet-delivery-pipeline.md", Host: "github.com", Repository: "taskqorg/fleet", Revision: "main", Linked: true},
		{Path: "docs/contracts/task-lifecycle.md"},
		{Path: "docs/contracts/task-lifecycle.md", Host: "github.com", Repository: "other/spec", Revision: "revised", Linked: true},
	}
	got := replanDesignPaths(text)
	if !slices.Equal(got, want) {
		t.Fatalf("design inputs = %+v want %+v", got, want)
	}
	binding := reviewConvergenceRefusal{PRHost: "github.com", PRRepo: "taskqorg/fleet"}
	primary := contract.RepoRef{Provider: binding.PRProvider, Host: binding.PRHost, Slug: binding.PRRepo}
	for i, design := range got {
		if _, found := replanDesignRepo(design, primary, nil); found != (i != 2) {
			t.Fatalf("unexpected project repository binding for %+v", design)
		}
	}
	const old = "Expected outcome:\nKeep the receipt.\n\nAcceptance checks:\nCheck the route."
	const dropped = "Expected outcome:\n\nOut list:\nKeep the receipt."
	const bold = "Expected outcome:\n\n**Out list:**\nKeep the receipt."
	const nested = "Expected outcome:\n\n# Out list\nDeferred paths\n--------------\nKeep the receipt."
	if !droppedReviewOutcome(old, dropped) || !droppedReviewOutcome(old, bold) || !droppedReviewOutcome(old, nested) || droppedReviewOutcome(old, strings.ReplaceAll(old, "Check the route.", "Check the receipt.")) {
		t.Fatal("replan must preserve outcome lines in the outcome scope and allow changing acceptance checks")
	}
	for _, original := range []string{"Checklist:\n- Design first: agree on the slice.", "## Checklist\n\n1. **Design-first** before work.", "Checklist:\n- **Design** first: agree on the slice."} {
		if got := designFirstReplanText(original); got != original {
			t.Fatalf("checklist already starts with design-first: %q became %q", original, got)
		}
	}
}

func TestReviewReplanPublishChoiceKeepsQuestionOpenOnMovedHead(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, eid := seedWriterTask(t, e, "Verify publishing lease", "Keep the exact reviewed result.")
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled',ended_at=now() WHERE id=$1`, eid)
	change := reviewConvergenceData{
		PRProvider: "github", PRHost: "github.com", PRRepo: projectpublisher.Repo,
		PRBranch: "fleet/" + sid, PRBaseBranch: "main", PRNumber: 1929, PRHead: strings.Repeat("a", 40),
		WriterSessionID: sid, LastPassedHead: strings.Repeat("b", 40), LastPassedArtifactID: "invented-passing-review",
	}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		plan := reviewReplan{TaskID: taskID, Change: change, OldText: deref(task.ExpectedOutcome),
			ExecutionID: eid, ProposedText: ptr("Keep the reviewed result in the core slice.")}
		id, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
			Text: "Verify current publishing lease", Data: plan})
		if err != nil {
			return err
		}
		problem, err := problemFind(q, id, "")
		if err != nil {
			return err
		}
		q.reviewReplanWake = &kitClaim{Result: replanLiveHead{Binding: replanHeadBindingOf(change), Observed: true, Matches: true}}
		return reviewReplanEscalate(q, task, problem, &plan, "The proposal drops an expected-outcome line.")
	}); err != nil {
		t.Fatal(err)
	}

	var id string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND state='open'`, taskID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	status, _ := e.callJSON(t, "POST", "/api/ops/question_answer",
		doc{"questionId": id, "answer": strings.TrimSpace(reviewConvergencePublishPrefix)}, e.ownerHeaders())
	if status != 409 {
		t.Fatalf("an unverified choice must leave the card actionable: status=%d", status)
	}

	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		var row db.Question
		claim := &kitClaim{}
		q.reviewReplanWake = claim
		if handled, err := reviewReplanPublishStep(q, task); err != nil || !handled || claim.Call == nil {
			t.Fatalf("owner choice needs a new observation: handled=%t err=%v", handled, err)
		}
		claim.Result, claim.Call = replanLiveHead{Binding: replanHeadBindingOf(change), Observed: true}, nil
		if handled, err := reviewReplanPublishStep(q, task); err != nil || !handled {
			t.Fatalf("reject stale lease: handled=%t err=%v", handled, err)
		}
		row, err = q.db().TaskReviewConvergenceQuestion(q.ctx(), taskID)
		if err != nil {
			return err
		}
		var data questionData
		if err := json.Unmarshal(row.Data, &data); err != nil || row.ID != id ||
			row.State != db.QuestionStateOpen || data.ReviewConvergence == nil ||
			data.ReviewConvergence.LastPassedArtifactID != "" {
			t.Fatalf("question after stale lease: state=%v data=%+v err=%v", row.State, data.ReviewConvergence, err)
		}
		var options []string
		if err := json.Unmarshal(row.Options, &options); err != nil ||
			!slices.Equal(options, []string{reviewReplanNarrow, reviewReplanExternal, "Publish last passed head", reviewConvergenceCancel}) ||
			!strings.Contains(row.Text, "Publishing the previous head is unavailable") {
			t.Fatalf("the card must preserve its delivered button indices and explain the refusal: %v, %v", options, err)
		}
		runs, err := agentExecutions(q, sid)
		if err != nil || len(runs) != 1 {
			t.Fatalf("stale publishing lease started another writer: runs=%d err=%v", len(runs), err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	status, _ = e.callJSON(t, "POST", "/api/ops/question_answer", doc{
		"questionId": id, "answer": strings.TrimSpace(reviewConvergencePublishPrefix),
	}, e.ownerHeaders())
	if status != 409 {
		t.Fatalf("a recorded stale publishing choice remained actionable: status=%d", status)
	}
}

// Requirement: a superseded PR retirement that cannot be admitted names the failed precondition and is retried.
// Risk: P-2808 stored "could not be admitted (internal)" and the task waited with no retry.
// T-CBZ-173/174: a Narrow replan closed the open draft MR and started a fresh
// writer from main. The owner's rule is never to close an unmerged change: the
// PR stays open and the writer adopts its branch.
func TestReviewReplanNarrowKeepsThePROpen(t *testing.T) {
	for _, tc := range []struct {
		name         string
		moved, keep  bool
		pendingClose bool // an earlier release queued the Narrow retirement
		handedOut    bool // a host already received that retirement
		offline      bool // the conversation's earlier host is offline
	}{
		{name: "earlier host offline strands unpushed commits", offline: true},
		{name: "same head"},
		{name: "moved head without keepHead", moved: true},
		{name: "moved head with keepHead", moved: true, keep: true},
		{name: "kept head without an eligible workspace", keep: true},
		{name: "pending retirement withdrawn", pendingClose: true},
		{name: "handed-out retirement awaits its receipt", pendingClose: true, handedOut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testReviewReplanNarrowKeepsThePROpen(t, tc.moved, tc.keep, tc.pendingClose, tc.handedOut, tc.offline)
		})
	}
}

func testReviewReplanNarrowKeepsThePROpen(t *testing.T, moved, keep, pendingClose, handedOut, offline bool) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, writer := seedWriterTask(t, e, "Narrow and keep", "Narrowed scope.")
	const host = projectpublisher.Executor
	e.registerHost(t, host)
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now(), host_id=$2 WHERE id=$1`, writer, host)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
	// Ordinary messages queued behind the stopped writer must not hold the continuation back (P-3669).
	for i, txt := range []string{"First ordinary message.", "Second ordinary message."} {
		lifecycleSQL(t, e, `INSERT INTO queued_message(id, session_id, task_id, project_id, state, text, created_at)
			VALUES ($1, $2, $3, 'fleet', 'queued', $4, now() - interval '1 hour' + $5 * interval '1 second')`, newID(), sid, taskID, txt, i)
	}
	if offline {
		e.registerHost(t, "gone-host") // registered, never polled: not online
		lifecycleSQL(t, e, `UPDATE session SET host_id='gone-host' WHERE id=$1`, sid)
	}
	head, live := strings.Repeat("a", 40), strings.Repeat("a", 40)
	if moved {
		live = strings.Repeat("b", 40) // the writer pushed after the convergence refusal (T-CBZ-185)
	}
	rc := reviewConvergenceData{WriterSessionID: sid, PRProvider: "github", PRHost: projectpublisher.Host,
		PRRepo: projectpublisher.Repo, PRBranch: "fleet/" + sid, PRHead: head, PRNumber: 2056, PRBaseBranch: "main",
		AuthorizedActorEmail: testOwnerEmail}
	if !pendingClose {
		// The stored state of P-2808: the refusal was reduced to an error class and treated as terminal.
		rc.CloseError = "The exact PR retirement could not be admitted (internal)."
	}
	plan := reviewReplan{TaskID: taskID, AppliedAt: ptr(time.Now())}
	if keep {
		plan.Proposal = &contract.TaskReviewReplanProposal{Summary: "Keep the head", KeepHead: &head}
	}
	closeRequest := reviewReplanClosePrefix + "earlier-release"
	if pendingClose {
		rc.ClosePending, rc.CloseRequestID = true, closeRequest
		payload := doc{"payload": doc{"action": "close_pr", "requestId": closeRequest}}
		lifecycleSQL(t, e, `INSERT INTO command(id,host_id,project_id,kind,status,handed_out,payload) VALUES($1,$2,'fleet','publishing','pending',$3,$4::jsonb)`,
			newID(), host, handedOut, jsonBytes(payload))
	}
	plan.Change = rc
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if err := audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
			Provider: rc.PRProvider, Host: rc.PRHost, Repo: rc.PRRepo, Number: rc.PRNumber,
			Branch: rc.PRBranch, HeadSha: live, BaseBranch: &rc.PRBaseBranch, State: "OPEN", SourceExecutionId: &writer,
		}, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := problemRaise(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
			Text: "Review replan", Data: plan}); err != nil {
			return err
		}
		return wakeTask(q, taskID)
	}); err != nil {
		t.Fatal(err)
	}
	change := func() reviewConvergenceData {
		t.Helper()
		var r reviewReplan
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
			_, r, err = reviewReplanLoad(q, taskID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return r.Change
	}
	now := time.Now().Add(time.Second)
	runLifecycleWake(t, e, "task:"+taskID, now)
	got := change()
	var commandStatus string
	if pendingClose {
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT status::text FROM command WHERE payload->'payload'->>'requestId'=$1`,
			closeRequest).Scan(&commandStatus); err != nil {
			t.Fatal(err)
		}
	}
	if handedOut {
		if !got.ClosePending || commandStatus != "pending" {
			t.Fatalf("a retirement a host holds must keep waiting for its receipt: %s %+v", commandStatus, got)
		}
		return
	}
	if pendingClose && commandStatus != "stopped" {
		t.Fatalf("the queued Narrow retirement was not withdrawn: %s", commandStatus)
	}
	if got.ClosePending || got.CloseError != "" || got.CloseAdmissionError != "" || got.CloseRequestID != "" || !got.PRRetained {
		t.Fatalf("a Narrow replan must keep the open PR and admit no retirement: %+v", got)
	}
	if got.PRHead != live {
		t.Fatalf("the continuation is not bound to the live head %s: %+v", live, got)
	}
	var closes int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command
		WHERE kind='publishing' AND status<>'stopped' AND payload->'payload'->>'requestId' LIKE $1`, reviewReplanClosePrefix+"%").Scan(&closes); err != nil || closes != 0 {
		t.Fatalf("a Narrow replan left %d PR close commands (%v)", closes, err)
	}
	// The writer conversation that owns the branch continues it on any eligible host.
	var text, base string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(text,'') FROM message WHERE session_id=$1 ORDER BY seq DESC LIMIT 1`,
		sid).Scan(&text); err != nil {
		var note string
		_ = e.app.store.Read(e.ctx, nil, func(q *Request) error { p, _, _ := reviewReplanLoad(q, taskID); note = p.Text; return nil })
		var queued int
		_ = e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM queued_message WHERE session_id=$1`, sid).Scan(&queued)
		t.Fatalf("%v; note %q; queued %d; %+v", err, note, queued, got)
	}
	if !strings.HasPrefix(text, replanContinueNarrowed) {
		t.Fatalf("the branch's writer was not continued on the open PR: %q", text)
	}
	if offline != strings.Contains(text, "which is offline: commits it never pushed") {
		t.Fatalf("the brief misreports stranded commits (offline=%v): %q", offline, text)
	}
	if offline {
		var note string
		err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			p, _, err := reviewReplanLoad(q, taskID)
			note = p.Note
			return err
		})
		if err != nil || !strings.Contains(note, "stay stranded there") {
			t.Fatalf("the Problem does not report the stranded commits: %q %v", note, err)
		}
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		s, err := sessionByID(q, sid)
		base = s.StartBaseBranch
		return err
	}); err != nil || base != "fleet/"+sid {
		t.Fatalf("the continued turn does not carry the PR branch binding: %q %v", base, err)
	}
	var continuations int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM execution WHERE session_id=$1 AND state<>'cancelled'`,
		sid).Scan(&continuations); err != nil || continuations != 1 {
		t.Fatalf("the continuation must start exactly once: %d %v", continuations, err)
	}
	rows, err := e.ownerStore.pool.Query(e.ctx, `SELECT text FROM queued_message WHERE session_id=$1 AND state='queued' ORDER BY created_at, id`, sid)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, s)
	}
	rows.Close()
	if strings.Join(kept, "|") != "First ordinary message.|Second ordinary message." {
		t.Fatalf("ordinary messages must stay queued in order: %v", kept)
	}
	var sessions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM session WHERE task_id=$1`, taskID).Scan(&sessions); err != nil || sessions != 1 {
		t.Fatalf("a Narrow replan opened another writer conversation: %d %v", sessions, err)
	}
}

// An earlier release settled the wake on the failed admission; the audit must wake it again.
func TestReviewReplanAuditWakesLegacyRetirementError(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, writer := seedWriterTask(t, e, "Narrow and retire", "Narrowed scope.")
	const host = projectpublisher.Executor
	e.registerHost(t, host)
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now(), host_id=$2 WHERE id=$1`, writer, host)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
	head := strings.Repeat("a", 40)
	// The stored state of P-2808: the refusal was reduced to an error class and treated as terminal.
	rc := reviewConvergenceData{WriterSessionID: sid, PRProvider: "github", PRHost: projectpublisher.Host,
		PRRepo: projectpublisher.Repo, PRBranch: "fleet/" + sid, PRHead: head, PRNumber: 2056, PRBaseBranch: "main",
		AuthorizedActorEmail: testOwnerEmail, CloseError: "The exact PR retirement could not be admitted (internal)."}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if err := audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
			Provider: rc.PRProvider, Host: rc.PRHost, Repo: rc.PRRepo, Number: rc.PRNumber,
			Branch: rc.PRBranch, HeadSha: head, BaseBranch: &rc.PRBaseBranch, State: "OPEN", SourceExecutionId: &writer,
		}, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := problemRaise(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
			Text: "Review replan", Data: reviewReplan{TaskID: taskID, Change: rc, AppliedAt: ptr(time.Now())}}); err != nil {
			return err
		}
		return wakeTask(q, taskID)
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE task_wake SET disposition='review replan PR retirement blocked' WHERE id=$1`, "task:"+taskID)
	if err := auditTaskLifecycle(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM task_wake WHERE id=$1 AND disposition IS NULL`, "task:"+taskID).Scan(&open); err != nil || open != 1 {
		t.Fatalf("the audit must wake a legacy retirement error again: %d %v", open, err)
	}
}

// An adoption task quotes the owner's decision with its date. Three Fail rounds
// with code findings sent its design-first replan to the owner because the
// replanner labelled the recorded decision. Invented fixture values.
func TestReviewReplanRecordedDecisionIsNotAskedAgain(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	seedReplanStore(t, e)
	const old = "Adopt, review and land PR #7 (branch outside/invented): the list shows details only to the owner.\n\n" +
		"Owner decision 2026-01-02: details are read only by the owner.\n\n" +
		"Expected outcome:\nPR landed and installed.\n\n" +
		"Rules: this PR was written outside Fleet. Do not rewrite it from scratch.\n\n" +
		"Out list: this long section only gives history and is dropped when the task is narrowed, it is not an outcome line."
	taskID, writer, executionID := seedWriterTask(t, e, "Land PR #7: details only to the owner", old)
	now := time.Now().UTC()
	for i := range reviewConvergenceFailLimit {
		head := strings.Repeat(strconv.Itoa(i+1), 40)
		review, _ := seedReviewRound(t, e, taskID, writer, executionID, head, reviewFail,
			"An in-scope defect", now.Add(time.Duration(i-5)*time.Minute), false)
		seedReviewText(t, e, review, "head_sha: "+head+"\n## Verdict\nFail: an in-scope defect\n\n"+
			"F"+strconv.Itoa(i+1)+" [code] docs/designs/invented.md#who-reads-details: A caller outside the audience reads the details.\n")
	}
	if status, body := e.callJSON(t, "POST", "/api/ops/session_start", doc{
		"projectId": "fleet", "taskId": taskID, "role": "reviewer", "access": "read", "branch": false,
		"requestId": newID(), "callerSessionId": writer, "callerExecutionId": executionID,
	}, e.ownerHeaders()); status != 409 || !strings.Contains(string(jsonBytes(body)), reviewConvergenceRefusalMessage) {
		t.Fatalf("review admission = %d %v", status, body)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', observation='confirmed', ended_at=now() WHERE id=$1`, executionID)
	step := func() string {
		t.Helper()
		var result string
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			result, _, err = decideTaskAction(q, time.Now().UTC(), db.TaskWake{SourceID: task.ID})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got := step(); got != "" {
		t.Fatalf("start replan step = %q", got)
	}
	var plan reviewReplan
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
		_, plan, err = reviewReplanLoad(q, taskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	next := "Design first. Write the audience rule.\n\n" + strings.Replace(old, "\n\nOut list: this long section only gives history and is dropped when the task is narrowed, it is not an outcome line.", "", 1)
	propose := func(replan doc) error {
		request := &Request{app: e.app, agent: "execution:" + plan.ExecutionID}
		request.person = e.app.people.Load().person(testOwnerEmail)
		_, err := e.app.runOp(request, "task_update", jsonBytes(doc{"taskId": taskID, "expectedOutcome": next, "reviewReplan": replan}), nil)
		return err
	}
	const summary = "Put design first and keep the owner's 2026-01-02 disclosure rule."
	// The label alone names no decision the owner has not already made.
	err := propose(doc{"summary": summary, "ownerDecision": "answered-decision"})
	var refusal *HTTPError
	if !errors.As(err, &refusal) || refusal.Code != 400 || !strings.Contains(refusal.Error(), "reviewReplan.decision") {
		t.Fatalf("a label without a stated decision = %v, want 400 naming reviewReplan.decision", err)
	}
	if err := propose(doc{"summary": summary, "decision": "Confirm the rule."}); !errors.As(err, &refusal) || refusal.Code != 400 {
		t.Fatalf("a decision without a kind = %v, want 400", err)
	}
	// An explicit ownerDecision asks only when an owner line is dropped; this narrowing keeps every one.
	if err := propose(doc{"summary": summary, "ownerDecision": "expected-outcome", "decision": "Accept design first before the audience rule?"}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', ended_at=now() WHERE id=$1`, plan.ExecutionID)
	if got := step(); got != "review replan applied" {
		t.Fatalf("apply replan step = %q", got)
	}
	var applied string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT value->>'Applied' FROM audit_log WHERE target='task:'||$1 AND field='review-replan'`, taskID).Scan(&applied); err != nil || applied != "true" {
		t.Fatalf("applied flag = %q err=%v", applied, err)
	}
	var stored, actor, change string
	var questions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT t.expected_outcome,
		(SELECT count(*) FROM question WHERE task_id=t.id),
		(SELECT actor FROM audit_log WHERE target='task:'||t.id AND field='review-replan'),
		(SELECT value->>'Change' FROM audit_log WHERE target='task:'||t.id AND field='review-replan')
		FROM task t WHERE t.id=$1`, taskID).Scan(&stored, &questions, &actor, &change); err != nil ||
		stored != next || questions != 0 || actor != "fleet" || change != summary {
		t.Fatalf("stored=%q questions=%d actor=%q change=%q err=%v", stored, questions, actor, change, err)
	}
}

func TestReviewReplanOwnerQuestionStatesTheDecision(t *testing.T) {
	const decision = "Defer the indirect links that the answered scope included?"
	if err := replanOwnerDecisionStated(&contract.TaskReviewReplanProposal{OwnerDecision: ptr("answered-decision"), Decision: ptr(decision)}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "  ", "two\nlines", strings.Repeat("x", 501)} {
		if err := replanOwnerDecisionStated(&contract.TaskReviewReplanProposal{OwnerDecision: ptr("false-premise"), Decision: &bad}); err == nil {
			t.Fatalf("decision %q was accepted", bad)
		}
	}
	if err := replanOwnerDecisionStated(&contract.TaskReviewReplanProposal{Decision: ptr("")}); err == nil {
		t.Fatal("an empty decision without ownerDecision was accepted")
	}
	if err := replanOwnerDecisionStated(&contract.TaskReviewReplanProposal{OwnerDecision: ptr("other"), Decision: ptr(decision)}); err == nil {
		t.Fatal("an unknown ownerDecision kind was accepted")
	}
	prompt := reviewReplanPrompt("invented")
	for _, want := range []string{"reviewReplan.decision", "already made", "sets no ownerDecision", "adopts an existing pull request"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("replan prompt lacks %q", want)
		}
	}
}

func TestReviewReplanRefusesLongerText(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	seedReplanStore(t, e)
	const old = "Expected outcome:\nKeep the receipt."
	taskID, writer, executionID := seedWriterTask(t, e, "Narrow", old)
	seedReviewRound(t, e, taskID, writer, executionID, strings.Repeat("a", 40), reviewFail, "x", time.Now().Add(-time.Hour), false)
	if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
		task, err := q.db().TaskGet(q.ctx(), taskID)
		if err != nil {
			return err
		}
		planning := reviewReplan{TaskID: taskID, OldText: old}
		longer := old + " And more."
		req := &contract.TaskUpdateRequest{ExpectedOutcome: &longer,
			ReviewReplan: &contract.TaskReviewReplanProposal{Summary: "longer"}}
		err = reviewReplanUpdate(q, task, req, db.Problem{}, planning)
		var refusal *HTTPError
		if !errors.As(err, &refusal) || refusal.Code != 400 || !strings.Contains(refusal.Error(), "not be longer") {
			t.Fatalf("longer replan = %v, want 400", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Technical blockers of a Narrow continuation go to project duty, never to the
// owner: duty starts a fresh writer on the open PR's branch, which stays open.
func TestReviewReplanNarrowBlockersGoToDuty(t *testing.T) {
	for _, blocker := range []string{"adopted PR branch", "branch of another task", "deleted conversation"} {
		t.Run(blocker, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			seedFleetReviewProject(t, e)
			taskID, sid, writer := seedWriterTask(t, e, "Narrow and adopt", "Narrowed scope.")
			const host = projectpublisher.Executor
			e.registerHost(t, host)
			lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now(), host_id=$2 WHERE id=$1`, writer, host)
			lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
			branch := "fleet/" + sid
			switch blocker {
			case "adopted PR branch":
				branch = "feature/opened-by-hand"
			case "branch of another task":
				other := newID()
				lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,directed_by) VALUES($1,'fleet','Other','in_progress',$2)`, other, testOwnerEmail)
				lifecycleSQL(t, e, `UPDATE session SET task_id=$2 WHERE id=$1`, sid, other)
			case "deleted conversation":
				// The branch names a conversation Fleet no longer has.
				branch = "fleet/" + newID()
			}
			head := strings.Repeat("a", 40)
			rc := reviewConvergenceData{WriterSessionID: sid, PRProvider: "github", PRHost: projectpublisher.Host,
				PRRepo: projectpublisher.Repo, PRBranch: branch, PRHead: head, PRNumber: 2057, PRBaseBranch: "main",
				PRURL: "https://github.com/" + projectpublisher.Repo + "/pull/2057", AuthorizedActorEmail: testOwnerEmail}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				if err := audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
					Provider: rc.PRProvider, Host: rc.PRHost, Repo: rc.PRRepo, Number: rc.PRNumber, Url: rc.PRURL,
					Branch: rc.PRBranch, HeadSha: head, BaseBranch: &rc.PRBaseBranch, State: "OPEN", SourceExecutionId: &writer,
				}, auditExtra{ProjectID: ptr("fleet")}); err != nil {
					return err
				}
				if err := problemRaise(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
					Text: "Review replan", Data: reviewReplan{TaskID: taskID, Change: rc, AppliedAt: ptr(time.Now())}}); err != nil {
					return err
				}
				return wakeTask(q, taskID)
			}); err != nil {
				t.Fatal(err)
			}
			load := func() (db.Problem, reviewReplan) {
				t.Helper()
				var p db.Problem
				var r reviewReplan
				if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
					p, r, err = reviewReplanLoad(q, taskID)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return p, r
			}
			runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
			p, r := load()
			if p.State != "open" || p.QuestionID != nil || r.Escalated || r.EscalationReason != "" ||
				r.AdoptState != replanAdoptAvailable {
				t.Fatalf("the blocker must reach project duty, not the owner: %+v %+v", p, r)
			}
			var got contract.ProblemGetReply
			e.opInto(t, "problem_get", doc{"id": p.ID}, e.ownerHeaders(), &got)
			if got.Recovery == nil || len(got.Recovery.Actions) != 1 || got.Recovery.Actions[0].Action != adoptReplanBranch ||
				got.Recovery.Actions[0].Status != "eligible" {
				t.Fatalf("adopt_branch is not eligible: %+v", got.Recovery)
			}
			var reply contract.ProblemRecoverReply
			e.opInto(t, "problem_recover", doc{"id": p.ID, "action": adoptReplanBranch, "reason": "Continue the open PR"}, e.ownerHeaders(), &reply)
			runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(2*time.Second))
			p, r = load()
			if !r.Finished || r.Change.RestartSessionID == "" || r.Change.RestartSessionID == sid || !r.Change.PRRetained {
				t.Fatalf("no fresh writer started on the open PR's branch: %+v", r.Change)
			}
			var base, text string
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				s, err := sessionByID(q, r.Change.RestartSessionID)
				base = s.StartBaseBranch
				return err
			}); err != nil || base != branch {
				t.Fatalf("the fresh writer does not start from the PR branch: %q %v", base, err)
			}
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(text,'') FROM message WHERE session_id=$1 ORDER BY seq LIMIT 1`,
				r.Change.RestartSessionID).Scan(&text); err != nil || !strings.Contains(text, "stays open; Fleet does not close it") ||
				!strings.Contains(text, "State in the new pull request body that it supersedes "+rc.PRURL) ||
				!strings.Contains(text, "comment the new pull request's URL on "+rc.PRURL) {
				t.Fatalf("the fresh writer brief does not keep the PR: %q %v", text, err)
			}
			var closes int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command WHERE kind='publishing'
				AND payload->'payload'->>'action'='close_pr'`).Scan(&closes); err != nil || closes != 0 {
				t.Fatalf("the open PR was retired: %d %v", closes, err)
			}
		})
	}
}

// Cancel never closes an unmerged PR: the task is cancelled and the PR recorded.
func TestReviewReplanCancelKeepsThePROpen(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, writer := seedWriterTask(t, e, "Cancel and keep", "Scope.")
	lifecycleSQL(t, e, `UPDATE execution SET state='cancelled', ended_at=now() WHERE id=$1`, writer)
	head := strings.Repeat("c", 40)
	rc := reviewConvergenceData{WriterSessionID: sid, PRProvider: "github", PRHost: projectpublisher.Host,
		PRRepo: projectpublisher.Repo, PRBranch: "fleet/" + sid, PRHead: head, PRNumber: 2058, PRBaseBranch: "main"}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if err := audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
			Provider: rc.PRProvider, Host: rc.PRHost, Repo: rc.PRRepo, Number: rc.PRNumber,
			Branch: rc.PRBranch, HeadSha: head, BaseBranch: &rc.PRBaseBranch, State: "OPEN", SourceExecutionId: &writer,
		}, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := problemRaise(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
			Text: "Review replan", Data: reviewReplan{TaskID: taskID, Change: rc}}); err != nil {
			return err
		}
		p, r, err := reviewReplanLoad(q, taskID)
		if err != nil {
			return err
		}
		t, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		return reviewReplanCancel(q, t, p, &r)
	}); err != nil {
		t.Fatal(err)
	}
	var state string
	var closes int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text FROM task WHERE id=$1`, taskID).Scan(&state); err != nil || state != "cancelled" {
		t.Fatalf("task state = %q %v", state, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command WHERE kind='publishing'
		AND payload->'payload'->>'action'='close_pr'`).Scan(&closes); err != nil || closes != 0 {
		t.Fatalf("Cancel retired the unmerged PR: %d %v", closes, err)
	}
}

// A replan an earlier release finished by retiring its PR resumes when that PR is
// open again (T-CBZ-174): the task recovery Problem offers restart_replan, and the
// branch's writer continues under the approved scope without an owner question.
func TestReviewReplanRestartsWhenRetiredPRReopens(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, writer := seedWriterTask(t, e, "Reopened PR", "Narrowed scope.")
	const host = projectpublisher.Executor
	e.registerHost(t, host)
	lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', ended_at=now(), host_id=$2 WHERE id=$1`, writer, host)
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason='awaiting delivery proof' WHERE id=$1`, taskID)
	head := strings.Repeat("d", 40)
	rc := reviewConvergenceData{WriterSessionID: sid, PRProvider: "github", PRHost: projectpublisher.Host,
		PRRepo: projectpublisher.Repo, PRBranch: "fleet/" + sid, PRHead: head, PRNumber: 2059, PRBaseBranch: "main",
		PRURL: "https://github.com/" + projectpublisher.Repo + "/pull/2059", AuthorizedActorEmail: testOwnerEmail,
		CloseRequestID: reviewReplanClosePrefix + "earlier-release", ClosedAt: time.Now().UTC().Format(time.RFC3339)}
	recovery := newID()
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		// The PR the earlier release closed was reopened on the forge.
		if err := audit(q, "publishing:"+projectpublisher.Repo, "publish_draft", nil, contract.PublishingHostRecord{
			Provider: rc.PRProvider, Host: rc.PRHost, Repo: rc.PRRepo, Number: rc.PRNumber, Url: rc.PRURL,
			Branch: rc.PRBranch, HeadSha: head, BaseBranch: &rc.PRBaseBranch, State: "OPEN", SourceExecutionId: &writer,
		}, auditExtra{ProjectID: ptr("fleet")}); err != nil {
			return err
		}
		if err := problemRaise(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet",
			Text: "Review replan", Data: reviewReplan{TaskID: taskID, Change: rc, AppliedAt: ptr(time.Now()), Finished: true}}); err != nil {
			return err
		}
		return problemClose(q, reviewReplanCause(taskID))
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,state,data) VALUES($1,$2,'task-recovery','fleet','Recovery exhausted','open',$3::jsonb)`,
		recovery, taskRecoveryCause(taskID, recoveryExhaustedStall), jsonBytes(doc{"taskId": taskID}))

	var got contract.ProblemGetReply
	e.opInto(t, "problem_get", doc{"id": recovery}, e.ownerHeaders(), &got)
	if got.Recovery == nil || !slices.ContainsFunc(got.Recovery.Actions, func(a contract.ProblemRecoveryAction) bool {
		return a.Action == restartReviewReplan && a.Status == "eligible"
	}) {
		t.Fatalf("restart_replan is not offered on the task recovery Problem: %+v", got.Recovery)
	}
	var reply contract.ProblemRecoverReply
	e.opInto(t, "problem_recover", doc{"id": recovery, "action": restartReviewReplan, "reason": "The retired PR is open again"}, e.ownerHeaders(), &reply)

	var p db.Problem
	var r reviewReplan
	var task db.Task
	load := func() {
		t.Helper()
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) (err error) {
			if p, r, err = reviewReplanLoad(q, taskID); err != nil {
				return err
			}
			task, err = taskLoad(q, taskID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	load()
	if p.State != "open" || r.Finished || r.Change.ClosedAt != "" || r.Change.CloseRequestID != "" ||
		deref(task.WaitReason) != awaitingReviewReplan {
		t.Fatalf("the replan was not reopened: %s %+v %q", p.State, r.Change, deref(task.WaitReason))
	}
	var audits int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target=$1 AND field='review-replan-reopened-pr-restart'`,
		"task:"+taskID).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("the restart is not audited: %d %v", audits, err)
	}
	runLifecycleWake(t, e, "task:"+taskID, time.Now().Add(time.Second))
	load()
	if p.QuestionID != nil || r.Escalated {
		t.Fatalf("the approved scope asked the owner again: %+v", r)
	}
	var text, base string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(text,'') FROM message WHERE session_id=$1 ORDER BY seq DESC LIMIT 1`,
		sid).Scan(&text); err != nil || !strings.HasPrefix(text, replanContinueNarrowed) {
		t.Fatalf("the branch's writer was not continued: %q %v; note %q", text, err, p.Note)
	}
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		s, err := sessionByID(q, sid)
		base = s.StartBaseBranch
		return err
	}); err != nil || base != rc.PRBranch {
		t.Fatalf("the continued turn is not bound to the PR branch: %q %v", base, err)
	}
	var closes, sessions int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM command WHERE kind='publishing'
		AND payload->'payload'->>'action'='close_pr'`).Scan(&closes); err != nil || closes != 0 {
		t.Fatalf("the reopened PR was retired again: %d %v", closes, err)
	}
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM session WHERE task_id=$1`, taskID).Scan(&sessions); err != nil || sessions != 1 {
		t.Fatalf("another writer conversation was opened: %d %v", sessions, err)
	}
}

// A coordinator start gives a task parked in review replan one reconcile wake
// when no wake is queued (T-CBZ-185), and leaves a queued wake's schedule alone.
func TestStartupWakesParkedReviewReplan(t *testing.T) {
	e := openTestCoordinator(t, false)
	parked, queued, other := newID(), newID(), newID()
	for _, id := range []string{parked, queued, other} {
		lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,wait_reason,directed_by) VALUES($1,'fleet','Parked','waiting',$2,$3)`,
			id, awaitingReviewReplan, testOwnerEmail)
	}
	lifecycleSQL(t, e, `UPDATE task SET wait_reason='question' WHERE id=$1`, other)
	later := time.Now().Add(time.Hour)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id,disposition) VALUES('task:'||$1,'task',$1,$1,'fleet','review replan applied')`, parked)
	lifecycleSQL(t, e, `INSERT INTO task_wake(id,kind,source_id,task_id,project_id,next_attempt_at) VALUES('task:'||$1,'task',$1,$1,'fleet',$2)`, queued, later)
	for _, id := range []string{parked, queued, other} {
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return wakeParkedReviewReplan(q, id) }); err != nil {
			t.Fatal(err)
		}
	}
	state := func(id string) (bool, int64, time.Time) {
		t.Helper()
		var pending bool
		var revision int64
		var next time.Time
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT disposition IS NULL, revision, next_attempt_at FROM task_wake WHERE id='task:'||$1`, id).
			Scan(&pending, &revision, &next)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, 0, next
		}
		if err != nil {
			t.Fatal(err)
		}
		return pending, revision, next
	}
	if pending, _, _ := state(parked); !pending {
		t.Fatal("the parked review replan task got no reconcile wake")
	}
	if pending, revision, next := state(queued); !pending || revision != 1 || next.Before(later.Add(-time.Second)) {
		t.Fatalf("a queued wake was changed: %v %d %v", pending, revision, next)
	}
	if pending, _, _ := state(other); pending {
		t.Fatal("a task outside review replan was woken")
	}
}

// Pause keeps review replan through resume; hold applies only to queued tasks.
func TestPauseKeepsReviewReplanWait(t *testing.T) {
	e := openTestCoordinator(t, false)
	id := newID()
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,wait_reason,directed_by) VALUES($1,'fleet','Parked','waiting',$2,$3)`,
		id, awaitingReviewReplan, testOwnerEmail)
	for _, trigger := range []string{"pause", "resume"} {
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			_, err := taskTransition(q, id, trigger, "")
			return err
		}); err != nil {
			t.Fatal(trigger, err)
		}
	}
	var state, reason string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state::text, coalesce(wait_reason,'') FROM task WHERE id=$1`, id).Scan(&state, &reason); err != nil ||
		state != "waiting" || reason != awaitingReviewReplan {
		t.Fatalf("pause and resume dropped review replan: %s %q %v", state, reason, err)
	}
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		_, err := taskTransition(q, id, "hold", "")
		return err
	}); err == nil {
		t.Fatal("hold applied to a task waiting in review replan")
	}
}

// A narrowing that keeps every owner-written line names none (applied without a question);
// one that drops a line names exactly that line for the single owner question.
func TestReplanDroppedOutcomeLineIsNamed(t *testing.T) {
	old := "Expected outcome:\nCheck the route.\nKeep the receipt.\n\nAcceptance:\n- Extra test\n"
	if got := droppedReviewOutcomeLine(old, "Expected outcome:\nCheck the route.\nKeep the receipt.\n"); got != "" {
		t.Fatalf("narrowing that keeps all owner lines names %q", got)
	}
	if got := droppedReviewOutcomeLine(old, "Expected outcome:\nCheck the route.\n"); got != "Keep the receipt." {
		t.Fatalf("dropped line = %q, want %q", got, "Keep the receipt.")
	}
}

// A reformatted or removed heading with its statements kept is not a dropped requirement.
func TestReplanDroppedOutcomeLineIgnoresHeadings(t *testing.T) {
	old := "Expected outcome:\nKeep the receipt.\n\nAcceptance:\nCheck both routes.\n"
	if got := droppedReviewOutcomeLine(old, "## Expected outcome\nKeep the receipt."); got != "" {
		t.Fatalf("heading reformat names %q", got)
	}
}

func TestReplanDroppedOutcomeLineKeepsColonAndHashRequirements(t *testing.T) {
	for _, old := range []string{"- Keep the exact receipt prefix RECEIVED:\nKeep two.", "#123 must stay linked.\nKeep two."} {
		if got := droppedReviewOutcomeLine(old, "Keep two."); got == "" {
			t.Fatalf("dropped requirement in %q went unnamed", old)
		}
	}
	for _, old := range []string{"**Expected outcome**\nKeep it.", "Expected outcome\n================\nKeep it."} {
		if got := droppedReviewOutcomeLine(old, "## Expected outcome\nKeep it."); got != "" {
			t.Fatalf("heading style change names %q", got)
		}
	}
}

// Any heading restyle keeps the body; a statement turned into a heading is dropped.
func TestReplanDroppedOutcomeLineHeadingStyles(t *testing.T) {
	if got := droppedReviewOutcomeLine("## Receipt handling\nKeep the receipt.", "**Receipt handling**\nKeep the receipt."); got != "" {
		t.Fatalf("restyled heading names %q", got)
	}
	if got := droppedReviewOutcomeLine("Keep the receipt.", "Keep the receipt.\n=============="); got != "Keep the receipt." {
		t.Fatalf("statement turned heading: dropped line = %q", got)
	}
	if got := droppedReviewOutcomeLine("Keep the receipt.", "# Keep the receipt."); got != "Keep the receipt." {
		t.Fatalf("hash heading: dropped line = %q", got)
	}
}

func TestReplanDroppedOutcomeLineMarkdownEdges(t *testing.T) {
	// Tab-delimited heading removed with its body kept: no statement dropped.
	if got := droppedReviewOutcomeLine("##\tReceipt handling\nKeep the receipt.", "Keep the receipt."); got != "" {
		t.Fatalf("tab heading names %q", got)
	}
	// "#Tests" is a statement, not an amendable section marker; a bold-in-the-middle statement is not a title.
	for _, old := range []string{"#Tests\nKeep it.", "**Keep** the **receipt.**\nKeep it."} {
		if got := droppedReviewOutcomeLine(old, "Keep it."); got == "" {
			t.Fatalf("dropped statement in %q went unnamed", old)
		}
	}
}

// Requirements that resemble section labels stay owner lines; section transitions follow any title style.
func TestReplanDroppedOutcomeLineSectionLookalikes(t *testing.T) {
	for _, old := range []string{"#Scope\nKeep it.", "#Keep\nKeep it.", "Tests: retain these receipts:\nKeep it."} {
		if got := droppedReviewOutcomeLine(old, "Keep it."); got == "" {
			t.Fatalf("dropped requirement in %q went unnamed", old)
		}
	}
	// A restyled amendable section title still hides its disposable items.
	if got := droppedReviewOutcomeLine("Keep it.\n## Acceptance\n- extra", "Keep it.\n__Acceptance__\n"); got != "" {
		t.Fatalf("amendable item named %q", got)
	}
	// A bold protected title reopens the protected text after an amendable section.
	if got := droppedReviewOutcomeLine("## Acceptance\n- extra\n**Expected outcome**\nKeep the receipt.", "## Acceptance\n"); got != "Keep the receipt." {
		t.Fatalf("dropped line = %q", got)
	}
}

func TestReplanDroppedOutcomeLineSiblingAndHashColon(t *testing.T) {
	for _, old := range []string{"#Scope:\nKeep it.", "#Tests:\nKeep it."} {
		if got := droppedReviewOutcomeLine(old, "Keep it."); got == "" {
			t.Fatalf("dropped requirement in %q went unnamed", old)
		}
	}
	// A sibling heading with an unknown title ends the amendable section.
	if got := droppedReviewOutcomeLine("## Acceptance\n- Extra test\n## Receipt handling\nKeep the receipt.", "## Acceptance\n- Extra test"); got != "Keep the receipt." {
		t.Fatalf("dropped line = %q", got)
	}
	// A heading also ends a section a bare `Tests:` field opened; '#Tests:' opens none.
	for _, c := range [][2]string{
		{"Tests:\n- Extra test\n## Receipt handling\nKeep the receipt.", "Tests:\n- Extra test"},
		{"Tests:\n- Extra test\nReceipt handling\n---\nKeep the receipt.", "Tests:\n- Extra test"},
		{"#Tests:\nKeep it.\nKeep the receipt.", "#Tests:\nKeep it."},
	} {
		if got := droppedReviewOutcomeLine(c[0], c[1]); got != "Keep the receipt." {
			t.Fatalf("%q: dropped line = %q", c[0], got)
		}
	}
}

func TestLiveCheckWriteChanges(t *testing.T) {
	for _, c := range []struct {
		stored, written string
		want            bool
	}{{`{"liveCheck":true}`, "", true}, {`{}`, "", false}, {`{"liveCheck":"a"}`, "a", false}, {`{"liveCheck":true}`, "a", true}, {`{}`, "a", true}} {
		if got := liveCheckWriteChanges(db.Task{CompletionRequirements: []byte(c.stored)}, c.written); got != c.want {
			t.Fatalf("%s write %q = %v, want %v", c.stored, c.written, got, c.want)
		}
	}
}

// A dropped-line reason saved while Fleet checked the PR head is rechecked before the owner is asked: an
// owner edit in between leaves nothing dropped, so the step applies instead of asking.
func TestReviewReplanSavedDropReasonIsRechecked(t *testing.T) {
	for _, edited := range []bool{false, true} {
		e := openTestCoordinator(t, false)
		seedFleetReviewProject(t, e)
		const old = "Keep the receipt.\nShip the fix."
		taskID, sid, eid := seedWriterTask(t, e, "Saved reason", old)
		lifecycleSQL(t, e, `UPDATE execution SET state='succeeded', observation='confirmed', ended_at=now() WHERE id=$1`, eid)
		lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason=$2 WHERE id=$1`, taskID, awaitingReviewReplan)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			r := reviewReplan{TaskID: taskID, OldText: old, ExecutionID: eid, SessionID: sid, StartedAt: time.Now(),
				Change: reviewConvergenceData{WriterSessionID: sid}, ProposedText: ptr("Ship the fix."),
				Proposal:         &contract.TaskReviewReplanProposal{Summary: "Narrow to the fix"},
				EscalationReason: droppedLineReason + " Keep the receipt."}
			_, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet", Text: "Review replan", Data: r})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if edited {
			lifecycleSQL(t, e, `UPDATE task SET expected_outcome='Ship the fix.' WHERE id=$1`, taskID)
		}
		var result string
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			task, err := taskLoad(q, taskID)
			if err != nil {
				return err
			}
			result, _, err = reviewReplanStep(q, task, time.Now())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		var questions int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&questions); err != nil {
			t.Fatal(err)
		}
		if asked := questions != 0 || result == "review replan awaits owner"; asked == edited {
			t.Fatalf("edited=%t: step %q with %d owner questions", edited, result, questions)
		}
	}
}

// T-FLT-1137: every non-convergence question goes to the task's managing bot (MASTER) first, never straight to
// the owner, whether the proposal drops an owner line or the replan left no proposal.
func TestReviewReplanEscalationGoesToManagingBotFirst(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		proposal     bool
	}{
		{"dropped owner line", "The proposal drops this expected-outcome line: Keep this.", true},
		{"no proposal", "The replan ended without a task_update.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			seedFleetReviewProject(t, e)
			taskID, sid, eid := seedWriterTask(t, e, "Owner scope decision", "Keep this.\nOther.")
			lifecycleSQL(t, e, `UPDATE execution SET state='failed', ended_at=now() WHERE id=$1`, eid)
			lifecycleSQL(t, e, `INSERT INTO bot (id, project_id, director, revision) VALUES ('invented-master','fleet',$1,1)`, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO bot_revision (bot_id, revision, name, purpose, profile_id, instructions, soul, duty)
				VALUES ('invented-master',1,'invented-master','Routing','pm','','','{}'::jsonb)`)
			lifecycleSQL(t, e, `INSERT INTO bot_task (bot_id,task_id,project_id,link_kind) VALUES ('invented-master',$1,'fleet','managed')`, taskID)
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				task, err := taskLoad(q, taskID)
				if err != nil {
					return err
				}
				r := reviewReplan{TaskID: taskID, OldText: deref(task.ExpectedOutcome), ExecutionID: eid, Change: reviewConvergenceData{WriterSessionID: sid}}
				if tc.proposal {
					r.ProposedText = ptr("Other.")
					r.Proposal = &contract.TaskReviewReplanProposal{Summary: "Narrowed"}
				}
				id, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet", Text: "Review replan", Data: r})
				if err != nil {
					return err
				}
				row, err := problemFind(q, id, "")
				if err != nil {
					return err
				}
				return reviewReplanEscalate(q, task, row, &r, tc.reason)
			}); err != nil {
				t.Fatal(err)
			}
			var holder, text string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT addressed_to, text FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&holder, &text); err != nil {
				t.Fatal(err)
			}
			if holder != "bot:invented-master" || !strings.Contains(text, tc.reason) {
				t.Fatalf("question addressed to %q, text %q; want bot:invented-master naming %q", holder, text, tc.reason)
			}
		})
	}
}

func TestReviewReplanWithdrawalRestartsWithoutChangingScope(t *testing.T) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, writer := seedWriterTask(t, e, "Keep scope", "Owner requirement: preserve every item.")
	question, problem := newID(), newID()
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason='review replan' WHERE id=$1`, taskID)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,text,state) VALUES($1,'operator_decision',$2,'Decision','withdrawn')`, question, taskID)
	plan := reviewReplan{TaskID: taskID, Escalated: true, Refusal: reviewConvergenceRefusal{WriterExecutionID: writer, WriterSessionID: sid}}
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,question_id) VALUES($1,$2,'review-convergence','fleet','Review',$3,$4)`, problem, reviewReplanCause(taskID), jsonBytes(plan), question)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		wait, _, err := reviewReplanStep(q, task, time.Now().UTC())
		if err != nil {
			return err
		}
		if wait != "review replan awaits confirmed writer stop" {
			t.Fatalf("wait=%q", wait)
		}
		_, got, err := reviewReplanLoad(q, taskID)
		if err != nil {
			return err
		}
		if got.Escalated || got.RestartState != replanRestartPending || deref(task.ExpectedOutcome) != "Owner requirement: preserve every item." {
			t.Fatalf("unexpected state: %+v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// T-FLT-1142: a withdrawn decision restarts the replan once. A second withdrawal restores an owner decision for the full
// scope; it never schedules another restart.
func TestReviewReplanSecondWithdrawalDoesNotRestart(t *testing.T) {
	e := openTestCoordinator(t, false)
	taskID, sid, writer := seedWriterTask(t, e, "Keep scope", "Owner requirement: preserve every item.")
	question, problem := newID(), newID()
	lifecycleSQL(t, e, `UPDATE task SET state='waiting', wait_reason='review replan' WHERE id=$1`, taskID)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,text,state) VALUES($1,'operator_decision',$2,'Decision','withdrawn')`, question, taskID)
	plan := reviewReplan{TaskID: taskID, Escalated: true, WithdrawalRestart: true, Refusal: reviewConvergenceRefusal{WriterExecutionID: writer, WriterSessionID: sid}}
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,question_id) VALUES($1,$2,'review-convergence','fleet','Review',$3,$4)`, problem, reviewReplanCause(taskID), jsonBytes(plan), question)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		if _, _, err := reviewReplanStep(q, task, time.Now().UTC()); err != nil {
			return err
		}
		_, got, err := reviewReplanLoad(q, taskID)
		if err != nil {
			return err
		}
		if got.RestartState == replanRestartPending || !got.Escalated {
			t.Fatalf("second withdrawal restarted or left no owner decision: %+v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReviewReplanExternalOption(t *testing.T) {
	options := reviewConvergenceOptions(reviewConvergenceData{ReplanProblemID: "problem"})
	if !slices.Contains(options, reviewReplanExternal) {
		t.Fatalf("missing external handoff: %v", options)
	}
	if slices.Contains(reviewConvergenceOptions(reviewConvergenceData{}), reviewReplanExternal) {
		t.Fatal("external option leaked to ordinary convergence")
	}
}

func TestReviewReplanExternalHoldsFullOutcome(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		reviewReplanExternalHolds(t, blocked)
	}
}

// blocked: a dependency was added while the decision was open; the takeover still holds the task.
func reviewReplanExternalHolds(t *testing.T, blocked bool) {
	e := openTestCoordinator(t, false)
	seedFleetReviewProject(t, e)
	taskID, sid, eid := seedWriterTask(t, e, "Owner takes work", "The full owner requirement.")
	lifecycleSQL(t, e, `UPDATE execution SET state='failed',ended_at=now() WHERE id=$1`, eid)
	if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		task, err := taskLoad(q, taskID)
		if err != nil {
			return err
		}
		plan := reviewReplan{TaskID: taskID, OldText: deref(task.ExpectedOutcome), ExecutionID: eid, Change: reviewConvergenceData{WriterSessionID: sid}}
		id, err := problemRaiseID(q, reviewReplanSource, Problem{Cause: reviewReplanCause(taskID), ProjectID: "fleet", Text: "Review replan", Data: plan})
		if err != nil {
			return err
		}
		row, err := problemFind(q, id, "")
		if err != nil {
			return err
		}
		return reviewReplanEscalate(q, task, row, &plan, "Owner decision needed.")
	}); err != nil {
		t.Fatal(err)
	}
	var question string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM question WHERE task_id=$1 AND data ? 'reviewConvergence'`, taskID).Scan(&question); err != nil {
		t.Fatal(err)
	}
	if blocked {
		other := newID()
		lifecycleSQL(t, e, `INSERT INTO task(id,title,project_id,state) VALUES($1,'Blocker','fleet','queued')`, other)
		lifecycleSQL(t, e, "INSERT INTO task_dependency(task_id,depends_on_task_id,kind,project_id) VALUES($1,$2,'blocks','fleet')", taskID, other)
	}
	e.opInto(t, "question_answer", doc{"questionId": question, "answer": reviewReplanExternal}, e.ownerHeaders(), &contract.QuestionRow{})
	var state, scope, holder string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,expected_outcome,coalesce(held_by,'') FROM task WHERE id=$1`, taskID).Scan(&state, &scope, &holder); err != nil {
		t.Fatal(err)
	}
	if state != "paused" || scope != "The full owner requirement." || holder != testOwnerEmail {
		t.Fatalf("state=%s scope=%q holder=%q", state, scope, holder)
	}
}
