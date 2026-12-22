package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fleet/contract"
	"fleet/coordinator/db"
)

// The query before P-4078 / T-FLT-1199: every publishing audit row was read once per linked execution (14.6 s on
// 17k rows in production). Kept as the reference the indexed query must agree with.
const oldThreadPublishingResults = `WITH observations AS (
  SELECT p.id, p.seq, p.project_id, p.value,
    p.value->>'sourceExecutionId' AS source_id,
    jsonb_build_array(p.value->>'provider', lower(p.value->>'host'),
      lower(p.value->>'repo'), p.value->'number') AS request_key
  FROM audit_log p
  WHERE split_part(p.target, ':', 1)='publishing'
    AND jsonb_typeof(p.value->'number')='number' AND p.value->'number' > '0'::jsonb
    AND coalesce(p.value->>'error','')=''
    AND p.project_id IN (SELECT e.project_id FROM execution e WHERE e.id=ANY($2::text[]))
), linked AS (
  SELECT DISTINCT ON (e.id) e.id AS execution_id, p.project_id, p.request_key
  FROM execution e JOIN observations p ON p.project_id=e.project_id AND p.source_id=e.id
  WHERE e.id=ANY($2::text[])
  ORDER BY e.id, p.seq DESC
)
SELECT l.execution_id, p.value FROM linked l
CROSS JOIN LATERAL (
  SELECT x.value FROM observations x
  WHERE x.project_id=l.project_id AND x.request_key=l.request_key
  ORDER BY x.seq DESC LIMIT 1
) p
WHERE cardinality($1::text[])=0 OR EXISTS (
  SELECT 1 FROM observations c WHERE c.id=ANY($1::text[])
    AND c.project_id=l.project_id AND c.request_key=l.request_key
);`

