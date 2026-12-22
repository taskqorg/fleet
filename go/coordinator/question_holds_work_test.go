package main

import (
	"testing"
	"time"

	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5/pgtype"
)

// T-FLT-1221: one flag, set when the question is created, with the subject's liveness, decides whether a question
// blocks recovery control, stops the owner-deadline ladder and sets the task wait reason "question".
func TestQuestionHoldsWorkFlag(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct {
		name, kind, data, taskState, problemState string
		holds, live                                bool
	}{
		{"decision", "operator_decision", `{"blocker":"product"}`, "in_progress", "open", true, true},
		{"agent question", "agent_question", `{"blocker":"product"}`, "in_progress", "open", true, true},
		{"secret", "secret", `{}`, "in_progress", "open", true, true},
		{"acceptance", "acceptance", `{}`, "in_progress", "open", true, true},
		{"product choice", "operator_decision", `{"productChoice":{}}`, "in_progress", "open", true, true},
		{"failure triage", "operator_decision", `{"taskFailureTriage":{}}`, "in_progress", "open", true, true},
		{"work-stall card", "operator_decision", `{"escalation":"work-stall","stallEscalation":true}`, "in_progress", "open", true, true},
		{"plain information question", "operator_decision", `{}`, "in_progress", "open", false, true},
		{"30-minute owner card", "operator_decision", `{"escalation":"only-you"}`, "in_progress", "open", false, true},
		{"agent only-you question", "operator_decision", `{"escalation":"only-you"}`, "in_progress", "open", true, true},
		{"watchdog rule card", "operator_decision", `{"cause":"c","rule":"r","source":"watchdog"}`, "in_progress", "open", false, true},
		{"failure triage on a failed task", "operator_decision", `{"taskFailureTriage":{}}`, "failed", "open", true, true},
		{"flagged on a completed task", "operator_decision", `{"blocker":"product"}`, "completed", "open", true, false},
		{"flagged on a cancelled task", "operator_decision", `{"blocker":"product"}`, "cancelled", "open", true, false},
		{"flagged on a closed problem", "operator_decision", `{"blocker":"product"}`, "in_progress", "closed", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, problem, question := newID(), newID(), newID()
			askedBy := "fleet"
			if tc.name == "agent only-you question" {
				askedBy = "execution:" + newID()
			}
			lifecycleSQL(t, e, `INSERT INTO task(id,title,state,directed_by) VALUES($1,$1,$2::task_state,$3)`, task, tc.taskState, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,asked_by,state,data,task_id)
				VALUES($1,$2::question_kind,'q',$5,'open',$3::jsonb,$4)`, question, tc.kind, tc.data, task, askedBy)
			lifecycleSQL(t, e, `INSERT INTO problem(id,source,cause,state,text,question_id,phase,phase_at,data)
				VALUES($1,'test',$2,$3,'p',$4,'new','2000-01-01',$5::jsonb)`, problem, "c:"+problem, tc.problemState, question, `{"taskId":"`+task+`"}`)
			defer lifecycleSQL(t, e, `UPDATE problem SET state='closed' WHERE id=$1`, problem)
			var flag, blocks, ladderStopped bool
			var wait string
			if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				var err error
				if flag, err = q.db().QuestionHoldsWorkForTest(q.ctx(), question); err != nil {
					return err
				}
				if blocks, err = q.db().ProblemQuestionBlocksRecovery(q.ctx(), question); err != nil {
					return err
				}
				if wait, err = waitReason(q, task); err != nil {
					return err
				}
				due, err := q.db().ProblemsOwnerDue(q.ctx(), db.ProblemsOwnerDueParams{
					Started: pgtype.Timestamptz{Time: time.Unix(0, 0), Valid: true},
					Before:  pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
				})
				ladderStopped = err != nil || due.ID != problem
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if flag != tc.holds {
				t.Fatalf("holds_work = %v, want %v", flag, tc.holds)
			}
			want := tc.holds && tc.live
			// Fleet's own stall escalation keeps its T-FLT-1213 exemption from recovery control only.
			wantRecovery := want && tc.name != "work-stall card"
			if blocks != wantRecovery {
				t.Errorf("blocks recovery = %v, want %v", blocks, wantRecovery)
			}
			// An open acceptance offer is the acceptance wait itself, not the "question" wait reason.
			if (wait == "question") != (want && tc.kind != "acceptance" && tc.taskState != "failed") {
				t.Errorf("wait reason %q, want question = %v", wait, want)
			}
			if tc.problemState == "open" && ladderStopped != want {
				t.Errorf("ladder stopped = %v, want %v", ladderStopped, want)
			}
		})
	}
}
