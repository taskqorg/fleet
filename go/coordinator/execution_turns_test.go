package main

import (
	"fmt"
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
// The 30-minute rule for a Problem with nobody able to act (ProblemsOwnerDue) asks the owner about a task that somebody
// has taken over outside Fleet, or never asks again when the takeover ends. Fleet starts an agent for that task by itself,
// loses or doubles the start it held back, or a forgotten takeover stops the task in silence.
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
				WHERE q.state='open' AND q.data->>'problemId'=p.id AND q.text LIKE '%had nobody able to act%') FROM problem p WHERE id=$1`, w.problem).
				Scan(&state, &gotPhase, &gotRung, &open); err != nil || state != "open" || open != cards || gotPhase != phase || gotRung != rung {
				t.Errorf("%s: Problem %s %s, rung %q, %d cards, %v; want open %s, %q, %d", name, state, gotPhase, gotRung, open, err, phase, rung, cards)
			}
		}

		taken := add("task-recovery", "", deliveryRecoveryCause)
		takeOver(taken)
		late := add("task-recovery", "", "missing_result") // its card is open when the takeover starts
		others := map[string]work{
			"nobody took the task over": add("task-recovery", "", "missing_result"),
			"run budget":                add("task-recovery", "", recoveryContinuationBlocked),
			"not a task Problem":        add("direct", "problem:invented", ""),
		}
		for name, w := range others {
			if name != "nobody took the task over" {
				takeOver(w)
			}
		}
		pass()
		// The owner reads the card in Telegram: a takeover ends that message, and only then a later card is announced again.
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
		expect("before the takeover", late, 1, "escalated", "owner")
		for name, w := range others {
			expect(name, w, 1, "escalated", "owner")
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

		takeOver(late)
		const product = "takeover-product-question"
		lifecycleSQL(t, e, `INSERT INTO question(id,kind,project_id,task_id,text,asked_by,state) VALUES ($1,'agent_question',$2,$3,'Which colour?','invented','open')`, product, project, late.task)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error { return withdrawTakenOverDeadlineCards(q, late.task) }); err != nil {
			t.Fatal(err)
		}
		expect("card open at the takeover", late, 0, "working", "takeover")
		ended("card open at the takeover", first)
		// A question that a conversation with a Telegram room asks about the same Problem is announced there as well.
		lifecycleSQL(t, e, `INSERT INTO telegram_room(id,chat_id,thread_id,kind,title,chat_title) VALUES ('taken-room',78,0,'group','Invented','Invented')`)
		lifecycleSQL(t, e, `INSERT INTO telegram_work(id,room_id,session_id,title,created_by) VALUES ('taken-work','taken-room',$1,'Invented',$2)`, late.session, testOwnerEmail)
		if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
			p, err := q.db().ProblemGet(q.ctx(), late.problem)
			if err != nil {
				return err
			}
			asked, err := createProblemDecision(q, p, questionAsk{Kind: "operator_decision", Text: "Invented?", AskedBy: ptr("invented"),
				ProjectID: project, SessionID: &late.session, Data: jsonBytes(workStallDecision{ProblemID: p.ID, Escalation: "only-you"}), DirectToOwner: true}, testOwnerEmail)
			if err != nil {
				return err
			}
			rows, err := q.db().TelegramQuestionsToPush(q.ctx())
			if err == nil && !slices.ContainsFunc(rows, func(row db.TelegramQuestionsToPushRow) bool { return row.ID == asked.QuestionId }) {
				t.Error("a room question after the takeover is not announced")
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
		var state string
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM question WHERE id=$1", product).Scan(&state); err != nil || state != "open" {
			t.Errorf("product question %q, %v, want open", state, err)
		}

		// The takeover ends, or another run becomes the latest: the rule asks again after one limit.
		lifecycleSQL(t, e, "UPDATE external_handoff SET active=false,generation=2 WHERE task_id=$1", late.task)
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,observation,project_id,task_id,session_id,directed_by,started_at,ended_at)
			VALUES ($1,'agent_run','succeeded','confirmed',$2,$3,$4,$5,now(),now())`, newID(), project, taken.task, taken.session, testOwnerEmail)
		limitPassed(late)
		limitPassed(taken)
		pass()
		expect("takeover ended", late, 1, "escalated", "owner")
		second := card("takeover ended", true)
		// Another takeover ends the second card, and its return is one more message. A card withdrawn for any other
		// reason still counts as announced.
		for _, again := range []struct {
			name, kind string
			announced  bool
		}{{"second takeover ended", takeoverWithdrawal, true}, {"another withdrawal", "", false}} {
			if again.kind != "" {
				lifecycleSQL(t, e, "UPDATE external_handoff SET active=true,generation=1,observed_at=now() WHERE task_id=$1", late.task)
			}
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL}, func(q *Request) error {
				if again.kind == "" {
					return withdrawLifecycleDecision(q, second, ptr(project), "Invented")
				}
				return withdrawTakenOverDeadlineCards(q, late.task)
			}); err != nil {
				t.Fatal(again.name, err)
			}
			ended(again.name, second)
			pass()
			if again.kind != "" {
				expect(again.name+", before the limit", late, 0, "working", "takeover")
			}
			lifecycleSQL(t, e, "UPDATE external_handoff SET active=false,generation=2 WHERE task_id=$1", late.task)
			lifecycleSQL(t, e, "UPDATE problem SET phase='working',question_id=NULL WHERE id=$1", late.problem)
			limitPassed(late)
			pass()
			expect(again.name, late, 1, "escalated", "owner")
			second = card(again.name, again.announced)
		}
		expect("a newer run", taken, 1, "escalated", "owner")

		// What the person who took the pull request over solves gives no card; a refusal, an unknown cause and another
		// change keep it. The production writers raise each Problem, so a cause without a recorded state is seen here.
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
		expect("expired", expired, 1, "escalated", "owner")

		// While the takeover lasts Fleet starts no run by itself: its message stays queued and says why, whatever the age
		// of the observation. A person can start one. The end sends the message exactly once.
		held := add("task-recovery", "", "missing_result")
		write := func(name string, fn func(q *Request) error) {
			t.Helper()
			if err := e.app.store.Write(e.ctx, nil, []string{GLOBAL, DISPATCH, "session:" + held.session}, fn); err != nil {
				t.Fatal(name, err)
			}
		}
		send := func(q *Request, id, source string) (agentSubmitted, error) {
			return agentSubmit(q, &contract.MessageSendRequest{SessionId: &held.session, RequestId: &id, Text: ptr("Invented")}, source)
		}
		runs := func(name string, want, waiting int) {
			t.Helper()
			var got, queued int
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT count(*),(SELECT count(*) FROM queued_message WHERE session_id=$1 AND state='queued')
				FROM execution WHERE session_id=$1`, held.session).Scan(&got, &queued); err != nil || got != want || queued != waiting {
				t.Errorf("%s: %d runs and %d queued messages, %v; want %d and %d", name, got, queued, err, want, waiting)
			}
		}
		finish := func() {
			lifecycleSQL(t, e, "UPDATE execution SET state='succeeded',observation='confirmed',started_at=now(),ended_at=now() WHERE session_id=$1 AND state='preparing'", held.session)
		}
		promote := func(q *Request) error { return agentPromoteOnly(q, held.session) }
		takeOver(held)
		lifecycleSQL(t, e, "UPDATE external_handoff SET observed_at=now()-interval '10 minutes' WHERE task_id=$1", held.task)
		write("automatic start", func(q *Request) error {
			sent, err := send(q, "invented-wake", "wake")
			if err == nil && (sent.queued == nil || !takeoverHeld(sent.queued.Error)) {
				t.Errorf("an automatic start is not held: %+v", sent)
			}
			return err
		})
		write("held promotion", promote)
		runs("held", 1, 1)
		// Who makes the request that promotes the queue does not matter: the sender of the message decides.
		write("promotion in a person's request", func(q *Request) error {
			q.person = q.peopleSnapshot().person(testOwnerEmail)
			return promote(q)
		})
		runs("promotion in a person's request", 1, 1)
		write("task wake", func(q *Request) error {
			why, due, err := decideTaskAction(q, time.Now(), db.TaskWake{ID: "task:" + held.task, Kind: "task", SourceID: held.task, TaskID: &held.task})
			if err == nil && (!takeoverHeld(why) || due.IsZero()) {
				t.Errorf("task wake %q, due %v, want the takeover", why, due)
			}
			return err
		})
		runs("task wake", 1, 1)
		write("a person's start", func(q *Request) error {
			q.person = q.peopleSnapshot().person(testOwnerEmail)
			sent, err := send(q, "invented-person", "")
			if err == nil && sent.execution == nil {
				t.Errorf("a person's start is held: %+v", sent.queued)
			}
			return err
		})
		runs("a person's start", 2, 1)
		finish()
		write("after the person's run", promote)
		runs("after the person's run", 2, 1)

		// Nobody confirms the takeover for two days: the owner is asked, and still no run starts.
		lifecycleSQL(t, e, "DELETE FROM problem WHERE id=$1", held.problem)
		lifecycleSQL(t, e, "UPDATE external_handoff_request SET created_at=now()-interval '49 hours' WHERE task_id=$1", held.task)
		for range 2 {
			if err := auditForgottenTakeovers(e.ctx, e.app, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT id FROM problem WHERE cause=$1", taskRecoveryCause(held.task, takeoverForgotten)).Scan(&held.problem); err != nil {
			t.Fatal("forgotten takeover", err)
		}
		limitPassed(held)
		pass()
		expect("forgotten takeover", held, 1, "escalated", "owner")
		runs("forgotten takeover", 2, 1)

		write("end", func(q *Request) error {
			q.person = q.peopleSnapshot().person(testOwnerEmail)
			_, err := endExternalHandoff(q, &contract.TaskExternalHandoffEndRequest{ProjectId: project, TaskId: held.task,
				ExecutionId: held.run, ExpectedGeneration: 1, RequestId: "invented-end"})
			return err
		})
		if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT state FROM problem WHERE id=$1", held.problem).Scan(&state); err != nil || state != "closed" {
			t.Errorf("Problem of the ended takeover is %q, %v, want closed", state, err)
		}
		write("task wake after the end", func(q *Request) error {
			_, _, err := decideTaskAction(q, time.Now(), db.TaskWake{ID: "task:" + held.task, Kind: "task", SourceID: held.task, TaskID: &held.task})
			return err
		})
		runs("task wake after the end", 2, 1)
		write("after the end", promote)
		runs("after the end", 3, 0)
		write("once", promote)
		finish()

		// A start that no host has yet waits as well when the next takeover begins, without a deadline. A person's message
		// goes before it, and the start comes back once when a merge gives the task back.
		owner := func(q *Request) { q.person = q.peopleSnapshot().person(testOwnerEmail) }
		placement := func(name string, want bool) {
			t.Helper()
			write(name, func(q *Request) error {
				var id string
				if err := q.tx.QueryRow(q.ctx(), "SELECT id FROM execution WHERE session_id=$1 AND state='preparing'", held.session).Scan(&id); err != nil {
					return err
				}
				run, err := executionGetAs[dispatchExecution](q, id)
				if err != nil {
					return err
				}
				waits, err := dispatchTakenOver(q, &run)
				if err == nil && waits != want {
					t.Errorf("%s: the start waits %v, want %v", name, waits, want)
				}
				return err
			})
		}
		child := newID()
		lifecycleSQL(t, e, `INSERT INTO execution(id,kind,state,project_id,data,delegation) VALUES ($1,'child_agent','succeeded',$2,'{}',
			jsonb_build_object('id',$1::text,'childExecutionId',$1::text,'parentExecutionId',$3::text,'state','delivered','continuationExecutionId','invented'))`, child, project, held.run)
		lifecycleSQL(t, e, "INSERT INTO task_recovery(task_id,deadline) VALUES ($1,now()) ON CONFLICT (task_id) DO NOTHING", held.task)
		total := 3
		for _, request := range []string{"reply:invented", "review-replan:continue:invented", "child-result:" + child} {
			fromQueue := 1
			if request == "child-result:"+child {
				fromQueue = 0 // its delegation keeps it
			}
			write(request, func(q *Request) error {
				if fromQueue == 1 {
					_, err := send(q, request, "wake")
					return err
				}
				s, err := sessionByID(q, held.session)
				if err == nil {
					_, err = agentEnqueue(q, &s, "Invented", request, nil, nil, "", &agentProvenance{AutomationSource: "child-result"})
				}
				return err
			})
			total++
			lifecycleSQL(t, e, "UPDATE external_handoff SET active=true,observed_at=now()-interval '1 minute' WHERE task_id=$1", held.task)
			placement(request+" without a host", true)
			lifecycleSQL(t, e, "UPDATE task_recovery SET deadline=now()-interval '1 minute',explicit_retry=false,execution_id=(SELECT id FROM execution WHERE session_id=$2 AND state='preparing') WHERE task_id=$1", held.task, held.session)
			if err := auditAutomaticDeadlines(e.ctx, e.app); err != nil {
				t.Fatal(err)
			}
			placement(request+" after the recovery deadline", true)
			lifecycleSQL(t, e, "UPDATE task_recovery SET execution_id=NULL WHERE task_id=$1", held.task)
			write(request+": a person's message", func(q *Request) error {
				owner(q)
				_, err := send(q, "invented-before-"+request, "")
				return err
			})
			placement(request+" behind a person's message", true)
			write(request+": the person's run", promote)
			total++
			runs(request+": the person's run", total, fromQueue)
			var first string
			if err := e.ownerStore.pool.QueryRow(e.ctx, `SELECT m.request_id FROM message m JOIN execution x ON x.id=m.execution_id
				WHERE x.session_id=$1 AND x.state='preparing'`, held.session).Scan(&first); err != nil || first != "invented-before-"+request {
				t.Errorf("%s: %q starts, %v, want the person's message", request, first, err)
			}
			finish()
			write(request+": still held", promote)
			runs(request+": still held", total, fromQueue)
			// The merge is seen: the pass for forgotten takeovers and the task wake both end the takeover.
			lifecycleSQL(t, e, `INSERT INTO audit_log(id,actor,target,field,project_id,value) VALUES (gen_random_uuid()::text,'invented','publishing:' || $1::text,'status',$2,
				jsonb_build_object('provider','github','host','github.com','repo',$1::text,'number',7,'branch',$3::text,'headSha',$4::text,'state','MERGED'))`, repo, project, branch, head)
			lifecycleSQL(t, e, "UPDATE problem SET closed_at=now()-interval '50 hours' WHERE cause=$1", taskRecoveryCause(held.task, takeoverForgotten))
			if request == "reply:invented" {
				lifecycleSQL(t, e, "UPDATE external_handoff_request SET created_at=now()-interval '49 hours' WHERE task_id=$1", held.task)
				if err := auditForgottenTakeovers(e.ctx, e.app, time.Now()); err != nil {
					t.Fatal(err)
				}
			} else {
				write(request+": the merge", func(q *Request) error {
					tk, err := taskLoad(q, held.task)
					if err == nil {
						err = endObservedTakeover(q, tk)
					}
					return err
				})
			}
			write(request+": given back", promote)
			write(request+": once", promote)
			if total += fromQueue; fromQueue == 0 {
				if err := e.ownerStore.pool.QueryRow(e.ctx, "SELECT delegation->>'state' || (delegation->>'continuationExecutionId' IS NULL)::text FROM execution WHERE id=$1", child).
					Scan(&state); err != nil || state != "result-retainedtrue" {
					t.Errorf("the child's result is %q, %v, want it kept for one delivery", state, err)
				}
			}
			runs(request+": given back", total, 0)
			finish()
		}

		// A person's own decision that Fleet writes and queues starts as the person's message does.
		lifecycleSQL(t, e, "UPDATE external_handoff SET active=true,observed_at=now()+interval '1 minute' WHERE task_id=$1", held.task)
		write("a person's decision", func(q *Request) error {
			owner(q)
			defer sendsPersonDecision(q)()
			s, err := sessionByID(q, held.session)
			if err != nil {
				return err
			}
			return queuedMessagePut(q, &agentQueued{ID: newID(), SessionID: s.ID, ProjectID: s.ProjectID, TaskID: s.TaskID, RequestID: "invented-decision",
				Text: "Invented", State: "queued", CreatedAt: nowMs(), SentBy: "Fleet", Source: "wake", Automatic: ptr(automaticMessage(q, s.TaskID, "wake"))})
		})
		write("a person's decision is promoted", promote)
		runs("a person's decision", total+1, 0)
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
