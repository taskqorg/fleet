package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// Requirement: the rules that reclaim a lost run, stop a silent one and release a dependent task are SQL functions and
// queries (execution_offline_reclaimable, fleet_run_activity, task_result_ready, TaskDependencyCyclePath), and so is the
// proof that Fleet authorized a published head whose receipt was lost (AuditDraftHeadAuthorized). Risk: a run on a dead
// host is never reclaimed or is started twice, a working run is stopped as silent, a task starts before its predecessor
// has a result, or a rebase is refused to its owner or allowed over a head that is not the task's.
// The 30-minute rule for a Problem with nobody able to act (ProblemsOwnerDue) asks the owner about something that
// he need not decide, hides a Problem from the coordinator's list, or lists a task that somebody has taken over outside Fleet;
// or nobody reads that list and nobody says so.
// The checks share one database, each with rows of its own.
// The last one reads a stored offer back (docs/contracts/task-lifecycle.md): the answer finds the offered run and required
// file again. Risk: a delivered result nobody can accept, or one accepted without its file or its delivery.
func TestSQLRules(t *testing.T) {
	e := openTestCoordinator(t, false)
	now := time.Now().UTC()

	t.Run("reclaim", func(t *testing.T) {
		for host, age := range map[string]string{"dead-host": "11 minutes", "live-host": "1 minute"} {
			lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,now()-$2::text::interval,'{}')`, host, age)
		}
		for _, c := range []struct {
			name, host, state, wait, start string // start: the status of its start command
			handed, want                   bool
		}{
			{name: "running", host: "dead-host", state: "running", want: true},
			{name: "running on a live host", host: "live-host", state: "running"},
			{name: "waiting for its artifacts", host: "dead-host", state: "waiting", wait: "artifacts"},
			{name: "start not handed over", host: "dead-host", state: "preparing", start: "pending"},
			{name: "start handed over", host: "dead-host", state: "preparing", start: "pending", handed: true, want: true},
			{name: "start accepted", host: "dead-host", state: "preparing", start: "accepted", want: true},
		} {
			run := newID()
			lifecycleTask(t, e, newID(), newID(), run, "running")
			lifecycleSQL(t, e, "UPDATE execution SET host_id=$2,state=$3::execution_state,wait_reason=nullif($4,'') WHERE id=$1", run, c.host, c.state, c.wait)
			if c.start != "" {
				lifecycleSQL(t, e, `INSERT INTO command(id,execution_id,host_id,kind,status,handed_out,payload) VALUES ($1,$2,$3,'start',$4,$5,'{}')`, newID(), run, c.host, c.start, c.handed)
			}
			var got bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT execution_offline_reclaimable(e,600) FROM execution e WHERE id=$1", run).Scan(&got); err != nil || got != c.want {
				t.Errorf("%s: reclaimable %v, %v, want %v", c.name, got, err, c.want)
			}
		}
	})

	// A bot run ends and a Problem it was given has no outcome. Risk: the item is lost with a failed run, comes back for
	// ever, counts a broken host against the Problem, or a stalled task moves on as if somebody had looked at it.
	t.Run("outcome", func(t *testing.T) {
		const project = "desiign"
		lifecycleSQL(t, e, "INSERT INTO bot(id,project_id,director,revision) VALUES ('duty-bot',$1,$2,1)", project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
			VALUES ('duty-bot',1,'Invented','','pm','','','','',false,'{}')`)
		type step struct{ state, problem, stop, change, want string } // how the run ends, what it did to the Problem, the wake after it
		const phase, note = "UPDATE problem SET phase='%s' WHERE id=$1", "UPDATE problem SET note='Looked at it' WHERE id=$1"
		lost, refused, broken := "unknown:abandoned", "preparation failed: harness did not start", "turn.failed: cyberPolicy: invented"
		openTask, doneTask := newID(), newID()
		for id, code := range map[string]string{openTask: "T-INV-1", doneTask: "T-INV-2"} {
			lifecycleTask(t, e, id, newID(), newID(), "succeeded")
			lifecycleSQL(t, e, "INSERT INTO entity_code(code,type,entity_id,project_id) VALUES ($1,'T',$2,$3)", code, id, project)
		}
		lifecycleSQL(t, e, "UPDATE task SET state='completed',state_at=now()+interval '1 minute' WHERE id=$1", doneTask)
		for _, c := range []struct {
			name  string
			steps []step
			held  bool
		}{
			{"a note alone, twice", []step{{state: "succeeded", change: note, want: "returned"}, {state: "succeeded", change: note}}, true},
			{"a broken turn, then nothing", []step{{state: "failed", problem: broken, want: "returned"}, {state: "succeeded"}}, true},
			{"lost host and failed starts", []step{{state: "failed", problem: lost, want: "interrupted"}, {state: "failed", problem: refused, want: "interrupted-wait"},
				{state: "failed", problem: refused, want: "interrupted-wait"}, {state: "succeeded", want: "returned"}}, false},
			{"used-up limit, twice", []step{{state: "failed", problem: "turn.failed: usageLimitExceeded", want: "interrupted"}, {state: "failed", problem: "harness result error: You've hit your weekly limit", want: "interrupted-wait"}}, false},
			{"stopped by a person", []step{{state: "cancelled", want: "interrupted-wait"}}, false},
			{"closed", []step{{state: "succeeded", change: "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE id=$1"}}, false},
			{"watching", []step{{state: "succeeded", change: fmt.Sprintf(phase, "watching")}}, false},
			{"handed up by the bot", []step{{state: "succeeded", change: "UPDATE problem SET held_by='bot:duty-bot',held_at=now(),held_need='Invented' WHERE id=$1"}}, false},
			{"working without work", []step{{state: "succeeded", change: fmt.Sprintf(phase, "working"), want: "returned"}}, false},
			{"an open task", []step{{state: "succeeded", change: "UPDATE problem SET work='T-INV-1' WHERE id=$1"}}, false},
			{"a finished task", []step{{state: "succeeded", change: "UPDATE problem SET work='T-INV-2' WHERE id=$1", want: "returned"}}, false},
			{"changed during the run", []step{{state: "succeeded", change: "UPDATE problem SET wake_reason='changed' WHERE id=$1", want: "changed"}}, false},
		} {
			problem, session := newID(), newID()
			lifecycleSQL(t, e, "INSERT INTO session(id,bot_id,directed_by,project_id) VALUES ($1,'duty-bot',$2,$3)", session, testOwnerEmail, project)
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,owner_bot_id) VALUES ($1,$2,'direct',$3,'Invented','{}','duty-bot')`, problem, "problem:invented:"+problem, project)
			for i, s := range c.steps {
				run := newID()
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,problem,project_id,session_id,bot_id,directed_by,started_at,data)
					VALUES ($1,'agent_run','running','confirmed',NULL,$2,$3,'duty-bot',$4,now(),jsonb_build_object('botContext',jsonb_build_object('botId','duty-bot','cause','needs_you')))`, run, project, session, testOwnerEmail)
				if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { return recordProblemWake(q, []string{problem}, run, false) }); err != nil {
					t.Fatal(c.name, err)
				}
				if s.change != "" {
					lifecycleSQL(t, e, s.change, problem)
				}
				lifecycleSQL(t, e, "UPDATE execution SET state=$2::execution_state,problem=nullif($3,''),observation=CASE WHEN $3='unknown:abandoned' THEN 'unconfirmed' ELSE 'confirmed' END::observation,ended_at=now() WHERE id=$1", run, s.state, s.problem)
				for range 2 { // a repeated settlement changes nothing
					if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error { return settleBotRun(q, run) }); err != nil {
						t.Fatal(c.name, err)
					}
				}
				var got, state string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(wake_reason,''),phase || coalesce('/' || held_by,'') FROM problem WHERE id=$1", problem).Scan(&got, &state); err != nil || got != s.want {
					t.Errorf("%s, run %d: wake %q, %v, want %q", c.name, i+1, got, err, s.want)
				}
				if held := state == "stuck/bot:duty-bot"; held != (c.held && i == len(c.steps)-1) {
					t.Errorf("%s, run %d: phase %s, held %v", c.name, i+1, state, c.held)
				}
			}
			if c.name == "an open task" { // the Problem outlives the task it waited for: the bot hears it once
				for i, want := range []int64{0, 1, 0} {
					if i == 1 {
						lifecycleSQL(t, e, "UPDATE task SET state='completed',state_at=now() WHERE id=$1", openTask)
					}
					if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
						n, err := q.db().ProblemsWorkEnded(q.ctx())
						if err == nil && n != want {
							t.Errorf("linked task, pass %d: %d woken, want %d", i+1, n, want)
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
		}

		// The stall ladder: a pass that failed is asked once more in its stage; one that ended well moves the stall on.
		stall := newID()
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,owner_bot_id,stall_since,stall_stage,stall_deadline,wake_reason)
			VALUES ($1,$2,'work-stall',$3,'Invented','{"stallKind":"system"}','duty-bot',now(),'system',now()+interval '20 minutes','new')`, stall, systemWorkStallCause, project)
		advance := func(name, wantStage string, wantPass bool) (run string) {
			t.Helper()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				open, err := q.db().OpenWorkStalls(q.ctx())
				if err != nil {
					return err
				}
				i := slices.IndexFunc(open, func(s db.OpenWorkStallsRow) bool { return s.ID == stall })
				return advanceWorkStall(q, time.Now(), open[i], true, true)
			}); err != nil {
				t.Fatal(name, err)
			}
			var stage, state string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT p.stall_stage,coalesce(p.stall_pass_id,''),coalesce(x.state::text,'') FROM problem p LEFT JOIN execution x ON x.id=p.stall_pass_id WHERE p.id=$1`, stall).Scan(&stage, &run, &state); err != nil || stage != wantStage || (state == "preparing") != wantPass {
				t.Errorf("stall, %s: stage %s, pass %s, %v, want %s with a new pass %v", name, stage, state, err, wantStage, wantPass)
			}
			return run
		}
		end := func(run, state string) {
			lifecycleSQL(t, e, "UPDATE execution SET state=$2::execution_state,observation='confirmed',ended_at=now() WHERE id=$1", run, state)
		}
		first := advance("first pass", "system", true)
		end(first, "failed")
		second := advance("failed pass", "system", true)
		if second == first {
			t.Error("a failed pass was not asked again")
		}
		end(second, "failed")
		advance("failed twice", "system", false)
		lifecycleSQL(t, e, "UPDATE execution SET state='succeeded' WHERE id=$1", second)
		advance("ended pass", "diagnosis", true)
		lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='fixed' WHERE owner_bot_id='duty-bot'")
		lifecycleSQL(t, e, "UPDATE bot SET paused=true,paused_at=now() WHERE id='duty-bot'")

		// The wake filter only records: a latency signal as production had it on 23 December 2026 came back every few minutes
		// with nothing new. Risk: a signal that needs the bot is recorded as one that may wait, or the record changes the wake.
		for _, c := range []struct {
			name     string
			kind     string // the rule; another signal of the same kind has its own cause
			severity contract.ProblemSeverity
			run      string // evidence: the run that the signal names
			close    string
			want     string // the decision and what became of it
		}{
			{"no history", "latency", "", "", "cleared", "wake/no history of latency cleared/600"},
			{"back", "latency", "", "", "cleared", "wait/latency usually clears by itself within 10m0s cleared/600"},
			{"back again", "latency", "", "", "cleared", "repair-task/back twice in a row without new evidence cleared/600"},
			{"new evidence", "latency", "", "another-run", "fixed", "wake/back with new evidence fixed/600"},
			{"after a fix", "latency", "", "another-run", "cleared", "wake/back after a close as fixed cleared/600"},
			{"critical", "latency", contract.ProblemSeverityCritical, "another-run", "cleared", "wake/critical cleared/600"},
			{"first by hand", "hand", "", "", "fixed", "wake/no history of hand fixed/600"},
			{"another by hand", "hand", "", "", "fixed", "wake/hand usually does not clear by itself fixed/600"},
		} {
			p := Problem{Cause: "problem:invented:" + c.kind, Rule: c.kind, ProjectID: project, Text: "Invented", Severity: c.severity, Data: doc{"value": 36.5, "executionId": c.run}}
			if c.name == "another by hand" {
				p.Cause += ":other"
			}
			var signalID string
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) (err error) {
				signalID, err = problemRaiseID(q, "rules", p)
				return err
			}); err != nil {
				t.Fatal(c.name, err)
			}
			var woken string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(wake_reason,'') FROM problem WHERE id=$1", signalID).Scan(&woken); err != nil || woken == "" {
				t.Errorf("%s: the bot is not woken: %q, %v", c.name, woken, err)
			}
			// The signal stays open for ten minutes.
			lifecycleSQL(t, e, "UPDATE problem SET opened_at=opened_at-interval '10 minutes' WHERE id=$1", signalID)
			lifecycleSQL(t, e, `UPDATE audit_log a SET at=a.at-interval '10 minutes' FROM problem p WHERE p.id=$1 AND a.target='problem:P-' || p.seq`, signalID)
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return problemsCloseIDs(q, []string{signalID}, c.close) }); err != nil {
				t.Fatal(c.name, err)
			}
			var got string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT string_agg(entry, ' ' ORDER BY seq) FROM (SELECT a.seq, CASE WHEN a.previous IS NULL
				THEN concat_ws('/', a.value->>'would', a.payload->>'reason') ELSE concat_ws('/', a.value->>'closed', (a.value->>'openSeconds')::int/60*60) END AS entry
				FROM audit_log a JOIN problem p ON a.target='problem:P-' || p.seq WHERE p.id=$1 AND a.field='wake-filter' ORDER BY a.seq DESC LIMIT 2) last`, signalID).Scan(&got); err != nil || got != c.want {
				t.Errorf("%s: filter %q, %v, want %q", c.name, got, err, c.want)
			}
		}

		// The history of a Problem keeps its first opening and why a person or a bot closed it. A deleted project gets no
		// Problem, and the pass that raised it goes on.
		lifecycleSQL(t, e, "INSERT INTO definition(kind,id,path,head,ever_shipped,access_version,deleted_at) VALUES ('project','invented-gone','invented-gone',1,false,1,now())")
		ids := map[string]string{}
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			for _, p := range []Problem{{Cause: "problem:invented:gone", ProjectID: "invented-gone", Text: "Gone"},
				{Cause: "problem:invented:fixed", ProjectID: project, Text: "First"}, {Cause: "problem:invented:repeat", ProjectID: project, Text: "Second"}} {
				id, err := problemRaiseID(q, "direct", p)
				if err != nil {
					return err
				}
				ids[p.Text] = id
			}
			return nil
		}); err != nil || ids["Gone"] != "" || ids["First"] == "" || ids["Second"] == "" {
			t.Fatalf("raised %v, %v", ids, err)
		}
		for _, c := range []struct {
			text, want string
			body       doc
		}{
			{"Second", "open/new/Second close/duplicate/Duplicate of P-", doc{"close": "duplicate", "duplicateOf": ids["First"]}},
			{"First", "open/new/First close/fixed/Released in 7-1", doc{"close": "fixed", "note": "Released in 7-1"}},
		} {
			c.body["id"] = ids[c.text]
			if code, reply := e.callJSON(t, "POST", "/api/ops/problem_update", c.body, e.ownerHeaders()); code != 200 {
				t.Errorf("close %s: %d %v", c.text, code, reply)
			}
			var got string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT coalesce(string_agg(concat_ws('/', a.field, a.value->>0, a.payload->>'reason'), ' ' ORDER BY a.seq), '')
				FROM audit_log a JOIN problem p ON a.target='problem:P-' || p.seq WHERE p.id=$1 AND a.field IN ('open','close')`, ids[c.text]).Scan(&got); err != nil || !strings.HasPrefix(got, c.want) {
				t.Errorf("history %q, %v, want %q", got, err, c.want)
			}
		}
	})

	t.Run("published head", func(t *testing.T) {
		const branch, head, foreign = "fleet/invented", "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
		for _, c := range []struct {
			name, action, number, branch, head string // of the intent; the question is PR 7, branch and head
			otherTask, want                    bool
		}{
			{name: "an ordinary publish names no PR", action: "publish_draft", branch: branch, head: head, want: true},
			{name: "this PR", action: "republish_draft", number: "7", branch: branch, head: head, want: true},
			{name: "another PR", action: "publish_draft", number: "8", branch: branch, head: head},
			{name: "a republish without its PR", action: "republish_draft", branch: branch, head: head},
			{name: "another head", action: "publish_draft", branch: branch, head: foreign},
			{name: "another branch", action: "publish_draft", branch: "fleet/other", head: head},
			{name: "another task", action: "publish_draft", branch: branch, head: head, otherTask: true},
		} {
			task, run := newID(), newID()
			lifecycleTask(t, e, task, newID(), run, "running")
			lifecycleSQL(t, e, "UPDATE execution SET project_id='fleet' WHERE id=$1", run)
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,project_id,value) VALUES (gen_random_uuid()::text,'invented','execution:' || $1::text,'publishing_intent','fleet',
				jsonb_strip_nulls(jsonb_build_object('action',$2::text,'number',nullif($3::text,'')::bigint,'branch',$4::text,'head',$5::text)))`, run, c.action, c.number, c.branch, c.head)
			if c.otherTask {
				task = newID()
			}
			got, err := db.New(e.ownerStore.pool).AuditDraftHeadAuthorized(e.ctx, db.AuditDraftHeadAuthorizedParams{TaskID: task, Branch: branch, HeadSha: head, Number: "7"})
			if err != nil || got != c.want {
				t.Errorf("%s: authorized %v, %v, want %v", c.name, got, err, c.want)
			}
		}
	})

	t.Run("activity", func(t *testing.T) {
		const host = "activity-host"
		e.registerHost(t, host)
		old, recent := now.Add(-2*time.Hour), now.Add(-5*time.Minute)
		cases := []struct {
			id, event string
			at        time.Time
			delta     bool
			payload   string
			silent    bool
		}{
			{"recent-tool-call", "item.completed", recent, false, `{"data":{"fleetNormalized":{"blocks":[{"kind":"tool"}]}}}`, false},
			{"recent-thought", "acp.update", recent, true, `{"data":{"fleetNormalized":{},"update":{"sessionUpdate":"agent_thought_chunk"}}}`, false},
			{"old-tool-call", "item.completed", old, false, `{"data":{"fleetNormalized":{"blocks":[{"kind":"tool"}]}}}`, true},
			{"recent-limit-reading", "limit_reading", recent, false, `{"data":{"fleetNormalized":{}}}`, true},
			{"recent-worktree-reading", "worktree.observation", recent, false, `{"data":{"dirty":true}}`, true},
		}
		ids := []string{}
		for _, c := range cases {
			ids = append(ids, c.id)
			lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,host_id,harness,started_at,last_seen_at,data)
				VALUES ($1,'agent_run','running','confirmed','specq',$2,'codex',$3,$4,'{}')`, c.id, host, old, now)
			lifecycleSQL(t, e, `INSERT INTO event(id,execution_id,project_id,delta,type,event_seq,at,updated_at,payload)
				VALUES ('event-' || $1,$1,'specq',$2,$3,1,$4,$4,$5::jsonb)`, c.id, c.delta, c.event, c.at, c.payload)
		}
		lifecycleSQL(t, e, `INSERT INTO host_observation(id,last_seen_at,payload) VALUES ($1,$2,jsonb_build_object('activeExecutions',$3::jsonb))
			ON CONFLICT (id) DO UPDATE SET last_seen_at=excluded.last_seen_at,payload=excluded.payload`, host, now, string(jsonBytes(ids)))
		stopped, stuck := map[string]bool{}, map[string]bool{} // the one-hour stop and the 30-minute rule
		if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
			cutoff, idle := now.Add(-time.Hour), (30 * time.Minute).Seconds()
			silent, err := q.db().SilentNativeTurns(q.ctx(), db.SilentNativeTurnsParams{Cutoff: tsOf(&cutoff)})
			for _, r := range silent {
				stopped[r.ID] = true
			}
			if err != nil {
				return err
			}
			rows, err := q.db().RulesStuckExecutions(q.ctx(), idle)
			for _, r := range rows {
				stuck[r.ID] = r.Idle >= idle
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, c := range cases {
			if stopped[c.id] != c.silent || stuck[c.id] != c.silent {
				t.Errorf("%s: stopped %v, stuck %v, want %v", c.id, stopped[c.id], stuck[c.id], c.silent)
			}
		}
	})

	t.Run("dependency", func(t *testing.T) {
		for _, id := range []string{"dep-a", "dep-b", "dep-c"} {
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,expected_outcome,state,directed_by) VALUES($1,'desiign',$1,'','queued',$2)`, id, testOwnerEmail)
		}
		link := func(task, on string) (int, map[string]any) {
			return e.callJSON(t, "POST", "/api/ops/task_dependency_set", doc{"taskId": task, "dependsOn": on, "action": "add"}, e.ownerHeaders())
		}
		for _, l := range [][2]string{{"dep-b", "dep-a"}, {"dep-c", "dep-b"}} {
			if code, body := link(l[0], l[1]); code != 200 {
				t.Fatalf("%s after %s: %d %v", l[0], l[1], code, body)
			}
		}
		code, body := link("dep-a", "dep-c")
		if msg, _ := body["message"].(string); code != 409 || !strings.HasPrefix(msg, "This link creates a cycle. ") {
			t.Errorf("a cycle over three tasks, none of which could start: %d %v", code, body)
		}
		for _, step := range []struct {
			name, sql string
			ready     bool
		}{
			{"delivered", `UPDATE task SET state='waiting',wait_reason='delivered' WHERE id='dep-a'`, false},
			{"completed with nothing to accept", `UPDATE task SET state='completed',wait_reason=NULL WHERE id='dep-a'`, true},
			{"completed, its delivery not accepted", `INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES('dep-a','desiign','{"delivered":true}','k')`, false},
			{"accepted", `UPDATE task SET accepted_at=now(),accepted_by='owner' WHERE id='dep-a'`, true},
		} {
			lifecycleSQL(t, e, step.sql)
			var ready bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT task_result_ready('dep-a')`).Scan(&ready); err != nil || ready != step.ready {
				t.Errorf("predecessor %s: ready %v, %v, want %v", step.name, ready, err, step.ready)
			}
		}
	})

	t.Run("takeover", func(t *testing.T) {
		start := coordinatorStart
		coordinatorStart = now.Add(-2 * time.Hour)
		t.Cleanup(func() { coordinatorStart = start })
		const project, repo, branch, head = "desiign", "invented/project", "fleet/taken", "3333333333333333333333333333333333333333"
		type work struct{ task, session, run, problem string }
		// A run that published PR 7, and a Problem about it that nobody has acted on for 40 minutes.
		add := func(source, kind, code string) work {
			w := work{newID(), newID(), newID(), newID()}
			lifecycleTask(t, e, w.task, w.session, w.run, "succeeded")
			lifecycleSQL(t, e, "UPDATE task SET project_id=$2,state='waiting',wait_reason='awaiting recovery' WHERE id=$1", w.task, project)
			lifecycleSQL(t, e, "UPDATE session SET project_id=$2 WHERE id=$1", w.session, project)
			lifecycleSQL(t, e, "UPDATE execution SET project_id=$2 WHERE id=$1", w.run, project)
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,project_id,value) VALUES (gen_random_uuid()::text,'invented','publishing:' || $1::text,'publish_draft',$2,
				jsonb_build_object('provider','github','host','github.com','repo',$1::text,'number',7,'branch',$3::text,'headSha',$4::text,'sourceExecutionId',$5::text))`, repo, project, branch, head, w.run)
			state := takenOverState("")
			if code == "missing_result" {
				state = takenOverNoResult
			}
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,phase,phase_at) VALUES ($1,$2,$3,$4,'Invented',$5,'new',now()-interval '40 minutes')`,
				w.problem, firstString(kind, taskRecoveryCause(w.task, code)), source, project,
				jsonBytes(doc{"taskId": w.task, "executionId": w.run, "code": deliveryDecision, "takenOverState": state}))
			return w
		}
		takeOver := func(w work) {
			lifecycleSQL(t, e, `INSERT INTO external_handoff(task_id,project_id,execution_id,provider,host,repository,pull_number,branch,head_sha,observed_at,generation,active)
				VALUES ($1,$2,$3,'github','github.com',$4,7,$5,$6,now(),1,true)`, w.task, project, w.run, repo, branch, head)
			lifecycleSQL(t, e, `INSERT INTO external_handoff_request(project_id,request_id,task_id,payload_sha,generation,actor,principal)
				VALUES ($1,$2,$2,repeat('0',64),1,$3,$3)`, project, w.task, testOwnerEmail)
		}
		pass := func() {
			t.Helper()
			if err := assignDueProblemOwners(e.ctx, e.app, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		limitPassed := func(w work) {
			lifecycleSQL(t, e, `UPDATE problem SET phase_at=now()-interval '40 minutes',
				data=data || jsonb_build_object('ownerDeadlineAt',now()-interval '31 minutes') WHERE id=$1`, w.problem)
		}
		expect := func(name string, w work, cards int, phase, rung string) {
			t.Helper()
			var open int
			var state, gotPhase, gotRung string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT state,phase,coalesce(data->>'ownerDeadlineRung',''),(SELECT count(*) FROM question q
				WHERE q.state='open' AND q.data->>'problemId'=p.id AND q.data->>'ownerDeadline'='true') FROM problem p WHERE id=$1`, w.problem).
				Scan(&state, &gotPhase, &gotRung, &open); err != nil || state != "open" || open != cards || gotPhase != phase || gotRung != rung {
				t.Errorf("%s: Problem %s %s, rung %q, %d cards, %v; want open %s, %q, %d", name, state, gotPhase, gotRung, open, err, phase, rung, cards)
			}
		}

		// waits: the Problems on the coordinator's list that this test added, read as the person.
		waits := func(name string, body doc) map[string]contract.ProblemWaiting {
			t.Helper()
			body["waiting"], body["limit"] = true, 200
			code, reply := e.callJSON(t, "POST", "/api/ops/problems_list", body, e.ownerHeaders())
			var list contract.ProblemsListReply
			if err := json.Unmarshal(jsonBytes(reply), &list); code != 200 || err != nil || list.HasMore {
				t.Fatal(name, code, reply, err)
			}
			out := map[string]contract.ProblemWaiting{}
			for _, row := range list.Problems {
				out[row.Id] = *row.Waiting
			}
			return out
		}
		critical := func(w work, rule string) {
			lifecycleSQL(t, e, "UPDATE problem SET severity='critical',rule=$2 WHERE id=$1", w.problem, rule)
		}
		// "Nobody is watching": one question while unread Problems wait.
		warned := func(name string, want int) string {
			t.Helper()
			for range 2 {
				if err := e.app.store.Write(e.ctx, nil, []string{"problems:watch"}, warnUnwatchedProblems); err != nil {
					t.Fatal(name, err)
				}
			}
			var id string
			var n int
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*),coalesce(max(id),'') FROM question WHERE cause=$1 AND state='open' AND class='owner_action' AND NOT holds_work AND addressed_to=$2",
				unwatchedCause, testOwnerEmail).Scan(&n, &id); err != nil || n != want {
				t.Errorf("%s: %d questions that nobody watches, %v, want %d", name, n, err, want)
			}
			return id
		}

		taken := add("task-recovery", "", deliveryRecoveryCause)
		takeOver(taken)
		others := map[string]work{
			"nobody took the task over": add("task-recovery", "", "missing_result"),
			"run budget":                add("task-recovery", "", recoveryContinuationBlocked),
			"not a task Problem":        add("direct", "problem:invented", ""),
			"critical, not for him":     add("rules", "problem:invented:critical", ""),
		}
		critical(others["critical, not for him"], flowIdleRule)
		for name, w := range others {
			if name != "nobody took the task over" {
				takeOver(w)
			}
		}
		// A disk that is full is for the owner, also when a paused bot holds the Problem.
		const cause = "problem:host:invented:disk-capacity"
		late, held := add("rules", cause, ""), add("rules", "problem:host:held:disk-capacity", "")
		critical(late, diskCapacityRule)
		critical(held, diskCapacityRule)
		paused := add("direct", "problem:invented:paused", "")
		lifecycleSQL(t, e, `INSERT INTO bot(id,project_id,director,revision,paused,paused_at) VALUES ('paused-bot',$1,$2,1,true,now()-interval '1 hour')`, project, testOwnerEmail)
		lifecycleSQL(t, e, `INSERT INTO bot_revision(bot_id,revision,name,purpose,profile_id,instructions,soul,schedule_time,schedule_zone,wake_on_needs_you,duty)
			VALUES ('paused-bot',1,'Invented','','pm','','','','',false,'{}')`)
		lifecycleSQL(t, e, "UPDATE problem SET owner_bot_id='paused-bot' WHERE id=ANY($1)", []string{held.problem, paused.problem})
		pass()
		// The owner reads a card in Telegram: the end of a card ends that message.
		card := func(name string, announced bool) string {
			t.Helper()
			var id string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT question_id FROM problem WHERE id=$1", late.problem).Scan(&id); err != nil {
				t.Fatal(name, err)
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				rows, err := q.db().TelegramPrivateDecisions(q.ctx(), db.TelegramPrivateDecisionsParams{})
				if err != nil {
					return err
				}
				sends := slices.ContainsFunc(rows, func(row db.TelegramPrivateDecisionsRow) bool {
					var data telegramDecisionData
					return row.ID == id && row.Pushed == "" && lenientDecode(row.Data, &data) == nil && !data.SuppressTelegram
				})
				gate, err := telegramProblemAlertGate(q, id)
				if err == nil && (sends != announced || (gate == "allow") != announced) {
					t.Errorf("%s: Telegram candidate %v, send gate %q, want announced %v", name, sends, gate, announced)
				}
				return err
			}); err != nil {
				t.Fatal(name, err)
			}
			lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,state,telegram_message_id,sent_at)
				VALUES ('qp:' || $1::text,77,'text','Invented','sent',(SELECT 900+count(*) FROM telegram_outbox),now())`, id)
			return id
		}
		ended := func(name, id string) {
			t.Helper()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				rows, err := q.db().TelegramQuestionsEnded(q.ctx())
				if err == nil && !slices.ContainsFunc(rows, func(row db.TelegramQuestionsEndedRow) bool { return row.ID == id && row.State == "withdrawn" }) {
					t.Errorf("%s: the sent message is not closed", name)
				}
				return err
			}); err != nil {
				t.Fatal(name, err)
			}
		}
		first := card("first card", true)
		expect("taken over", taken, 0, "new", "takeover")
		expect("full disk", late, 1, "escalated", "owner")
		expect("full disk, paused bot", held, 1, "escalated", "owner")
		expect("paused bot", paused, 0, "new", "")
		for name, w := range others {
			expect(name, w, 0, "new", "coordinator")
		}
		var words string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT text FROM question WHERE id=$1", first).Scan(&words); err != nil || !strings.Contains(words, "Decide what may be deleted there") {
			t.Errorf("full disk: the card does not say what to decide: %q, %v", words, err)
		}

		// Nobody has read the list, so the owner hears it once. A read ends the message; a later Problem brings it back, and
		// his answer counts as a read. A run's read does not.
		run := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail), agent: "execution:" + taken.run}
		if _, err := e.app.runOp(run, "problems_list", jsonBytes(doc{"waiting": true, "limit": 200}), nil); err != nil {
			t.Fatal(err)
		}
		question := warned("nobody watches", 1)
		if list := waits("list", doc{}); list[taken.problem].Reason != "" || list[late.problem].Reason != "" || list[held.problem].Reason != "" ||
			!strings.Contains(list[paused.problem].Reason, "paused") || !slices.Contains(list[paused.problem].Actions, "bot_pause paused=false") {
			t.Errorf("waiting list %v", list)
		} else {
			for name, w := range others {
				if row := list[w.problem]; row.Reason != "No bot owns it." || !slices.Contains(row.Actions, "problem_escalate") {
					t.Errorf("%s: waiting %v", name, row)
				}
			}
		}
		warned("the list was read", 0)
		later := add("direct", "problem:invented:later", "")
		warned("came before the read, seen after it", 0)
		lifecycleSQL(t, e, "UPDATE person_visit SET visited_at=now()-interval '35 minutes' WHERE page LIKE 'problems-waiting%'")
		lifecycleSQL(t, e, "UPDATE problem SET phase_at=now()-interval '32 minutes' WHERE id=$1", later.problem)
		if again := warned("a new Problem", 1); again == question {
			t.Error("the old question came back")
		} else if code, reply := e.callJSON(t, "POST", "/api/ops/question_answer", doc{"questionId": again, "answer": "The pause is intended"}, e.ownerHeaders()); code != 200 {
			t.Errorf("answer: %d %v", code, reply)
		}
		warned("answered", 0)
		lifecycleSQL(t, e, "DELETE FROM question WHERE cause=$1", unwatchedCause)
		warned("without the answer", 1)
		waits("one project", doc{"projectId": project})
		warned("one project read", 0)
		// Turning stuck is nothing new, and a list of closed Problems is no read.
		lifecycleSQL(t, e, "UPDATE person_visit SET visited_at=now()-interval '35 minutes' WHERE page LIKE 'problems-waiting%'")
		lifecycleSQL(t, e, "UPDATE problem SET opened_at=now()-interval '3 days' WHERE state='open'")
		lifecycleSQL(t, e, "UPDATE problem SET phase='stuck',phase_at=now()-interval '32 minutes' WHERE id=$1", paused.problem)
		lifecycleSQL(t, e, "UPDATE problem SET phase_at=now()-interval '50 minutes' WHERE id=$1", later.problem)
		warned("stuck", 0)
		lifecycleSQL(t, e, "UPDATE problem SET phase='new',phase_at=now()-interval '32 minutes' WHERE id=$1", paused.problem)
		waits("closed", doc{"state": "closed"})
		warned("closed read", 1)
		waits("last page only", doc{"before": later.problem})
		warned("last page only", 1)
		waits("read again", doc{})
		warned("read again", 0)

		// Asking the owner needs the name of what only he can give.
		escalate := doc{"id": later.problem, "kind": "product", "text": "Which of the two pages do you want?"}
		if code, reply := e.callJSON(t, "POST", "/api/ops/problem_escalate", escalate, e.ownerHeaders()); code != 400 {
			t.Errorf("escalation without a need: %d %v", code, reply)
		}
		escalate["need"] = "design"
		var refused *HTTPError
		if _, err := e.app.runOp(run, "problem_escalate", jsonBytes(escalate), nil); !errors.As(err, &refused) || refused.Code != 403 {
			t.Errorf("a run asks about a Problem that its bot does not own: %v", err)
		}
		if code, reply := e.callJSON(t, "POST", "/api/ops/problem_escalate", escalate, e.ownerHeaders()); code != 200 || reply["questionId"] == "" {
			t.Errorf("escalation: %d %v", code, reply)
		}
		// One holder: what a person took or the bot handed up stays off the bot after it resumes, until it is given back. A
		// question to the paused bot is on the same list.
		handed := add("direct", "problem:invented:handed", "")
		lifecycleSQL(t, e, "UPDATE problem SET owner_bot_id='paused-bot',wake_reason='changed' WHERE id=ANY($1)", []string{paused.problem, handed.problem})
		lifecycleSQL(t, e, "INSERT INTO question(id,kind,project_id,text,asked_by,state,addressed_to) VALUES ('to-bot','operator_decision',$1,'Invented','fleet','open','bot:paused-bot')", project)
		if code, reply := e.callJSON(t, "POST", "/api/ops/problems_list", doc{"waiting": true}, e.ownerHeaders()); code != 200 || !strings.Contains(string(jsonBytes(reply["questions"])), "to-bot") {
			t.Errorf("question to a paused bot: %d %v", code, reply["questions"])
		}
		if code, reply := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": paused.problem, "note": "Looking"}, e.ownerHeaders()); code != 200 {
			t.Errorf("take: %d %v", code, reply)
		}
		lifecycleSQL(t, e, "UPDATE execution SET bot_id='paused-bot' WHERE id=$1", handed.run)
		lifecycleSQL(t, e, "UPDATE bot SET paused=false WHERE id='paused-bot'")
		asBot := &Request{app: e.app, person: e.app.peopleSnapshot().person(testOwnerEmail), agent: "execution:" + handed.run}
		if _, err := e.app.runOp(asBot, "problem_escalate", jsonBytes(doc{"id": handed.problem, "kind": "coordinator", "text": "Restart the invented service"}), nil); err != nil {
			t.Errorf("hand up: %v", err)
		}
		if _, err := e.app.runOp(asBot, "problem_update", jsonBytes(doc{"id": handed.problem, "note": "Mine"}), nil); !errors.As(err, &refused) || refused.Code != 409 {
			t.Errorf("the bot works on a Problem that it handed up: %v", err)
		}
		woken := func(name string, want bool) {
			t.Helper()
			if err := e.app.store.Read(e.ctx, nil, func(q *Request) error {
				got, err := q.db().ProblemsWakePending(q.ctx(), db.ProblemsWakePendingParams{Bot: "paused-bot", BatchAt: tstz(time.Now())})
				if err == nil && got != want {
					t.Errorf("%s: bot woken %v, want %v", name, got, want)
				}
				return err
			}); err != nil {
				t.Fatal(name, err)
			}
		}
		lifecycleSQL(t, e, "UPDATE problem SET wake_reason=CASE WHEN held_at IS NULL THEN NULL ELSE 'changed' END WHERE owner_bot_id='paused-bot'")
		woken("held", false)
		if list := waits("held", doc{}); !strings.HasPrefix(list[paused.problem].Reason, "Taken by "+testOwnerEmail) ||
			!strings.HasPrefix(list[handed.problem].Reason, "Handed up by Invented at ") || !strings.HasSuffix(list[handed.problem].Reason, ": Restart the invented service") {
			t.Errorf("held Problems: %v", list)
		}
		if code, reply := e.callJSON(t, "POST", "/api/ops/problem_update", doc{"id": handed.problem, "giveBack": true}, e.ownerHeaders()); code != 200 {
			t.Errorf("give back: %d %v", code, reply)
		}
		woken("given back", true)
		if _, waiting := waits("given back", doc{})[handed.problem]; waiting {
			t.Error("a Problem that is back with its bot still waits for the coordinator")
		}
		if _, waiting := waits("escalated", doc{})[later.problem]; waiting {
			t.Error("a Problem with an open question still waits for the coordinator")
		}
		// The next look at the task rewrites the Problem; that does not make it due before the next limit.
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			p, err := q.db().ProblemGet(q.ctx(), taken.problem)
			if err != nil {
				return err
			}
			return refreshTaskRecoveryProblem(q, p, Problem{Cause: p.Cause, ProjectID: project, Text: "Another reason",
				Data: doc{"taskId": taken.task, "executionId": taken.run, "code": deliveryDecision}})
		}); err != nil {
			t.Fatal(err)
		}
		var due int
		if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*) FROM problem WHERE id=$1 AND (data->>'ownerDeadlineAt')::timestamptz > now()-interval '30 minutes'`, taken.problem).Scan(&due); err != nil || due != 1 {
			t.Errorf("a covered Problem is due again before the next limit: %d, %v", due, err)
		}

		// The release ends an open card of the old kind: its Problem stays on the list, and a question asked later is
		// announced. A card that still has a reason stays.
		old := others["nobody took the task over"]
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,cause,text,asked_by,state,data) SELECT 'old-card','operator_decision',$2,cause,'Invented','fleet','open',
			jsonb_build_object('problemId',id,'escalation','only-you','ownerDeadline',true) FROM problem WHERE id=$1`, old.problem, project)
		lifecycleSQL(t, e, "UPDATE problem SET phase='escalated',question_id='old-card' WHERE id=$1", old.problem)
		lifecycleSQL(t, e, `INSERT INTO telegram_outbox(id,chat_id,kind,text,state,telegram_message_id,sent_at) VALUES ('qp:old-card',77,'text','Invented','sent',800,now())`)
		pausedCard := others["critical, not for him"] // a refresh rewrote this card and it has no mark
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,cause,text,asked_by,state,data) SELECT 'critical-card','operator_decision',$2,cause,'Critical problem P-' || seq || ' needs your attention. Check',
			'fleet','open',jsonb_build_object('problemId',id,'escalation','only-you') FROM problem WHERE id=$1`, pausedCard.problem, project)
		lifecycleSQL(t, e, "UPDATE problem SET phase='escalated',question_id='critical-card' WHERE id=$1", pausedCard.problem)
		migration, err := os.ReadFile("migrations/20261223T0640Z_owner_deadline_cards_end.sql")
		if err != nil {
			t.Fatal(err)
		}
		_, endCards, _ := strings.Cut(string(migration), "SELECT migration_save_changes('problem');")
		for _, statement := range strings.SplitAfter(endCards, ";\n") {
			if strings.TrimSpace(statement) != "" {
				lifecycleSQL(t, e, statement)
			}
		}
		expect("old card ended", old, 0, "working", "coordinator")
		ended("old card ended", "old-card")
		expect("card that stays", late, 1, "escalated", "owner")
		if list := waits("old card", doc{}); list[old.problem].Reason == "" || list[pausedCard.problem].Reason == "" {
			t.Errorf("the Problem of an ended card left the list: %v", list)
		}
		// A question that a conversation with a Telegram room asks about the same Problem is announced there as well.
		lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,thread_id,kind,title,chat_title) VALUES ('taken-room',78,0,'group','Invented','Invented')`)
		lifecycleSQL(t, e, `INSERT INTO telegram_work(id,room_id,session_id,title,created_by) VALUES ('taken-work','taken-room',$1,'Invented',$2)`, old.session, testOwnerEmail)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			p, err := q.db().ProblemGet(q.ctx(), old.problem)
			if err != nil {
				return err
			}
			asked, err := createProblemDecision(q, p, questionAsk{Kind: "operator_decision", Text: "Invented?", AskedBy: ptr("invented"),
				ProjectID: project, SessionID: &old.session, Data: jsonBytes(workStallDecision{ProblemID: p.ID, Escalation: "only-you"}), DirectToOwner: true}, testOwnerEmail)
			if err != nil {
				return err
			}
			rows, err := q.db().TelegramQuestionsToPush(q.ctx())
			if err == nil && !slices.ContainsFunc(rows, func(row db.TelegramQuestionsToPushRow) bool { return row.ID == asked.QuestionId }) {
				t.Error("a room question after the old card ended is not announced")
			}
			if err != nil {
				return err
			}
			if err := questionsWithdrawReason(q, []string{asked.QuestionId}, "Invented"); err != nil {
				return err
			}
			return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Phase: ptr("working"), ClearQuestion: true})
		}); err != nil {
			t.Fatal(err)
		}
		// Another run becomes the latest: the takeover does not cover the Problem any more, so it waits on the list.
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,directed_by,started_at,ended_at)
			VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,now(),now())`, newID(), project, taken.task, taken.session, testOwnerEmail)
		limitPassed(taken)
		pass()
		expect("a newer run", taken, 0, "new", "coordinator")

		// A question that an agent asks takes the place of Fleet's card. A card that an older version left behind ends in the
		// audit. The agent's question about a task stays its own through close, reopening and the hand-off.
		second, about, unowned := first, late, Problem{Cause: taskRecoveryCause(old.task, "missing_result"), ProjectID: project, Text: "Again", Data: doc{"taskId": old.task, "executionId": old.run}}
		full := Problem{Cause: cause, ProjectID: project, Text: "Again", Rule: diskCapacityRule, Severity: contract.ProblemSeverityCritical}
		source, raised := "rules", full
		write := func(name string, change func(q *Request, p db.Problem) error) {
			t.Helper()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				p, err := q.db().ProblemGet(q.ctx(), about.problem)
				if err != nil {
					return err
				}
				return change(q, p)
			}); err != nil {
				t.Fatal(name, err)
			}
		}
		closeAndAudit := func(name string) {
			t.Helper()
			write(name, func(q *Request, _ db.Problem) error { return problemClose(q, raised.Cause) })
			if err := auditStaleLifecycleDecisions(e.ctx, e.app); err != nil {
				t.Fatal(name, err)
			}
		}
		reopen := func(name string) {
			t.Helper()
			write(name, func(q *Request, _ db.Problem) error {
				return problemRaise(q, source, raised)
			})
			limitPassed(about)
			pass()
		}
		cardState := func(name, id, want string) {
			t.Helper()
			var got string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM question WHERE id=$1", id).Scan(&got); err != nil || got != want {
				t.Errorf("%s: card %s, %v, want %s", name, got, err, want)
			}
		}
		ask := func(name string) (asked string) {
			t.Helper()
			write(name, func(q *Request, p db.Problem) error {
				reply, err := createProblemDecision(q, p, questionAsk{Kind: "operator_decision", Text: "Which way?", AskedBy: ptr("invented"), ProjectID: project,
					Data: jsonBytes(workStallDecision{ProblemID: p.ID, Problem: problemCode(p.Seq), Escalation: "only-you"}), DirectToOwner: true}, testOwnerEmail)
				asked = reply.QuestionId
				return err
			})
			return asked
		}
		// The row forgets each close, so the audit keeps one record of the close and one of the return.
		var recorded, grown string
		history := `SELECT coalesce(string_agg(concat_ws('/', a.field, a.previous->>0, a.value->>0, a.actor, a.payload->>'reason'), ' ' ORDER BY a.seq), '')
			FROM audit_log a JOIN problem p ON a.target='problem:P-' || p.seq WHERE p.id=$1 AND a.field IN ('open','close')`
		if err := e.ownerStore.pool.QueryRow(e.ctx, history, late.problem).Scan(&recorded); err != nil {
			t.Fatal("history", err)
		}
		closeAndAudit("closed")
		cardState("closed", second, "withdrawn")
		ended("closed", second)
		reopen("reopened")
		if err := e.ownerStore.pool.QueryRow(e.ctx, history, late.problem).Scan(&grown); err != nil ||
			strings.TrimSpace(strings.TrimPrefix(grown, recorded)) != "close/cleared/fleet open/cleared/back/fleet/Again" {
			t.Errorf("%s: history %q after %q, %v, want one close and one return", "history", grown, recorded, err)
		}
		// A run that only changed a Problem did change something: its verdict is not quiet.
		write("history", func(q *Request, p db.Problem) error {
			run := newID()
			if before, err := q.db().BotExecutionMutated(q.ctx(), run); err != nil || before {
				t.Errorf("%s: a run without changes: %v, %v", "history", before, err)
			}
			if _, err := q.tx.Exec(q.ctx(), "SELECT set_config('fleet.actor',$1,true)", "execution:"+run); err != nil {
				return err
			}
			if err := q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Work: ptr("Invented " + run)}); err != nil {
				return err
			}
			if after, err := q.db().BotExecutionMutated(q.ctx(), run); err != nil || !after {
				t.Errorf("%s: a run that changed a Problem: %v, %v, want a change", "history", after, err)
			}
			return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Work: &p.Work})
		})
		expect("reopened", late, 1, "escalated", "owner")
		second = card("reopened", true)
		// Closed by a version that kept the card.
		lifecycleSQL(t, e, "UPDATE problem SET state='closed',closed_at=now(),close_reason='cleared' WHERE id=$1", late.problem)
		if err := auditStaleLifecycleDecisions(e.ctx, e.app); err != nil {
			t.Fatal(err)
		}
		cardState("left behind", second, "withdrawn")
		reopen("reopened again")
		second = card("reopened again", true)
		if asked := ask("agent question"); asked == second || card("agent question", true) != asked {
			t.Errorf("the Problem does not link the agent's own question %s", asked)
		}
		cardState("agent question", second, "withdrawn")

		about, source, raised = old, "task-recovery", unowned
		for _, c := range []struct {
			name string
			end  string // how the agent's question ends
		}{{"question withdrawn", "withdrawn"}, {"question answered", "answered"}} {
			asked := ask(c.name)
			kept := func(name string) {
				t.Helper()
				var ok bool
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state='open' AND text='Which way?' AND holds_work AND options IS NULL FROM question WHERE id=$1", asked).Scan(&ok); err != nil || !ok {
					t.Errorf("%s: the agent's question changed, %v", name, err)
				}
			}
			for _, asker := range []string{"invented", "fleet"} { // Fleet: an agent's question that an older version took over in place
				lifecycleSQL(t, e, "UPDATE question SET asked_by=$2 WHERE id=$1", asked, asker)
				closeAndAudit(c.name)
				kept(c.name + ", closed")
				reopen(c.name)
				kept(c.name + ", reopened")
				expect(c.name+", reopened beside the question", old, 0, "escalated", "question")
				var linked string
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT coalesce(question_id,'') FROM problem WHERE id=$1", about.problem).Scan(&linked); err != nil || linked != asked {
					t.Errorf("%s: linked %q, %v, want %q", c.name, linked, err, asked)
				}
			}
			lifecycleSQL(t, e, "UPDATE question SET asked_by='invented' WHERE id=$1", asked)
			limitPassed(about)
			pass()
			expect(c.name+", still open", old, 0, "escalated", "question")
			// The question ends while the Problem stays open: the rule asks again, one limit later.
			write(c.name, func(q *Request, p db.Problem) error {
				if c.end == "withdrawn" {
					return questionsWithdrawReason(q, []string{asked}, "Invented")
				}
				row, err := q.db().TaskQuestionForAnswer(q.ctx(), asked)
				if err != nil {
					return err
				}
				if _, err := recordQuestionAnswer(q, row, "This way", testOwnerEmail); err != nil {
					return err
				}
				return q.db().ProblemUpdate(q.ctx(), db.ProblemUpdateParams{ID: p.ID, Phase: ptr("working")})
			})
			pass()
			var links int
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT count(*) FROM question WHERE state='open' AND data->>'problemId'=$1", about.problem).Scan(&links); err != nil || links != 0 {
				t.Errorf("%s: %d questions before the limit, %v", c.name, links, err)
			}
			limitPassed(about)
			lifecycleSQL(t, e, "ALTER TABLE question DISABLE TRIGGER USER")
			lifecycleSQL(t, e, "UPDATE question SET updated_at=now()-interval '40 minutes',answered_at=answered_at-interval '40 minutes' WHERE id=$1", asked)
			lifecycleSQL(t, e, "ALTER TABLE question ENABLE TRIGGER USER")
			pass()
			expect(c.name+", after the question ended", old, 0, "working", "coordinator")
		}

		// What the person who took the pull request over solves waits for nobody; a refusal, an unknown cause and another
		// change wait on the list. The production writers raise each Problem, so a cause without a recorded state is seen here.
		rows := add("task-recovery", "", "result")
		takeOver(rows)
		lifecycleSQL(t, e, "DELETE FROM problem WHERE id=$1", rows.problem)
		noHost, noClass := deliveryUnavailableRoute(deliveryOtherHost), deliveryUnavailableRoute(deliveryStrongerClass)
		const url = "https://github.com/invented/project/pull/7"
		type writer func(q *Request, tk db.Task, run *agentExecution) error
		retained := func(pr deliveryMergedPR) writer {
			return func(q *Request, tk db.Task, run *agentExecution) error {
				pr.Repo, pr.Branch, pr.HeadSHA = repo, branch, head
				_, _, err := decideDeliveredTask(q, time.Now(), tk, run, db.TaskDeliveryResult{TaskID: tk.ID, ProjectID: tk.ProjectID}, pr, db.TaskAcceptanceExecutionRow{ID: run.ID}, false)
				return err
			}
		}
		recovery := func(code deliveryRecoveryCode, reason, number string) writer {
			return func(q *Request, tk db.Task, run *agentExecution) error {
				target := deliveryRecoveryTarget{ref: contract.RepoRef{Provider: "github", Host: "github.com", Slug: repo},
					worker: db.DeliveryCIWorkersRow{Number: number, Branch: branch, Head: head, ExecutionID: run.ID}}
				return deliveryRecoveryProblemWith(q, tk, target, db.TaskAcceptanceExecutionRow{ID: run.ID, SessionID: &run.SessionID}, deliveryRecoveryObservation{head: head}, code, reason)
			}
		}
		stated := func(kind, reason string, state takenOverState) writer {
			return func(q *Request, tk db.Task, run *agentExecution) error {
				return takenOverTaskProblem(q, tk, run.ID, run.SessionID, reason, kind, takenOverWork{State: state})
			}
		}
		const draft = "The change is still a draft. Fleet has no remaining eligible recovery route"
		for _, c := range []struct {
			name     string
			write    writer
			refusals []string
			covered  bool
		}{
			{"failed checks", retained(deliveryMergedPR{Number: 7, URL: url, Stage: "pr_failed"}), nil, true},
			{"failed merge queue", retained(deliveryMergedPR{Number: 7, URL: url, Stage: "mq_failed"}), nil, true},
			{"ambiguous delivery", retained(deliveryMergedPR{Number: 6, URL: url, Stage: "ambiguous"}), nil, true},
			{"stale observation", retained(deliveryMergedPR{Number: 7, URL: url, Stage: "pr_ci"}), nil, true},
			{"failed checks, technical refusals", retained(deliveryMergedPR{Number: 7, URL: url, Stage: "pr_failed"}), []string{noHost, noClass}, true},
			{"failed checks, run budget refused", retained(deliveryMergedPR{Number: 7, URL: url, Stage: "pr_failed"}), []string{noHost, taskRunBudgetMessage(15)}, false},
			{"failed checks of another change", retained(deliveryMergedPR{Number: 6, URL: url, Stage: "pr_failed"}), nil, false},
			{"closed change", retained(deliveryMergedPR{Number: 7, URL: url, Stage: "closed"}), nil, false},
			{"unverified delivery", retained(deliveryMergedPR{Number: 7, URL: url, Stage: "invented"}), nil, false},
			{"idle pull request", stated("delivery", "Invented", takenOverIdle), nil, true},
			{"newer head blocked", stated("delivery", "Invented", takenOverHeadBlocked), nil, true},
			{"head unconfirmed", stated("delivery", "Invented", takenOverHeadUnconfirmed), nil, true},
			{"pending prerequisite", stated("missing_result", "Invented", takenOverPrerequisite), nil, true},
			{"failed run", stated("run_failed", "Invented", takenOverRunFailed), nil, true},
			{"lost run", stated("abandoned", "Invented", takenOverRunLost), nil, true},
			{"no recorded state", stated("missing_result", "Invented", ""), nil, false},
			{"task left waiting for an access grant", func(q *Request, tk db.Task, _ *agentExecution) error {
				return ownAwaitingRecoveryDeadEnd(q, tk.ID, "awaiting access grant")
			}, nil, false},
			{"unknown state", stated("missing_result", "Invented", "invented"), nil, false},
			{"decision pending", recovery(deliveryDecision, "Invented", "7"), nil, true},
			{"decision pending, unknown refusal", recovery(deliveryDecision, "Invented", "7"), []string{"Invented"}, false},
			{"decision pending on another change", recovery(deliveryDecision, "Invented", "6"), nil, false},
			{"no progress", recovery(deliveryExhausted, draft, "7"), nil, true},
			{"cancelled check", recovery(deliveryCheckCancelled, "Invented", "7"), nil, true},
			{"draft without a route", recovery(deliveryRoute, draft, "7"), []string{noHost, noClass, deliveryUnavailableRoute(deliveryOtherAgent)}, true},
			{"draft, review replan", recovery(deliveryRoute, draft, "7"), []string{errTaskWaitingReviewReplan.Msg}, true},
			{"no route, run budget", recovery(deliveryRoute, draft, "7"), []string{noHost, taskRunBudgetMessage(15)}, false},
			{"no route, access", recovery(deliveryRoute, draft, "7"), []string{noHost, "not granted: connection github lacks it"}, false},
			{"no route, empty refusal", recovery(deliveryRoute, draft, "7"), []string{""}, false},
			{"no route, nothing recorded", recovery(deliveryRoute, draft, "7"), nil, false},
			{"head not established", recovery(deliveryUnread, deliveryHeadUnknownReason, "7"), nil, true},
			{"forge timeout", recovery(deliveryUnread, "delivery_required_checks: provider-timeout", "7"), nil, true},
			{"forge 403", recovery(deliveryUnread, "delivery_required_checks: http-403", "7"), nil, false},
			{"forge timeout and missing grant", recovery(deliveryUnread, "delivery_required_checks: provider-timeout\nnot granted: connection github lacks it (connections_set_tools)", "7"), nil, false},
			{"custody", recovery(deliveryCustody, "Invented", "7"), nil, false},
			{"publishing authority", recovery(deliveryAuthority, "Invented", "7"), nil, false},
			{"merge veto", recovery(deliveryVeto, "Invented", "7"), nil, false},
			{"undelivered answer", recovery(deliveryReplyPending, "Invented", "7"), nil, false},
		} {
			lifecycleSQL(t, e, "DELETE FROM problem WHERE data->>'taskId'=$1", rows.task)
			lifecycleSQL(t, e, "DELETE FROM audit_log WHERE target='task:' || $1::text AND field='delivery-route-unavailable'", rows.task)
			lifecycleSQL(t, e, "UPDATE external_handoff SET observed_at=now() WHERE task_id=$1", rows.task)
			for i, reason := range c.refusals {
				lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,project_id,value) VALUES (gen_random_uuid()::text,'invented','task:' || $1::text,'delivery-route-unavailable',$2,$3)`,
					rows.task, project, jsonBytes(deliveryRecoveryRefusal{Change: "github:github.com/" + repo + "#7", Rung: deliveryRecoveryRung(i), Reason: reason}))
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH}, func(q *Request) error {
				tk, err := taskLoad(q, rows.task)
				if err != nil {
					return err
				}
				run, err := executionMaybe(q, rows.run)
				if err != nil {
					return err
				}
				if err := c.write(q, tk, run); err != nil {
					return err
				}
				raised, err := q.db().TaskRecoveryProblems(q.ctx(), rows.task)
				if err != nil {
					return err
				}
				if len(raised) != 1 {
					t.Errorf("%s: %d Problems, want 1", c.name, len(raised))
					return nil
				}
				p, err := q.db().ProblemGet(q.ctx(), raised[0].ID)
				if err != nil {
					return err
				}
				covered, err := takeoverCoversProblem(q, p, map[string]bool{rows.task: true})
				if err == nil && covered != c.covered {
					t.Errorf("%s: covered %v, want %v (%s)", c.name, covered, c.covered, p.Data)
				}
				return err
			}); err != nil {
				t.Fatal(c.name, err)
			}
		}

		// An old observation that GitHub no longer confirms does not cover.
		expired := add("task-recovery", "", "missing_result")
		takeOver(expired)
		lifecycleSQL(t, e, "UPDATE external_handoff SET observed_at=now()-interval '10 minutes' WHERE task_id=$1", expired.task)
		pass()
		expect("expired", expired, 0, "new", "coordinator")
	})

	// A person finished the change of a refused review outside Fleet; it is merged and installed at a head that Fleet neither
	// published nor reviewed. The waiting list must offer what a person can apply to its recovery Problem, and it applies.
	t.Run("finished outside", func(t *testing.T) {
		const project, host, repo, branch = "outside", "gitlab.ufobe.com", "gradus/cyprusbz", "fleet/outside"
		const url = "https://" + host + "/" + repo + "/-/merge_requests/7"
		if code, reply := e.callJSON(t, "POST", "/api/ops/project_create", doc{"id": project, "requestId": project, "content": doc{"contextFiles": []doc{{"path": "rules.md", "text": "Invented"}}, "settings": doc{
			"id": project, "name": "Invented", "contextFiles": []string{"rules.md"}, "integration": doc{"mode": "pr", "autoAccept": true},
			"repos": []doc{{"id": "main", "remote": "git@" + host + ":" + repo + ".git", "forge": "gitlab", "defaultBranch": "main"}}}}}, e.ownerHeaders()); code != 200 {
			t.Fatal(code, reply)
		}
		refused, head, merge := strings.Repeat("d", 40), strings.Repeat("e", 40), strings.Repeat("f", 40)
		const retry, complete = "problem_recover retry", "problem_recover complete_with_gap"
		at := func(minutes int) time.Time {
			return now.Add(time.Duration(minutes-180) * time.Minute).Truncate(time.Second)
		}
		for _, c := range []struct {
			name, change string // SQL before the read; $1 is the task
			later        string // SQL after it
			failed       bool   // the live check failed; otherwise it found no evidence
			options      []string
			answer       string
			state        string
		}{
			{name: "no evidence", options: []string{retry, complete}, answer: complete, state: "completed"},
			{name: "failed check", failed: true, options: []string{retry}, answer: retry},
			{name: "not merged", options: nil, change: `UPDATE task_delivery_result SET proof=proof || '{"stage":"pr_ci","mergedAt":"","deliveredAt":"","delivered":false}' WHERE task_id=$1`},
			{name: "another change is the result", options: []string{retry}, change: `UPDATE task SET result_destination='https://gitlab.ufobe.com/gradus/cyprusbz/-/merge_requests/8' WHERE id=$1`,
				later: `UPDATE task SET result_destination='` + url + `' WHERE id=$1`, answer: complete, state: "completed"},
			{name: "replan question withdrawn, not answered", options: []string{retry}, change: `UPDATE question SET state='withdrawn',answer=NULL,answered_by=NULL,answered_at=NULL WHERE task_id=$1`},
		} {
			task, sid, writer, verifier, problem := newID(), newID(), newID(), newID(), newID()
			pr := deliveryMergedPR{Number: 7, Repo: repo, URL: url, Branch: branch, HeadSHA: head, MergeSHA: merge, Stage: "installed", Delivered: true,
				MergedAt: at(60).Format(time.RFC3339), DeliveredAt: at(70).Format(time.RFC3339), GitLab: &gitLabInstallation{Policy: "p", Pipeline: 7}}
			lifecycleSQL(t, e, `INSERT INTO task(id,project_id,title,state,wait_reason,directed_by,result_destination,completion_requirements)
				VALUES($1,$2,$1,'waiting','awaiting recovery',$3,$4,'{"visualImpact":"nonvisual","liveCheck":"Open the page"}')`, task, project, testOwnerEmail, url)
			lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", sid, task, project, testOwnerEmail)
			key := deliveryCheckKey(task, "Open the page", pr)
			report := doc{"outcome": "failed", "summary": "Invented", "liveCheck": key}
			if !c.failed {
				report["liveCheckGap"] = "unavailable_evidence"
			}
			for _, run := range []struct {
				id       string
				from, to int
				data     doc
			}{{writer, 0, 20, doc{}}, {verifier, 80, 90, doc{"report": report}}} {
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,task_id,session_id,project_id,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,$6,$7,$8::text::jsonb)`, run.id, task, sid, project, testOwnerEmail, at(run.from), at(run.to), string(jsonBytes(run.data)))
			}
			for _, a := range []struct {
				target, field string
				minute        int
				value         any
			}{
				{"publishing:" + repo, "publish_draft", 10, doc{"provider": "gitlab", "host": host, "repo": repo, "number": 7, "branch": branch, "headSha": refused, "url": url, "state": "OPEN", "sourceExecutionId": writer}},
				{"task:" + task, "review-not-converging", 30, reviewConvergenceAudit{Action: "replan_pending", RequestedHead: refused, WriterExecutionID: writer, WriterSessionID: sid}},
				{"task:" + task, "review-replan-finish-outside", 40, doc{}},
			} {
				lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,$3,$4,$5,$6::text::jsonb)",
					newID(), a.target, a.field, project, at(a.minute), string(jsonBytes(a.value)))
			}
			lifecycleSQL(t, e, "INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3::text::jsonb,$4)", task, project,
				string(jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: true})), key)
			lifecycleSQL(t, e, "INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline) VALUES($1,$2,$3,$4,$5)", key, task, project, verifier, at(95))
			lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,asked_by,asked_at,state,answer,answered_by,answered_at,data)
				VALUES($1,'operator_decision',$2,$3,'Invented','fleet',$5,'answered',$6,$4,$5,'{"reviewConvergence":{}}')`, newID(), project, task, testOwnerEmail, at(40), reviewReplanFinishOutside)
			if c.change != "" {
				lifecycleSQL(t, e, c.change, task)
			}
			lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,phase,phase_at) VALUES ($1,$2,'task-recovery',$3,'Invented',$4,'new',now())`,
				problem, taskRecoveryCause(task, "delivery"), project, jsonBytes(doc{"taskId": task, "executionId": verifier}))
			options := func() []string {
				t.Helper()
				code, reply := e.callJSON(t, "POST", "/api/ops/problems_list", doc{"waiting": true, "projectId": project}, e.ownerHeaders())
				var list contract.ProblemsListReply
				if err := json.Unmarshal(jsonBytes(reply), &list); code != 200 || err != nil {
					t.Fatal(c.name, code, reply, err)
				}
				for _, row := range list.Problems {
					if row.Id == problem {
						return slices.DeleteFunc(row.Waiting.Actions, func(a string) bool { return !strings.HasPrefix(a, "problem_recover ") })
					}
				}
				t.Fatal(c.name, "the Problem is not on the list")
				return nil
			}
			if got := options(); !slices.Equal(got, c.options) {
				t.Errorf("%s: actions %q, want %q", c.name, got, c.options)
				continue
			}
			if c.later != "" { // another action becomes possible
				lifecycleSQL(t, e, c.later, task)
				if got := options(); !slices.Equal(got, []string{retry, complete}) {
					t.Errorf("%s: later actions %q", c.name, got)
				}
			}
			if c.answer == "" {
				continue
			}
			code, reply := e.callJSON(t, "POST", "/api/ops/problem_recover", doc{"id": problem, "action": strings.TrimPrefix(c.answer, "problem_recover "), "reason": "Invented"}, e.ownerHeaders())
			var state, problemState string
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT t.state,p.state FROM task t,problem p WHERE t.id=$1 AND p.id=$2", task, problem).Scan(&state, &problemState); err != nil {
				t.Fatal(c.name, err)
			}
			if code != 200 || problemState != "closed" || c.state != "" && state != c.state || c.state == "" && state == "completed" {
				t.Errorf("%s: answer %d %v, task %s, Problem %s", c.name, code, reply["message"], state, problemState)
			}
		}
	})

	t.Run("offered file", func(t *testing.T) {
		const merged, installed = "merged", "installed"
		head, merge := strings.Repeat("a", 40), strings.Repeat("b", 40)
		at := func(minutes int) time.Time {
			return now.Add(time.Duration(minutes-60) * time.Minute).Truncate(time.Second)
		}
		// The publisher stores the required file, a later turn of its conversation reports nothing, then the change merges.
		offer := func(name, stage, check string) (task, publisher, file string) {
			task, publisher, file = newID(), newID(), newID()
			sid, first, tail, verifier := newID(), newID(), newID(), newID()
			project, host, repo, url := "specq", "github.com", "taskqorg/specq", "https://github.com/taskqorg/specq/pull/59"
			pr := deliveryMergedPR{Number: 59, Branch: "fleet/" + sid, HeadSHA: head, MergeSHA: merge, Stage: stage, Delivered: true,
				MergedAt: at(20).Format(time.RFC3339), DeliveredAt: at(20).Format(time.RFC3339)}
			if stage == installed {
				project, host, repo, url = "cs", "gitlab.ufobe.com", "gradus/cyprusbz", "https://gitlab.ufobe.com/gradus/cyprusbz/-/merge_requests/59"
				pr.DeliveredAt, pr.GitLab = at(25).Format(time.RFC3339), &gitLabInstallation{Policy: "p", Pipeline: 7}
			}
			pr.Repo, pr.URL = repo, url
			requirements := doc{"visualImpact": "nonvisual"}
			if check != "" {
				requirements["liveCheck"] = check
			}
			lifecycleSQL(t, e, "INSERT INTO task(id,project_id,title,state,directed_by,completion_requirements) VALUES($1,$2,$3,'in_progress',$4,$5::text::jsonb)",
				task, project, name, testOwnerEmail, string(jsonBytes(requirements)))
			lifecycleSQL(t, e, "INSERT INTO session(id,task_id,project_id,directed_by) VALUES($1,$2,$3,$4)", sid, task, project, testOwnerEmail)
			run := func(id string, from, to int, data doc) {
				lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,task_id,session_id,project_id,directed_by,started_at,ended_at,data)
					VALUES($1,'agent_run','succeeded',$2,$3,$4,$5,$6,$7,$8::text::jsonb)`, id, task, sid, project, testOwnerEmail, at(from), at(to), string(jsonBytes(data)))
			}
			key := deliveryCheckKey(task, check, pr)
			run(first, 0, 1, doc{})
			run(publisher, 2, 10, doc{"report": doc{"outcome": "succeeded"}})
			run(tail, 11, 12, doc{})
			if check != "" {
				run(verifier, 30, 35, doc{"report": doc{"outcome": "succeeded", "liveCheck": key}})
				lifecycleSQL(t, e, "INSERT INTO task_delivery_verification(verification_key,task_id,project_id,execution_id,deadline) VALUES($1,$2,$3,$4,$5)", key, task, project, verifier, at(40))
			}
			lifecycleSQL(t, e, `INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,required,state)
				VALUES($1,$2,'prod','h',1,'text/plain','original.txt',$3,$4,true,'stored')`, file, project, publisher, task)
			for _, a := range []struct{ target, field string }{{"publishing:" + repo, "publish_draft"}, {"forge:" + repo, "code-review"}} {
				lifecycleSQL(t, e, "INSERT INTO audit_log(id,actor,target,field,project_id,at,value) VALUES($1,'invented',$2,$3,$4,$5,$6::text::jsonb)", newID(), a.target, a.field, project, at(9),
					string(jsonBytes(doc{"sourceExecutionId": publisher, "host": host, "repo": repo, "number": 59, "branch": pr.Branch, "headSha": head,
						"taskId": task, "sessionId": sid, "independent": true})))
			}
			lifecycleSQL(t, e, "INSERT INTO task_delivery_result(task_id,project_id,proof,verification_key) VALUES($1,$2,$3::text::jsonb,$4)", task, project,
				string(jsonBytes(deliverySnapPR{deliveryMergedPR: pr, SnapDelivered: true})), key)
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				ok, err := reconcileTaskDelivery(q, task, pr)
				if err == nil && !ok {
					err = fmt.Errorf("no offer")
				}
				return err
			}); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return task, publisher, file
		}
		_, _, foreign := offer("another task", merged, "")
		for _, c := range []struct {
			name, stage, check string
			change             string // SQL after the offer; $1 is the task
			ids                func(file string) []string
			want               int
		}{
			{name: "ends at the merge", stage: merged, want: 200},
			{name: "installed", stage: installed, want: 200},
			{name: "merged, with a site check", stage: merged, check: "Open the page", want: 200},
			{name: "installed, with a site check", stage: installed, check: "Open the page", want: 200},
			{name: "without the file", stage: merged, ids: func(string) []string { return []string{} }, want: 409},
			{name: "with a file of another task too", stage: merged, ids: func(f string) []string { return []string{f, foreign} }, want: 409},
			{name: "with a file of another run", stage: merged, want: 409, change: `UPDATE artifact SET execution_id=(SELECT id FROM execution WHERE task_id=$1 ORDER BY seq DESC LIMIT 1) WHERE task_id=$1`},
			{name: "file withdrawn", stage: merged, want: 409, change: `UPDATE artifact SET state='deleted',deleted_at=now() WHERE task_id=$1`},
			{name: "file replaced", stage: merged, want: 409, change: `WITH old AS (UPDATE artifact SET state='deleted',deleted_at=now() WHERE task_id=$1 RETURNING *)
				INSERT INTO artifact(id,project_id,scope,content_hash,size,media_type,name,execution_id,task_id,required,state)
				SELECT id||'-new',project_id,scope,'other',size,media_type,name,execution_id,task_id,true,'stored' FROM old`},
			{name: "an earlier required file refused after the offer", stage: installed, want: 409, change: `UPDATE execution SET data='{"requiredArtifacts":["lost.txt"],"refusedArtifacts":[{"name":"lost.txt","at":"2026-12-01T00:00:00Z"}]}'
				WHERE id=(SELECT id FROM execution WHERE task_id=$1 ORDER BY seq LIMIT 1)`},
			{name: "not delivered, whatever the offer says", stage: merged, want: 409, change: `WITH offer AS (UPDATE task SET delivered_result=jsonb_set(delivered_result,'{delivery,delivered}','true') WHERE id=$1)
				UPDATE task_delivery_result SET proof=jsonb_set(proof,'{delivered}','false') WHERE task_id=$1`},
			{name: "another change delivered", stage: merged, want: 409, change: `UPDATE task_delivery_result SET proof=jsonb_set(proof,'{headSha}',to_jsonb(repeat('c',40))) WHERE task_id=$1`},
		} {
			task, publisher, file := offer(c.name, c.stage, c.check)
			var result, run string
			var files []string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT delivered_result->>'resultId',delivered_result->>'executionId',
				ARRAY(SELECT jsonb_array_elements_text(delivered_result->'artifactIds')) FROM task WHERE id=$1`, task).Scan(&result, &run, &files); err != nil || run != publisher || len(files) != 1 || files[0] != file {
				t.Fatalf("%s: offered run %s and files %v, %v; want %s and %s", c.name, run, files, err, publisher, file)
			}
			if c.change != "" {
				lifecycleSQL(t, e, c.change, task)
			}
			body := doc{"taskId": task, "resultId": result}
			if c.ids != nil {
				body["artifactIds"] = c.ids(file)
			}
			code, reply := e.callJSON(t, "POST", "/api/ops/task_accept", body, e.ownerHeaders())
			var accepted bool
			if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT accepted_at IS NOT NULL AND accepted_artifact_ids=ARRAY[$2::text] FROM task WHERE id=$1", task, file).Scan(&accepted); err != nil {
				t.Fatal(err)
			}
			if code != c.want || accepted != (c.want == 200) {
				t.Errorf("%s: answer %d %v, accepted %v, want %d", c.name, code, reply["message"], accepted, c.want)
			}
		}
	})
}
