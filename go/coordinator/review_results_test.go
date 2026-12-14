package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"fleet/contract"

	"github.com/jackc/pgx/v5/pgconn"
)

// A terminal native review must deliver its exact report without an artifact tool call.
// A missing reply or failed store must be visible on both sides of the handoff.
func TestDetachedReviewResultDelivery(t *testing.T) {
	e := openTestCoordinator(t, false)
	const host = "review-host"
	hostAuth := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	var objects sync.Map
	var failWrite bool
	var storeLock sync.Mutex
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			storeLock.Lock()
			down := failWrite
			storeLock.Unlock()
			if down {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			objects.Store(r.URL.Path, string(body))
			return
		}
		body, ok := objects.Load(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(body.(string))))
		if r.Method == http.MethodGet {
			io.WriteString(w, body.(string))
		}
	}))
	t.Cleanup(store.Close)
	oldSecrets, oldLocations := storeSecretsDir, defaultLocations
	storeSecretsDir, defaultLocations = t.TempDir(), []string{host}
	t.Cleanup(func() { storeSecretsDir, defaultLocations = oldSecrets, oldLocations })
	if err := os.WriteFile(filepath.Join(storeSecretsDir, "review-result.key"), []byte(`{"accessKeyId":"invented","secretAccessKey":"invented"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO store (id,host_id,bucket,endpoint,state)
		VALUES ('review-result',$1,'fleet',$2,'reachable')`, host, store.URL)
	var task contract.TaskCreateReply
	e.opInto(t, "task_create", doc{"title": "Review result fixture", "projectId": "hello-world"}, e.ownerHeaders(), &task)
	lifecycleSQL(t, e, `INSERT INTO session (id,project_id,task_id) VALUES ('requester','hello-world',$1)`, task.Id)
	lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,session_id,project_id,task_id,host_id)
		VALUES ('requesting-run','agent_run','running','requester','hello-world',$1,$2)`, task.Id, host)

	seedReview := func(run, access string) string {
		t.Helper()
		session, command := run+"-session", run+"-start"
		lifecycleSQL(t, e, `INSERT INTO session (id,project_id,created_by_session_id,created_by_execution_id,payload)
			VALUES ($1,'hello-world','requester','requesting-run',$2)`, session,
			jsonBytes(doc{"preset": "review", "role": "reviewer", "access": access, "branch": false}))
		lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,observation,session_id,project_id,host_id,harness,started_at)
			VALUES ($1,'agent_run','running','confirmed',$2,'hello-world',$3,'codex',now())`, run, session, host)
		lifecycleSQL(t, e, `INSERT INTO command (id,execution_id,session_id,project_id,host_id,kind,status)
			VALUES ($1,$2,$3,'hello-world',$4,'start','started')`, command, run, session, host)
		return command
	}
	checkProblems := func(run string, want int) {
		t.Helper()
		var count int
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem
			WHERE state='open' AND cause=ANY($1::text[]) AND data->>'requesterSessionId'='requester'
			AND data->>'requesterExecutionId'='requesting-run' AND data->>'sessionId'=$2`,
			[]string{reviewResultCause(run), reviewRequesterCause(run)}, run+"-session").Scan(&count)
		if err != nil || count != want {
			t.Fatalf("open Problems for %s: got %d, want %d (%v)", run, count, want, err)
		}
	}
	checkProblemText := func(run, reason string) {
		t.Helper()
		for _, problem := range []struct{ cause, prefix string }{
			{reviewResultCause(run), "Detached Review has no stored result because "},
			{reviewRequesterCause(run), "Requester did not receive the detached Review result because "},
		} {
			var got string
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM problem WHERE state='open' AND cause=$1`, problem.cause).Scan(&got)
			if want := problem.prefix + reason + "."; err != nil || got != want {
				t.Errorf("Problem %s: got %q, want %q (%v)", problem.cause, got, want, err)
			}
		}
	}
	checkWake := func(run, contains string) {
		t.Helper()
		var message string
		err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM queued_message
			WHERE session_id='requester' AND request_id=$1`, "wake:"+run).Scan(&message)
		if err != nil || !strings.Contains(message, contains) {
			t.Fatalf("wake for %s: %q (%v)", run, message, err)
		}
	}
	runResult := func(run string, attempts int32) error {
		return kitOf(e.app).runOne(e.ctx, reviewResultQueue, &kitClaim{Key: run, Attempts: int(attempts), Guard: []any{attempts}})
	}

	const run = "detached-review"
	command := seedReview(run, "read")
	const report = "## Verdict\n\nPass — geprüft.\n"
	replayNativeEvent(t, e, hostAuth, host, run, "item.completed", 1,
		fmt.Sprintf(`{"item":{"type":"agent_message","phase":"final_answer"},"fleetNormalized":{"blocks":[{"kind":"text","role":"agent","markdown":%q}]}}`, report))
	replayNativeEvent(t, e, hostAuth, host, run, "item.completed", 2,
		`{"item":{"type":"agent_message","phase":"commentary"},"fleetNormalized":{"blocks":[{"kind":"text","role":"agent","markdown":"progress"}]}}`)
	replayLaunchReceipt(t, e, hostAuth, host, command, run, contract.ReceiptStatusCompleted, "")

	storeLock.Lock()
	failWrite = true
	storeLock.Unlock()
	if err := runResult(run, 0); err == nil {
		t.Fatal("store outage was treated as delivered")
	}
	checkProblems(run, 2)
	var reservedID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT artifact_id FROM review_result_work WHERE execution_id=$1`, run).Scan(&reservedID); err != nil {
		t.Fatal(err)
	}
	storeLock.Lock()
	failWrite = false
	storeLock.Unlock()
	if err := runResult(run, 1); err != nil {
		t.Fatal(err)
	}
	replayLaunchReceipt(t, e, hostAuth, host, command, run, contract.ReceiptStatusCompleted, "")
	if err := runResult(run, 0); err != nil {
		t.Fatal(err)
	}
	checkProblems(run, 0)

	req := contract.HostArtifactListRequest{HostId: host, ExecutionId: "requesting-run",
		Filter: &contract.HostArtifactListFilter{TaskId: &task.Id}}
	code, body := e.callJSON(t, "POST", contract.RouteArtifactsList.Path, req, hostAuth)
	var listed contract.HostArtifactListReply
	if err := json.Unmarshal(jsonBytes(body), &listed); code != http.StatusOK || err != nil {
		t.Fatalf("requester's task artifact listing returned %d: %v (%v)", code, body, err)
	}
	if len(listed.Artifacts) != 1 || listed.Artifacts[0].State != "stored" || listed.Artifacts[0].Name != "review-reply.md" {
		t.Fatalf("task has no single stored review result: %+v", listed.Artifacts)
	}
	id := listed.Artifacts[0].Id
	if id != reservedID {
		t.Fatalf("storage retry changed artifact ID from %s to %s", reservedID, id)
	}
	content, err := readArtifact(e.app, id)
	if err != nil || string(content) != report {
		t.Fatalf("stored review: %q (%v)", content, err)
	}
	checkWake(run, id)

	for _, tc := range []struct {
		name                string
		retainedReply       bool
		storesDuringWait    bool
		purgedDuringWait    bool
		replanBeforeTimeout bool
		replanBeforeRetry   bool
		ownerBotRetry       bool
	}{
		{name: "pending-report-with-reply", retainedReply: true},
		{name: "pending-report-without-reply"},
		{name: "report-stored-during-wait", storesDuringWait: true},
		{name: "report-purged-during-wait", retainedReply: true, purgedDuringWait: true},
		{name: "report-expired-after-replan", replanBeforeTimeout: true},
		{name: "retry-requested-after-replan", replanBeforeRetry: true},
		{name: "retry-requested-by-owner-bot", ownerBotRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := tc.name
			command := seedReview(run, "read")
			if tc.retainedReply {
				replayNativeEvent(t, e, hostAuth, host, run, "item.completed", 1,
					fmt.Sprintf(`{"item":{"type":"agent_message","phase":"final_answer"},"fleetNormalized":{"blocks":[{"kind":"text","role":"agent","markdown":%q}]}}`, report))
			}
			replayLaunchReceipt(t, e, hostAuth, host, command, run, contract.ReceiptStatusCompleted, "")
			pending := newID()
			lifecycleSQL(t, e, `INSERT INTO artifact
				(id,project_id,scope,content_hash,size,media_type,name,execution_id,required,role,state)
				VALUES ($1,'hello-world','prod',$2,12,'text/markdown','code-review-example.md',$3,false,'original','pending')`,
				pending, strings.Repeat("a", 64), run)
			if tc.retainedReply && !tc.purgedDuringWait {
				lifecycleSQL(t, e, `UPDATE review_result_work SET artifact_id=$2 WHERE execution_id=$1`, run, pending)
			}
			now := time.Now()
			kit := newWorkKit(e.app, func() time.Time { return now }, 1)
			queue := kit.queue(reviewResultQueue)
			if err := kit.passQueue(e.ctx, queue); err != nil {
				t.Fatal(err)
			}
			var delivered bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT delivered_at IS NOT NULL
				FROM review_result_work WHERE execution_id=$1`, run).Scan(&delivered); err != nil || delivered {
				t.Fatalf("pending review delivered before the cutoff: %t (%v)", delivered, err)
			}
			checkProblems(run, 0)
			if tc.storesDuringWait {
				lifecycleSQL(t, e, `UPDATE artifact SET state='stored' WHERE id=$1`, pending)
				if err := kit.passQueue(e.ctx, queue); err != nil {
					t.Fatal(err)
				}
				checkWake(run, pending)
				checkProblems(run, 0)
				return
			}
			wantState := "pending"
			if tc.purgedDuringWait {
				if err := e.ownerStore.Write(e.ctx, nil, nil, func(q *Request) error {
					if err := showDeleted(q); err != nil {
						return err
					}
					return exec(q, `UPDATE artifact SET state='deleted', deleted_at=now(), tombstoned_at=now() WHERE id=$1`, pending)
				}); err != nil {
					t.Fatal(err)
				}
				wantState = "deleted"
			}
			now = now.Add(31 * time.Minute)
			applyReplan := func() {
				id := newID()
				lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,state,text,data)
					VALUES ($1,$2,$3,'hello-world','closed','Invented applied replan',$4)`,
					id, reviewReplanCause(task.Id), reviewReplanSource,
					jsonBytes(reviewReplan{TaskID: task.Id, AppliedAt: &now, Finished: true}))
				t.Cleanup(func() { lifecycleSQL(t, e, `DELETE FROM problem WHERE id=$1`, id) })
			}
			if tc.replanBeforeTimeout {
				applyReplan()
			}
			if tc.name == "pending-report-without-reply" {
				err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
					if err := reviewResultStep(q, now, &kitClaim{Key: run}); err != nil {
						return err
					}
					_, err := e.ownerStore.pool.Exec(e.ctx, `SELECT 1 FROM task WHERE id=$1 FOR UPDATE NOWAIT`, task.Id)
					var pgErr *pgconn.PgError
					if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
						return fmt.Errorf("expiry must hold the task row against replan application, got %v", err)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			} else if err := kit.passQueue(e.ctx, queue); err != nil {
				t.Fatal(err)
			}
			var storedID *string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT artifact_id FROM review_result_work
				WHERE execution_id=$1 AND delivered_at IS NOT NULL`, run).Scan(&storedID); err != nil {
				t.Fatal(err)
			}
			var state string
			err := e.ownerStore.Read(e.ctx, nil, func(q *Request) error {
				if err := showDeleted(q); err != nil {
					return err
				}
				return q.tx.QueryRow(q.ctx(), `SELECT state FROM artifact WHERE id=$1`, pending).Scan(&state)
			})
			if err != nil || state != wantState {
				t.Fatalf("old report reservation: got %q, want %q (%v)", state, wantState, err)
			}
			if tc.retainedReply {
				if storedID == nil || *storedID == pending {
					t.Fatalf("expected a new stored review result, got %v", storedID)
				}
				content, err := readArtifact(e.app, *storedID)
				if err != nil || string(content) != report {
					t.Fatalf("stored fallback review: %q (%v)", content, err)
				}
				checkWake(run, *storedID)
				checkProblems(run, 0)
				return
			}

			if storedID != nil && *storedID != pending {
				t.Fatalf("missing reply created a result artifact: %q", *storedID)
			}
			if tc.replanBeforeTimeout {
				checkProblems(run, 0)
				var woke bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT EXISTS (
					SELECT 1 FROM queued_message WHERE session_id='requester' AND request_id=$1)`, "wake:"+run).Scan(&woke); err != nil || woke {
					t.Fatalf("superseded review woke its requester: %t (%v)", woke, err)
				}
				return
			}
			checkProblems(run, 1)
			var detail contract.ProblemGetReply
			e.opInto(t, "problem_get", doc{"cause": reviewResultCause(run)}, e.ownerHeaders(), &detail)
			if detail.Recovery == nil || len(detail.Recovery.Actions) != 1 ||
				detail.Recovery.Actions[0].Action != requestReviewAgain || detail.Recovery.Actions[0].Status != "eligible" {
				t.Fatalf("missing report recovery: %+v", detail.Recovery)
			}
			if tc.ownerBotRetry {
				// What problem_get lists as eligible to the Problem's owner bot, that bot applies.
				const bot, botRun = "review-retry-duty", "review-retry-duty-run"
				seedProblemsDutyRun(t, e, bot, botRun, "hello-world")
				lifecycleSQL(t, e, `UPDATE problem SET owner_bot_id=$2 WHERE id=$1`, detail.Problem.Id, bot)
				if !applyEligibleAsOwnerBot(t, e, detail.Problem.Id, botRun, requestReviewAgain, nil) {
					t.Fatalf("%s is not listed as eligible to the owner bot", requestReviewAgain)
				}
				checkProblems(run, 0)
				return
			}
			args := doc{"id": detail.Problem.Id, "action": requestReviewAgain, "reason": "Review still needed"}
			if tc.replanBeforeRetry {
				applyReplan()
				var refreshed contract.ProblemGetReply
				e.opInto(t, "problem_get", doc{"id": detail.Problem.Id}, e.ownerHeaders(), &refreshed)
				if refreshed.Recovery == nil || len(refreshed.Recovery.Actions) != 1 ||
					refreshed.Recovery.Actions[0].Status != "blocked" {
					t.Errorf("superseded review retry eligibility: %+v", refreshed.Recovery)
				}
				if status, body := e.callJSON(t, "POST", "/api/ops/problem_recover", args, e.ownerHeaders()); status != http.StatusConflict {
					t.Fatalf("superseded review retry returned %d: %v", status, body)
				}
				return
			}
			var retried contract.ProblemRecoverReply
			e.opInto(t, "problem_recover", args, e.ownerHeaders(), &retried)
			if retried.Problem.State != "closed" {
				t.Fatalf("missing report Problem after retry: %+v", retried.Problem)
			}
			var message string
			err = e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM queued_message
				WHERE session_id='requester' AND request_id=$1`, "review-retry:"+detail.Problem.Id).Scan(&message)
			if err != nil || !strings.Contains(message, "ordinary review admission") {
				t.Fatalf("request-again wake: %q (%v)", message, err)
			}
			if status, body := e.callJSON(t, "POST", "/api/ops/problem_recover", args, e.ownerHeaders()); status != http.StatusConflict {
				t.Fatalf("second request-again returned %d: %v", status, body)
			}
		})
	}

	const missing = "missing-review"
	command = seedReview(missing, "write")
	replayLaunchReceipt(t, e, hostAuth, host, command, missing, contract.ReceiptStatusUnknown, "")
	checkProblems(missing, 1)
	replayLaunchReceipt(t, e, hostAuth, host, command, missing, contract.ReceiptStatusFailed, "")
	if err := runResult(missing, 0); err != nil {
		t.Fatal(err)
	}
	checkProblems(missing, 2)
	checkProblemText(missing, "the review ended without a final reply")
	checkWake(missing, "no final review reply")

	for _, tc := range []struct {
		name, evidenceChange, reason string
	}{
		{"confirmed-stop", "", "the review was stopped before dispatch"},
		{"unconfirmed-stop", `observation='unconfirmed'`, "the review ended without a final reply"},
		{"missing-stop-detail", `data=data-'stopDetail'`, "the review ended without a final reply"},
		{"missing-stop-request", `data=data-'stopRequested'`, "the review ended without a final reply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, session := tc.name, tc.name+"-session"
			lifecycleSQL(t, e, `INSERT INTO session (id,project_id,created_by_session_id,created_by_execution_id,payload)
				VALUES ($1,'hello-world','requester','requesting-run','{"preset":"review","access":"read","branch":false}')`, session)
			lifecycleSQL(t, e, `INSERT INTO execution (id,kind,state,session_id,project_id)
				VALUES ($1,'agent_run','preparing',$2,'hello-world')`, run, session)
			var stop contract.ExecutionStopReply
			e.opInto(t, "execution_stop", doc{"executionId": run}, e.ownerHeaders(), &stop)
			if stop.Stop.Outcome != "proven" || stop.Stop.State != "cancelled" {
				t.Fatalf("queued review stop: %+v", stop.Stop)
			}
			if tc.evidenceChange != "" {
				lifecycleSQL(t, e, `UPDATE execution SET `+tc.evidenceChange+` WHERE id=$1`, run)
			}
			var attempts int32
			if tc.name == "confirmed-stop" {
				failure := errors.New("fixture result reporting failure")
				err := kitOf(e.app).runOne(e.ctx, reviewResultQueue, &kitClaim{Key: run, Guard: []any{attempts}, Result: failure})
				if !errors.Is(err, failure) {
					t.Fatalf("review result queue failure: %v", err)
				}
				checkProblems(run, 2)
				checkProblemText(run, tc.reason+". Fleet will retry reporting the outcome")
				attempts++
			}
			if err := runResult(run, attempts); err != nil {
				t.Fatal(err)
			}
			checkProblems(run, 2)
			checkProblemText(run, tc.reason)
			checkWake(run, "no final review reply")
		})
	}

	for _, detached := range []bool{false, true} {
		t.Run(fmt.Sprintf("late result detached=%t", detached), func(t *testing.T) {
			run := newID()
			command := seedReview(run, "read")
			if !detached {
				lifecycleSQL(t, e, `UPDATE session SET payload=jsonb_set(payload,'{branch}','true') WHERE id=$1`, run+"-session")
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				_, err := executionAbandon(q, run, "fixture host offline")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if detached {
				if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
					err := reviewResultStep(q, time.Now(), &kitClaim{Key: run})
					if !txHasLock(q.tx, "execution:"+run) {
						t.Error("delivery must hold the same fence as terminal receipt settlement")
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkWake(run, "failed")
			replayNativeEvent(t, e, hostAuth, host, run, "item.completed", 1,
				fmt.Sprintf(`{"item":{"type":"agent_message","phase":"final_answer"},"fleetNormalized":{"blocks":[{"kind":"text","role":"agent","markdown":%q}]}}`, report))
			for range 2 {
				replayLaunchReceipt(t, e, hostAuth, host, command, run, contract.ReceiptStatusCompleted, "")
				if detached {
					if err := runResult(run, 0); err != nil {
						t.Fatal(err)
					}
				}
			}
			var correction string
			err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT text FROM queued_message
				WHERE session_id='requester' AND request_id=$1`, lateStartReceiptWake+run).Scan(&correction)
			if err != nil || !strings.Contains(correction, run+": completed") {
				t.Fatalf("creator correction = %q (%v)", correction, err)
			}
			checkWake(run, "failed")
			if detached {
				var artifactID string
				if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT artifact_id FROM review_result_work
					WHERE execution_id=$1 AND status='completed' AND delivered_at IS NOT NULL`, run).Scan(&artifactID); err != nil {
					t.Fatal(err)
				}
				content, err := readArtifact(e.app, artifactID)
				if err != nil || string(content) != report || !strings.Contains(correction, artifactID) {
					t.Fatalf("corrected result = %q, artifact=%q, wake=%q (%v)", content, artifactID, correction, err)
				}
				checkProblems(run, 0)
			}
		})
	}

	t.Run("earlier wake text keeps its id and the result is delivered once", func(t *testing.T) {
		run := "conflicting-wake"
		seedReview(run, "read")
		lifecycleSQL(t, e, `UPDATE execution SET state='failed' WHERE id=$1`, run)
		lifecycleSQL(t, e, `INSERT INTO review_result_work (execution_id,status) VALUES ($1,'failed')`, run)
		lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,request_id,text,state,source)
			VALUES ('conflicting-earlier','requester','hello-world',$1,'earlier wake text','queued','wake')`, "wake:"+run)
		for range 2 {
			if err := runResult(run, 0); err != nil {
				t.Fatal(err)
			}
		}
		var delivered bool
		var wakes int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT
			(SELECT delivered_at IS NOT NULL FROM review_result_work WHERE execution_id=$1),
			(SELECT count(*) FROM queued_message WHERE session_id='requester' AND request_id=$2)`,
			run, reviewResultWake+run).Scan(&delivered, &wakes); err != nil {
			t.Fatal(err)
		}
		if !delivered || wakes != 1 {
			t.Fatalf("conflicting wake: delivered=%t result wakes=%d", delivered, wakes)
		}
	})

}

func TestReviewResultDueSkipsRestoredArtifactWaits(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,data)
		SELECT 'waiting-'||n,'agent_run','waiting','{"receiptRestoredAt":1}'::jsonb FROM generate_series(1,4) n;
		INSERT INTO execution(id,kind,state) VALUES ('ready-review','agent_run','succeeded');
		INSERT INTO review_result_work(execution_id,status,next_attempt_at)
			SELECT id,'failed',now()-interval '1 hour' FROM execution WHERE id LIKE 'waiting-%';
		INSERT INTO review_result_work(execution_id,status) VALUES ('ready-review','completed');`)
	if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
		rows, err := reviewResultDue(q, time.Now(), 4)
		if err == nil && (len(rows) != 1 || rows[0].Key != "ready-review") {
			t.Errorf("waiting reviews displaced a ready result: %v", rows)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

}
