package main

import (
	"encoding/json"
	"slices"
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
		open, err := problemTaskOpen(q, code)
		if err != nil {
			return err
		}
		if open {
			t.Error("cancelled problem task still counts as open")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertProblemTaskCancelReason(t, e, code, "linked problem "+codeB+" closed and no open problem is linked")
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

// assertProblemTaskCancelReason: exactly this task's cancel_reason audit row carries the reason text.
func assertProblemTaskCancelReason(t *testing.T, e *testCoordEnv, code, reason string) {
	t.Helper()
	var got []string
	rows, err := e.ownerStore.pool.Query(e.ctx, `SELECT a.value #>> '{}' FROM audit_log a JOIN task t ON a.target = 'task:' || t.id
		WHERE a.field = 'cancel_reason' AND t.code = $1 ORDER BY a.seq`, code)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		got = append(got, v)
	}
	if err := rows.Err(); err != nil || len(got) != 1 || got[0] != reason {
		t.Fatalf("task %s cancel_reason: %q (%v), want exactly %q", code, got, err, reason)
	}
}

// problemTaskFixture raises one problem and links it to the held task titled title, as reader-watch and the digest
// rule do; the task stays paused and held, its usual state.
func problemTaskFixture(t *testing.T, e *testCoordEnv, title, cause string) (code, problemID, problemCodeText string) {
	t.Helper()
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		var err error
		if problemID, err = problemRaiseID(q, "direct", Problem{Cause: cause, Text: "Invented failure", Severity: contract.ProblemSeverityNormal}); err != nil {
			return err
		}
		if code, err = ensureProblemHeldTask(q, title, "first brief"); err != nil {
			return err
		}
		_, err = q.tx.Exec(q.ctx(), `UPDATE problem SET work=$1, project_id=$3 WHERE id=$2`, code, problemID, ciProject)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var seq int64
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT seq FROM problem WHERE id=$1`, problemID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	return code, problemID, problemCode(seq)
}

func problemTaskState(t *testing.T, e *testCoordEnv, code string) (state, outcome string) {
	t.Helper()
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state, coalesce(expected_outcome,'') FROM task WHERE code=$1`, code).Scan(&state, &outcome); err != nil {
		t.Fatal(err)
	}
	return
}

func closeProblemAndWake(t *testing.T, e *testCoordEnv, cause, id string) {
	t.Helper()
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return problemClose(q, cause) }); err != nil {
		t.Fatal(err)
	}
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		_, _, err := fanOutProblemWake(q, time.Now(), db.TaskWake{ID: "problem:" + id + ":0:closed", Kind: "problem", SourceID: id})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Review item 3: the usual state of a reader-watch task is paused and held. Its last problem closing retires it with
// the reason; a digest-rule task (out of scope, Q-FLT-2025) keeps today's behaviour: neither cancelled nor rebriefed.
func TestProblemTaskRetiresHeldTask(t *testing.T) {
	e := openTestCoordinator(t, false)
	code, id, pcode := problemTaskFixture(t, e, "Reader watch: no eligible action for held-rule", "problem:test:held-a")
	digest, did, _ := problemTaskFixture(t, e, "Digest rule: held-digest", "problem:test:held-digest")
	if s, _ := problemTaskState(t, e, code); s != "paused" {
		t.Fatalf("fixture task state %s, want paused", s)
	}
	closeProblemAndWake(t, e, "problem:test:held-a", id)
	if s, _ := problemTaskState(t, e, code); s != "cancelled" {
		t.Fatalf("held reader-watch task after its last problem closed: %s, want cancelled", s)
	}
	assertProblemTaskCancelReason(t, e, code, "linked problem "+pcode+" closed and no open problem is linked")
	closeProblemAndWake(t, e, "problem:test:held-digest", did)
	if s, o := problemTaskState(t, e, digest); s != "paused" || o != "first brief" {
		t.Fatalf("digest-rule task touched: state %s brief %q", s, o)
	}
}

