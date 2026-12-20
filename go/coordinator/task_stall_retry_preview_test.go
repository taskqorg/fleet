package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
)

type workStallRetryProbeFailure struct{ *recordingTx }

func (tx *workStallRetryProbeFailure) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(sql, "-- name: WorkStallRetryRecorded ") {
		tx.note(sql, args)
		return nil, errors.New("invented retry receipt read failure")
	}
	return tx.recordingTx.Query(ctx, sql, args...)
}

func TestWorkStallRetryOwnerPreview(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "specq"
	bot := newID()
	e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": project, "baseRevision": 0, "settings": doc{
		"name": "Fixture Problems duty", "purpose": "fixture", "profileId": "pm", "soul": "fixture", "instructions": "fixture",
		"duty": doc{"problems": doc{"projects": []string{project}}},
	}}, e.ownerHeaders(), &doc{})
	choices := []string{"Retry task", "Diagnose and fix the cause", "Cancel task"}
	var keys []workStallKey
	var cards []string
	for range 2 {
		taskID, sessionID, runID, problemID, cardID := newID(), newID(), newID(), newID(), newID()
		lifecycleTask(t, e, taskID, sessionID, runID, "failed")
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, taskID, project, awaitingRecovery)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=now()-interval '15 minutes' WHERE id=$1`, runID, project)
		key := workStallKey{TaskID: taskID, ExecutionID: runID, Kind: "blocked", Blocker: "failed", State: "waiting", WaitReason: awaitingRecovery}
		evidence := workStallEvidence{TaskID: taskID, ExecutionID: runID, Kind: "blocked", Blocker: "failed", Key: &key}
		decision := workStallDecision{ProblemID: problemID, StallEscalation: true, Escalation: "work-stall", Key: &key,
			Actions: []string{"retry", "diagnose", "cancel"}}
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,stall_since,stall_stage,owner_bot_id)
			VALUES($1,$2,'task-recovery',$3,'Fixture blocked run',$4,now()-interval '10 minutes','owner',$5)`,
			problemID, taskRecoveryCause(taskID, "run_failed"), project, jsonBytes(evidence), bot)
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,kind,text,asked_by,addressed_to,data,options)
			VALUES($1,$2,'operator_decision','Fixture recovery','fleet',$3,$4,$5)`,
			cardID, project, testOwnerEmail, jsonBytes(decision), jsonBytes(choices))
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, problemID, cardID)
		keys, cards = append(keys, key), append(cards, cardID)
	}

	type reads struct{ receipts, progress, matches int64 }
	check := func(stage string, write, failProbe bool, blocked string, want reads) {
		t.Helper()
		request := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		run := func(q *Request) error {
			state, ok := txLockStates.Load(q.tx)
			if !ok || txWrites(q.tx) != write {
				return fmt.Errorf("unexpected Store transaction: registered=%t write=%t", ok, txWrites(q.tx))
			}
			rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
			var tx pgx.Tx = rec
			if failProbe {
				tx = &workStallRetryProbeFailure{rec}
			}
			txLockStates.Store(tx, state)
			defer txLockStates.Delete(tx)
			sub := *q
			sub.tx, sub.body = tx, jsonBytes(doc{"state": "open", "projectIds": []string{project}, "includeEligibility": true})
			if err := authorizeOp(&sub, "questions_list"); err != nil {
				return err
			}
			// An owner is authorized first, then the fixture constrains the SQL view to test RLS.
			if err := sub.db().TxSetScope(sub.ctx(), db.TxSetScopeParams{ProjectIds: project, Person: testOwnerEmail}); err != nil {
				return err
			}
			var activeRLS bool
			if err := tx.QueryRow(sub.ctx(), "SELECT row_security_active('audit_log')").Scan(&activeRLS); err != nil || !activeRLS {
				return fmt.Errorf("audit RLS inactive: %t (%v)", activeRLS, err)
			}
			result, err := operations["questions_list"].h(&sub)
			if err != nil {
				return err
			}
			rows := result.(contract.QuestionsListReply).Questions
			if len(rows) != len(cards) {
				return fmt.Errorf("expected %d cards, got %d", len(cards), len(rows))
			}
			for _, row := range rows {
				if !slices.Contains(cards, row.Id) {
					return fmt.Errorf("unexpected card %s", row.Id)
				}
				if failProbe {
					if deref(row.AnswerEligibility) != "unknown" {
						return fmt.Errorf("failed receipt probe showed eligibility %q", deref(row.AnswerEligibility))
					}
					continue
				}
				wantChoices := choices
				if row.Id == blocked {
					wantChoices = choices[1:]
				}
				var actual []string
				if err := json.Unmarshal(row.Options, &actual); err != nil || !slices.Equal(actual, wantChoices) ||
					deref(row.AnswerEligibility) != "eligible" || slices.Contains(row.BlockedAnswers, choices[0]) != (row.Id == blocked) {
					return fmt.Errorf("card %s choices=%v blocked=%v eligibility=%q (%v)", row.Id, actual, row.BlockedAnswers,
						deref(row.AnswerEligibility), err)
				}
			}
			var got reads
			for sql, stmt := range rec.by {
				switch {
				case strings.HasPrefix(sql, "-- name: WorkStallRetryRecorded "):
					got.receipts += stmt.calls
				case strings.HasPrefix(sql, "-- name: TaskRecoveryProgress "):
					got.progress += stmt.calls
				case strings.HasPrefix(sql, "-- name: WorkStallRetrySeen "):
					got.matches += stmt.calls
				}
			}
			t.Logf("%s: receipt/progress/match queries = %d/%d/%d", stage, got.receipts, got.progress, got.matches)
			if got != want {
				return fmt.Errorf("reads = %+v, want %+v", got, want)
			}
			return nil
		}
		var err error
		if write {
			err = e.appStore.Write(e.ctx, request, nil, run)
		} else {
			err = e.appStore.Read(e.ctx, request, run)
		}
		if err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
	}

	check("no receipt", false, false, "", reads{receipts: 2})
	check("probe error", false, true, "", reads{receipts: 2})
	check("write transaction", true, false, "", reads{progress: 2, matches: 2})

	first := keys[0]
	var signature string
	request := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	if err := e.appStore.Read(e.ctx, request, func(q *Request) error {
		if err := q.db().TxSetScope(q.ctx(), db.TxSetScopeParams{ProjectIds: project, Person: testOwnerEmail}); err != nil {
			return err
		}
		task, err := taskLoad(q, first.TaskID)
		if err != nil {
			return err
		}
		latest, err := q.db().TaskAcceptanceExecution(q.ctx(), db.TaskAcceptanceExecutionParams{TaskID: &first.TaskID})
		if err != nil {
			return err
		}
		signature, err = stallRetrySignature(q, task, first, latest, ownerStallRetry)
		return err
	}); err != nil || signature == "" {
		t.Fatalf("expected full owner signature outside a generic work-stall projection: %q (%v)", signature, err)
	}

	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,value)
		VALUES($1,$2,$3,'fixture',$4,$5::jsonb),($6,$2,$7,'fixture','fleet',$5::jsonb)`,
		newID(), "task:"+first.TaskID, automaticStallRetry, project, jsonBytes(signature), newID(), ownerStallRetry)
	check("other mode and hidden owner receipt", false, false, "", reads{receipts: 2})
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,holder,value)
		VALUES($1,$2,$3,'fixture','fleet',$4,$5::jsonb)`, newID(), "task:"+first.TaskID, ownerStallRetry, testOwnerEmail, jsonBytes(signature))

	status, reply := e.callJSON(t, "POST", "/api/ops/question_answer",
		doc{"questionId": cards[0], "answer": choices[0]}, e.ownerHeaders())
	if status != 409 || !strings.Contains(fmt.Sprint(reply), "The same blocker was already retried") {
		t.Fatalf("late receipt must refuse submission of the previously available Retry: %d %v", status, reply)
	}
	var answered bool
	var runs, recorded int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT answered_at IS NOT NULL,
		(SELECT count(*) FROM execution WHERE task_id=$2 OR review_task_id=$2),
		(SELECT count(*) FROM audit_log WHERE target='task:'||$2 AND field=$3)
		FROM question WHERE id=$1`, cards[0], first.TaskID, ownerStallRetry).Scan(&answered, &runs, &recorded); err != nil || answered || runs != 1 || recorded != 2 {
		t.Fatalf("refused submission changed state: answered=%t runs=%d existing receipts=%d (%v)", answered, runs, recorded, err)
	}
	check("holder-visible matching receipt", false, false, cards[0], reads{receipts: 2, progress: 1, matches: 1})
	check("write after late receipt", true, false, cards[0], reads{progress: 2, matches: 2})

	head := strings.Repeat("b", 40)
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,value)
		VALUES($1,'forge:fixture/project:'||$2::text,'code-review','fixture',$3,
			jsonb_build_object('taskId',$4::text,'headSha',$2::text))`, newID(), head, project, first.TaskID)
	check("new review progress", false, false, "", reads{receipts: 2, progress: 1, matches: 1})
}
