package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"fleet/contract"
	"fleet/coordinator/db"
	"fleet/obs"
	"github.com/jackc/pgx/v5"
)

func TestWorkStallQuestionListReadsPublicationOncePerCard(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "specq"
	bot := newID()
	e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": project, "baseRevision": 0, "settings": doc{
		"name": "Synthetic Problems duty", "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture",
		"duty": doc{"problems": doc{"projects": []string{project}}},
	}}, e.ownerHeaders(), &doc{})
	task, sessionID, run := newID(), newID(), newID()
	lifecycleTask(t, e, task, sessionID, run, "failed")
	lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, task, project, awaitingRecovery)
	lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
	lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=now()-interval '15 minutes' WHERE id=$1`, run, project)
	key := workStallKey{TaskID: task, ExecutionID: run, Kind: "blocked", Blocker: "failed", State: "waiting", WaitReason: awaitingRecovery}
	allChoices := []string{"Retry task", "Diagnose and fix the cause", "Cancel task"}
	addCard := func(recoveryKind string) string {
		card, problem := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,stall_since,stall_stage,owner_bot_id)
			VALUES($1,$2,'task-recovery',$3,'Synthetic blocked run',$4,now()-interval '10 minutes','owner',$5)`,
			problem, taskRecoveryCause(task, recoveryKind), project,
			jsonBytes(workStallEvidence{TaskID: task, ExecutionID: run, Kind: "blocked", Blocker: "failed", Key: &key}), bot)
		decision := workStallDecision{ProblemID: problem, StallEscalation: true, Escalation: "work-stall", Key: &key,
			Actions: []string{"retry", "diagnose", "cancel"}}
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,kind,text,asked_by,addressed_to,data,options)
			VALUES($1,$2,'operator_decision','Synthetic recovery','fleet',$3,$4,$5)`,
			card, project, testOwnerEmail, jsonBytes(decision), jsonBytes(allChoices))
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, problem, card)
		return card
	}

	assertList := func(write, eligibility bool, wantIDs, wantChoices []string, wantPublicationCalls int64) {
		t.Helper()
		ctx, span := obs.Start(e.ctx, "questions_list", obs.KindServer)
		q := scopedRequest(ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		check := func(q *Request) error {
			rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
			if state, ok := txLockStates.Load(q.tx); ok {
				txLockStates.Store(rec, state)
				defer txLockStates.Delete(rec)
			}
			sub := *q
			sub.tx = rec
			body := jsonBytes(doc{"state": "open", "projectIds": []string{project}, "includeEligibility": eligibility})
			result, err := e.app.runOp(&sub, "questions_list", body, nil)
			if err != nil {
				return err
			}
			rows := result.(contract.QuestionsListReply).Questions
			var ids []string
			for _, row := range rows {
				ids = append(ids, row.Id)
				if eligibility && deref(row.AnswerEligibility) != "eligible" || !eligibility && row.AnswerEligibility != nil {
					return fmt.Errorf("unexpected card eligibility %q", deref(row.AnswerEligibility))
				}
				var choices []string
				if err := json.Unmarshal(row.Options, &choices); err != nil || !slices.Equal(choices, wantChoices) {
					return fmt.Errorf("card choices = %v, want %v: %v", choices, wantChoices, err)
				}
			}
			if !slices.Equal(ids, wantIDs) {
				return fmt.Errorf("cards = %v, want %v", ids, wantIDs)
			}
			var calls int64
			for sql, entry := range rec.by {
				if strings.HasPrefix(sql, "-- name: TaskLatestPublishedPR ") {
					calls += entry.calls
				}
			}
			if calls != wantPublicationCalls {
				return fmt.Errorf("TaskLatestPublishedPR calls = %d, want %d", calls, wantPublicationCalls)
			}
			return nil
		}
		var err error
		if write {
			err = e.appStore.Write(e.ctx, q, nil, check)
		} else {
			err = e.appStore.Read(e.ctx, q, check)
		}
		span.End(err)
		if err != nil {
			t.Fatal(err)
		}
		wantPhases := []string{"fleet.questions.rows_us"}
		if eligibility {
			wantPhases = append(wantPhases, "fleet.questions.eligibility_us", "fleet.questions.publication_observation_us")
		}
		assertQuestionListTiming(t, span, wantPhases...)
		if eligibility {
			eligible, _ := strconv.ParseInt(span.Attrs["fleet.questions.eligibility_us"], 10, 64)
			observed, _ := strconv.ParseInt(span.Attrs["fleet.questions.publication_observation_us"], 10, 64)
			if observed > eligible {
				t.Fatalf("publication observation %d us exceeds surrounding eligibility %d us", observed, eligible)
			}
		}
	}

	first := addCard("run_failed")
	assertList(false, false, []string{first}, allChoices, 0)
	assertList(false, true, []string{first}, allChoices, 1)
	assertList(true, true, []string{first}, allChoices, 3)

	// Another linked decision suppresses retry on both cards. The shared task ID must not share the read cache.
	second := addCard("worker_incomplete")
	assertList(false, true, []string{first, second}, allChoices[1:], 2)

	// The same task's publication is invisible under the restricted scope, but visible after widening it.
	const head = "0000000000000000000000000000000000001111"
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,value)
		VALUES($1,'publishing:taskqorg/fleet','publish_draft','fixture','fleet',
		jsonb_build_object('sourceExecutionId',$2::text,'number','42','headSha',$3::text))`, newID(), run, head)
	q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	if err := e.appStore.Read(e.ctx, q, func(q *Request) error {
		rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
		state, ok := txLockStates.Load(q.tx)
		if !ok {
			return fmt.Errorf("test needs Store.Read transaction state")
		}
		txLockStates.Store(rec, state)
		defer txLockStates.Delete(rec)
		sub := *q
		sub.tx = rec
		sub.questionPublication = &questionPublicationRead{tx: sub.tx, person: sub.person, agent: sub.agent}
		calls := func() int64 {
			for sql, entry := range rec.by {
				if strings.HasPrefix(sql, "-- name: TaskLatestPublishedPR ") {
					return entry.calls
				}
			}
			return 0
		}
		if err := sub.db().TxSetScope(sub.ctx(), db.TxSetScopeParams{ProjectIds: project, Person: testOwnerEmail}); err != nil {
			return err
		}
		for range 2 {
			if _, err := taskLatestPublishedPRForEligibility(&sub, task); !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("restricted scope should not see the publication: %v", err)
			}
		}
		if calls() != 1 {
			return fmt.Errorf("equal restricted scope should reuse the no-row result, calls = %d", calls())
		}
		otherActor := sub
		otherActor.agent = "execution:" + newID()
		if _, err := taskLatestPublishedPRForEligibility(&otherActor, task); !errors.Is(err, pgx.ErrNoRows) || calls() != 2 {
			return fmt.Errorf("different actor must read through, calls %d: %v", calls(), err)
		}
		if err := sub.db().TxSetScope(sub.ctx(), db.TxSetScopeParams{ProjectIds: "*", Person: testOwnerEmail}); err != nil {
			return err
		}
		pr, err := taskLatestPublishedPRForEligibility(&sub, task)
		if err != nil || pr.HeadSha != head || calls() != 3 {
			return fmt.Errorf("wider scope must read the actual publication, got head %q calls %d: %v", pr.HeadSha, calls(), err)
		}
		if err := sub.db().TxSetScope(sub.ctx(), db.TxSetScopeParams{ProjectIds: project, Person: testOwnerEmail}); err != nil {
			return err
		}
		if _, err := taskLatestPublishedPRForEligibility(&sub, task); !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("restored restricted scope must not reuse the visible publication: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
