package main

import (
	"strings"
	"testing"
)

// terminalLinkFixture: an in-progress task owning an open question, an approval card and a task-recovery Problem, plus
// the links that must stay: another task's question, a Problem that is not task-recovery, a question that only
// mentions the task.
func terminalLinkFixture(t *testing.T, e *testCoordEnv) (task, other string) {
	t.Helper()
	task, other = newID(), newID()
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,directed_by) VALUES($1,$1,'in_progress',$2)", task, testOwnerEmail)
	lifecycleSQL(t, e, "INSERT INTO task(id,title,state,directed_by) VALUES($1,$1,'in_progress',$2)", other, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO question(id,kind,task_id,asked_by,text,data) VALUES
		($1||'-q','agent_question',$1,'agent','Which one?','{}'::jsonb),
		($1||'-a','agent_question',$1,'agent','Approve?','{"approval":{"action":"deploy"}}'::jsonb),
		($2||'-q','agent_question',$2,'agent','Other task?','{}'::jsonb),
		($1||'-m','agent_question',NULL,'agent','Mentions '||$1::text,'{}'::jsonb)`, task, other)
	lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,rule,text,data) VALUES
		($1||'-p','cause:'||$1,'task-recovery','','Recovery',jsonb_build_object('taskId',$1::text)),
		($1||'-g','gap:'||$1,'delivery-verification-gap','','Gap',jsonb_build_object('taskId',$1::text)),
		($2||'-p','cause:'||$2,'task-recovery','','Other recovery',jsonb_build_object('taskId',$2::text))`, task, other)
	return task, other
}

func terminalLinkStates(t *testing.T, e *testCoordEnv, ids ...string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, id := range ids {
		var s string
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce((SELECT state::text FROM question WHERE id=$1),(SELECT state FROM problem WHERE id=$1))`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		got[id] = s
	}
	return got
}

func TestTerminalTaskClosesDirectLinks(t *testing.T) {
	e := openTestCoordinator(t, false)
	for _, tc := range []struct{ name, trigger, state string }{{"cancel", "cancel", "cancelled"}, {"accepted", "accepted", "completed"}} {
		t.Run(tc.name, func(t *testing.T) {
			task, other := terminalLinkFixture(t, e)
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				_, err := taskTransition(q, task, tc.trigger, "")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			s := terminalLinkStates(t, e, task+"-q", task+"-a", task+"-p", task+"-g", task+"-m", other+"-q", other+"-p")
			if s[task+"-q"] != "withdrawn" || s[task+"-a"] != "withdrawn" || s[task+"-p"] != "closed" {
				t.Fatalf("direct links not closed: %v", s)
			}
			if s[task+"-g"] != "open" || s[task+"-m"] != "open" || s[other+"-q"] != "open" || s[other+"-p"] != "open" {
				t.Fatalf("unrelated links closed: %v", s)
			}
			var code, qr, note string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id=$1`, task).Scan(&code); err != nil {
				t.Fatal(err)
			}
			want := "Task " + code + " " + tc.state
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT q.data->'withdrawal'->>'reason',
				(SELECT note FROM problem WHERE id=$1||'-p') FROM question q WHERE q.id=$1||'-a'`, task).Scan(&qr, &note); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(qr, want) || !strings.Contains(note, want) {
				t.Fatalf("reasons %q, %q want %q", qr, note, want)
			}
		})
	}
}

func TestTerminalTaskLinksBacklog(t *testing.T) {
	e := openTestCoordinator(t, false)
	record, _ := terminalLinkFixture(t, e)
	done, _ := terminalLinkFixture(t, e)
	failed, _ := terminalLinkFixture(t, e)
	lifecycleSQL(t, e, "UPDATE task SET state='completed' WHERE id=$1", done)
	lifecycleSQL(t, e, "UPDATE task SET state='failed' WHERE id=$1", failed)
	var code string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id=$1`, record).Scan(&code); err != nil {
		t.Fatal(err)
	}
	if err := terminalTaskLinksBacklog(e.ctx, e.app, code); err != nil {
		t.Fatal(err)
	}
	s := terminalLinkStates(t, e, done+"-q", done+"-a", done+"-p", failed+"-q", failed+"-p", record+"-q")
	if s[done+"-q"] != "withdrawn" || s[done+"-a"] != "withdrawn" || s[done+"-p"] != "closed" ||
		s[failed+"-q"] != "open" || s[failed+"-p"] != "open" || s[record+"-q"] != "open" {
		t.Fatalf("backlog states: %v", s)
	}
	var before, after string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT previous::text, value::text FROM audit_log
		WHERE target='task:'||$1 AND field='terminal_links_backlog'`, record).Scan(&before, &after); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(before, `"questions": 1`) || !strings.Contains(before, `"approvals": 1`) || !strings.Contains(after, `"questions": 0`) ||
		!strings.Contains(after, `"approvals": 0`) || !strings.Contains(after, `"taskRecoveryProblems": 0`) {
		t.Fatalf("counts before %s after %s", before, after)
	}
	// A second pass records nothing more.
	if err := terminalTaskLinksBacklog(e.ctx, e.app, code); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE target='task:'||$1 AND field='terminal_links_backlog'`, record).Scan(&n); err != nil || n != 1 {
		t.Fatalf("records %d err %v", n, err)
	}
}