// Review item 2: a reader-watch task whose last close retired nothing (closed before this change, or its wake
// settled) is retired by the problems-watch sweep, so it is never left refused with 409 once released. Tasks with an
// open problem and digest-rule tasks stay.
func TestProblemTaskSweepRetiresStranded(t *testing.T) {
	e := openTestCoordinator(t, false)
	stranded, _, _ := problemTaskFixture(t, e, "Reader watch: no eligible action for stranded-rule", "problem:test:stranded")
	kept, _, _ := problemTaskFixture(t, e, "Reader watch: no eligible action for kept-rule", "problem:test:kept")
	digest, _, _ := problemTaskFixture(t, e, "Digest rule: stranded-digest", "problem:test:stranded-digest")
	// The close commits without its wake ever retiring the task (the pre-deploy history).
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
		return problemsClose(q, []string{"problem:test:stranded", "problem:test:stranded-digest"})
	}); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE task SET state='queued', state_before_pause=NULL, pause_reason=NULL, held_by=NULL, held_by_name=NULL WHERE code=$1`, stranded)
	if s, _ := problemTaskState(t, e, stranded); s != "queued" {
		t.Fatalf("stranded fixture: %s", s)
	}
	if err := retireIdleProblemTasks(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if s, _ := problemTaskState(t, e, stranded); s != "cancelled" {
		t.Fatalf("stranded reader-watch task after the sweep: %s, want cancelled", s)
	}
	assertProblemTaskCancelReason(t, e, stranded, "no open problem is linked")
	if s, _ := problemTaskState(t, e, kept); s != "paused" {
		t.Fatalf("task with an open problem retired by the sweep: %s", s)
	}
	if s, o := problemTaskState(t, e, digest); s != "paused" || o != "first brief" {
		t.Fatalf("digest-rule task touched by the sweep: state %s brief %q", s, o)
	}
}

// Second review, items 1 and 2: a reader-watch task that was worked is never cancelled when its last problem closes,
// whatever its run is doing: working on a host, waiting for CI, or ended with a delivery or result awaiting
// acceptance. Its continuation and recovery turns still start, and the sweep neither lists nor cancels it.
func TestProblemTaskWorkedTaskSettlesItself(t *testing.T) {
	cases := []struct{ name, taskState, runState string }{
		{"running", "in_progress", "running"},
		{"waiting-for-ci", "waiting", "waiting"},
		{"delivered", "waiting", "succeeded"},
		{"paused-after-run", "paused", "succeeded"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := openTestCoordinator(t, false)
			code, id, _ := problemTaskFixture(t, e, "Reader watch: no eligible action for worked-"+c.name, "problem:test:worked-"+c.name)
			before := "NULL"
			if c.taskState == "paused" {
				before = "'waiting'"
			}
			lifecycleSQL(t, e, `UPDATE task SET state=$2::task_state, state_before_pause=`+before+`, pause_reason=CASE WHEN $2::text='paused' THEN 'held' END,
				held_by=CASE WHEN $2::text='paused' THEN held_by END, held_by_name=CASE WHEN $2::text='paused' THEN held_by_name END WHERE code=$1`, code, c.taskState)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,task_id,started_at,ended_at)
				SELECT 'worked-run','agent_run',$2::text::execution_state,project_id,id,now(),CASE WHEN $2::text='succeeded' THEN now() END FROM task WHERE code=$1`, code, c.runState)
			closeProblemAndWake(t, e, "problem:test:worked-"+c.name, id)
			var runState string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state FROM execution WHERE id='worked-run'`).Scan(&runState); err != nil || runState != c.runState {
				t.Fatalf("run touched by the close: %q %v", runState, err)
			}
			if s, o := problemTaskState(t, e, code); s != c.taskState || strings.Contains(o, "No open Problem") {
				t.Fatalf("worked task after its last problem closed: state %s brief %q", s, o)
			}
			if c.taskState != "paused" {
				// The continuation of the delivery (CI-failure turn, recovery turn) is not refused.
				if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
					id, err := q.db().TaskIDByCode(q.ctx(), code)
					if err != nil {
						return err
					}
					return taskAllowsWork(q, id)
				}); err != nil {
					t.Fatalf("continuation of a worked task refused: %v", err)
				}
			}
			var listed bool
			if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
				ids, err := q.db().ProblemTasksIdle(q.ctx(), taskWakeCohort)
				id, _ := q.db().TaskIDByCode(q.ctx(), code)
				listed = slices.Contains(ids, id)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if listed {
				t.Fatal("the sweep lists a worked task: it would fill the cohort")
			}
			if err := retireIdleProblemTasks(e.ctx, e.app); err != nil {
				t.Fatal(err)
			}
			if s, _ := problemTaskState(t, e, code); s != c.taskState {
				t.Fatalf("sweep changed a worked task: %s", s)
			}
		})
	}
}

// Second review, item 5: a problem linked by the task id while the task has a code counts as linked everywhere: the
// fence lets the run start, the sweep keeps the task, and the brief names the problem.
func TestProblemTaskLinkedByID(t *testing.T) {
	e := openTestCoordinator(t, false)
	code, id, pcode := problemTaskFixture(t, e, "Reader watch: no eligible action for by-id", "problem:test:by-id")
	var taskID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM task WHERE code=$1`, code).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `UPDATE problem SET work=$1 WHERE id=$2`, taskID, id)
	lifecycleSQL(t, e, `UPDATE task SET state='queued', state_before_pause=NULL, pause_reason=NULL, held_by=NULL, held_by_name=NULL WHERE id=$1`, taskID)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		if err := taskAllowsWork(q, taskID); err != nil {
			t.Errorf("run of a task linked by id refused: %v", err)
		}
		return refreshProblemTaskBrief(q, code)
	}); err != nil {
		t.Fatal(err)
	}
	if _, o := problemTaskState(t, e, code); !strings.Contains(o, pcode) {
		t.Fatalf("brief misses the problem linked by id: %q", o)
	}
	if err := retireIdleProblemTasks(e.ctx, e.app); err != nil {
		t.Fatal(err)
	}
	if s, _ := problemTaskState(t, e, code); s != "queued" {
		t.Fatalf("sweep retired a task linked by id: %s", s)
	}
	closeProblemAndWake(t, e, "problem:test:by-id", id)
	if s, _ := problemTaskState(t, e, code); s != "cancelled" {
		t.Fatalf("task linked by id after its problem closed: %s, want cancelled", s)
	}
}