// Production-sized publishing history: 17k audit rows over 600 acceptance executions, as a questions_list of every
// acceptance question reads them. The reply must equal the reference query's and fit the inbox read budget.
func TestThreadPublishingResultsAtProductionSize(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state)
		SELECT 'pr-exec-' || i, (ARRAY['hello-world','specq','hello-world'])[1 + i % 3], 'agent_run', 'succeeded'
		FROM generate_series(1, 2100) i`)
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, target, field, value, actor, project_id)
		SELECT 'pr-audit-' || i, 'publishing:o/r' || (i % 200), 'status',
		 jsonb_build_object('provider','github','host','GitHub.com','repo','o/R' || (i % 200),'number', 1 + i % 200,
		  'sourceExecutionId','pr-exec-' || (1 + (i % 2100)), 'state','open') ||
		 CASE WHEN i % 13 = 0 THEN '{"error":"invented"}'::jsonb ELSE '{}'::jsonb END,
		 'invented', (ARRAY['hello-world','specq','hello-world'])[1 + (1 + (i % 2100)) % 3]
		FROM generate_series(1, 17000) i`)
	// Request identities the coarse key puts in one bucket but the old query kept apart (and one it merged): a missing
	// host against an empty one, a missing provider, and the number 7 against 7.0.
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, target, field, value, actor, project_id)
		SELECT 'pr-edge-' || n, 'publishing:o/edge', 'status', v::jsonb, 'invented', 'hello-world'
		FROM (VALUES
		 (1, '{"provider":"github","host":"","repo":"o/edge","number":7,"sourceExecutionId":"pr-exec-3","state":"first"}'),
		 (2, '{"provider":"github","repo":"o/edge","number":7,"sourceExecutionId":"pr-exec-6","state":"missing host, newer"}'),
		 (3, '{"host":"github.com","repo":"o/edge","number":7,"sourceExecutionId":"pr-exec-9","state":"missing provider"}'),
		 (4, '{"provider":"github","host":"github.com","repo":"o/edge","number":7,"sourceExecutionId":"pr-exec-12","state":"seven"}'),
		 (5, '{"provider":"github","host":"github.com","repo":"o/edge","number":7.0,"sourceExecutionId":"pr-exec-15","state":"seven point zero, newer"}')
		) AS t(n, v) ORDER BY n`)
	lifecycleSQL(t, e, `UPDATE execution SET project_id='hello-world' WHERE id IN ('pr-exec-3','pr-exec-6','pr-exec-9','pr-exec-12','pr-exec-15')`)
	lifecycleSQL(t, e, `INSERT INTO question (id, project_id, kind, state, text, asked_by, addressed_to, execution_id, data, options)
		SELECT 'pr-acc-' || i, 'hello-world', 'acceptance', (CASE WHEN i % 2 = 0 THEN 'answered' ELSE 'withdrawn' END)::question_state,
		 'Invented', 'fleet', 'owner@trial.test', 'pr-exec-' || i, '{}', '["Accept","Rework"]'
		FROM generate_series(1, 600) i`)
	lifecycleSQL(t, e, `ANALYZE audit_log, execution, question`)
	ids := make([]string, 0, 600)
	for i := 1; i <= 600; i++ {
		ids = append(ids, fmt.Sprintf("pr-exec-%d", i))
	}
	read := func(q *Request, sql string, changed []string) (map[string]string, error) {
		rows, err := q.tx.Query(q.ctx(), sql, changed, ids)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var id string
			var v []byte
			if err := rows.Scan(&id, &v); err != nil {
				return nil, err
			}
			out[id] = string(v)
		}
		return out, rows.Err()
	}
	q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	err := e.appStore.Read(e.ctx, q, func(q *Request) error {
		for _, changed := range [][]string{{}, {"pr-audit-17", "pr-audit-9999"}} {
			want, err := read(q, oldThreadPublishingResults, changed)
			if err != nil {
				return err
			}
			rs, err := db.New(q.tx).ThreadPublishingResults(q.ctx(), db.ThreadPublishingResultsParams{Ids: ids, Changed: changed})
			if err != nil {
				return err
			}
			got := map[string]string{}
			for _, r := range rs {
				got[r.ExecutionID] = string(r.Value)
			}
			if len(got) == 0 || len(got) != len(want) {
				t.Fatalf("changed=%v: %d rows, reference %d", changed, len(got), len(want))
			}
			for id, v := range want {
				if got[id] != v {
					t.Fatalf("changed=%v: %s = %s, reference %s", changed, id, got[id], v)
				}
			}
		}
		var samples []time.Duration
		for range 20 {
			start := time.Now()
			if _, err := db.New(q.tx).ThreadPublishingResults(q.ctx(), db.ThreadPublishingResultsParams{Ids: ids, Changed: []string{}}); err != nil {
				return err
			}
			samples = append(samples, time.Since(start))
		}
		slices.Sort(samples)
		t.Logf("new query p95 %s over %d calls", samples[19], len(samples))
		if samples[19] > 100*time.Millisecond {
			t.Errorf("ThreadPublishingResults p95 %s exceeds the 100 ms inbox read budget", samples[19])
		}
		start := time.Now()
		if _, err := read(q, oldThreadPublishingResults, []string{}); err != nil {
			return err
		}
		t.Logf("reference query %s", time.Since(start))
		rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
		if _, err := db.New(rec).ThreadPublishingResults(q.ctx(), db.ThreadPublishingResultsParams{Ids: ids, Changed: []string{}}); err != nil {
			return err
		}
		rows, err := q.tx.Query(q.ctx(), "EXPLAIN "+rec.order[0], []string{}, ids)
		if err != nil {
			return err
		}
		defer rows.Close()
		var plan []string
		for rows.Next() {
			var l string
			rows.Scan(&l)
			plan = append(plan, l)
		}
		if p := strings.Join(plan, "\n"); strings.Contains(p, "Seq Scan on audit_log") {
			t.Errorf("publishing results are not read through an index:\n%s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The whole questions_list operation, as the inbox budget measures it: the question read, acceptance contexts for 600
// acceptance questions, answer receipts and encoding, under RLS on the same production-sized history.
func TestQuestionsListAtProductionSize(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state)
		SELECT 'pr-exec-' || i, (ARRAY['hello-world','specq','hello-world'])[1 + i % 3], 'agent_run', 'succeeded'
		FROM generate_series(1, 2100) i`)
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, target, field, value, actor, project_id)
		SELECT 'pr-audit-' || i, 'publishing:o/r' || (i % 200), 'status',
		 jsonb_build_object('provider','github','host','github.com','repo','o/r' || (i % 200),'number', 1 + i % 200,
		  'sourceExecutionId','pr-exec-' || (1 + (i % 2100)), 'state','open'),
		 'invented', (ARRAY['hello-world','specq','hello-world'])[1 + (1 + (i % 2100)) % 3]
		FROM generate_series(1, 17000) i`)
	lifecycleSQL(t, e, `INSERT INTO question (id, project_id, kind, state, text, asked_by, addressed_to, execution_id, data, options)
		SELECT 'pr-acc-' || i, (ARRAY['hello-world','specq','hello-world'])[1 + i % 3], 'acceptance',
		 (CASE WHEN i % 2 = 0 THEN 'answered' ELSE 'withdrawn' END)::question_state,
		 'Invented', 'fleet', 'owner@trial.test', 'pr-exec-' || i, '{}', '["Accept","Rework"]'
		FROM generate_series(1, 600) i`)
	lifecycleSQL(t, e, `INSERT INTO question (id, project_id, kind, state, text, asked_by, addressed_to, data, options)
		SELECT 'pr-plain-' || i, 'hello-world', 'operator_decision', (CASE WHEN i <= 1600 THEN 'answered' ELSE 'withdrawn' END)::question_state,
		 'Invented', 'fleet', 'owner@trial.test', '{}', '["Yes"]'
		FROM generate_series(1, 4250) i`)
	// Production history: about 1.9k answered, 2.7k withdrawn and 612 acceptance questions. It holds at most six open questions at once (48 h of history); each is a work-stall card whose
	// eligibility runs its per-card reads on every unfiltered list.
	const project = "specq"
	bot := newID()
	e.opInto(t, "bot_settings_save", doc{"botId": bot, "projectId": project, "baseRevision": 0, "settings": doc{
		"name": "Synthetic Problems duty", "purpose": "fixture", "profileId": "pm", "instructions": "fixture", "soul": "fixture",
		"duty": doc{"problems": doc{"projects": []string{project}}},
	}}, e.ownerHeaders(), &doc{})
	choices := []string{"Retry task", "Diagnose and fix the cause", "Cancel task"}
	for i := 0; i < 6; i++ {
		task, sessionID, run := newID(), newID(), newID()
		lifecycleTask(t, e, task, sessionID, run, "failed")
		lifecycleSQL(t, e, `UPDATE task SET project_id=$2,state='waiting',wait_reason=$3 WHERE id=$1`, task, project, awaitingRecovery)
		lifecycleSQL(t, e, `UPDATE session SET project_id=$2 WHERE id=$1`, sessionID, project)
		lifecycleSQL(t, e, `UPDATE execution SET project_id=$2,ended_at=now()-interval '15 minutes' WHERE id=$1`, run, project)
		key := workStallKey{TaskID: task, ExecutionID: run, Kind: "blocked", Blocker: "failed", State: "waiting", WaitReason: awaitingRecovery}
		card, problem := newID(), newID()
		lifecycleSQL(t, e, `INSERT INTO problem(id,cause,source,project_id,text,data,stall_since,stall_stage,owner_bot_id)
			VALUES($1,$2,'task-recovery',$3,'Synthetic blocked run',$4,now()-interval '10 minutes','owner',$5)`,
			problem, taskRecoveryCause(task, "run_failed"), project,
			jsonBytes(workStallEvidence{TaskID: task, ExecutionID: run, Kind: "blocked", Blocker: "failed", Key: &key}), bot)
		decision := workStallDecision{ProblemID: problem, StallEscalation: true, Escalation: "work-stall", Key: &key, Actions: []string{"retry", "diagnose", "cancel"}}
		lifecycleSQL(t, e, `INSERT INTO question(id,project_id,kind,text,asked_by,addressed_to,data,options)
			VALUES($1,$2,'operator_decision','Synthetic recovery','fleet',$3,$4,$5)`, card, project, testOwnerEmail, jsonBytes(decision), jsonBytes(choices))
		lifecycleSQL(t, e, `UPDATE problem SET question_id=$2 WHERE id=$1`, problem, card)
	}
	lifecycleSQL(t, e, `ANALYZE`)
	var all contract.QuestionsListReply
	e.opInto(t, "questions_list", map[string]any{}, e.ownerHeaders(), &all)
	open := 0
	for _, q := range all.Questions {
		if q.State == "open" && deref(q.AnswerEligibility) == "eligible" {
			open++
		}
	}
	if len(all.Questions) < 4800 || open != 6 {
		t.Fatalf("expected 6 eligible open cards among the seeded list, got %d of %d", open, len(all.Questions))
	}
	// The shape, not the clock (T-FLT-1239: the 100 ms budget measured 150 ms on CI runners): the plans as the app
	// runs them, under RLS. Only the list read itself scans question; the publishing history and the executions are
	// read through their indexes, and no statement runs once per listed question.
	var explained contract.DbExplainReply
	e.opInto(t, "db_explain", map[string]any{"view": "questions_list"}, e.ownerHeaders(), &explained)
	if len(explained.Statements) == 0 || len(explained.Statements) == dbExplainMax {
		t.Fatalf("explained %d statements: none, or more than db_explain covers", len(explained.Statements))
	}
	publishing := 0
	for _, st := range explained.Statements {
		if st.Error != nil {
			t.Fatalf("%s\n%s", *st.Error, st.Sql)
		}
		for _, b := range []string{"Seq Scan on audit_log ", "Seq Scan on execution "} {
			if strings.Contains(st.Plan, b) {
				t.Errorf("plan reads %q:\n%s\n%s", b, st.Sql, st.Plan)
			}
		}
		// question is the list itself: TaskQuestions reads it whole, and the acceptance and receipt reads take the
		// listed rows back by id in one batch (600 and 1.9k of 4.9k rows here). For those two the planner may choose
		// one scan over the pkey bitmap (PostgreSQL on CI does, 17 locally does not, T-FLT-1239); that costs one pass
		// per list, as TaskQuestions does. A scan of question repeated inside a loop, or in any other statement, is
		// a read per question and fails.
		batch := strings.Contains(st.Sql, "name: TaskAcceptanceContext ") || strings.Contains(st.Sql, "name: QuestionAnswerReceipts ")
		for _, line := range strings.Split(st.Plan, "\n") {
			if !strings.Contains(line, "Seq Scan on question ") || strings.Contains(st.Sql, "name: TaskQuestions ") {
				continue
			}
			if !batch || st.Calls != 1 || !strings.Contains(line, " loops=1)") {
				t.Errorf("plan reads question per question:\n%s\n%s", st.Sql, st.Plan)
			}
		}
		// Per eligible open card at most (six here), never per listed question.
		if st.Calls > 50 {
			t.Errorf("statement runs %d times in one list of %d questions:\n%s", st.Calls, len(all.Questions), st.Sql)
		}
		if strings.Contains(st.Sql, "name: ThreadPublishingResults ") {
			publishing++
			if st.Calls != 1 {
				t.Errorf("the publishing results are read %d times in one list, want once", st.Calls)
			}
			for _, index := range []string{"audit_log_publishing_observed_source", "audit_log_publishing_request"} {
				if !strings.Contains(st.Plan, " "+index+" ") {
					t.Errorf("the publishing results do not use %s:\n%s", index, st.Plan)
				}
			}
		}
	}
	if publishing != 1 {
		t.Fatalf("explained %d publishing result reads, want one for the whole list", publishing)
	}
	// Timing only as a ceiling against an order-of-magnitude regression; the 100 ms budget is production's alert.
	p95, err := serverTimingP95(e.server.Config.Handler, e.ownerHeaders(), "questions_list", map[string]any{}, 100)
	t.Logf("questions_list over %d questions: server p95 %s", len(all.Questions), p95)
	if err != nil {
		t.Fatal(err)
	}
	if p95 > time.Second {
		t.Errorf("questions_list server p95 %s exceeds the 1 s ceiling", p95)
	}
}

// Startup runs the migration with a 20 s statement limit on the production-sized audit table (61k rows).
func TestPublishingRequestMigrationOnProductionSizedAuditLog(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `CREATE TABLE audit_log_probe (LIKE audit_log INCLUDING DEFAULTS)`)
	lifecycleSQL(t, e, `ALTER TABLE audit_log_probe DROP COLUMN publishing_observed_source_key, DROP COLUMN publishing_request_key,
		DROP COLUMN publishing_receipt_source_key, DROP COLUMN publishing_target, DROP COLUMN publishing_number`)
	lifecycleSQL(t, e, `INSERT INTO audit_log_probe (id, target, field, value, actor, project_id)
		SELECT 'probe-' || i, 'publishing:o/r' || (i % 200), 'status',
		 jsonb_build_object('provider','github','host','github.com','repo','o/r' || (i % 200),'number', 1 + i % 200,
		  'sourceExecutionId','x-' || i, 'filler', repeat('x', 800)), 'invented', 'hello-world'
		FROM generate_series(1, 61000) i`)
	start := time.Now()
	lifecycleSQL(t, e, `ALTER TABLE audit_log_probe
		ADD COLUMN publishing_observed_source_key text GENERATED ALWAYS AS (CASE WHEN target LIKE 'publishing:%' AND coalesce(value->>'error','')=''
		 AND jsonb_typeof(value->'number')='number' AND value->'number' > '0'::jsonb THEN md5(coalesce(value->>'sourceExecutionId','')) END) STORED,
		ADD COLUMN publishing_request_key text GENERATED ALWAYS AS (CASE WHEN target LIKE 'publishing:%' AND coalesce(value->>'error','')=''
		 AND jsonb_typeof(value->'number')='number' AND value->'number' > '0'::jsonb THEN md5(coalesce(value->>'provider','') || E'\x1f' ||
		 lower(coalesce(value->>'host','')) || E'\x1f' || lower(coalesce(value->>'repo','')) || E'\x1f' || trim_scale((value->>'number')::numeric)::text) END) STORED`)
	lifecycleSQL(t, e, `CREATE INDEX ON audit_log_probe (publishing_observed_source_key, project_id, seq DESC) WHERE publishing_observed_source_key IS NOT NULL`)
	lifecycleSQL(t, e, `CREATE INDEX ON audit_log_probe (project_id, publishing_request_key, seq DESC) WHERE publishing_request_key IS NOT NULL`)
	took := time.Since(start)
	t.Logf("columns and both indexes on 61k audit rows: %s", took)
	if took > 20*time.Second {
		t.Errorf("migration needs %s, over the 20 s startup statement limit", took)
	}
}

// questionsShapeScale divides the production row counts of the artifact, question, wake and message seed below (two
// in five plain questions answered, as in production); the plans asserted hold at a tenth of production.
const questionsShapeScale = 10

// questions_list's per-question reads keep their index plans at the production shape (P-4078 after #2434, 504 at 21 s):
// acceptance questions on tasks naming their result artifacts among many artifacts (half outside tasks), and answered
// questions with reply wakes, messages and queued messages. In production the acceptance read took 16 s and the answer
// receipts 46 s under RLS: an expression of the question row in a join condition is not leakproof, and the artifact
// condition matched every stored task-less artifact, so each scanned its table once per question. The assertion is
// the plan of each read (db_explain runs questions_list itself), not the wall time of one machine.
func TestQuestionsListReadsAtProductionShape(t *testing.T) {
	e := openTestCoordinator(t, false)
	n := func(rows int) string { return strconv.Itoa(rows / questionsShapeScale) }
	// Per-row change notifications and task_derived refreshes of thousands of seeded rows cost seconds; the seed runs
	// without them and refreshes task_derived once per task after it (the reads under test listen to no change).
	changeTriggers := [][2]string{{"task", "task_change"}, {"task", "task_derived_project"}, {"session", "session_change"},
		{"execution", "execution_change"}, {"execution", "execution_derived"}, {"question", "question_change"},
		{"question", "question_derived"}, {"task_derived", "task_derived_change"}}
	for _, tr := range changeTriggers {
		lifecycleSQL(t, e, `ALTER TABLE `+tr[0]+` DISABLE TRIGGER `+tr[1])
	}
	projects := `(ARRAY['hello-world','specq','hello-world'])[1 + i % 3]`
	lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state)
		SELECT 'ps-task-' || i, `+projects+`, 'Invented', 'completed' FROM generate_series(1, 600) i`)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, task_id)
		SELECT 'ps-sess-' || i, `+projects+`, 'ps-task-' || i FROM generate_series(1, 600) i`)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, task_id, kind, state)
		SELECT 'ps-exec-' || i, `+projects+`, 'ps-task-' || i, 'agent_run', 'succeeded' FROM generate_series(1, 600) i`)
	// Bulk seed without the per-row code and change triggers; the reads under test use none.
	for _, table := range []string{"artifact", "task_wake", "message", "queued_message"} {
		lifecycleSQL(t, e, `ALTER TABLE `+table+` DISABLE TRIGGER USER`)
	}
	lifecycleSQL(t, e, `INSERT INTO artifact (id, project_id, execution_id, task_id, name, scope, state, role, content_hash, media_type, size, summary)
		SELECT 'ps-art-' || i, `+projects+`,
		 CASE WHEN i % 2 = 0 THEN 'ps-exec-' || (1 + i % 600) END, CASE WHEN i % 2 = 0 THEN 'ps-task-' || (1 + i % 600) END,
		 'result.txt', 'prod', CASE WHEN i % 10 = 0 THEN 'deleted' ELSE 'stored' END, 'original', md5(i::text), 'text/plain', 1,
		 CASE WHEN i % 7 = 0 THEN 'Invented summary' ELSE '' END
		FROM generate_series(1, `+n(190000)+`) i`)
	// Each acceptance question names ten artifacts; for odd i they belong to its task and run.
	lifecycleSQL(t, e, `INSERT INTO question (id, project_id, kind, state, text, asked_by, addressed_to, task_id, execution_id, data, options)
		SELECT 'ps-acc-' || i, `+projects+`, 'acceptance', (CASE WHEN i % 2 = 0 THEN 'answered' ELSE 'withdrawn' END)::question_state,
		 'Invented', 'fleet', 'owner@trial.test', 'ps-task-' || i, 'ps-exec-' || i,
		 jsonb_build_object('artifactIds', (SELECT jsonb_agg('ps-art-' || (i - 1 + 600 * k)) FROM generate_series(0, 9) k)),
		 '["Accept","Rework"]'
		FROM generate_series(1, 600) i`)
	lifecycleSQL(t, e, `INSERT INTO question (id, project_id, kind, state, text, asked_by, addressed_to, task_id, data, options)
		SELECT 'ps-plain-' || i, 'hello-world', 'operator_decision', (CASE WHEN i * 5 <= `+n(4000)+` * 2 THEN 'answered' ELSE 'withdrawn' END)::question_state,
		 'Invented', 'fleet', 'owner@trial.test', CASE WHEN i % 2 = 0 THEN 'ps-task-' || (1 + i % 600) END, '{}', '["Yes"]'
		FROM generate_series(1, `+n(4000)+`) i`)
	lifecycleSQL(t, e, `INSERT INTO task_wake (id, kind, source_id, task_id, project_id, disposition)
		SELECT CASE WHEN i * 5 <= `+n(4000)+` * 2 THEN 'reply:ps-plain-' || i ELSE 'task:ps-wake-' || i END, CASE WHEN i * 5 <= `+n(4000)+` * 2 THEN 'reply' ELSE 'task' END,
		 'ps-wake-' || i, 'ps-task-' || (1 + i % 600), 'hello-world', 'decision recorded'
		FROM generate_series(1, `+n(16000)+`) i`)
	lifecycleSQL(t, e, `INSERT INTO message (id, project_id, session_id, request_id, source, text)
		SELECT 'ps-msg-' || i, 'hello-world', 'ps-sess-' || (1 + i % 600),
		 CASE WHEN i % 5 = 0 THEN 'reply:ps-plain-' || (i / 5) ELSE 'ps-req-' || i END, CASE WHEN i % 5 = 0 THEN 'wake' ELSE 'owner' END, 'Invented'
		FROM generate_series(1, `+n(22000)+`) i`)
	lifecycleSQL(t, e, `INSERT INTO queued_message (id, project_id, session_id, request_id, source, text, state, sent_by)
		SELECT 'ps-qm-' || i, 'hello-world', 'ps-sess-' || (1 + i % 600),
		 CASE WHEN i % 3 = 0 THEN 'reply:ps-plain-' || (i / 3) ELSE 'ps-req-q-' || i END, CASE WHEN i % 3 = 0 THEN 'wake' ELSE 'owner' END,
		 'Invented', 'sent', 'owner@trial.test'
		FROM generate_series(1, `+n(6000)+`) i`)
	for _, table := range []string{"artifact", "task_wake", "message", "queued_message"} {
		lifecycleSQL(t, e, `ALTER TABLE `+table+` ENABLE TRIGGER USER`)
	}
	lifecycleSQL(t, e, `SELECT fleet_task_derived(id) FROM task WHERE id LIKE 'ps-task-%'`)
	for _, tr := range changeTriggers {
		lifecycleSQL(t, e, `ALTER TABLE `+tr[0]+` ENABLE TRIGGER `+tr[1])
	}
	lifecycleSQL(t, e, `ANALYZE task, task_derived, session, execution, artifact, question, task_wake, message, queued_message`)

	// The plans as the app runs them, under RLS: every per-question read goes through an index.
	var explained contract.DbExplainReply
	e.opInto(t, "db_explain", map[string]any{"view": "questions_list"}, e.ownerHeaders(), &explained)
	checked := 0
	for _, st := range explained.Statements {
		if !strings.Contains(st.Sql, "name: TaskAcceptanceContext ") && !strings.Contains(st.Sql, "name: QuestionAnswerReceipts ") {
			continue
		}
		checked++
		if st.Error != nil {
			t.Fatalf("%s", *st.Error)
		}
		// The acceptance read starts from the artifacts the question names (production planned the task and
		// execution conditions instead: a bitmap of every stored task-less artifact per question).
		if strings.Contains(st.Sql, "name: TaskAcceptanceContext ") && !strings.Contains(st.Plan, "Index Cond: (legacy_id = ANY ") {
			t.Errorf("the acceptance read does not look artifacts up by the question's artifactIds:\n%s", st.Plan)
		}
		for _, bad := range []string{"Seq Scan on artifact", "artifact_state", "Index Cond: (task_id IS NULL)", "Seq Scan on task_wake", "Seq Scan on message", "Seq Scan on queued_message"} {
			if strings.Contains(st.Plan, bad) {
				t.Errorf("plan reads %q per question:\n%s", bad, st.Plan)
			}
		}
	}
	if checked != 2 {
		t.Fatalf("explained %d of the acceptance and receipt reads", checked)
	}
}
