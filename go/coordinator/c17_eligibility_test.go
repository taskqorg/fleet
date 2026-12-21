package main

import (
	"context"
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

func c17StatementCalls(rec *recordingTx, name string) int64 {
	for sql, statement := range rec.by {
		if strings.HasPrefix(sql, "-- name: "+name+" ") {
			return statement.calls
		}
	}
	return 0
}

type failingStallPublicationProbe struct{ *recordingTx }

func (tx *failingStallPublicationProbe) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(sql, "-- name: TaskStallHasPublicationPrerequisite ") {
		tx.note(sql, args)
		return nil, errors.New("invented prerequisite read failure")
	}
	return tx.recordingTx.Query(ctx, sql, args...)
}

type failingDiagnosticBotInputs struct{ *recordingTx }

func (tx *failingDiagnosticBotInputs) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.HasPrefix(sql, "-- name: BotAuthorityInputs ") {
		tx.note(sql, args)
		return nil, errors.New("invented diagnostic bot lookup failure")
	}
	return tx.recordingTx.Query(ctx, sql, args...)
}

func TestWorkStallQuestionListReadsPublicationOncePerCard(t *testing.T) {
	e := openTestCoordinator(t, false)
	const project = "specq"
	bot := newID()
	e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": project, "baseRevision": 0, "settings": doc{
		"name": "Synthetic Problems duty", "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture",
		"duty": doc{"problems": doc{"projects": []string{project}}},
	}}, e.ownerHeaders(), &doc{})
	addStall := func() (workStallKey, string) {
		task, sessionID, run := newID(), newID(), newID()
		lifecycleTask(t, e, task, sessionID, run, "failed")
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, task, project, awaitingRecovery)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=now()-interval '15 minutes' WHERE id=$1`, run, project)
		return workStallKey{TaskID: task, ExecutionID: run, Kind: "blocked", Blocker: "failed", State: "waiting", WaitReason: awaitingRecovery}, sessionID
	}
	key, sessionID := addStall()
	task, run := key.TaskID, key.ExecutionID
	allChoices := []string{"Retry task", "Diagnose and fix the cause", "Cancel task"}
	addCard := func(key workStallKey, recoveryKind, diagnosisAction string) string {
		card, problem := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,stall_since,stall_stage,owner_bot_id)
			VALUES($1,$2,'task-recovery',$3,'Synthetic blocked run',$4,now()-interval '10 minutes','owner',$5)`,
			problem, taskRecoveryCause(key.TaskID, recoveryKind), project,
			jsonBytes(workStallEvidence{TaskID: key.TaskID, ExecutionID: key.ExecutionID, Kind: "blocked", Blocker: "failed", Key: &key}), bot)
		decision := workStallDecision{ProblemID: problem, StallEscalation: true, Escalation: "work-stall", Key: &key,
			Actions: []string{"retry", diagnosisAction, "cancel"}}
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,kind,text,asked_by,addressed_to,data,options)
			VALUES($1,$2,'operator_decision','Synthetic recovery','fleet',$3,$4,$5)`,
			card, project, testOwnerEmail, jsonBytes(decision), jsonBytes(allChoices))
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, problem, card)
		return card
	}

	assertList := func(t *testing.T, write, eligibility, failProbe bool, wantIDs, wantChoices []string, wantPublicationCalls, wantProbeCalls int64, wantLinkedOutcome string) {
		t.Helper()
		ctx, span := obs.Start(e.ctx, "questions_list", obs.KindServer)
		q := scopedRequest(ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		check := func(q *Request) error {
			rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
			var recorded pgx.Tx = rec
			if failProbe {
				recorded = &failingStallPublicationProbe{rec}
			}
			if state, ok := txLockStates.Load(q.tx); ok {
				txLockStates.Store(recorded, state)
				defer txLockStates.Delete(recorded)
			}
			sub := *q
			sub.tx = recorded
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
			publications := c17StatementCalls(rec, "TaskLatestPublishedPR")
			probes := c17StatementCalls(rec, "TaskStallHasPublicationPrerequisite")
			observations := c17StatementCalls(rec, "TaskReviewChangeState")
			t.Logf("%d cards (write=%t, eligibility=%t, probe error=%t): %d publication queries, %d prerequisite probes, %d change observations",
				len(rows), write, eligibility, failProbe, publications, probes, observations)
			if publications != wantPublicationCalls || probes != wantProbeCalls || observations != 0 {
				return fmt.Errorf("publication/probe/observation count %d/%d/%d, want %d/%d/0",
					publications, probes, observations, wantPublicationCalls, wantProbeCalls)
			}
			var wantFull, wantInputs int64
			if eligibility {
				if write {
					wantFull = int64(len(rows))
				} else {
					wantInputs = int64(len(rows))
				}
			}
			var wantLinkedCalls int64
			if wantLinkedOutcome != "" {
				wantLinkedCalls = 1
			}
			if linkedCalls := c17StatementCalls(rec, "TaskHasActiveLinkedExecutions"); linkedCalls != wantLinkedCalls {
				return fmt.Errorf("active linked execution query count = %d, want %d", linkedCalls, wantLinkedCalls)
			}
			if eligibility && !write {
				// The linked-execution gate and the retry authority ask the same question of the same task: a list
				// read answers it once (T-FLT-1199).
				wantPending := wantLinkedCalls
				if wantPending == 0 && slices.Contains(wantChoices, allChoices[0]) {
					wantPending = 1
				}
				if got := c17StatementCalls(rec, "TaskPendingWork"); got != wantPending {
					return fmt.Errorf("pending work query count = %d, want %d", got, wantPending)
				}
			}
			full := c17StatementCalls(rec, "BotGet")
			inputs := c17StatementCalls(rec, "BotAuthorityInputs")
			if full != wantFull || inputs != wantInputs {
				return fmt.Errorf("diagnostic bot full/inputs count %d/%d, want %d/%d", full, inputs, wantFull, wantInputs)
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
			wantPhases = append(wantPhases, "fleet.questions.eligibility_us")
		}
		if wantPublicationCalls > 0 {
			wantPhases = append(wantPhases, "fleet.questions.publication_observation_us")
		}
		if wantLinkedOutcome != "" {
			const linked = "fleet.questions.active_linked_executions"
			wantPhases = append(wantPhases, linked+"_us", linked+"_count", linked+"_hits", linked+"_misses", linked+"_errors")
			if got := span.Attrs[linked+"_count"]; got != "1" {
				t.Fatalf("active linked execution count = %q, want 1", got)
			}
			for _, outcome := range []string{"hits", "misses", "errors"} {
				want := "0"
				if outcome == wantLinkedOutcome {
					want = "1"
				}
				if got := span.Attrs[linked+"_"+outcome]; got != want {
					t.Fatalf("active linked execution %s = %q, want %q", outcome, got, want)
				}
			}
		}
		if !write && eligibility {
			wantPhases = append(wantPhases,
				questionListGenericStallObservePrefix+"_us", questionListGenericStallObservePrefix+"_count",
				questionListGenericStallRetryPrefix+"_us", questionListGenericStallRetryPrefix+"_count")
			if wantLinkedOutcome != "" {
				wantPhases = append(wantPhases, "fleet.questions.generic_stall_pending_before_linked_us")
			}
			if slices.Contains(wantChoices, allChoices[0]) {
				wantPhases = append(wantPhases, "fleet.questions.generic_stall_pending_authority_us")
			}
			for _, key := range []string{questionListGenericStallObservePrefix + "_count", questionListGenericStallRetryPrefix + "_count"} {
				if got, want := span.Attrs[key], strconv.Itoa(len(wantIDs)); got != want {
					t.Fatalf("%s = %q, want %q", key, got, want)
				}
			}
		}
		assertQuestionListTiming(t, span, wantPhases...)
		if wantPublicationCalls > 0 {
			eligible, _ := strconv.ParseInt(span.Attrs["fleet.questions.eligibility_us"], 10, 64)
			observed, _ := strconv.ParseInt(span.Attrs["fleet.questions.publication_observation_us"], 10, 64)
			if observed > eligible {
				t.Fatalf("publication observation %d us exceeds surrounding eligibility %d us", observed, eligible)
			}
		}
	}

	first := addCard(key, "run_failed", "diagnose")
	assertList(t, false, false, false, []string{first}, allChoices, 0, 0, "")
	assertList(t, false, true, false, []string{first}, allChoices, 0, 1, "misses")
	assertList(t, false, true, true, []string{first}, allChoices, 1, 3, "misses")
	t.Run("linked active delegation blocks retry", func(t *testing.T) {
		child := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,project_id,kind,state,parent_execution_id,delegation)
			VALUES ($1,$2,'agent_run','running',$3,'{}')`, child, project, run)
		defer lifecycleSQL(t, e, `DELETE FROM execution WHERE id=$1`, child)
		assertList(t, false, true, false, []string{first}, allChoices[1:], 0, 1, "hits")
	})
	assertList(t, true, true, false, []string{first}, allChoices, 3, 0, "")

	t.Run("mixed list times two generic cards with one early pending retry", func(t *testing.T) {
		pendingKey, pendingSession := addStall()
		pendingCard := addCard(pendingKey, "run_failed", "diagnose")
		plainCard := newID()
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,kind,text,asked_by,addressed_to,options)
			VALUES($1,$2,'operator_decision','Synthetic operator choice','fleet',$3,'["Continue"]')`, plainCard, project, testOwnerEmail)
		defer lifecycleSQL(t, e, `UPDATE question SET state='answered' WHERE id IN ($1,$2)`, pendingCard, plainCard)
		lifecycleSQL(t, e, `INSERT INTO queued_message(id,session_id,project_id,task_id,state)
			VALUES($1,$2,$3,$4,'queued')`, newID(), pendingSession, project, pendingKey.TaskID)

		ctx, span := obs.Start(e.ctx, "questions_list", obs.KindServer)
		q := scopedRequest(ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		q.hubProject = project
		out, err := e.app.runOp(q, "questions_list", jsonBytes(doc{"state": "open", "includeEligibility": true}), nil)
		span.End(err)
		if err != nil {
			t.Fatal(err)
		}
		rows := out.(contract.QuestionsListReply).Questions
		expected := map[string][]string{first: allChoices, pendingCard: allChoices[1:], plainCard: {"Continue"}}
		if len(rows) != len(expected) {
			t.Fatalf("got %d cards, want %d", len(rows), len(expected))
		}
		for _, row := range rows {
			var choices []string
			if err := json.Unmarshal(row.Options, &choices); err != nil || deref(row.AnswerEligibility) != "eligible" || !slices.Equal(choices, expected[row.Id]) {
				t.Fatalf("unexpected card eligibility or options, decode error %v", err)
			}
		}
		for attr, want := range map[string]string{
			questionListGenericStallObservePrefix + "_count": "2",
			questionListGenericStallRetryPrefix + "_count":   "2",
			questionListLinkedExecutionsPrefix + "_count":    "1",
			questionListLinkedExecutionsPrefix + "_misses":   "1",
		} {
			if got := span.Attrs[attr]; got != want {
				t.Fatalf("%s = %q, want %q", attr, got, want)
			}
		}
		assertQuestionListTiming(t, span,
			"fleet.questions.rows_us", "fleet.questions.eligibility_us",
			questionListGenericStallObservePrefix+"_us", questionListGenericStallObservePrefix+"_count",
			questionListGenericStallRetryPrefix+"_us", questionListGenericStallRetryPrefix+"_count",
			"fleet.questions.generic_stall_pending_before_linked_us", "fleet.questions.generic_stall_pending_authority_us",
			questionListLinkedExecutionsPrefix+"_us", questionListLinkedExecutionsPrefix+"_count",
			questionListLinkedExecutionsPrefix+"_hits", questionListLinkedExecutionsPrefix+"_misses", questionListLinkedExecutionsPrefix+"_errors")
	})

	withoutDiagnosis := []string{allChoices[0], allChoices[2]}
	t.Run("unknown profile denies diagnosis", func(t *testing.T) {
		lifecycleSQL(t, e, `UPDATE bot_revision SET profile_id='missing-fixture-profile' WHERE bot_id=$1`, bot)
		defer lifecycleSQL(t, e, `UPDATE bot_revision SET profile_id='pm' WHERE bot_id=$1`, bot)
		assertList(t, false, true, false, []string{first}, withoutDiagnosis, 0, 1, "misses")
		assertList(t, true, true, false, []string{first}, withoutDiagnosis, 3, 0, "")
	})
	for _, tc := range []struct{ name, director string }{
		{"missing director denies diagnosis", "missing-director@trial.test"},
		{"director without project grant denies diagnosis", "outsider@trial.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lifecycleSQL(t, e, `UPDATE bot SET director=$2 WHERE id=$1`, bot, tc.director)
			defer lifecycleSQL(t, e, `UPDATE bot SET director=$2 WHERE id=$1`, bot, testOwnerEmail)
			assertList(t, false, true, false, []string{first}, withoutDiagnosis, 0, 1, "misses")
			assertList(t, true, true, false, []string{first}, withoutDiagnosis, 3, 0, "")
		})
	}
	t.Run("failed bot lookup leaves eligibility unknown", func(t *testing.T) {
		q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		if err := e.appStore.Read(e.ctx, q, func(q *Request) error {
			rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
			fault := &failingDiagnosticBotInputs{rec}
			state, _ := txLockStates.Load(q.tx)
			txLockStates.Store(fault, state)
			defer txLockStates.Delete(fault)
			sub := *q
			sub.tx = fault
			result, err := e.app.runOp(&sub, "questions_list", jsonBytes(doc{"questionId": first, "includeEligibility": true}), nil)
			if err != nil {
				return err
			}
			rows := result.(contract.QuestionsListReply).Questions
			if len(rows) != 1 || deref(rows[0].AnswerEligibility) != "unknown" ||
				c17StatementCalls(rec, "BotAuthorityInputs") != 1 || c17StatementCalls(rec, "BotGet") != 0 {
				return fmt.Errorf("expected a readable card with unknown eligibility after the bot lookup failed")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("bot inputs follow row scope", func(t *testing.T) {
		q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
		if err := e.appStore.Read(e.ctx, q, func(q *Request) error {
			if err := q.db().TxSetScope(q.ctx(), db.TxSetScopeParams{ProjectIds: "fleet", Person: testOwnerEmail}); err != nil {
				return err
			}
			if _, err := q.db().BotAuthorityInputs(q.ctx(), bot); !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("bot outside the project scope should be hidden: %v", err)
			}
			if err := q.db().TxSetScope(q.ctx(), db.TxSetScopeParams{ProjectIds: project, Person: testOwnerEmail}); err != nil {
				return err
			}
			inputs, err := q.db().BotAuthorityInputs(q.ctx(), bot)
			if err != nil || inputs.Director != testOwnerEmail || inputs.ProjectID != project || inputs.ProfileID != "pm" {
				return fmt.Errorf("expected current bot authority inputs in the project scope: %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	// Another linked real decision suppresses retry on both cards; a stall card would not (T-FLT-1213).
	// The shared task ID must not share the read cache. The decision sits outside the listed project.
	second := addCard(key, "worker_incomplete", "recheck")
	blockerProblem, blocker := newID(), newID()
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,text,options,asked_by,state,data,class)
		VALUES($1,'operator_decision',$2,'Synthetic real decision','["Approve"]','fleet','open','{"escalation":"authority"}','owner_action')`, blocker, task)
	lifecycleSQL(t, e, `INSERT INTO problem(id,source,cause,state,text,question_id,data)
		VALUES($1,'task-recovery',$2,'open','Synthetic decision',$3,$4::jsonb)`, blockerProblem, "blocker:"+blockerProblem, blocker, `{"taskId":"`+task+`"}`)
	assertList(t, false, true, false, []string{first, second}, allChoices[1:], 0, 2, "")

	// The same task's publication is invisible under the restricted scope, but visible after widening it.
	const head = "0000000000000000000000000000000000001111"
	scopeReceipt := newID()
	lifecycleSQL(t, e, `INSERT INTO audit_log(id,target,field,actor,project_id,value)
		VALUES($1,'publishing:taskqorg/fleet','publish_draft','fixture','fleet',
		jsonb_build_object('sourceExecutionId',$2::text,'number','42','headSha',$3::text))`, scopeReceipt, run, head)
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

	// A publication by itself cannot hold the card. Remove this scope fixture before testing a true miss.
	assertList(t, false, true, false, []string{first, second}, allChoices[1:], 0, 2, "")
	lifecycleSQL(t, e, `DELETE FROM audit_log WHERE id=$1`, scopeReceipt)

	// A later snapshot observes both a new authority decision and its exact publication.
	// First leave the publication absent: the authority candidate alone must preserve the lookup.
	ref := deliveryBlocker{Provider: "github", Host: "github.com", Repo: "taskqorg/fleet",
		Task: task, Session: sessionID, Execution: run, Branch: "fleet/" + sessionID, Head: head, Number: 43}
	choice := contract.DeliveryAuthorityChoice{Label: "Await fixture provider", Consequence: "Provider readback is required."}
	authority := deliveryAuthorityQuestion{ProblemID: newID(), Policy: "fixture policy", Target: ref,
		Decision: contract.DeliveryAuthorityDecision{Authority: "external_authority", Choices: []contract.DeliveryAuthorityChoice{choice}}}
	lifecycleSQL(t, e, `INSERT INTO question(id,project_id,task_id,kind,state,text,answered_by,answer,data)
		VALUES($1,$2,$3,'operator_decision','answered','Invented provider decision',$4,$5,$6)`,
		newID(), project, task, testOwnerEmail, choice.Label, jsonBytes(authority))
	assertList(t, false, true, false, []string{first, second}, allChoices[1:], 2, 2, "")

	seedStallPublication(t, e, project, ref, "https://github.com/taskqorg/fleet/pull/43")
	var current contract.QuestionsListReply
	e.opInto(t, "questions_list", doc{"questionId": first, "includeEligibility": true}, e.ownerHeaders(), &current)
	if len(current.Questions) != 1 || deref(current.Questions[0].AnswerEligibility) != "unavailable" {
		t.Fatalf("card with newly published authority prerequisite is actionable: %+v", current.Questions)
	}
	status, reply := e.callJSON(t, "POST", "/api/ops/question_answer",
		doc{"questionId": first, "answer": allChoices[1]}, e.ownerHeaders())
	if status != 409 || !strings.Contains(fmt.Sprint(reply), choice.Label) {
		t.Fatalf("stale action must be refused by the answer transaction: %d %v", status, reply)
	}
	var answered bool
	var runs int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT answered_at IS NOT NULL,
		(SELECT count(*) FROM execution WHERE task_id=$2 OR review_task_id=$2) FROM question WHERE id=$1`, first, task).
		Scan(&answered, &runs); err != nil || answered || runs != 1 {
		t.Fatalf("refused action recorded side effects: answered=%t runs=%d (%v)", answered, runs, err)
	}
}