// Second review, item 3: work is free text. A value that names no task (a PR URL, a note, an unknown code) and a
// person's task stay tracked; a tombstoned task or a closed reader-watch task leaves the problem untracked.
func TestProblemTaskOpenMissingOrTombstoned(t *testing.T) {
	e := openTestCoordinator(t, false)
	code, _, _ := problemTaskFixture(t, e, "Reader watch: no eligible action for tomb-rule", "problem:test:tomb")
	closed, _, _ := problemTaskFixture(t, e, "Reader watch: no eligible action for closed-rule", "problem:test:closed")
	lifecycleSQL(t, e, `UPDATE task SET state='cancelled' WHERE code=$1`, closed)
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state) VALUES ('tomb-person',$1,'Invented person task','completed')`, ciProject)
	check := func(work string, want bool) {
		t.Helper()
		if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
			got, err := problemTaskOpen(q, work)
			if err != nil {
				return err
			}
			if got != want {
				t.Errorf("problemTaskOpen(%q) = %t, want %t", work, got, want)
			}
			var shown string
			if err := q.tx.QueryRow(q.ctx(), `SELECT coalesce(current_setting('fleet.deleted', true), '')`).Scan(&shown); err != nil || shown == "on" {
				t.Errorf("deleted rows left shown after the lookup: %q %v", shown, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(code, true)
	check("T-FLT-999999", true)
	check("https://github.com/taskqorg/fleet/pull/1", true)
	check("tomb-person", true)
	check(closed, false)
	if err := e.ownerStore.Write(e.ctx, nil, nil, func(q *Request) error {
		if err := showDeleted(q); err != nil {
			return err
		}
		_, err := q.tx.Exec(q.ctx(), `UPDATE task SET tombstoned_at=now() WHERE code=$1`, code)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	check(code, false)
}

// Review item 5: runs on a reader-watch task list problem_get and delivery_status, and the agent-tools route serves
// both to such a run under its director's grants; an ordinary task's runs do not list them.
func TestProblemTaskWorkerReadsProblems(t *testing.T) {
	e := openTestCoordinator(t, false)
	code, _, pcode := problemTaskFixture(t, e, "Reader watch: no eligible action for tools-rule", "problem:test:tools")
	var taskID string
	if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT id FROM task WHERE code=$1`, code).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state) VALUES ('tools-plain',$1,'Invented plain task','queued')`, ciProject)
	if err := e.appStore.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
		got := taskWorkerOperationNames(q, taskID)
		if !slices.Equal(got, []string{"questions_withdraw", "problem_get", "delivery_status"}) {
			t.Errorf("reader-watch task operations: %v", got)
		}
		if got := taskWorkerOperationNames(q, "tools-plain"); !slices.Equal(got, []string{"questions_withdraw"}) {
			t.Errorf("plain task operations: %v", got)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const host, session, run, command = "tools-host", "tools-session", "tools-run", "tools-command"
	headers := map[string]string{"Authorization": "Bearer " + e.registerHost(t, host)}
	lifecycleSQL(t, e, `INSERT INTO session(id,project_id,task_id,directed_by) VALUES ($1,$2,$3,$4)`, session, ciProject, taskID, testOwnerEmail)
	lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,session_id,project_id,task_id,host_id,started_at,data)
	 VALUES ($1,'agent_run','running','confirmed',$2,$3,$4,$5,now(),'{}')`, run, session, ciProject, taskID, host)
	lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,session_id,host_id,project_id,kind,status,payload)
	 VALUES ($1,$2,$3,$4,$5,'start','started','{}')`, command, run, session, host, ciProject)
	call := func(name string, args doc) string {
		t.Helper()
		status, rpc := e.callJSON(t, "POST", contract.RouteAgentTools.Path, contract.AgentToolsRequest{
			HostId: host, CommandId: command, ExecutionId: ptr(run), AgentToolKey: ptr("tools-" + name),
			Request: jsonBytes(doc{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": doc{"name": name, "arguments": args}}),
		}, headers)
		var result struct {
			IsError bool `json:"isError"`
			Content []struct{ Text string }
		}
		if status != 200 || rpc["error"] != nil || json.Unmarshal(jsonBytes(rpc["result"]), &result) != nil || result.IsError || len(result.Content) != 1 {
			t.Fatalf("%s from a reader-watch run: %d %v", name, status, rpc)
		}
		return result.Content[0].Text
	}
	if got := call("problem_get", doc{"id": pcode}); !strings.Contains(got, pcode) {
		t.Fatalf("problem_get did not return %s: %s", pcode, got)
	}
	call("delivery_status", doc{"projectIds": []string{ciProject}})
}
