package main

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/obs"

	"github.com/jackc/pgx/v5/pgconn"
)

func assertQuestionListTiming(t *testing.T, span *obs.Span, expected ...string) {
	t.Helper()
	var measured []string
	for key, val := range span.Attrs {
		if !strings.HasPrefix(key, "fleet.questions.") || key == "fleet.questions.read" ||
			key == "fleet.questions.include_eligibility" {
			continue
		}
		us, err := strconv.ParseInt(val, 10, 64)
		if !slices.Contains(expected, key) || err != nil || us < 0 {
			t.Errorf("unexpected timing attribute %q=%q", key, val)
		}
		measured = append(measured, key)
	}
	slices.Sort(expected)
	slices.Sort(measured)
	if !slices.Equal(measured, expected) {
		t.Fatalf("measured phases = %v, want %v", measured, expected)
	}
}

func TestQuestionsListTraceTimesDeliveryContextWithoutEligibility(t *testing.T) {
	e := openTestCoordinator(t, false)
	task, session, run, question := newID(), newID(), newID(), newID()
	lifecycleTask(t, e, task, session, run, "succeeded")
	lifecycleSQL(t, e, `UPDATE task SET project_id='hello-world' WHERE id=$1`, task)
	lifecycleSQL(t, e, `UPDATE execution SET project_id='hello-world' WHERE id=$1`, run)
	lifecycleSQL(t, e, `INSERT INTO question (id, kind, project_id, task_id, session_id, execution_id, text, options, data)
		VALUES ($1,'acceptance','hello-world',$2,$3,$4,'Invented timing fixture','["Accept","Rework"]','{}')`,
		question, task, session, run)
	ctx, span := obs.Start(e.ctx, "questions_list", obs.KindServer)
	q := scopedRequest(ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	out, err := e.app.runOp(q, "questions_list", jsonBytes(doc{"questionId": question, "includeEligibility": false}), nil)
	span.End(err)
	if err != nil {
		t.Fatal(err)
	}
	rows := out.(contract.QuestionsListReply).Questions
	if len(rows) != 1 || rows[0].Id != question || rows[0].Acceptance == nil || rows[0].AnswerEligibility != nil {
		t.Fatalf("unexpected question projection: %+v", rows)
	}
	assertQuestionListTiming(t, span, "fleet.questions.rows_us", "fleet.questions.delivery_context_us")
}

func TestQuestionsListTimingAccumulatesReadRetries(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, code := range []string{"40001", "40P01"} {
		t.Run(code, func(t *testing.T) {
			ctx, span := obs.Start(e.ctx, "questions_list", obs.KindServer)
			q := scopedRequest(ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
			attempts := 0
			err := readQuestionsList(ctx, e.appStore, q, func(q *Request) error {
				attempts++
				for _, key := range questionListPhaseAttrs {
					if _, reported := span.Attrs[key]; reported {
						t.Fatalf("attempt %d published %s before the operation finished", attempts, key)
					}
				}
				timing := q.questionListTiming
				if timing == nil {
					t.Fatal("read attempt has no timing")
				}
				if attempts == 1 {
					timing.record(questionListRows, 20*time.Millisecond)
					timing.record(questionListEligibility, 40*time.Millisecond)
					timing.record(questionListPublicationObservation, 30*time.Millisecond)
					timing.record(questionListGenericStallObserve, 6*time.Millisecond)
					timing.record(questionListGenericStallRetry, 12*time.Millisecond)
					timing.record(questionListGenericStallPendingBeforeLinked, 4*time.Millisecond)
					timing.startActiveLinkedExecutions()(false, nil)
					err := &pgconn.PgError{Code: code, Message: "simulated retryable read error"}
					timing.startActiveLinkedExecutions()(false, err)
					return err
				}
				timing.record(questionListRows, 2*time.Millisecond)
				timing.record(questionListEligibility, 3*time.Millisecond)
				timing.record(questionListGenericStallObserve, time.Millisecond)
				timing.record(questionListGenericStallRetry, time.Millisecond)
				timing.record(questionListGenericStallPendingBeforeLinked, 100*time.Microsecond)
				timing.record(questionListGenericStallPendingAuthority, 200*time.Microsecond)
				timing.startActiveLinkedExecutions()(true, nil)
				return nil
			})
			span.End(err)
			if err != nil || attempts != 2 {
				t.Fatalf("Store.Read completed after %d attempts: %v", attempts, err)
			}
			assertQuestionListTiming(t, span, "fleet.questions.rows_us", "fleet.questions.eligibility_us", "fleet.questions.publication_observation_us",
				questionListGenericStallObservePrefix+"_us", questionListGenericStallObservePrefix+"_count",
				questionListGenericStallRetryPrefix+"_us", questionListGenericStallRetryPrefix+"_count",
				"fleet.questions.generic_stall_pending_before_linked_us", "fleet.questions.generic_stall_pending_authority_us",
				"fleet.questions.active_linked_executions_us", "fleet.questions.active_linked_executions_count",
				"fleet.questions.active_linked_executions_hits", "fleet.questions.active_linked_executions_misses", "fleet.questions.active_linked_executions_errors")
			for key, expected := range map[string]string{
				"fleet.questions.active_linked_executions_count":         "3",
				"fleet.questions.active_linked_executions_hits":          "1",
				"fleet.questions.active_linked_executions_misses":        "1",
				"fleet.questions.active_linked_executions_errors":        "1",
				"fleet.questions.rows_us":                                "22000",
				"fleet.questions.eligibility_us":                         "43000",
				"fleet.questions.publication_observation_us":             "30000",
				questionListGenericStallObservePrefix + "_us":            "7000",
				questionListGenericStallRetryPrefix + "_us":              "13000",
				questionListGenericStallObservePrefix + "_count":         "2",
				questionListGenericStallRetryPrefix + "_count":           "2",
				"fleet.questions.generic_stall_pending_before_linked_us": "4100",
				"fleet.questions.generic_stall_pending_authority_us":     "200",
			} {
				if got := span.Attrs[key]; got != expected {
					t.Errorf("%s = %q, want %q", key, got, expected)
				}
			}
		})
	}
}
