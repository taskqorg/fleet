package main

import (
	"strings"
	"testing"
)

// A completed or cancelled task keeps no open question, approval or task-recovery Problem linked to it;
// a failed task and a Problem of another source stay; the backlog pass closes the same links.
func TestTerminalTaskLinks(t *testing.T) {
	e := openTestCoordinator(t, false)
	var project *string
	lifecycleSQL(t, e, `INSERT INTO task (id,project_id,title,state) VALUES
		('tl-cancel',$1,'a','in_progress'),('tl-done',$1,'b','completed'),('tl-failed',$1,'c','failed')`, project)
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,state,text,project_id,task_id,addressed_to,options,data) VALUES
		('tl-q1','agent_question','open','q',$1,'tl-cancel',$2,'{}','{}'),
		('tl-q2','operator_decision','open','approve',$1,'tl-cancel',$2,'{}','{"approval":{"action":"x"}}'),
		('tl-q3','agent_question','open','old',$1,'tl-done',$2,'{}','{}'),
		('tl-q4','agent_question','open','keep',$1,'tl-failed',$2,'{}','{}')`, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO problem (id,cause,source,rule,project_id,text,data) VALUES
		('tl-p1','c1','task-recovery','',$1,'p','{"taskId":"tl-cancel"}'),
		('tl-p2','c2','task-recovery','',$1,'p','{"taskId":"tl-done"}'),
		('tl-p3','c3','task-recovery','',$1,'p','{"taskId":"tl-failed"}'),
		('tl-p4','c4','other','',$1,'p','{"taskId":"tl-done"}')`, project)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		_, err := taskTransition(q, "tl-cancel", "cancel", "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	state := func(table, id string) string {
		var s string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state::text FROM "+table+" WHERE id=$1", id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for id, want := range map[string]string{"tl-q1": "withdrawn", "tl-q2": "withdrawn", "tl-q3": "open", "tl-q4": "open"} {
		if got := state("question", id); got != want {
			t.Fatalf("after cancel question %s=%s, want %s", id, got, want)
		}
	}
	if got := state("problem", "tl-p1"); got != "closed" {
		t.Fatalf("cancelled task problem=%s", got)
	}
	if got := state("problem", "tl-p2"); got != "open" {
		t.Fatalf("completed-before-rule problem=%s, want open until the backlog pass", got)
	}
	if err := auditTerminalTaskLinks(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][3]string{{"question", "tl-q3", "withdrawn"}, {"question", "tl-q4", "open"},
		{"problem", "tl-p2", "closed"}, {"problem", "tl-p3", "open"}, {"problem", "tl-p4", "open"}} {
		if got := state(c[0], c[1]); got != c[2] {
			t.Fatalf("after backlog %s %s=%s, want %s", c[0], c[1], got, c[2])
		}
	}
	// Reasons name the task and its terminal state; the backlog drains more than one page; a Problem's own
	// question on another task is not touched.
	var code string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT code FROM task WHERE id='tl-cancel'`).Scan(&code); err != nil {
		t.Fatal(err)
	}
	var withdrawal string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(data->'withdrawal'->>'reason','') FROM question WHERE id='tl-q1'`).Scan(&withdrawal); err != nil ||
		!strings.Contains(withdrawal, "Task "+code+" reached cancelled") {
		t.Fatalf("withdrawal=%q err=%v", withdrawal, err)
	}
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,state,text,project_id,task_id,addressed_to,options,data)
		SELECT 'tl-many-'||n,'agent_question','open','q',$1,'tl-done',$2,'{}','{}' FROM generate_series(1,$3::int) n`, project, testOwnerEmail, taskWakeCohort+5)
	lifecycleSQL(t, e, `INSERT INTO question (id,kind,state,text,project_id,task_id,addressed_to,options,data) VALUES
		('tl-other','agent_question','open','other',$1,'tl-failed',$2,'{}','{}')`, project, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO problem (id,cause,source,rule,project_id,text,data,question_id) VALUES
		('tl-p5','c5','task-recovery','',$1,'p','{"taskId":"tl-done"}','tl-other')`, project)
	if err := auditTerminalTaskLinks(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM question WHERE id LIKE 'tl-many-%' AND state='open'`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("open after one backlog run=%d err=%v", open, err)
	}
	if got := state("problem", "tl-p5"); got != "closed" {
		t.Fatalf("p5=%s", got)
	}
	if got := state("question", "tl-other"); got != "open" {
		t.Fatalf("question of another task=%s, want open", got)
	}
	var note string
	if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT note FROM problem WHERE id='tl-p2'").Scan(&note); err != nil || note == "" {
		t.Fatalf("close note=%q err=%v", note, err)
	}
}
