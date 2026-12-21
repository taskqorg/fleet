package main

import (
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// T-FLT-1202: a Fleet reader-watch task follows its problems. Its brief names the problems open now; when the last
// linked problem closes while a run is queued, the task is cancelled with a recorded reason and the run never starts.
func TestProblemTaskRetiresWithLastProblem(t *testing.T) {
	e := openTestCoordinator(t, false)
	var a, b, code string
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		var err error
		if a, err = problemRaiseID(q, "direct", Problem{Cause: "problem:test:retire-a", Text: "First failure", Severity: contract.ProblemSeverityNormal}); err != nil {
			return err
		}
		if b, err = problemRaiseID(q, "direct", Problem{Cause: "problem:test:retire-b", Text: "Second failure", Severity: contract.ProblemSeverityNormal}); err != nil {
			return err
		}
		if code, err = ensureProblemHeldTask(q, "Reader watch: no eligible action for retire-rule", "first brief"); err != nil {
			return err
		}
		for _, id := range []string{a, b} {
			if _, err := q.tx.Exec(q.ctx(), `UPDATE problem SET work=$1, project_id=$3 WHERE id=$2`, code, id, ciProject); err != nil {
				return err
			}
		}
		return refreshProblemTaskBrief(q, code)
	}); err != nil {
		t.Fatal(err)
	}
	brief := func() (outcome, state string) {
		t.Helper()
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(expected_outcome,''), state FROM task WHERE code=$1`, code).Scan(&outcome, &state); err != nil {
			t.Fatal(err)
		}
		return
	}
	var seqA, seqB int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT (SELECT seq FROM problem WHERE id=$1), (SELECT seq FROM problem WHERE id=$2)`, a, b).Scan(&seqA, &seqB); err != nil {
		t.Fatal(err)
	}
	codeA, codeB := problemCode(seqA), problemCode(seqB)
	if o, _ := brief(); !strings.Contains(o, codeA) || !strings.Contains(o, codeB) || strings.Contains(o, "first brief") {
		t.Fatalf("brief should name both open problems: %q", o)
	}
	// The task is released and a run queued; one problem closes, the other stays open.
	e.ownerStore.pool.Exec(e.ctx, `UPDATE task SET state='queued', state_before_pause=NULL, pause_reason=NULL, held_by=NULL, held_by_name=NULL WHERE code=$1`, code)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id) SELECT 'retire-run','agent_run','preparing',project_id,id FROM task WHERE code=$1`, code)
	closeAs := func(locks []string, cause string, a string) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, locks, func(q *Request) error { return problemClose(q, cause) }); err != nil {
			t.Fatal(err)
		}
	}
	retire := func(id string) {
		t.Helper()
		// The production path: the close wake fans out and retires.
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			_, _, err := fanOutProblemWake(q, time.Now(), db.TaskWake{ID: "problem:" + id + ":0:closed", Kind: "problem", SourceID: id})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	runStart := func() error {
		var err error
		if werr := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			id, _ := q.db().TaskIDByCode(q.ctx(), code)
			err = taskAllowsWork(q, id)
			return nil
		}); werr != nil {
			t.Fatal(werr)
		}
		return err
	}
	// Regular close (problem_update path: GLOBAL only), one problem stays open: the run may start, the brief names B only.
	closeAs([]string{GLOBAL}, "problem:test:retire-a", a)
	retire(a)
	if o, s := brief(); s != "queued" || strings.Contains(o, codeA) || !strings.Contains(o, codeB) {
		t.Fatalf("one problem still open: state=%s brief=%q", s, o)
	}
	if err := runStart(); err != nil {
		t.Fatalf("run with an open problem must start: %v", err)
	}
	// Last problem closes on a path without DISPATCH while the run is queued: the start fence refuses it at once,
	// then the wake cancels the task and its run.
	closeAs([]string{GLOBAL}, "problem:test:retire-b", b)
	if err := runStart(); err == nil {
		t.Fatal("a queued run must not start after the last linked problem closed")
	}
	retire(b)
	if _, s := brief(); s != "cancelled" {
		t.Fatalf("last problem closed with a run queued: task state %s, want cancelled", s)
	}
	var runState string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM execution WHERE id='retire-run'`).Scan(&runState); err != nil || runState == "preparing" {
		t.Fatalf("pending run must not survive the close: state %q, %v", runState, err)
	}
	// A recurring problem is no longer tied to the cancelled task: reader-watch treats its work as unlinked.
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if problemTaskOpen(q, code) {
			t.Error("cancelled problem task still counts as open")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var reasons int
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM audit_log WHERE field='cancel_reason' AND target LIKE 'task:%'`).Scan(&reasons); err != nil || reasons == 0 {
		t.Fatalf("cancel reason not recorded: %d %v", reasons, err)
	}
}

// The brief stays inside the 4,000 code point limit however many problems link; it names Fleet-project codes only.
func TestProblemTaskBriefFitsLimit(t *testing.T) {
	var open []db.ProblemsOpenOfWorkRow
	long := strings.Repeat("x", 3000)
	other := "other-project"
	for i := 0; i < 600; i++ {
		p := db.ProblemsOpenOfWorkRow{Seq: int64(100000 + i), Text: long, ProjectID: ptr(ciProject)}
		if i%2 == 1 {
			p.ProjectID = &other
		}
		open = append(open, p)
	}
	for _, n := range []int{1, 2, 7, 600} {
		b := problemTaskBrief(open[:n])
		if len([]rune(b)) > problemTaskBriefMax || !strings.Contains(b, "P-100000") {
			t.Fatalf("%d problems: %d code points", n, len([]rune(b)))
		}
	}
	if b := problemTaskBrief(open[1:2]); strings.Contains(b, "P-100001") {
		t.Fatalf("another project's problem must not be named: %q", b)
	}
}
