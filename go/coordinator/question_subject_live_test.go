package main

import (
	"errors"
	"slices"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// question_subject_live, the SQL predicate every open-question reader shares, on one database.
func TestQuestionSubjectLive(t *testing.T) {
	e := openTestCoordinator(t, false)
	t.Run("task and problem state", func(t *testing.T) { openQuestionsFollowTaskAndProblemState(t, e) })
	t.Run("deleted subject", func(t *testing.T) { openQuestionsHideOnDeletedSubject(t, e) })
	t.Run("reader scope", func(t *testing.T) { openQuestionSubjectLivenessIgnoresReaderScope(t, e) })
	t.Run("holds work", func(t *testing.T) { openQuestionBlocksWhenItHoldsWork(t, e) })
}

// An open question shows only while its task is not completed, cancelled or failed and its problem is open; the
// Questions list and the nav count read the same predicate (question_subject_live).
func openQuestionsFollowTaskAndProblemState(t *testing.T, e *testCoordEnv) {
	owner := e.ownerHeaders()
	for _, st := range []string{"completed", "cancelled", "failed", "in_progress"} {
		lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state) VALUES ($1,$2,'desiign',$1,$3::task_state)`, "ql-t-"+st, "T-QL-"+st, st)
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,task_id,class,data)
			VALUES ($1,'operator_decision','open','Invented?','desiign',$2,'owner_decision','{}')`, "ql-q-"+st, "ql-t-"+st)
	}
	// Cards without a task: one on a closed problem, one on an open problem, one with no link at all.
	for _, p := range []struct{ id, state string }{{"closed", "closed"}, {"open", "open"}} {
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,project_id,text,data,state,phase,note,work,count,misses,quiet_wakes,reopened,opened_at,seen_at,phase_at)
			VALUES ($1,$2,'test','r','desiign','Invented','{}',$3,'new','','',1,0,0,0,now(),now(),now())`, "ql-p-"+p.id, "ql:"+p.id, p.state)
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,class,data)
			VALUES ($1,'operator_decision','open','Invented?','desiign','owner_decision','{}')`, "ql-q-p"+p.id)
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, "ql-p-"+p.id, "ql-q-p"+p.id)
	}
	// A card with no task_id whose open problem points at a completed task is hidden too.
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,project_id,text,data,state,phase,note,work,count,misses,quiet_wakes,reopened,opened_at,seen_at,phase_at)
		VALUES ('ql-p-task','ql:task','test','r','desiign','Invented','{"taskId":"ql-t-completed"}','open','new','','',1,0,0,0,now(),now(),now())`)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,class,data)
		VALUES ('ql-q-ptask','operator_decision','open','Invented?','desiign','owner_decision','{}')`)
	lifecycleSQL(t, e, `UPDATE problem SET question_id='ql-q-ptask' WHERE id='ql-p-task'`)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,class,data)
		VALUES ('ql-q-stall','operator_decision','open','Invented?','desiign','owner_decision','{"stallKey":{"TaskID":"ql-t-failed"}}')`)
	// Failure-triage cards stay on a failed task and are hidden on a completed one.
	for _, st := range []string{"failed", "completed"} {
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,task_id,class,data)
			VALUES ($1,'operator_decision','open','Invented?','desiign',$2,'owner_decision','{"taskFailureTriage":{}}')`, "ql-q-tri-"+st, "ql-t-"+st)
	}
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,class,data)
		VALUES ('ql-q-free','operator_decision','open','Invented?','desiign','owner_decision','{}')`)

	// The classifier derives class from data; pin the rows the owner sees.
	lifecycleSQL(t, e, `UPDATE question SET class='owner_decision' WHERE id LIKE 'ql-q-%'`)
	var list contract.QuestionsListReply
	e.opInto(t, "questions_list", doc{"state": "open"}, owner, &list)
	got := map[string]bool{}
	for _, q := range list.Questions {
		got[q.Id] = true
	}
	for id, want := range map[string]bool{
		"ql-q-completed": false, "ql-q-cancelled": false, "ql-q-failed": false, "ql-q-in_progress": true,
		"ql-q-pclosed": false, "ql-q-popen": true, "ql-q-free": true, "ql-q-ptask": false, "ql-q-stall": false, "ql-q-tri-failed": true, "ql-q-tri-completed": false,
	} {
		if got[id] != want {
			t.Errorf("question %s shown=%v, want %v", id, got[id], want)
		}
	}
	var nav contract.NavCountsReply
	e.opInto(t, "nav_counts", doc{}, owner, &nav)
	if c := nav.Sections["questions"]; c.InFocus+c.Outside != int64(len(list.Questions)) {
		t.Errorf("nav count %d+%d, list holds %d", c.InFocus, c.Outside, len(list.Questions))
	}

	// The conversation entity card counts the same questions as the list: none for a terminal task's conversation.
	lifecycleSQL(t, e, `INSERT INTO session(id,task_id,directed_by) VALUES ('ql-s-done','ql-t-completed',$1)`, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,task_id,session_id,class,data)
		VALUES ('ql-q-sess','operator_decision','open','Invented?','desiign','ql-t-completed','ql-s-done','owner_decision','{}')`)
	var card contract.EntityCardReply
	e.opInto(t, "entity_card", doc{"id": "ql-s-done"}, owner, &card)
	if card.Id != "ql-s-done" {
		t.Fatalf("conversation card not found: %+v", card)
	}
	for _, f := range card.Facts {
		if f.Label == "Open questions" && f.Value != "0" {
			t.Errorf("conversation card counts %s open questions, the list holds none", f.Value)
		}
	}
}

