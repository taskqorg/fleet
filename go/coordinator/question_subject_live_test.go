package main

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"fleet/contract"
)

// An open question shows only while its task is not completed, cancelled or failed and its problem is open; the
// Questions list and the nav count read the same predicate (question_subject_live).
func TestOpenQuestionsFollowTaskAndProblemState(t *testing.T) {
	e := openTestCoordinator(t, false)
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

// Task detail and the task list carry the same open questions as Questions: none on a completed task, the failure-triage
// card on a failed one.
func TestTaskOpenQuestionsFollowSubjectLiveness(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	for _, st := range []string{"completed", "failed", "in_progress"} {
		lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state) VALUES ($1,$2,'desiign',$1,$3::task_state)`, "tq-t-"+st, "T-TQ-"+st, st)
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,task_id,class,data)
			VALUES ($1,'operator_decision','open','Invented?','desiign',$2,'owner_decision','{}')`, "tq-q-"+st, "tq-t-"+st)
	}
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,task_id,class,data)
		VALUES ('tq-q-tri','operator_decision','open','Invented?','desiign','tq-t-failed','owner_decision','{"taskFailureTriage":{}}')`)
	ids := func(raw json.RawMessage) []string {
		var rows []struct{ Id string }
		if err := json.Unmarshal(raw, &rows); err != nil {
			t.Fatalf("open questions %s: %v", raw, err)
		}
		out := []string{}
		for _, r := range rows {
			out = append(out, r.Id)
		}
		return out
	}
	want := map[string]string{"tq-t-completed": "[]", "tq-t-failed": `["tq-q-tri"]`, "tq-t-in_progress": `["tq-q-in_progress"]`}
	for task, w := range want {
		var d contract.TaskDetail
		e.opInto(t, "task_get", doc{"taskId": task}, owner, &d)
		if got, _ := json.Marshal(ids(d.OpenQuestions)); string(got) != w {
			t.Errorf("task_get %s open questions %s, want %s", task, got, w)
		}
	}
	var list contract.TaskListReply
	e.opInto(t, "task_list", doc{"projectId": "desiign"}, owner, &list)
	seen := 0
	for _, it := range list.Tasks {
		if w, ok := want[it.Id]; ok {
			seen++
			if got, _ := json.Marshal(ids(it.OpenQuestions)); string(got) != w {
				t.Errorf("task_list %s open questions %s, want %s", it.Id, got, w)
			}
		}
	}
	if seen != len(want) {
		t.Fatalf("task_list returned %d of %d fixture tasks", seen, len(want))
	}
}

// The predicate gives every reader the same answer: a person who reads a question addressed to them without a grant on
// its project still does not see it once its task is completed, though the task row is hidden from them.
func TestOpenQuestionSubjectLivenessIgnoresReaderScope(t *testing.T) {
	e := openTestCoordinator(t, false)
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

// A room or /needs card queued before its task ended is dropped at send time instead of reaching Telegram.
func TestTelegramQueuedCardsDropWhenSubjectEnds(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state) VALUES ('tg-t-done','T-TG-done','desiign','Done','completed')`)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,state,text,project_id,task_id,class,data)
		VALUES ('tg-q-done','operator_decision','open','Invented?','desiign','tg-t-done','owner_decision','{}')`)
	lifecycleSQL(t, e, `UPDATE question SET class='owner_decision' WHERE id='tg-q-done'`)
	for _, id := range []string{"q:tg-q-done", "qn:tg-q-done:fixture"} {
		lifecycleSQL(t, e, `INSERT INTO telegram_outbox (id,chat_id,kind,text,state) VALUES ($1,1001,'text','Queued card','pending')`, id)
		if err := e.app.store.Write(e.ctx, nil, nil, func(q *Request) error {
			return telegramSendStep(q, time.Now().UTC(), &kitClaim{Key: id})
		}); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		var n int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM telegram_outbox WHERE id=$1`, id).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s for a completed task stayed queued: count=%d (%v)", id, n, err)
		}
	}
}

// An open Questions tab rereads when a question's subject ends without a question write: the task change carries its new
// state and a problem change touches questions_list (app/src/store.ts touchedBy).
func TestSubjectChangesReachOpenQuestionsList(t *testing.T) {
	e := openTestCoordinator(t, false)
	owner := e.ownerHeaders()
	lifecycleSQL(t, e, `INSERT INTO task(id,code,project_id,title,state) VALUES ('ch-t','T-CH-1','desiign','Live','in_progress')`)
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,project_id,text,data,state,phase,note,work,count,misses,quiet_wakes,reopened,opened_at,seen_at,phase_at)
		VALUES ('ch-p','ch:p','test','r','desiign','Invented','{}','open','new','','',1,0,0,0,now(),now(),now())`)
	var cursor contract.ChangesSinceReply
	e.opInto(t, "changes_since", doc{}, owner, &cursor)
	await := func(what string, match func(contract.Change) bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			var next contract.ChangesSinceReply
			e.opInto(t, "changes_since", doc{"cursor": cursor.Cursor}, owner, &next)
			if slices.ContainsFunc(next.Changes, match) {
				cursor = next
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: no matching change in %+v", what, next.Changes)
			}
			if len(next.Changes) > 0 {
				cursor = next
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	lifecycleSQL(t, e, `UPDATE task SET title='Renamed' WHERE id='ch-t'`)
	await("task rename", func(c contract.Change) bool { return c.Kind == "task" && c.Id == "ch-t" })
	lifecycleSQL(t, e, `UPDATE task SET state='completed' WHERE id='ch-t'`)
	await("task completed", func(c contract.Change) bool {
		return c.Kind == "task" && c.Id == "ch-t" && deref(c.TaskState) == "completed" && slices.Contains(c.Touches, "questions_list")
	})
	lifecycleSQL(t, e, `UPDATE problem SET state='closed' WHERE id='ch-p'`)
	await("problem closed", func(c contract.Change) bool {
		return c.Kind == "problem" && c.Id == "ch-p" && slices.Contains(c.Touches, "questions_list") && slices.Contains(c.Touches, "nav_counts")
	})
}
