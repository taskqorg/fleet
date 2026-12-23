package main

import (
	"strings"
	"testing"
	"time"

	"fleet/coordinator/db"
)

// Requirement: the rules that reclaim a lost run, stop a silent one and release a dependent task are SQL functions and
// queries (execution_offline_reclaimable, fleet_run_activity, task_result_ready, TaskDependencyCyclePath), and so is the
// proof that Fleet authorized a published head whose receipt was lost (AuditDraftHeadAuthorized). Risk: a run on a dead
// host is never reclaimed or is started twice, a working run is stopped as silent, a task starts before its predecessor
// has a result, or a rebase is refused to its owner or allowed over a head that is not the task's. The checks share one database, each with rows of its own.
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
}