// A deleted task or problem ends its question's subject like a terminal task or a closed problem, for every reader.
func openQuestionsHideOnDeletedSubject(t *testing.T, e *testCoordEnv) {
	owner := e.ownerHeaders()
	lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state) VALUES ('td-t','T-TD-1','desiign','Live','in_progress')`)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,task_id,class,data)
		VALUES ('td-q-task','operator_decision','open','Invented?','desiign','td-t','owner_decision','{}')`)
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,project_id,text,data,state,phase,note,work,count,misses,quiet_wakes,reopened,opened_at,seen_at,phase_at)
		VALUES ('td-p','td:p','test','r','desiign','Invented','{}','open','new','','',1,0,0,0,now(),now(),now())`)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,class,data)
		VALUES ('td-q-prob','operator_decision','open','Invented?','desiign','owner_decision','{"problemId":"td-p"}')`)
	lifecycleSQL(t, e, `UPDATE question SET class='owner_decision' WHERE id LIKE 'td-q-%'`)
	shown := func() map[string]bool {
		var list contract.QuestionsListReply
		e.opInto(t, "questions_list", doc{"state": "open"}, owner, &list)
		got := map[string]bool{}
		for _, q := range list.Questions {
			got[q.Id] = true
		}
		return got
	}
	if got := shown(); !got["td-q-task"] || !got["td-q-prob"] {
		t.Fatalf("control: questions on a live task and an open problem are hidden: %v", got)
	}
	// Deleted rows are visible only with fleet.deleted on; the questions themselves stay undeleted.
	lifecycleSQL(t, e, `DO $$ BEGIN PERFORM set_config('fleet.deleted', 'on', true);
		UPDATE task SET tombstoned_at=now() WHERE id='td-t'; UPDATE problem SET tombstoned_at=now() WHERE id='td-p';
		UPDATE question SET tombstoned_at=NULL WHERE id LIKE 'td-q-%'; END $$`)
	if got := shown(); got["td-q-task"] || got["td-q-prob"] {
		t.Errorf("questions of a deleted task or problem are still shown: %v", got)
	}
}

// The predicate gives every reader the same answer: a person who reads a question addressed to them without a grant on
// its project still does not see it once its task is completed, though the task row is hidden from them.
func openQuestionSubjectLivenessIgnoresReaderScope(t *testing.T, e *testCoordEnv) {
	member := e.ownerHeaders()
	member["X-Fleet-Person"] = "member@trial.test"
	for _, st := range []string{"completed", "in_progress"} {
		lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state) VALUES ($1,$2,'hello-world',$1,$3::task_state)`, "sc-t-"+st, "T-SC-"+st, st)
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,task_id,addressed_to,data)
			VALUES ($1,'operator_decision','open','Invented?','hello-world',$2,'member@trial.test','{"escalation":"authority"}')`, "sc-q-"+st, "sc-t-"+st)
	}
	lifecycleSQL(t, e, `UPDATE question SET class='owner_decision' WHERE id LIKE 'sc-q-%'`)
	var list contract.QuestionsListReply
	e.opInto(t, "questions_list", doc{"state": "open"}, member, &list)
	got := map[string]bool{}
	for _, q := range list.Questions {
		got[q.Id] = true
	}
	if !got["sc-q-in_progress"] {
		t.Fatalf("the member does not see the question addressed to them on a live task: %+v", list.Questions)
	}
	if got["sc-q-completed"] {
		t.Error("the member sees the question of a completed task they cannot read")
	}
}

