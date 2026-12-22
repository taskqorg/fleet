package main

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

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

// Publishing history in production's proportions (a tenth of its 17k audit rows and 600 acceptance executions), as a
// questions_list of every acceptance question reads it. ThreadPublishingResults must equal the reference query's reply
// and read the history through its two publishing indexes. Then the whole questions_list operation over that history:
// the question read, acceptance contexts, answer receipts and encoding, under RLS, with no statement once per listed
// question. Clock budgets are production's alert, not this test's.
func TestPublishingResultsAndQuestionsListPlans(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, kind, state)
		SELECT 'pr-exec-' || i, (ARRAY['hello-world','specq','hello-world'])[1 + i % 3], 'agent_run', 'succeeded'
		FROM generate_series(1, 210) i`)
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, target, field, value, actor, project_id)
		SELECT 'pr-audit-' || i, 'publishing:o/r' || (i % 20), 'status',
		 jsonb_build_object('provider','github','host','GitHub.com','repo','o/R' || (i % 20),'number', 1 + i % 20,
		  'sourceExecutionId','pr-exec-' || (1 + (i % 210)), 'state','open') ||
		 CASE WHEN i % 13 = 0 THEN '{"error":"invented"}'::jsonb ELSE '{}'::jsonb END,
		 'invented', (ARRAY['hello-world','specq','hello-world'])[1 + (1 + (i % 210)) % 3]
		FROM generate_series(1, 1700) i`)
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
		FROM generate_series(1, 60) i`)
	// Two runs of one task, one linked through its session: the newer change is the session run's.
	lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state) VALUES ('pr-task', 'hello-world', 'Invented', 'completed')`)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, task_id) VALUES ('pr-sess', 'hello-world', 'pr-task')`)
	lifecycleSQL(t, e, `UPDATE execution SET task_id = CASE WHEN id = 'pr-exec-18' THEN 'pr-task' END,
		session_id = CASE WHEN id = 'pr-exec-21' THEN 'pr-sess' END WHERE id IN ('pr-exec-18', 'pr-exec-21')`)
	lifecycleSQL(t, e, `INSERT INTO audit_log (id, target, field, value, actor, project_id, at)
		SELECT 'pr-published-' || n, 'publishing:o/r', 'publish_draft', jsonb_build_object('provider','github','repo','o/r','number',n,
		 'sourceExecutionId',source,'executionId','pr-host-job-' || n), 'invented', 'hello-world', now() + n * interval '1 minute'
		FROM (VALUES (1, 'pr-exec-18'), (2, 'pr-exec-21'), (3, 'pr-exec-24')) AS t(n, source)`)
	lifecycleSQL(t, e, `ANALYZE audit_log, execution, question`)
	ids := make([]string, 0, 60)
	for i := 1; i <= 60; i++ {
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
		if _, err := q.tx.Exec(q.ctx(), indexOnlyPlans); err != nil {
			return err
		}
		// The latest published change of a task scanned 175k executions and every publishing receipt (T-FLT-1199).
		latest := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
		pr, err := db.New(latest).TaskLatestPublishedPR(q.ctx(), "pr-task")
		if err != nil {
			return err
		}
		if pr.Number != 2 || pr.SourceExecutionID != "pr-exec-21" {
			t.Errorf("latest published change = #%d of %s, want #2 of pr-exec-21", pr.Number, pr.SourceExecutionID)
		}
		latestPlan, err := explainOne(q, latest.order[0], latest.by[latest.order[0]].args)
		if err != nil {
			return err
		}
		if scans := unboundScans(latestPlan); len(scans) != 0 || !strings.Contains(latestPlan, "Index Cond: (publishing_receipt_source_key = ") {
			t.Errorf("the latest published change is not read by task and source key (%v):\n%s", scans, latestPlan)
		}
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
		p := strings.Join(plan, "\n")
		if strings.Contains(p, "Seq Scan on audit_log") {
			t.Errorf("publishing results are not read through an index:\n%s", p)
		}
		for _, index := range []string{"audit_log_publishing_observed_source", "audit_log_publishing_request"} {
			if !strings.Contains(p, " "+index+" ") {
				t.Errorf("the publishing results do not use %s:\n%s", index, p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	lifecycleSQL(t, e, `INSERT INTO question (id, project_id, kind, state, text, asked_by, addressed_to, data, options)
		SELECT 'pr-plain-' || i, 'hello-world', 'operator_decision', (CASE WHEN i <= 160 THEN 'answered' ELSE 'withdrawn' END)::question_state,
		 'Invented', 'fleet', 'owner@trial.test', '{}', '["Yes"]'
		FROM generate_series(1, 425) i`)
	// Production history: about 1.9k answered, 2.7k withdrawn and 612 acceptance questions (a tenth here). It holds at most
	// six open questions at once (48 h of history); each is a work-stall card whose eligibility runs its per-card reads on
	// every unfiltered list.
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
	if len(all.Questions) < 485 || open != 6 {
		t.Fatalf("expected 6 eligible open cards among the seeded list, got %d of %d", open, len(all.Questions))
	}
	// The shape, not the clock (T-FLT-1239: the 100 ms budget measured 150 ms on CI runners): the plans as the app
	// runs them, under RLS. Only the list read itself scans question; the publishing history and the executions are
	// read through their indexes, and no statement runs once per listed question.
	explained := explainIndexed(t, e, "questions_list")
	if len(explained.Statements) == 0 || len(explained.Statements) == dbExplainMax {
		t.Fatalf("explained %d statements: none, or more than db_explain covers", len(explained.Statements))
	}
	publishing, openReads := 0, 0
	for _, st := range explained.Statements {
		if st.Error != nil {
			t.Fatalf("%s\n%s", *st.Error, st.Sql)
		}
		for _, scan := range unboundScans(st.Plan) {
			// With sequential scans off, a Seq Scan means no index serves the read at all; a full index scan once
			// per list is the small seed's cheapest plan, once per row is a read per question.
			if (scan.table == "audit_log" || scan.table == "execution") && (scan.seq || scan.loops > 1) {
				t.Errorf("plan reads %s whole (%d loops):\n%s\n%s", scan.table, scan.loops, st.Sql, st.Plan)
			}
		}
		// question is the list itself: TaskQuestions reads it whole, and the acceptance and receipt reads take the
		// listed rows back by id in one batch. For those two the planner may choose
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
		if strings.Contains(st.Sql, "name: TaskQuestionsByID ") {
			openReads += int(st.Calls)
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
	if openReads != 1 {
		t.Errorf("the open questions are read together %d times in one list, want once", openReads)
	}
	if publishing != 1 {
		t.Fatalf("explained %d publishing result reads, want one for the whole list", publishing)
	}
	// The receipt reads of the same audit table, after the reads above, which they would change.
	t.Run("receipt audit plans under RLS", func(t *testing.T) { checkPublishingReceiptAuditPlansUnderRLS(t, e) })
	t.Run("questions_list per-question reads at production shape", func(t *testing.T) { checkQuestionsListReadsAtProductionShape(t, e) })
}

// questions_list over the production shape behind its per-question reads (P-4078 after #2434, 504 at 21 s), in a smaller
// copy: 612 acceptance questions on tasks naming their result artifacts among 190k artifacts (half outside
// tasks), and 1.9k answered questions with reply wakes, messages and queued messages. In production the acceptance read took 16 s and
// the answer receipts 46 s under RLS: an expression of the question row in a join condition is not leakproof, and the
// artifact condition matched every stored task-less artifact, so each scanned its table once per question.
func checkQuestionsListReadsAtProductionShape(t *testing.T, e *testCoordEnv) {
	projects := `(ARRAY['hello-world','specq','hello-world'])[1 + i % 3]`
	lifecycleSQL(t, e, `INSERT INTO task (id, project_id, title, state)
		SELECT 'ps-task-' || i, `+projects+`, 'Invented', 'completed' FROM generate_series(1, 60) i`)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id, task_id)
		SELECT 'ps-sess-' || i, `+projects+`, 'ps-task-' || i FROM generate_series(1, 60) i`)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, task_id, kind, state)
		SELECT 'ps-exec-' || i, `+projects+`, 'ps-task-' || i, 'agent_run', 'succeeded' FROM generate_series(1, 60) i`)
	// Bulk seed without the per-row code and change triggers; the reads under test use none.
	lifecycleSQL(t, e, `ALTER TABLE artifact DISABLE TRIGGER USER`)
	lifecycleSQL(t, e, `INSERT INTO artifact (id, project_id, execution_id, task_id, name, scope, state, role, content_hash, media_type, size, summary)
		SELECT 'ps-art-' || i, `+projects+`,
		 CASE WHEN i % 2 = 0 THEN 'ps-exec-' || (1 + i % 60) END, CASE WHEN i % 2 = 0 THEN 'ps-task-' || (1 + i % 60) END,
		 'result.txt', 'prod', CASE WHEN i % 10 = 0 THEN 'deleted' ELSE 'stored' END, 'original', md5(i::text), 'text/plain', 1,
		 CASE WHEN i % 7 = 0 THEN 'Invented summary' ELSE '' END
		FROM generate_series(1, 3000) i`)
	lifecycleSQL(t, e, `ALTER TABLE artifact ENABLE TRIGGER USER`)
	// Each acceptance question names ten artifacts; for odd i they belong to its task and run.
	lifecycleSQL(t, e, `INSERT INTO question (id, project_id, kind, state, text, asked_by, addressed_to, task_id, execution_id, data, options)
		SELECT 'ps-acc-' || i, `+projects+`, 'acceptance', (CASE WHEN i % 2 = 0 THEN 'answered' ELSE 'withdrawn' END)::question_state,
		 'Invented', 'fleet', 'owner@trial.test', 'ps-task-' || i, 'ps-exec-' || i,
		 jsonb_build_object('artifactIds', (SELECT jsonb_agg('ps-art-' || (i - 1 + 60 * k)) FROM generate_series(0, 9) k)),
		 '["Accept","Rework"]'
		FROM generate_series(1, 60) i`)
	lifecycleSQL(t, e, `INSERT INTO question (id, project_id, kind, state, text, asked_by, addressed_to, task_id, data, options)
		SELECT 'ps-plain-' || i, 'hello-world', 'operator_decision', (CASE WHEN i <= 160 THEN 'answered' ELSE 'withdrawn' END)::question_state,
		 'Invented', 'fleet', 'owner@trial.test', CASE WHEN i % 2 = 0 THEN 'ps-task-' || (1 + i % 60) END, '{}', '["Yes"]'
		FROM generate_series(1, 400) i`)
	lifecycleSQL(t, e, `INSERT INTO task_wake (id, kind, source_id, task_id, project_id, disposition)
		SELECT CASE WHEN i <= 160 THEN 'reply:ps-plain-' || i ELSE 'task:ps-wake-' || i END, CASE WHEN i <= 160 THEN 'reply' ELSE 'task' END,
		 'ps-wake-' || i, 'ps-task-' || (1 + i % 60), 'hello-world', 'decision recorded'
		FROM generate_series(1, 400) i`)
	lifecycleSQL(t, e, `INSERT INTO message (id, project_id, session_id, request_id, source, text)
		SELECT 'ps-msg-' || i, 'hello-world', 'ps-sess-' || (1 + i % 60),
		 CASE WHEN i % 5 = 0 THEN 'reply:ps-plain-' || (i / 5) ELSE 'ps-req-' || i END, CASE WHEN i % 5 = 0 THEN 'wake' ELSE 'owner' END, 'Invented'
		FROM generate_series(1, 600) i`)
	lifecycleSQL(t, e, `INSERT INTO queued_message (id, project_id, session_id, request_id, source, text, state, sent_by)
		SELECT 'ps-qm-' || i, 'hello-world', 'ps-sess-' || (1 + i % 60),
		 CASE WHEN i % 3 = 0 THEN 'reply:ps-plain-' || (i / 3) ELSE 'ps-req-q-' || i END, CASE WHEN i % 3 = 0 THEN 'wake' ELSE 'owner' END,
		 'Invented', 'sent', 'owner@trial.test'
		FROM generate_series(1, 200) i`)
	lifecycleSQL(t, e, `ANALYZE`)

	var all contract.QuestionsListReply
	e.opInto(t, "questions_list", map[string]any{}, e.ownerHeaders(), &all)
	listed, summaries, delivered := 0, 0, 0
	for _, q := range all.Questions {
		if !strings.HasPrefix(q.Id, "ps-") {
			continue // seeded by the checks before this one
		}
		listed++
		if q.Acceptance != nil && deref(q.Acceptance.Summary) == "Invented summary" {
			summaries++
		}
		if q.AnswerDelivery != nil {
			delivered++
		}
	}
	if listed != 460 || summaries == 0 || delivered == 0 {
		t.Fatalf("seeded reads are not exercised: %d questions, %d summaries, %d receipts", listed, summaries, delivered)
	}
	// The plans as the app runs them, under RLS: every per-question read goes through an index.
	explained := explainIndexed(t, e, "questions_list")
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
		for _, bad := range []string{"artifact_state", "Index Cond: (task_id IS NULL)"} {
			if strings.Contains(st.Plan, bad) {
				t.Errorf("plan reads %q per question:\n%s", bad, st.Plan)
			}
		}
		// A scan repeated per question must look rows up by a condition. With sequential scans off, a read the
		// index cannot serve shows as a full index scan, not a Seq Scan (the P-4078 receipt read did).
		for _, scan := range unboundScans(st.Plan) {
			if scan.loops > 1 || (scan.seq && scan.table != "question") {
				t.Errorf("plan reads %s whole per question:\n%s", scan.table, st.Plan)
			}
		}
	}
	if checked != 2 {
		t.Fatalf("explained %d of the acceptance and receipt reads", checked)
	}
}

// indexOnlyPlans: the plan tests seed far fewer rows than production holds, where the planner may prefer a sequential scan
// that it would not choose at production size. With sequential scans disabled, a plan still shows one only where no
// index can serve the read (an unindexed expression, or a condition row-level security cannot push into the index,
// P-4078): the regression these tests guard. Which plan production's planner picks is its read-budget alert's to watch.
const indexOnlyPlans = "SET LOCAL enable_seqscan = off"

// explainIndexed: db_explain of view, as the owner, in one read transaction with indexOnlyPlans.
func explainIndexed(t *testing.T, e *testCoordEnv, view string) contract.DbExplainReply {
	t.Helper()
	var out contract.DbExplainReply
	q := scopedRequest(e.ctx, e.app, e.app.peopleSnapshot().person(testOwnerEmail))
	if err := e.appStore.Read(e.ctx, q, func(q *Request) error {
		if _, err := q.tx.Exec(q.ctx(), indexOnlyPlans); err != nil {
			return err
		}
		var err error
		out, err = dbExplain(q, &contract.DbExplainRequest{View: view})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

type unboundScan struct {
	table string
	seq   bool
	loops int
}

var planScan = regexp.MustCompile(`(Seq Scan|Bitmap Index Scan|Bitmap Heap Scan|Index Only Scan|Index Scan)(?: Backward)?(?: using \S+)? on (\S+).*loops=(\d+)\)`)

// unboundScans: the scans of an EXPLAIN ANALYZE plan that read their table without a condition the index serves:
// a Seq Scan, or an index scan with no Index Cond (a full index scan; for a Bitmap Index Scan the name is the index's).
// A Bitmap Heap Scan is bound by its Bitmap Index Scan children.
func unboundScans(plan string) []unboundScan {
	lines := strings.Split(plan, "\n")
	var out []unboundScan
	for i, line := range lines {
		m := planScan.FindStringSubmatch(line)
		if m == nil || m[1] == "Bitmap Heap Scan" {
			continue
		}
		bound := false
		if m[1] != "Seq Scan" {
			indent := len(line) - len(strings.TrimLeft(line, " "))
			for _, next := range lines[i+1:] {
				if strings.HasPrefix(strings.TrimSpace(next), "->") || len(next)-len(strings.TrimLeft(next, " ")) <= indent {
					break
				}
				if strings.Contains(next, "Index Cond:") {
					bound = true
					break
				}
			}
		}
		if !bound {
			loops, _ := strconv.Atoi(m[3])
			out = append(out, unboundScan{table: m[2], seq: m[1] == "Seq Scan", loops: loops})
		}
	}
	return out
}

// The Telegram watch reads under RLS. TelegramQuestionsToPush compared every question with every outbox card, once per
// open question (13.7M pairs each, over the 120 s statement limit): a card id computed from question.id is no index
// condition of a join under RLS. TelegramQuestionsEnded read every run per answered card.
func TestTelegramWatchReadPlans(t *testing.T) {
	e := openTestCoordinator(t, false)
	lifecycleSQL(t, e, `INSERT INTO session (id, project_id) SELECT 'tw-sess-' || i, 'hello-world' FROM generate_series(1, 5) i`)
	lifecycleSQL(t, e, `INSERT INTO execution (id, project_id, session_id, kind, state, started_at)
		SELECT 'tw-exec-' || i, 'hello-world', 'tw-sess-' || (1 + i % 5), 'agent_run', 'succeeded', clock_timestamp() FROM generate_series(1, 300) i`)
	lifecycleSQL(t, e, `INSERT INTO telegram_room (id, chat_id, kind, title) VALUES ('tw-room', -1, 'group', 'Invented')`)
	lifecycleSQL(t, e, `INSERT INTO telegram_work (id, room_id, session_id, title, created_by)
		SELECT 'tw-work-' || i, 'tw-room', 'tw-sess-' || i, 'Invented', 'owner@trial.test' FROM generate_series(1, 5) i`)
	// Questions 1 to 300 were sent and answered; 301 to 305 are open: 301 repeats the problem of 1.
	lifecycleSQL(t, e, `INSERT INTO question (id, project_id, session_id, kind, state, text, asked_by, data, options)
		SELECT 'tw-q-' || i, 'hello-world', 'tw-sess-' || (1 + i % 5), 'operator_decision',
		 (CASE WHEN i <= 300 THEN 'answered' ELSE 'open' END)::question_state, 'Invented', 'fleet',
		 '{"escalation":"only-you"}'::jsonb || CASE WHEN i <= 300 THEN jsonb_build_object('problemId', 'tw-p-' || i)
		  WHEN i = 301 THEN jsonb_build_object('problemId', 'tw-p-1') ELSE '{}' END, '["Yes"]'
		FROM generate_series(1, 305) i`)
	lifecycleSQL(t, e, `INSERT INTO telegram_outbox (id, chat_id, kind, text, state, telegram_message_id)
		SELECT CASE WHEN i % 2 = 0 THEN 'qp:tw-q-' || i ELSE 'qp:tw-q-' || i || ':resend' END, -1, 'text', 'Invented', 'sent', i FROM generate_series(1, 300) i`)
	lifecycleSQL(t, e, `INSERT INTO telegram_outbox (id, chat_id, kind, text, state, telegram_message_id)
		SELECT 'qlog:' || substr(o.id, 4), -1, 'edit', 'Invented · waiting: T-1', 'sent', o.telegram_message_id FROM telegram_outbox o WHERE o.id LIKE 'qp:tw-q-%'`)
	lifecycleSQL(t, e, `INSERT INTO message (id, project_id, session_id, execution_id, request_id, source, text)
		SELECT 'tw-msg-' || i, 'hello-world', 'tw-sess-' || (1 + i % 5), 'tw-exec-' || i,
		 CASE WHEN i <= 10 THEN 'reply:tw-q-' || i ELSE 'tw-req-' || i END, 'wake', 'Invented' FROM generate_series(1, 300) i`)
	lifecycleSQL(t, e, `ANALYZE`)

	if err := e.appStore.Read(e.ctx, nil, func(q *Request) error {
		if _, err := q.tx.Exec(q.ctx(), indexOnlyPlans); err != nil {
			return err
		}
		rec := &recordingTx{Tx: q.tx, by: map[string]*recordedStatement{}}
		push, err := db.New(rec).TelegramQuestionsToPush(q.ctx())
		if err != nil {
			return err
		}
		if len(push) != 4 || slices.ContainsFunc(push, func(r db.TelegramQuestionsToPushRow) bool { return r.ID == "tw-q-301" }) {
			t.Errorf("questions to push: %+v, want 302 to 305", push)
		}
		ended, err := db.New(rec).TelegramQuestionsEnded(q.ctx())
		if err != nil {
			return err
		}
		if len(ended) != 10 {
			t.Errorf("%d delivered answers to show, want 10", len(ended))
		}
		pushPlan, err := explainOne(q, rec.order[0], nil)
		if err != nil {
			return err
		}
		for _, m := range regexp.MustCompile(`Rows Removed by Join Filter: (\d+)`).FindAllStringSubmatch(pushPlan, -1) {
			if n, _ := strconv.Atoi(m[1]); n > 10000 {
				t.Errorf("questions and cards are compared pairwise (%d pairs):\n%s", n, pushPlan)
			}
		}
		endedPlan, err := explainOne(q, rec.order[1], nil)
		if err != nil {
			return err
		}
		if !regexp.MustCompile(`Index Cond: .*session_id = ANY`).MatchString(endedPlan) {
			t.Errorf("the reply of an answered card is not looked up by its sessions:\n%s", endedPlan)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