// question.holds_work, which the database sets when the question is created, decides with the subject's liveness
// (question_blocks_work) in all three readers: recovery control, the owner-deadline ladder and the task wait reason.
func openQuestionBlocksWhenItHoldsWork(t *testing.T, e *testCoordEnv) {
	const agent, onlyYou = "execution:invented", `{"escalation":"only-you"}`
	for _, tc := range []struct {
		name, kind, askedBy, data, task, problem string
		blocks                                   bool
	}{
		{"agent question", "agent_question", agent, `{}`, "in_progress", "open", true},
		{"agent decision", "operator_decision", agent, `{}`, "in_progress", "open", true},
		{"agent only-you question", "operator_decision", agent, onlyYou, "in_progress", "open", true},
		{"secret", "secret", agent, `{}`, "in_progress", "open", true},
		{"acceptance", "acceptance", agent, `{}`, "in_progress", "open", true},
		{"product", "operator_decision", agent, `{"productChoice":{}}`, "in_progress", "open", true},
		{"design", "operator_decision", agent, `{"designOffer":{}}`, "in_progress", "open", true},
		{"review", "operator_decision", "fleet", `{"reviewConvergence":{},"idle":false}`, "in_progress", "open", true},
		{"triage", "operator_decision", "fleet", `{"taskFailureTriage":{}}`, "in_progress", "open", true},
		{"work-stall Retry/Cancel", "operator_decision", "fleet", `{"escalation":"work-stall","stallEscalation":true}`, "in_progress", "open", true},
		{"30-minute card", "operator_decision", "fleet", onlyYou, "in_progress", "open", false},
		{"stall card without actions", "operator_decision", "fleet", `{"escalation":"only-you","stallEscalation":true}`, "in_progress", "open", false},
		{"watchdog rule card", "operator_decision", "fleet", `{"cause":"c","rule":"r","source":"watchdog"}`, "in_progress", "open", false},
		{"completed task", "agent_question", agent, `{}`, "completed", "open", false},
		{"cancelled task", "agent_question", agent, `{}`, "cancelled", "open", false},
		{"triage on a failed task", "operator_decision", "fleet", `{"taskFailureTriage":{}}`, "failed", "open", false},
		{"closed problem", "agent_question", agent, `{}`, "in_progress", "closed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, problem, question := newID(), newID(), newID()
			lifecycleSQL(t, e, `INSERT INTO task(id,title,state,directed_by) VALUES($1,$1,$2::task_state,$3)`, task, tc.task, testOwnerEmail)
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,text,asked_by,state,data,task_id)
				VALUES($1,$2::question_kind,'Invented?',$3,'open',$4::jsonb,$5)`, question, tc.kind, tc.askedBy, tc.data, task)
			lifecycleSQL(t, e, `INSERT INTO problem(id,source,cause,state,text,question_id,phase,phase_at,data)
				VALUES($1,'test',$1,$2,'Invented',$3,'new','2000-01-01',jsonb_build_object('taskId',$4::text))`, problem, tc.problem, question, task)
			defer lifecycleSQL(t, e, `UPDATE problem SET state='closed' WHERE id=$1`, problem)
			check := func(want bool) {
				t.Helper()
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					recovery, err := q.db().ProblemQuestionBlocksRecovery(q.ctx(), question)
					if err != nil {
						return err
					}
					wait, err := waitReason(q, task)
					if err != nil {
						return err
					}
					due, err := q.db().ProblemsOwnerDue(q.ctx(), db.ProblemsOwnerDueParams{
						Started: pgtype.Timestamptz{Time: time.Unix(0, 0), Valid: true},
						Before:  pgtype.Timestamptz{Time: time.Now(), Valid: true},
					})
					if err != nil && !errors.Is(err, pgx.ErrNoRows) {
						return err
					}
					if recovery != want {
						t.Errorf("blocks recovery = %v, want %v", recovery, want)
					}
					// An open acceptance offer is the acceptance wait itself.
					if got := wait == "question"; got != (want && tc.kind != "acceptance") {
						t.Errorf("wait reason %q, blocks = %v", wait, want)
					}
					// A question that makes the task wait is a question stall once overdue, so someone is asked to answer it.
					stalls, err := q.db().TaskStallSignals(q.ctx(), db.TaskStallSignalsParams{NowAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}, QuestionSecs: 60})
					if err != nil {
						return err
					}
					stalled := slices.ContainsFunc(stalls, func(s db.TaskStallSignalsRow) bool { return s.QuestionID == question })
					if wait == "question" && tc.name != "work-stall Retry/Cancel" && !stalled {
						t.Error("the task waits on the question and no stall reports it")
					}
					if got := due.ID != problem; tc.problem == "open" && got != want {
						t.Errorf("ladder stopped = %v, want %v", got, want)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			check(tc.blocks)
			if tc.name != "30-minute card" {
				return
			}
			// A refresh keeps the card informational; an agent's decision that reuses the open card holds work.
			for _, by := range []*string{nil, ptr(agent)} {
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
					return q.db().QuestionUpdateInPlace(q.ctx(), db.QuestionUpdateInPlaceParams{
						ID: question, Text: "Invented, asked again?", Data: []byte(onlyYou), AskedBy: by,
					})
				}); err != nil {
					t.Fatal(err)
				}
				check(by != nil)
			}
		})
	}
}
